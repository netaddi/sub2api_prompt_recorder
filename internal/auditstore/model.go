package auditstore

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"strings"
	"time"
	"unicode/utf8"
)

var (
	ErrClosed               = errors.New("audit store is closed")
	ErrInvalidCursor        = errors.New("history cursor is invalid")
	ErrInvalidDeleteSet     = errors.New("prompt record delete set is invalid")
	ErrInvalidPageSize      = errors.New("history page size is invalid")
	ErrInvalidRecordID      = errors.New("prompt record ID is invalid")
	ErrLegacyArchives       = errors.New("legacy prompt replicas remain")
	ErrNotFound             = errors.New("prompt record not found")
	ErrSearchRequired       = errors.New("a non-empty history search is required")
	ErrStorageBudget        = errors.New("audit store storage budget exhausted")
	ErrTooManySearchMatches = errors.New("history search has too many matches")
)

const (
	maxRequestKindBytes  = 128
	maxModelBytes        = 4 << 10
	maxRemoteIPBytes     = 256
	maxUserAgentBytes    = 8 << 10
	MaxBulkDeleteRecords = 100000
)

type Entry struct {
	ID                 string
	ReceivedAt         time.Time
	RequestKind        string
	Model              string
	Prompt             string
	PromptSHA256       string
	DedupContentSHA256 string
	RemoteIP           string
	UserAgent          string
}

func (e Entry) Validate() error {
	if len(e.ID) != 32 || !isLowerHex(e.ID) {
		return errors.New("entry ID must be 32 lowercase hexadecimal characters")
	}
	if e.ReceivedAt.IsZero() {
		return errors.New("entry timestamp is required")
	}
	if strings.TrimSpace(e.RequestKind) == "" {
		return errors.New("entry request kind is required")
	}
	if len(e.RequestKind) > maxRequestKindBytes {
		return errors.New("entry request kind is too large")
	}
	if len(e.Model) > maxModelBytes {
		return errors.New("entry model is too large")
	}
	if len(e.RemoteIP) > maxRemoteIPBytes {
		return errors.New("entry remote IP is too large")
	}
	if len(e.UserAgent) > maxUserAgentBytes {
		return errors.New("entry user agent is too large")
	}
	if e.PromptSHA256 != "" && (len(e.PromptSHA256) != 64 || !isLowerHex(e.PromptSHA256)) {
		return errors.New("prompt SHA-256 is invalid")
	}
	if e.DedupContentSHA256 != "" &&
		(len(e.DedupContentSHA256) != 64 || !isLowerHex(e.DedupContentSHA256)) {
		return errors.New("dedup content SHA-256 is invalid")
	}
	return nil
}

func (e Entry) PromptDigest() string {
	if e.PromptSHA256 != "" {
		return e.PromptSHA256
	}
	return promptDigest(e.Prompt)
}

func promptDigest(prompt string) string {
	digest := sha256.Sum256([]byte(prompt))
	return hex.EncodeToString(digest[:])
}

func (e Entry) DedupContentDigest() string {
	if e.DedupContentSHA256 != "" {
		return e.DedupContentSHA256
	}
	return e.PromptDigest()
}

func (e Entry) DedupKey() string {
	digest := sha256.New()
	writeHashPart(digest, e.RequestKind)
	writeHashPart(digest, e.Model)
	writeHashPart(digest, e.DedupContentDigest())
	return hex.EncodeToString(digest.Sum(nil))
}

func writeHashPart(digest interface{ Write([]byte) (int, error) }, value string) {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(value)))
	_, _ = digest.Write(length[:])
	_, _ = digest.Write([]byte(value))
}

type AppendResult struct {
	RecordID        string `json:"record_id"`
	OccurrenceCount uint64 `json:"occurrence_count"`
	Duplicate       bool   `json:"duplicate"`
}

type DeleteResult struct {
	DeletedRecords     uint64 `json:"deleted_records"`
	DeletedOccurrences uint64 `json:"deleted_occurrences"`
	DeletedSources     uint64 `json:"deleted_sources"`
}

