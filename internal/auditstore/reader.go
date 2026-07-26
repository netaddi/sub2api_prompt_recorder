package auditstore

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"
)

type ReaderConfig struct {
	Path                string
	DefaultPageSize     int
	MaxPageSize         int
	MaxRecordBytes      int
	MaxConcurrentReads  int
	SearchCandidateSize int
}

type Reader struct {
	cfg         ReaderConfig
	sem         chan struct{}
	decoderPool sync.Pool

	dbMu      sync.Mutex
	current   *readerDatabase
	immutable bool
	stamp     databaseStamp
	closed    bool
}

type readerDatabase struct {
	db      *sql.DB
	refs    int
	retired bool
}

type databaseStamp struct {
	size       int64
	modifiedNS int64
}

type recordCursor struct {
	LastSeenNS int64  `json:"t"`
	DedupKey   string `json:"k"`
}

type occurrenceCursor struct {
	Before uint64 `json:"b"`
}

type indexedSummary struct {
	summary    Summary
	cursor     recordCursor
	compressed []byte
}

type rowQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func NewReader(cfg ReaderConfig) (*Reader, error) {
	if cfg.Path == "" {
		return nil, errors.New("audit reader database path is required")
	}
	if cfg.DefaultPageSize <= 0 || cfg.MaxPageSize < cfg.DefaultPageSize {
		return nil, errors.New("invalid audit reader page sizes")
	}
	if cfg.MaxRecordBytes <= 0 || cfg.MaxConcurrentReads <= 0 || cfg.SearchCandidateSize <= 0 {
		return nil, errors.New("invalid audit reader limits")
	}
	info, err := os.Stat(cfg.Path)
	if err != nil {
		return nil, fmt.Errorf("stat audit database: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("audit database is not a regular file")
	}
	db, immutable, stamp, err := openReaderDatabase(context.Background(), cfg.Path)
	if err != nil {
		return nil, err
	}
	reader := &Reader{
		cfg:       cfg,
		sem:       make(chan struct{}, cfg.MaxConcurrentReads),
		current:   &readerDatabase{db: db},
		immutable: immutable,
		stamp:     stamp,
	}
	reader.decoderPool.New = func() any {
		decoder, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true))
		if err != nil {
			panic(err)
		}
		return decoder
	}
	return reader, nil
}

func (r *Reader) Close() error {
	r.dbMu.Lock()
	if r.closed {
		r.dbMu.Unlock()
		return nil
	}
	r.closed = true
	current := r.current
	r.current = nil
	current.retired = true
	var db *sql.DB
	if current.refs == 0 {
		db = current.db
	}
	r.dbMu.Unlock()
	if db == nil {
		return nil
	}
	return db.Close()
}

func (r *Reader) List(ctx context.Context, query Query) (Page, error) {
	db, finish, err := r.startRead(ctx)
	if err != nil {
		return Page{}, err
	}
	defer finish()

	limit := query.Limit
	if limit <= 0 {
		limit = r.cfg.DefaultPageSize
	}
	if limit > r.cfg.MaxPageSize {
		return Page{}, fmt.Errorf("%w: %d exceeds maximum %d", ErrInvalidPageSize, limit, r.cfg.MaxPageSize)
	}
	cursor, err := decodeRecordCursor(query.Cursor)
	if err != nil {
		return Page{}, err
	}
	if query.Search == "" {
		candidates, err := r.fetchCandidates(ctx, db, query, cursor, limit+1, false)
		if err != nil {
			return Page{}, err
		}
		return makePage(candidates, limit)
	}

	needle := strings.ToLower(query.Search)
	matches := make([]indexedSummary, 0, limit+1)
	scanCursor := cursor
	for len(matches) < limit+1 {
		candidates, err := r.fetchCandidates(
			ctx,
			db,
			query,
			scanCursor,
			max(r.cfg.SearchCandidateSize, limit+1),
			true,
		)
		if err != nil {
			return Page{}, err
		}
		if len(candidates) == 0 {
			break
		}
		for _, candidate := range candidates {
			matched, err := r.matchesSearch(candidate, needle)
			if err != nil {
				return Page{}, err
			}
			if matched {
				matches = append(matches, candidate)
				if len(matches) == limit+1 {
					break
				}
			}
		}
		if len(matches) == limit+1 || len(candidates) < max(r.cfg.SearchCandidateSize, limit+1) {
			break
		}
		scanCursor = candidates[len(candidates)-1].cursor
	}
	return makePage(matches, limit)
}

