package auditstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"
	_ "modernc.org/sqlite"
)

const (
	schemaVersion       = 3
	secureBaselineKey   = "secure_delete_baseline"
	maxSourceCacheItems = 4096
	maxWALSizeLimit     = 64 << 20
	secureDeleteTimeout = 115 * time.Second
	secureDeleteRetry   = 25 * time.Millisecond
	deleteIDBatchSize   = 500
)

var errWALBusy = errors.New("audit WAL is busy")

type Config struct {
	Path                string
	LegacyArchiveDir    string
	LegacyReplicaMarker string
	QueueCapacity       int
	MaxQueueBytes       int64
	MaxBatchEntries     int
	BatchWindow         time.Duration
	RetentionDays       int
	MaxTotalBytes       int64
	CleanupInterval     time.Duration
	ZstdLevel           int
	PreviewRunes        int
}

type appendRequest struct {
	entries []Entry
	bytes   int64
	result  chan appendResponse
}

type appendResponse struct {
	results []AppendResult
	err     error
}

type deleteRequest struct {
	ids    []string
	result chan deleteResponse
}

type deleteResponse struct {
	result DeleteResult
	err    error
}

type sourceKey struct {
	remoteIP  string
	userAgent string
}

type Store struct {
	cfg     Config
	db      *sql.DB
	lock    *os.File
	encoder *zstd.Encoder
	queue   chan appendRequest
	deletes chan deleteRequest
	done    chan struct{}

	deleteGate sync.RWMutex
	admitMu    sync.RWMutex
	closed     bool
	stopOnce   sync.Once
	closeOnce  sync.Once
	closeErr   error
	sourceIDs  map[sourceKey]int64

	queueBytesMu sync.Mutex
	queueBytes   int64
	queueSpace   chan struct{}

	errMu   sync.RWMutex
	lastErr error

	accepted          atomic.Uint64
	written           atomic.Uint64
	durable           atomic.Uint64
	uniqueRecords     atomic.Uint64
	duplicateRequests atomic.Uint64
	queuedRecords     atomic.Int64
	pendingSync       atomic.Int64
}

func New(cfg Config) (*Store, error) {
	if err := validateConfig(cfg); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(cfg.Path), 0o750); err != nil {
		return nil, fmt.Errorf("create audit database directory: %w", err)
	}
	lock, err := acquireWriterLock(cfg.Path)
	if err != nil {
		return nil, err
	}
	db, err := openDatabase(cfg.Path, false)
	if err != nil {
		releaseWriterLock(lock)
		return nil, err
	}
	if err := configureWriteDatabase(db, cfg.MaxTotalBytes); err != nil {
		_ = db.Close()
		releaseWriterLock(lock)
		return nil, err
	}
	encoder, err := zstd.NewWriter(
		nil,
		zstd.WithEncoderLevel(zstd.EncoderLevelFromZstd(cfg.ZstdLevel)),
		zstd.WithEncoderConcurrency(1),
		zstd.WithEncoderCRC(true),
	)
	if err != nil {
		_ = db.Close()
		releaseWriterLock(lock)
		return nil, fmt.Errorf("create prompt compressor: %w", err)
	}
	store := &Store{
		cfg:        cfg,
		db:         db,
		lock:       lock,
		encoder:    encoder,
		queue:      make(chan appendRequest, cfg.QueueCapacity),
		deletes:    make(chan deleteRequest),
		done:       make(chan struct{}),
		queueSpace: make(chan struct{}),
		sourceIDs:  make(map[sourceKey]int64),
	}
	if err := store.cleanup(context.Background()); err != nil {
		encoder.Close()
		_ = db.Close()
		releaseWriterLock(lock)
		return nil, err
	}
	go store.run()
	return store, nil
}

func acquireWriterLock(databasePath string) (*os.File, error) {
	lockPath := databasePath + ".writer.lock"
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o640)
	if err != nil {
		return nil, fmt.Errorf("open audit writer lock: %w", err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = lock.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, errors.New("another audit database writer is already active")
		}
		return nil, fmt.Errorf("lock audit database writer: %w", err)
	}
	return lock, nil
}

func releaseWriterLock(lock *os.File) error {
	if lock == nil {
		return nil
	}
	unlockErr := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	closeErr := lock.Close()
	if unlockErr != nil {
		unlockErr = fmt.Errorf("unlock audit database writer: %w", unlockErr)
	}
	if closeErr != nil {
		closeErr = fmt.Errorf("close audit database writer lock: %w", closeErr)
	}
	return errors.Join(unlockErr, closeErr)
}

func validateConfig(cfg Config) error {
	if cfg.Path == "" || !filepath.IsAbs(cfg.Path) {
		return errors.New("audit database path must be absolute")
	}
	if cfg.LegacyArchiveDir != "" && !filepath.IsAbs(cfg.LegacyArchiveDir) {
		return errors.New("legacy archive directory must be absolute")
	}
	if cfg.LegacyReplicaMarker != "" && !filepath.IsAbs(cfg.LegacyReplicaMarker) {
		return errors.New("legacy replica marker must be absolute")
	}
	if cfg.QueueCapacity <= 0 || cfg.MaxQueueBytes <= 0 || cfg.MaxBatchEntries <= 0 {
		return errors.New("audit store queue and batch limits must be positive")
	}
	if cfg.BatchWindow <= 0 || cfg.CleanupInterval <= 0 {
		return errors.New("audit store intervals must be positive")
	}
	if cfg.RetentionDays < 0 || cfg.MaxTotalBytes < 0 {
		return errors.New("audit store retention limits cannot be negative")
	}
	if cfg.PreviewRunes <= 0 {
		return errors.New("audit store preview length must be positive")
	}
	return nil
}

