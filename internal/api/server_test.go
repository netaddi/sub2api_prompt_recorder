package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"prompt-recorder/internal/auditstore"
)

const (
	testToken      = "0123456789abcdef0123456789abcdef"
	testAdminToken = "abcdef0123456789abcdef0123456789"
)

type fakeAppender struct {
	mu      sync.Mutex
	entries []auditstore.Entry
	err     error
}

func (f *fakeAppender) Append(_ context.Context, entry auditstore.Entry) (auditstore.AppendResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return auditstore.AppendResult{}, f.err
	}
	entry.PromptSHA256 = entry.PromptDigest()
	recordID := entry.ID
	count := uint64(1)
	duplicate := false
	for _, existing := range f.entries {
		if existing.DedupKey() == entry.DedupKey() {
			recordID = existing.ID
			count++
			duplicate = true
		}
	}
	f.entries = append(f.entries, entry)
	return auditstore.AppendResult{
		RecordID:        recordID,
		OccurrenceCount: count,
		Duplicate:       duplicate,
	}, nil
}

func (f *fakeAppender) DeleteRecord(_ context.Context, id string) (auditstore.DeleteResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return auditstore.DeleteResult{}, f.err
	}
	targetKey := ""
	for _, entry := range f.entries {
		if entry.ID == id {
			targetKey = entry.DedupKey()
			break
		}
	}
	if targetKey == "" {
		return auditstore.DeleteResult{}, auditstore.ErrNotFound
	}
	retained := f.entries[:0]
	deleted := uint64(0)
	for _, entry := range f.entries {
		if entry.DedupKey() == targetKey {
			deleted++
			continue
		}
		retained = append(retained, entry)
	}
	f.entries = retained
	return auditstore.DeleteResult{DeletedRecords: 1, DeletedOccurrences: deleted}, nil
}

func (f *fakeAppender) DeleteRecords(_ context.Context, ids []string) (auditstore.DeleteResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return auditstore.DeleteResult{}, f.err
	}
	requested := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		requested[id] = struct{}{}
	}
	targetKeys := make(map[string]struct{})
	for _, entry := range f.entries {
		if _, exists := requested[entry.ID]; exists {
			targetKeys[entry.DedupKey()] = struct{}{}
		}
	}
	retained := f.entries[:0]
	deletedOccurrences := uint64(0)
	for _, entry := range f.entries {
		if _, exists := targetKeys[entry.DedupKey()]; exists {
			deletedOccurrences++
			continue
		}
		retained = append(retained, entry)
	}
	f.entries = retained
	return auditstore.DeleteResult{
		DeletedRecords:     uint64(len(targetKeys)),
		DeletedOccurrences: deletedOccurrences,
	}, nil
}

func (f *fakeAppender) Snapshot() auditstore.Snapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	return auditstore.Snapshot{Accepted: uint64(len(f.entries)), Written: uint64(len(f.entries))}
}

func (f *fakeAppender) Err() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.err
}

func newTestServer(t *testing.T, appender *fakeAppender, maxBody int64) *Server {
	t.Helper()
	server, err := New(Config{
		AuthToken:    testToken,
		AdminToken:   testAdminToken,
		ModelID:      "prompt-recorder-safe",
		MaxBodyBytes: maxBody,
	}, appender)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	return server
}

func authenticatedRequest(method, path string, body []byte) *http.Request {
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("Content-Type", "application/json")
	return req
}

func adminAuthenticatedRequest(method, path string) *http.Request {
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("Authorization", "Bearer "+testAdminToken)
	return req
}

func TestChatCompletionsRecordsPromptAndReturnsSafe(t *testing.T) {
	appender := &fakeAppender{}
	server := newTestServer(t, appender, 1<<20)
	body := []byte(`{"model":"prompt-recorder-safe","messages":[{"role":"user","content":"hello 世界"}]}`)
	recorder := httptest.NewRecorder()

	server.Handler().ServeHTTP(recorder, authenticatedRequest(http.MethodPost, "/v1/chat/completions", body))

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var response struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(response.Choices) != 1 || response.Choices[0].Message.Content != safeResult {
		t.Fatalf("unexpected safe response: %+v", response)
	}
	if len(appender.entries) != 1 {
		t.Fatalf("records = %d, want 1", len(appender.entries))
	}
	entry := appender.entries[0]
	if entry.Prompt != "hello 世界" {
		t.Fatalf("prompt = %q", entry.Prompt)
	}
	if entry.PromptSHA256 == "" || entry.ID == "" || entry.ReceivedAt.IsZero() {
		t.Fatalf("missing record metadata: %+v", entry)
	}
}