func (r *Reader) FindMatches(ctx context.Context, query Query, maximum int) (SearchMatches, error) {
	if strings.TrimSpace(query.Search) == "" {
		return SearchMatches{}, ErrSearchRequired
	}
	if query.Cursor != "" {
		return SearchMatches{}, ErrInvalidCursor
	}
	if maximum <= 0 || maximum > MaxBulkDeleteRecords {
		return SearchMatches{}, ErrInvalidDeleteSet
	}
	db, finish, err := r.startRead(ctx)
	if err != nil {
		return SearchMatches{}, err
	}
	defer finish()

	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return SearchMatches{}, fmt.Errorf("begin prompt search snapshot: %w", err)
	}
	defer tx.Rollback()

	needle := strings.ToLower(strings.TrimSpace(query.Search))
	matches := SearchMatches{RecordIDs: make([]string, 0, min(maximum, r.cfg.SearchCandidateSize))}
	cursor := recordCursor{}
	batchSize := max(r.cfg.SearchCandidateSize, r.cfg.MaxPageSize)
	for {
		candidates, err := r.fetchCandidates(ctx, tx, query, cursor, batchSize, true)
		if err != nil {
			return SearchMatches{}, err
		}
		if len(candidates) == 0 {
			break
		}
		for _, candidate := range candidates {
			matched, err := r.matchesSearch(candidate, needle)
			if err != nil {
				return SearchMatches{}, err
			}
			if !matched {
				continue
			}
			if len(matches.RecordIDs) == maximum {
				return SearchMatches{}, ErrTooManySearchMatches
			}
			matches.RecordIDs = append(matches.RecordIDs, candidate.summary.ID)
			matches.Records++
			matches.Occurrences += candidate.summary.RetainedOccurrences
		}
		if len(candidates) < batchSize {
			break
		}
		cursor = candidates[len(candidates)-1].cursor
	}
	return matches, nil
}

func (r *Reader) Get(ctx context.Context, id string) (Record, error) {
	db, finish, err := r.startRead(ctx)
	if err != nil {
		return Record{}, err
	}
	defer finish()

	var record Record
	var firstSeenNS int64
	var lastSeenNS int64
	var compressed []byte
	err = db.QueryRowContext(
		ctx,
		`SELECT
			id, dedup_key, first_seen_ns, last_seen_ns, total_count, retained_count,
			request_kind, model, prompt_zstd, prompt_bytes, prompt_runes, prompt_sha256,
			first_remote_ip, first_user_agent, latest_remote_ip, latest_user_agent
		 FROM records
		 WHERE id = ?`,
		id,
	).Scan(
		&record.ID,
		&record.DedupKey,
		&firstSeenNS,
		&lastSeenNS,
		&record.RequestCount,
		&record.RetainedOccurrences,
		&record.RequestKind,
		&record.Model,
		&compressed,
		&record.PromptBytes,
		&record.PromptRunes,
		&record.PromptSHA256,
		&record.FirstRemoteIP,
		&record.FirstUserAgent,
		&record.LatestRemoteIP,
		&record.LatestUserAgent,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return Record{}, ErrNotFound
	}
	if err != nil {
		return Record{}, fmt.Errorf("read prompt record: %w", err)
	}
	prompt, err := r.decodePrompt(compressed, record.PromptBytes)
	if err != nil {
		return Record{}, err
	}
	record.Prompt = prompt
	record.FirstSeenAt = formatTimestamp(firstSeenNS)
	record.LastSeenAt = formatTimestamp(lastSeenNS)
	return record, nil
}

