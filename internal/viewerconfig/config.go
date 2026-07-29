package viewerconfig

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	ListenAddr          string
	DatabasePath        string
	Username            string
	Password            string
	SessionKey          string
	DefaultPageSize     int
	MaxPageSize         int
	MaxRecordBytes      int
	MaxConcurrentReads  int
	SearchCandidateSize int
	QueryTimeout        time.Duration
	DeleteTimeout       time.Duration
	ShutdownTimeout     time.Duration
	RememberDays        int
	RecorderAdminURL    string
	RecorderAdminToken  string
}

func Load() (Config, error) {
	cfg := Config{
		ListenAddr:          envOrDefault("LISTEN_ADDR", "0.0.0.0:8801"),
		DatabasePath:        envOrDefault("DB_PATH", "/var/lib/sub2api-prompt-recorder/prompt-history.sqlite3"),
		Username:            envOrDefault("VIEWER_USERNAME", "admin"),
		Password:            strings.TrimSpace(os.Getenv("VIEWER_PASSWORD")),
		SessionKey:          strings.TrimSpace(os.Getenv("VIEWER_SESSION_KEY")),
		DefaultPageSize:     intEnv("DEFAULT_PAGE_SIZE", 50),
		MaxPageSize:         intEnv("MAX_PAGE_SIZE", 100),
		MaxRecordBytes:      intEnv("MAX_RECORD_BYTES", 4<<20),
		MaxConcurrentReads:  intEnv("MAX_CONCURRENT_READS", 4),
		SearchCandidateSize: intEnv("SEARCH_CANDIDATE_SIZE", 256),
		QueryTimeout:        durationEnv("QUERY_TIMEOUT", 20*time.Second),
		DeleteTimeout:       durationEnv("DELETE_TIMEOUT", 2*time.Minute),
		ShutdownTimeout:     durationEnv("SHUTDOWN_TIMEOUT", 150*time.Second),
		RememberDays:        intEnv("VIEWER_REMEMBER_DAYS", 90),
		RecorderAdminURL:    envOrDefault("RECORDER_ADMIN_URL", "http://127.0.0.1:8802"),
		RecorderAdminToken:  strings.TrimSpace(os.Getenv("RECORDER_ADMIN_TOKEN")),
	}
	var problems []error
	listenHost, _, err := net.SplitHostPort(cfg.ListenAddr)
	if err != nil {
		problems = append(problems, fmt.Errorf("invalid LISTEN_ADDR: %w", err))
	} else {
		listenIP := net.ParseIP(listenHost)
		if listenIP == nil || listenIP.To4() == nil {
			problems = append(problems, errors.New("LISTEN_ADDR must use an IPv4 address"))
		} else if !listenIP.IsLoopback() && !listenIP.IsPrivate() && !listenIP.Equal(net.IPv4zero) {
			problems = append(problems, errors.New("LISTEN_ADDR must use a loopback, private, or 0.0.0.0 address"))
		}
	}
	if strings.TrimSpace(cfg.DatabasePath) == "" {
		problems = append(problems, errors.New("DB_PATH is required"))
	}
	if strings.TrimSpace(cfg.Username) == "" {
		problems = append(problems, errors.New("VIEWER_USERNAME is required"))
	}
	if len(cfg.Password) < 12 {
		problems = append(problems, errors.New("VIEWER_PASSWORD must contain at least 12 characters"))
	}
	if len(cfg.SessionKey) < 32 {
		problems = append(problems, errors.New("VIEWER_SESSION_KEY must contain at least 32 characters"))
	}
	if cfg.DefaultPageSize <= 0 {
		problems = append(problems, errors.New("DEFAULT_PAGE_SIZE must be positive"))
	}
	if cfg.MaxPageSize < cfg.DefaultPageSize || cfg.MaxPageSize > 500 {
		problems = append(problems, errors.New("MAX_PAGE_SIZE must be between DEFAULT_PAGE_SIZE and 500"))
	}
	if cfg.MaxRecordBytes < 1<<20 {
		problems = append(problems, errors.New("MAX_RECORD_BYTES must be at least 1 MiB"))
	}
	if cfg.MaxConcurrentReads <= 0 || cfg.MaxConcurrentReads > 32 {
		problems = append(problems, errors.New("MAX_CONCURRENT_READS must be between 1 and 32"))
	}
	if cfg.SearchCandidateSize < cfg.MaxPageSize || cfg.SearchCandidateSize > 10000 {
		problems = append(problems, errors.New("SEARCH_CANDIDATE_SIZE must be between MAX_PAGE_SIZE and 10000"))
	}
	if cfg.QueryTimeout < time.Second || cfg.QueryTimeout > 2*time.Minute {
		problems = append(problems, errors.New("QUERY_TIMEOUT must be between 1s and 2m"))
	}
	if cfg.DeleteTimeout < time.Second || cfg.DeleteTimeout > 2*time.Minute {
		problems = append(problems, errors.New("DELETE_TIMEOUT must be between 1s and 2m"))
	}
	if cfg.ShutdownTimeout < cfg.DeleteTimeout+5*time.Second {
		problems = append(problems, errors.New("SHUTDOWN_TIMEOUT must exceed DELETE_TIMEOUT by at least 5s"))
	}
	if cfg.RememberDays < 1 || cfg.RememberDays > 3650 {
		problems = append(problems, errors.New("VIEWER_REMEMBER_DAYS must be between 1 and 3650"))
	}
	if strings.TrimSpace(cfg.RecorderAdminURL) == "" {
		problems = append(problems, errors.New("RECORDER_ADMIN_URL is required"))
	}
	if len(cfg.RecorderAdminToken) < 32 {
		problems = append(problems, errors.New("RECORDER_ADMIN_TOKEN must contain at least 32 characters"))
	}
	return cfg, errors.Join(problems...)
}

func envOrDefault(name, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(name)); value != "" {
		return value
	}
	return fallback
}

func intEnv(name string, fallback int) int {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return 0
	}
	return parsed
}

func durationEnv(name string, fallback time.Duration) time.Duration {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	parsed, err := time.ParseDuration(value)
	if err != nil {
		return 0
	}
	return parsed
}

func (c Config) RedactedSummary() string {
	return fmt.Sprintf(
		"listen=%s database=%s page_size=%d max_page_size=%d query_timeout=%s delete_timeout=%s remember_days=%d",
		c.ListenAddr,
		c.DatabasePath,
		c.DefaultPageSize,
		c.MaxPageSize,
		c.QueryTimeout,
		c.DeleteTimeout,
		c.RememberDays,
	)
}
