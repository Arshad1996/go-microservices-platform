// Package cache is a small Redis-backed JSON cache with TTLs. Cache failures
// are logged and treated as misses so the database stays the source of truth.
package cache

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"
)

// Client wraps a Redis client with JSON helpers and a fixed TTL.
type Client struct {
	rdb    *redis.Client
	ttl    time.Duration
	logger *slog.Logger
}

// New creates a cache client. ttl is the default time-to-live for cached values.
func New(rdb *redis.Client, ttl time.Duration, logger *slog.Logger) *Client {
	if logger == nil {
		logger = slog.Default()
	}
	return &Client{rdb: rdb, ttl: ttl, logger: logger}
}

// GetJSON returns true and decodes the cached value into dst on a hit.
func (c *Client) GetJSON(ctx context.Context, key string, dst any) bool {
	raw, err := c.rdb.Get(ctx, key).Bytes()
	if err != nil {
		if !errors.Is(err, redis.Nil) {
			c.logger.Warn("cache get failed; treating as miss", "error", err.Error())
		}
		return false
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		c.logger.Warn("cache value is corrupt; ignoring", "error", err.Error())
		return false
	}
	return true
}

// SetJSON stores v as JSON for the configured TTL. Failures are logged and ignored.
func (c *Client) SetJSON(ctx context.Context, key string, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		c.logger.Warn("cache marshal failed", "error", err.Error())
		return
	}
	if err := c.rdb.Set(ctx, key, raw, c.ttl).Err(); err != nil {
		c.logger.Warn("cache set failed", "error", err.Error())
	}
}

// Delete removes keys; missing keys are not an error.
func (c *Client) Delete(ctx context.Context, keys ...string) {
	if len(keys) == 0 {
		return
	}
	if err := c.rdb.Del(ctx, keys...).Err(); err != nil {
		c.logger.Warn("cache delete failed", "error", err.Error())
	}
}

// Ping verifies Redis connectivity for readiness checks.
func (c *Client) Ping(ctx context.Context) error {
	return c.rdb.Ping(ctx).Err()
}

// TTL returns the configured default TTL.
func (c *Client) TTL() time.Duration { return c.ttl }
