package config

import (
	"strings"
	"testing"
	"time"
)

// setBaseEnv sets a complete, valid API configuration and clears optional
// variables that could leak in from the host environment.
func setBaseEnv(t *testing.T) {
	t.Helper()
	for k, v := range map[string]string{
		"APP_ENV":                     "development",
		"DATABASE_URL":                "postgres://user:pass@localhost:5432/platform?sslmode=disable",
		"JWT_SECRET":                  "0123456789abcdef0123456789abcdef",
		"HTTP_ADDR":                   ":8080",
		"HTTP_READ_TIMEOUT":           "",
		"HTTP_WRITE_TIMEOUT":          "",
		"HTTP_IDLE_TIMEOUT":           "",
		"HTTP_SHUTDOWN_TIMEOUT":       "",
		"HTTP_REQUEST_TIMEOUT":        "",
		"HTTP_MAX_BODY_BYTES":         "",
		"REDIS_ADDR":                  "localhost:6379",
		"REDIS_PASSWORD":              "",
		"REDIS_DB":                    "",
		"CACHE_TTL":                   "",
		"JWT_ISSUER":                  "",
		"JWT_AUDIENCE":                "",
		"ACCESS_TOKEN_TTL":            "",
		"REFRESH_TOKEN_TTL":           "",
		"BCRYPT_COST":                 "",
		"RABBITMQ_URL":                "",
		"RABBITMQ_EXCHANGE":           "",
		"OUTBOX_POLL_INTERVAL":        "",
		"OUTBOX_BATCH_SIZE":           "",
		"OUTBOX_MAX_ATTEMPTS":         "",
		"OUTBOX_BASE_BACKOFF":         "",
		"OUTBOX_MAX_BACKOFF":          "",
		"OUTBOX_LEASE":                "",
		"RATE_LIMIT_AUTH_PER_MINUTE":  "",
		"RATE_LIMIT_API_PER_MINUTE":   "",
		"OTEL_EXPORTER_OTLP_ENDPOINT": "",
		"OTEL_SERVICE_NAME":           "",
		"OTEL_TRACE_SAMPLE_RATIO":     "",
		"AUTO_MIGRATE":                "",
	} {
		t.Setenv(k, v)
	}
}

func TestLoadAPIDefaults(t *testing.T) {
	setBaseEnv(t)
	cfg, err := Load(RoleAPI)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.HTTP.Addr != ":8080" {
		t.Errorf("HTTP.Addr = %q, want :8080", cfg.HTTP.Addr)
	}
	if cfg.HTTP.RequestTimeout != 10*time.Second {
		t.Errorf("HTTP.RequestTimeout = %v, want 10s", cfg.HTTP.RequestTimeout)
	}
	if cfg.Auth.AccessTTL != 15*time.Minute || cfg.Auth.RefreshTTL != 168*time.Hour {
		t.Errorf("unexpected token TTLs: %v / %v", cfg.Auth.AccessTTL, cfg.Auth.RefreshTTL)
	}
	if cfg.Auth.BcryptCost != 12 {
		t.Errorf("BcryptCost = %d, want 12", cfg.Auth.BcryptCost)
	}
	if !cfg.AutoMigrate {
		t.Error("AutoMigrate should default to true")
	}
	if cfg.RateLimit.APIPerMinute != 120 || cfg.RateLimit.AuthPerMinute != 10 {
		t.Errorf("unexpected rate limits: %+v", cfg.RateLimit)
	}
	// A relay-only value is not required for the API role.
	if cfg.RabbitMQ.URL != "" {
		t.Errorf("RabbitMQ.URL = %q, want empty", cfg.RabbitMQ.URL)
	}
}

