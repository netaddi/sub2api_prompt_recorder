package viewer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"prompt-recorder/internal/auditstore"
)

const (
	testViewerPassword   = "viewer-test-password-0123456789"
	testViewerSessionKey = "viewer-test-session-key-0123456789abcdef"
)

type fakeHistoryReader struct {
	page             auditstore.Page
	record           auditstore.Record
	occurrencePage   auditstore.OccurrencePage
	overview         auditstore.Overview
	listQuery        auditstore.Query
	occurrenceID     string
	occurrenceLimit  int
	occurrenceCursor string
	matches          auditstore.SearchMatches
	matchQuery       auditstore.Query
	matchMaximum     int
	err              error
}

type fakeHistoryDeleter struct {
	id         string
	ids        []string
	bulkResult auditstore.DeleteResult
	err        error
}

func (f *fakeHistoryDeleter) DeleteRecord(_ context.Context, id string) error {
	f.id = id
	return f.err
}

func (f *fakeHistoryDeleter) DeleteRecords(
	_ context.Context,
	ids []string,
) (auditstore.DeleteResult, error) {
	f.ids = append([]string(nil), ids...)
	return f.bulkResult, f.err
}

type blockingHistoryReader struct{}

func (blockingHistoryReader) List(ctx context.Context, _ auditstore.Query) (auditstore.Page, error) {
	<-ctx.Done()
	return auditstore.Page{}, ctx.Err()
}

func (blockingHistoryReader) FindMatches(
	ctx context.Context,
	_ auditstore.Query,
	_ int,
) (auditstore.SearchMatches, error) {
	<-ctx.Done()
	return auditstore.SearchMatches{}, ctx.Err()
}

func (blockingHistoryReader) Get(ctx context.Context, _ string) (auditstore.Record, error) {
	<-ctx.Done()
	return auditstore.Record{}, ctx.Err()
}

func (blockingHistoryReader) ListOccurrences(ctx context.Context, _ string, _ int, _ string) (auditstore.OccurrencePage, error) {
	<-ctx.Done()
	return auditstore.OccurrencePage{}, ctx.Err()
}

func (blockingHistoryReader) Overview(ctx context.Context) (auditstore.Overview, error) {
	<-ctx.Done()
	return auditstore.Overview{}, ctx.Err()
}

func (f *fakeHistoryReader) List(_ context.Context, query auditstore.Query) (auditstore.Page, error) {
	f.listQuery = query
	return f.page, f.err
}

func (f *fakeHistoryReader) FindMatches(
	_ context.Context,
	query auditstore.Query,
	maximum int,
) (auditstore.SearchMatches, error) {
	f.matchQuery = query
	f.matchMaximum = maximum
	return f.matches, f.err
}

func (f *fakeHistoryReader) Get(_ context.Context, id string) (auditstore.Record, error) {
	if f.err != nil {
		return auditstore.Record{}, f.err
	}
	if f.record.ID != id {
		return auditstore.Record{}, auditstore.ErrNotFound
	}
	return f.record, nil
}

func (f *fakeHistoryReader) ListOccurrences(_ context.Context, id string, limit int, cursor string) (auditstore.OccurrencePage, error) {
	f.occurrenceID = id
	f.occurrenceLimit = limit
	f.occurrenceCursor = cursor
	return f.occurrencePage, f.err
}

func (f *fakeHistoryReader) Overview(_ context.Context) (auditstore.Overview, error) {
	return f.overview, f.err
}

func TestServerRedirectsPagesAndKeepsBasicAPIAuthentication(t *testing.T) {
	server := newTestServer(t, &fakeHistoryReader{})
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusSeeOther || recorder.Header().Get("Location") != "/login" {
		t.Fatalf("status = %d location = %q, want login redirect", recorder.Code, recorder.Header().Get("Location"))
	}
	if recorder.Header().Get("Content-Security-Policy") == "" {
		t.Fatal("Content-Security-Policy header is missing")
	}

	request = httptest.NewRequest(http.MethodGet, "/api/overview", nil)
	recorder = httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("API status = %d, want %d", recorder.Code, http.StatusUnauthorized)
	}

	request = httptest.NewRequest(http.MethodGet, "/api/overview", nil)
	request.SetBasicAuth("admin", testViewerPassword)
	recorder = httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("Basic API status = %d, want %d", recorder.Code, http.StatusOK)
	}
}

