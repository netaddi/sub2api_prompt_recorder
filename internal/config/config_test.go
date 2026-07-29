package config

import (
	"path/filepath"
	"testing"
	"time"
)

func TestLoadStorageDefaults(t *testing.T) {
	t.Setenv("AUTH_TOKEN", "0123456789abcdef0123456789abcdef")
	t.Setenv("ADMIN_TOKEN", "abcdef0123456789abcdef0123456789")
	t.Setenv("DB_PATH", filepath.Join(t.TempDir(), "prompt-history.sqlite3"))
	t.Setenv("RETENTION_DAYS", "")
	t.Setenv("MAX_TOTAL_BYTES", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.RetentionDays != 90 {
		t.Fatalf("RetentionDays = %d, want 90", cfg.RetentionDays)
	}
	if cfg.MaxTotalBytes != 80<<30 {
		t.Fatalf("MaxTotalBytes = %d, want %d", cfg.MaxTotalBytes, int64(80<<30))
	}
	if cfg.ShutdownTimeout != 150*time.Second {
		t.Fatalf("ShutdownTimeout = %s, want 150s", cfg.ShutdownTimeout)
	}
	if cfg.AdminListenAddr != "0.0.0.0:8802" {
		t.Fatalf("AdminListenAddr = %q, want 0.0.0.0:8802", cfg.AdminListenAddr)
	}
}

func TestLoadOverridesDefaults(t *testing.T) {
	t.Setenv("AUTH_TOKEN", "0123456789abcdef0123456789abcdef")
	t.Setenv("ADMIN_TOKEN", "abcdef0123456789abcdef0123456789")
	databasePath := filepath.Join(t.TempDir(), "prompt-history.sqlite3")
	t.Setenv("DB_PATH", databasePath)
	t.Setenv("LISTEN_ADDR", "127.0.0.1:18080")
	t.Setenv("RETENTION_DAYS", "3")
	t.Setenv("MAX_TOTAL_BYTES", "1048576")
	t.Setenv("MAX_BATCH_ENTRIES", "64")
	t.Setenv("BATCH_WINDOW", "5ms")
	t.Setenv("TRUST_PROXY_HEADERS", "true")
	legacyArchiveDir := filepath.Join(t.TempDir(), "legacy")
	legacyReplicaMarker := filepath.Join(t.TempDir(), ".legacy-replicas-present")
	t.Setenv("LEGACY_ARCHIVE_DIR", legacyArchiveDir)
	t.Setenv("LEGACY_REPLICA_MARKER", legacyReplicaMarker)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.ListenAddr != "127.0.0.1:18080" || cfg.RetentionDays != 3 || cfg.MaxTotalBytes != 1048576 {
		t.Fatalf("unexpected config: %+v", cfg)
	}
	if cfg.DatabasePath != databasePath ||
		cfg.LegacyArchiveDir != legacyArchiveDir ||
		cfg.LegacyReplicaMarker != legacyReplicaMarker ||
		cfg.MaxBatchEntries != 64 || cfg.BatchWindow != 5_000_000 {
		t.Fatalf("unexpected audit database config: %+v", cfg)
	}
	if !cfg.TrustProxyHeaders {
		t.Fatalf("TRUST_PROXY_HEADERS was not applied")
	}
}

func TestValidateRejectsShortToken(t *testing.T) {
	cfg := Config{
		ListenAddr:      "127.0.0.1:58800",
		AdminListenAddr: "127.0.0.1:8802",
		DatabasePath:    filepath.Join(t.TempDir(), "history.sqlite3"),
		AuthToken:       "short",
		AdminToken:      "abcdef0123456789abcdef0123456789",
		ModelID:         "safe",
		MaxBodyBytes:    1 << 20,
		QueueCapacity:   1,
		MaxQueueBytes:   1 << 20,
		MaxBatchEntries: 1,
		BatchWindow:     1,
		RetentionDays:   1,
		MaxTotalBytes:   1 << 20,
		CleanupInterval: 1,
		ShutdownTimeout: 1,
		PreviewRunes:    1,
	}
	if err := cfg.Validate(); err == nil {
		t.Fatalf("Validate() accepted a short token")
	}
}

func TestValidateRejectsRelativeDatabasePath(t *testing.T) {
	t.Setenv("AUTH_TOKEN", "0123456789abcdef0123456789abcdef")
	t.Setenv("ADMIN_TOKEN", "abcdef0123456789abcdef0123456789")
	t.Setenv("DB_PATH", "relative.sqlite3")
	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted a relative DB_PATH")
	}
}

func TestLoadRejectsPublicOrIPv6AdminListener(t *testing.T) {
	for _, address := range []string{"203.0.113.10:8802", "[::]:8802"} {
		t.Run(address, func(t *testing.T) {
			t.Setenv("AUTH_TOKEN", "0123456789abcdef0123456789abcdef")
			t.Setenv("ADMIN_TOKEN", "abcdef0123456789abcdef0123456789")
			t.Setenv("ADMIN_LISTEN_ADDR", address)
			t.Setenv("DB_PATH", filepath.Join(t.TempDir(), "prompt-history.sqlite3"))
			if _, err := Load(); err == nil {
				t.Fatalf("Load() accepted non-LAN admin listener %q", address)
			}
		})
	}
}

func TestLoadAcceptsPrivateAdminListener(t *testing.T) {
	t.Setenv("AUTH_TOKEN", "0123456789abcdef0123456789abcdef")
	t.Setenv("ADMIN_TOKEN", "abcdef0123456789abcdef0123456789")
	t.Setenv("ADMIN_LISTEN_ADDR", "192.168.50.10:8802")
	t.Setenv("DB_PATH", filepath.Join(t.TempDir(), "prompt-history.sqlite3"))
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.AdminListenAddr != "192.168.50.10:8802" {
		t.Fatalf("AdminListenAddr = %q, want private LAN listener", cfg.AdminListenAddr)
	}
}

func TestLoadRejectsReusedAdminToken(t *testing.T) {
	token := "0123456789abcdef0123456789abcdef"
	t.Setenv("AUTH_TOKEN", token)
	t.Setenv("ADMIN_TOKEN", token)
	t.Setenv("ADMIN_LISTEN_ADDR", "0.0.0.0:8802")
	t.Setenv("DB_PATH", filepath.Join(t.TempDir(), "prompt-history.sqlite3"))
	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted a reused admin token")
	}
}

func TestLoadRejectsRelativeLegacyArchiveDirectory(t *testing.T) {
	t.Setenv("AUTH_TOKEN", "0123456789abcdef0123456789abcdef")
	t.Setenv("ADMIN_TOKEN", "abcdef0123456789abcdef0123456789")
	t.Setenv("DB_PATH", filepath.Join(t.TempDir(), "prompt-history.sqlite3"))
	t.Setenv("LEGACY_ARCHIVE_DIR", "relative-archives")
	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted a relative LEGACY_ARCHIVE_DIR")
	}
}

func TestLoadRejectsRelativeLegacyReplicaMarker(t *testing.T) {
	t.Setenv("AUTH_TOKEN", "0123456789abcdef0123456789abcdef")
	t.Setenv("ADMIN_TOKEN", "abcdef0123456789abcdef0123456789")
	t.Setenv("DB_PATH", filepath.Join(t.TempDir(), "prompt-history.sqlite3"))
	t.Setenv("LEGACY_REPLICA_MARKER", "relative-marker")
	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted a relative LEGACY_REPLICA_MARKER")
	}
}
