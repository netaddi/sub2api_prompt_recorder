package auditstore

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

func TestStoreDeduplicatesPersistsAndListsOccurrences(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.sqlite3")
	store := openTestStore(t, path, 0)
	start := time.Date(2026, 7, 25, 1, 2, 3, 0, time.UTC)

	first, err := store.Append(context.Background(), testEntry(1, start, "same prompt"))
	if err != nil {
		t.Fatalf("append first entry: %v", err)
	}
	second, err := store.Append(context.Background(), testEntry(2, start.Add(time.Second), "same prompt"))
	if err != nil {
		t.Fatalf("append duplicate entry: %v", err)
	}
	if first.Duplicate || first.OccurrenceCount != 1 || first.RecordID != testID(1) {
		t.Fatalf("unexpected first result: %+v", first)
	}
	if !second.Duplicate || second.OccurrenceCount != 2 || second.RecordID != first.RecordID {
		t.Fatalf("unexpected duplicate result: %+v", second)
	}

	reader := openTestReader(t, path)
	assertSingleRecord(t, reader, first.RecordID, "same prompt", 2, 2)
	page, err := reader.ListOccurrences(context.Background(), first.RecordID, 1, "")
	if err != nil {
		t.Fatalf("list newest occurrence: %v", err)
	}
	if len(page.Occurrences) != 1 || page.Occurrences[0].Number != 2 || !page.HasMore || page.NextCursor == "" {
		t.Fatalf("unexpected newest occurrence page: %+v", page)
	}
	older, err := reader.ListOccurrences(context.Background(), first.RecordID, 1, page.NextCursor)
	if err != nil {
		t.Fatalf("list older occurrence: %v", err)
	}
	if len(older.Occurrences) != 1 || older.Occurrences[0].Number != 1 || older.HasMore {
		t.Fatalf("unexpected older occurrence page: %+v", older)
	}
	overview, err := reader.Overview(context.Background())
	if err != nil {
		t.Fatalf("read overview: %v", err)
	}
	if overview.UniqueRecords != 1 || overview.RetainedRequests != 2 || overview.DuplicateRequests != 1 {
		t.Fatalf("unexpected overview: %+v", overview)
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("close concurrent reader: %v", err)
	}
	closeTestStore(t, store)

	store = openTestStore(t, path, 0)
	third, err := store.Append(context.Background(), testEntry(3, start.Add(2*time.Second), "same prompt"))
	if err != nil {
		t.Fatalf("append after restart: %v", err)
	}
	if !third.Duplicate || third.OccurrenceCount != 3 || third.RecordID != first.RecordID {
		t.Fatalf("dedup index did not survive restart: %+v", third)
	}
	closeTestStore(t, store)

	verification, err := VerifyDatabase(context.Background(), path, 4<<20)
	if err != nil {
		t.Fatalf("verify database: %v", err)
	}
	if verification.UniqueRecords != 1 || verification.RetainedRequests != 3 {
		t.Fatalf("unexpected verification report: %+v", verification)
	}
}

