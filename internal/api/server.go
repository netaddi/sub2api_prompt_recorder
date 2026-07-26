package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"prompt-recorder/internal/auditstore"
)

const (
	safeResult             = "Safety: Safe\nCategories: None"
	maxModelBytes          = 4 << 10
	maxUserAgentBytes      = 8 << 10
	maxBulkDeleteBodyBytes = 4 << 20
)

type Appender interface {
	Append(ctx context.Context, entry auditstore.Entry) (auditstore.AppendResult, error)
	DeleteRecord(ctx context.Context, id string) (auditstore.DeleteResult, error)
	DeleteRecords(ctx context.Context, ids []string) (auditstore.DeleteResult, error)
	Snapshot() auditstore.Snapshot
	Err() error
}

type Config struct {
	AuthToken         string
	AdminToken        string
	ModelID           string
	MaxBodyBytes      int64
	TrustProxyHeaders bool
}

type Server struct {
	authHash          [32]byte
	adminAuthHash     [32]byte
	modelID           string
	maxBodyBytes      int64
	trustProxyHeaders bool
	appender          Appender
	mux               *http.ServeMux
	adminMux          *http.ServeMux
}

type chatRequest struct {
	Model    string        `json:"model"`
	Messages []chatMessage `json:"messages"`
}

type chatMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	canonical  json.RawMessage
	simpleText bool
}

type moderationRequest struct {
	Model string          `json:"model"`
	Input json.RawMessage `json:"input"`
}

type bulkDeleteRequest struct {
	RecordIDs []string `json:"record_ids"`
}

func New(cfg Config, appender Appender) (*Server, error) {
	if len(strings.TrimSpace(cfg.AuthToken)) < 32 {
		return nil, errors.New("auth token must contain at least 32 characters")
	}
	if len(strings.TrimSpace(cfg.AdminToken)) < 32 {
		return nil, errors.New("admin token must contain at least 32 characters")
	}
	authHash := sha256.Sum256([]byte(strings.TrimSpace(cfg.AuthToken)))
	adminAuthHash := sha256.Sum256([]byte(strings.TrimSpace(cfg.AdminToken)))
	if subtle.ConstantTimeCompare(authHash[:], adminAuthHash[:]) == 1 {
		return nil, errors.New("admin token must differ from the ingestion auth token")
	}
	if strings.TrimSpace(cfg.ModelID) == "" {
		return nil, errors.New("model ID is required")
	}
	if len(cfg.ModelID) > maxModelBytes {
		return nil, errors.New("model ID is too large")
	}
	if cfg.MaxBodyBytes <= 0 {
		return nil, errors.New("max body bytes must be positive")
	}
	if appender == nil {
		return nil, errors.New("appender is required")
	}
	s := &Server{
		authHash:          authHash,
		adminAuthHash:     adminAuthHash,
		modelID:           cfg.ModelID,
		maxBodyBytes:      cfg.MaxBodyBytes,
		trustProxyHeaders: cfg.TrustProxyHeaders,
		appender:          appender,
		mux:               http.NewServeMux(),
		adminMux:          http.NewServeMux(),
	}
	s.mux.HandleFunc("GET /healthz", s.handleHealth)
	s.mux.HandleFunc("GET /v1/models", s.requireAuth(s.handleModels))
	s.mux.HandleFunc("POST /v1/chat/completions", s.requireAuth(s.handleChatCompletions))
	s.mux.HandleFunc("POST /v1/moderations", s.requireAuth(s.handleModerations))
	s.mux.HandleFunc("GET /stats", s.requireAuth(s.handleStats))
	s.adminMux.HandleFunc("DELETE /admin/records/{id}", s.requireAdminAuth(s.handleDeleteRecord))
	s.adminMux.HandleFunc("POST /admin/records/bulk-delete", s.requireAdminAuth(s.handleBulkDelete))
	return s, nil
}

func (s *Server) Handler() http.Handler {
	return s.mux
}

