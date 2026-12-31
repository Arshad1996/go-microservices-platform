package orders

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/Arshad1996/go-microservices-platform/internal/platform/apperr"
	"github.com/Arshad1996/go-microservices-platform/internal/platform/observability"
)

const (
	// MaxItemsPerOrder bounds the request size.
	MaxItemsPerOrder = 50
	// MaxQuantityPerItem bounds line quantities and keeps totals far from overflow.
	MaxQuantityPerItem = 1000
	// MaxUnitPriceMinor is the largest accepted unit price in minor units.
	MaxUnitPriceMinor int64 = 1_000_000_000_000
	// DefaultListLimit and MaxListLimit bound pagination.
	DefaultListLimit = 20
	MaxListLimit     = 100
)

var (
	currencyPattern = regexp.MustCompile(`^[A-Z]{3}$`)
	skuPattern      = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	idemKeyPattern  = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)
)

// Cache is the subset of the Redis cache used for order read-through caching.
type Cache interface {
	GetJSON(ctx context.Context, key string, dst any) bool
	SetJSON(ctx context.Context, key string, v any)
}

// Service implements order use cases.
type Service struct {
	repo    Repository
	cache   Cache
	now     func() time.Time
	newID   func() uuid.UUID
	tracer  trace.Tracer
	created metric.Int64Counter
}

// NewService builds the orders service.
func NewService(repo Repository, cache Cache) *Service {
	meter := otel.Meter("go-microservices-platform/orders")
	counter, _ := meter.Int64Counter("app.orders.created", metric.WithDescription("Orders created"))
	return &Service{
		repo:    repo,
		cache:   cache,
		now:     func() time.Time { return time.Now().UTC() },
		newID:   uuid.New,
		tracer:  otel.Tracer("go-microservices-platform/orders"),
		created: counter,
	}
}

// Create validates the request, computes all money on the server, and writes
// the order, outbox event and idempotency record atomically. The boolean
// result is true when a stored response was replayed for a repeated
// Idempotency-Key.
func (s *Service) Create(ctx context.Context, userID uuid.UUID, in CreateOrderInput) (*Order, bool, error) {
	norm, details := normalizeCreate(in)
	if len(details) > 0 {
		return nil, false, apperr.Validation("request validation failed", details...)
	}

	requestHash := hashCreateRequest(norm)

	// Fast path: a previous request with this key already completed.
	if norm.IdempotencyKey != "" {
		order, replayed, err := s.replayIfPresent(ctx, userID, norm.IdempotencyKey, requestHash)
		if err != nil {
			return nil, false, err
		}
		if replayed {
			return order, true, nil
		}
	}

	now := s.now()
	order := &Order{
		ID:         s.newID(),
		UserID:     userID,
		Status:     StatusPending,
		Currency:   norm.Currency,
		TotalMinor: 0,
		Items:      make([]Item, 0, len(norm.Items)),
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	for i, it := range norm.Items {
		line := it.UnitPriceMinor * int64(it.Quantity)
		order.Items = append(order.Items, Item{
			ID:             s.newID(),
			OrderID:        order.ID,
			LineNo:         i,
			SKU:            it.SKU,
			Name:           it.Name,
			Quantity:       it.Quantity,
			UnitPriceMinor: it.UnitPriceMinor,
			LineTotalMinor: line,
		})
		order.TotalMinor += line
	}

	eventID := s.newID()
	payload, err := json.Marshal(eventEnvelope{
		ID:            eventID,
		Type:          "order.created",
		SchemaVersion: 1,
		OccurredAt:    now,
		Data:          order,
	})
	if err != nil {
		return nil, false, apperr.Internal(fmt.Errorf("encode order.created event: %w", err))
	}
	responseBody, err := json.Marshal(order)
	if err != nil {
		return nil, false, apperr.Internal(fmt.Errorf("encode order response: %w", err))
	}

	params := CreateOrderParams{
		Order:          order,
		IdempotencyKey: norm.IdempotencyKey,
		RequestHash:    requestHash,
		ResponseStatus: 201,
		ResponseBody:   responseBody,
		Outbox: OutboxMessage{
			ID:            eventID,
			AggregateType: "order",
			AggregateID:   order.ID,
			EventType:     "order.created",
			RoutingKey:    "order.created",
			Payload:       payload,
			Headers:       observability.TraceHeaders(ctx),
			CreatedAt:     now,
		},
	}

	if err := s.repo.CreateOrder(ctx, params); err != nil {
		if errors.Is(err, ErrIdempotencyExists) && norm.IdempotencyKey != "" {
			// A concurrent duplicate won the race; replay or conflict based on
			// the stored request hash.
			existing, replayed, replayErr := s.replayIfPresent(ctx, userID, norm.IdempotencyKey, requestHash)
			if replayErr != nil {
				return nil, false, replayErr
			}
			if replayed {
				return existing, true, nil
			}
			return nil, false, idempotencyConflict()
		}
		return nil, false, apperr.Internal(fmt.Errorf("create order: %w", err))
	}

	if s.cache != nil {
		s.cache.SetJSON(ctx, orderCacheKey(userID, order.ID), order)
	}
	span := trace.SpanFromContext(ctx)
	span.SetAttributes(attribute.String("order.id", order.ID.String()))
	span.SetAttributes(attribute.Int("order.item_count", len(order.Items)))
	if s.created != nil {
		s.created.Add(ctx, 1)
	}
	return order, false, nil
}

// Get returns one order owned by userID, using the read-through cache. Orders
// are immutable in this scope, so entries only expire by TTL.
func (s *Service) Get(ctx context.Context, userID, orderID uuid.UUID) (*Order, error) {
	key := orderCacheKey(userID, orderID)
	if s.cache != nil {
		var cached Order
		if s.cache.GetJSON(ctx, key, &cached) {
			return &cached, nil
		}
	}
	order, err := s.repo.FindOrder(ctx, userID, orderID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, apperr.NotFound("order not found")
		}
		return nil, apperr.Internal(fmt.Errorf("get order: %w", err))
	}
	if s.cache != nil {
		s.cache.SetJSON(ctx, key, order)
	}
	return order, nil
}