func TestStorePermanentlyDeletesRecordOccurrencesAndUnreferencedSources(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.sqlite3")
	store := openTestStore(t, path, 0)
	start := time.Date(2026, 7, 26, 1, 2, 3, 0, time.UTC)
	marker := "zxqv7391-permanent-delete-marker"

	firstEntry := testEntry(1, start, marker)
	first, err := store.Append(context.Background(), firstEntry)
	if err != nil {
		t.Fatalf("append deletion fixture: %v", err)
	}
	if _, err := store.Append(
		context.Background(),
		testEntry(2, start.Add(time.Second), marker),
	); err != nil {
		t.Fatalf("append duplicate deletion fixture: %v", err)
	}
	retainedEntry := testEntry(3, start.Add(2*time.Second), "retained prompt")
	retainedEntry.RemoteIP = firstEntry.RemoteIP
	retainedEntry.UserAgent = firstEntry.UserAgent
	if _, err := store.Append(context.Background(), retainedEntry); err != nil {
		t.Fatalf("append retained fixture: %v", err)
	}
	store.db.SetMaxIdleConns(0)

	var storedDedupKey string
	var storedPromptSHA string
	var storedCompressed []byte
	if err := store.db.QueryRow(
		`SELECT dedup_key, prompt_sha256, prompt_zstd FROM records WHERE id = ?`,
		first.RecordID,
	).Scan(&storedDedupKey, &storedPromptSHA, &storedCompressed); err != nil {
		t.Fatalf("read raw deletion fixture: %v", err)
	}
	patterns := [][]byte{
		[]byte(marker[:8]),
		[]byte(storedDedupKey),
		[]byte(storedPromptSHA),
		storedCompressed,
	}
	patternsPresent := make([]bool, len(patterns))
	for _, current := range []string{path, path + "-wal"} {
		content, err := os.ReadFile(current)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			t.Fatalf("read database fixture %s: %v", current, err)
		}
		for index, pattern := range patterns {
			patternsPresent[index] = patternsPresent[index] || bytes.Contains(content, pattern)
		}
	}
	for index, present := range patternsPresent {
		if !present {
			t.Fatalf("database fixture files do not contain deletion pattern %d", index)
		}
	}

	result, err := store.DeleteRecord(context.Background(), first.RecordID)
	if err != nil {
		t.Fatalf("DeleteRecord() error = %v", err)
	}
	if result.DeletedOccurrences != 2 || result.DeletedSources != 1 {
		t.Fatalf("unexpected deletion result: %+v", result)
	}

	reader := openTestReader(t, path)
	if _, err := reader.Get(context.Background(), first.RecordID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get() after deletion error = %v, want ErrNotFound", err)
	}
	if _, err := reader.ListOccurrences(context.Background(), first.RecordID, 10, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ListOccurrences() after deletion error = %v, want ErrNotFound", err)
	}
	overview, err := reader.Overview(context.Background())
	if err != nil {
		t.Fatalf("Overview() after deletion error = %v", err)
	}
	if overview.UniqueRecords != 1 || overview.RetainedRequests != 1 {
		t.Fatalf("unexpected overview after deletion: %+v", overview)
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("close reader after deletion: %v", err)
	}

	var recordCount int
	var occurrenceCount int
	var sourceCount int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM records`).Scan(&recordCount); err != nil {
		t.Fatalf("count records after deletion: %v", err)
	}
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM occurrences`).Scan(&occurrenceCount); err != nil {
		t.Fatalf("count occurrences after deletion: %v", err)
	}
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM sources`).Scan(&sourceCount); err != nil {
		t.Fatalf("count sources after deletion: %v", err)
	}
	if recordCount != 1 || occurrenceCount != 1 || sourceCount != 1 {
		t.Fatalf(
			"unexpected row counts after deletion: records=%d occurrences=%d sources=%d",
			recordCount,
			occurrenceCount,
			sourceCount,
		)
	}
	var secureDelete int
	if err := store.db.QueryRow(`PRAGMA secure_delete`).Scan(&secureDelete); err != nil {
		t.Fatalf("read secure-delete mode: %v", err)
	}
	if secureDelete != 1 {
		t.Fatalf("secure-delete mode = %d, want 1", secureDelete)
	}
	for _, current := range []string{path, path + "-wal", path + "-shm"} {
		content, err := os.ReadFile(current)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			t.Fatalf("read database file %s after deletion: %v", current, err)
		}
		for index, pattern := range patterns {
			if bytes.Contains(content, pattern) {
				t.Fatalf("deleted storage pattern %d remains in %s", index, filepath.Base(current))
			}
		}
	}

	if _, err := store.DeleteRecord(context.Background(), first.RecordID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second DeleteRecord() error = %v, want ErrNotFound", err)
	}
	recreated, err := store.Append(
		context.Background(),
		testEntry(4, start.Add(3*time.Second), marker),
	)
	if err != nil {
		t.Fatalf("append after deletion: %v", err)
	}
	if recreated.Duplicate || recreated.RecordID != testID(4) {
		t.Fatalf("deleted prompt did not restart as a new record: %+v", recreated)
	}
	closeTestStore(t, store)
}

func TestStoreBulkDeleteUsesOneTransactionAndErasesEverySelectedRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.sqlite3")
	store := openTestStore(t, path, 0)
	start := time.Date(2026, 7, 26, 2, 0, 0, 0, time.UTC)
	firstPrompt := "bulk-delete-alpha-marker-7f41"
	secondPrompt := "bulk-delete-beta-marker-8e52"

	firstEntry := testEntry(1, start, firstPrompt)
	first, err := store.Append(context.Background(), firstEntry)
	if err != nil {
		t.Fatalf("append first bulk fixture: %v", err)
	}
	duplicate := testEntry(2, start.Add(time.Second), firstPrompt)
	duplicate.RemoteIP = firstEntry.RemoteIP
	duplicate.UserAgent = firstEntry.UserAgent
	if _, err := store.Append(context.Background(), duplicate); err != nil {
		t.Fatalf("append duplicate bulk fixture: %v", err)
	}
	second, err := store.Append(
		context.Background(),
		testEntry(3, start.Add(2*time.Second), secondPrompt),
	)
	if err != nil {
		t.Fatalf("append second bulk fixture: %v", err)
	}
	retained := testEntry(4, start.Add(3*time.Second), "bulk-delete-retained")
	retained.RemoteIP = firstEntry.RemoteIP
	retained.UserAgent = firstEntry.UserAgent
	if _, err := store.Append(context.Background(), retained); err != nil {
		t.Fatalf("append retained bulk fixture: %v", err)
	}

	var firstCompressed []byte
	var secondCompressed []byte
	if err := store.db.QueryRow(
		`SELECT prompt_zstd FROM records WHERE id = ?`,
		first.RecordID,
	).Scan(&firstCompressed); err != nil {
		t.Fatalf("read first compressed fixture: %v", err)
	}
	if err := store.db.QueryRow(
		`SELECT prompt_zstd FROM records WHERE id = ?`,
		second.RecordID,
	).Scan(&secondCompressed); err != nil {
		t.Fatalf("read second compressed fixture: %v", err)
	}

	result, err := store.DeleteRecords(
		context.Background(),
		[]string{first.RecordID, second.RecordID, first.RecordID},
	)
	if err != nil {
		t.Fatalf("DeleteRecords() error = %v", err)
	}
	if result.DeletedRecords != 2 ||
		result.DeletedOccurrences != 3 ||
		result.DeletedSources != 1 {
		t.Fatalf("unexpected bulk deletion result: %+v", result)
	}

	reader := openTestReader(t, path)
	page, err := reader.List(context.Background(), Query{Limit: 10})
	if err != nil {
		t.Fatalf("list after bulk deletion: %v", err)
	}
	if len(page.Records) != 1 || page.Records[0].ID != retained.ID {
		t.Fatalf("unexpected records after bulk deletion: %+v", page.Records)
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("close reader after bulk deletion: %v", err)
	}

	for _, current := range []string{path, path + "-wal", path + "-shm"} {
		content, err := os.ReadFile(current)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			t.Fatalf("read %s after bulk deletion: %v", current, err)
		}
		for _, pattern := range [][]byte{
			[]byte(firstPrompt),
			[]byte(secondPrompt),
			firstCompressed,
			secondCompressed,
			[]byte(first.RecordID),
			[]byte(second.RecordID),
		} {
			if bytes.Contains(content, pattern) {
				t.Fatalf("bulk-deleted storage pattern remains in %s", filepath.Base(current))
			}
		}
	}
	if _, err := store.DeleteRecords(context.Background(), nil); !errors.Is(err, ErrInvalidDeleteSet) {
		t.Fatalf("empty DeleteRecords() error = %v, want ErrInvalidDeleteSet", err)
	}
	if _, err := store.DeleteRecords(
		context.Background(),
		[]string{"not-a-record-id"},
	); !errors.Is(err, ErrInvalidRecordID) {
		t.Fatalf("invalid DeleteRecords() error = %v, want ErrInvalidRecordID", err)
	}
	closeTestStore(t, store)
}

func TestStoreBulkDeleteChunksLargeIDSetsInsideOneTransaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.sqlite3")
	store := openTestStore(t, path, 0)
	start := time.Date(2026, 7, 26, 2, 30, 0, 0, time.UTC)
	const records = deleteIDBatchSize*2 + 17
	entries := make([]Entry, records)
	ids := make([]string, records)
	for index := range entries {
		entries[index] = testEntry(
			index+1,
			start.Add(time.Duration(index)*time.Millisecond),
			fmt.Sprintf("bulk chunk prompt %d", index),
		)
		ids[index] = entries[index].ID
	}
	if _, err := store.AppendBatch(context.Background(), entries); err != nil {
		t.Fatalf("append chunked deletion fixtures: %v", err)
	}
	result, err := store.DeleteRecords(context.Background(), ids)
	if err != nil {
		t.Fatalf("DeleteRecords() chunked error = %v", err)
	}
	if result.DeletedRecords != records || result.DeletedOccurrences != records {
		t.Fatalf("unexpected chunked deletion result: %+v", result)
	}
	var recordCount int
	var occurrenceCount int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM records`).Scan(&recordCount); err != nil {
		t.Fatalf("count chunked records: %v", err)
	}
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM occurrences`).Scan(&occurrenceCount); err != nil {
		t.Fatalf("count chunked occurrences: %v", err)
	}
	if recordCount != 0 || occurrenceCount != 0 {
		t.Fatalf(
			"chunked deletion left rows: records=%d occurrences=%d",
			recordCount,
			occurrenceCount,
		)
	}
	closeTestStore(t, store)
}

func TestStoreDeleteFlushesAcceptedAppendAfterCallerCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.sqlite3")
	store, err := New(Config{
		Path:            path,
		QueueCapacity:   8,
		MaxQueueBytes:   1 << 20,
		MaxBatchEntries: 8,
		BatchWindow:     100 * time.Millisecond,
		CleanupInterval: time.Hour,
		ZstdLevel:       3,
		PreviewRunes:    32,
	})
	if err != nil {
		t.Fatalf("open cancellation test store: %v", err)
	}
	defer closeTestStore(t, store)

	ctx, cancel := context.WithCancel(context.Background())
	appendResult := make(chan error, 1)
	entry := testEntry(9, time.Now().UTC(), "accepted before cancellation")
	go func() {
		_, err := store.Append(ctx, entry)
		appendResult <- err
	}()
	deadline := time.Now().Add(2 * time.Second)
	for store.queuedRecords.Load() != 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if store.queuedRecords.Load() != 1 {
		t.Fatal("append was not accepted before the test deadline")
	}
	cancel()
	if err := <-appendResult; !errors.Is(err, context.Canceled) {
		t.Fatalf("Append() error = %v, want context.Canceled", err)
	}

	if _, err := store.DeleteRecord(context.Background(), entry.ID); err != nil {
		t.Fatalf("DeleteRecord() after caller cancellation error = %v", err)
	}
	reader := openTestReader(t, path)
	defer reader.Close()
	if _, err := reader.Get(context.Background(), entry.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("accepted append survived deletion: Get() error = %v", err)
	}
}

func TestStoreRejectsInvalidDeleteRecordID(t *testing.T) {
	store := openTestStore(t, filepath.Join(t.TempDir(), "history.sqlite3"), 0)
	defer closeTestStore(t, store)
	if _, err := store.DeleteRecord(context.Background(), "not-an-id"); !errors.Is(err, ErrInvalidRecordID) {
		t.Fatalf("DeleteRecord() error = %v, want ErrInvalidRecordID", err)
	}
}

func TestStoreAllowsOnlyOneWriterPerDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.sqlite3")
	first := openTestStore(t, path, 0)
	if second, err := New(first.cfg); err == nil {
		closeTestStore(t, second)
		closeTestStore(t, first)
		t.Fatal("second Store acquired the active database writer lock")
	}
	closeTestStore(t, first)

	second := openTestStore(t, path, 0)
	closeTestStore(t, second)
}

func TestStoreRefusesPermanentDeletionWhileLegacyArchivesRemain(t *testing.T) {
	root := t.TempDir()
	archiveDir := filepath.Join(root, "legacy")
	if err := os.Mkdir(archiveDir, 0o750); err != nil {
		t.Fatalf("create legacy archive directory: %v", err)
	}
	store := openTestStore(t, filepath.Join(root, "history.sqlite3"), 0)
	store.cfg.LegacyArchiveDir = archiveDir
	store.cfg.LegacyReplicaMarker = filepath.Join(root, ".legacy-replicas-present")
	defer closeTestStore(t, store)

	entry := testEntry(1, time.Now().UTC(), "legacy archive guard")
	if _, err := store.Append(context.Background(), entry); err != nil {
		t.Fatalf("append legacy archive guard fixture: %v", err)
	}
	archivePath := filepath.Join(archiveDir, "prompts-000001.jsonl.zst.partial")
	if err := os.WriteFile(archivePath, []byte("legacy copy"), 0o640); err != nil {
		t.Fatalf("write legacy archive fixture: %v", err)
	}
	if _, err := store.DeleteRecord(context.Background(), entry.ID); !errors.Is(err, ErrLegacyArchives) {
		t.Fatalf("DeleteRecord() error = %v, want ErrLegacyArchives", err)
	}
	reader := openTestReader(t, store.cfg.Path)
	if _, err := reader.Get(context.Background(), entry.ID); err != nil {
		reader.Close()
		t.Fatalf("guarded record was removed: %v", err)
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("close archive guard reader: %v", err)
	}
	if err := os.Remove(archivePath); err != nil {
		t.Fatalf("remove legacy archive fixture: %v", err)
	}
	if err := os.WriteFile(store.cfg.LegacyReplicaMarker, []byte("blocked\n"), 0o640); err != nil {
		t.Fatalf("write legacy replica marker: %v", err)
	}
	if _, err := store.DeleteRecord(context.Background(), entry.ID); !errors.Is(err, ErrLegacyArchives) {
		t.Fatalf("DeleteRecord() with replica marker error = %v, want ErrLegacyArchives", err)
	}
	if err := os.Remove(store.cfg.LegacyReplicaMarker); err != nil {
		t.Fatalf("remove legacy replica marker: %v", err)
	}
	if _, err := store.DeleteRecord(context.Background(), entry.ID); err != nil {
		t.Fatalf("DeleteRecord() after archive removal: %v", err)
	}
}

func TestStoreDeleteWaitsForPinnedWALBeforeReturningSuccess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.sqlite3")
	store := openTestStore(t, path, 0)
	defer closeTestStore(t, store)

	entry := testEntry(1, time.Now().UTC(), "delete while WAL reader is pinned")
	if _, err := store.Append(context.Background(), entry); err != nil {
		t.Fatalf("append pinned-WAL deletion fixture: %v", err)
	}

	readDB, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("open WAL-pinning reader: %v", err)
	}
	defer readDB.Close()
	readTx, err := readDB.Begin()
	if err != nil {
		t.Fatalf("begin WAL-pinning transaction: %v", err)
	}
	var snapshotID string
	if err := readTx.QueryRow(`SELECT id FROM records WHERE id = ?`, entry.ID).Scan(&snapshotID); err != nil {
		_ = readTx.Rollback()
		t.Fatalf("establish WAL-pinning snapshot: %v", err)
	}

	deleteDone := make(chan error, 1)
	go func() {
		_, err := store.DeleteRecord(context.Background(), entry.ID)
		deleteDone <- err
	}()

	select {
	case err := <-deleteDone:
		_ = readTx.Rollback()
		t.Fatalf("DeleteRecord() returned before the WAL reader was released: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	if err := readTx.Rollback(); err != nil {
		t.Fatalf("release WAL-pinning transaction: %v", err)
	}

	select {
	case err := <-deleteDone:
		if err != nil {
			t.Fatalf("DeleteRecord() after releasing WAL reader: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("DeleteRecord() did not finish after the WAL reader was released")
	}
	if info, err := os.Stat(path + "-wal"); err == nil && info.Size() != 0 {
		t.Fatalf("WAL size after successful deletion = %d, want 0", info.Size())
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stat WAL after successful deletion: %v", err)
	}
}

func TestStoreConcurrentDeleteAndCloseDoesNotDeadlock(t *testing.T) {
	for iteration := range 10 {
		path := filepath.Join(t.TempDir(), "history.sqlite3")
		store := openTestStore(t, path, 0)
		entry := testEntry(iteration+1, time.Now().UTC(), "delete and close race")
		if _, err := store.Append(context.Background(), entry); err != nil {
			t.Fatalf("iteration %d append race fixture: %v", iteration, err)
		}

		start := make(chan struct{})
		deleteDone := make(chan error, 1)
		closeDone := make(chan error, 1)
		go func() {
			<-start
			_, err := store.DeleteRecord(context.Background(), entry.ID)
			deleteDone <- err
		}()
		go func() {
			<-start
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			closeDone <- store.Close(ctx)
		}()
		close(start)

		select {
		case err := <-deleteDone:
			if err != nil && !errors.Is(err, ErrClosed) {
				t.Fatalf("iteration %d DeleteRecord() error = %v", iteration, err)
			}
		case <-time.After(6 * time.Second):
			t.Fatalf("iteration %d DeleteRecord() deadlocked with Close()", iteration)
		}
		select {
		case err := <-closeDone:
			if err != nil {
				t.Fatalf("iteration %d Close() error = %v", iteration, err)
			}
		case <-time.After(6 * time.Second):
			t.Fatalf("iteration %d Close() deadlocked with DeleteRecord()", iteration)
		}
	}
}

func TestStoreRebuildsLegacyDatabaseWithoutSecureDeleteBaseline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.sqlite3")
	store := openTestStore(t, path, 0)
	closeTestStore(t, store)

	db, err := sql.Open("sqlite", "file:"+path+"?mode=rw")
	if err != nil {
		t.Fatalf("open legacy secure-delete fixture: %v", err)
	}
	marker := "legacy-insecure-deletion-marker-zxqv7391"
	for _, statement := range []string{
		`PRAGMA wal_checkpoint(TRUNCATE)`,
		`PRAGMA journal_mode=DELETE`,
		`PRAGMA secure_delete=OFF`,
		`DELETE FROM schema_metadata WHERE key = 'secure_delete_baseline'`,
		`CREATE TABLE legacy_deleted_content(value TEXT NOT NULL)`,
		`INSERT INTO legacy_deleted_content(value) VALUES('legacy-insecure-deletion-marker-zxqv7391')`,
		`DELETE FROM legacy_deleted_content`,
	} {
		if _, err := db.Exec(statement); err != nil {
			db.Close()
			t.Fatalf("prepare legacy secure-delete fixture with %q: %v", statement, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close legacy secure-delete fixture: %v", err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read legacy database fixture: %v", err)
	}
	if !bytes.Contains(before, []byte(marker)) {
		t.Fatal("legacy fixture does not contain insecurely deleted content")
	}

	store = openTestStore(t, path, 0)
	var baseline string
	if err := store.db.QueryRow(
		`SELECT value FROM schema_metadata WHERE key = ?`,
		secureBaselineKey,
	).Scan(&baseline); err != nil {
		t.Fatalf("read rebuilt secure-delete baseline: %v", err)
	}
	if baseline != "1" {
		t.Fatalf("secure-delete baseline = %q, want 1", baseline)
	}
	for _, current := range []string{path, path + "-wal", path + "-shm"} {
		content, err := os.ReadFile(current)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			t.Fatalf("read rebuilt database file %s: %v", current, err)
		}
		if bytes.Contains(content, []byte(marker)) {
			t.Fatalf("legacy deleted content remains in %s", filepath.Base(current))
		}
	}
	closeTestStore(t, store)
}

func TestStoreRebuildsAfterRollbackInvalidatesSecureDeleteBaseline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.sqlite3")
	store := openTestStore(t, path, 0)
	closeTestStore(t, store)

	db, err := sql.Open("sqlite", "file:"+path+"?mode=rw")
	if err != nil {
		t.Fatalf("open rollback secure-delete fixture: %v", err)
	}
	marker := "rollback-old-writer-deletion-marker-zxqv7391"
	for _, statement := range []string{
		`PRAGMA wal_checkpoint(TRUNCATE)`,
		`PRAGMA journal_mode=DELETE`,
		`PRAGMA secure_delete=OFF`,
		`CREATE TABLE rollback_deleted_content(value TEXT NOT NULL)`,
		`INSERT INTO rollback_deleted_content(value) VALUES('rollback-old-writer-deletion-marker-zxqv7391')`,
		`DELETE FROM rollback_deleted_content`,
		`DELETE FROM schema_metadata WHERE key = 'secure_delete_baseline'`,
	} {
		if _, err := db.Exec(statement); err != nil {
			db.Close()
			t.Fatalf("prepare rollback secure-delete fixture with %q: %v", statement, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close rollback secure-delete fixture: %v", err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read rollback database fixture: %v", err)
	}
	if !bytes.Contains(before, []byte(marker)) {
		t.Fatal("rollback fixture does not contain insecurely deleted content")
	}

	store = openTestStore(t, path, 0)
	for _, current := range []string{path, path + "-wal", path + "-shm"} {
		content, err := os.ReadFile(current)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			t.Fatalf("read rebuilt rollback database file %s: %v", current, err)
		}
		if bytes.Contains(content, []byte(marker)) {
			t.Fatalf("rollback writer content remains in %s", filepath.Base(current))
		}
	}
	closeTestStore(t, store)
}

func TestReaderOpensCheckpointedDatabaseWithoutWALSidecars(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "history.sqlite3")
	store := openTestStore(t, path, 0)
	if _, err := store.Append(context.Background(), testEntry(1, time.Now(), "cold reader")); err != nil {
		t.Fatalf("append cold-reader fixture: %v", err)
	}
	closeTestStore(t, store)
	for _, sidecar := range []string{path + "-wal", path + "-shm"} {
		if err := os.Remove(sidecar); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("remove database sidecar: %v", err)
		}
	}
	if err := os.Chmod(path, 0o440); err != nil {
		t.Fatalf("make database read-only: %v", err)
	}
	if err := os.Chmod(dir, 0o550); err != nil {
		t.Fatalf("make database directory read-only: %v", err)
	}
	defer func() {
		_ = os.Chmod(dir, 0o700)
		_ = os.Chmod(path, 0o600)
	}()

	reader := openTestReader(t, path)
	overview, err := reader.Overview(context.Background())
	if err != nil {
		reader.Close()
		t.Fatalf("read checkpointed database without sidecars: %v", err)
	}
	if overview.UniqueRecords != 1 || overview.RetainedRequests != 1 {
		t.Fatalf("unexpected cold-reader overview: %+v", overview)
	}
	if err := os.Chmod(dir, 0o750); err != nil {
		t.Fatalf("restore writable database directory: %v", err)
	}
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatalf("restore writable database: %v", err)
	}
	store = openTestStore(t, path, 0)
	if _, err := store.Append(context.Background(), testEntry(2, time.Now().Add(time.Second), "live reader")); err != nil {
		t.Fatalf("append live-reader fixture: %v", err)
	}
	closeTestStore(t, store)
	overview, err = reader.Overview(context.Background())
	if err != nil {
		t.Fatalf("refresh cold reader after missing the WAL window: %v", err)
	}
	if overview.UniqueRecords != 2 || overview.RetainedRequests != 2 {
		t.Fatalf("immutable reader did not refresh from the changed main database: %+v", overview)
	}
	store = openTestStore(t, path, 0)
	if _, err := store.Append(context.Background(), testEntry(3, time.Now().Add(2*time.Second), "promoted reader")); err != nil {
		t.Fatalf("append promotion fixture: %v", err)
	}
	overview, err = reader.Overview(context.Background())
	if err != nil {
		t.Fatalf("promote refreshed reader after writer startup: %v", err)
	}
	if overview.UniqueRecords != 3 || overview.RetainedRequests != 3 {
		t.Fatalf("immutable reader did not promote to live WAL mode: %+v", overview)
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("close cold reader: %v", err)
	}
	closeTestStore(t, store)
}

func TestStoreUpgradesSchemaV2AndPreservesDedupIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.sqlite3")
	store := openTestStore(t, path, 0)
	start := time.Now().UTC()
	if _, err := store.Append(context.Background(), testEntry(1, start, "v2 duplicate")); err != nil {
		t.Fatalf("append pre-upgrade fixture: %v", err)
	}
	closeTestStore(t, store)

	db, err := sql.Open("sqlite", "file:"+path+"?mode=rw")
	if err != nil {
		t.Fatalf("open schema downgrade fixture: %v", err)
	}
	if _, err := db.Exec(`ALTER TABLE records DROP COLUMN dedup_content_sha256`); err != nil {
		db.Close()
		t.Fatalf("remove v3 column from fixture: %v", err)
	}
	if _, err := db.Exec(
		`UPDATE schema_metadata SET value = '2' WHERE key = 'schema_version'`,
	); err != nil {
		db.Close()
		t.Fatalf("mark fixture as schema v2: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close schema downgrade fixture: %v", err)
	}

	store = openTestStore(t, path, 0)
	result, err := store.Append(
		context.Background(),
		testEntry(2, start.Add(time.Second), "v2 duplicate"),
	)
	if err != nil {
		t.Fatalf("append after v2 upgrade: %v", err)
	}
	if !result.Duplicate || result.OccurrenceCount != 2 || result.RecordID != testID(1) {
		t.Fatalf("v2 dedup index was not preserved: %+v", result)
	}
	closeTestStore(t, store)
	if _, err := VerifyDatabase(context.Background(), path, 4<<20); err != nil {
		t.Fatalf("verify upgraded v2 database: %v", err)
	}
}

func TestStoreDedupKeyIncludesKindAndModel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.sqlite3")
	store := openTestStore(t, path, 0)
	defer closeTestStore(t, store)

	base := testEntry(1, time.Now(), "same prompt")
	entries := []Entry{
		base,
		func() Entry {
			entry := testEntry(2, base.ReceivedAt.Add(time.Second), base.Prompt)
			entry.Model = "different-model"
			return entry
		}(),
		func() Entry {
			entry := testEntry(3, base.ReceivedAt.Add(2*time.Second), base.Prompt)
			entry.RequestKind = "moderations"
			return entry
		}(),
	}
	results, err := store.AppendBatch(context.Background(), entries)
	if err != nil {
		t.Fatalf("append distinct entries: %v", err)
	}
	for _, result := range results {
		if result.Duplicate || result.OccurrenceCount != 1 {
			t.Fatalf("distinct kind/model was deduplicated: %+v", result)
		}
	}
}

func TestStoreTracksFirstAndLatestMetadataForOutOfOrderEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.sqlite3")
	store := openTestStore(t, path, 0)
	base := time.Date(2026, 7, 25, 12, 0, 0, 0, time.UTC)
	late := testEntry(1, base.Add(time.Minute), "out of order")
	late.RemoteIP = "192.0.2.2"
	early := testEntry(2, base, "out of order")
	early.RemoteIP = "192.0.2.1"
	if _, err := store.AppendBatch(context.Background(), []Entry{late, early}); err != nil {
		t.Fatalf("append out-of-order entries: %v", err)
	}
	closeTestStore(t, store)

	reader := openTestReader(t, path)
	defer reader.Close()
	record, err := reader.Get(context.Background(), testID(1))
	if err != nil {
		t.Fatalf("get out-of-order record: %v", err)
	}
	if record.FirstSeenAt != base.Format(time.RFC3339Nano) ||
		record.LastSeenAt != base.Add(time.Minute).Format(time.RFC3339Nano) ||
		record.FirstRemoteIP != "192.0.2.1" ||
		record.LatestRemoteIP != "192.0.2.2" {
		t.Fatalf("unexpected out-of-order metadata: %+v", record)
	}
}

func TestStoreConcurrentDuplicatesHaveContiguousOccurrenceNumbers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.sqlite3")
	store := openTestStore(t, path, 0)
	defer closeTestStore(t, store)

	const requests = 200
	start := time.Now().UTC()
	results := make(chan AppendResult, requests)
	errs := make(chan error, requests)
	var workers sync.WaitGroup
	for index := 0; index < requests; index++ {
		workers.Add(1)
		go func(number int) {
			defer workers.Done()
			result, err := store.Append(
				context.Background(),
				testEntry(number+1, start.Add(time.Duration(number)*time.Microsecond), "concurrent duplicate"),
			)
			if err != nil {
				errs <- err
				return
			}
			results <- result
		}(index)
	}
	workers.Wait()
	close(results)
	close(errs)
	for err := range errs {
		t.Errorf("concurrent append: %v", err)
	}
	if t.Failed() {
		return
	}

	numbers := make([]int, 0, requests)
	uniqueResults := 0
	for result := range results {
		numbers = append(numbers, int(result.OccurrenceCount))
		if !result.Duplicate {
			uniqueResults++
		}
	}
	sort.Ints(numbers)
	if uniqueResults != 1 {
		t.Fatalf("unique append results = %d, want 1", uniqueResults)
	}
	for index, number := range numbers {
		if number != index+1 {
			t.Fatalf("occurrence number at %d = %d, want %d", index, number, index+1)
		}
	}

	reader := openTestReader(t, path)
	defer reader.Close()
	overview, err := reader.Overview(context.Background())
	if err != nil {
		t.Fatalf("read overview: %v", err)
	}
	if overview.UniqueRecords != 1 || overview.RetainedRequests != requests ||
		overview.DuplicateRequests != requests-1 {
		t.Fatalf("unexpected concurrent overview: %+v", overview)
	}
}

func TestStoreLargeDuplicateWorkloadStoresEachPromptBodyOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping large dedup workload in short mode")
	}
	path := filepath.Join(t.TempDir(), "history.sqlite3")
	store := openTestStore(t, path, 0)
	const requests = 16_012
	const uniquePrompts = 434
	const batchSize = 1000
	start := time.Date(2026, 7, 25, 0, 0, 0, 0, time.UTC)
	batch := make([]Entry, 0, batchSize)
	var rawPromptBytes uint64
	var uniquePromptBytes uint64
	seen := make(map[string]struct{}, uniquePrompts)
	uniqueResults := 0
	duplicateResults := 0

	flush := func() {
		t.Helper()
		results, err := store.AppendBatch(context.Background(), batch)
		if err != nil {
			t.Fatalf("append workload batch: %v", err)
		}
		for _, result := range results {
			if result.Duplicate {
				duplicateResults++
			} else {
				uniqueResults++
			}
		}
		batch = batch[:0]
	}
	for index := 0; index < requests; index++ {
		key := index % uniquePrompts
		prompt := fmt.Sprintf("prompt-%03d:", key) +
			strings.Repeat(" repeated production-like payload", 48)
		rawPromptBytes += uint64(len(prompt))
		if _, ok := seen[prompt]; !ok {
			seen[prompt] = struct{}{}
			uniquePromptBytes += uint64(len(prompt))
		}
		batch = append(batch, testEntry(index+1, start.Add(time.Duration(index)*time.Millisecond), prompt))
		if len(batch) == batchSize {
			flush()
		}
	}
	if len(batch) > 0 {
		flush()
	}
	closeTestStore(t, store)

	if uniqueResults != uniquePrompts || duplicateResults != requests-uniquePrompts {
		t.Fatalf(
			"unexpected workload counts: unique=%d duplicates=%d",
			uniqueResults,
			duplicateResults,
		)
	}
	verification, err := VerifyDatabase(context.Background(), path, 4<<20)
	if err != nil {
		t.Fatalf("verify workload database: %v", err)
	}
	if verification.UniqueRecords != uniquePrompts || verification.RetainedRequests != requests ||
		verification.PromptBytes != uniquePromptBytes {
		t.Fatalf("unexpected workload verification: %+v", verification)
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatalf("open workload database: %v", err)
	}
	var sourceCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sources`).Scan(&sourceCount); err != nil {
		db.Close()
		t.Fatalf("count normalized sources: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close workload database: %v", err)
	}
	if sourceCount != 250 {
		t.Fatalf("normalized source count = %d, want 250", sourceCount)
	}
	if rawPromptBytes < uniquePromptBytes*30 {
		t.Fatalf("workload did not contain enough duplicates: raw=%d unique=%d", rawPromptBytes, uniquePromptBytes)
	}
	if physicalBytes := databaseFilesSize(path); uint64(physicalBytes) >= rawPromptBytes/2 {
		t.Fatalf(
			"deduplicated database is unexpectedly large: database=%d raw_prompts=%d",
			physicalBytes,
			rawPromptBytes,
		)
	} else {
		t.Logf(
			"dedup workload: requests=%d unique=%d raw_prompt_bytes=%d database_bytes=%d",
			requests,
			uniquePrompts,
			rawPromptBytes,
			physicalBytes,
		)
	}
}