func (s *Server) AdminHandler() http.Handler {
	return s.adminMux
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	status := http.StatusOK
	state := "ok"
	if err := s.appender.Err(); err != nil {
		status = http.StatusServiceUnavailable
		state = "storage_error"
	}
	writeJSON(w, status, map[string]any{
		"status": state,
		"model":  s.modelID,
	})
}

func (s *Server) handleModels(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data": []map[string]any{
			{
				"id":       s.modelID,
				"object":   "model",
				"created":  0,
				"owned_by": "local",
			},
		},
	})
}

func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	raw, ok := s.readBody(w, r)
	if !ok {
		return
	}
	var req chatRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON")
		return
	}
	prompt, dedupContentDigest := extractChatPrompt(req.Messages)
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = s.modelID
	}
	if len(model) > maxModelBytes {
		writeAPIError(w, http.StatusBadRequest, "invalid_model", "model is too large")
		return
	}
	entry, err := s.makeEntry("chat_completions", model, prompt, dedupContentDigest, r)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "record_id_failed", "could not create record ID")
		return
	}
	result, err := s.persist(r.Context(), entry)
	if err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "storage_unavailable", "prompt storage is unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":      "chatcmpl-safe-" + result.RecordID,
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"audit": map[string]any{
			"duplicate":        result.Duplicate,
			"occurrence_count": result.OccurrenceCount,
		},
		"choices": []map[string]any{
			{
				"index": 0,
				"message": map[string]any{
					"role":    "assistant",
					"content": safeResult,
				},
				"finish_reason": "stop",
			},
		},
		"usage": map[string]int{
			"prompt_tokens":     0,
			"completion_tokens": 0,
			"total_tokens":      0,
		},
	})
}

func (s *Server) handleModerations(w http.ResponseWriter, r *http.Request) {
	raw, ok := s.readBody(w, r)
	if !ok {
		return
	}
	var req moderationRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON")
		return
	}
	prompt, dedupContentDigest := extractModerationPrompt(req.Input)
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = s.modelID
	}
	if len(model) > maxModelBytes {
		writeAPIError(w, http.StatusBadRequest, "invalid_model", "model is too large")
		return
	}
	entry, err := s.makeEntry("moderations", model, prompt, dedupContentDigest, r)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "record_id_failed", "could not create record ID")
		return
	}
	result, err := s.persist(r.Context(), entry)
	if err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "storage_unavailable", "prompt storage is unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":    "modr-safe-" + result.RecordID,
		"model": model,
		"audit": map[string]any{
			"duplicate":        result.Duplicate,
			"occurrence_count": result.OccurrenceCount,
		},
		"results": []map[string]any{
			{
				"flagged":         false,
				"categories":      map[string]bool{},
				"category_scores": map[string]float64{},
			},
		},
	})
}

func (s *Server) handleStats(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.appender.Snapshot())
}