func (r *Reader) ListOccurrences(ctx context.Context, id string, limit int, cursor string) (OccurrencePage, error) {
	db, finish, err := r.startRead(ctx)
	if err != nil {
		return OccurrencePage{}, err
	}
	defer finish()

	if limit <= 0 {
		limit = r.cfg.DefaultPageSize
	}
	if limit > r.cfg.MaxPageSize {
		return OccurrencePage{}, fmt.Errorf("%w: %d exceeds maximum %d", ErrInvalidPageSize, limit, r.cfg.MaxPageSize)
	}
	decoded, err := decodeOccurrenceCursor(cursor)
	if err != nil {
		return OccurrencePage{}, err
	}
	before := decoded.Before
	if before == 0 {
		before = uint64(^uint64(0) >> 1)
	}
	rows, err := db.QueryContext(
		ctx,
		`SELECT o.occurrence_no, o.received_at_ns, s.remote_ip, s.user_agent
		 FROM occurrences o
		 JOIN records r ON r.record_pk = o.record_pk
		 JOIN sources s ON s.source_id = o.source_id
		 WHERE r.id = ? AND o.occurrence_no < ?
		 ORDER BY o.occurrence_no DESC
		 LIMIT ?`,
		id,
		before,
		limit+1,
	)
	if err != nil {
		return OccurrencePage{}, fmt.Errorf("list prompt occurrences: %w", err)
	}
	defer rows.Close()
	occurrences := make([]Occurrence, 0, limit+1)
	for rows.Next() {
		var occurrence Occurrence
		var receivedAtNS int64
		if err := rows.Scan(
			&occurrence.Number,
			&receivedAtNS,
			&occurrence.RemoteIP,
			&occurrence.UserAgent,
		); err != nil {
			return OccurrencePage{}, fmt.Errorf("scan prompt occurrence: %w", err)
		}
		occurrence.ReceivedAt = formatTimestamp(receivedAtNS)
		occurrences = append(occurrences, occurrence)
	}
	if err := rows.Err(); err != nil {
		return OccurrencePage{}, fmt.Errorf("iterate prompt occurrences: %w", err)
	}
	if len(occurrences) == 0 {
		var exists int
		if err := db.QueryRowContext(ctx, `SELECT 1 FROM records WHERE id = ?`, id).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
			return OccurrencePage{}, ErrNotFound
		} else if err != nil {
			return OccurrencePage{}, fmt.Errorf("check prompt record: %w", err)
		}
	}
	page := OccurrencePage{Occurrences: occurrences}
	if len(occurrences) > limit {
		page.HasMore = true
		page.Occurrences = occurrences[:limit]
		page.NextCursor, err = encodeCursor(occurrenceCursor{Before: page.Occurrences[len(page.Occurrences)-1].Number})
		if err != nil {
			return OccurrencePage{}, err
		}
	}
	return page, nil
}

func (r *Reader) Overview(ctx context.Context) (Overview, error) {
	db, finish, err := r.startRead(ctx)
	if err != nil {
		return Overview{}, err
	}
	defer finish()

	var overview Overview
	var oldest sql.NullInt64
	var newest sql.NullInt64
	err = db.QueryRowContext(
		ctx,
		`SELECT
			COUNT(*),
			COALESCE(SUM(retained_count), 0),
			COALESCE(SUM(CASE WHEN retained_count > 1 THEN retained_count - 1 ELSE 0 END), 0)
		 FROM records`,
	).Scan(
		&overview.UniqueRecords,
		&overview.RetainedRequests,
		&overview.DuplicateRequests,
	)
	if err != nil {
		return Overview{}, fmt.Errorf("read audit overview: %w", err)
	}
	if err := db.QueryRowContext(
		ctx,
		`SELECT MIN(received_at_ns), MAX(received_at_ns) FROM occurrences`,
	).Scan(&oldest, &newest); err != nil {
		return Overview{}, fmt.Errorf("read audit occurrence range: %w", err)
	}
	overview.DatabaseBytes = databaseFilesSize(r.cfg.Path)
	if oldest.Valid {
		overview.OldestOccurrenceAt = formatTimestamp(oldest.Int64)
	}
	if newest.Valid {
		overview.NewestOccurrenceAt = formatTimestamp(newest.Int64)
	}
	return overview, nil
}

