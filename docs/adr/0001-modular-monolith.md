# ADR-0001: Modular monolith with a separate outbox relay

- **Status:** Accepted
- **Date:** 2026-12-31

## Context

The project brief asks for a "microservices platform" with an API gateway,
identity and orders bounded contexts, a transactional outbox to RabbitMQ,
PostgreSQL, Redis and full observability. It is a portfolio piece built and
reviewed by one developer and run locally with Docker Compose.

Splitting identity, orders, gateway and notifications into four network
services would add: multiple repositories or a monorepo with shared protobufs,
service discovery, inter-service auth, distributed tracing across process
boundaries, a local orchestrator heavier than Compose, and a much larger
surface for partial failure — without adding a single new behaviour that the
brief asks for.

## Decision

Build a **modular monolith with two binaries**:

- `cmd/api` contains the gateway middleware, identity and orders contexts in
  one process, with strict package boundaries (`internal/identity`,
  `internal/orders`, shared `internal/platform`). Contexts depend on each
  other's explicit interfaces, not on tables.
- `cmd/relay` is a separate binary that only reads the outbox and publishes to
  RabbitMQ.

The relay is the one split made now, for two concrete reasons: it keeps the
API request path completely independent of broker availability, and it gives
the outbox pattern its real operational shape (a process that can be scaled out
or restarted on its own).

## Consequences

Positive:

- One `go test ./...` covers nearly everything; the router test exercises the
  real middleware chain end to end.
- A single PostgreSQL transaction can cover order, items, idempotency record
  and outbox event without distributed-transaction machinery.
- Two images to build and run, one database, three backing services.
- Extraction seams are explicit if scale ever justifies more services (see
  architecture doc, section 10).

Negative / accepted trade-offs:

- The contexts share one database and one deployment unit; a bug that takes
  down the API process takes down both contexts.
- There is no independent scaling or deployment per context.
- Package boundaries are enforced by convention and code review, not by the
  compiler across modules.

## Alternatives considered

- **Microservices per context (gateway, identity, orders, notifications).**
  Rejected for this scope: significantly more infrastructure and failure modes
  for no additional demonstrated behaviour; it would also make a single local
  demo slower to start and harder to review.
- **Single binary including the relay as a goroutine.** Rejected: the API would
  then depend on RabbitMQ for broker connectivity, and a single relay loop per
  API replica would complicate lease behaviour when the API is scaled.
- **Shared database with the relay embedded but only behind a feature flag.**
  More configuration switches for no gain; a second binary is simpler.
