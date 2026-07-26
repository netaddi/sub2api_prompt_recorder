package viewer

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"prompt-recorder/internal/auditstore"
)

const (
	minViewerPasswordLength = 12
	sessionCookieName       = "prompt_history_session"
	browserSessionDuration  = 12 * time.Hour
	loginPageBuildID        = "20260726.3"
	loginFailureWindow      = 5 * time.Minute
	loginFailureLimit       = 20
	loginGlobalWindow       = time.Minute
	loginGlobalLogLimit     = 200
	loginSourceLimit        = 4096
)

//go:embed static/*
var assets embed.FS

type HistoryReader interface {
	List(ctx context.Context, query auditstore.Query) (auditstore.Page, error)
	FindMatches(ctx context.Context, query auditstore.Query, maximum int) (auditstore.SearchMatches, error)
	Get(ctx context.Context, id string) (auditstore.Record, error)
	ListOccurrences(ctx context.Context, id string, limit int, cursor string) (auditstore.OccurrencePage, error)
	Overview(ctx context.Context) (auditstore.Overview, error)
}

type HistoryDeleter interface {
	DeleteRecord(ctx context.Context, id string) error
	DeleteRecords(ctx context.Context, ids []string) (auditstore.DeleteResult, error)
}

type Config struct {
	Username      string
	Password      string
	SessionKey    string
	MaxPageSize   int
	QueryTimeout  time.Duration
	DeleteTimeout time.Duration
	RememberFor   time.Duration
	Deleter       HistoryDeleter
	Logger        *slog.Logger
}

type Server struct {
	usernameHash  [32]byte
	passwordHash  [32]byte
	sessionKey    [32]byte
	maxPageSize   int
	queryTimeout  time.Duration
	deleteTimeout time.Duration
	rememberFor   time.Duration
	reader        HistoryReader
	deleter       HistoryDeleter
	logger        *slog.Logger
	loginLimiter  *loginFailureLimiter
	searchPlansMu sync.Mutex
	searchPlans   map[string]*searchDeletionPlan
	now           func() time.Time
	handler       http.Handler
}

func New(cfg Config, reader HistoryReader) (*Server, error) {
	if strings.TrimSpace(cfg.Username) == "" ||
		len(cfg.Password) < minViewerPasswordLength ||
		len(cfg.SessionKey) < 32 {
		return nil, errors.New("valid viewer credentials are required")
	}
	if cfg.MaxPageSize <= 0 {
		return nil, errors.New("maximum page size must be positive")
	}
	if cfg.QueryTimeout <= 0 {
		return nil, errors.New("query timeout must be positive")
	}
	if cfg.DeleteTimeout <= 0 {
		return nil, errors.New("delete timeout must be positive")
	}
	if cfg.RememberFor < 24*time.Hour || cfg.RememberFor > 10*365*24*time.Hour {
		return nil, errors.New("remember duration must be between one day and ten years")
	}
	if reader == nil {
		return nil, errors.New("history reader is required")
	}
	if cfg.Deleter == nil {
		return nil, errors.New("history deleter is required")
	}
	staticFS, err := fs.Sub(assets, "static")
	if err != nil {
		return nil, err
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	sessionKeyMaterial := "prompt-history-session-signing-v1\x00" + cfg.SessionKey
	s := &Server{
		usernameHash:  sha256.Sum256([]byte(cfg.Username)),
		passwordHash:  sha256.Sum256([]byte(cfg.Password)),
		sessionKey:    sha256.Sum256([]byte(sessionKeyMaterial)),
		maxPageSize:   cfg.MaxPageSize,
		queryTimeout:  cfg.QueryTimeout,
		deleteTimeout: cfg.DeleteTimeout,
		rememberFor:   cfg.RememberFor,
		reader:        reader,
		deleter:       cfg.Deleter,
		logger:        logger,
		loginLimiter:  newLoginFailureLimiter(time.Now),
		searchPlans:   make(map[string]*searchDeletionPlan),
		now:           time.Now,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.Handle("GET /assets/", http.StripPrefix("/assets/", http.FileServer(http.FS(staticFS))))
	mux.HandleFunc("GET /login", s.handleLoginPage)
	mux.HandleFunc("POST /login", s.handleLogin)
	mux.HandleFunc("POST /logout", s.handleLogout)
	mux.HandleFunc("GET /api/overview", s.requireAPIAuthFunc(s.handleOverview))
	mux.HandleFunc("GET /api/records", s.requireAPIAuthFunc(s.handleRecords))
	mux.HandleFunc("GET /api/records/{id}/occurrences", s.requireAPIAuthFunc(s.handleOccurrences))
	mux.HandleFunc("GET /api/records/{id}", s.requireAPIAuthFunc(s.handleRecord))
	mux.HandleFunc("DELETE /api/records/{id}", s.requireAPIAuthFunc(s.handleDeleteRecord))
	mux.HandleFunc("POST /api/search-deletions", s.requireAPIAuthFunc(s.handlePrepareSearchDeletion))
	mux.HandleFunc("DELETE /api/search-deletions/{token}", s.requireAPIAuthFunc(s.handleSearchDeletion))
	mux.HandleFunc("GET /", s.requirePageAuthFunc(s.handleIndex))
	s.handler = s.securityHeaders(mux)
	return s, nil
}

func (s *Server) Handler() http.Handler {
	return s.handler
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), s.queryTimeout)
	defer cancel()
	_, err := s.reader.Overview(ctx)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"status": "history_unavailable",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
	})
}

