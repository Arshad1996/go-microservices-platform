package orders

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Arshad1996/go-microservices-platform/internal/platform/apperr"
)

// fakeOrdersRepo is an in-memory Repository implementing the same semantics
// as the PostgreSQL repository for service tests.
type fakeOrdersRepo struct {
	mu           sync.Mutex
	orders       map[uuid.UUID]*Order
	idem         map[string]*IdempotencyRecord
	createCalls  int
	findCalls    int
	raceOnCreate bool
	lastParams   *CreateOrderParams
}

func newFakeOrdersRepo() *fakeOrdersRepo {
	return &fakeOrdersRepo{orders: map[uuid.UUID]*Order{}, idem: map[string]*IdempotencyRecord{}}
}

func idemMapKey(userID uuid.UUID, op, key string) string {
	return userID.String() + "|" + op + "|" + key
}

func cloneOrder(o *Order) *Order {
	cp := *o
	cp.Items = append([]Item(nil), o.Items...)
	return &cp
}

func (f *fakeOrdersRepo) CreateOrder(_ context.Context, p CreateOrderParams) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createCalls++
	cp := p
	f.lastParams = &cp
	if p.IdempotencyKey != "" {
		k := idemMapKey(p.Order.UserID, OperationCreateOrder, p.IdempotencyKey)
		if _, exists := f.idem[k]; exists {
			return ErrIdempotencyExists
		}
		f.idem[k] = &IdempotencyRecord{
			RequestHash:    p.RequestHash,
			ResponseStatus: p.ResponseStatus,
			ResponseBody:   append([]byte(nil), p.ResponseBody...),
			CreatedAt:      p.Order.CreatedAt,
		}
		if f.raceOnCreate {
			// Simulate a concurrent duplicate that won the insert race: the
			// record exists but this call's order was not persisted.
			f.raceOnCreate = false
			return ErrIdempotencyExists
		}
	}
	f.orders[p.Order.ID] = cloneOrder(p.Order)
	return nil
}

func (f *fakeOrdersRepo) FindOrder(_ context.Context, userID, orderID uuid.UUID) (*Order, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.findCalls++
	o, ok := f.orders[orderID]
	if !ok || o.UserID != userID {
		return nil, ErrNotFound
	}
	return cloneOrder(o), nil
}

func (f *fakeOrdersRepo) ListOrders(_ context.Context, userID uuid.UUID, limit int, cursor *Cursor) ([]*Order, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var list []*Order
	for _, o := range f.orders {
		if o.UserID != userID {
			continue
		}
		if cursor != nil {
			if o.CreatedAt.After(cursor.CreatedAt) {
				continue
			}
			if o.CreatedAt.Equal(cursor.CreatedAt) && o.ID.String() >= cursor.ID.String() {
				continue
			}
		}
		list = append(list, cloneOrder(o))
	}
	sort.Slice(list, func(i, j int) bool {
		if !list[i].CreatedAt.Equal(list[j].CreatedAt) {
			return list[i].CreatedAt.After(list[j].CreatedAt)
		}
		return list[i].ID.String() > list[j].ID.String()
	})
	if len(list) > limit {
		list = list[:limit]
	}
	return list, nil
}

func (f *fakeOrdersRepo) FindIdempotency(_ context.Context, userID uuid.UUID, operation, key string) (*IdempotencyRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rec, ok := f.idem[idemMapKey(userID, operation, key)]
	if !ok {
		return nil, ErrNotFound
	}
	cp := *rec
	return &cp, nil
}

type fakeOrderCache struct {
	mu   sync.Mutex
	data map[string][]byte
}

func newFakeOrderCache() *fakeOrderCache {
	return &fakeOrderCache{data: map[string][]byte{}}
}

func (c *fakeOrderCache) GetJSON(_ context.Context, key string, dst any) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	raw, ok := c.data[key]
	if !ok {
		return false
	}
	return json.Unmarshal(raw, dst) == nil
}

