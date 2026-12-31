//go:build integration

package outbox

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Arshad1996/go-microservices-platform/internal/platform/database"
	"github.com/Arshad1996/go-microservices-platform/migrations"
)

func setupOutboxIntegration(t *testing.T) (*pgxpool.Pool, *PostgresStore) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set; skipping PostgreSQL integration test")
	}
	ctx := context.Background()
	if err := database.Migrate(ctx, dsn, migrations.FS, nil); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	pool, err := database.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool, NewPostgresStore(pool)
}

func claimByID(t *testing.T, store *PostgresStore, id uuid.UUID, now time.Time, lease time.Duration) (Event, bool) {
	t.Helper()
	events, err := store.Claim(context.Background(), 1000, now, lease)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	for _, ev := range events {
		if ev.ID == id {
			return ev, true
		}
	}
	return Event{}, false
}

func TestPostgresOutboxClaimLeaseRetryAndPublish(t *testing.T) {
	pool, store := setupOutboxIntegration(t)
	ctx := context.Background()

	id := uuid.New()
	aggID := uuid.New()
	now := time.Now().UTC()
	_, err := pool.Exec(ctx, `
		INSERT INTO outbox_events (id, aggregate_type, aggregate_id, event_type, routing_key, payload, headers, created_at, next_attempt_at)
		VALUES ($1, 'order', $2, 'order.created', 'order.created', $3, $4, $5, $5)`,
		id, aggID, []byte(`{"hello":"world"}`), []byte(`{"traceparent":"00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"}`), now)
	if err != nil {
		t.Fatalf("insert outbox row: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), "DELETE FROM outbox_events WHERE id = $1", id)
	})

	// 1. Claim leases the row and increments attempts.
	ev, ok := claimByID(t, store, id, now, 30*time.Second)
	if !ok {
		t.Fatal("inserted event was not claimed")
	}
	if ev.Attempts != 1 || ev.EventType != "order.created" || ev.RoutingKey != "order.created" ||
		ev.AggregateID != aggID || string(ev.Payload) == "" || ev.Headers["traceparent"] == "" {
		t.Errorf("unexpected claimed event: %+v", ev)
	}
	// 2. While leased, another claim at the same time skips it.
	if _, ok := claimByID(t, store, id, now, 30*time.Second); ok {
		t.Fatal("leased event was claimed twice before the lease expired")
	}

	// 3. A failure schedules the next attempt and the row is hidden until then.
	next := now.Add(2 * time.Minute)
	if err := store.MarkFailed(ctx, id, "broker unavailable", next); err != nil {
		t.Fatalf("MarkFailed: %v", err)
	}
	if _, ok := claimByID(t, store, id, now.Add(29*time.Second), 30*time.Second); ok {
		t.Fatal("failed event was claimable before next_attempt_at")
	}
	ev, ok = claimByID(t, store, id, next.Add(time.Second), 30*time.Second)
	if !ok {
		t.Fatal("failed event was not claimable after backoff")
	}
	if ev.Attempts != 2 {
		t.Errorf("attempts = %d, want 2", ev.Attempts)
	}
	var lastErr string
	if err := pool.QueryRow(ctx, "SELECT last_error FROM outbox_events WHERE id = $1", id).Scan(&lastErr); err != nil || lastErr != "broker unavailable" {
		t.Errorf("last_error = %q (err=%v)", lastErr, err)
	}

	// 4. After MarkPublished the row is never claimed again.
	publishedAt := next.Add(2 * time.Second)
	if err := store.MarkPublished(ctx, id, publishedAt); err != nil {
		t.Fatalf("MarkPublished: %v", err)
	}
	if _, ok := claimByID(t, store, id, publishedAt.Add(24*time.Hour), 30*time.Second); ok {
		t.Fatal("published event was claimed again")
	}
	var storedPublished *time.Time
	var lastErrAfter *string
	if err := pool.QueryRow(ctx, "SELECT published_at, last_error FROM outbox_events WHERE id = $1", id).Scan(&storedPublished, &lastErrAfter); err != nil {
		t.Fatalf("read published row: %v", err)
	}
	if storedPublished == nil || lastErrAfter != nil {
		t.Errorf("published_at=%v last_error=%v, want published_at set and last_error cleared", storedPublished, lastErrAfter)
	}
}