func TestReaderSearchesFullCompressedPromptAndPaginates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.sqlite3")
	store := openTestStore(t, path, 0)
	start := time.Date(2026, 7, 25, 0, 0, 0, 0, time.UTC)
	entries := []Entry{
		testEntry(1, start, strings.Repeat("prefix ", 20)+"deep-search-needle"),
		testEntry(2, start.Add(time.Second), "newest"),
		testEntry(3, start.Add(2*time.Second), "newest"),
	}
	entries[2].Model = "other-model"
	if _, err := store.AppendBatch(context.Background(), entries); err != nil {
		t.Fatalf("append search fixtures: %v", err)
	}
	closeTestStore(t, store)

	reader := openTestReaderWithPreview(t, path, 8)
	defer reader.Close()
	searchPage, err := reader.List(context.Background(), Query{Search: "DEEP-search-needle", Limit: 10})
	if err != nil {
		t.Fatalf("search full prompt: %v", err)
	}
	if len(searchPage.Records) != 1 || searchPage.Records[0].ID != testID(1) {
		t.Fatalf("unexpected full prompt search result: %+v", searchPage)
	}

	firstPage, err := reader.List(context.Background(), Query{Limit: 1})
	if err != nil {
		t.Fatalf("list first page: %v", err)
	}
	if len(firstPage.Records) != 1 || !firstPage.HasMore || firstPage.NextCursor == "" {
		t.Fatalf("unexpected first page: %+v", firstPage)
	}
	secondPage, err := reader.List(context.Background(), Query{Limit: 1, Cursor: firstPage.NextCursor})
	if err != nil {
		t.Fatalf("list second page: %v", err)
	}
	if len(secondPage.Records) != 1 || secondPage.Records[0].ID == firstPage.Records[0].ID {
		t.Fatalf("unexpected second page: %+v", secondPage)
	}
	if _, err := reader.List(context.Background(), Query{Cursor: "not-a-cursor"}); err != ErrInvalidCursor {
		t.Fatalf("invalid cursor error = %v, want %v", err, ErrInvalidCursor)
	}
}