func (c *fakeOrderCache) SetJSON(_ context.Context, key string, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.data[key] = raw
}

func seqID(n int) uuid.UUID {
	return uuid.MustParse(fmt.Sprintf("00000000-0000-0000-0000-%012d", n))
}

func newTestOrderService(repo Repository, cache Cache) *Service {
	svc := NewService(repo, cache)
	n := 0
	svc.newID = func() uuid.UUID { n++; return seqID(n) }
	svc.now = func() time.Time { return time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC) }
	return svc
}

func wantAppErr(t *testing.T, err error, status int, code string) *apperr.Error {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error %d %s, got nil", status, code)
	}
	var appErr *apperr.Error
	if !errors.As(err, &appErr) {
		t.Fatalf("expected *apperr.Error, got %T: %v", err, err)
	}
	if appErr.Status != status || appErr.Code != code {
		t.Fatalf("error = %d %s, want %d %s", appErr.Status, appErr.Code, status, code)
	}
	return appErr
}

func validInput(key string) CreateOrderInput {
	return CreateOrderInput{
		Currency: "usd",
		Items: []CreateItemInput{
			{SKU: "sku-1", Name: " Widget ", Quantity: 2, UnitPriceMinor: 1999},
			{SKU: "sku-2", Name: "Gadget", Quantity: 1, UnitPriceMinor: 500},
		},
		IdempotencyKey: key,
	}
}

func TestCreateComputesTotalsAndWritesOutbox(t *testing.T) {
	repo := newFakeOrdersRepo()
	svc := newTestOrderService(repo, nil)
	userID := uuid.New()

	order, replayed, err := svc.Create(context.Background(), userID, validInput(""))
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if replayed {
		t.Error("first create reported as replayed")
	}
	if order.UserID != userID || order.Status != StatusPending || order.Currency != "USD" {
		t.Errorf("unexpected order header: %+v", order)
	}
	if order.TotalMinor != 4498 {
		t.Errorf("TotalMinor = %d, want 4498", order.TotalMinor)
	}
	if len(order.Items) != 2 {
		t.Fatalf("items = %d, want 2", len(order.Items))
	}
	if order.Items[0].Name != "Widget" || order.Items[0].LineTotalMinor != 3998 || order.Items[0].LineNo != 0 {
		t.Errorf("unexpected item 0: %+v", order.Items[0])
	}
	if order.Items[1].LineTotalMinor != 500 || order.Items[1].LineNo != 1 {
		t.Errorf("unexpected item 1: %+v", order.Items[1])
	}
	for _, it := range order.Items {
		if it.OrderID != order.ID || it.ID == uuid.Nil {
			t.Errorf("item not linked to order: %+v", it)
		}
	}

	p := repo.lastParams
	if p == nil {
		t.Fatal("repository was not called")
	}
	for _, id := range []uuid.UUID{order.ID, order.Items[0].ID, order.Items[1].ID, p.Outbox.ID} {
		if id == uuid.Nil {
			t.Error("an entity id is nil")
		}
	}
	if p.Outbox.EventType != "order.created" || p.Outbox.RoutingKey != "order.created" ||
		p.Outbox.AggregateType != "order" || p.Outbox.AggregateID != order.ID {
		t.Errorf("unexpected outbox message: %+v", p.Outbox)
	}
	var env struct {
		ID            uuid.UUID `json:"id"`
		Type          string    `json:"type"`
		SchemaVersion int       `json:"schema_version"`
		OccurredAt    time.Time `json:"occurred_at"`
		Data          Order     `json:"data"`
	}
	if err := json.Unmarshal(p.Outbox.Payload, &env); err != nil {
		t.Fatalf("outbox payload is not valid JSON: %v", err)
	}
	if env.ID != p.Outbox.ID || env.Type != "order.created" || env.SchemaVersion != 1 || env.Data.ID != order.ID || env.Data.TotalMinor != 4498 {
		t.Errorf("unexpected event envelope: %+v", env)
	}
	if p.IdempotencyKey != "" {
		t.Errorf("idempotency key stored without one being supplied: %q", p.IdempotencyKey)
	}
}