func TestServerLoginRememberedCookieAndLogout(t *testing.T) {
	server := newTestServer(t, &fakeHistoryReader{})
	request := httptest.NewRequest(http.MethodGet, "/login", nil)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("login page status = %d, want %d", recorder.Code, http.StatusOK)
	}
	if !strings.Contains(recorder.Body.String(), "在此设备记住 90 天") {
		t.Fatal("login page does not offer remembered login")
	}
	if !strings.Contains(recorder.Body.String(), `id="show-password"`) {
		t.Fatal("login page does not offer password visibility")
	}
	if !strings.Contains(recorder.Body.String(), "节点 58801 · 版本 "+loginPageBuildID) {
		t.Fatal("login page does not expose its build identifier")
	}

	form := url.Values{
		"username": {"admin"},
		"password": {testViewerPassword},
		"remember": {"1"},
	}
	request = httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recorder = httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusSeeOther || recorder.Header().Get("Location") != "/" {
		t.Fatalf("login status = %d location = %q", recorder.Code, recorder.Header().Get("Location"))
	}
	cookie := responseCookie(t, recorder, sessionCookieName)
	if !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("unexpected session cookie flags: %+v", cookie)
	}
	if cookie.MaxAge != int((90*24*time.Hour)/time.Second) || cookie.Expires.IsZero() {
		t.Fatalf("remembered cookie persistence is invalid: %+v", cookie)
	}

	request = httptest.NewRequest(http.MethodGet, "/", nil)
	request.AddCookie(cookie)
	recorder = httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "请求历史") {
		t.Fatalf("cookie-authenticated page = %d %s", recorder.Code, recorder.Body.String())
	}

	tampered := *cookie
	tampered.Value += "x"
	request = httptest.NewRequest(http.MethodGet, "/", nil)
	request.AddCookie(&tampered)
	recorder = httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusSeeOther {
		t.Fatalf("tampered cookie status = %d, want redirect", recorder.Code)
	}

	request = httptest.NewRequest(http.MethodPost, "/logout", nil)
	request.AddCookie(cookie)
	recorder = httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusSeeOther || recorder.Header().Get("Location") != "/login" {
		t.Fatalf("logout status = %d location = %q", recorder.Code, recorder.Header().Get("Location"))
	}
	cleared := responseCookie(t, recorder, sessionCookieName)
	if cleared.MaxAge >= 0 {
		t.Fatalf("logout did not expire the cookie: %+v", cleared)
	}
}

