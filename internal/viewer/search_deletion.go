package viewer

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"prompt-recorder/internal/auditstore"
)

const (
	searchReceiptTTL              = 15 * time.Minute
	searchDeletionPlanTTL         = 5 * time.Minute
	maxSearchDeletionPlans        = 16
	maxSearchReceiptBytes         = 4096
	maxSearchDeletionRequestBytes = 8 << 10
)

var (
	errSearchReceiptExpired = errors.New("search receipt expired")
	errSearchReceiptInvalid = errors.New("search receipt invalid")
	errSearchPlanExpired    = errors.New("search deletion plan expired")
	errSearchPlanInvalid    = errors.New("search deletion plan invalid")
	errSearchPlanInProgress = errors.New("search deletion plan already in progress")
	errSearchPlanCapacity   = errors.New("too many search deletion plans")
)

type recordsResponse struct {
	Records                []auditstore.Summary `json:"records"`
	NextCursor             string               `json:"next_cursor,omitempty"`
	HasMore                bool                 `json:"has_more"`
	SearchReceipt          string               `json:"search_receipt,omitempty"`
	SearchReceiptExpiresAt string               `json:"search_receipt_expires_at,omitempty"`
}

type signedSearchQuery struct {
	Search string `json:"search"`
	Model  string `json:"model,omitempty"`
	Kind   string `json:"kind,omitempty"`
	FromNS *int64 `json:"from_ns,omitempty"`
	ToNS   *int64 `json:"to_ns,omitempty"`
}

type searchReceiptPayload struct {
	Version   int               `json:"version"`
	ExpiresAt int64             `json:"expires_at"`
	Nonce     string            `json:"nonce"`
	Query     signedSearchQuery `json:"query"`
}

type searchDeletionPlan struct {
	token       string
	recordIDs   []string
	records     uint64
	occurrences uint64
	expiresAt   time.Time
	inProgress  bool
}

type prepareSearchDeletionRequest struct {
	SearchReceipt string `json:"search_receipt"`
}

type prepareSearchDeletionResponse struct {
	PlanToken       string `json:"plan_token,omitempty"`
	RecordCount     uint64 `json:"record_count"`
	OccurrenceCount uint64 `json:"occurrence_count"`
	Search          string `json:"search"`
	ExpiresAt       string `json:"expires_at,omitempty"`
}

func (s *Server) newSearchReceipt(
	query auditstore.Query,
	now time.Time,
) (string, time.Time, error) {
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return "", time.Time{}, err
	}
	expiresAt := now.Add(searchReceiptTTL)
	payload := searchReceiptPayload{
		Version:   1,
		ExpiresAt: expiresAt.Unix(),
		Nonce:     base64.RawURLEncoding.EncodeToString(nonce),
		Query:     signedQuery(query),
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", time.Time{}, err
	}
	encodedPayload := base64.RawURLEncoding.EncodeToString(encoded)
	signature := s.signSearchReceipt(encodedPayload)
	return encodedPayload + "." + signature, expiresAt, nil
}

func (s *Server) parseSearchReceipt(value string, now time.Time) (auditstore.Query, error) {
	if len(value) == 0 || len(value) > maxSearchReceiptBytes {
		return auditstore.Query{}, errSearchReceiptInvalid
	}
	encodedPayload, encodedSignature, ok := strings.Cut(value, ".")
	if !ok || strings.Contains(encodedSignature, ".") {
		return auditstore.Query{}, errSearchReceiptInvalid
	}
	signature, err := base64.RawURLEncoding.DecodeString(encodedSignature)
	if err != nil || len(signature) != sha256.Size {
		return auditstore.Query{}, errSearchReceiptInvalid
	}
	expected, err := base64.RawURLEncoding.DecodeString(s.signSearchReceipt(encodedPayload))
	if err != nil || !hmac.Equal(signature, expected) {
		return auditstore.Query{}, errSearchReceiptInvalid
	}
	encoded, err := base64.RawURLEncoding.DecodeString(encodedPayload)
	if err != nil || len(encoded) > maxSearchReceiptBytes {
		return auditstore.Query{}, errSearchReceiptInvalid
	}
	var payload searchReceiptPayload
	if err := json.Unmarshal(encoded, &payload); err != nil || payload.Version != 1 {
		return auditstore.Query{}, errSearchReceiptInvalid
	}
	if payload.ExpiresAt <= now.Unix() {
		return auditstore.Query{}, errSearchReceiptExpired
	}
	if payload.ExpiresAt > now.Add(searchReceiptTTL+time.Minute).Unix() {
		return auditstore.Query{}, errSearchReceiptInvalid
	}
	nonce, err := base64.RawURLEncoding.DecodeString(payload.Nonce)
	if err != nil || len(nonce) != 16 {
		return auditstore.Query{}, errSearchReceiptInvalid
	}
	query, err := payload.Query.query()
	if err != nil {
		return auditstore.Query{}, errSearchReceiptInvalid
	}
	return query, nil
}