func openDatabase(path string, readOnly bool) (*sql.DB, error) {
	return openDatabaseWithOptions(context.Background(), path, readOnly, false)
}

func openReadOnlyDatabase(ctx context.Context, path string, immutable bool) (*sql.DB, error) {
	return openDatabaseWithOptions(ctx, path, true, immutable)
}

func openDatabaseWithOptions(
	ctx context.Context,
	path string,
	readOnly bool,
	immutable bool,
) (*sql.DB, error) {
	mode := "rwc"
	if readOnly {
		mode = "ro"
	}
	dsnURL := &url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
	query := dsnURL.Query()
	query.Set("mode", mode)
	query.Add("_pragma", "busy_timeout(5000)")
	query.Add("_pragma", "foreign_keys(1)")
	if readOnly {
		query.Add("_pragma", "query_only(1)")
	} else {
		query.Add("_pragma", "secure_delete(1)")
	}
	if immutable {
		query.Set("immutable", "1")
	}
	dsnURL.RawQuery = query.Encode()
	db, err := sql.Open("sqlite", dsnURL.String())
	if err != nil {
		return nil, fmt.Errorf("open audit database: %w", err)
	}
	if readOnly {
		db.SetMaxOpenConns(4)
	} else {
		db.SetMaxOpenConns(1)
	}
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("connect to audit database: %w", err)
	}
	if readOnly {
		if err := verifySchema(ctx, db); err != nil {
			_ = db.Close()
			return nil, err
		}
		return db, nil
	}
	if err := initializeDatabase(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := os.Chmod(path, 0o640); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("set audit database permissions: %w", err)
	}
	return db, nil
}

func initializeDatabase(db *sql.DB) error {
	statements := []string{
		`PRAGMA auto_vacuum=INCREMENTAL`,
		`PRAGMA journal_mode=WAL`,
		`PRAGMA synchronous=FULL`,
		`CREATE TABLE IF NOT EXISTS schema_metadata (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL
		) WITHOUT ROWID`,
		`CREATE TABLE IF NOT EXISTS records (
			record_pk INTEGER PRIMARY KEY,
			dedup_key TEXT NOT NULL UNIQUE,
			id TEXT NOT NULL UNIQUE,
			first_seen_ns INTEGER NOT NULL,
			last_seen_ns INTEGER NOT NULL,
			total_count INTEGER NOT NULL CHECK (total_count >= 1),
			retained_count INTEGER NOT NULL CHECK (retained_count >= 1),
			request_kind TEXT NOT NULL,
			model TEXT NOT NULL,
			prompt_zstd BLOB NOT NULL,
			prompt_preview TEXT NOT NULL,
			prompt_bytes INTEGER NOT NULL,
			prompt_runes INTEGER NOT NULL,
			prompt_sha256 TEXT NOT NULL,
			dedup_content_sha256 TEXT NOT NULL,
			first_remote_ip TEXT NOT NULL,
			first_user_agent TEXT NOT NULL,
			latest_remote_ip TEXT NOT NULL,
			latest_user_agent TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS records_last_seen
			ON records(last_seen_ns DESC, dedup_key DESC)`,
		`CREATE INDEX IF NOT EXISTS records_model_kind
			ON records(model, request_kind, last_seen_ns DESC)`,
		`CREATE TABLE IF NOT EXISTS sources (
			source_id INTEGER PRIMARY KEY,
			remote_ip TEXT NOT NULL,
			user_agent TEXT NOT NULL,
			UNIQUE(remote_ip, user_agent)
		)`,
		`CREATE TABLE IF NOT EXISTS occurrences (
			record_pk INTEGER NOT NULL REFERENCES records(record_pk) ON DELETE CASCADE,
			occurrence_no INTEGER NOT NULL CHECK (occurrence_no >= 1),
			received_at_ns INTEGER NOT NULL,
			source_id INTEGER NOT NULL REFERENCES sources(source_id),
			PRIMARY KEY (record_pk, occurrence_no)
		) WITHOUT ROWID`,
		`CREATE INDEX IF NOT EXISTS occurrences_received_at
			ON occurrences(received_at_ns)`,
	}
	for _, statement := range statements {
		if _, err := db.Exec(statement); err != nil {
			return fmt.Errorf("initialize audit database: %w", err)
		}
	}
	if err := migrateSchema(db); err != nil {
		return err
	}
	return verifySchema(context.Background(), db)
}

func migrateSchema(db *sql.DB) error {
	var version int
	err := db.QueryRow(
		`SELECT CAST(value AS INTEGER) FROM schema_metadata WHERE key = 'schema_version'`,
	).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		tx, err := db.Begin()
		if err != nil {
			return fmt.Errorf("begin initial audit schema metadata: %w", err)
		}
		if _, err := tx.Exec(
			`INSERT INTO schema_metadata(key, value) VALUES('schema_version', ?)`,
			schemaVersion,
		); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("write audit schema version: %w", err)
		}
		if _, err := tx.Exec(
			`INSERT INTO schema_metadata(key, value) VALUES(?, '1')`,
			secureBaselineKey,
		); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("write audit secure-delete baseline: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit initial audit schema metadata: %w", err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("read audit schema version for migration: %w", err)
	}
	if version == schemaVersion {
		return nil
	}
	if version != 2 {
		return fmt.Errorf("unsupported audit schema version %d", version)
	}

	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("begin audit schema migration: %w", err)
	}
	if _, err := tx.Exec(
		`ALTER TABLE records
		 ADD COLUMN dedup_content_sha256 TEXT NOT NULL DEFAULT ''`,
	); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("add audit dedup content digest: %w", err)
	}
	if _, err := tx.Exec(
		`UPDATE records SET dedup_content_sha256 = prompt_sha256`,
	); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("backfill audit dedup content digest: %w", err)
	}
	if _, err := tx.Exec(
		`UPDATE schema_metadata SET value = ? WHERE key = 'schema_version'`,
		schemaVersion,
	); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("update audit schema version: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit audit schema migration: %w", err)
	}
	return nil
}

