// Package orders is the orders bounded context: order creation with server-side
// pricing, idempotent retries, read-through caching and transactional outbox
// events. It depends on identity only through the authenticated user ID.
package orders

import (
	"errors"
	"time"

	"github.com/google/uuid"
)

// OperationCreateOrder scopes idempotency keys to the create-order operation.
const OperationCreateOrder = "create_order"

// Order statuses. The lifecycle is intentionally minimal in this scope:
// orders are created as "pending" and the state machine for confirmation and
// cancellation is a documented extension point.
const (
	StatusPending = "pending"
)

// ErrNotFound is returned when an order does not exist for the user.
var ErrNotFound = errors.New("orders: not found")

// ErrIdempotencyConflict is returned when an idempotency key is reused with a
// different request payload.
var ErrIdempotencyConflict = errors.New("orders: idempotency key reused with a different request")

// ErrIdempotencyExists is returned by the repository when the record already
// exists (a concurrent duplicate won the race).
var ErrIdempotencyExists = errors.New("orders: idempotency record already exists")

// Order is the aggregate root returned by the API.
type Order struct {
	ID         uuid.UUID `json:"id"`
	UserID     uuid.UUID `json:"user_id"`
	Status     string    `json:"status"`
	Currency   string    `json:"currency"`
	TotalMinor int64     `json:"total_minor"`
	Items      []Item    `json:"items"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// Item is one line of an order. All amounts are integer minor units.
type Item struct {
	ID             uuid.UUID `json:"id"`
	OrderID        uuid.UUID `json:"order_id"`
	LineNo         int       `json:"-"`
	SKU            string    `json:"sku"`
	Name           string    `json:"name"`
	Quantity       int       `json:"quantity"`
	UnitPriceMinor int64     `json:"unit_price_minor"`
	LineTotalMinor int64     `json:"line_total_minor"`
}

// CreateItemInput is one requested line item.
type CreateItemInput struct {
	SKU            string
	Name           string
	Quantity       int
	UnitPriceMinor int64
}

// CreateOrderInput is the create-order use-case input.
type CreateOrderInput struct {
	Currency       string
	Items          []CreateItemInput
	IdempotencyKey string
}

// Page is cursor pagination metadata.
type Page struct {
	NextCursor string `json:"next_cursor,omitempty"`
	HasMore    bool   `json:"has_more"`
}

// IdempotencyRecord is a stored response for a completed idempotent request.
type IdempotencyRecord struct {
	RequestHash    string
	ResponseStatus int
	ResponseBody   []byte
	CreatedAt      time.Time
}

// OutboxMessage is the event written in the same transaction as the order.
type OutboxMessage struct {
	ID            uuid.UUID
	AggregateType string
	AggregateID   uuid.UUID
	EventType     string
	RoutingKey    string
	Payload       []byte
	Headers       map[string]string
	CreatedAt     time.Time
}

// CreateOrderParams bundles everything persisted atomically by CreateOrder.
type CreateOrderParams struct {
	Order          *Order
	IdempotencyKey string
	RequestHash    string
	ResponseStatus int
	ResponseBody   []byte
	Outbox         OutboxMessage
}

// Cursor is a keyset pagination position (created_at DESC, id DESC).
type Cursor struct {
	CreatedAt time.Time
	ID        uuid.UUID
}
