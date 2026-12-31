//go:build integration

package orders

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Arshad1996/go-microservices-platform/internal/platform/database"
	"github.com/Arshad1996/go-microservices-platform/migrations"
)

func setupOrdersIntegration(t *testing.T) (*pgxpool.Pool, *PostgresRepository) {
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
	return pool, NewPostgresRepository(pool)
}

// seedUser inserts a synthetic user directly (orders only needs the FK target).
func seedUser(t *testing.T, pool *pgxpool.Pool) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := pool.Exec(context.Background(),
		"INSERT INTO users (id, email, display_name, password_hash) VALUES ($1, $2, $3, $4)",
		id, "orders-it-"+id.String()+"@example.com", "Orders IT", "x")
	if err != nil {
		t.Fatalf("seed user: %v", err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, "DELETE FROM outbox_events WHERE aggregate_id IN (SELECT id FROM orders WHERE user_id = $1)", id)
		_, _ = pool.Exec(ctx, "DELETE FROM orders WHERE user_id = $1", id)
		_, _ = pool.Exec(ctx, "DELETE FROM users WHERE id = $1", id)
	})
	return id
}

func TestPostgresCreateOrderIsAtomicWithOutboxAndIdempotency(t *testing.T) {
	pool, repo := setupOrdersIntegration(t)
	svc := NewService(repo, nil)
	ctx := context.Background()
	userID := seedUser(t, pool)
	otherID := seedUser(t, pool)
	key := "it-key-" + uuid.NewString()

	in := CreateOrderInput{
		Currency: "USD",
		Items: []CreateItemInput{
			{SKU: "sku-1", Name: "Widget", Quantity: 2, UnitPriceMinor: 1999},
			{SKU: "sku-2", Name: "Gadget", Quantity: 1, UnitPriceMinor: 500},
		},
		IdempotencyKey: key,
	}
	order, replayed, err := svc.Create(ctx, userID, in)
	if err != nil || replayed {
		t.Fatalf("Create() = (%v, %v), want new order", err, replayed)
	}
	if order.TotalMinor != 4498 || len(order.Items) != 2 {
		t.Fatalf("unexpected order: %+v", order)
	}

	// Everything was committed in one transaction: order, 2 items, outbox row,
	// idempotency record.
	var orderCount, itemCount, outboxCount, idemCount int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM orders WHERE id = $1", order.ID).Scan(&orderCount); err != nil {
		t.Fatalf("count orders: %v", err)
	}
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM order_items WHERE order_id = $1", order.ID).Scan(&itemCount); err != nil {
		t.Fatalf("count items: %v", err)
	}
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM outbox_events WHERE aggregate_id = $1 AND event_type = 'order.created' AND published_at IS NULL", order.ID).Scan(&outboxCount); err != nil {
		t.Fatalf("count outbox: %v", err)
	}
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM idempotency_records WHERE user_id = $1 AND idempotency_key = $2", userID, key).Scan(&idemCount); err != nil {
		t.Fatalf("count idempotency: %v", err)
	}
	if orderCount != 1 || itemCount != 2 || outboxCount != 1 || idemCount != 1 {
		t.Errorf("counts order=%d items=%d outbox=%d idem=%d, want 1/2/1/1", orderCount, itemCount, outboxCount, idemCount)
	}

	// Replay through the service: same order, nothing new persisted.
	replay, replayed, err := svc.Create(ctx, userID, in)
	if err != nil || !replayed || replay.ID != order.ID {
		t.Fatalf("replay Create() = (%+v, %v, %v)", replay, replayed, err)
	}
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM orders WHERE user_id = $1", userID).Scan(&orderCount); err != nil {
		t.Fatalf("count orders: %v", err)
	}
	if orderCount != 1 {
		t.Errorf("replay created a second order: count = %d", orderCount)
	}

	// Same key, different payload -> conflict.
	changed := in
	changed.Items = []CreateItemInput{{SKU: "sku-1", Name: "Widget", Quantity: 3, UnitPriceMinor: 1999}}
	if _, _, err := svc.Create(ctx, userID, changed); err == nil {
		t.Fatal("Create() with changed payload and same key succeeded")
	}

	// Read back with items in line order.
	got, err := repo.FindOrder(ctx, userID, order.ID)
	if err != nil {
		t.Fatalf("FindOrder: %v", err)
	}
	if len(got.Items) != 2 || got.Items[0].SKU != "sku-1" || got.Items[0].LineTotalMinor != 3998 ||
		got.Items[1].SKU != "sku-2" || got.Items[1].LineTotalMinor != 500 || got.Items[0].LineNo != 0 || got.Items[1].LineNo != 1 {
		t.Errorf("unexpected items: %+v", got.Items)
	}
	// Orders are owner-scoped: another user gets ErrNotFound.
	if _, err := repo.FindOrder(ctx, otherID, order.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("FindOrder for other user error = %v, want ErrNotFound", err)
	}

	// The stored idempotent response round-trips.
	rec, err := repo.FindIdempotency(ctx, userID, OperationCreateOrder, key)
	if err != nil {
		t.Fatalf("FindIdempotency: %v", err)
	}
	if rec.ResponseStatus != 201 || len(rec.ResponseBody) == 0 || rec.RequestHash == "" {
		t.Errorf("unexpected idempotency record: status=%d body=%d hash=%q", rec.ResponseStatus, len(rec.ResponseBody), rec.RequestHash)
	}
	if _, err := repo.FindIdempotency(ctx, otherID, OperationCreateOrder, key); !errors.Is(err, ErrNotFound) {
		t.Errorf("idempotency lookup for other user error = %v, want ErrNotFound", err)
	}
}