func TestServerLoginSessionCookieAndSessionKeyRotation(t *testing.T) {
	server := newTestServer(t, &fakeHistoryReader{})
	form := url.Values{
		"username": {"admin"},
		"password": {testViewerPassword},
	}
	request := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	cookie := responseCookie(t, recorder, sessionCookieName)
	if cookie.MaxAge != 0 || !cookie.Expires.IsZero() {
		t.Fatalf("non-remembered login created a persistent cookie: %+v", cookie)
	}

	rotated, err := New(Config{
		Username:      "admin",
		Password:      testViewerPassword,
		SessionKey:    "rotated-session-key-0123456789abcdef",
		MaxPageSize:   100,
		QueryTimeout:  time.Second,
		DeleteTimeout: time.Second,
		RememberFor:   90 * 24 * time.Hour,
		Deleter:       &fakeHistoryDeleter{},
	}, &fakeHistoryReader{})
	if err != nil {
		t.Fatalf("New() after session key rotation error = %v", err)
	}
	request = httptest.NewRequest(http.MethodGet, "/", nil)
	request.AddCookie(cookie)
	recorder = httptest.NewRecorder()
	rotated.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusSeeOther {
		t.Fatalf("old session survived session key rotation: status = %d", recorder.Code)
	}

	badForm := url.Values{
		"username": {"admin"},
		"password": {"wrong-password"},
	}
	request = httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(badForm.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	recorder = httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusSeeOther || recorder.Header().Get("Location") != "/login?error=1" {
		t.Fatalf("invalid login status = %d location = %q", recorder.Code, recorder.Header().Get("Location"))
	}
}

func TestServerJSONLoginReturnsInPlaceResultAndRedactedDiagnostics(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	server, err := New(Config{
		Username:      "admin",
		Password:      testViewerPassword,
		SessionKey:    testViewerSessionKey,
		MaxPageSize:   100,
		QueryTimeout:  time.Second,
		DeleteTimeout: time.Second,
		RememberFor:   90 * 24 * time.Hour,
		Deleter:       &fakeHistoryDeleter{},
		Logger:        logger,
	}, &fakeHistoryReader{})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	submittedPassword := " " + testViewerPassword + " "
	form := url.Values{
		"username": {"admin"},
		"password": {submittedPassword},
		"remember": {"1"},
	}
	request := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "viewer-test-agent")
	request.RemoteAddr = "203.0.113.9:4567"
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("invalid JSON login status = %d, want %d", recorder.Code, http.StatusUnauthorized)
	}
	if recorder.Header().Get("Location") != "" || !strings.Contains(recorder.Body.String(), `"error":"invalid_credentials"`) {
		t.Fatalf("invalid JSON login response = location %q body %q", recorder.Header().Get("Location"), recorder.Body.String())
	}
	if strings.Contains(logs.String(), submittedPassword) || strings.Contains(logs.String(), testViewerPassword) {
		t.Fatal("login diagnostics contain submitted password material")
	}
	var diagnostic map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(logs.Bytes()), &diagnostic); err != nil {
		t.Fatalf("decode login diagnostic: %v", err)
	}
	if diagnostic["username_match"] != true ||
		diagnostic["password_edge_whitespace"] != true ||
		diagnostic["password_chars"] != float64(len(submittedPassword)) ||
		diagnostic["remote_addr"] != "203.0.113.9" {
		t.Fatalf("unexpected login diagnostic: %#v", diagnostic)
	}
	if _, exists := diagnostic["password_match"]; exists {
		t.Fatal("login diagnostic exposes a password match oracle")
	}

	logs.Reset()
	form.Set("password", testViewerPassword)
	request = httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Accept", "application/json")
	recorder = httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"redirect":"/"`) {
		t.Fatalf("valid JSON login response = %d %q", recorder.Code, recorder.Body.String())
	}
	cookie := responseCookie(t, recorder, sessionCookieName)
	if cookie.MaxAge != int((90*24*time.Hour)/time.Second) {
		t.Fatalf("valid JSON login did not create remembered cookie: %+v", cookie)
	}
	if !strings.Contains(logs.String(), `"msg":"viewer login accepted"`) ||
		strings.Contains(logs.String(), testViewerPassword) {
		t.Fatalf("unexpected accepted login diagnostic: %s", logs.String())
	}
}

func TestServerRateLimitsRepeatedLoginFailures(t *testing.T) {
	server := newTestServer(t, &fakeHistoryReader{})
	now := time.Date(2026, 7, 25, 0, 0, 0, 0, time.UTC)
	server.loginLimiter.now = func() time.Time { return now }
	form := url.Values{
		"username": {"admin"},
		"password": {"wrong-password"},
	}

	for attempt := 1; attempt <= loginFailureLimit; attempt++ {
		request := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		request.Header.Set("Accept", "application/json")
		request.RemoteAddr = "203.0.113.10:4567"
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, request)
		if recorder.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d status = %d, want %d", attempt, recorder.Code, http.StatusUnauthorized)
		}
	}

	request := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Accept", "application/json")
	request.RemoteAddr = "203.0.113.10:4567"
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusTooManyRequests ||
		recorder.Header().Get("Retry-After") != "300" ||
		!strings.Contains(recorder.Body.String(), `"error":"too_many_attempts"`) {
		t.Fatalf("rate limit response = %d headers=%v body=%q", recorder.Code, recorder.Header(), recorder.Body.String())
	}

	form.Set("password", testViewerPassword)
	request = httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Accept", "application/json")
	request.RemoteAddr = "203.0.113.10:4567"
	recorder = httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("correct login while failures are limited status = %d, want %d", recorder.Code, http.StatusOK)
	}
}

func TestServerRateLimitsBasicAuthenticationFailures(t *testing.T) {
	server := newTestServer(t, &fakeHistoryReader{})
	now := time.Date(2026, 7, 25, 0, 0, 0, 0, time.UTC)
	server.loginLimiter.now = func() time.Time { return now }

	for attempt := 1; attempt <= loginFailureLimit; attempt++ {
		request := httptest.NewRequest(http.MethodGet, "/api/overview", nil)
		request.SetBasicAuth("admin", "wrong-password")
		request.RemoteAddr = "203.0.113.11:4567"
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, request)
		if recorder.Code != http.StatusUnauthorized {
			t.Fatalf("Basic attempt %d status = %d, want %d", attempt, recorder.Code, http.StatusUnauthorized)
		}
	}

	request := httptest.NewRequest(http.MethodGet, "/api/overview", nil)
	request.SetBasicAuth("admin", "wrong-password")
	request.RemoteAddr = "203.0.113.11:4567"
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusTooManyRequests ||
		recorder.Header().Get("Retry-After") != "300" {
		t.Fatalf("Basic rate limit response = %d headers=%v body=%q", recorder.Code, recorder.Header(), recorder.Body.String())
	}

	request = httptest.NewRequest(http.MethodGet, "/api/overview", nil)
	request.SetBasicAuth("admin", testViewerPassword)
	request.RemoteAddr = "203.0.113.11:4567"
	recorder = httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("correct Basic authentication while failures are limited status = %d, want %d", recorder.Code, http.StatusOK)
	}
}

func TestLoginFailureLimiterDoesNotGloballyBlockNewSources(t *testing.T) {
	now := time.Date(2026, 7, 25, 0, 0, 0, 0, time.UTC)
	limiter := newLoginFailureLimiter(func() time.Time { return now })
	for index := 0; index < loginGlobalLogLimit+10; index++ {
		limiter.recordFailure("source-" + strconv.Itoa(index))
	}
	if allowed, _ := limiter.allow("new-source"); !allowed {
		t.Fatal("distributed failures globally blocked a new source")
	}
}

func TestServerRejectsExpiredSessionAndShortPassword(t *testing.T) {
	server := newTestServer(t, &fakeHistoryReader{})
	expired, err := server.newSessionToken(time.Now().Add(-time.Minute))
	if err != nil {
		t.Fatalf("newSessionToken() error = %v", err)
	}
	if server.validSessionToken(expired, time.Now()) {
		t.Fatal("expired session token was accepted")
	}

	_, err = New(Config{
		Username:      "admin",
		Password:      "12345678901",
		SessionKey:    testViewerSessionKey,
		MaxPageSize:   100,
		QueryTimeout:  time.Second,
		DeleteTimeout: time.Second,
		RememberFor:   90 * 24 * time.Hour,
		Deleter:       &fakeHistoryDeleter{},
	}, &fakeHistoryReader{})
	if err == nil {
		t.Fatal("New() accepted an 11-character password")
	}

	_, err = New(Config{
		Username:      "admin",
		Password:      testViewerPassword,
		SessionKey:    "short-session-key",
		MaxPageSize:   100,
		QueryTimeout:  time.Second,
		DeleteTimeout: time.Second,
		RememberFor:   90 * 24 * time.Hour,
		Deleter:       &fakeHistoryDeleter{},
	}, &fakeHistoryReader{})
	if err == nil {
		t.Fatal("New() accepted a short session key")
	}
}

func TestServerHealthIsPublicAndReflectsReader(t *testing.T) {
	reader := &fakeHistoryReader{overview: auditstore.Overview{UniqueRecords: 4}}
	server := newTestServer(t, reader)
	request := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusOK)
	}
	var response map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if response["status"] != "ok" || len(response) != 1 {
		t.Fatalf("unexpected health response: %#v", response)
	}

	reader.err = errors.New("disk unavailable")
	recorder = httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("failure status = %d, want %d", recorder.Code, http.StatusServiceUnavailable)
	}
}

func TestServerListsAndGetsRecords(t *testing.T) {
	id := strings.Repeat("a", 32)
	reader := &fakeHistoryReader{
		page: auditstore.Page{
			Records: []auditstore.Summary{{ID: id, PromptPreview: "preview", RequestCount: 9}},
		},
		record: auditstore.Record{ID: id, Prompt: "full prompt", RequestCount: 9},
		occurrencePage: auditstore.OccurrencePage{
			Occurrences: []auditstore.Occurrence{{
				Number:     9,
				ReceivedAt: "2026-07-25T00:00:00Z",
			}},
		},
	}
	server := newTestServer(t, reader)

	request := httptest.NewRequest(http.MethodGet, "/api/records?limit=25&q=needle&kind=chat_completions", nil)
	request.SetBasicAuth("admin", testViewerPassword)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("list status = %d, want %d: %s", recorder.Code, http.StatusOK, recorder.Body.String())
	}
	if reader.listQuery.Limit != 25 || reader.listQuery.Search != "needle" || reader.listQuery.Kind != "chat_completions" {
		t.Fatalf("unexpected parsed query: %+v", reader.listQuery)
	}

	request = httptest.NewRequest(http.MethodGet, "/api/records/"+id, nil)
	request.SetBasicAuth("admin", testViewerPassword)
	recorder = httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "full prompt") {
		t.Fatalf("detail response = %d %s", recorder.Code, recorder.Body.String())
	}

	request = httptest.NewRequest(http.MethodGet, "/api/records/"+id+"/occurrences?limit=20&cursor=next", nil)
	request.SetBasicAuth("admin", testViewerPassword)
	recorder = httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"number":9`) {
		t.Fatalf("occurrence response = %d %s", recorder.Code, recorder.Body.String())
	}
	if reader.occurrenceID != id || reader.occurrenceLimit != 20 || reader.occurrenceCursor != "next" {
		t.Fatalf("unexpected occurrence query: id=%q limit=%d cursor=%q", reader.occurrenceID, reader.occurrenceLimit, reader.occurrenceCursor)
	}
}

