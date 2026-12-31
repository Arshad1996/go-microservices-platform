package cache

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func newTestCache(t *testing.T) (*Client, *miniredis.Miniredis, *redis.Client) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	return New(rdb, 30*time.Second, nil), mr, rdb
}

func TestSetGetDelete(t *testing.T) {
	c, mr, _ := newTestCache(t)
	ctx := context.Background()

	type payload struct {
		Name string `json:"name"`
		N    int    `json:"n"`
	}
	var got payload
	if c.GetJSON(ctx, "missing", &got) {
		t.Fatal("GetJSON() hit on a missing key")
	}

	c.SetJSON(ctx, "key", payload{Name: "order", N: 7})
	if !c.GetJSON(ctx, "key", &got) {
		t.Fatal("GetJSON() missed a stored key")
	}
	if got.Name != "order" || got.N != 7 {
		t.Errorf("got %+v", got)
	}
	if ttl := mr.TTL("key"); ttl <= 0 || ttl > 30*time.Second {
		t.Errorf("TTL = %v, want (0, 30s]", ttl)
	}

	c.SetJSON(ctx, "corrupt", payload{})
	_ = mr.Set("corrupt", "not-json")
	if c.GetJSON(ctx, "corrupt", &got) {
		t.Error("GetJSON() decoded corrupt JSON")
	}

	c.Delete(ctx, "key")
	if c.GetJSON(ctx, "key", &got) {
		t.Error("GetJSON() hit after Delete")
	}
}

func TestPing(t *testing.T) {
	c, mr, _ := newTestCache(t)
	ctx := context.Background()
	if err := c.Ping(ctx); err != nil {
		t.Fatalf("Ping() error = %v", err)
	}
	mr.Close()
	if err := c.Ping(ctx); err == nil {
		t.Error("Ping() succeeded against a closed server")
	}
	// Cache operations degrade to misses instead of failing.
	var got map[string]any
	c.SetJSON(ctx, "k", map[string]any{"a": 1})
	if c.GetJSON(ctx, "k", &got) {
		t.Error("GetJSON() hit with Redis down")
	}
	c.Delete(ctx, "k")
}
