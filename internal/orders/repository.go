package orders

import (
	"context"

	"github.com/google/uuid"
)

// Repository is the persistence port for the orders context.
type Repository interface {
	// CreateOrder persists the order, its items, the outbox event and, when
	// IdempotencyKey is set, the idempotency record in a single transaction.
	// It returns ErrIdempotencyExists when the idempotency record already
	// exists (nothing is persisted in that case).
	CreateOrder(ctx context.Context, p CreateOrderParams) error
	// FindOrder loads an order and its items for the given owner. Returns
	// ErrNotFound when the order does not exist or belongs to another user.
	FindOrder(ctx context.Context, userID, orderID uuid.UUID) (*Order, error)
	// ListOrders returns up to limit orders for the owner, newest first,
	// strictly after cursor when non-nil. Items are populated.
	ListOrders(ctx context.Context, userID uuid.UUID, limit int, cursor *Cursor) ([]*Order, error)
	// FindIdempotency loads a stored idempotent response. Returns ErrNotFound
	// when no record exists.
	FindIdempotency(ctx context.Context, userID uuid.UUID, operation, key string) (*IdempotencyRecord, error)
}