func TestPostgresIdempotencyDuplicateRollsBackWholeTransaction(t *testing.T) {
	pool, repo := setupOrdersIntegration(t)
	svc := NewService(repo, nil)
	ctx := context.Background()
	userID := seedUser(t, pool)
	key := "it-race-" + uuid.NewString()

	in := CreateOrderInput{
		Currency:       "USD",
		Items:          []CreateItemInput{{SKU: "sku-1", Name: "Widget", Quantity: 1, UnitPriceMinor: 100}},
		IdempotencyKey: key,
	}
	if _, _, err := svc.Create(ctx, userID, in); err != nil {
		t.Fatalf("seed order: %v", err)
	}

	// A repository-level duplicate insert (the concurrent-writer case) must fail
	// without persisting the order, items or outbox row from the losing call.
	loserOrder := &Order{
		ID: uuid.New(), UserID: userID, Status: StatusPending, Currency: "USD", TotalMinor: 100,
		Items:     []Item{{ID: uuid.New(), OrderID: uuid.Nil, LineNo: 0, SKU: "sku-1", Name: "Widget", Quantity: 1, UnitPriceMinor: 100, LineTotalMinor: 100}},
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	loserOrder.Items[0].OrderID = loserOrder.ID
	err := repo.CreateOrder(ctx, CreateOrderParams{
		Order:          loserOrder,
		IdempotencyKey: key,
		RequestHash:    "different-hash",
		ResponseStatus: 201,
		ResponseBody:   []byte(`{"order":{"id":"` + loserOrder.ID.String() + `"}}`),
		Outbox: OutboxMessage{
			ID: uuid.New(), AggregateType: "order", AggregateID: loserOrder.ID,
			EventType: "order.created", RoutingKey: "order.created",
			Payload: []byte(`{"loser":true}`), Headers: map[string]string{}, CreatedAt: time.Now().UTC(),
		},
	})
	if !errors.Is(err, ErrIdempotencyExists) {
		t.Fatalf("duplicate CreateOrder error = %v, want ErrIdempotencyExists", err)
	}
	var orders, outbox int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM orders WHERE id = $1", loserOrder.ID).Scan(&orders); err != nil {
		t.Fatalf("count orders: %v", err)
	}
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM outbox_events WHERE aggregate_id = $1", loserOrder.ID).Scan(&outbox); err != nil {
		t.Fatalf("count outbox: %v", err)
	}
	if orders != 0 || outbox != 0 {
		t.Errorf("losing duplicate left rows behind: orders=%d outbox=%d", orders, outbox)
	}
	// The original idempotency record is untouched.
	rec, err := repo.FindIdempotency(ctx, userID, OperationCreateOrder, key)
	if err != nil || rec.RequestHash == "different-hash" {
		t.Errorf("original idempotency record was modified: %+v err=%v", rec, err)
	}
}

func TestPostgresListOrdersCursorPagination(t *testing.T) {
	pool, repo := setupOrdersIntegration(t)
	svc := NewService(repo, nil)
	ctx := context.Background()
	userID := seedUser(t, pool)
	otherID := seedUser(t, pool)

	var ids []uuid.UUID
	for i := 0; i < 5; i++ {
		o, _, err := svc.Create(ctx, userID, CreateOrderInput{
			Currency: "USD",
			Items:    []CreateItemInput{{SKU: "sku-1", Name: "Widget", Quantity: 1, UnitPriceMinor: int64(100 + i)}},
		})
		if err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
		ids = append(ids, o.ID)
		time.Sleep(2 * time.Millisecond) // distinct created_at values for a stable order
	}
	// Another user's order must never leak into the listing.
	if _, _, err := svc.Create(ctx, otherID, CreateOrderInput{
		Currency: "USD", Items: []CreateItemInput{{SKU: "sku-9", Name: "Other", Quantity: 1, UnitPriceMinor: 999}},
	}); err != nil {
		t.Fatalf("create other user's order: %v", err)
	}

	var seen []uuid.UUID
	cursor := ""
	for page := 0; page < 3; page++ {
		list, meta, err := svc.List(ctx, userID, 2, cursor)
		if err != nil {
			t.Fatalf("List page %d: %v", page, err)
		}
		for _, o := range list {
			if o.UserID != userID {
				t.Fatalf("listing leaked another user's order: %+v", o)
			}
			if len(o.Items) != 1 {
				t.Errorf("order %s has %d items, want 1", o.ID, len(o.Items))
			}
			seen = append(seen, o.ID)
		}
		if page < 2 && !meta.HasMore {
			t.Fatalf("page %d: HasMore = false, want true", page)
		}
		if page == 2 && (meta.HasMore || meta.NextCursor != "") {
			t.Fatalf("last page meta = %+v, want no more", meta)
		}
		cursor = meta.NextCursor
	}
	if len(seen) != 5 {
		t.Fatalf("saw %d orders across pages, want 5", len(seen))
	}
	// List is newest first: the reverse of creation order.
	for i, id := range seen {
		if id != ids[len(ids)-1-i] {
			t.Errorf("position %d = %s, want %s", i, id, ids[len(ids)-1-i])
		}
	}
}
