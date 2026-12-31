// Package ratelimit implements a Redis-backed fixed-window request limiter.
// The policy on Redis failure is fail-open with a warning log: availability of
// the API is preferred over strict limiting when the limiter dependency is down.
package ratelimit

import (
	"context"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"
)

// fixedWindow increments the counter and starts the window on first use. It
// returns {currentCount, ttlMilliseconds} atomically.
var fixedWindow = redis.NewScript(`
local current = redis.call('INCR', KEYS[1])
if current == 1 then
  redis.call('PEXPIRE', KEYS[1], ARGV[1])
end
local ttl = redis.call('PTTL', KEYS[1])
if ttl < 0 then
  ttl = tonumber(ARGV[1])
end
return {current, ttl}
`)

// Limiter allows at most limit requests per window for each key.
type Limiter struct {
	rdb    *redis.Client
	limit  int
	window time.Duration
	prefix string
	logger *slog.Logger
}

// New creates a limiter. prefix namespaces keys, e.g. "ratelimit:auth:".
func New(rdb *redis.Client, limit int, window time.Duration, prefix string, logger *slog.Logger) *Limiter {
	if logger == nil {
		logger = slog.Default()
	}
	if limit < 1 {
		limit = 1
	}
	if window <= 0 {
		window = time.Minute
	}
	return &Limiter{rdb: rdb, limit: limit, window: window, prefix: prefix, logger: logger}
}

// Allow consumes one unit for key. It returns whether the request is allowed,
// the remaining budget, and how long until the window resets when denied.
func (l *Limiter) Allow(ctx context.Context, key string) (allowed bool, remaining int, retryAfter time.Duration) {
	windowMs := l.window.Milliseconds()
	res, err := fixedWindow.Run(ctx, l.rdb, []string{l.prefix + key}, windowMs).Int64Slice()
	if err != nil || len(res) != 2 {
		// Fail-open: see package comment.
		l.logger.Warn("rate limiter unavailable; allowing request", "error", errString(err))
		return true, l.limit, 0
	}
	current := int(res[0])
	ttl := time.Duration(res[1]) * time.Millisecond
	if current > l.limit {
		return false, 0, ttl
	}
	return true, l.limit - current, 0
}

func errString(err error) string {
	if err == nil {
		return "unknown error"
	}
	return err.Error()
}
