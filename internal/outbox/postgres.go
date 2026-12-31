package outbox

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PostgresStore implements Store on PostgreSQL.
type PostgresStore struct {
	pool *pgxpool.Pool
}

// NewPostgresStore builds the store over a pgx pool.
func NewPostgresStore(pool *pgxpool.Pool) *PostgresStore {
	return &PostgresStore{pool: pool}
}

// Claim atomically leases due unpublished events. FOR UPDATE SKIP LOCKED lets
// several relay instances run concurrently without handing out the same row;
// the lease makes a crashed relay's rows visible again after the lease expires.
func (s *PostgresStore) Claim(ctx context.Context, batchSize int, now time.Time, lease time.Duration) ([]Event, error) {
	rows, err := s.pool.Query(ctx, `
		WITH due AS (
			SELECT id
			FROM outbox_events
			WHERE published_at IS NULL
			  AND next_attempt_at <= $1
			ORDER BY created_at, id
			LIMIT $2
			FOR UPDATE SKIP LOCKED
		)
		UPDATE outbox_events o
		SET attempts = o.attempts + 1,
		    next_attempt_at = $3
		FROM due
		WHERE o.id = due.id
		RETURNING o.id, o.aggregate_type, o.aggregate_id, o.event_type, o.routing_key,
		          o.payload, o.headers, o.created_at, o.attempts`,
		now.UTC(), batchSize, now.UTC().Add(lease))
	if err != nil {
		return nil, fmt.Errorf("claim outbox events: %w", err)
	}
	defer rows.Close()

	var events []Event
	for rows.Next() {
		var ev Event
		var payload, headers []byte
		if err := rows.Scan(&ev.ID, &ev.AggregateType, &ev.AggregateID, &ev.EventType, &ev.RoutingKey,
			&payload, &headers, &ev.CreatedAt, &ev.Attempts); err != nil {
			return nil, fmt.Errorf("scan outbox event: %w", err)
		}
		ev.Payload = payload
		ev.Headers = map[string]string{}
		if len(headers) > 0 {
			if err := json.Unmarshal(headers, &ev.Headers); err != nil {
				return nil, fmt.Errorf("decode outbox headers for %s: %w", ev.ID, err)
			}
		}
		events = append(events, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate outbox events: %w", err)
	}
	return events, nil
}

// MarkPublished stamps the publication time.
func (s *PostgresStore) MarkPublished(ctx context.Context, id uuid.UUID, now time.Time) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE outbox_events SET published_at = $2, last_error = NULL WHERE id = $1 AND published_at IS NULL`,
		id, now.UTC())
	if err != nil {
		return fmt.Errorf("mark outbox event published: %w", err)
	}
	return nil
}

// MarkFailed stores a truncated error and the next attempt time.
func (s *PostgresStore) MarkFailed(ctx context.Context, id uuid.UUID, errMsg string, nextAttemptAt time.Time) error {
	if len(errMsg) > 500 {
		errMsg = errMsg[:500]
	}
	_, err := s.pool.Exec(ctx,
		`UPDATE outbox_events SET last_error = $2, next_attempt_at = $3 WHERE id = $1 AND published_at IS NULL`,
		id, errMsg, nextAttemptAt.UTC())
	if err != nil {
		return fmt.Errorf("mark outbox event failed: %w", err)
	}
	return nil
}