func configureWriteDatabase(db *sql.DB, maxTotalBytes int64) error {
	walSizeLimit := int64(maxWALSizeLimit)
	if maxTotalBytes > 0 && maxTotalBytes/16 < walSizeLimit {
		walSizeLimit = maxTotalBytes / 16
	}
	if walSizeLimit < 64<<10 {
		walSizeLimit = 64 << 10
	}
	for _, statement := range []string{
		`PRAGMA secure_delete=ON`,
		`PRAGMA wal_autocheckpoint=1000`,
		fmt.Sprintf(`PRAGMA journal_size_limit=%d`, walSizeLimit),
	} {
		if _, err := db.Exec(statement); err != nil {
			return fmt.Errorf("configure audit write database: %w", err)
		}
	}
	var secureDelete int
	if err := db.QueryRow(`PRAGMA secure_delete`).Scan(&secureDelete); err != nil {
		return fmt.Errorf("read audit secure-delete mode: %w", err)
	}
	if secureDelete != 1 {
		return errors.New("audit database secure-delete mode is not enabled")
	}
	if err := ensureSecureDeleteBaseline(db); err != nil {
		return err
	}
	return nil
}

func ensureSecureDeleteBaseline(db *sql.DB) error {
	var value string
	err := db.QueryRow(
		`SELECT value FROM schema_metadata WHERE key = ?`,
		secureBaselineKey,
	).Scan(&value)
	if err == nil && value == "1" {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read audit secure-delete baseline: %w", err)
	}
	checkpoint, err := runWALCheckpoint(context.Background(), db, "TRUNCATE")
	if err != nil {
		return fmt.Errorf("checkpoint audit database before secure baseline: %w", err)
	}
	if checkpoint.pinned() {
		return fmt.Errorf("%w: secure baseline requires an unpinned WAL", errWALBusy)
	}
	if _, err := db.Exec(`VACUUM`); err != nil {
		return fmt.Errorf("establish audit secure-delete baseline: %w", err)
	}
	if _, err := db.Exec(
		`INSERT INTO schema_metadata(key, value) VALUES(?, '1')
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		secureBaselineKey,
	); err != nil {
		return fmt.Errorf("record audit secure-delete baseline: %w", err)
	}
	if err := truncateWAL(context.Background(), db); err != nil {
		return fmt.Errorf("checkpoint audit secure-delete baseline: %w", err)
	}
	return nil
}

func verifySchema(ctx context.Context, db *sql.DB) error {
	var version int
	if err := db.QueryRowContext(
		ctx,
		`SELECT CAST(value AS INTEGER) FROM schema_metadata WHERE key = 'schema_version'`,
	).Scan(&version); err != nil {
		return fmt.Errorf("read audit schema version: %w", err)
	}
	if version != schemaVersion {
		return fmt.Errorf("unsupported audit schema version %d", version)
	}
	return nil
}

func (s *Store) Append(ctx context.Context, entry Entry) (AppendResult, error) {
	results, err := s.AppendBatch(ctx, []Entry{entry})
	if err != nil {
		return AppendResult{}, err
	}
	return results[0], nil
}

func (s *Store) AppendBatch(ctx context.Context, entries []Entry) ([]AppendResult, error) {
	if len(entries) == 0 {
		return nil, errors.New("cannot append an empty audit batch")
	}
	size := int64(0)
	copied := make([]Entry, len(entries))
	for index, entry := range entries {
		if err := entry.Validate(); err != nil {
			return nil, fmt.Errorf("validate audit entry %d: %w", index, err)
		}
		actualDigest := promptDigest(entry.Prompt)
		if entry.PromptSHA256 != "" && entry.PromptSHA256 != actualDigest {
			return nil, fmt.Errorf("validate audit entry %d: prompt SHA-256 does not match prompt body", index)
		}
		entry.PromptSHA256 = actualDigest
		entry.ReceivedAt = entry.ReceivedAt.UTC()
		copied[index] = entry
		size += int64(len(entry.Prompt) + len(entry.Model) + len(entry.RequestKind) + len(entry.RemoteIP) + len(entry.UserAgent) + 128)
	}
	if size > s.cfg.MaxQueueBytes {
		return nil, fmt.Errorf("%w: batch needs %d bytes but queue limit is %d", ErrStorageBudget, size, s.cfg.MaxQueueBytes)
	}
	if err := s.reserveQueueBytes(ctx, size); err != nil {
		return nil, err
	}
	request := appendRequest{
		entries: copied,
		bytes:   size,
		result:  make(chan appendResponse, 1),
	}

	s.deleteGate.RLock()
	defer s.deleteGate.RUnlock()
	s.admitMu.RLock()
	if s.closed {
		s.admitMu.RUnlock()
		s.releaseQueueBytes(size)
		return nil, s.closedError()
	}
	select {
	case s.queue <- request:
		s.accepted.Add(uint64(len(copied)))
		s.queuedRecords.Add(int64(len(copied)))
		s.admitMu.RUnlock()
	case <-ctx.Done():
		s.admitMu.RUnlock()
		s.releaseQueueBytes(size)
		return nil, ctx.Err()
	case <-s.done:
		s.admitMu.RUnlock()
		s.releaseQueueBytes(size)
		return nil, s.closedError()
	}

	select {
	case response := <-request.result:
		return response.results, response.err
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.done:
		select {
		case response := <-request.result:
			return response.results, response.err
		default:
			return nil, s.closedError()
		}
	}
}

func (s *Store) DeleteRecord(ctx context.Context, id string) (DeleteResult, error) {
	if len(id) != 32 || !isLowerHex(id) {
		return DeleteResult{}, ErrInvalidRecordID
	}
	result, err := s.deleteRecords(ctx, []string{id})
	if err == nil && result.DeletedRecords == 0 {
		return DeleteResult{}, ErrNotFound
	}
	return result, err
}

func (s *Store) DeleteRecords(ctx context.Context, ids []string) (DeleteResult, error) {
	if len(ids) == 0 || len(ids) > MaxBulkDeleteRecords {
		return DeleteResult{}, ErrInvalidDeleteSet
	}
	unique := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if len(id) != 32 || !isLowerHex(id) {
			return DeleteResult{}, ErrInvalidRecordID
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	return s.deleteRecords(ctx, unique)
}

func (s *Store) deleteRecords(ctx context.Context, ids []string) (DeleteResult, error) {
	if err := s.ensureNoLegacyArchives(); err != nil {
		return DeleteResult{}, err
	}
	request := deleteRequest{
		ids:    append([]string(nil), ids...),
		result: make(chan deleteResponse, 1),
	}

	s.deleteGate.Lock()
	defer s.deleteGate.Unlock()
	s.admitMu.RLock()
	if s.closed {
		s.admitMu.RUnlock()
		return DeleteResult{}, s.closedError()
	}
	select {
	case s.deletes <- request:
		s.admitMu.RUnlock()
	case <-ctx.Done():
		s.admitMu.RUnlock()
		return DeleteResult{}, ctx.Err()
	case <-s.done:
		s.admitMu.RUnlock()
		return DeleteResult{}, s.closedError()
	}

	select {
	case response := <-request.result:
		return response.result, response.err
	case <-ctx.Done():
		return DeleteResult{}, ctx.Err()
	case <-s.done:
		select {
		case response := <-request.result:
			return response.result, response.err
		default:
			return DeleteResult{}, s.closedError()
		}
	}
}

func (s *Store) ensureNoLegacyArchives() error {
	if s.cfg.LegacyReplicaMarker != "" {
		_, err := os.Lstat(s.cfg.LegacyReplicaMarker)
		if err == nil {
			return ErrLegacyArchives
		}
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("inspect legacy replica marker: %w", err)
		}
	}
	if s.cfg.LegacyArchiveDir == "" {
		return nil
	}
	entries, err := os.ReadDir(s.cfg.LegacyArchiveDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect legacy prompt archives: %w", err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".jsonl.zst") ||
			strings.HasSuffix(entry.Name(), ".jsonl.zst.partial") {
			return ErrLegacyArchives
		}
	}
	return nil
}

func (s *Store) Close(ctx context.Context) error {
	s.stopAdmissions()
	select {
	case <-s.done:
		s.closeOnce.Do(func() {
			checkpointErr := truncateWAL(ctx, s.db)
			if errors.Is(checkpointErr, errWALBusy) {
				checkpointErr = nil
			}
			encoderErr := s.encoder.Close()
			databaseErr := s.db.Close()
			lockErr := releaseWriterLock(s.lock)
			s.lock = nil
			if checkpointErr != nil {
				checkpointErr = fmt.Errorf("checkpoint audit database before close: %w", checkpointErr)
			}
			if encoderErr != nil {
				encoderErr = fmt.Errorf("close prompt compressor: %w", encoderErr)
			}
			if databaseErr != nil {
				databaseErr = fmt.Errorf("close audit database: %w", databaseErr)
			}
			s.closeErr = errors.Join(checkpointErr, encoderErr, databaseErr, lockErr)
		})
		return errors.Join(s.Err(), s.closeErr)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Store) Err() error {
	s.errMu.RLock()
	defer s.errMu.RUnlock()
	return s.lastErr
}

func (s *Store) Done() <-chan struct{} {
	return s.done
}

func (s *Store) Snapshot() Snapshot {
	lastError := ""
	if err := s.Err(); err != nil {
		lastError = err.Error()
	}
	return Snapshot{
		Accepted:          s.accepted.Load(),
		Written:           s.written.Load(),
		Durable:           s.durable.Load(),
		UniqueRecords:     s.uniqueRecords.Load(),
		DuplicateRequests: s.duplicateRequests.Load(),
		QueuedRecords:     s.queuedRecords.Load(),
		QueuedBytes:       s.currentQueueBytes(),
		PendingSync:       s.pendingSync.Load(),
		StoredBytes:       databaseFilesSize(s.cfg.Path),
		CurrentFile:       filepath.Base(s.cfg.Path),
		LastError:         lastError,
	}
}

func (s *Store) run() {
	defer close(s.done)
	cleanupTicker := time.NewTicker(s.cfg.CleanupInterval)
	defer cleanupTicker.Stop()
	for {
		select {
		case first, ok := <-s.queue:
			if !ok {
				return
			}
			requests, queueClosed := s.collectBatch(first)
			if err := s.commitRequests(requests); err != nil {
				if errors.Is(err, ErrStorageBudget) {
					for _, request := range requests {
						s.finishRequest(request, appendResponse{err: err})
					}
					if queueClosed {
						return
					}
					continue
				}
				s.fail(err, requests)
				return
			}
			if queueClosed {
				return
			}
		case request := <-s.deletes:
			if queueClosed, err := s.flushQueuedAppends(); err != nil {
				request.result <- deleteResponse{err: err}
				s.fail(err, nil)
				return
			} else if queueClosed {
				request.result <- deleteResponse{err: ErrClosed}
				return
			}
			result, err := s.deleteRecordSet(request.ids)
			request.result <- deleteResponse{result: result, err: err}
		case <-cleanupTicker.C:
			if err := s.cleanup(context.Background()); err != nil {
				if errors.Is(err, ErrStorageBudget) {
					continue
				}
				s.fail(err, nil)
				return
			}
		}
	}
}

func (s *Store) flushQueuedAppends() (bool, error) {
	for {
		select {
		case first, ok := <-s.queue:
			if !ok {
				return true, nil
			}
			requests, queueClosed := s.collectAvailableBatch(first)
			if err := s.commitRequests(requests); err != nil {
				for _, request := range requests {
					s.finishRequest(request, appendResponse{err: err})
				}
				if errors.Is(err, ErrStorageBudget) {
					if queueClosed {
						return true, nil
					}
					continue
				}
				return queueClosed, err
			}
			if queueClosed {
				return true, nil
			}
		default:
			return false, nil
		}
	}
}

func (s *Store) collectAvailableBatch(first appendRequest) ([]appendRequest, bool) {
	requests := []appendRequest{first}
	entryCount := len(first.entries)
	for entryCount < s.cfg.MaxBatchEntries {
		select {
		case request, ok := <-s.queue:
			if !ok {
				return requests, true
			}
			requests = append(requests, request)
			entryCount += len(request.entries)
		default:
			return requests, false
		}
	}
	return requests, false
}

func (s *Store) collectBatch(first appendRequest) ([]appendRequest, bool) {
	requests := []appendRequest{first}
	entryCount := len(first.entries)
	timer := time.NewTimer(s.cfg.BatchWindow)
	defer timer.Stop()
	for entryCount < s.cfg.MaxBatchEntries {
		select {
		case request, ok := <-s.queue:
			if !ok {
				return requests, true
			}
			requests = append(requests, request)
			entryCount += len(request.entries)
		case <-timer.C:
			return requests, false
		}
	}
	return requests, false
}

func (s *Store) commitRequests(requests []appendRequest) error {
	if err := s.ensureWriteCapacity(context.Background(), requests); err != nil {
		return err
	}
	totalEntries := 0
	for _, request := range requests {
		totalEntries += len(request.entries)
	}
	s.pendingSync.Add(int64(totalEntries))
	defer s.pendingSync.Add(-int64(totalEntries))

	tx, err := s.db.BeginTx(context.Background(), nil)
	if err != nil {
		return fmt.Errorf("begin audit transaction: %w", err)
	}
	allResults := make([][]AppendResult, len(requests))
	pendingSources := make(map[sourceKey]int64)
	unique := uint64(0)
	duplicates := uint64(0)
	for requestIndex, request := range requests {
		results := make([]AppendResult, len(request.entries))
		for entryIndex, entry := range request.entries {
			result, err := s.appendEntry(tx, entry, pendingSources)
			if err != nil {
				_ = tx.Rollback()
				return err
			}
			results[entryIndex] = result
			if result.Duplicate {
				duplicates++
			} else {
				unique++
			}
		}
		allResults[requestIndex] = results
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit audit transaction: %w", err)
	}
	if len(s.sourceIDs)+len(pendingSources) > maxSourceCacheItems {
		clear(s.sourceIDs)
	}
	for key, id := range pendingSources {
		s.sourceIDs[key] = id
	}
	s.written.Add(uint64(totalEntries))
	s.durable.Add(uint64(totalEntries))
	s.uniqueRecords.Add(unique)
	s.duplicateRequests.Add(duplicates)
	for index, request := range requests {
		s.finishRequest(request, appendResponse{results: allResults[index]})
	}
	return nil
}

func (s *Store) ensureWriteCapacity(ctx context.Context, requests []appendRequest) error {
	if s.cfg.MaxTotalBytes == 0 {
		return nil
	}
	estimatedGrowth := int64(4 << 20)
	for _, request := range requests {
		estimatedGrowth += request.bytes * 4
		for _, entry := range request.entries {
			estimatedGrowth += int64(s.encoder.MaxEncodedSize(len(entry.Prompt))) + 128<<10
		}
	}
	if estimatedGrowth >= s.cfg.MaxTotalBytes {
		return fmt.Errorf(
			"%w: request batch needs up to %d bytes but storage limit is %d",
			ErrStorageBudget,
			estimatedGrowth,
			s.cfg.MaxTotalBytes,
		)
	}
	used := databaseFilesSize(s.cfg.Path)
	if used <= s.cfg.MaxTotalBytes-estimatedGrowth {
		return nil
	}
	if err := s.cleanupToLimit(ctx, s.cfg.MaxTotalBytes-estimatedGrowth); err != nil &&
		!errors.Is(err, ErrStorageBudget) {
		return err
	}
	used = databaseFilesSize(s.cfg.Path)
	if used > s.cfg.MaxTotalBytes-estimatedGrowth {
		return fmt.Errorf(
			"%w: database uses %d bytes and the next batch may need %d bytes",
			ErrStorageBudget,
			used,
			estimatedGrowth,
		)
	}
	return nil
}

func (s *Store) appendEntry(
	tx *sql.Tx,
	entry Entry,
	pendingSources map[sourceKey]int64,
) (AppendResult, error) {
	key := entry.DedupKey()
	sourceID, err := s.resolveSource(tx, entry, pendingSources)
	if err != nil {
		return AppendResult{}, err
	}
	var recordPK int64
	var recordID string
	var totalCount uint64
	err = tx.QueryRow(
		`SELECT record_pk, id, total_count FROM records WHERE dedup_key = ?`,
		key,
	).Scan(&recordPK, &recordID, &totalCount)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		promptDigest := entry.PromptDigest()
		compressed := s.encoder.EncodeAll([]byte(entry.Prompt), nil)
		promptPreview, _ := preview(entry.Prompt, s.cfg.PreviewRunes)
		receivedAt := entry.ReceivedAt.UnixNano()
		result, err := tx.Exec(
			`INSERT INTO records(
				dedup_key, id, first_seen_ns, last_seen_ns, total_count, retained_count,
				request_kind, model, prompt_zstd, prompt_preview, prompt_bytes, prompt_runes,
				prompt_sha256, dedup_content_sha256,
				first_remote_ip, first_user_agent, latest_remote_ip, latest_user_agent
			) VALUES(?, ?, ?, ?, 1, 1, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			key,
			entry.ID,
			receivedAt,
			receivedAt,
			entry.RequestKind,
			entry.Model,
			compressed,
			promptPreview,
			len(entry.Prompt),
			utf8.RuneCountInString(entry.Prompt),
			promptDigest,
			entry.DedupContentDigest(),
			entry.RemoteIP,
			entry.UserAgent,
			entry.RemoteIP,
			entry.UserAgent,
		)
		if err != nil {
			return AppendResult{}, fmt.Errorf("insert unique prompt record: %w", err)
		}
		recordPK, err = result.LastInsertId()
		if err != nil {
			return AppendResult{}, fmt.Errorf("read unique prompt internal ID: %w", err)
		}
		recordID = entry.ID
		totalCount = 1
	case err != nil:
		return AppendResult{}, fmt.Errorf("look up prompt dedup key: %w", err)
	default:
		totalCount++
		receivedAt := entry.ReceivedAt.UnixNano()
		if _, err := tx.Exec(
			`UPDATE records SET
					total_count = ?,
					retained_count = retained_count + 1,
					first_seen_ns = CASE WHEN ? < first_seen_ns THEN ? ELSE first_seen_ns END,
					first_remote_ip = CASE WHEN ? < first_seen_ns THEN ? ELSE first_remote_ip END,
					first_user_agent = CASE WHEN ? < first_seen_ns THEN ? ELSE first_user_agent END,
					last_seen_ns = CASE WHEN ? >= last_seen_ns THEN ? ELSE last_seen_ns END,
					latest_remote_ip = CASE WHEN ? >= last_seen_ns THEN ? ELSE latest_remote_ip END,
					latest_user_agent = CASE WHEN ? >= last_seen_ns THEN ? ELSE latest_user_agent END
				 WHERE dedup_key = ?`,
			totalCount,
			receivedAt,
			receivedAt,
			receivedAt,
			entry.RemoteIP,
			receivedAt,
			entry.UserAgent,
			receivedAt,
			receivedAt,
			receivedAt,
			entry.RemoteIP,
			receivedAt,
			entry.UserAgent,
			key,
		); err != nil {
			return AppendResult{}, fmt.Errorf("update duplicate prompt record: %w", err)
		}
	}
	if _, err := tx.Exec(
		`INSERT INTO occurrences(
			record_pk, occurrence_no, received_at_ns, source_id
		) VALUES(?, ?, ?, ?)`,
		recordPK,
		totalCount,
		entry.ReceivedAt.UnixNano(),
		sourceID,
	); err != nil {
		return AppendResult{}, fmt.Errorf("insert prompt occurrence: %w", err)
	}
	return AppendResult{
		RecordID:        recordID,
		OccurrenceCount: totalCount,
		Duplicate:       totalCount > 1,
	}, nil
}