type Snapshot struct {
	Accepted          uint64 `json:"accepted"`
	Written           uint64 `json:"written"`
	Durable           uint64 `json:"durable"`
	UniqueRecords     uint64 `json:"unique_records"`
	DuplicateRequests uint64 `json:"duplicate_requests"`
	QueuedRecords     int64  `json:"queued_records"`
	QueuedBytes       int64  `json:"queued_bytes"`
	PendingSync       int64  `json:"pending_sync"`
	StoredBytes       int64  `json:"stored_bytes"`
	CurrentFile       string `json:"current_file,omitempty"`
	LastError         string `json:"last_error,omitempty"`
}

type Record struct {
	ID                  string `json:"id"`
	DedupKey            string `json:"dedup_key"`
	FirstSeenAt         string `json:"first_seen_at"`
	LastSeenAt          string `json:"last_seen_at"`
	RequestCount        uint64 `json:"request_count"`
	RetainedOccurrences uint64 `json:"retained_occurrences"`
	RequestKind         string `json:"request_kind"`
	Model               string `json:"model,omitempty"`
	Prompt              string `json:"prompt"`
	PromptBytes         int    `json:"prompt_bytes"`
	PromptRunes         int    `json:"prompt_runes"`
	PromptSHA256        string `json:"prompt_sha256"`
	FirstRemoteIP       string `json:"first_remote_ip,omitempty"`
	FirstUserAgent      string `json:"first_user_agent,omitempty"`
	LatestRemoteIP      string `json:"latest_remote_ip,omitempty"`
	LatestUserAgent     string `json:"latest_user_agent,omitempty"`
}

type Summary struct {
	ID                  string `json:"id"`
	FirstSeenAt         string `json:"first_seen_at"`
	LastSeenAt          string `json:"last_seen_at"`
	RequestCount        uint64 `json:"request_count"`
	RetainedOccurrences uint64 `json:"retained_occurrences"`
	RequestKind         string `json:"request_kind"`
	Model               string `json:"model,omitempty"`
	PromptPreview       string `json:"prompt_preview"`
	PromptBytes         int    `json:"prompt_bytes"`
	PromptRunes         int    `json:"prompt_runes"`
	PromptSHA256        string `json:"prompt_sha256"`
	LatestRemoteIP      string `json:"latest_remote_ip,omitempty"`
	LatestUserAgent     string `json:"latest_user_agent,omitempty"`
	Truncated           bool   `json:"truncated"`
}

type Occurrence struct {
	Number     uint64 `json:"number"`
	ReceivedAt string `json:"received_at"`
	RemoteIP   string `json:"remote_ip,omitempty"`
	UserAgent  string `json:"user_agent,omitempty"`
}

type Query struct {
	Limit  int
	Cursor string
	Search string
	Model  string
	Kind   string
	From   *time.Time
	To     *time.Time
}

type SearchMatches struct {
	RecordIDs   []string
	Records     uint64
	Occurrences uint64
}

type Page struct {
	Records    []Summary `json:"records"`
	NextCursor string    `json:"next_cursor,omitempty"`
	HasMore    bool      `json:"has_more"`
}

type OccurrencePage struct {
	Occurrences []Occurrence `json:"occurrences"`
	NextCursor  string       `json:"next_cursor,omitempty"`
	HasMore     bool         `json:"has_more"`
}

type Overview struct {
	UniqueRecords      uint64 `json:"unique_records"`
	RetainedRequests   uint64 `json:"retained_requests"`
	DuplicateRequests  uint64 `json:"duplicate_requests"`
	DatabaseBytes      int64  `json:"database_bytes"`
	OldestOccurrenceAt string `json:"oldest_occurrence_at,omitempty"`
	NewestOccurrenceAt string `json:"newest_occurrence_at,omitempty"`
}

func preview(value string, limit int) (string, bool) {
	if limit <= 0 || utf8.RuneCountInString(value) <= limit {
		return value, false
	}
	runes := []rune(value)
	return string(runes[:limit]), true
}

func isLowerHex(value string) bool {
	for _, current := range value {
		if (current < '0' || current > '9') && (current < 'a' || current > 'f') {
			return false
		}
	}
	return true
}