func TestReaderFindMatchesFreezesAllFullTextMatches(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.sqlite3")
	store := openTestStore(t, path, 0)
	start := time.Date(2026, 7, 26, 3, 0, 0, 0, time.UTC)
	first := testEntry(1, start, strings.Repeat("prefix ", 20)+"snapshot-needle")
	second := testEntry(2, start.Add(time.Second), "SNAPSHOT-NEEDLE in another prompt")
	third := testEntry(3, start.Add(2*time.Second), "unmatched prompt")
	if _, err := store.AppendBatch(context.Background(), []Entry{first, second, third}); err != nil {
		t.Fatalf("append match fixtures: %v", err)
	}
	duplicate := testEntry(4, start.Add(3*time.Second), first.Prompt)
	if _, err := store.Append(context.Background(), duplicate); err != nil {
		t.Fatalf("append matching duplicate: %v", err)
	}
	closeTestStore(t, store)

	reader := openTestReaderWithPreview(t, path, 1)
	defer reader.Close()
	matches, err := reader.FindMatches(
		context.Background(),
		Query{Search: "snapshot-needle", Kind: "chat_completions"},
		MaxBulkDeleteRecords,
	)
	if err != nil {
		t.Fatalf("FindMatches() error = %v", err)
	}
	sort.Strings(matches.RecordIDs)
	expected := []string{testID(1), testID(2)}
	if matches.Records != 2 ||
		matches.Occurrences != 3 ||
		!slices.Equal(matches.RecordIDs, expected) {
		t.Fatalf("unexpected search matches: %+v", matches)
	}
	if _, err := reader.FindMatches(
		context.Background(),
		Query{Search: "snapshot-needle"},
		1,
	); !errors.Is(err, ErrTooManySearchMatches) {
		t.Fatalf("limited FindMatches() error = %v, want ErrTooManySearchMatches", err)
	}
	if _, err := reader.FindMatches(
		context.Background(),
		Query{},
		MaxBulkDeleteRecords,
	); !errors.Is(err, ErrSearchRequired) {
		t.Fatalf("blank FindMatches() error = %v, want ErrSearchRequired", err)
	}
	if _, err := reader.FindMatches(
		context.Background(),
		Query{Search: "needle", Cursor: "cursor"},
		MaxBulkDeleteRecords,
	); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("cursor FindMatches() error = %v, want ErrInvalidCursor", err)
	}
}