func TestServerRequiresCompletedSearchBeforeBulkDeletion(t *testing.T) {
	ids := []string{strings.Repeat("a", 32), strings.Repeat("b", 32)}
	reader := &fakeHistoryReader{
		page: auditstore.Page{
			Records: []auditstore.Summary{{ID: ids[0], PromptPreview: "needle"}},
		},
		matches: auditstore.SearchMatches{
			RecordIDs:   ids,
			Records:     2,
			Occurrences: 7,
		},
	}
	deleter := &fakeHistoryDeleter{
		bulkResult: auditstore.DeleteResult{
			DeletedRecords:     2,
			DeletedOccurrences: 7,
			DeletedSources:     1,
		},
	}
	server := newTestServerWithDeleter(t, reader, deleter)
	now := time.Date(2026, 7, 26, 4, 0, 0, 0, time.UTC)
	server.now = func() time.Time { return now }

	request := httptest.NewRequest(http.MethodGet, "/api/records?limit=25", nil)
	request.SetBasicAuth("admin", testViewerPassword)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK || strings.Contains(recorder.Body.String(), "search_receipt") {
		t.Fatalf("blank search response = %d %s", recorder.Code, recorder.Body.String())
	}

	request = httptest.NewRequest(
		http.MethodGet,
		"/api/records?limit=25&q=needle&kind=chat_completions",
		nil,
	)
	request.SetBasicAuth("admin", testViewerPassword)
	recorder = httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("search response = %d %s", recorder.Code, recorder.Body.String())
	}
	var search recordsResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &search); err != nil {
		t.Fatalf("decode search response: %v", err)
	}
	if search.SearchReceipt == "" || search.SearchReceiptExpiresAt == "" {
		t.Fatalf("completed search did not issue a receipt: %+v", search)
	}

	for _, receipt := range []string{"", search.SearchReceipt + "x"} {
		body, _ := json.Marshal(prepareSearchDeletionRequest{SearchReceipt: receipt})
		request = httptest.NewRequest(http.MethodPost, "/api/search-deletions", bytes.NewReader(body))
		request.SetBasicAuth("admin", testViewerPassword)
		request.Header.Set("Content-Type", "application/json")
		recorder = httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, request)
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("invalid receipt status = %d body=%s", recorder.Code, recorder.Body.String())
		}
	}

	body, _ := json.Marshal(prepareSearchDeletionRequest{SearchReceipt: search.SearchReceipt})
	request = httptest.NewRequest(http.MethodPost, "/api/search-deletions", bytes.NewReader(body))
	request.SetBasicAuth("admin", testViewerPassword)
	request.Header.Set("Content-Type", "application/json")
	recorder = httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("prepare deletion response = %d %s", recorder.Code, recorder.Body.String())
	}
	var plan prepareSearchDeletionResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &plan); err != nil {
		t.Fatalf("decode deletion plan: %v", err)
	}
	if plan.PlanToken == "" ||
		plan.RecordCount != 2 ||
		plan.OccurrenceCount != 7 ||
		plan.Search != "needle" {
		t.Fatalf("unexpected deletion plan: %+v", plan)
	}
	if reader.matchQuery.Search != "needle" ||
		reader.matchQuery.Kind != "chat_completions" ||
		reader.matchMaximum != auditstore.MaxBulkDeleteRecords {
		t.Fatalf("unexpected frozen search query: %+v maximum=%d", reader.matchQuery, reader.matchMaximum)
	}

	request = httptest.NewRequest(
		http.MethodDelete,
		"/api/search-deletions/"+plan.PlanToken,
		nil,
	)
	recorder = httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated planned deletion status = %d", recorder.Code)
	}

	request = httptest.NewRequest(
		http.MethodDelete,
		"/api/search-deletions/"+plan.PlanToken,
		nil,
	)
	request.SetBasicAuth("admin", testViewerPassword)
	recorder = httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK || !slices.Equal(deleter.ids, ids) {
		t.Fatalf(
			"planned deletion response = %d body=%s ids=%v",
			recorder.Code,
			recorder.Body.String(),
			deleter.ids,
		)
	}

	request = httptest.NewRequest(
		http.MethodDelete,
		"/api/search-deletions/"+plan.PlanToken,
		nil,
	)
	request.SetBasicAuth("admin", testViewerPassword)
	recorder = httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("replayed deletion status = %d, want 404", recorder.Code)
	}

	now = now.Add(searchReceiptTTL + time.Second)
	request = httptest.NewRequest(http.MethodPost, "/api/search-deletions", bytes.NewReader(body))
	request.SetBasicAuth("admin", testViewerPassword)
	request.Header.Set("Content-Type", "application/json")
	recorder = httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusGone {
		t.Fatalf("expired receipt status = %d, want 410: %s", recorder.Code, recorder.Body.String())
	}
}