func (r *Reader) fetchCandidates(
	ctx context.Context,
	db rowQueryer,
	query Query,
	cursor recordCursor,
	limit int,
	includePrompt bool,
) ([]indexedSummary, error) {
	columns := `dedup_key, id, first_seen_ns, last_seen_ns, total_count, retained_count,
		request_kind, model, prompt_preview, prompt_bytes, prompt_runes, prompt_sha256,
		latest_remote_ip, latest_user_agent`
	if includePrompt {
		columns += `, prompt_zstd`
	}
	var builder strings.Builder
	builder.WriteString(`SELECT `)
	builder.WriteString(columns)
	builder.WriteString(` FROM records WHERE 1 = 1`)
	args := make([]any, 0, 8)
	if query.Model != "" {
		builder.WriteString(` AND model = ?`)
		args = append(args, query.Model)
	}
	if query.Kind != "" {
		builder.WriteString(` AND request_kind = ?`)
		args = append(args, query.Kind)
	}
	if query.From != nil {
		builder.WriteString(` AND last_seen_ns >= ?`)
		args = append(args, query.From.UTC().UnixNano())
	}
	if query.To != nil {
		builder.WriteString(` AND last_seen_ns <= ?`)
		args = append(args, query.To.UTC().UnixNano())
	}
	if cursor.DedupKey != "" {
		builder.WriteString(` AND (last_seen_ns < ? OR (last_seen_ns = ? AND dedup_key < ?))`)
		args = append(args, cursor.LastSeenNS, cursor.LastSeenNS, cursor.DedupKey)
	}
	builder.WriteString(` ORDER BY last_seen_ns DESC, dedup_key DESC LIMIT ?`)
	args = append(args, limit)
	rows, err := db.QueryContext(ctx, builder.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("query prompt history: %w", err)
	}
	defer rows.Close()

	candidates := make([]indexedSummary, 0, limit)
	for rows.Next() {
		var item indexedSummary
		var firstSeenNS int64
		var lastSeenNS int64
		destinations := []any{
			&item.cursor.DedupKey,
			&item.summary.ID,
			&firstSeenNS,
			&lastSeenNS,
			&item.summary.RequestCount,
			&item.summary.RetainedOccurrences,
			&item.summary.RequestKind,
			&item.summary.Model,
			&item.summary.PromptPreview,
			&item.summary.PromptBytes,
			&item.summary.PromptRunes,
			&item.summary.PromptSHA256,
			&item.summary.LatestRemoteIP,
			&item.summary.LatestUserAgent,
		}
		if includePrompt {
			destinations = append(destinations, &item.compressed)
		}
		if err := rows.Scan(destinations...); err != nil {
			return nil, fmt.Errorf("scan prompt history: %w", err)
		}
		item.cursor.LastSeenNS = lastSeenNS
		item.summary.FirstSeenAt = formatTimestamp(firstSeenNS)
		item.summary.LastSeenAt = formatTimestamp(lastSeenNS)
		item.summary.Truncated = utf8.RuneCountInString(item.summary.PromptPreview) < item.summary.PromptRunes
		candidates = append(candidates, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate prompt history: %w", err)
	}
	return candidates, nil
}

func (r *Reader) matchesSearch(item indexedSummary, needle string) (bool, error) {
	for _, value := range []string{
		item.summary.ID,
		item.summary.Model,
		item.summary.RequestKind,
		item.summary.PromptPreview,
		item.summary.PromptSHA256,
		item.summary.LatestRemoteIP,
		item.summary.LatestUserAgent,
	} {
		if strings.Contains(strings.ToLower(value), needle) {
			return true, nil
		}
	}
	prompt, err := r.decodePrompt(item.compressed, item.summary.PromptBytes)
	if err != nil {
		return false, err
	}
	return strings.Contains(strings.ToLower(prompt), needle), nil
}

func (r *Reader) decodePrompt(compressed []byte, expectedBytes int) (string, error) {
	if expectedBytes < 0 || expectedBytes > r.cfg.MaxRecordBytes {
		return "", fmt.Errorf("prompt record exceeds configured read limit: %d bytes", expectedBytes)
	}
	decoder := r.decoderPool.Get().(*zstd.Decoder)
	defer r.decoderPool.Put(decoder)
	decoded, err := decoder.DecodeAll(compressed, make([]byte, 0, expectedBytes))
	if err != nil {
		return "", fmt.Errorf("decompress prompt record: %w", err)
	}
	if len(decoded) != expectedBytes {
		return "", fmt.Errorf("prompt record size mismatch: got %d bytes, expected %d", len(decoded), expectedBytes)
	}
	return string(decoded), nil
}

func makePage(candidates []indexedSummary, limit int) (Page, error) {
	page := Page{Records: make([]Summary, 0, min(len(candidates), limit))}
	count := min(len(candidates), limit)
	for index := 0; index < count; index++ {
		page.Records = append(page.Records, candidates[index].summary)
	}
	if len(candidates) > limit {
		page.HasMore = true
		cursor, err := encodeCursor(candidates[limit-1].cursor)
		if err != nil {
			return Page{}, err
		}
		page.NextCursor = cursor
	}
	return page, nil
}

func encodeCursor(value any) (string, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("encode history cursor: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(encoded), nil
}

func decodeRecordCursor(value string) (recordCursor, error) {
	if value == "" {
		return recordCursor{}, nil
	}
	var cursor recordCursor
	if err := decodeCursor(value, &cursor); err != nil {
		return recordCursor{}, err
	}
	if cursor.LastSeenNS <= 0 || len(cursor.DedupKey) != 64 || !isLowerHex(cursor.DedupKey) {
		return recordCursor{}, ErrInvalidCursor
	}
	return cursor, nil
}

func decodeOccurrenceCursor(value string) (occurrenceCursor, error) {
	if value == "" {
		return occurrenceCursor{}, nil
	}
	var cursor occurrenceCursor
	if err := decodeCursor(value, &cursor); err != nil {
		return occurrenceCursor{}, err
	}
	if cursor.Before <= 1 {
		return occurrenceCursor{}, ErrInvalidCursor
	}
	return cursor, nil
}

func decodeCursor(value string, target any) error {
	if len(value) > 1024 {
		return ErrInvalidCursor
	}
	decoded, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return ErrInvalidCursor
	}
	if err := json.Unmarshal(decoded, target); err != nil {
		return ErrInvalidCursor
	}
	return nil
}

func formatTimestamp(value int64) string {
	return time.Unix(0, value).UTC().Format(time.RFC3339Nano)
}

func (r *Reader) acquire(ctx context.Context) error {
	select {
	case r.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *Reader) release() {
	<-r.sem
}

func (r *Reader) startRead(ctx context.Context) (*sql.DB, func(), error) {
	if err := r.acquire(ctx); err != nil {
		return nil, nil, err
	}
	if err := r.refreshImmutableDatabase(ctx); err != nil {
		r.release()
		return nil, nil, err
	}
	r.dbMu.Lock()
	if r.closed {
		r.dbMu.Unlock()
		r.release()
		return nil, nil, errors.New("audit reader is closed")
	}
	current := r.current
	current.refs++
	db := current.db
	r.dbMu.Unlock()
	return db, func() {
		r.releaseDatabase(current)
		r.release()
	}, nil
}

func (r *Reader) refreshImmutableDatabase(ctx context.Context) error {
	r.dbMu.Lock()
	immutable := r.immutable
	closed := r.closed
	stamp := r.stamp
	current := r.current
	r.dbMu.Unlock()
	if closed {
		return errors.New("audit reader is closed")
	}
	if !immutable {
		return nil
	}
	state, err := inspectReaderDatabase(r.cfg.Path)
	if err != nil {
		return err
	}
	if state.noSidecars && state.stamp == stamp {
		return nil
	}
	replacement, replacementImmutable, replacementStamp, err := openReaderDatabase(ctx, r.cfg.Path)
	if err != nil {
		return fmt.Errorf("refresh immutable audit reader: %w", err)
	}

	r.dbMu.Lock()
	if r.closed {
		r.dbMu.Unlock()
		_ = replacement.Close()
		return errors.New("audit reader is closed")
	}
	if r.current != current {
		r.dbMu.Unlock()
		_ = replacement.Close()
		return nil
	}
	old := r.current
	old.retired = true
	r.current = &readerDatabase{db: replacement}
	r.immutable = replacementImmutable
	r.stamp = replacementStamp
	var closeOld *sql.DB
	if old.refs == 0 {
		closeOld = old.db
	}
	r.dbMu.Unlock()
	if closeOld != nil {
		_ = closeOld.Close()
	}
	return nil
}

func (r *Reader) releaseDatabase(database *readerDatabase) {
	r.dbMu.Lock()
	database.refs--
	var closeDatabase *sql.DB
	if database.retired && database.refs == 0 {
		closeDatabase = database.db
	}
	r.dbMu.Unlock()
	if closeDatabase != nil {
		_ = closeDatabase.Close()
	}
}

type readerDatabaseState struct {
	stamp      databaseStamp
	noSidecars bool
}

func inspectReaderDatabase(path string) (readerDatabaseState, error) {
	info, err := os.Stat(path)
	if err != nil {
		return readerDatabaseState{}, fmt.Errorf("stat audit database: %w", err)
	}
	state := readerDatabaseState{
		stamp: databaseStamp{
			size:       info.Size(),
			modifiedNS: info.ModTime().UnixNano(),
		},
		noSidecars: true,
	}
	sidecars := []string{path + "-wal", path + "-shm"}
	for _, sidecar := range sidecars {
		if _, err := os.Stat(sidecar); err == nil {
			state.noSidecars = false
		} else if !errors.Is(err, os.ErrNotExist) {
			return readerDatabaseState{}, fmt.Errorf("stat audit database sidecar: %w", err)
		}
	}
	return state, nil
}

func openReaderDatabase(
	ctx context.Context,
	path string,
) (*sql.DB, bool, databaseStamp, error) {
	var lastOpenErr error
	for attempt := 0; attempt < 4; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, false, databaseStamp{}, err
		}
		before, err := inspectReaderDatabase(path)
		if err != nil {
			return nil, false, databaseStamp{}, err
		}
		db, err := openReadOnlyDatabase(ctx, path, before.noSidecars)
		if err != nil {
			if ctx.Err() != nil {
				return nil, false, databaseStamp{}, ctx.Err()
			}
			lastOpenErr = err
			continue
		}
		after, err := inspectReaderDatabase(path)
		if err != nil {
			_ = db.Close()
			return nil, false, databaseStamp{}, err
		}
		if before.noSidecars &&
			(!after.noSidecars || after.stamp != before.stamp) {
			_ = db.Close()
			continue
		}
		return db, before.noSidecars, after.stamp, nil
	}
	if lastOpenErr != nil {
		return nil, false, databaseStamp{}, fmt.Errorf("open audit reader: %w", lastOpenErr)
	}
	return nil, false, databaseStamp{}, errors.New("audit database changed repeatedly while opening reader")
}