func TestRetentionRemovesExpiredOccurrencesButKeepsAllTimeCount(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.sqlite3")
	store := openTestStore(t, path, 0)
	old := time.Now().UTC().Add(-48 * time.Hour)
	current := time.Now().UTC()
	if _, err := store.AppendBatch(context.Background(), []Entry{
		testEntry(1, old, "partly retained"),
		testEntry(2, current, "partly retained"),
		testEntry(3, old, "fully expired"),
	}); err != nil {
		t.Fatalf("append retention fixtures: %v", err)
	}
	closeTestStore(t, store)

	store = openTestStore(t, path, 1)
	closeTestStore(t, store)
	reader := openTestReader(t, path)
	defer reader.Close()
	page, err := reader.List(context.Background(), Query{Limit: 10})
	if err != nil {
		t.Fatalf("list retained records: %v", err)
	}
	if len(page.Records) != 1 || page.Records[0].RequestCount != 2 ||
		page.Records[0].RetainedOccurrences != 1 {
		t.Fatalf("unexpected retained record: %+v", page)
	}
	occurrences, err := reader.ListOccurrences(context.Background(), page.Records[0].ID, 10, "")
	if err != nil {
		t.Fatalf("list retained occurrences: %v", err)
	}
	if len(occurrences.Occurrences) != 1 || occurrences.Occurrences[0].Number != 2 {
		t.Fatalf("unexpected retained occurrence sequence: %+v", occurrences)
	}
}