func (s *Server) handleDeleteRecord(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if !validRecordID(id) {
		writeAPIError(w, http.StatusBadRequest, "invalid_record_id", "record ID is invalid")
		return
	}
	_, err := s.appender.DeleteRecord(r.Context(), id)
	if errors.Is(err, auditstore.ErrLegacyArchives) {
		writeAPIError(
			w,
			http.StatusConflict,
			"legacy_replicas_present",
			"legacy prompt replicas must be removed before permanent deletion",
		)
		return
	}
	if errors.Is(err, auditstore.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "record_not_found", "record was not found")
		return
	}
	if errors.Is(err, context.Canceled) {
		return
	}
	if errors.Is(err, context.DeadlineExceeded) {
		writeAPIError(w, http.StatusGatewayTimeout, "delete_timed_out", "record deletion timed out")
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "delete_failed", "record deletion did not complete")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleBulkDelete(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBulkDeleteBodyBytes)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	var request bulkDeleteRequest
	if err := decoder.Decode(&request); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeAPIError(w, http.StatusRequestEntityTooLarge, "delete_set_too_large", "bulk deletion request is too large")
			return
		}
		writeAPIError(w, http.StatusBadRequest, "invalid_delete_set", "bulk deletion request must be valid JSON")
		return
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		writeAPIError(w, http.StatusBadRequest, "invalid_delete_set", "bulk deletion request must contain one JSON object")
		return
	}
	if len(request.RecordIDs) == 0 || len(request.RecordIDs) > auditstore.MaxBulkDeleteRecords {
		writeAPIError(w, http.StatusBadRequest, "invalid_delete_set", "bulk deletion record IDs are invalid")
		return
	}
	for _, id := range request.RecordIDs {
		if !validRecordID(id) {
			writeAPIError(w, http.StatusBadRequest, "invalid_delete_set", "bulk deletion record IDs are invalid")
			return
		}
	}
	result, err := s.appender.DeleteRecords(r.Context(), request.RecordIDs)
	if errors.Is(err, auditstore.ErrInvalidDeleteSet) ||
		errors.Is(err, auditstore.ErrInvalidRecordID) {
		writeAPIError(w, http.StatusBadRequest, "invalid_delete_set", "bulk deletion record IDs are invalid")
		return
	}
	if errors.Is(err, auditstore.ErrLegacyArchives) {
		writeAPIError(
			w,
			http.StatusConflict,
			"legacy_replicas_present",
			"legacy prompt replicas must be removed before permanent deletion",
		)
		return
	}
	if errors.Is(err, context.Canceled) {
		return
	}
	if errors.Is(err, context.DeadlineExceeded) {
		writeAPIError(w, http.StatusGatewayTimeout, "delete_timed_out", "bulk deletion timed out")
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "delete_failed", "bulk deletion did not complete")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) makeEntry(
	kind string,
	model string,
	prompt string,
	dedupContentDigest string,
	r *http.Request,
) (auditstore.Entry, error) {
	id, err := randomID()
	if err != nil {
		return auditstore.Entry{}, err
	}
	return auditstore.Entry{
		ID:                 id,
		ReceivedAt:         time.Now().UTC(),
		RequestKind:        kind,
		Model:              model,
		Prompt:             prompt,
		DedupContentSHA256: dedupContentDigest,
		RemoteIP:           s.clientIP(r),
		UserAgent:          truncateUTF8(r.UserAgent(), maxUserAgentBytes),
	}, nil
}

func (s *Server) persist(ctx context.Context, entry auditstore.Entry) (auditstore.AppendResult, error) {
	result, err := s.appender.Append(ctx, entry)
	if err != nil {
		return auditstore.AppendResult{}, fmt.Errorf("append prompt record: %w", err)
	}
	return result, nil
}

func (s *Server) readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, s.maxBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeAPIError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body is too large")
			return nil, false
		}
		writeAPIError(w, http.StatusBadRequest, "read_failed", "could not read request body")
		return nil, false
	}
	return raw, true
}

func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return s.requireBearerAuth(s.authHash, "prompt-recorder", next)
}

func (s *Server) requireAdminAuth(next http.HandlerFunc) http.HandlerFunc {
	return s.requireBearerAuth(s.adminAuthHash, "prompt-recorder-admin", next)
}

func (s *Server) requireBearerAuth(
	expected [32]byte,
	realm string,
	next http.HandlerFunc,
) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		header := strings.TrimSpace(r.Header.Get("Authorization"))
		token, ok := strings.CutPrefix(header, "Bearer ")
		provided := sha256.Sum256([]byte(strings.TrimSpace(token)))
		if !ok || subtle.ConstantTimeCompare(provided[:], expected[:]) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+realm+`"`)
			writeAPIError(w, http.StatusUnauthorized, "unauthorized", "valid bearer token required")
			return
		}
		next(w, r)
	}
}