func TestSearchDeletionPlanExpiresBeforeItCanWrite(t *testing.T) {
	reader := &fakeHistoryReader{}
	deleter := &fakeHistoryDeleter{}
	server := newTestServerWithDeleter(t, reader, deleter)
	now := time.Date(2026, 7, 26, 5, 0, 0, 0, time.UTC)
	server.now = func() time.Time { return now }
	plan, err := server.addSearchDeletionPlan(
		auditstore.SearchMatches{
			RecordIDs:   []string{strings.Repeat("c", 32)},
			Records:     1,
			Occurrences: 2,
		},
		now,
	)
	if err != nil {
		t.Fatalf("addSearchDeletionPlan() error = %v", err)
	}
	now = now.Add(searchDeletionPlanTTL + time.Second)
	request := httptest.NewRequest(
		http.MethodDelete,
		"/api/search-deletions/"+plan.token,
		nil,
	)
	request.SetBasicAuth("admin", testViewerPassword)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusGone || len(deleter.ids) != 0 {
		t.Fatalf(
			"expired plan response = %d body=%s deleted_ids=%v",
			recorder.Code,
			recorder.Body.String(),
			deleter.ids,
		)
	}
}

func TestServerRejectsInvalidQueryAndRecordID(t *testing.T) {
	server := newTestServer(t, &fakeHistoryReader{})
	for _, path := range []string{
		"/api/records?limit=101",
		"/api/records?from=not-a-time",
		"/api/records/not-hex",
		"/api/records/" + strings.Repeat("a", 32) + "/occurrences?limit=101",
	} {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.SetBasicAuth("admin", testViewerPassword)
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, request)
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("%s status = %d, want %d", path, recorder.Code, http.StatusBadRequest)
		}
	}
}

