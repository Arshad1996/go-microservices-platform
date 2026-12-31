// Package outbox implements the transactional outbox: domain transactions
// write events to the outbox table, and the relay publishes them to RabbitMQ
// at-least-once. A crash after publish but before MarkPublished results in a
// duplicate delivery; consumers must deduplicate by event ID.
package outbox

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// Event is one claimed outbox row ready for publication.
type Event struct {
	ID            uuid.UUID
	AggregateType string
	AggregateID   uuid.UUID
	EventType     string
	RoutingKey    string
	Payload       []byte
	Headers       map[string]string
	CreatedAt     time.Time
	Attempts      int
}

// Store is the persistence port used by the relay.
type Store interface {
	// Claim selects up to batchSize due events, leases them until now+lease so
	// other relays skip them, increments attempts and returns the claimed rows.
	Claim(ctx context.Context, batchSize int, now time.Time, lease time.Duration) ([]Event, error)
	// MarkPublished records successful publication.
	MarkPublished(ctx context.Context, id uuid.UUID, now time.Time) error
	// MarkFailed records a failure and schedules the next attempt.
	MarkFailed(ctx context.Context, id uuid.UUID, errMsg string, nextAttemptAt time.Time) error
}

// Publisher is the transport port. Implementations must be idempotency-friendly
// in the sense that publishing the same event twice is allowed by design.
type Publisher interface {
	Publish(ctx context.Context, event Event) error
}