// List returns orders for userID newest first with opaque cursor pagination.
func (s *Service) List(ctx context.Context, userID uuid.UUID, limit int, cursorStr string) ([]*Order, Page, error) {
	if limit == 0 {
		limit = DefaultListLimit
	}
	if limit < 1 || limit > MaxListLimit {
		return nil, Page{}, apperr.Validation("request validation failed",
			apperr.Detail{Field: "limit", Issue: fmt.Sprintf("must be between 1 and %d", MaxListLimit)})
	}

	var cursor *Cursor
	if cursorStr != "" {
		c, err := decodeCursor(cursorStr)
		if err != nil {
			return nil, Page{}, apperr.Validation("request validation failed",
				apperr.Detail{Field: "cursor", Issue: "is not a valid pagination cursor"})
		}
		cursor = c
	}

	rows, err := s.repo.ListOrders(ctx, userID, limit+1, cursor)
	if err != nil {
		return nil, Page{}, apperr.Internal(fmt.Errorf("list orders: %w", err))
	}

	page := Page{}
	if len(rows) > limit {
		page.HasMore = true
		rows = rows[:limit]
		last := rows[len(rows)-1]
		page.NextCursor = encodeCursor(&Cursor{CreatedAt: last.CreatedAt, ID: last.ID})
	}
	if rows == nil {
		rows = []*Order{}
	}
	return rows, page, nil
}

// replayIfPresent returns (order, true, nil) when a stored response exists and
// matches requestHash, (nil, false, nil) when no record exists, and a conflict
// error when the key was used with a different request.
func (s *Service) replayIfPresent(ctx context.Context, userID uuid.UUID, key, requestHash string) (*Order, bool, error) {
	rec, err := s.repo.FindIdempotency(ctx, userID, OperationCreateOrder, key)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, false, nil
		}
		return nil, false, apperr.Internal(fmt.Errorf("lookup idempotency record: %w", err))
	}
	if rec.RequestHash != requestHash {
		return nil, false, idempotencyConflict()
	}
	var order Order
	if err := json.Unmarshal(rec.ResponseBody, &order); err != nil {
		return nil, false, apperr.Internal(fmt.Errorf("decode stored idempotent response: %w", err))
	}
	return &order, true, nil
}

func idempotencyConflict() error {
	return apperr.Conflict("idempotency_conflict", "Idempotency-Key was already used with a different request")
}

