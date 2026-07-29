package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"prompt-recorder/internal/auditstore"
	"prompt-recorder/internal/viewer"
	"prompt-recorder/internal/viewerconfig"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--self-test" {
		fmt.Println("sub2api-prompt-history-viewer/bulk-delete-v2")
		return
	}
	syscall.Umask(0o027)
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	cfg, err := viewerconfig.Load()
	if err != nil {
		logger.Error("configuration invalid", "error", err)
		os.Exit(1)
	}
	reader, err := auditstore.NewReader(auditstore.ReaderConfig{
		Path:                cfg.DatabasePath,
		DefaultPageSize:     cfg.DefaultPageSize,
		MaxPageSize:         cfg.MaxPageSize,
		MaxRecordBytes:      cfg.MaxRecordBytes,
		MaxConcurrentReads:  cfg.MaxConcurrentReads,
		SearchCandidateSize: cfg.SearchCandidateSize,
	})
	if err != nil {
		logger.Error("history reader initialization failed", "error", err)
		os.Exit(1)
	}
	defer reader.Close()
	deleter, err := viewer.NewRecorderDeleter(cfg.RecorderAdminURL, cfg.RecorderAdminToken)
	if err != nil {
		logger.Error("history deleter initialization failed", "error", err)
		os.Exit(1)
	}
	viewerServer, err := viewer.New(viewer.Config{
		Username:      cfg.Username,
		Password:      cfg.Password,
		SessionKey:    cfg.SessionKey,
		MaxPageSize:   cfg.MaxPageSize,
		QueryTimeout:  cfg.QueryTimeout,
		DeleteTimeout: cfg.DeleteTimeout,
		RememberFor:   time.Duration(cfg.RememberDays) * 24 * time.Hour,
		Deleter:       deleter,
		Logger:        logger,
	}, reader)
	if err != nil {
		logger.Error("viewer initialization failed", "error", err)
		os.Exit(1)
	}

	httpServer := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           viewerServer.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       45 * time.Second,
		WriteTimeout:      125 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    32 << 10,
	}
	serverErr := make(chan error, 1)
	go func() {
		logger.Info("prompt history viewer listening",
			"address", cfg.ListenAddr,
			"database", cfg.DatabasePath,
			"default_page_size", cfg.DefaultPageSize,
			"max_concurrent_reads", cfg.MaxConcurrentReads,
		)
		listener, err := net.Listen("tcp4", cfg.ListenAddr)
		if err == nil {
			err = httpServer.Serve(listener)
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
			return
		}
		serverErr <- nil
	}()

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	exitFailure := false
	var reason string
	select {
	case sig := <-signals:
		reason = sig.String()
	case err := <-serverErr:
		reason = "server_exit"
		if err != nil {
			exitFailure = true
			logger.Error("HTTP server failed", "error", err)
		}
	}
	logger.Info("shutting down", "reason", reason)
	ctx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	if err := httpServer.Shutdown(ctx); err != nil {
		logger.Error("HTTP shutdown failed", "error", err)
		os.Exit(1)
	}
	logger.Info("shutdown complete")
	if exitFailure {
		os.Exit(1)
	}
}
