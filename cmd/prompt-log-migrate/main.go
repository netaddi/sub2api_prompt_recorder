package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"prompt-recorder/internal/auditstore"
)

func main() {
	syscall.Umask(0o027)
	if len(os.Args) == 2 && os.Args[1] == "--self-test" {
		fmt.Println("sub2api-prompt-log-migrate/delete-canary-v1")
		return
	}
	if len(os.Args) < 2 {
		fail(errors.New("usage: prompt-log-migrate <import|verify|delete-record> [options]"))
	}
	switch os.Args[1] {
	case "import":
		runImport(os.Args[2:])
	case "verify":
		runVerify(os.Args[2:])
	case "delete-record":
		runDeleteRecord(os.Args[2:])
	default:
		fail(fmt.Errorf("unknown command %q", os.Args[1]))
	}
}

func runDeleteRecord(arguments []string) {
	flags := flag.NewFlagSet("delete-record", flag.ContinueOnError)
	target := flags.String("target", "", "SQLite audit database")
	recordID := flags.String("id", "", "32-character prompt record ID")
	expectedModel := flags.String("expected-model", "", "expected canary model")
	expectedPrompt := flags.String("expected-prompt", "", "expected complete canary prompt")
	if err := flags.Parse(arguments); err != nil {
		fail(err)
	}
	if *target == "" || !filepath.IsAbs(*target) {
		fail(errors.New("target must be an absolute path"))
	}
	validCanary := (*expectedModel == "prompt-recorder-deployment" &&
		strings.HasPrefix(*expectedPrompt, "prompt-recorder-dedup-deploy-")) ||
		(*expectedModel == "prompt-recorder-maintenance" &&
			strings.HasPrefix(*expectedPrompt, "prompt-recorder-canary-"))
	if !validCanary {
		fail(errors.New("delete-record is restricted to an expected deployment or maintenance canary"))
	}
	store, err := auditstore.New(auditstore.Config{
		Path:            *target,
		QueueCapacity:   1,
		MaxQueueBytes:   8 << 20,
		MaxBatchEntries: 1,
		BatchWindow:     time.Millisecond,
		RetentionDays:   0,
		MaxTotalBytes:   0,
		CleanupInterval: time.Hour,
		ZstdLevel:       3,
		PreviewRunes:    320,
	})
	if err != nil {
		fail(err)
	}
	reader, err := auditstore.NewReader(auditstore.ReaderConfig{
		Path:                *target,
		DefaultPageSize:     1,
		MaxPageSize:         1,
		MaxRecordBytes:      4 << 20,
		MaxConcurrentReads:  1,
		SearchCandidateSize: 1,
	})
	if err != nil {
		closeStore(store)
		fail(err)
	}
	record, err := reader.Get(context.Background(), *recordID)
	readerCloseErr := reader.Close()
	if err != nil {
		closeStore(store)
		fail(err)
	}
	if readerCloseErr != nil {
		closeStore(store)
		fail(readerCloseErr)
	}
	if record.RequestKind != "chat_completions" ||
		record.Model != *expectedModel ||
		record.Prompt != *expectedPrompt {
		closeStore(store)
		fail(errors.New("record does not match the expected canary"))
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	result, deleteErr := store.DeleteRecord(ctx, *recordID)
	cancel()
	closeCtx, closeCancel := context.WithTimeout(context.Background(), time.Minute)
	closeErr := store.Close(closeCtx)
	closeCancel()
	if deleteErr != nil {
		fail(deleteErr)
	}
	if closeErr != nil {
		fail(closeErr)
	}
	writeJSON(map[string]any{
		"status":              "ok",
		"deleted_occurrences": result.DeletedOccurrences,
		"deleted_sources":     result.DeletedSources,
	})
}

func closeStore(store *auditstore.Store) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	_ = store.Close(ctx)
}

func runImport(arguments []string) {
	flags := flag.NewFlagSet("import", flag.ContinueOnError)
	sourceDir := flags.String("source-dir", "", "legacy zstd log directory")
	target := flags.String("target", "", "new SQLite audit database")
	batchSize := flags.Int("batch-size", 1000, "records per migration transaction")
	maxRecordBytes := flags.Int("max-record-bytes", 4<<20, "maximum legacy JSON record size")
	if err := flags.Parse(arguments); err != nil {
		fail(err)
	}
	if *sourceDir == "" || *target == "" || !filepath.IsAbs(*sourceDir) || !filepath.IsAbs(*target) {
		fail(errors.New("source-dir and target must be absolute paths"))
	}
	if _, err := os.Lstat(*target); err == nil {
		fail(fmt.Errorf("target already exists: %s", *target))
	} else if !errors.Is(err, os.ErrNotExist) {
		fail(fmt.Errorf("inspect migration target: %w", err))
	}
	store, err := auditstore.New(auditstore.Config{
		Path:            *target,
		QueueCapacity:   16,
		MaxQueueBytes:   256 << 20,
		MaxBatchEntries: max(*batchSize, 1000),
		BatchWindow:     time.Millisecond,
		RetentionDays:   0,
		MaxTotalBytes:   0,
		CleanupInterval: time.Hour,
		ZstdLevel:       3,
		PreviewRunes:    320,
	})
	if err != nil {
		fail(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	report, importErr := auditstore.ImportLegacy(ctx, *sourceDir, store, *batchSize, *maxRecordBytes)
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Minute)
	closeErr := store.Close(closeCtx)
	closeCancel()
	if importErr != nil {
		fail(importErr)
	}
	if closeErr != nil {
		fail(closeErr)
	}
	verification, err := auditstore.VerifyDatabase(ctx, *target, *maxRecordBytes)
	if err != nil {
		fail(err)
	}
	if verification.RetainedRequests != report.InputRequests ||
		verification.UniqueRecords != report.UniqueRecords {
		fail(errors.New("migration verification counters do not match import counters"))
	}
	writeJSON(map[string]any{
		"status":       "ok",
		"migration":    report,
		"verification": verification,
	})
}

func runVerify(arguments []string) {
	flags := flag.NewFlagSet("verify", flag.ContinueOnError)
	target := flags.String("target", "", "SQLite audit database")
	maxRecordBytes := flags.Int("max-record-bytes", 4<<20, "maximum uncompressed prompt size")
	if err := flags.Parse(arguments); err != nil {
		fail(err)
	}
	if *target == "" || !filepath.IsAbs(*target) {
		fail(errors.New("target must be an absolute path"))
	}
	report, err := auditstore.VerifyDatabase(context.Background(), *target, *maxRecordBytes)
	if err != nil {
		fail(err)
	}
	writeJSON(map[string]any{"status": "ok", "verification": report})
}

func writeJSON(value any) {
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		fail(err)
	}
}

func fail(err error) {
	_, _ = fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}