func orderCacheKey(userID, orderID uuid.UUID) string {
	return "order:" + userID.String() + ":" + orderID.String()
}

type canonicalItem struct {
	SKU            string `json:"sku"`
	Name           string `json:"name"`
	Quantity       int    `json:"quantity"`
	UnitPriceMinor int64  `json:"unit_price_minor"`
}

type canonicalCreate struct {
	Currency string          `json:"currency"`
	Items    []canonicalItem `json:"items"`
}

type eventEnvelope struct {
	ID            uuid.UUID `json:"id"`
	Type          string    `json:"type"`
	SchemaVersion int       `json:"schema_version"`
	OccurredAt    time.Time `json:"occurred_at"`
	Data          *Order    `json:"data"`
}

// normalizeCreate trims and validates the input, returning the normalized
// form and any field-level problems.
func normalizeCreate(in CreateOrderInput) (CreateOrderInput, []apperr.Detail) {
	out := CreateOrderInput{
		Currency:       strings.ToUpper(strings.TrimSpace(in.Currency)),
		IdempotencyKey: strings.TrimSpace(in.IdempotencyKey),
	}
	var details []apperr.Detail
	add := func(field, issue string) {
		details = append(details, apperr.Detail{Field: field, Issue: issue})
	}

	if !currencyPattern.MatchString(out.Currency) {
		add("currency", "must be a 3-letter ISO currency code such as USD or EUR")
	}
	if len(in.Items) < 1 || len(in.Items) > MaxItemsPerOrder {
		add("items", fmt.Sprintf("must contain between 1 and %d items", MaxItemsPerOrder))
	}
	out.Items = make([]CreateItemInput, 0, len(in.Items))
	for i, it := range in.Items {
		prefix := fmt.Sprintf("items[%d]", i)
		sku := strings.TrimSpace(it.SKU)
		name := strings.TrimSpace(it.Name)
		if !skuPattern.MatchString(sku) {
			add(prefix+".sku", "must be 1-64 characters of letters, digits, dot, underscore or hyphen")
		}
		if n := utf8.RuneCountInString(name); n < 1 || n > 200 {
			add(prefix+".name", "must be between 1 and 200 characters")
		}
		if it.Quantity < 1 || it.Quantity > MaxQuantityPerItem {
			add(prefix+".quantity", fmt.Sprintf("must be between 1 and %d", MaxQuantityPerItem))
		}
		if it.UnitPriceMinor < 0 || it.UnitPriceMinor > MaxUnitPriceMinor {
			add(prefix+".unit_price_minor", fmt.Sprintf("must be between 0 and %d", MaxUnitPriceMinor))
		}
		out.Items = append(out.Items, CreateItemInput{
			SKU:            sku,
			Name:           name,
			Quantity:       it.Quantity,
			UnitPriceMinor: it.UnitPriceMinor,
		})
	}
	if out.IdempotencyKey != "" && !idemKeyPattern.MatchString(out.IdempotencyKey) {
		add("idempotency_key", "must be 1-128 characters of letters, digits, dot, underscore, colon or hyphen")
	}
	return out, details
}

func hashCreateRequest(norm CreateOrderInput) string {
	canonical := canonicalCreate{Currency: norm.Currency, Items: make([]canonicalItem, 0, len(norm.Items))}
	for _, it := range norm.Items {
		canonical.Items = append(canonical.Items, canonicalItem{
			SKU:            it.SKU,
			Name:           it.Name,
			Quantity:       it.Quantity,
			UnitPriceMinor: it.UnitPriceMinor,
		})
	}
	raw, _ := json.Marshal(canonical)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

type cursorPayload struct {
	CreatedAt string `json:"t"`
	ID        string `json:"i"`
}

func encodeCursor(c *Cursor) string {
	raw, _ := json.Marshal(cursorPayload{CreatedAt: c.CreatedAt.UTC().Format(time.RFC3339Nano), ID: c.ID.String()})
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeCursor(s string) (*Cursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	var p cursorPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, err
	}
	ts, err := time.Parse(time.RFC3339Nano, p.CreatedAt)
	if err != nil {
		return nil, err
	}
	id, err := uuid.Parse(p.ID)
	if err != nil {
		return nil, err
	}
	return &Cursor{CreatedAt: ts, ID: id}, nil
}