func TestRuntimeCleanupInvalidatesDeletedSourceCacheEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.sqlite3")
	store := openTestStore(t, path, 1)
	old := testEntry(1, time.Now().UTC().Add(-48*time.Hour), "expired source")
	if _, err := store.Append(context.Background(), old); err != nil {
		t.Fatalf("append expired source fixture: %v", err)
	}
	if err := store.cleanup(context.Background()); err != nil {
		t.Fatalf("run retention cleanup: %v", err)
	}
	current := testEntry(2, time.Now().UTC(), "current source")
	current.RemoteIP = old.RemoteIP
	current.UserAgent = old.UserAgent
	if _, err := store.Append(context.Background(), current); err != nil {
		t.Fatalf("append source after cache invalidation: %v", err)
	}
	closeTestStore(t, store)
}

func TestSizeCleanupDeletesOldestHistoryUntilUnderBudget(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.sqlite3")
	store := openTestStore(t, path, 0)
	start := time.Date(2026, 7, 25, 0, 0, 0, 0, time.UTC)
	entries := make([]Entry, 100)
	for index := range entries {
		entries[index] = testEntry(
			index+1,
			start.Add(time.Duration(index)*time.Second),
			pseudoRandomPrompt(index+1, 8<<10),
		)
	}
	if _, err := store.AppendBatch(context.Background(), entries); err != nil {
		t.Fatalf("append size-cleanup fixtures: %v", err)
	}
	before, err := logicalDatabaseSize(store.db)
	if err != nil {
		t.Fatalf("read size before cleanup: %v", err)
	}
	store.cfg.MaxTotalBytes = before * 3 / 4
	if err := store.cleanup(context.Background()); err != nil {
		t.Fatalf("run size cleanup: %v", err)
	}
	after, err := logicalDatabaseSize(store.db)
	if err != nil {
		t.Fatalf("read size after cleanup: %v", err)
	}
	if after > store.cfg.MaxTotalBytes {
		t.Fatalf("logical size after cleanup = %d, budget = %d", after, store.cfg.MaxTotalBytes)
	}
	reader := openTestReader(t, path)
	overview, err := reader.Overview(context.Background())
	if err != nil {
		reader.Close()
		t.Fatalf("read overview after size cleanup: %v", err)
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("close size-cleanup reader: %v", err)
	}
	if overview.UniqueRecords == 0 || overview.UniqueRecords >= 100 {
		t.Fatalf("size cleanup retained an unexpected number of records: %+v", overview)
	}
	closeTestStore(t, store)
	if _, err := VerifyDatabase(context.Background(), path, 4<<20); err != nil {
		t.Fatalf("verify database after size cleanup: %v", err)
	}
}

func TestStorageBudgetRejectionDoesNotStopWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.sqlite3")
	store := openTestStore(t, path, 0)
	store.cfg.MaxTotalBytes = 32 << 10
	if _, err := store.Append(
		context.Background(),
		testEntry(1, time.Now(), "temporarily over budget"),
	); !errors.Is(err, ErrStorageBudget) {
		t.Fatalf("append error = %v, want storage budget error", err)
	}
	if err := store.Err(); err != nil {
		t.Fatalf("storage budget rejection stopped the writer: %v", err)
	}

	store.cfg.MaxTotalBytes = 1 << 30
	if _, err := store.Append(
		context.Background(),
		testEntry(2, time.Now().Add(time.Second), "writer recovered"),
	); err != nil {
		t.Fatalf("append after increasing storage budget: %v", err)
	}
	closeTestStore(t, store)
}