func TestServerDeletesRecordThroughAuthenticatedProxy(t *testing.T) {
	id := strings.Repeat("d", 32)
	deleter := &fakeHistoryDeleter{}
	server := newTestServerWithDeleter(t, &fakeHistoryReader{}, deleter)

	request := httptest.NewRequest(http.MethodDelete, "/api/records/"+id, nil)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated deletion status = %d", recorder.Code)
	}

	request = httptest.NewRequest(http.MethodDelete, "/api/records/"+id, nil)
	request.SetBasicAuth("admin", testViewerPassword)
	recorder = httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusNoContent || deleter.id != id {
		t.Fatalf("deletion response = %d deleter id = %q", recorder.Code, deleter.id)
	}

	deleter.err = auditstore.ErrNotFound
	request = httptest.NewRequest(http.MethodDelete, "/api/records/"+id, nil)
	request.SetBasicAuth("admin", testViewerPassword)
	recorder = httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("missing deletion status = %d", recorder.Code)
	}

	deleter.err = auditstore.ErrLegacyArchives
	request = httptest.NewRequest(http.MethodDelete, "/api/records/"+id, nil)
	request.SetBasicAuth("admin", testViewerPassword)
	recorder = httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusConflict {
		t.Fatalf("legacy archive deletion status = %d", recorder.Code)
	}

	deleter.err = errors.New("recorder unavailable")
	request = httptest.NewRequest(http.MethodDelete, "/api/records/"+id, nil)
	request.SetBasicAuth("admin", testViewerPassword)
	recorder = httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("failed deletion status = %d", recorder.Code)
	}
}