func TestDuplicatePromptReturnsStableRecordIDAndOccurrenceCount(t *testing.T) {
	appender := &fakeAppender{}
	server := newTestServer(t, appender, 1<<20)
	body := []byte(`{"model":"same-model","messages":[{"role":"user","content":"retry me"}]}`)

	type responseBody struct {
		ID    string `json:"id"`
		Audit struct {
			Duplicate       bool   `json:"duplicate"`
			OccurrenceCount uint64 `json:"occurrence_count"`
		} `json:"audit"`
	}
	responses := make([]responseBody, 2)
	for index := range responses {
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(
			recorder,
			authenticatedRequest(http.MethodPost, "/v1/chat/completions", body),
		)
		if recorder.Code != http.StatusOK {
			t.Fatalf("request %d status = %d, body = %s", index+1, recorder.Code, recorder.Body.String())
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &responses[index]); err != nil {
			t.Fatalf("decode response %d: %v", index+1, err)
		}
	}
	if responses[0].Audit.Duplicate || responses[0].Audit.OccurrenceCount != 1 {
		t.Fatalf("unexpected first audit result: %+v", responses[0])
	}
	if !responses[1].Audit.Duplicate || responses[1].Audit.OccurrenceCount != 2 {
		t.Fatalf("unexpected duplicate audit result: %+v", responses[1])
	}
	if responses[0].ID != responses[1].ID {
		t.Fatalf("duplicate response IDs differ: %q != %q", responses[0].ID, responses[1].ID)
	}
}

func TestChatDedupFingerprintIncludesRolesAndNonTextContent(t *testing.T) {
	appender := &fakeAppender{}
	server := newTestServer(t, appender, 1<<20)
	bodies := [][]byte{
		[]byte(`{"model":"same-model","messages":[{"role":"user","content":"same text"}]}`),
		[]byte(`{"model":"same-model","messages":[{"role":"system","content":"same text"}]}`),
		[]byte(`{"messages":[{"content":"same text","role":"system"}],"model":"same-model"}`),
		[]byte(`{"model":"same-model","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.test/one.png"}}]}]}`),
		[]byte(`{"model":"same-model","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.test/two.png"}}]}]}`),
	}
	ids := make([]string, len(bodies))
	for index, body := range bodies {
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(
			recorder,
			authenticatedRequest(http.MethodPost, "/v1/chat/completions", body),
		)
		if recorder.Code != http.StatusOK {
			t.Fatalf("request %d status = %d, body = %s", index, recorder.Code, recorder.Body.String())
		}
		var response struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
			t.Fatalf("decode response %d: %v", index, err)
		}
		ids[index] = response.ID
	}
	if ids[0] == ids[1] {
		t.Fatal("user and system messages with the same text were deduplicated")
	}
	if ids[1] != ids[2] {
		t.Fatal("equivalent system messages with reordered JSON keys were not deduplicated")
	}
	if ids[3] == ids[4] {
		t.Fatal("different non-text message content was deduplicated")
	}
	if appender.entries[0].DedupContentSHA256 != "" {
		t.Fatal("simple user text did not retain the legacy prompt digest")
	}
	if appender.entries[1].Prompt != "[system]\nsame text" ||
		appender.entries[1].DedupContentSHA256 == "" {
		t.Fatalf("system message was not recorded structurally: %+v", appender.entries[1])
	}
	if appender.entries[3].Prompt != "[user]\n[non-text content]" {
		t.Fatalf("non-text prompt marker = %q", appender.entries[3].Prompt)
	}
}

