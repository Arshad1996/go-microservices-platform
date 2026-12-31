// Package config loads and validates runtime configuration from environment
// variables. Invalid configuration fails fast at startup with an actionable error.
package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Role identifies which binary is loading configuration.
type Role string

const (
	RoleAPI   Role = "api"
	RoleRelay Role = "relay"
)

// Config is the fully validated runtime configuration.
type Config struct {
	Env         string
	Role        Role
	HTTP        HTTP
	DatabaseURL string
	AutoMigrate bool
	Redis       Redis
	Auth        Auth
	RabbitMQ    RabbitMQ
	Outbox      Outbox
	RateLimit   RateLimit
	OTel        OTel
}

type HTTP struct {
	Addr            string
	ReadTimeout     time.Duration
	WriteTimeout    time.Duration
	IdleTimeout     time.Duration
	ShutdownTimeout time.Duration
	RequestTimeout  time.Duration
	MaxBodyBytes    int64
}

type Redis struct {
	Addr     string
	Password string
	DB       int
	CacheTTL time.Duration
}

type Auth struct {
	JWTSecret  string
	Issuer     string
	Audience   string
	AccessTTL  time.Duration
	RefreshTTL time.Duration
	BcryptCost int
}

type RabbitMQ struct {
	URL      string
	Exchange string
}

type Outbox struct {
	PollInterval time.Duration
	BatchSize    int
	MaxAttempts  int
	BaseBackoff  time.Duration
	MaxBackoff   time.Duration
	Lease        time.Duration
}

type RateLimit struct {
	AuthPerMinute int
	APIPerMinute  int
}

type OTel struct {
	ServiceName    string
	OTLPEndpoint   string
	TraceSamplePct float64
}