func (s *Store) resolveSource(
	tx *sql.Tx,
	entry Entry,
	pending map[sourceKey]int64,
) (int64, error) {
	key := sourceKey{remoteIP: entry.RemoteIP, userAgent: entry.UserAgent}
	if id, ok := pending[key]; ok {
		return id, nil
	}
	if id, ok := s.sourceIDs[key]; ok {
		return id, nil
	}
	if _, err := tx.Exec(
		`INSERT INTO sources(remote_ip, user_agent) VALUES(?, ?)
		 ON CONFLICT(remote_ip, user_agent) DO NOTHING`,
		entry.RemoteIP,
		entry.UserAgent,
	); err != nil {
		return 0, fmt.Errorf("insert prompt request source: %w", err)
	}
	var sourceID int64
	if err := tx.QueryRow(
		`SELECT source_id FROM sources WHERE remote_ip = ? AND user_agent = ?`,
		entry.RemoteIP,
		entry.UserAgent,
	).Scan(&sourceID); err != nil {
		return 0, fmt.Errorf("read prompt request source: %w", err)
	}
	pending[key] = sourceID
	return sourceID, nil
}

func (s *Store) deleteRecordSet(ids []string) (DeleteResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), secureDeleteTimeout)
	defer cancel()

	if err := s.ensureNoLegacyArchives(); err != nil {
		return DeleteResult{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return DeleteResult{}, fmt.Errorf("begin prompt record deletion: %w", err)
	}
	var recordCount uint64
	var retainedCount uint64
	for start := 0; start < len(ids); start += deleteIDBatchSize {
		end := min(start+deleteIDBatchSize, len(ids))
		batch := ids[start:end]
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(batch)), ",")
		args := make([]any, len(batch))
		for index, id := range batch {
			args[index] = id
		}
		var batchRecords uint64
		var batchOccurrences uint64
		err = tx.QueryRowContext(
			ctx,
			`SELECT COUNT(*), COALESCE(SUM(retained_count), 0)
			 FROM records
			 WHERE id IN (`+placeholders+`)`,
			args...,
		).Scan(&batchRecords, &batchOccurrences)
		if err != nil {
			_ = tx.Rollback()
			return DeleteResult{}, fmt.Errorf("count prompt records for deletion: %w", err)
		}
		result, err := tx.ExecContext(
			ctx,
			`DELETE FROM records WHERE id IN (`+placeholders+`)`,
			args...,
		)
		if err != nil {
			_ = tx.Rollback()
			return DeleteResult{}, fmt.Errorf("delete prompt records: %w", err)
		}
		deletedRecords, err := result.RowsAffected()
		if err != nil {
			_ = tx.Rollback()
			return DeleteResult{}, fmt.Errorf("count deleted prompt record set: %w", err)
		}
		if uint64(deletedRecords) != batchRecords {
			_ = tx.Rollback()
			return DeleteResult{}, errors.New("prompt bulk deletion count changed within one transaction")
		}
		recordCount += batchRecords
		retainedCount += batchOccurrences
	}
	if recordCount == 0 {
		_ = tx.Rollback()
		if checkpointErr := s.truncateWALUntilAvailable(ctx); checkpointErr != nil {
			return DeleteResult{}, checkpointErr
		}
		return DeleteResult{}, nil
	}
	sourceResult, err := tx.ExecContext(
		ctx,
		`DELETE FROM sources
		 WHERE NOT EXISTS (
			SELECT 1 FROM occurrences WHERE occurrences.source_id = sources.source_id
		 )`,
	)
	if err != nil {
		_ = tx.Rollback()
		return DeleteResult{}, fmt.Errorf("delete unreferenced prompt sources: %w", err)
	}
	deletedSources, err := sourceResult.RowsAffected()
	if err != nil {
		_ = tx.Rollback()
		return DeleteResult{}, fmt.Errorf("count deleted prompt sources: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return DeleteResult{}, fmt.Errorf("commit prompt record set deletion: %w", err)
	}
	clear(s.sourceIDs)

	if _, err := s.db.ExecContext(ctx, `PRAGMA incremental_vacuum(10000)`); err != nil {
		return DeleteResult{}, fmt.Errorf("reclaim pages after prompt record set deletion: %w", err)
	}
	if err := s.truncateWALUntilAvailable(ctx); err != nil {
		return DeleteResult{}, err
	}
	return DeleteResult{
		DeletedRecords:     recordCount,
		DeletedOccurrences: retainedCount,
		DeletedSources:     uint64(deletedSources),
	}, nil
}