func TestWriteAdmissionKeepsPinnedWALWithinStorageBudget(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.sqlite3")
	store := openTestStore(t, path, 0)
	if _, err := store.Append(context.Background(), testEntry(1, time.Now(), "reader snapshot")); err != nil {
		t.Fatalf("append snapshot fixture: %v", err)
	}
	readDB, err := openDatabase(path, true)
	if err != nil {
		t.Fatalf("open WAL-pinning reader: %v", err)
	}
	readTx, err := readDB.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		readDB.Close()
		t.Fatalf("begin WAL-pinning transaction: %v", err)
	}
	var count int
	if err := readTx.QueryRow(`SELECT COUNT(*) FROM records`).Scan(&count); err != nil {
		readTx.Rollback()
		readDB.Close()
		t.Fatalf("establish WAL-pinning snapshot: %v", err)
	}

	store.cfg.MaxTotalBytes = databaseFilesSize(path) + 8<<20
	rejected := false
	for index := 0; index < 100; index++ {
		_, err := store.Append(
			context.Background(),
			testEntry(index+2, time.Now().Add(time.Duration(index)*time.Second), pseudoRandomPrompt(index+1, 64<<10)),
		)
		if errors.Is(err, ErrStorageBudget) {
			rejected = true
			break
		}
		if err != nil {
			t.Fatalf("append with pinned WAL: %v", err)
		}
		if used := databaseFilesSize(path); used > store.cfg.MaxTotalBytes {
			t.Fatalf("database used %d bytes, budget %d", used, store.cfg.MaxTotalBytes)
		}
	}
	if !rejected {
		t.Fatal("write admission never rejected a batch near the pinned-WAL limit")
	}
	if err := store.Err(); err != nil {
		t.Fatalf("pinned-WAL budget rejection stopped the writer: %v", err)
	}
	if err := readTx.Rollback(); err != nil {
		t.Fatalf("release WAL-pinning transaction: %v", err)
	}
	if err := readDB.Close(); err != nil {
		t.Fatalf("close WAL-pinning reader: %v", err)
	}
	store.cfg.MaxTotalBytes = 1 << 30
	if _, err := store.Append(
		context.Background(),
		testEntry(1000, time.Now().Add(time.Hour), "after pinned reader"),
	); err != nil {
		t.Fatalf("append after releasing pinned reader: %v", err)
	}
	closeTestStore(t, store)
}

func TestStoreCloseSucceedsWhileReaderPinsWAL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.sqlite3")
	store := openTestStore(t, path, 0)
	if _, err := store.Append(context.Background(), testEntry(1, time.Now(), "before snapshot")); err != nil {
		t.Fatalf("append pre-snapshot fixture: %v", err)
	}
	readDB, err := openDatabase(path, true)
	if err != nil {
		t.Fatalf("open shutdown reader: %v", err)
	}
	readTx, err := readDB.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		readDB.Close()
		t.Fatalf("begin shutdown read transaction: %v", err)
	}
	var count int
	if err := readTx.QueryRow(`SELECT COUNT(*) FROM records`).Scan(&count); err != nil {
		readTx.Rollback()
		readDB.Close()
		t.Fatalf("establish shutdown reader snapshot: %v", err)
	}
	if _, err := store.Append(context.Background(), testEntry(2, time.Now().Add(time.Second), "after snapshot")); err != nil {
		readTx.Rollback()
		readDB.Close()
		t.Fatalf("append post-snapshot fixture: %v", err)
	}
	closeTestStore(t, store)
	if err := readTx.Rollback(); err != nil {
		t.Fatalf("release shutdown reader snapshot: %v", err)
	}
	if err := readDB.Close(); err != nil {
		t.Fatalf("close shutdown reader: %v", err)
	}

	store = openTestStore(t, path, 0)
	closeTestStore(t, store)
	verification, err := VerifyDatabase(context.Background(), path, 4<<20)
	if err != nil {
		t.Fatalf("verify database after pinned-WAL shutdown: %v", err)
	}
	if verification.RetainedRequests != 2 {
		t.Fatalf("retained requests after pinned-WAL shutdown = %d, want 2", verification.RetainedRequests)
	}
}

func TestImportLegacyDeduplicatesAndVerifyDetectsCorruption(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 7, 24, 10, 0, 0, 0, time.UTC)
	writeLegacyFile(t, filepath.Join(dir, "prompt-20260724T100000.jsonl.zst"), []Entry{
		testEntry(1, start, "legacy duplicate"),
		testEntry(2, start.Add(time.Second), "legacy unique"),
	})
	writeLegacyFile(t, filepath.Join(dir, "prompt-20260724T100100.jsonl.zst"), []Entry{
		testEntry(3, start.Add(time.Minute), "legacy duplicate"),
	})

	path := filepath.Join(t.TempDir(), "migrated.sqlite3")
	store := openTestStore(t, path, 0)
	report, err := ImportLegacy(context.Background(), dir, store, 2, 4<<20)
	if err != nil {
		t.Fatalf("import legacy logs: %v", err)
	}
	closeTestStore(t, store)
	if report.SourceFiles != 2 || report.InputRequests != 3 ||
		report.UniqueRecords != 2 || report.DuplicateRequests != 1 {
		t.Fatalf("unexpected migration report: %+v", report)
	}
	verification, err := VerifyDatabase(context.Background(), path, 4<<20)
	if err != nil {
		t.Fatalf("verify migrated database: %v", err)
	}
	if verification.UniqueRecords != 2 || verification.RetainedRequests != 3 {
		t.Fatalf("unexpected verification report: %+v", verification)
	}

	db, err := sql.Open("sqlite", "file:"+path+"?mode=rw")
	if err != nil {
		t.Fatalf("open database for corruption fixture: %v", err)
	}
	if _, err := db.Exec(`UPDATE records SET prompt_zstd = X'010203' WHERE id = ?`, testID(1)); err != nil {
		db.Close()
		t.Fatalf("corrupt compressed prompt: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close corruption fixture database: %v", err)
	}
	if _, err := VerifyDatabase(context.Background(), path, 4<<20); err == nil {
		t.Fatal("VerifyDatabase accepted a corrupted compressed prompt")
	}
}

func TestImportLegacyRecoversCompleteFrameFromPartialFile(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 7, 25, 0, 0, 0, 0, time.UTC)
	complete := encodeLegacyFrame(t, []Entry{testEntry(1, start, "complete partial record")})
	incomplete := encodeLegacyFrame(t, []Entry{
		testEntry(2, start.Add(time.Second), strings.Repeat("incomplete record ", 4096)),
	})
	if len(incomplete) < 4 {
		t.Fatal("compressed incomplete fixture is unexpectedly small")
	}
	partial := append(append([]byte(nil), complete...), incomplete[:len(incomplete)/2]...)
	if err := os.WriteFile(
		filepath.Join(dir, "prompts.jsonl.zst.partial"),
		partial,
		0o600,
	); err != nil {
		t.Fatalf("write partial legacy fixture: %v", err)
	}

	path := filepath.Join(t.TempDir(), "migrated.sqlite3")
	store := openTestStore(t, path, 0)
	report, err := ImportLegacy(context.Background(), dir, store, 100, 4<<20)
	if err != nil {
		t.Fatalf("import recoverable partial log: %v", err)
	}
	closeTestStore(t, store)
	if report.InputRequests != 1 || report.UniqueRecords != 1 {
		t.Fatalf("unexpected partial migration report: %+v", report)
	}
}

