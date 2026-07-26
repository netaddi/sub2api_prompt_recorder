package auditstore

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"
)

type MigrationReport struct {
	SourceFiles       uint64 `json:"source_files"`
	InputRequests     uint64 `json:"input_requests"`
	UniqueRecords     uint64 `json:"unique_records"`
	DuplicateRequests uint64 `json:"duplicate_requests"`
	PromptBytesRaw    uint64 `json:"prompt_bytes_raw"`
	FirstReceivedAt   string `json:"first_received_at,omitempty"`
	LastReceivedAt    string `json:"last_received_at,omitempty"`
}

type VerificationReport struct {
	UniqueRecords         uint64 `json:"unique_records"`
	RetainedRequests      uint64 `json:"retained_requests"`
	CompressedPromptBytes uint64 `json:"compressed_prompt_bytes"`
	PromptBytes           uint64 `json:"prompt_bytes"`
}

type legacyRecord struct {
	ID           string `json:"id"`
	ReceivedAt   string `json:"received_at"`
	RequestKind  string `json:"request_kind"`
	Model        string `json:"model"`
	Prompt       string `json:"prompt"`
	PromptSHA256 string `json:"prompt_sha256"`
	RemoteIP     string `json:"remote_ip"`
	UserAgent    string `json:"user_agent"`
}

func ImportLegacy(
	ctx context.Context,
	sourceDir string,
	store *Store,
	batchSize int,
	maxRecordBytes int,
) (MigrationReport, error) {
	if sourceDir == "" || store == nil || batchSize <= 0 || maxRecordBytes <= 0 {
		return MigrationReport{}, errors.New("invalid legacy migration configuration")
	}
	files, err := legacyFiles(sourceDir)
	if err != nil {
		return MigrationReport{}, err
	}
	report := MigrationReport{SourceFiles: uint64(len(files))}
	var firstReceivedAt time.Time
	var lastReceivedAt time.Time
	batch := make([]Entry, 0, batchSize)
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		results, err := store.AppendBatch(ctx, batch)
		if err != nil {
			return err
		}
		for _, result := range results {
			if result.Duplicate {
				report.DuplicateRequests++
			} else {
				report.UniqueRecords++
			}
		}
		batch = batch[:0]
		return nil
	}
	for _, path := range files {
		err := walkLegacyFile(ctx, path, maxRecordBytes, func(record legacyRecord) error {
			receivedAt, err := time.Parse(time.RFC3339Nano, record.ReceivedAt)
			if err != nil {
				return fmt.Errorf("parse legacy record timestamp %q: %w", record.ReceivedAt, err)
			}
			entry := Entry{
				ID:           record.ID,
				ReceivedAt:   receivedAt,
				RequestKind:  record.RequestKind,
				Model:        record.Model,
				Prompt:       record.Prompt,
				PromptSHA256: record.PromptSHA256,
				RemoteIP:     record.RemoteIP,
				UserAgent:    record.UserAgent,
			}
			if err := entry.Validate(); err != nil {
				return fmt.Errorf("validate legacy record %q: %w", record.ID, err)
			}
			report.InputRequests++
			report.PromptBytesRaw += uint64(len(record.Prompt))
			if firstReceivedAt.IsZero() || receivedAt.Before(firstReceivedAt) {
				firstReceivedAt = receivedAt
			}
			if lastReceivedAt.IsZero() || receivedAt.After(lastReceivedAt) {
				lastReceivedAt = receivedAt
			}
			batch = append(batch, entry)
			if len(batch) >= batchSize {
				if err := flush(); err != nil {
					return fmt.Errorf("write migrated audit batch: %w", err)
				}
			}
			return nil
		})
		if err != nil {
			return MigrationReport{}, err
		}
	}
	if err := flush(); err != nil {
		return MigrationReport{}, fmt.Errorf("write final migrated audit batch: %w", err)
	}
	if report.UniqueRecords+report.DuplicateRequests != report.InputRequests {
		return MigrationReport{}, errors.New("migration result counters do not match input")
	}
	if !firstReceivedAt.IsZero() {
		report.FirstReceivedAt = firstReceivedAt.UTC().Format(time.RFC3339Nano)
	}
	if !lastReceivedAt.IsZero() {
		report.LastReceivedAt = lastReceivedAt.UTC().Format(time.RFC3339Nano)
	}
	return report, nil
}