// Load reads configuration for the given role from the process environment
// and validates it. It never applies insecure production defaults.
func Load(role Role) (*Config, error) {
	cfg := &Config{
		Env:  envString("APP_ENV", "development"),
		Role: role,
		HTTP: HTTP{
			Addr:            envString("HTTP_ADDR", ":8080"),
			ReadTimeout:     envDuration("HTTP_READ_TIMEOUT", 5*time.Second),
			WriteTimeout:    envDuration("HTTP_WRITE_TIMEOUT", 15*time.Second),
			IdleTimeout:     envDuration("HTTP_IDLE_TIMEOUT", 60*time.Second),
			ShutdownTimeout: envDuration("HTTP_SHUTDOWN_TIMEOUT", 15*time.Second),
			RequestTimeout:  envDuration("HTTP_REQUEST_TIMEOUT", 10*time.Second),
			MaxBodyBytes:    envInt64("HTTP_MAX_BODY_BYTES", 1<<20),
		},
		DatabaseURL: envString("DATABASE_URL", ""),
		AutoMigrate: envBool("AUTO_MIGRATE", true),
		Redis: Redis{
			Addr:     envString("REDIS_ADDR", "localhost:6379"),
			Password: envString("REDIS_PASSWORD", ""),
			DB:       envInt("REDIS_DB", 0),
			CacheTTL: envDuration("CACHE_TTL", 60*time.Second),
		},
		Auth: Auth{
			JWTSecret:  envString("JWT_SECRET", ""),
			Issuer:     envString("JWT_ISSUER", "go-microservices-platform"),
			Audience:   envString("JWT_AUDIENCE", "platform-api"),
			AccessTTL:  envDuration("ACCESS_TOKEN_TTL", 15*time.Minute),
			RefreshTTL: envDuration("REFRESH_TOKEN_TTL", 168*time.Hour),
			BcryptCost: envInt("BCRYPT_COST", 12),
		},
		RabbitMQ: RabbitMQ{
			URL:      envString("RABBITMQ_URL", ""),
			Exchange: envString("RABBITMQ_EXCHANGE", "platform.events"),
		},
		Outbox: Outbox{
			PollInterval: envDuration("OUTBOX_POLL_INTERVAL", time.Second),
			BatchSize:    envInt("OUTBOX_BATCH_SIZE", 50),
			MaxAttempts:  envInt("OUTBOX_MAX_ATTEMPTS", 10),
			BaseBackoff:  envDuration("OUTBOX_BASE_BACKOFF", 2*time.Second),
			MaxBackoff:   envDuration("OUTBOX_MAX_BACKOFF", 5*time.Minute),
			Lease:        envDuration("OUTBOX_LEASE", 30*time.Second),
		},
		RateLimit: RateLimit{
			AuthPerMinute: envInt("RATE_LIMIT_AUTH_PER_MINUTE", 10),
			APIPerMinute:  envInt("RATE_LIMIT_API_PER_MINUTE", 120),
		},
		OTel: OTel{
			ServiceName:    envString("OTEL_SERVICE_NAME", "go-microservices-platform"),
			OTLPEndpoint:   envString("OTEL_EXPORTER_OTLP_ENDPOINT", ""),
			TraceSamplePct: envFloat("OTEL_TRACE_SAMPLE_RATIO", 1.0),
		},
	}

	// Environment variable parsing errors are collected explicitly so the
	// operator sees which value was malformed.
	if err := parseErr(); err != nil {
		return nil, err
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (c *Config) validate() error {
	var problems []string
	add := func(format string, args ...any) {
		problems = append(problems, fmt.Sprintf(format, args...))
	}

	switch c.Env {
	case "development", "test", "production":
	default:
		add("APP_ENV must be one of development, test, production (got %q)", c.Env)
	}
	switch c.Role {
	case RoleAPI, RoleRelay:
	default:
		add("role must be %q or %q (got %q)", RoleAPI, RoleRelay, c.Role)
	}

	if c.DatabaseURL == "" {
		add("DATABASE_URL is required")
	} else if !strings.HasPrefix(c.DatabaseURL, "postgres://") && !strings.HasPrefix(c.DatabaseURL, "postgresql://") {
		add("DATABASE_URL must be a postgres:// or postgresql:// URL")
	}

	if c.HTTP.Addr == "" {
		add("HTTP_ADDR must not be empty")
	}
	if c.HTTP.RequestTimeout <= 0 {
		add("HTTP_REQUEST_TIMEOUT must be positive")
	}
	if c.HTTP.ShutdownTimeout <= 0 {
		add("HTTP_SHUTDOWN_TIMEOUT must be positive")
	}
	if c.HTTP.MaxBodyBytes < 1024 {
		add("HTTP_MAX_BODY_BYTES must be at least 1024")
	}

	if c.Redis.Addr == "" {
		add("REDIS_ADDR must not be empty")
	}
	if c.Redis.DB < 0 {
		add("REDIS_DB must not be negative")
	}
	if c.Redis.CacheTTL <= 0 {
		add("CACHE_TTL must be positive")
	}

	if len(c.Auth.JWTSecret) < 32 {
		add("JWT_SECRET must be at least 32 characters")
	}
	if c.Env == "production" && strings.Contains(strings.ToLower(c.Auth.JWTSecret), "change-me") {
		add("JWT_SECRET must not use the example placeholder in production")
	}
	if c.Auth.AccessTTL <= 0 {
		add("ACCESS_TOKEN_TTL must be positive")
	}
	if c.Auth.RefreshTTL <= c.Auth.AccessTTL {
		add("REFRESH_TOKEN_TTL must be greater than ACCESS_TOKEN_TTL")
	}
	minCost := 4
	if c.Env == "production" {
		minCost = 10
	}
	if c.Auth.BcryptCost < minCost || c.Auth.BcryptCost > 14 {
		add("BCRYPT_COST must be between %d and 14 in %s", minCost, c.Env)
	}

	if c.Role == RoleRelay {
		if c.RabbitMQ.URL == "" {
			add("RABBITMQ_URL is required for the relay role")
		} else if !strings.HasPrefix(c.RabbitMQ.URL, "amqp://") && !strings.HasPrefix(c.RabbitMQ.URL, "amqps://") {
			add("RABBITMQ_URL must be an amqp:// or amqps:// URL")
		}
		if c.RabbitMQ.Exchange == "" {
			add("RABBITMQ_EXCHANGE must not be empty")
		}
		if c.Outbox.PollInterval <= 0 {
			add("OUTBOX_POLL_INTERVAL must be positive")
		}
		if c.Outbox.BatchSize < 1 || c.Outbox.BatchSize > 1000 {
			add("OUTBOX_BATCH_SIZE must be between 1 and 1000")
		}
		if c.Outbox.MaxAttempts < 1 {
			add("OUTBOX_MAX_ATTEMPTS must be at least 1")
		}
		if c.Outbox.BaseBackoff <= 0 || c.Outbox.MaxBackoff < c.Outbox.BaseBackoff {
			add("OUTBOX_BASE_BACKOFF must be positive and OUTBOX_MAX_BACKOFF must be >= it")
		}
		if c.Outbox.Lease <= 0 {
			add("OUTBOX_LEASE must be positive")
		}
	}

	if c.RateLimit.AuthPerMinute < 1 {
		add("RATE_LIMIT_AUTH_PER_MINUTE must be at least 1")
	}
	if c.RateLimit.APIPerMinute < 1 {
		add("RATE_LIMIT_API_PER_MINUTE must be at least 1")
	}
	if c.OTel.TraceSamplePct < 0 || c.OTel.TraceSamplePct > 1 {
		add("OTEL_TRACE_SAMPLE_RATIO must be between 0 and 1")
	}
	if c.OTel.ServiceName == "" {
		add("OTEL_SERVICE_NAME must not be empty")
	}

	if len(problems) > 0 {
		return fmt.Errorf("invalid configuration: %s", strings.Join(problems, "; "))
	}
	return nil
}

// SampleRatio returns the configured trace sampling ratio.
func (c *Config) SampleRatio() float64 { return c.OTel.TraceSamplePct }

// parseIssues collects malformed numeric/duration environment values.
var parseIssues []string

func parseErr() error {
	if len(parseIssues) == 0 {
		return nil
	}
	err := fmt.Errorf("invalid configuration: %s", strings.Join(parseIssues, "; "))
	parseIssues = nil
	return err
}

func envString(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		v = strings.TrimSpace(v)
		if v != "" {
			return v
		}
	}
	return def
}

func envBool(key string, def bool) bool {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def
	}
	b, err := strconv.ParseBool(strings.TrimSpace(v))
	if err != nil {
		parseIssues = append(parseIssues, fmt.Sprintf("%s must be a boolean such as true or false", key))
		return def
	}
	return b
}

func envInt(key string, def int) int {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		parseIssues = append(parseIssues, fmt.Sprintf("%s must be an integer", key))
		return def
	}
	return n
}

func envInt64(key string, def int64) int64 {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def
	}
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil {
		parseIssues = append(parseIssues, fmt.Sprintf("%s must be an integer", key))
		return def
	}
	return n
}

func envFloat(key string, def float64) float64 {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def
	}
	n, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	if err != nil {
		parseIssues = append(parseIssues, fmt.Sprintf("%s must be a number", key))
		return def
	}
	return n
}

func envDuration(key string, def time.Duration) time.Duration {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def
	}
	d, err := time.ParseDuration(strings.TrimSpace(v))
	if err != nil {
		parseIssues = append(parseIssues, fmt.Sprintf("%s must be a Go duration such as 15m or 30s", key))
		return def
	}
	return d
}

// ErrNotConfigured is returned by helpers when a required value is missing.
var ErrNotConfigured = errors.New("not configured")

// ListenAddr returns the HTTP listen address.
func (h HTTP) ListenAddr() string { return h.Addr }