func TestCreateValidation(t *testing.T) {
	tooMany := make([]CreateItemInput, MaxItemsPerOrder+1)
	for i := range tooMany {
		tooMany[i] = CreateItemInput{SKU: "sku", Name: "Item", Quantity: 1, UnitPriceMinor: 100}
	}
	longKey := make([]byte, 129)
	for i := range longKey {
		longKey[i] = 'k'
	}

	cases := []struct {
		name      string
		in        CreateOrderInput
		wantField string
	}{
		{"bad currency", CreateOrderInput{Currency: "US", Items: validInput("").Items}, "currency"},
		{"numeric currency", CreateOrderInput{Currency: "123", Items: validInput("").Items}, "currency"},
		{"no items", CreateOrderInput{Currency: "USD"}, "items"},
		{"too many items", CreateOrderInput{Currency: "USD", Items: tooMany}, "items"},
		{"zero quantity", CreateOrderInput{Currency: "USD", Items: []CreateItemInput{{SKU: "sku", Name: "N", Quantity: 0, UnitPriceMinor: 1}}}, "items[0].quantity"},
		{"quantity too large", CreateOrderInput{Currency: "USD", Items: []CreateItemInput{{SKU: "sku", Name: "N", Quantity: MaxQuantityPerItem + 1, UnitPriceMinor: 1}}}, "items[0].quantity"},
		{"negative price", CreateOrderInput{Currency: "USD", Items: []CreateItemInput{{SKU: "sku", Name: "N", Quantity: 1, UnitPriceMinor: -1}}}, "items[0].unit_price_minor"},
		{"price too large", CreateOrderInput{Currency: "USD", Items: []CreateItemInput{{SKU: "sku", Name: "N", Quantity: 1, UnitPriceMinor: MaxUnitPriceMinor + 1}}}, "items[0].unit_price_minor"},
		{"bad sku", CreateOrderInput{Currency: "USD", Items: []CreateItemInput{{SKU: "bad sku!", Name: "N", Quantity: 1, UnitPriceMinor: 1}}}, "items[0].sku"},
		{"empty name", CreateOrderInput{Currency: "USD", Items: []CreateItemInput{{SKU: "sku", Name: "   ", Quantity: 1, UnitPriceMinor: 1}}}, "items[0].name"},
		{"bad idempotency key", CreateOrderInput{Currency: "USD", Items: validInput("").Items, IdempotencyKey: "has spaces"}, "idempotency_key"},
		{"long idempotency key", CreateOrderInput{Currency: "USD", Items: validInput("").Items, IdempotencyKey: string(longKey)}, "idempotency_key"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := newFakeOrdersRepo()
			svc := newTestOrderService(repo, nil)
			_, _, err := svc.Create(context.Background(), uuid.New(), tc.in)
			appErr := wantAppErr(t, err, 422, "validation_error")
			found := false
			for _, d := range appErr.Details {
				if d.Field == tc.wantField {
					found = true
				}
			}
			if !found {
				t.Errorf("details %+v do not mention %q", appErr.Details, tc.wantField)
			}
			if repo.createCalls != 0 {
				t.Errorf("repository was called %d times for invalid input", repo.createCalls)
			}
		})
	}
}