func (s *Server) clientIP(r *http.Request) string {
	if s.trustProxyHeaders {
		if forwarded := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); forwarded != "" {
			first, _, _ := strings.Cut(forwarded, ",")
			if ip := net.ParseIP(strings.TrimSpace(first)); ip != nil {
				return ip.String()
			}
		}
		if realIP := net.ParseIP(strings.TrimSpace(r.Header.Get("X-Real-IP"))); realIP != nil {
			return realIP.String()
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return r.RemoteAddr
}

func (m *chatMessage) UnmarshalJSON(raw []byte) error {
	var wire struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return err
	}
	canonical, err := canonicalJSON(raw)
	if err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	var text string
	simpleText := len(fields) == 2 &&
		strings.TrimSpace(wire.Role) == "user" &&
		decodeJSONString(wire.Content, &text)
	m.Role = wire.Role
	m.Content = append(m.Content[:0], wire.Content...)
	m.canonical = append(m.canonical[:0], canonical...)
	m.simpleText = simpleText
	return nil
}

func extractChatPrompt(messages []chatMessage) (string, string) {
	if len(messages) == 1 && messages[0].simpleText {
		var text string
		_ = json.Unmarshal(messages[0].Content, &text)
		return text, ""
	}
	parts := make([]string, 0, len(messages))
	for _, message := range messages {
		raw := bytes.TrimSpace(message.Content)
		text := ""
		if len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
			text = extractText(message.Content)
			if text == "" {
				text = "[non-text content]"
			}
		}
		role := strings.TrimSpace(message.Role)
		if role == "" {
			role = "unknown"
		}
		parts = append(parts, "["+role+"]\n"+text)
	}
	return strings.Join(parts, "\n\n"), structuredChatDigest(messages)
}

func structuredChatDigest(messages []chatMessage) string {
	canonical := make([]json.RawMessage, len(messages))
	for index := range messages {
		canonical[index] = messages[index].canonical
	}
	encoded, _ := json.Marshal(canonical)
	return structuredDigest("chat-messages-v1", encoded)
}

func extractModerationPrompt(raw json.RawMessage) (string, string) {
	prompt := extractText(raw)
	var simpleText string
	if decodeJSONString(raw, &simpleText) {
		return prompt, ""
	}
	if prompt == "" && len(bytes.TrimSpace(raw)) > 0 &&
		!bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		prompt = "[non-text content]"
	}
	canonical, err := canonicalJSON(raw)
	if err != nil {
		canonical = append([]byte(nil), raw...)
	}
	return prompt, structuredDigest("moderation-input-v1", canonical)
}

func canonicalJSON(raw []byte) ([]byte, error) {
	var value any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	return json.Marshal(value)
}

func decodeJSONString(raw []byte, target *string) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && trimmed[0] == '"' &&
		json.Unmarshal(trimmed, target) == nil
}

func structuredDigest(domain string, canonical []byte) string {
	digest := sha256.New()
	_, _ = digest.Write([]byte(domain))
	_, _ = digest.Write([]byte{0})
	_, _ = digest.Write(canonical)
	return hex.EncodeToString(digest.Sum(nil))
}

func extractText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return ""
	}
	parts := make([]string, 0, 4)
	collectText(value, &parts)
	return strings.Join(parts, "\n")
}

func collectText(value any, parts *[]string) {
	switch typed := value.(type) {
	case string:
		*parts = append(*parts, typed)
	case []any:
		for _, item := range typed {
			collectText(item, parts)
		}
	case map[string]any:
		for _, key := range []string{"text", "content", "input_text"} {
			if item, ok := typed[key]; ok {
				collectText(item, parts)
				return
			}
		}
	}
}

func truncateUTF8(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	value = value[:limit]
	for !utf8.ValidString(value) {
		value = value[:len(value)-1]
	}
	return value
}

func randomID() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(value[:]), nil
}

func validRecordID(value string) bool {
	if len(value) != 32 {
		return false
	}
	for _, current := range value {
		if (current < '0' || current > '9') && (current < 'a' || current > 'f') {
			return false
		}
	}
	return true
}

func writeAPIError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]string{
			"code":    code,
			"message": message,
			"type":    "prompt_recorder_error",
		},
	})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
