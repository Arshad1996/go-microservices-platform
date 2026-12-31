# ADR-0003: Transactional outbox with a polling relay

- **Status:** Accepted
- **Date:** 2026-12-31

## Context

Creating an order must eventually produce an `order.created` event for other
services, but RabbitMQ is not part of the PostgreSQL transaction. Publishing
inline after commit can lose events (crash between commit and publish);
publishing inside the request also couples order availability to broker
availability. Publishing before commit can announce orders that later roll
back.

## Decision

Write events to an `outbox_events` table **in the same transaction** as the
order, and publish them from a separate `cmd/relay` process:

- **Claim:** one SQL statement selects due rows
  (`published_at IS NULL AND next_attempt_at <= now`, ordered by
  `created_at, id`) with `FOR UPDATE SKIP LOCKED`, increments `attempts` and
  sets `next_attempt_at = now + lease`. Concurrent relays skip each other's
  rows; a crashed relay's rows reappear after the lease expires.
- **Publish:** `amqp091-go` with publisher confirms, persistent delivery and
  the event ID as the AMQP `message_id`. Stored headers (including
  `traceparent`) are forwarded.
- **Mark:** `MarkPublished` stamps `published_at` and clears `last_error`;
  `MarkFailed` stores a truncated error and schedules
  `now + jitter(min(base * 2^(attempts-1), max))` with 50–100% jitter
  (defaults: base 2s, cap 5m).
- **Never drop:** after `OUTBOX_MAX_ATTEMPTS` the row is still retried at the
  capped backoff and failures are logged at error level.
- **Delivery semantics:** at-least-once. A crash between broker confirm and
  `MarkPublished` republishes the event; consumers deduplicate by event ID.

The relay trades latency for simplicity: default polling is every second, and
it loops immediately when a batch was full.

## Consequences

Positive:

- No lost events: either the order and its event both commit or neither does.
- Order creation succeeds while RabbitMQ is down; the relay catches up later.
- Multiple relay instances are safe without coordination.
- The event payload is a versioned envelope (`id`, `type`,
  `schema_version`, `occurred_at`, `data`) and can evolve with consumers.

Negative / accepted trade-offs:

- Delivery latency is bounded below by the poll interval and by backoff on
  failure.
- The outbox table grows with unpublished and published history; a real
  deployment needs a retention job that deletes rows published more than N days
  ago. Not implemented here.
- Consumers must be idempotent (deduplicate by event ID); the platform does not
  provide a consumer in this scope.
- Claim ordering is by `created_at, id` within a batch, not a strict global
  order across batches or relays.

## Alternatives considered

- **Publish directly from the request handler after commit.** Rejected:
  loses events on crash and makes the API depend on RabbitMQ.
- **Change data capture (Debezium, logical replication).** Powerful, but adds a
  connector platform and operational complexity far beyond the project scope.
- **`LISTEN/NOTIFY` to wake the relay instead of polling.** Would reduce
  latency, but polling every second is simpler, bounded and adequate at this
  size; can be added as an optimisation later.
- **Job queue table with per-event workers.** Similar to the outbox, but loses
  the guarantee that the event is committed atomically with the domain change.