func (s *Server) signSearchReceipt(payload string) string {
	mac := hmac.New(sha256.New, s.sessionKey[:])
	_, _ = mac.Write([]byte("prompt-history-search-receipt-v1\x00"))
	_, _ = mac.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func signedQuery(query auditstore.Query) signedSearchQuery {
	signed := signedSearchQuery{
		Search: strings.TrimSpace(query.Search),
		Model:  strings.TrimSpace(query.Model),
		Kind:   strings.TrimSpace(query.Kind),
	}
	if query.From != nil {
		value := query.From.UTC().UnixNano()
		signed.FromNS = &value
	}
	if query.To != nil {
		value := query.To.UTC().UnixNano()
		signed.ToNS = &value
	}
	return signed
}

func (q signedSearchQuery) query() (auditstore.Query, error) {
	query := auditstore.Query{
		Search: strings.TrimSpace(q.Search),
		Model:  strings.TrimSpace(q.Model),
		Kind:   strings.TrimSpace(q.Kind),
	}
	if query.Search == "" ||
		len(query.Search) > 256 ||
		len(query.Model) > 128 ||
		len(query.Kind) > 64 {
		return auditstore.Query{}, errSearchReceiptInvalid
	}
	if q.FromNS != nil {
		value := time.Unix(0, *q.FromNS).UTC()
		query.From = &value
	}
	if q.ToNS != nil {
		value := time.Unix(0, *q.ToNS).UTC()
		query.To = &value
	}
	if query.From != nil && query.To != nil && query.From.After(*query.To) {
		return auditstore.Query{}, errSearchReceiptInvalid
	}
	return query, nil
}

func (s *Server) handlePrepareSearchDeletion(w http.ResponseWriter, r *http.Request) {
	var request prepareSearchDeletionRequest
	if err := decodeSearchDeletionRequest(w, r, &request); err != nil {
		if errors.Is(err, errRequestTooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "search deletion request is too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "valid search receipt required"})
		return
	}
	query, err := s.parseSearchReceipt(strings.TrimSpace(request.SearchReceipt), s.now())
	if errors.Is(err, errSearchReceiptExpired) {
		writeJSON(w, http.StatusGone, map[string]string{"error": "search expired; run the search again"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "valid search receipt required"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.deleteTimeout)
	defer cancel()
	matches, err := s.reader.FindMatches(ctx, query, auditstore.MaxBulkDeleteRecords)
	if errors.Is(err, auditstore.ErrTooManySearchMatches) {
		writeJSON(
			w,
			http.StatusRequestEntityTooLarge,
			map[string]string{"error": "search matches too many records for one deletion"},
		)
		return
	}
	if errors.Is(err, context.Canceled) {
		return
	}
	if errors.Is(err, context.DeadlineExceeded) {
		writeJSON(w, http.StatusGatewayTimeout, map[string]string{"error": "search deletion preview timed out"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "search deletion preview failed"})
		return
	}
	recordCount := uint64(len(matches.RecordIDs))
	response := prepareSearchDeletionResponse{
		RecordCount:     recordCount,
		OccurrenceCount: matches.Occurrences,
		Search:          query.Search,
	}
	if recordCount == 0 {
		writeJSON(w, http.StatusOK, response)
		return
	}
	plan, err := s.addSearchDeletionPlan(matches, s.now())
	if err != nil {
		if errors.Is(err, errSearchPlanCapacity) {
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many pending search deletions"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "search deletion plan unavailable"})
		return
	}
	response.PlanToken = plan.token
	response.ExpiresAt = plan.expiresAt.UTC().Format(time.RFC3339)
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) handleSearchDeletion(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimSpace(r.PathValue("token"))
	plan, err := s.claimSearchDeletionPlan(token, s.now())
	switch {
	case errors.Is(err, errSearchPlanExpired):
		writeJSON(w, http.StatusGone, map[string]string{"error": "deletion confirmation expired; run the search again"})
		return
	case errors.Is(err, errSearchPlanInProgress):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "search deletion is already running"})
		return
	case err != nil:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "search deletion plan not found"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.deleteTimeout)
	defer cancel()
	result, err := s.deleter.DeleteRecords(ctx, plan.recordIDs)
	if err != nil {
		s.releaseSearchDeletionPlan(plan.token)
		if errors.Is(err, auditstore.ErrLegacyArchives) {
			writeJSON(
				w,
				http.StatusConflict,
				map[string]string{"error": "legacy prompt replicas must be removed before permanent deletion"},
			)
			return
		}
		if errors.Is(err, auditstore.ErrInvalidDeleteSet) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "search deletion plan is invalid"})
			return
		}
		if errors.Is(err, context.Canceled) {
			return
		}
		if errors.Is(err, context.DeadlineExceeded) {
			writeJSON(w, http.StatusGatewayTimeout, map[string]string{"error": "search deletion timed out"})
			return
		}
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "search deletion failed"})
		return
	}
	s.finishSearchDeletionPlan(plan.token)
	s.logger.InfoContext(
		r.Context(),
		"search results permanently deleted",
		"planned_records", plan.records,
		"planned_occurrences", plan.occurrences,
		"deleted_records", result.DeletedRecords,
		"deleted_occurrences", result.DeletedOccurrences,
	)
	writeJSON(w, http.StatusOK, result)
}

