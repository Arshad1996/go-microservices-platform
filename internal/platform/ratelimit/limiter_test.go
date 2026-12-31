package ratelimit

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func newLimiter(t *testing.T, limit int, window time.Duration) (*Limiter, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	return New(rdb, limit, window, "ratelimit:test:", nil), mr
}

func TestAllowUpToLimitThenDeny(t *testing.T) {
	l, mr := newLimiter(t, 3, time.Minute)
	ctx := context.Background()

	for i := 1; i <= 3; i++ {
		allowed, remaining, retry := l.Allow(ctx, "ip:1.2.3.4")
		if !allowed {
			t.Fatalf("request %d denied, want allowed", i)
		}
		if remaining != 3-i {
			t.Errorf("request %d remaining = %d, want %d", i, remaining, 3-i)
		}
		if retry != 0 {
			t.Errorf("request %d retryAfter = %v, want 0", i, retry)
		}
	}

	allowed, remaining, retry := l.Allow(ctx, "ip:1.2.3.4")
	if allowed {
		t.Fatal("request 4 allowed, want denied")
	}
	if remaining != 0 {
		t.Errorf("remaining = %d, want 0", remaining)
	}
	if retry <= 0 || retry > time.Minute {
		t.Errorf("retryAfter = %v, want (0, 1m]", retry)
	}

	// A different key has its own budget.
	if allowed, _, _ := l.Allow(ctx, "ip:5.6.7.8"); !allowed {
		t.Error("different key was denied")
	}

	// After the window elapses the budget resets.
	mr.FastForward(61 * time.Second)
	if allowed, _, _ := l.Allow(ctx, "ip:1.2.3.4"); !allowed {
		t.Error("request after window reset was denied")
	}
}

func TestFailOpenWhenRedisIsDown(t *testing.T) {
	l, mr := newLimiter(t, 1, time.Minute)
	ctx := context.Background()
	mr.Close()

	allowed, remaining, retry := l.Allow(ctx, "ip:1.2.3.4")
	if !allowed {
		t.Fatal("Allow() denied when Redis is unavailable; policy is fail-open")
	}
	if remaining != 1 || retry != 0 {
		t.Errorf("remaining = %d retryAfter = %v, want 1 and 0", remaining, retry)
	}
}

func TestZeroLimitFallsBackToPositive(t *testing.T) {
	l, _ := newLimiter(t, 0, 0)
	if l.limit != 1 || l.window != time.Minute {
		t.Errorf("limit = %d window = %v, want 1 and 1m", l.limit, l.window)
	}
}