func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	if s.authorization(r) == authGranted {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	content, err := assets.ReadFile("static/login.html")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "viewer asset unavailable"})
		return
	}
	content = bytes.ReplaceAll(
		content,
		[]byte("{{REMEMBER_DAYS}}"),
		[]byte(strconv.Itoa(int(s.rememberFor/(24*time.Hour)))),
	)
	content = bytes.ReplaceAll(content, []byte("{{LOGIN_BUILD}}"), []byte(loginPageBuildID))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(content)
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	remoteAddr := remoteAddress(r.RemoteAddr)
	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	if err := r.ParseForm(); err != nil {
		if s.rejectRateLimitedLogin(w, r, remoteAddr) {
			return
		}
		failureCount, shouldLog := s.loginLimiter.recordFailure(remoteAddr)
		if shouldLog {
			s.logger.WarnContext(r.Context(), "viewer login rejected",
				"reason", "invalid_form",
				"remote_addr", remoteAddr,
				"user_agent", truncateRunes(r.UserAgent(), 200),
				"failure_count", failureCount,
			)
		}
		s.writeLoginError(w, r, http.StatusBadRequest, "invalid_request")
		return
	}
	username := r.Form.Get("username")
	password := r.Form.Get("password")
	usernameOK, passwordOK := s.credentialMatches(username, password)
	if !usernameOK || !passwordOK {
		if s.rejectRateLimitedLogin(w, r, remoteAddr) {
			return
		}
		failureCount, shouldLog := s.loginLimiter.recordFailure(remoteAddr)
		if shouldLog {
			s.logger.WarnContext(r.Context(), "viewer login rejected",
				"reason", "credentials",
				"remote_addr", remoteAddr,
				"user_agent", truncateRunes(r.UserAgent(), 200),
				"failure_count", failureCount,
				"username_match", usernameOK,
				"username_chars", utf8.RuneCountInString(username),
				"password_chars", utf8.RuneCountInString(password),
				"username_edge_whitespace", strings.TrimSpace(username) != username,
				"password_edge_whitespace", strings.TrimSpace(password) != password,
				"username_non_ascii", utf8.RuneCountInString(username) != len(username),
				"password_non_ascii", utf8.RuneCountInString(password) != len(password),
			)
		}
		s.writeLoginError(w, r, http.StatusUnauthorized, "invalid_credentials")
		return
	}
	s.loginLimiter.reset(remoteAddr)
	remember := r.Form.Get("remember") == "1"
	duration := browserSessionDuration
	if remember {
		duration = s.rememberFor
	}
	expiresAt := time.Now().Add(duration)
	value, err := s.newSessionToken(expiresAt)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "login session unavailable"})
		return
	}
	cookie := &http.Cookie{
		Name:     sessionCookieName,
		Value:    value,
		Path:     "/",
		HttpOnly: true,
		Secure:   r.TLS != nil,
		SameSite: http.SameSiteLaxMode,
	}
	if remember {
		cookie.Expires = expiresAt
		cookie.MaxAge = int(s.rememberFor / time.Second)
	}
	http.SetCookie(w, cookie)
	s.logger.InfoContext(r.Context(), "viewer login accepted",
		"remote_addr", remoteAddr,
		"user_agent", truncateRunes(r.UserAgent(), 200),
		"remember", remember,
	)
	if loginWantsJSON(r) {
		writeJSON(w, http.StatusOK, map[string]string{
			"status":   "ok",
			"redirect": "/",
		})
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) rejectRateLimitedLogin(w http.ResponseWriter, r *http.Request, remoteAddr string) bool {
	allowed, shouldLog := s.loginLimiter.allow(remoteAddr)
	if allowed {
		return false
	}
	if shouldLog {
		s.logger.WarnContext(r.Context(), "viewer login rate limited",
			"remote_addr", remoteAddr,
			"user_agent", truncateRunes(r.UserAgent(), 200),
		)
	}
	w.Header().Set("Retry-After", strconv.Itoa(int(loginFailureWindow/time.Second)))
	s.writeLoginError(w, r, http.StatusTooManyRequests, "too_many_attempts")
	return true
}