func TestServerServesPublicStaticAssets(t *testing.T) {
	server := newTestServer(t, &fakeHistoryReader{})
	request := httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusOK)
	}
	if !strings.Contains(recorder.Header().Get("Content-Type"), "javascript") {
		t.Fatalf("unexpected content type: %q", recorder.Header().Get("Content-Type"))
	}
	if !strings.Contains(recorder.Body.String(), "occurrence_count") &&
		!strings.Contains(recorder.Body.String(), "occurrenceRecordID") {
		t.Fatal("viewer JavaScript does not include the occurrence timeline")
	}
	for _, marker := range []string{
		`method: "DELETE"`,
		`#delete-button`,
		`#confirm-delete-button`,
		`new AbortController()`,
		`state.detailController.abort()`,
		`state.occurrenceController.abort()`,
		`永久删除`,
		`page.search_receipt`,
		`invalidateSearchDeletion()`,
		`/api/search-deletions`,
		`deleteSearchButton.hidden = false`,
	} {
		if !strings.Contains(recorder.Body.String(), marker) {
			t.Fatalf("viewer JavaScript is missing deletion marker %q", marker)
		}
	}

	request = httptest.NewRequest(http.MethodGet, "/", nil)
	request.SetBasicAuth("admin", testViewerPassword)
	recorder = httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK ||
		!strings.Contains(recorder.Body.String(), `id="delete-dialog"`) ||
		!strings.Contains(recorder.Body.String(), `id="delete-button"`) ||
		!strings.Contains(recorder.Body.String(), `id="delete-search-button"`) ||
		!strings.Contains(recorder.Body.String(), `id="delete-search-dialog"`) {
		t.Fatal("viewer page does not include deletion controls")
	}

	request = httptest.NewRequest(http.MethodGet, "/assets/login.js", nil)
	recorder = httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("login asset status = %d, want %d", recorder.Code, http.StatusOK)
	}
	loginScript := recorder.Body.String()
	for _, marker := range []string{
		`showPasswordInput.addEventListener("change"`,
		`event.preventDefault()`,
		`Accept: "application/json"`,
		`passwordInput.focus()`,
	} {
		if !strings.Contains(loginScript, marker) {
			t.Fatalf("login JavaScript is missing %q", marker)
		}
	}
	if strings.Contains(loginScript, "form.reset(") || strings.Contains(loginScript, `passwordInput.value = ""`) {
		t.Fatal("login JavaScript clears submitted credentials")
	}
}

