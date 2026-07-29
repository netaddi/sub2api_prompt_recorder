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

	"prompt-recorder/internal/api"
	"prompt-recorder/internal/auditstore"
	"prompt-recorder/internal/config"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--self-test" {
		fmt.Println("sub2api-prompt-recorder/bulk-delete-v2")
		return
	}
	syscall.Umask(0o027)
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	cfg, err := config.Load()
	if err != nil {
		logger.Error("configuration invalid", "error", err)
		os.Exit(1)
	}
	writer, err := auditstore.New(auditstore.Config{
		Path:                cfg.DatabasePath,
		LegacyArchiveDir:    cfg.LegacyArchiveDir,
		LegacyReplicaMarker: cfg.LegacyReplicaMarker,
		QueueCapacity:       cfg.QueueCapacity,
		MaxQueueBytes:       cfg.MaxQueueBytes,
		MaxBatchEntries:     cfg.MaxBatchEntries,
		BatchWindow:         cfg.BatchWindow,
		RetentionDays:       cfg.RetentionDays,
		MaxTotalBytes:       cfg.MaxTotalBytes,
		ZstdLevel:           cfg.ZstdLevel,
		CleanupInterval:     cfg.CleanupInterval,
		PreviewRunes:        cfg.PreviewRunes,
	})
	if err != nil {
		logger.Error("storage initialization failed", "error", err)
		os.Exit(1)
	}
	apiServer, err := api.New(api.Config{
		AuthToken:         cfg.AuthToken,
		AdminToken:        cfg.AdminToken,
		ModelID:           cfg.ModelID,
		MaxBodyBytes:      cfg.MaxBodyBytes,
		TrustProxyHeaders: cfg.TrustProxyHeaders,
	}, writer)
	if err != nil {
		logger.Error("API initialization failed", "error", err)
		os.Exit(1)
	}

	publicHTTPServer := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           apiServer.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      45 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    32 << 10,
	}
	adminHTTPServer := &http.Server{
		Addr:              cfg.AdminListenAddr,
		Handler:           apiServer.AdminHandler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      125 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    16 << 10,
	}
	type serverResult struct {
		name string
		err  error
	}
	serverErr := make(chan serverResult, 2)
	go func() {
		logger.Info("prompt recorder listening",
			"address", cfg.ListenAddr,
			"database", cfg.DatabasePath,
			"model", cfg.ModelID,
			"retention_days", cfg.RetentionDays,
			"max_total_bytes", cfg.MaxTotalBytes,
		)
		err := publicHTTPServer.ListenAndServe()
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- serverResult{name: "public", err: err}
			return
		}
		serverErr <- serverResult{name: "public"}
	}()
	go func() {
		logger.Info("prompt recorder admin listening", "address", cfg.AdminListenAddr)
		listener, err := net.Listen("tcp4", cfg.AdminListenAddr)
		if err == nil {
			err = adminHTTPServer.Serve(listener)
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- serverResult{name: "admin", err: err}
			return
		}
		serverErr <- serverResult{name: "admin"}
	}()

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	var shutdownReason string
	exitFailure := false
	select {
	case sig := <-signals:
		shutdownReason = sig.String()
	case result := <-serverErr:
		exitFailure = true
		if result.err != nil {
			logger.Error("HTTP server failed", "listener", result.name, "error", result.err)
		} else {
			logger.Error("HTTP server stopped unexpectedly", "listener", result.name)
		}
		shutdownReason = result.name + "_server_exit"
	case <-writer.Done():
		if err := writer.Err(); err != nil {
			logger.Error("storage writer stopped", "error", err)
		} else {
			logger.Error("storage writer stopped unexpectedly")
		}
		shutdownReason = "storage_exit"
		exitFailure = true
	}
	logger.Info("shutting down", "reason", shutdownReason)

	ctx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	if err := publicHTTPServer.Shutdown(ctx); err != nil {
		logger.Error("public HTTP shutdown failed", "error", err)
	}
	if err := adminHTTPServer.Shutdown(ctx); err != nil {
		logger.Error("admin HTTP shutdown failed", "error", err)
	}
	if err := writer.Close(ctx); err != nil {
		logger.Error("storage shutdown failed", "error", err)
		os.Exit(1)
	}
	logger.Info("shutdown complete", "records_written", writer.Snapshot().Written)
	if exitFailure {
		os.Exit(1)
	}
}