func TestModerationsRecordsStructuredInputAndReturnsUnflagged(t *testing.T) {
	appender := &fakeAppender{}
	server := newTestServer(t, appender, 1<<20)
	body := []byte(`{"model":"omni-moderation-latest","input":[{"type":"text","text":"first"},{"type":"text","text":"second"}]}`)
	recorder := httptest.NewRecorder()

	server.Handler().ServeHTTP(recorder, authenticatedRequest(http.MethodPost, "/v1/moderations", body))

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var response struct {
		Results []struct {
			Flagged bool `json:"flagged"`
		} `json:"results"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(response.Results) != 1 || response.Results[0].Flagged {
		t.Fatalf("unexpected moderation response: %+v", response)
	}
	entry := appender.entries[0]
	if entry.Prompt != "first\nsecond" || entry.RequestKind != "moderations" {
		t.Fatalf("unexpected entry: %+v", entry)
	}
	if entry.DedupContentSHA256 == "" {
		t.Fatal("structured moderation input did not receive a canonical dedup digest")
	}
}

func TestModerationDedupFingerprintIncludesNonTextContent(t *testing.T) {
	appender := &fakeAppender{}
	server := newTestServer(t, appender, 1<<20)
	bodies := [][]byte{
		[]byte(`{"model":"moderation-test","input":[{"type":"image_url","image_url":{"url":"https://example.test/one.png"}}]}`),
		[]byte(`{"input":[{"image_url":{"url":"https://example.test/one.png"},"type":"image_url"}],"model":"moderation-test"}`),
		[]byte(`{"model":"moderation-test","input":[{"type":"image_url","image_url":{"url":"https://example.test/two.png"}}]}`),
	}
	ids := make([]string, len(bodies))
	for index, body := range bodies {
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(
			recorder,
			authenticatedRequest(http.MethodPost, "/v1/moderations", body),
		)
		if recorder.Code != http.StatusOK {
			t.Fatalf("request %d status = %d, body = %s", index, recorder.Code, recorder.Body.String())
		}
		var response struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
			t.Fatalf("decode response %d: %v", index, err)
		}
		ids[index] = response.ID
	}
	if ids[0] != ids[1] {
		t.Fatal("equivalent structured moderation inputs were not deduplicated")
	}
	if ids[0] == ids[2] {
		t.Fatal("different non-text moderation inputs were deduplicated")
	}
	if appender.entries[0].Prompt != "[non-text content]" {
		t.Fatalf("non-text moderation prompt marker = %q", appender.entries[0].Prompt)
	}
}

func TestChatPromptPreservesSurroundingWhitespace(t *testing.T) {
	appender := &fakeAppender{}
	server := newTestServer(t, appender, 1<<20)
	body := []byte(`{"messages":[{"role":"user","content":"  keep spacing\n"}]}`)
	recorder := httptest.NewRecorder()

	server.Handler().ServeHTTP(recorder, authenticatedRequest(http.MethodPost, "/v1/chat/completions", body))

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	entry := appender.entries[0]
	if entry.Prompt != "  keep spacing\n" {
		t.Fatalf("prompt whitespace changed: %q", entry.Prompt)
	}
}

func TestChatPromptPreservesWhitespaceOnlyContent(t *testing.T) {
	appender := &fakeAppender{}
	server := newTestServer(t, appender, 1<<20)
	body := []byte("{\"messages\":[{\"role\":\"user\",\"content\":\"   \\n\\t\"}]}")
	recorder := httptest.NewRecorder()

	server.Handler().ServeHTTP(recorder, authenticatedRequest(http.MethodPost, "/v1/chat/completions", body))

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	entry := appender.entries[0]
	if entry.Prompt != "   \n\t" {
		t.Fatalf("whitespace-only prompt changed: %q", entry.Prompt)
	}
}

func TestAuthenticationAndModelsProbe(t *testing.T) {
	appender := &fakeAppender{}
	server := newTestServer(t, appender, 1<<20)

	unauthorized := httptest.NewRecorder()
	server.Handler().ServeHTTP(unauthorized, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized status = %d", unauthorized.Code)
	}

	authorized := httptest.NewRecorder()
	server.Handler().ServeHTTP(authorized, authenticatedRequest(http.MethodGet, "/v1/models", nil))
	if authorized.Code != http.StatusOK {
		t.Fatalf("models status = %d", authorized.Code)
	}
	if !bytes.Contains(authorized.Body.Bytes(), []byte(`"id":"prompt-recorder-safe"`)) {
		t.Fatalf("models response = %s", authorized.Body.String())
	}
}

func TestDeleteRecordRequiresAuthenticationAndRemovesAllOccurrences(t *testing.T) {
	appender := &fakeAppender{}
	server := newTestServer(t, appender, 1<<20)
	body := []byte(`{"model":"delete-model","messages":[{"role":"user","content":"delete me"}]}`)
	var recordID string
	for range 2 {
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(
			recorder,
			authenticatedRequest(http.MethodPost, "/v1/chat/completions", body),
		)
		if recorder.Code != http.StatusOK {
			t.Fatalf("fixture append status = %d, body = %s", recorder.Code, recorder.Body.String())
		}
		var response struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
			t.Fatalf("decode fixture response: %v", err)
		}
		recordID = strings.TrimPrefix(response.ID, "chatcmpl-safe-")
	}

	unauthorized := httptest.NewRecorder()
	server.AdminHandler().ServeHTTP(
		unauthorized,
		httptest.NewRequest(http.MethodDelete, "/admin/records/"+recordID, nil),
	)
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized deletion status = %d", unauthorized.Code)
	}

	deleted := httptest.NewRecorder()
	server.AdminHandler().ServeHTTP(
		deleted,
		adminAuthenticatedRequest(http.MethodDelete, "/admin/records/"+recordID),
	)
	if deleted.Code != http.StatusNoContent || deleted.Body.Len() != 0 {
		t.Fatalf("deletion response = %d %q", deleted.Code, deleted.Body.String())
	}
	if len(appender.entries) != 0 {
		t.Fatalf("deletion retained %d fake occurrences", len(appender.entries))
	}

	missing := httptest.NewRecorder()
	server.AdminHandler().ServeHTTP(
		missing,
		adminAuthenticatedRequest(http.MethodDelete, "/admin/records/"+recordID),
	)
	if missing.Code != http.StatusNotFound {
		t.Fatalf("second deletion status = %d, want %d", missing.Code, http.StatusNotFound)
	}

	invalid := httptest.NewRecorder()
	server.AdminHandler().ServeHTTP(
		invalid,
		adminAuthenticatedRequest(http.MethodDelete, "/admin/records/not-a-record-id"),
	)
	if invalid.Code != http.StatusBadRequest {
		t.Fatalf("invalid deletion status = %d, want %d", invalid.Code, http.StatusBadRequest)
	}

	wrongToken := httptest.NewRecorder()
	server.AdminHandler().ServeHTTP(
		wrongToken,
		authenticatedRequest(http.MethodDelete, "/admin/records/"+recordID, nil),
	)
	if wrongToken.Code != http.StatusUnauthorized {
		t.Fatalf("ingestion token deletion status = %d, want %d", wrongToken.Code, http.StatusUnauthorized)
	}

	public := httptest.NewRecorder()
	server.Handler().ServeHTTP(
		public,
		adminAuthenticatedRequest(http.MethodDelete, "/admin/records/"+recordID),
	)
	if public.Code != http.StatusNotFound {
		t.Fatalf("public listener deletion status = %d, want %d", public.Code, http.StatusNotFound)
	}

	appender.err = auditstore.ErrLegacyArchives
	blocked := httptest.NewRecorder()
	server.AdminHandler().ServeHTTP(
		blocked,
		adminAuthenticatedRequest(http.MethodDelete, "/admin/records/"+recordID),
	)
	if blocked.Code != http.StatusConflict {
		t.Fatalf("legacy archive deletion status = %d, want %d", blocked.Code, http.StatusConflict)
	}
}

func TestBulkDeleteRequiresAdminListenerAndDeletesOneRecordSet(t *testing.T) {
	appender := &fakeAppender{}
	server := newTestServer(t, appender, 1<<20)
	start := auditstore.Entry{
		ID:          strings.Repeat("1", 32),
		RequestKind: "chat_completions",
		Model:       "test-model",
		Prompt:      "bulk one",
		ReceivedAt:  time.Now().UTC(),
	}
	start.PromptSHA256 = start.PromptDigest()
	duplicate := start
	duplicate.ID = strings.Repeat("2", 32)
	duplicate.ReceivedAt = duplicate.ReceivedAt.Add(time.Second)
	retained := start
	retained.ID = strings.Repeat("3", 32)
	retained.Prompt = "bulk retained"
	retained.PromptSHA256 = ""
	retained.PromptSHA256 = retained.PromptDigest()
	retained.ReceivedAt = retained.ReceivedAt.Add(2 * time.Second)
	for _, entry := range []auditstore.Entry{start, duplicate, retained} {
		if _, err := appender.Append(context.Background(), entry); err != nil {
			t.Fatalf("append bulk fixture: %v", err)
		}
	}
	body := []byte(`{"record_ids":["` + start.ID + `","` + start.ID + `"]}`)

	request := httptest.NewRequest(http.MethodPost, "/admin/records/bulk-delete", bytes.NewReader(body))
	recorder := httptest.NewRecorder()
	server.AdminHandler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated bulk deletion status = %d", recorder.Code)
	}

	request = httptest.NewRequest(http.MethodPost, "/admin/records/bulk-delete", bytes.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+testAdminToken)
	request.Header.Set("Content-Type", "application/json")
	recorder = httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("public bulk deletion route status = %d, want 404", recorder.Code)
	}

	request = httptest.NewRequest(http.MethodPost, "/admin/records/bulk-delete", bytes.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+testAdminToken)
	request.Header.Set("Content-Type", "application/json")
	recorder = httptest.NewRecorder()
	server.AdminHandler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("bulk deletion response = %d %s", recorder.Code, recorder.Body.String())
	}
	var result auditstore.DeleteResult
	if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode bulk deletion response: %v", err)
	}
	if result.DeletedRecords != 1 || result.DeletedOccurrences != 2 {
		t.Fatalf("unexpected bulk deletion result: %+v", result)
	}
	if len(appender.entries) != 1 || appender.entries[0].ID != retained.ID {
		t.Fatalf("unexpected retained entries: %+v", appender.entries)
	}

	for _, invalidBody := range []string{
		`{"record_ids":[]}`,
		`{"record_ids":["not-an-id"]}`,
		`{"record_ids":["` + retained.ID + `"],"unknown":true}`,
		`{"record_ids":["` + retained.ID + `"]}{}`,
	} {
		request = httptest.NewRequest(
			http.MethodPost,
			"/admin/records/bulk-delete",
			strings.NewReader(invalidBody),
		)
		request.Header.Set("Authorization", "Bearer "+testAdminToken)
		recorder = httptest.NewRecorder()
		server.AdminHandler().ServeHTTP(recorder, request)
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("invalid bulk body %q status = %d", invalidBody, recorder.Code)
		}
	}
}

func TestStorageFailureReturnsServiceUnavailable(t *testing.T) {
	appender := &fakeAppender{err: errors.New("disk full")}
	server := newTestServer(t, appender, 1<<20)
	body := []byte(`{"messages":[{"role":"user","content":"must persist"}]}`)
	recorder := httptest.NewRecorder()

	server.Handler().ServeHTTP(recorder, authenticatedRequest(http.MethodPost, "/v1/chat/completions", body))

	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	if bytes.Contains(recorder.Body.Bytes(), []byte("must persist")) {
		t.Fatalf("error response leaked prompt: %s", recorder.Body.String())
	}
}

func TestBodyLimit(t *testing.T) {
	appender := &fakeAppender{}
	server := newTestServer(t, appender, 64)
	body := []byte(`{"messages":[{"role":"user","content":"this request is deliberately larger than sixty-four bytes"}]}`)
	recorder := httptest.NewRecorder()

	server.Handler().ServeHTTP(recorder, authenticatedRequest(http.MethodPost, "/v1/chat/completions", body))

	if recorder.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	if len(appender.entries) != 0 {
		t.Fatalf("oversized request was recorded")
	}
}

func TestOversizedModelIsRejectedBeforeStorage(t *testing.T) {
	appender := &fakeAppender{}
	server := newTestServer(t, appender, 1<<20)
	body, err := json.Marshal(map[string]any{
		"model": strings.Repeat("m", maxModelBytes+1),
		"messages": []map[string]string{{
			"role":    "user",
			"content": "body",
		}},
	})
	if err != nil {
		t.Fatalf("encode oversized model fixture: %v", err)
	}
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(
		recorder,
		authenticatedRequest(http.MethodPost, "/v1/chat/completions", body),
	)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d: %s", recorder.Code, http.StatusBadRequest, recorder.Body.String())
	}
	if len(appender.entries) != 0 {
		t.Fatal("oversized model reached storage")
	}
}