func (s *Server) writeLoginError(w http.ResponseWriter, r *http.Request, status int, code string) {
	if loginWantsJSON(r) {
		writeJSON(w, status, map[string]string{"error": code})
		return
	}
	errorValue := "1"
	if status == http.StatusTooManyRequests {
		errorValue = "rate"
	}
	http.Redirect(w, r, "/login?error="+errorValue, http.StatusSeeOther)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   r.TLS != nil,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
		Expires:  time.Unix(1, 0),
	})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	content, err := assets.ReadFile("static/index.html")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "viewer asset unavailable"})
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(content)
}

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), s.queryTimeout)
	defer cancel()
	overview, err := s.reader.Overview(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return
		}
		if errors.Is(err, context.DeadlineExceeded) {
			writeJSON(w, http.StatusGatewayTimeout, map[string]string{"error": "history query timed out"})
			return
		}
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "history unavailable"})
		return
	}
	writeJSON(w, http.StatusOK, overview)
}

func (s *Server) handleRecords(w http.ResponseWriter, r *http.Request) {
	query, err := s.parseQuery(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.queryTimeout)
	defer cancel()
	page, err := s.reader.List(ctx, query)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return
		}
		if errors.Is(err, context.DeadlineExceeded) {
			writeJSON(w, http.StatusGatewayTimeout, map[string]string{"error": "history query timed out"})
			return
		}
		if errors.Is(err, auditstore.ErrInvalidCursor) || errors.Is(err, auditstore.ErrInvalidPageSize) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "history query failed"})
		return
	}
	response := recordsResponse{
		Records:    page.Records,
		NextCursor: page.NextCursor,
		HasMore:    page.HasMore,
	}
	if query.Search != "" && query.Cursor == "" {
		receipt, expiresAt, err := s.newSearchReceipt(query, s.now())
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "search receipt unavailable"})
			return
		}
		response.SearchReceipt = receipt
		response.SearchReceiptExpiresAt = expiresAt.UTC().Format(time.RFC3339)
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) handleRecord(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if !validRecordID(id) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid record ID"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.queryTimeout)
	defer cancel()
	record, err := s.reader.Get(ctx, id)
	if errors.Is(err, auditstore.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "record not found"})
		return
	}
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return
		}
		if errors.Is(err, context.DeadlineExceeded) {
			writeJSON(w, http.StatusGatewayTimeout, map[string]string{"error": "history query timed out"})
			return
		}
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "history query failed"})
		return
	}
	writeJSON(w, http.StatusOK, record)
}

