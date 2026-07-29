package viewerconfig

import (
	"testing"
	"time"
)

func TestLoadUsesDefaults(t *testing.T) {
	t.Setenv("VIEWER_PASSWORD", "viewer-password-0123456789")
	t.Setenv("VIEWER_SESSION_KEY", "viewer-session-key-0123456789abcdef")
	t.Setenv("RECORDER_ADMIN_TOKEN", "recorder-admin-token-0123456789abcdef")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.ListenAddr != "0.0.0.0:8801" ||
		cfg.DatabasePath != "/var/lib/sub2api-prompt-recorder/prompt-history.sqlite3" ||
		cfg.DefaultPageSize != 50 ||
		cfg.MaxPageSize != 100 ||
		cfg.SearchCandidateSize != 256 ||
		cfg.QueryTimeout != 20*time.Second ||
		cfg.DeleteTimeout != 2*time.Minute ||
		cfg.ShutdownTimeout != 150*time.Second ||
		cfg.RecorderAdminURL != "http://127.0.0.1:8802" ||
		cfg.RememberDays != 90 {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
}

func TestLoadRejectsWeakPasswordAndInvalidLimits(t *testing.T) {
	t.Setenv("VIEWER_PASSWORD", "elevenchars")
	t.Setenv("VIEWER_SESSION_KEY", "short-session-key")
	t.Setenv("RECORDER_ADMIN_TOKEN", "short-token")
	t.Setenv("MAX_CONCURRENT_READS", "0")
	t.Setenv("QUERY_TIMEOUT", "500ms")
	t.Setenv("DELETE_TIMEOUT", "3m")
	t.Setenv("SEARCH_CANDIDATE_SIZE", "50")
	t.Setenv("VIEWER_REMEMBER_DAYS", "0")
	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted invalid configuration")
	}
}

func TestLoadRejectsPublicOrIPv6ListenAddress(t *testing.T) {
	for _, address := range []string{"203.0.113.10:8801", "[::]:8801"} {
		t.Run(address, func(t *testing.T) {
			t.Setenv("LISTEN_ADDR", address)
			t.Setenv("VIEWER_PASSWORD", "viewer-password-0123456789")
			t.Setenv("VIEWER_SESSION_KEY", "viewer-session-key-0123456789abcdef")
			t.Setenv("RECORDER_ADMIN_TOKEN", "recorder-admin-token-0123456789abcdef")
			if _, err := Load(); err == nil {
				t.Fatalf("Load() accepted non-LAN listener %q", address)
			}
		})
	}
}