func TestCreateIdempotentReplay(t *testing.T) {
	repo := newFakeOrdersRepo()
	svc := newTestOrderService(repo, nil)
	ctx := context.Background()
	userID := uuid.New()

	first, replayed, err := svc.Create(ctx, userID, validInput("key-1"))
	if err != nil || replayed {
		t.Fatalf("first Create() = (%v, %v), want new order", err, replayed)
	}

	// Same key, same request (even with different case/whitespace) -> replay.
	again := CreateOrderInput{
		Currency: " USD ",
		Items: []CreateItemInput{
			{SKU: "sku-1", Name: "Widget", Quantity: 2, UnitPriceMinor: 1999},
			{SKU: "sku-2", Name: "Gadget", Quantity: 1, UnitPriceMinor: 500},
		},
		IdempotencyKey: "key-1",
	}
	second, replayed, err := svc.Create(ctx, userID, again)
	if err != nil {
		t.Fatalf("replay Create() error = %v", err)
	}
	if !replayed {
		t.Error("second create was not reported as replayed")
	}
	if second.ID != first.ID || second.TotalMinor != first.TotalMinor || len(second.Items) != len(first.Items) {
		t.Errorf("replayed order differs: %+v vs %+v", second, first)
	}
	if repo.createCalls != 1 {
		t.Errorf("repository CreateOrder calls = %d, want 1", repo.createCalls)
	}

	// Same key, different request -> conflict.
	changed := validInput("key-1")
	changed.Items = []CreateItemInput{{SKU: "sku-1", Name: "Widget", Quantity: 3, UnitPriceMinor: 1999}}
	_, _, err = svc.Create(ctx, userID, changed)
	wantAppErr(t, err, 409, "idempotency_conflict")

	// Same key for a different user is independent.
	if _, replayed, err := svc.Create(ctx, uuid.New(), validInput("key-1")); err != nil || replayed {
		t.Errorf("other user's identical key: replayed=%v err=%v", replayed, err)
	}
	if repo.createCalls != 2 {
		t.Errorf("repository CreateOrder calls = %d, want 2", repo.createCalls)
	}
}

func TestCreateIdempotencyRaceReplaysWinner(t *testing.T) {
	repo := newFakeOrdersRepo()
	svc := newTestOrderService(repo, nil)
	ctx := context.Background()
	userID := uuid.New()

	repo.raceOnCreate = true
	order, replayed, err := svc.Create(ctx, userID, validInput("race-key"))
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if !replayed {
		t.Error("lost race was not reported as replayed")
	}
	if order == nil || order.TotalMinor != 4498 || len(order.Items) != 2 {
		t.Errorf("unexpected replayed order: %+v", order)
	}
	if repo.createCalls != 1 {
		t.Errorf("repository CreateOrder calls = %d, want 1", repo.createCalls)
	}
	if len(repo.orders) != 0 {
		t.Errorf("losing duplicate persisted an order: %d", len(repo.orders))
	}
}

func TestGetUsesCacheAndHidesOtherUsersOrders(t *testing.T) {
	repo := newFakeOrdersRepo()
	cache := newFakeOrderCache()
	svc := newTestOrderService(repo, cache)
	ctx := context.Background()
	owner := uuid.New()
	other := uuid.New()

	order, _, err := svc.Create(ctx, owner, validInput(""))
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	// Create stored the order in the cache; clear to exercise the DB path.
	cache.mu.Lock()
	cache.data = map[string][]byte{}
	cache.mu.Unlock()

	got, err := svc.Get(ctx, owner, order.ID)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if got.ID != order.ID || len(got.Items) != 2 || got.Items[0].LineTotalMinor != 3998 {
		t.Errorf("unexpected order: %+v", got)
	}
	if repo.findCalls != 1 {
		t.Errorf("findCalls = %d, want 1", repo.findCalls)
	}

	// Second read is served from cache.
	if _, err := svc.Get(ctx, owner, order.ID); err != nil {
		t.Fatalf("cached Get() error = %v", err)
	}
	if repo.findCalls != 1 {
		t.Errorf("findCalls = %d after cached read, want 1", repo.findCalls)
	}

	// Another user cannot read the order, cached or not.
	_, err = svc.Get(ctx, other, order.ID)
	wantAppErr(t, err, 404, "not_found")

	_, err = svc.Get(ctx, owner, uuid.New())
	wantAppErr(t, err, 404, "not_found")
}