func TestServerTimesOutLongHistoryQueries(t *testing.T) {
	server, err := New(Config{
		Username:      "admin",
		Password:      testViewerPassword,
		SessionKey:    testViewerSessionKey,
		MaxPageSize:   100,
		QueryTimeout:  10 * time.Millisecond,
		DeleteTimeout: time.Second,
		RememberFor:   90 * 24 * time.Hour,
		Deleter:       &fakeHistoryDeleter{},
	}, blockingHistoryReader{})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	id := strings.Repeat("a", 32)
	for _, path := range []string{
		"/api/records?limit=25",
		"/api/overview",
		"/api/records/" + id,
		"/api/records/" + id + "/occurrences",
	} {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.SetBasicAuth("admin", testViewerPassword)
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, request)
		if recorder.Code != http.StatusGatewayTimeout {
			t.Fatalf("%s status = %d, want %d: %s", path, recorder.Code, http.StatusGatewayTimeout, recorder.Body.String())
		}
	}
}

func TestServerHealthReportsUnavailableOnTimeout(t *testing.T) {
	server, err := New(Config{
		Username:      "admin",
		Password:      testViewerPassword,
		SessionKey:    testViewerSessionKey,
		MaxPageSize:   100,
		QueryTimeout:  10 * time.Millisecond,
		DeleteTimeout: time.Second,
		RememberFor:   90 * 24 * time.Hour,
		Deleter:       &fakeHistoryDeleter{},
	}, blockingHistoryReader{})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	request := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d: %s", recorder.Code, http.StatusServiceUnavailable, recorder.Body.String())
	}
}

func newTestServer(t *testing.T, reader HistoryReader) *Server {
	t.Helper()
	return newTestServerWithDeleter(t, reader, &fakeHistoryDeleter{})
}

func newTestServerWithDeleter(t *testing.T, reader HistoryReader, deleter HistoryDeleter) *Server {
	t.Helper()
	server, err := New(Config{
		Username:      "admin",
		Password:      testViewerPassword,
		SessionKey:    testViewerSessionKey,
		MaxPageSize:   100,
		QueryTimeout:  time.Second,
		DeleteTimeout: time.Second,
		RememberFor:   90 * 24 * time.Hour,
		Deleter:       deleter,
	}, reader)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	return server
}

func responseCookie(t *testing.T, recorder *httptest.ResponseRecorder, name string) *http.Cookie {
	t.Helper()
	for _, cookie := range recorder.Result().Cookies() {
		if cookie.Name == name {
			return cookie
		}
	}
	t.Fatalf("response cookie %q was not set", name)
	return nil
}