func TestImportLegacyPreservesSourceOrderAcrossBatchesAndFiles(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 7, 25, 0, 0, 0, 0, time.UTC)
	sourceOrder := []Entry{
		testEntry(1, start.Add(3*time.Second), "ordered duplicate"),
		testEntry(2, start.Add(time.Second), "ordered duplicate"),
		testEntry(3, start.Add(4*time.Second), "ordered duplicate"),
		testEntry(4, start.Add(2*time.Second), "ordered duplicate"),
	}
	writeLegacyFile(t, filepath.Join(dir, "prompt-20260725T000000.jsonl.zst"), sourceOrder[:2])
	writeLegacyFile(t, filepath.Join(dir, "prompt-20260725T000100.jsonl.zst"), sourceOrder[2:])

	path := filepath.Join(t.TempDir(), "migrated.sqlite3")
	store := openTestStore(t, path, 0)
	report, err := ImportLegacy(context.Background(), dir, store, 2, 4<<20)
	if err != nil {
		t.Fatalf("import source-order fixtures: %v", err)
	}
	closeTestStore(t, store)
	if report.InputRequests != 4 || report.UniqueRecords != 1 || report.DuplicateRequests != 3 {
		t.Fatalf("unexpected source-order migration report: %+v", report)
	}

	reader := openTestReader(t, path)
	defer reader.Close()
	page, err := reader.ListOccurrences(context.Background(), testID(1), 10, "")
	if err != nil {
		t.Fatalf("list source-order occurrences: %v", err)
	}
	if len(page.Occurrences) != len(sourceOrder) {
		t.Fatalf("occurrence count = %d, want %d", len(page.Occurrences), len(sourceOrder))
	}
	for index, occurrence := range page.Occurrences {
		sourceIndex := len(sourceOrder) - 1 - index
		if occurrence.Number != uint64(sourceIndex+1) ||
			occurrence.ReceivedAt != sourceOrder[sourceIndex].ReceivedAt.UTC().Format(time.RFC3339Nano) {
			t.Fatalf("occurrence %d does not preserve source order: %+v", index, occurrence)
		}
	}
}

func TestStoreRejectsMismatchedPromptDigest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.sqlite3")
	store := openTestStore(t, path, 0)
	defer closeTestStore(t, store)
	entry := testEntry(1, time.Now(), "body")
	entry.PromptSHA256 = strings.Repeat("0", 64)
	if _, err := store.Append(context.Background(), entry); err == nil {
		t.Fatal("Append accepted a digest that does not match the prompt")
	}
}

func TestStoreRejectsOversizedIndexedMetadata(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.sqlite3")
	store := openTestStore(t, path, 0)
	defer closeTestStore(t, store)
	entry := testEntry(1, time.Now(), "body")
	entry.Model = strings.Repeat("m", maxModelBytes+1)
	if _, err := store.Append(context.Background(), entry); err == nil {
		t.Fatal("Append accepted an oversized model")
	}
	entry = testEntry(2, time.Now().Add(time.Second), "valid after rejection")
	if _, err := store.Append(context.Background(), entry); err != nil {
		t.Fatalf("metadata validation rejection stopped the writer: %v", err)
	}
}

func assertSingleRecord(
	t *testing.T,
	reader *Reader,
	id string,
	prompt string,
	requestCount uint64,
	retainedCount uint64,
) {
	t.Helper()
	page, err := reader.List(context.Background(), Query{Limit: 10})
	if err != nil {
		t.Fatalf("list records: %v", err)
	}
	if len(page.Records) != 1 {
		t.Fatalf("record count = %d, want 1", len(page.Records))
	}
	summary := page.Records[0]
	if summary.ID != id || summary.RequestCount != requestCount ||
		summary.RetainedOccurrences != retainedCount {
		t.Fatalf("unexpected record summary: %+v", summary)
	}
	record, err := reader.Get(context.Background(), id)
	if err != nil {
		t.Fatalf("get record: %v", err)
	}
	if record.Prompt != prompt || record.RequestCount != requestCount ||
		record.RetainedOccurrences != retainedCount {
		t.Fatalf("unexpected record: %+v", record)
	}
}

func openTestStore(t *testing.T, path string, retentionDays int) *Store {
	t.Helper()
	store, err := New(Config{
		Path:            path,
		QueueCapacity:   256,
		MaxQueueBytes:   64 << 20,
		MaxBatchEntries: 128,
		BatchWindow:     time.Millisecond,
		RetentionDays:   retentionDays,
		MaxTotalBytes:   0,
		CleanupInterval: time.Hour,
		ZstdLevel:       3,
		PreviewRunes:    8,
	})
	if err != nil {
		t.Fatalf("open test store: %v", err)
	}
	return store
}

func closeTestStore(t *testing.T, store *Store) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := store.Close(ctx); err != nil {
		t.Fatalf("close test store: %v", err)
	}
}

func openTestReader(t *testing.T, path string) *Reader {
	t.Helper()
	return openTestReaderWithPreview(t, path, 64)
}

func openTestReaderWithPreview(t *testing.T, path string, candidateSize int) *Reader {
	t.Helper()
	reader, err := NewReader(ReaderConfig{
		Path:                path,
		DefaultPageSize:     10,
		MaxPageSize:         100,
		MaxRecordBytes:      4 << 20,
		MaxConcurrentReads:  4,
		SearchCandidateSize: candidateSize,
	})
	if err != nil {
		t.Fatalf("open test reader: %v", err)
	}
	return reader
}

func testEntry(number int, receivedAt time.Time, prompt string) Entry {
	entry := Entry{
		ID:          testID(number),
		ReceivedAt:  receivedAt,
		RequestKind: "chat_completions",
		Model:       "test-model",
		Prompt:      prompt,
		RemoteIP:    fmt.Sprintf("192.0.2.%d", number%250+1),
		UserAgent:   "auditstore-test",
	}
	entry.PromptSHA256 = entry.PromptDigest()
	return entry
}

func testID(number int) string {
	return fmt.Sprintf("%032x", number)
}

func pseudoRandomPrompt(seed int, size int) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	value := uint32(seed)
	output := make([]byte, size)
	for index := range output {
		value ^= value << 13
		value ^= value >> 17
		value ^= value << 5
		output[index] = alphabet[int(value)%len(alphabet)]
	}
	return string(output)
}

func writeLegacyFile(t *testing.T, path string, entries []Entry) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("create legacy log: %v", err)
	}
	compressor, err := zstd.NewWriter(file, zstd.WithEncoderConcurrency(1))
	if err != nil {
		file.Close()
		t.Fatalf("create legacy compressor: %v", err)
	}
	encoder := json.NewEncoder(compressor)
	for _, entry := range entries {
		record := legacyRecord{
			ID:           entry.ID,
			ReceivedAt:   entry.ReceivedAt.UTC().Format(time.RFC3339Nano),
			RequestKind:  entry.RequestKind,
			Model:        entry.Model,
			Prompt:       entry.Prompt,
			PromptSHA256: entry.PromptSHA256,
			RemoteIP:     entry.RemoteIP,
			UserAgent:    entry.UserAgent,
		}
		if err := encoder.Encode(record); err != nil {
			compressor.Close()
			file.Close()
			t.Fatalf("write legacy record: %v", err)
		}
	}
	if err := compressor.Close(); err != nil {
		file.Close()
		t.Fatalf("close legacy compressor: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close legacy log: %v", err)
	}
}

func encodeLegacyFrame(t *testing.T, entries []Entry) []byte {
	t.Helper()
	var raw bytes.Buffer
	encoder := json.NewEncoder(&raw)
	for _, entry := range entries {
		record := legacyRecord{
			ID:           entry.ID,
			ReceivedAt:   entry.ReceivedAt.UTC().Format(time.RFC3339Nano),
			RequestKind:  entry.RequestKind,
			Model:        entry.Model,
			Prompt:       entry.Prompt,
			PromptSHA256: entry.PromptSHA256,
			RemoteIP:     entry.RemoteIP,
			UserAgent:    entry.UserAgent,
		}
		if err := encoder.Encode(record); err != nil {
			t.Fatalf("encode legacy frame record: %v", err)
		}
	}
	compressor, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
	if err != nil {
		t.Fatalf("create legacy frame compressor: %v", err)
	}
	compressed := compressor.EncodeAll(raw.Bytes(), nil)
	if err := compressor.Close(); err != nil {
		t.Fatalf("close legacy frame compressor: %v", err)
	}
	return compressed
}