func TestLoadErrors(t *testing.T) {
	cases := []struct {
		name    string
		role    Role
		mutate  func(t *testing.T)
		wantSub string
	}{
		{
			name:    "missing database url",
			role:    RoleAPI,
			mutate:  func(t *testing.T) { t.Setenv("DATABASE_URL", "") },
			wantSub: "DATABASE_URL is required",
		},
		{
			name:    "non postgres database url",
			role:    RoleAPI,
			mutate:  func(t *testing.T) { t.Setenv("DATABASE_URL", "mysql://localhost/db") },
			wantSub: "postgres://",
		},
		{
			name:    "short jwt secret",
			role:    RoleAPI,
			mutate:  func(t *testing.T) { t.Setenv("JWT_SECRET", "too-short") },
			wantSub: "JWT_SECRET must be at least 32 characters",
		},
		{
			name: "production placeholder secret",
			role: RoleAPI,
			mutate: func(t *testing.T) {
				t.Setenv("APP_ENV", "production")
				t.Setenv("JWT_SECRET", "change-me-change-me-change-me-change-me")
				t.Setenv("BCRYPT_COST", "12")
			},
			wantSub: "must not use the example placeholder in production",
		},
		{
			name:    "invalid env",
			role:    RoleAPI,
			mutate:  func(t *testing.T) { t.Setenv("APP_ENV", "staging") },
			wantSub: "APP_ENV must be one of",
		},
		{
			name:    "malformed duration",
			role:    RoleAPI,
			mutate:  func(t *testing.T) { t.Setenv("ACCESS_TOKEN_TTL", "fifteen minutes") },
			wantSub: "ACCESS_TOKEN_TTL must be a Go duration",
		},
		{
			name:    "refresh ttl not greater than access ttl",
			role:    RoleAPI,
			mutate:  func(t *testing.T) { t.Setenv("REFRESH_TOKEN_TTL", "15m") },
			wantSub: "REFRESH_TOKEN_TTL must be greater than ACCESS_TOKEN_TTL",
		},
		{
			name:    "relay requires rabbitmq url",
			role:    RoleRelay,
			mutate:  func(t *testing.T) {},
			wantSub: "RABBITMQ_URL is required for the relay role",
		},
		{
			name: "relay rejects non amqp url",
			role: RoleRelay,
			mutate: func(t *testing.T) {
				t.Setenv("RABBITMQ_URL", "http://localhost:15672")
			},
			wantSub: "amqp://",
		},
		{
			name:    "invalid bool",
			role:    RoleAPI,
			mutate:  func(t *testing.T) { t.Setenv("AUTO_MIGRATE", "sometimes") },
			wantSub: "AUTO_MIGRATE must be a boolean",
		},
		{
			name:    "bad rate limit",
			role:    RoleAPI,
			mutate:  func(t *testing.T) { t.Setenv("RATE_LIMIT_API_PER_MINUTE", "0") },
			wantSub: "RATE_LIMIT_API_PER_MINUTE must be at least 1",
		},
		{
			name:    "sample ratio out of range",
			role:    RoleAPI,
			mutate:  func(t *testing.T) { t.Setenv("OTEL_TRACE_SAMPLE_RATIO", "1.5") },
			wantSub: "OTEL_TRACE_SAMPLE_RATIO must be between 0 and 1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setBaseEnv(t)
			tc.mutate(t)
			_, err := Load(tc.role)
			if err == nil {
				t.Fatalf("Load() succeeded, want error containing %q", tc.wantSub)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Errorf("Load() error = %q, want it to contain %q", err.Error(), tc.wantSub)
			}
		})
	}
}

func TestLoadRelayValid(t *testing.T) {
	setBaseEnv(t)
	t.Setenv("RABBITMQ_URL", "amqp://guest:guest@localhost:5672/")
	cfg, err := Load(RoleRelay)
	if err != nil {
		t.Fatalf("Load(relay) error = %v", err)
	}
	if cfg.RabbitMQ.Exchange != "platform.events" {
		t.Errorf("exchange = %q", cfg.RabbitMQ.Exchange)
	}
	if cfg.Outbox.BatchSize != 50 || cfg.Outbox.PollInterval != time.Second {
		t.Errorf("unexpected outbox defaults: %+v", cfg.Outbox)
	}
}