func (s *Server) handleDeleteRecord(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if !validRecordID(id) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid record ID"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.deleteTimeout)
	defer cancel()
	err := s.deleter.DeleteRecord(ctx, id)
	if errors.Is(err, auditstore.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "record not found"})
		return
	}
	if errors.Is(err, auditstore.ErrInvalidRecordID) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid record ID"})
		return
	}
	if errors.Is(err, auditstore.ErrLegacyArchives) {
		writeJSON(
			w,
			http.StatusConflict,
			map[string]string{"error": "legacy prompt replicas must be removed before permanent deletion"},
		)
		return
	}
	if errors.Is(err, context.Canceled) {
		return
	}
	if errors.Is(err, context.DeadlineExceeded) {
		writeJSON(w, http.StatusGatewayTimeout, map[string]string{"error": "record deletion timed out"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "record deletion failed"})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleOccurrences(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if !validRecordID(id) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid record ID"})
		return
	}
	limit := 0
	if rawLimit := strings.TrimSpace(r.URL.Query().Get("limit")); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed <= 0 || parsed > s.maxPageSize {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid page size"})
			return
		}
		limit = parsed
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.queryTimeout)
	defer cancel()
	page, err := s.reader.ListOccurrences(
		ctx,
		id,
		limit,
		strings.TrimSpace(r.URL.Query().Get("cursor")),
	)
	if errors.Is(err, auditstore.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "record not found"})
		return
	}
	if errors.Is(err, auditstore.ErrInvalidCursor) || errors.Is(err, auditstore.ErrInvalidPageSize) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if errors.Is(err, context.Canceled) {
		return
	}
	if errors.Is(err, context.DeadlineExceeded) {
		writeJSON(w, http.StatusGatewayTimeout, map[string]string{"error": "history query timed out"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "history query failed"})
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) parseQuery(r *http.Request) (auditstore.Query, error) {
	values := r.URL.Query()
	query := auditstore.Query{
		Cursor: strings.TrimSpace(values.Get("cursor")),
		Search: strings.TrimSpace(values.Get("q")),
		Model:  strings.TrimSpace(values.Get("model")),
		Kind:   strings.TrimSpace(values.Get("kind")),
	}
	if len(query.Search) > 256 || len(query.Model) > 128 || len(query.Kind) > 64 {
		return auditstore.Query{}, errors.New("filter is too long")
	}
	if rawLimit := strings.TrimSpace(values.Get("limit")); rawLimit != "" {
		limit, err := strconv.Atoi(rawLimit)
		if err != nil || limit <= 0 || limit > s.maxPageSize {
			return auditstore.Query{}, errors.New("invalid page size")
		}
		query.Limit = limit
	}
	if rawFrom := strings.TrimSpace(values.Get("from")); rawFrom != "" {
		parsed, err := time.Parse(time.RFC3339, rawFrom)
		if err != nil {
			return auditstore.Query{}, errors.New("invalid start time")
		}
		query.From = &parsed
	}
	if rawTo := strings.TrimSpace(values.Get("to")); rawTo != "" {
		parsed, err := time.Parse(time.RFC3339, rawTo)
		if err != nil {
			return auditstore.Query{}, errors.New("invalid end time")
		}
		query.To = &parsed
	}
	if query.From != nil && query.To != nil && query.From.After(*query.To) {
		return auditstore.Query{}, errors.New("start time must not be after end time")
	}
	return query, nil
}

func (s *Server) requirePageAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch s.authorization(r) {
		case authGranted:
			next.ServeHTTP(w, r)
		case authRateLimited:
			w.Header().Set("Retry-After", strconv.Itoa(int(loginFailureWindow/time.Second)))
			http.Redirect(w, r, "/login?error=rate", http.StatusSeeOther)
		default:
			http.Redirect(w, r, "/login", http.StatusSeeOther)
		}
	})
}

func (s *Server) requirePageAuthFunc(next http.HandlerFunc) http.HandlerFunc {
	return s.requirePageAuth(next).ServeHTTP
}

func (s *Server) requireAPIAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch s.authorization(r) {
		case authGranted:
			next.ServeHTTP(w, r)
		case authRateLimited:
			w.Header().Set("Retry-After", strconv.Itoa(int(loginFailureWindow/time.Second)))
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many authentication attempts"})
		default:
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication required"})
		}
	})
}

func (s *Server) requireAPIAuthFunc(next http.HandlerFunc) http.HandlerFunc {
	return s.requireAPIAuth(next).ServeHTTP
}

type authResult uint8

const (
	authDenied authResult = iota
	authGranted
	authRateLimited
)

func (s *Server) authorization(r *http.Request) authResult {
	cookie, err := r.Cookie(sessionCookieName)
	if err == nil && s.validSessionToken(cookie.Value, time.Now()) {
		return authGranted
	}

	username, password, ok := r.BasicAuth()
	if !ok {
		return authDenied
	}
	usernameOK, passwordOK := s.credentialMatches(username, password)
	remoteAddr := remoteAddress(r.RemoteAddr)
	if usernameOK && passwordOK {
		s.loginLimiter.reset(remoteAddr)
		return authGranted
	}
	allowed, shouldRateLog := s.loginLimiter.allow(remoteAddr)
	if !allowed {
		if shouldRateLog {
			s.logger.WarnContext(r.Context(), "viewer authentication rate limited",
				"scheme", "basic",
				"remote_addr", remoteAddr,
				"user_agent", truncateRunes(r.UserAgent(), 200),
			)
		}
		return authRateLimited
	}

	failureCount, shouldLog := s.loginLimiter.recordFailure(remoteAddr)
	if shouldLog {
		s.logger.WarnContext(r.Context(), "viewer authentication rejected",
			"scheme", "basic",
			"remote_addr", remoteAddr,
			"user_agent", truncateRunes(r.UserAgent(), 200),
			"failure_count", failureCount,
			"username_match", usernameOK,
			"username_chars", utf8.RuneCountInString(username),
			"password_chars", utf8.RuneCountInString(password),
			"username_edge_whitespace", strings.TrimSpace(username) != username,
			"password_edge_whitespace", strings.TrimSpace(password) != password,
			"username_non_ascii", utf8.RuneCountInString(username) != len(username),
			"password_non_ascii", utf8.RuneCountInString(password) != len(password),
		)
	}
	return authDenied
}

