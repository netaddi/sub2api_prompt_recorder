package config

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	defaultListenAddr            = "0.0.0.0:58800"
	defaultAdminListenAddr       = "0.0.0.0:8802"
	defaultModelID               = "prompt-recorder-safe"
	defaultMaxBodyBytes    int64 = 2 << 20
	defaultQueueCapacity         = 8192
	defaultMaxQueueBytes   int64 = 128 << 20
	defaultMaxBatchEntries       = 256
	defaultBatchWindow           = 10 * time.Millisecond
	defaultRetentionDays         = 90
	defaultMaxTotalBytes   int64 = 80 << 30
	defaultZstdLevel             = 3
	defaultCleanupInterval       = 15 * time.Minute
	defaultShutdownTimeout       = 150 * time.Second
	defaultPreviewRunes          = 320
)

type Config struct {
	ListenAddr          string
	AdminListenAddr     string
	DatabasePath        string
	LegacyArchiveDir    string
	LegacyReplicaMarker string
	AuthToken           string
	AdminToken          string
	ModelID             string
	MaxBodyBytes        int64
	QueueCapacity       int
	MaxQueueBytes       int64
	MaxBatchEntries     int
	BatchWindow         time.Duration
	RetentionDays       int
	MaxTotalBytes       int64
	ZstdLevel           int
	CleanupInterval     time.Duration
	ShutdownTimeout     time.Duration
	TrustProxyHeaders   bool
	PreviewRunes        int
}