func TestListPagination(t *testing.T) {
	repo := newFakeOrdersRepo()
	svc := newTestOrderService(repo, nil)
	ctx := context.Background()
	userID := uuid.New()
	other := uuid.New()

	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	created := make([]*Order, 0, 5)
	for i := 0; i < 5; i++ {
		svc.now = func() time.Time { return base.Add(time.Duration(i) * time.Minute) }
		o, _, err := svc.Create(ctx, userID, validInput(""))
		if err != nil {
			t.Fatalf("Create(%d) error = %v", i, err)
		}
		created = append(created, o)
	}
	// Another user's order must never appear.
	svc.now = func() time.Time { return base.Add(10 * time.Minute) }
	if _, _, err := svc.Create(ctx, other, validInput("")); err != nil {
		t.Fatalf("Create(other) error = %v", err)
	}

	// Page 1: newest two.
	page1, meta, err := svc.List(ctx, userID, 2, "")
	if err != nil {
		t.Fatalf("List page1 error = %v", err)
	}
	if len(page1) != 2 || !meta.HasMore || meta.NextCursor == "" {
		t.Fatalf("page1: len=%d meta=%+v", len(page1), meta)
	}
	if page1[0].ID != created[4].ID || page1[1].ID != created[3].ID {
		t.Errorf("page1 order wrong: %v, %v", page1[0].ID, page1[1].ID)
	}
	if len(page1[0].Items) != 2 {
		t.Errorf("list did not populate items: %+v", page1[0].Items)
	}

	// Page 2.
	page2, meta, err := svc.List(ctx, userID, 2, meta.NextCursor)
	if err != nil {
		t.Fatalf("List page2 error = %v", err)
	}
	if len(page2) != 2 || !meta.HasMore {
		t.Fatalf("page2: len=%d meta=%+v", len(page2), meta)
	}
	if page2[0].ID != created[2].ID || page2[1].ID != created[1].ID {
		t.Errorf("page2 order wrong")
	}

	// Page 3: last one, no more.
	page3, meta, err := svc.List(ctx, userID, 2, meta.NextCursor)
	if err != nil {
		t.Fatalf("List page3 error = %v", err)
	}
	if len(page3) != 1 || meta.HasMore || meta.NextCursor != "" {
		t.Fatalf("page3: len=%d meta=%+v", len(page3), meta)
	}
	if page3[0].ID != created[0].ID {
		t.Errorf("page3 order wrong")
	}

	// Empty result is an empty slice, not null.
	page4, meta, err := svc.List(ctx, uuid.New(), 2, "")
	if err != nil {
		t.Fatalf("List empty error = %v", err)
	}
	if page4 == nil || len(page4) != 0 || meta.HasMore {
		t.Errorf("empty list: %v meta=%+v", page4, meta)
	}

	// Validation.
	_, _, err = svc.List(ctx, userID, 101, "")
	wantAppErr(t, err, 422, "validation_error")
	_, _, err = svc.List(ctx, userID, -1, "")
	wantAppErr(t, err, 422, "validation_error")
	_, _, err = svc.List(ctx, userID, 10, "!!!not-a-cursor")
	wantAppErr(t, err, 422, "validation_error")
}

func TestCursorRoundTrip(t *testing.T) {
	want := &Cursor{CreatedAt: time.Date(2026, 5, 6, 7, 8, 9, 123456789, time.UTC), ID: uuid.New()}
	got, err := decodeCursor(encodeCursor(want))
	if err != nil {
		t.Fatalf("decodeCursor() error = %v", err)
	}
	if !got.CreatedAt.Equal(want.CreatedAt) || got.ID != want.ID {
		t.Errorf("round trip mismatch: %+v vs %+v", got, want)
	}
}