func (s *Server) credentialMatches(username, password string) (bool, bool) {
	usernameHash := sha256.Sum256([]byte(username))
	passwordHash := sha256.Sum256([]byte(password))
	usernameOK := subtle.ConstantTimeCompare(usernameHash[:], s.usernameHash[:])
	passwordOK := subtle.ConstantTimeCompare(passwordHash[:], s.passwordHash[:])
	return usernameOK == 1, passwordOK == 1
}

func (s *Server) newSessionToken(expiresAt time.Time) (string, error) {
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	payload := strings.Join([]string{
		"v1",
		strconv.FormatInt(expiresAt.Unix(), 10),
		base64.RawURLEncoding.EncodeToString(nonce),
	}, ".")
	mac := hmac.New(sha256.New, s.sessionKey[:])
	_, _ = mac.Write([]byte(payload))
	signature := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return payload + "." + signature, nil
}

func (s *Server) validSessionToken(value string, now time.Time) bool {
	if len(value) > 512 {
		return false
	}
	parts := strings.Split(value, ".")
	if len(parts) != 4 || parts[0] != "v1" {
		return false
	}
	expiresUnix, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || expiresUnix <= now.Unix() ||
		expiresUnix > now.Add(s.rememberFor+5*time.Minute).Unix() {
		return false
	}
	nonce, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(nonce) != 16 {
		return false
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[3])
	if err != nil || len(signature) != sha256.Size {
		return false
	}
	payload := strings.Join(parts[:3], ".")
	mac := hmac.New(sha256.New, s.sessionKey[:])
	_, _ = mac.Write([]byte(payload))
	return hmac.Equal(signature, mac.Sum(nil))
}

func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'; object-src 'none'")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		next.ServeHTTP(w, r)
	})
}

func loginWantsJSON(r *http.Request) bool {
	return strings.Contains(strings.ToLower(r.Header.Get("Accept")), "application/json")
}

func remoteAddress(value string) string {
	host, _, err := net.SplitHostPort(value)
	if err == nil {
		return host
	}
	return truncateRunes(value, 128)
}

func truncateRunes(value string, maximum int) string {
	runes := []rune(value)
	if len(runes) <= maximum {
		return value
	}
	return string(runes[:maximum])
}

type loginFailureCounter struct {
	windowStart    time.Time
	count          int
	rateLogEmitted bool
}

type loginFailureLimiter struct {
	mu      sync.Mutex
	now     func() time.Time
	sources map[string]loginFailureCounter
	global  loginFailureCounter
}

func newLoginFailureLimiter(now func() time.Time) *loginFailureLimiter {
	return &loginFailureLimiter{
		now:     now,
		sources: make(map[string]loginFailureCounter),
	}
}

func (l *loginFailureLimiter) allow(source string) (bool, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	l.expireLocked(now)
	sourceCounter := l.sources[source]
	sourceBlocked := sourceCounter.count >= loginFailureLimit
	if !sourceBlocked {
		return true, false
	}

	shouldLog := !sourceCounter.rateLogEmitted
	if shouldLog {
		sourceCounter.rateLogEmitted = true
		l.sources[source] = sourceCounter
	}
	return false, shouldLog
}

func (l *loginFailureLimiter) recordFailure(source string) (int, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	l.expireLocked(now)
	l.global.count++
	if l.global.windowStart.IsZero() {
		l.global.windowStart = now
	}

	counter, tracked := l.sources[source]
	if !tracked && len(l.sources) >= loginSourceLimit {
		return l.global.count, l.global.count <= loginGlobalLogLimit && shouldSampleFailure(l.global.count)
	}
	if counter.windowStart.IsZero() {
		counter.windowStart = now
	}
	counter.count++
	l.sources[source] = counter
	return counter.count, l.global.count <= loginGlobalLogLimit && shouldSampleFailure(counter.count)
}

func (l *loginFailureLimiter) reset(source string) {
	l.mu.Lock()
	delete(l.sources, source)
	l.mu.Unlock()
}

func (l *loginFailureLimiter) expireLocked(now time.Time) {
	if !l.global.windowStart.IsZero() && now.Sub(l.global.windowStart) >= loginGlobalWindow {
		l.global = loginFailureCounter{windowStart: now}
	}
	for source, counter := range l.sources {
		if now.Sub(counter.windowStart) >= loginFailureWindow {
			delete(l.sources, source)
		}
	}
}

func shouldSampleFailure(count int) bool {
	return count <= 3 || count&(count-1) == 0 || count == loginFailureLimit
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

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