func Load() (Config, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Config{}, fmt.Errorf("resolve home directory: %w", err)
	}
	maxBodyBytes, err := envInt64("MAX_BODY_BYTES", defaultMaxBodyBytes)
	if err != nil {
		return Config{}, err
	}
	queueCapacity, err := envInt("QUEUE_CAPACITY", defaultQueueCapacity)
	if err != nil {
		return Config{}, err
	}
	maxQueueBytes, err := envInt64("MAX_QUEUE_BYTES", defaultMaxQueueBytes)
	if err != nil {
		return Config{}, err
	}
	maxBatchEntries, err := envInt("MAX_BATCH_ENTRIES", defaultMaxBatchEntries)
	if err != nil {
		return Config{}, err
	}
	batchWindow, err := envDuration("BATCH_WINDOW", defaultBatchWindow)
	if err != nil {
		return Config{}, err
	}
	retentionDays, err := envInt("RETENTION_DAYS", defaultRetentionDays)
	if err != nil {
		return Config{}, err
	}
	maxTotalBytes, err := envInt64("MAX_TOTAL_BYTES", defaultMaxTotalBytes)
	if err != nil {
		return Config{}, err
	}
	zstdLevel, err := envInt("ZSTD_LEVEL", defaultZstdLevel)
	if err != nil {
		return Config{}, err
	}
	cleanupInterval, err := envDuration("CLEANUP_INTERVAL", defaultCleanupInterval)
	if err != nil {
		return Config{}, err
	}
	shutdownTimeout, err := envDuration("SHUTDOWN_TIMEOUT", defaultShutdownTimeout)
	if err != nil {
		return Config{}, err
	}
	trustProxyHeaders, err := envBool("TRUST_PROXY_HEADERS", false)
	if err != nil {
		return Config{}, err
	}
	previewRunes, err := envInt("PREVIEW_RUNES", defaultPreviewRunes)
	if err != nil {
		return Config{}, err
	}
	cfg := Config{
		ListenAddr:          envString("LISTEN_ADDR", defaultListenAddr),
		AdminListenAddr:     envString("ADMIN_LISTEN_ADDR", defaultAdminListenAddr),
		DatabasePath:        envString("DB_PATH", filepath.Join(home, "prompt-history.sqlite3")),
		LegacyArchiveDir:    strings.TrimSpace(os.Getenv("LEGACY_ARCHIVE_DIR")),
		LegacyReplicaMarker: strings.TrimSpace(os.Getenv("LEGACY_REPLICA_MARKER")),
		AuthToken:           strings.TrimSpace(os.Getenv("AUTH_TOKEN")),
		AdminToken:          strings.TrimSpace(os.Getenv("ADMIN_TOKEN")),
		ModelID:             envString("MODEL_ID", defaultModelID),
		MaxBodyBytes:        maxBodyBytes,
		QueueCapacity:       queueCapacity,
		MaxQueueBytes:       maxQueueBytes,
		MaxBatchEntries:     maxBatchEntries,
		BatchWindow:         batchWindow,
		RetentionDays:       retentionDays,
		MaxTotalBytes:       maxTotalBytes,
		ZstdLevel:           zstdLevel,
		CleanupInterval:     cleanupInterval,
		ShutdownTimeout:     shutdownTimeout,
		TrustProxyHeaders:   trustProxyHeaders,
		PreviewRunes:        previewRunes,
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func (c Config) Validate() error {
	if strings.TrimSpace(c.ListenAddr) == "" {
		return errors.New("LISTEN_ADDR is required")
	}
	if _, _, err := net.SplitHostPort(c.ListenAddr); err != nil {
		return fmt.Errorf("invalid LISTEN_ADDR: %w", err)
	}
	adminHost, _, err := net.SplitHostPort(c.AdminListenAddr)
	if err != nil {
		return fmt.Errorf("invalid ADMIN_LISTEN_ADDR: %w", err)
	}
	adminIP := net.ParseIP(adminHost)
	if adminIP == nil || adminIP.To4() == nil {
		return errors.New("ADMIN_LISTEN_ADDR must use an IPv4 address")
	}
	if !adminIP.IsLoopback() && !adminIP.IsPrivate() && !adminIP.Equal(net.IPv4zero) {
		return errors.New("ADMIN_LISTEN_ADDR must use a loopback, private, or 0.0.0.0 address")
	}
	if !filepath.IsAbs(c.DatabasePath) {
		return errors.New("DB_PATH must be an absolute path")
	}
	if c.LegacyArchiveDir != "" && !filepath.IsAbs(c.LegacyArchiveDir) {
		return errors.New("LEGACY_ARCHIVE_DIR must be an absolute path")
	}
	if c.LegacyReplicaMarker != "" && !filepath.IsAbs(c.LegacyReplicaMarker) {
		return errors.New("LEGACY_REPLICA_MARKER must be an absolute path")
	}
	if len(c.AuthToken) < 32 {
		return errors.New("AUTH_TOKEN must contain at least 32 characters")
	}
	if len(c.AdminToken) < 32 {
		return errors.New("ADMIN_TOKEN must contain at least 32 characters")
	}
	if c.AdminToken == c.AuthToken {
		return errors.New("ADMIN_TOKEN must differ from AUTH_TOKEN")
	}
	if strings.TrimSpace(c.ModelID) == "" {
		return errors.New("MODEL_ID is required")
	}
	if c.MaxBodyBytes < 1024 || c.MaxBodyBytes > 64<<20 {
		return errors.New("MAX_BODY_BYTES must be between 1 KiB and 64 MiB")
	}
	if c.QueueCapacity < 1 || c.QueueCapacity > 1_000_000 {
		return errors.New("QUEUE_CAPACITY must be between 1 and 1000000")
	}
	if c.MaxQueueBytes < c.MaxBodyBytes || c.MaxQueueBytes > 16<<30 {
		return errors.New("MAX_QUEUE_BYTES must be at least MAX_BODY_BYTES and at most 16 GiB")
	}
	if c.MaxBatchEntries < 1 || c.MaxBatchEntries > 10000 {
		return errors.New("MAX_BATCH_ENTRIES must be between 1 and 10000")
	}
	if c.BatchWindow <= 0 || c.BatchWindow > time.Second {
		return errors.New("BATCH_WINDOW must be between 1ns and 1s")
	}
	if c.RetentionDays < 0 || c.RetentionDays > 3650 {
		return errors.New("RETENTION_DAYS must be between 0 and 3650")
	}
	if c.MaxTotalBytes < 0 {
		return errors.New("MAX_TOTAL_BYTES cannot be negative")
	}
	if c.ZstdLevel < -5 || c.ZstdLevel > 22 {
		return errors.New("ZSTD_LEVEL must be between -5 and 22")
	}
	if c.PreviewRunes < 1 || c.PreviewRunes > 4096 {
		return errors.New("PREVIEW_RUNES must be between 1 and 4096")
	}
	if c.CleanupInterval <= 0 {
		return errors.New("CLEANUP_INTERVAL must be positive")
	}
	if c.ShutdownTimeout < 2*time.Minute {
		return errors.New("SHUTDOWN_TIMEOUT must be at least 2m")
	}
	return nil
}

func envString(name, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(name)); value != "" {
		return value
	}
	return fallback
}

func envInt(name string, fallback int) (int, error) {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer: %w", name, err)
	}
	return parsed, nil
}

func envInt64(name string, fallback int64) (int64, error) {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer: %w", name, err)
	}
	return parsed, nil
}

func envDuration(name string, fallback time.Duration) (time.Duration, error) {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback, nil
	}
	parsed, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("%s must be a duration: %w", name, err)
	}
	return parsed, nil
}

func envBool(name string, fallback bool) (bool, error) {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		return false, fmt.Errorf("%s must be a boolean: %w", name, err)
	}
	return parsed, nil
}