var errRequestTooLarge = errors.New("request body too large")

func decodeSearchDeletionRequest(
	w http.ResponseWriter,
	r *http.Request,
	target any,
) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxSearchDeletionRequestBytes)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return errRequestTooLarge
		}
		return err
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return errSearchReceiptInvalid
	}
	return nil
}

func (s *Server) addSearchDeletionPlan(
	matches auditstore.SearchMatches,
	now time.Time,
) (*searchDeletionPlan, error) {
	if len(matches.RecordIDs) == 0 || len(matches.RecordIDs) > auditstore.MaxBulkDeleteRecords {
		return nil, errSearchPlanInvalid
	}
	seen := make(map[string]struct{}, len(matches.RecordIDs))
	for _, id := range matches.RecordIDs {
		if !validRecordID(id) {
			return nil, errSearchPlanInvalid
		}
		if _, exists := seen[id]; exists {
			return nil, errSearchPlanInvalid
		}
		seen[id] = struct{}{}
	}
	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		return nil, err
	}
	plan := &searchDeletionPlan{
		token:       base64.RawURLEncoding.EncodeToString(tokenBytes),
		recordIDs:   append([]string(nil), matches.RecordIDs...),
		records:     uint64(len(matches.RecordIDs)),
		occurrences: matches.Occurrences,
		expiresAt:   now.Add(searchDeletionPlanTTL),
	}
	s.searchPlansMu.Lock()
	defer s.searchPlansMu.Unlock()
	s.pruneSearchDeletionPlansLocked(now)
	if len(s.searchPlans) >= maxSearchDeletionPlans {
		var oldestToken string
		var oldestExpiry time.Time
		for token, existing := range s.searchPlans {
			if existing.inProgress {
				continue
			}
			if oldestToken == "" || existing.expiresAt.Before(oldestExpiry) {
				oldestToken = token
				oldestExpiry = existing.expiresAt
			}
		}
		if oldestToken == "" {
			return nil, errSearchPlanCapacity
		}
		delete(s.searchPlans, oldestToken)
	}
	s.searchPlans[plan.token] = plan
	return plan, nil
}

func (s *Server) claimSearchDeletionPlan(
	token string,
	now time.Time,
) (*searchDeletionPlan, error) {
	if len(token) != 43 {
		return nil, errSearchPlanInvalid
	}
	decoded, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(decoded) != 32 {
		return nil, errSearchPlanInvalid
	}
	s.searchPlansMu.Lock()
	defer s.searchPlansMu.Unlock()
	plan, exists := s.searchPlans[token]
	if exists && !plan.expiresAt.After(now) {
		delete(s.searchPlans, token)
		return nil, errSearchPlanExpired
	}
	s.pruneSearchDeletionPlansLocked(now)
	if !exists {
		return nil, errSearchPlanInvalid
	}
	if plan.inProgress {
		return nil, errSearchPlanInProgress
	}
	plan.inProgress = true
	return plan, nil
}

func (s *Server) releaseSearchDeletionPlan(token string) {
	s.searchPlansMu.Lock()
	if plan := s.searchPlans[token]; plan != nil {
		plan.inProgress = false
	}
	s.searchPlansMu.Unlock()
}

func (s *Server) finishSearchDeletionPlan(token string) {
	s.searchPlansMu.Lock()
	delete(s.searchPlans, token)
	s.searchPlansMu.Unlock()
}

func (s *Server) pruneSearchDeletionPlansLocked(now time.Time) {
	for token, plan := range s.searchPlans {
		if !plan.inProgress && !plan.expiresAt.After(now) {
			delete(s.searchPlans, token)
		}
	}
}