func VerifyDatabase(ctx context.Context, path string, maxRecordBytes int) (VerificationReport, error) {
	db, err := openDatabase(path, true)
	if err != nil {
		return VerificationReport{}, err
	}
	defer db.Close()
	var integrityCheck string
	if err := db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&integrityCheck); err != nil {
		return VerificationReport{}, fmt.Errorf("run audit database integrity check: %w", err)
	}
	if integrityCheck != "ok" {
		return VerificationReport{}, fmt.Errorf("audit database integrity check failed: %s", integrityCheck)
	}
	foreignKeys, err := db.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return VerificationReport{}, fmt.Errorf("run audit database foreign-key check: %w", err)
	}
	if foreignKeys.Next() {
		foreignKeys.Close()
		return VerificationReport{}, errors.New("audit database foreign-key check failed")
	}
	if err := foreignKeys.Err(); err != nil {
		foreignKeys.Close()
		return VerificationReport{}, fmt.Errorf("iterate audit database foreign-key check: %w", err)
	}
	if err := foreignKeys.Close(); err != nil {
		return VerificationReport{}, fmt.Errorf("close audit database foreign-key check: %w", err)
	}
	var report VerificationReport
	var retainedSum uint64
	if err := db.QueryRowContext(
		ctx,
		`SELECT COUNT(*), COALESCE(SUM(retained_count), 0) FROM records`,
	).Scan(&report.UniqueRecords, &retainedSum); err != nil {
		return VerificationReport{}, fmt.Errorf("count audit records: %w", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM occurrences`).Scan(&report.RetainedRequests); err != nil {
		return VerificationReport{}, fmt.Errorf("count audit occurrences: %w", err)
	}
	if retainedSum != report.RetainedRequests {
		return VerificationReport{}, fmt.Errorf(
			"audit retained count mismatch: records=%d occurrences=%d",
			retainedSum,
			report.RetainedRequests,
		)
	}
	var inconsistentRecords uint64
	if err := db.QueryRowContext(
		ctx,
		`SELECT COUNT(*)
		 FROM records r
		 WHERE r.retained_count != (
			SELECT COUNT(*) FROM occurrences o WHERE o.record_pk = r.record_pk
		 )
		 OR r.total_count < r.retained_count
		 OR r.total_count < COALESCE((
			SELECT MAX(o.occurrence_no) FROM occurrences o WHERE o.record_pk = r.record_pk
		 ), 0)
		 OR r.first_seen_ns > COALESCE((
			SELECT MIN(o.received_at_ns) FROM occurrences o WHERE o.record_pk = r.record_pk
		 ), r.first_seen_ns)
		 OR r.last_seen_ns < COALESCE((
			SELECT MAX(o.received_at_ns) FROM occurrences o WHERE o.record_pk = r.record_pk
		 ), r.last_seen_ns)`,
	).Scan(&inconsistentRecords); err != nil {
		return VerificationReport{}, fmt.Errorf("check audit record counters: %w", err)
	}
	if inconsistentRecords != 0 {
		return VerificationReport{}, fmt.Errorf("audit database contains %d inconsistent records", inconsistentRecords)
	}
	decoder, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true))
	if err != nil {
		return VerificationReport{}, fmt.Errorf("create audit verifier decoder: %w", err)
	}
	defer decoder.Close()
	rows, err := db.QueryContext(
		ctx,
		`SELECT
			dedup_key, id, request_kind, model, prompt_zstd, prompt_bytes, prompt_runes,
			prompt_sha256, dedup_content_sha256
		 FROM records`,
	)
	if err != nil {
		return VerificationReport{}, fmt.Errorf("read compressed audit records: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var id string
		var kind string
		var model string
		var compressed []byte
		var promptBytes int
		var promptRunes int
		var promptDigest string
		var dedupContentDigest string
		if err := rows.Scan(
			&key,
			&id,
			&kind,
			&model,
			&compressed,
			&promptBytes,
			&promptRunes,
			&promptDigest,
			&dedupContentDigest,
		); err != nil {
			return VerificationReport{}, fmt.Errorf("scan compressed audit record: %w", err)
		}
		if len(id) != 32 || !isLowerHex(id) {
			return VerificationReport{}, fmt.Errorf("audit prompt %s has an invalid record ID", key)
		}
		if promptBytes < 0 || promptBytes > maxRecordBytes {
			return VerificationReport{}, fmt.Errorf("audit prompt exceeds verification limit: %d", promptBytes)
		}
		prompt, err := decoder.DecodeAll(compressed, make([]byte, 0, promptBytes))
		if err != nil {
			return VerificationReport{}, fmt.Errorf("decompress audit prompt %s: %w", key, err)
		}
		if len(prompt) != promptBytes {
			return VerificationReport{}, fmt.Errorf("audit prompt %s has an invalid uncompressed size", key)
		}
		if utf8.RuneCount(prompt) != promptRunes {
			return VerificationReport{}, fmt.Errorf("audit prompt %s has an invalid rune count", key)
		}
		digest := sha256.Sum256(prompt)
		if hex.EncodeToString(digest[:]) != promptDigest {
			return VerificationReport{}, fmt.Errorf("audit prompt %s has an invalid digest", key)
		}
		if len(dedupContentDigest) != 64 || !isLowerHex(dedupContentDigest) {
			return VerificationReport{}, fmt.Errorf("audit prompt %s has an invalid dedup content digest", key)
		}
		entry := Entry{
			RequestKind:        kind,
			Model:              model,
			Prompt:             string(prompt),
			PromptSHA256:       promptDigest,
			DedupContentSHA256: dedupContentDigest,
		}
		if entry.DedupKey() != key {
			return VerificationReport{}, fmt.Errorf("audit prompt %s has an invalid dedup key", key)
		}
		report.CompressedPromptBytes += uint64(len(compressed))
		report.PromptBytes += uint64(promptBytes)
	}
	if err := rows.Err(); err != nil {
		return VerificationReport{}, fmt.Errorf("iterate compressed audit records: %w", err)
	}
	return report, nil
}

func legacyFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("list legacy prompt logs: %w", err)
	}
	files := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasSuffix(name, ".jsonl.zst") || strings.HasSuffix(name, ".jsonl.zst.partial") {
			files = append(files, filepath.Join(dir, name))
		}
	}
	sort.Slice(files, func(i, j int) bool {
		return strings.TrimSuffix(filepath.Base(files[i]), ".partial") <
			strings.TrimSuffix(filepath.Base(files[j]), ".partial")
	})
	return files, nil
}

func walkLegacyFile(
	ctx context.Context,
	path string,
	maxRecordBytes int,
	visit func(record legacyRecord) error,
) error {
	input, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open legacy prompt log %q: %w", filepath.Base(path), err)
	}
	defer input.Close()
	decoder, err := zstd.NewReader(input, zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true))
	if err != nil {
		return fmt.Errorf("open legacy zstd log %q: %w", filepath.Base(path), err)
	}
	defer decoder.Close()
	scanner := bufio.NewScanner(decoder)
	maxLineBytes := maxRecordBytes*8 + 1<<20
	if maxLineBytes < maxRecordBytes {
		return errors.New("legacy prompt record size limit is too large")
	}
	scanner.Buffer(make([]byte, 64<<10), maxLineBytes)
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		var record legacyRecord
		if err := json.Unmarshal(scanner.Bytes(), &record); err != nil {
			return fmt.Errorf("decode legacy prompt log %q: %w", filepath.Base(path), err)
		}
		if len(record.Prompt) > maxRecordBytes {
			return fmt.Errorf(
				"legacy prompt log %q contains a prompt larger than %d bytes",
				filepath.Base(path),
				maxRecordBytes,
			)
		}
		if err := visit(record); err != nil {
			return err
		}
	}
	if err := scanner.Err(); err != nil {
		if !strings.HasSuffix(path, ".partial") || !errors.Is(err, io.ErrUnexpectedEOF) {
			return fmt.Errorf("read legacy prompt log %q: %w", filepath.Base(path), err)
		}
	}
	return nil
}