func (s *Store) truncateWALUntilAvailable(ctx context.Context) error {
	for {
		err := truncateWAL(ctx, s.db)
		if err == nil {
			return nil
		}
		if !errors.Is(err, errWALBusy) {
			return fmt.Errorf("securely truncate audit WAL: %w", err)
		}
		timer := time.NewTimer(secureDeleteRetry)
		select {
		case <-timer.C:
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return fmt.Errorf("securely truncate audit WAL: %w", ctx.Err())
		}
	}
}

func (s *Store) cleanup(ctx context.Context) error {
	return s.cleanupToLimit(ctx, s.cfg.MaxTotalBytes)
}

func (s *Store) cleanupToLimit(ctx context.Context, maxTotalBytes int64) error {
	defer clear(s.sourceIDs)
	if s.cfg.RetentionDays > 0 {
		cutoff := time.Now().UTC().Add(-time.Duration(s.cfg.RetentionDays) * 24 * time.Hour).UnixNano()
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin audit retention cleanup: %w", err)
		}
		if _, err := tx.Exec(`DELETE FROM occurrences WHERE received_at_ns < ?`, cutoff); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("delete expired prompt occurrences: %w", err)
		}
		if err := reconcileRecords(tx); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit audit retention cleanup: %w", err)
		}
	}
	checkpointPinned, err := s.reclaimDatabaseSpace(ctx)
	if err != nil {
		return err
	}
	if maxTotalBytes > 0 {
		for {
			logicalBytes, err := logicalDatabaseSize(s.db)
			if err != nil {
				return err
			}
			physicalBytes := databaseFilesSize(s.cfg.Path)
			if logicalBytes <= maxTotalBytes && physicalBytes <= maxTotalBytes {
				break
			}
			if checkpointPinned && physicalBytes > maxTotalBytes {
				return fmt.Errorf(
					"%w: database uses %d physical bytes while WAL readers prevent reclamation",
					ErrStorageBudget,
					physicalBytes,
				)
			}
			used := max(logicalBytes, physicalBytes)
			var occurrenceCount int64
			if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM occurrences`).Scan(&occurrenceCount); err != nil {
				return fmt.Errorf("count prompt occurrences for size cleanup: %w", err)
			}
			if occurrenceCount == 0 {
				return fmt.Errorf("%w: database uses %d bytes but no history can be removed", ErrStorageBudget, used)
			}
			deleteLimit := max(int64(1), min(int64(1000), occurrenceCount/100))
			tx, err := s.db.BeginTx(ctx, nil)
			if err != nil {
				return fmt.Errorf("begin audit size cleanup: %w", err)
			}
			result, err := tx.Exec(
				`DELETE FROM occurrences
				 WHERE (record_pk, occurrence_no) IN (
					SELECT record_pk, occurrence_no
					FROM occurrences
					ORDER BY received_at_ns ASC
					LIMIT ?
				 )`,
				deleteLimit,
			)
			if err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("delete oldest prompt occurrences: %w", err)
			}
			deleted, err := result.RowsAffected()
			if err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("count deleted prompt occurrences: %w", err)
			}
			if deleted == 0 {
				_ = tx.Rollback()
				return fmt.Errorf("%w: database uses %d bytes but no history can be removed", ErrStorageBudget, used)
			}
			if err := reconcileRecords(tx); err != nil {
				_ = tx.Rollback()
				return err
			}
			if err := tx.Commit(); err != nil {
				return fmt.Errorf("commit audit size cleanup: %w", err)
			}
			checkpointPinned, err = s.reclaimDatabaseSpace(ctx)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) reclaimDatabaseSpace(ctx context.Context) (bool, error) {
	if _, err := s.db.Exec(`PRAGMA incremental_vacuum(10000)`); err != nil {
		return false, fmt.Errorf("reclaim audit database pages: %w", err)
	}
	checkpoint, err := runWALCheckpoint(ctx, s.db, "PASSIVE")
	if err != nil {
		return false, fmt.Errorf("checkpoint audit database: %w", err)
	}
	if checkpoint.pinned() {
		return true, nil
	}
	checkpoint, err = runWALCheckpoint(ctx, s.db, "TRUNCATE")
	if err != nil {
		return false, fmt.Errorf("truncate audit WAL: %w", err)
	}
	return checkpoint.pinned(), nil
}

func reconcileRecords(tx *sql.Tx) error {
	if _, err := tx.Exec(
		`DELETE FROM records
		 WHERE NOT EXISTS (
			SELECT 1 FROM occurrences WHERE occurrences.record_pk = records.record_pk
		 )`,
	); err != nil {
		return fmt.Errorf("delete unreferenced prompt records: %w", err)
	}
	if _, err := tx.Exec(
		`UPDATE records
		 SET retained_count = (
			SELECT COUNT(*) FROM occurrences WHERE occurrences.record_pk = records.record_pk
		 )`,
	); err != nil {
		return fmt.Errorf("recount retained prompt occurrences: %w", err)
	}
	if _, err := tx.Exec(
		`DELETE FROM sources
		 WHERE NOT EXISTS (
			SELECT 1 FROM occurrences WHERE occurrences.source_id = sources.source_id
		 )`,
	); err != nil {
		return fmt.Errorf("delete unreferenced prompt sources: %w", err)
	}
	return nil
}

func logicalDatabaseSize(db *sql.DB) (int64, error) {
	var pageCount int64
	var freePages int64
	var pageSize int64
	if err := db.QueryRow(`PRAGMA page_count`).Scan(&pageCount); err != nil {
		return 0, fmt.Errorf("read audit page count: %w", err)
	}
	if err := db.QueryRow(`PRAGMA freelist_count`).Scan(&freePages); err != nil {
		return 0, fmt.Errorf("read audit free-page count: %w", err)
	}
	if err := db.QueryRow(`PRAGMA page_size`).Scan(&pageSize); err != nil {
		return 0, fmt.Errorf("read audit page size: %w", err)
	}
	return (pageCount - freePages) * pageSize, nil
}

type walCheckpoint struct {
	busy               int
	logFrames          int
	checkpointedFrames int
}

func (c walCheckpoint) pinned() bool {
	return c.busy != 0 ||
		(c.logFrames >= 0 && c.checkpointedFrames >= 0 && c.checkpointedFrames < c.logFrames)
}

func runWALCheckpoint(ctx context.Context, db *sql.DB, mode string) (walCheckpoint, error) {
	var result walCheckpoint
	if err := db.QueryRowContext(
		ctx,
		fmt.Sprintf(`PRAGMA wal_checkpoint(%s)`, mode),
	).Scan(&result.busy, &result.logFrames, &result.checkpointedFrames); err != nil {
		return walCheckpoint{}, err
	}
	return result, nil
}

func truncateWAL(ctx context.Context, db *sql.DB) error {
	checkpoint, err := runWALCheckpoint(ctx, db, "TRUNCATE")
	if err != nil {
		return err
	}
	if checkpoint.pinned() {
		return fmt.Errorf(
			"%w: frames=%d checkpointed=%d",
			errWALBusy,
			checkpoint.logFrames,
			checkpoint.checkpointedFrames,
		)
	}
	return nil
}

func databaseFilesSize(path string) int64 {
	total := int64(0)
	for _, current := range []string{path, path + "-wal", path + "-shm"} {
		info, err := os.Stat(current)
		if err == nil {
			total += info.Size()
		}
	}
	return total
}

func (s *Store) finishRequest(request appendRequest, response appendResponse) {
	s.queuedRecords.Add(-int64(len(request.entries)))
	s.releaseQueueBytes(request.bytes)
	request.result <- response
}

func (s *Store) fail(err error, current []appendRequest) {
	s.errMu.Lock()
	if s.lastErr == nil {
		s.lastErr = err
	}
	s.errMu.Unlock()
	for _, request := range current {
		s.finishRequest(request, appendResponse{err: err})
	}
	s.stopAdmissions()
	for request := range s.queue {
		s.finishRequest(request, appendResponse{err: err})
	}
}

func (s *Store) stopAdmissions() {
	s.stopOnce.Do(func() {
		s.admitMu.Lock()
		s.closed = true
		close(s.queue)
		s.admitMu.Unlock()
	})
}

func (s *Store) closedError() error {
	if err := s.Err(); err != nil {
		return err
	}
	return ErrClosed
}

func (s *Store) reserveQueueBytes(ctx context.Context, size int64) error {
	for {
		s.queueBytesMu.Lock()
		if s.queueBytes+size <= s.cfg.MaxQueueBytes {
			s.queueBytes += size
			s.queueBytesMu.Unlock()
			return nil
		}
		wait := s.queueSpace
		s.queueBytesMu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return ctx.Err()
		case <-s.done:
			return s.closedError()
		}
	}
}

func (s *Store) releaseQueueBytes(size int64) {
	s.queueBytesMu.Lock()
	s.queueBytes -= size
	if s.queueBytes < 0 {
		panic("audit queue byte count became negative")
	}
	close(s.queueSpace)
	s.queueSpace = make(chan struct{})
	s.queueBytesMu.Unlock()
}

func (s *Store) currentQueueBytes() int64 {
	s.queueBytesMu.Lock()
	defer s.queueBytesMu.Unlock()
	return s.queueBytes
}
