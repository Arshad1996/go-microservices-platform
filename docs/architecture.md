# Architecture

This document describes what the system is made of, how a request travels
through it, and how it behaves when dependencies fail. Decisions with real
trade-offs are recorded as ADRs in [docs/adr/](adr/).

## 1. System shape

Two deployable binaries share one codebase and one PostgreSQL database:

| Binary | Responsibility | Talks to |
| --- | --- | --- |
| `cmd/api` | HTTP gateway middleware, identity, users, orders, health, metrics. | PostgreSQL, Redis, OTLP collector (optional). |
| `cmd/relay` | Claims due rows from `outbox_events` and publishes them to RabbitMQ with publisher confirms. | PostgreSQL, RabbitMQ, OTLP collector (optional). |

Inside `cmd/api` the code is split into bounded contexts under `internal/`
(`identity`, `orders`) plus a shared `internal/platform` layer that has no
domain knowledge. Each context exposes explicit interfaces: another context can
only depend on a published port, never on someone else's tables. In this
milestone `orders` depends on `identity` only through the authenticated user ID
carried in the access token, so there is no cross-context call at all.

Why not more services? See [ADR-0001](adr/0001-modular-monolith.md). In short:
the API request path stays functional while RabbitMQ is down (the relay is the
only broker client), the outbox still gives at-least-once delivery, and every
pattern in scope is real without adding network hops that would only be
ceremony at this size.

```text
cmd/api  ---> internal/server (router + middleware)
              |-- internal/identity  (users, roles, refresh sessions)
              |-- internal/orders    (orders, items, idempotency, outbox write)
              |-- internal/platform/* (config, auth, cache, ratelimit, httpx, observability, ...)

cmd/relay --> internal/outbox     (relay loop, backoff)
              |-- internal/platform/messaging (RabbitMQ publisher)
              |-- internal/platform/database, observability, config
```

## 2. Request lifecycle in the API

Middleware is applied in this order (`internal/server/server.go`):

1. **WithLogger** — attaches the process `slog.Logger` to the request context.
2. **RequestID** — keeps a caller `X-Request-ID` if it matches
   `^[A-Za-z0-9_-]{8,64}$`, otherwise generates a UUID; echoes it on the response
   and stores it in the context for logs and error envelopes.
3. **otelgin** — server span per request with W3C context extraction; skips
   `/healthz`, `/readyz` and `/metrics` to keep telemetry noise low.
4. **Metrics** — records `app.http.server.requests` and
   `app.http.server.duration` using only method, route template and status code.
5. **SecurityHeaders** — `X-Content-Type-Options: nosniff`,
   `X-Frame-Options: DENY`, `Referrer-Policy: no-referrer`,
   `Cache-Control: no-store`.
6. **AccessLog** — one structured line per request (request ID, method, path,
   route template, status, latency, client IP, user ID when known). Bodies,
   query strings and credentials are never logged. Health endpoints log at
   debug.
7. **Recovery** — converts panics into the 500 envelope and logs the panic with
   its stack; nothing about the panic reaches the client.
8. **MaxBody** — wraps the body in `http.MaxBytesReader`; oversized bodies
   surface as `413 payload_too_large`.
9. **Timeout** — derives a per-request context deadline
   (`HTTP_REQUEST_TIMEOUT`, default 10s) that is passed to every dependency.
10. **Routing** — unknown routes return the 404 envelope, known routes with the
    wrong method return the 405 envelope.

Route groups then add their own guards:

- `/api/v1/auth/{register,login,refresh}`: per-IP rate limiter, then handler.
- Everything else under `/api/v1`: `Auth` (Bearer JWT verification) → per-user
  rate limiter → handler. `RequireRole` exists in `internal/platform/httpx` and
  is unit-tested, but no route in the current scope needs it (`admin` is a
  seeded role only).

Trusted proxies are disabled (`SetTrustedProxies(nil)`), so `ClientIP()` is the
TCP peer address. Deployments behind a reverse proxy must configure trusted
proxies explicitly before per-IP limiting is meaningful for forwarded clients.

### Error envelopes

Handlers return `*apperr.Error` values through `httpx.WriteError`. The envelope
is `{"error":{"code","message","details"?,"request_id"?}}`. Known errors carry
their status, stable code and a message that is safe to display; unknown
errors become `500 internal_error` and the cause is only logged (the full
cause is on the `apperr.Error`, which is not serialised). Validation errors
collect every field problem at once in `details`.

### Operational endpoints

- `GET /healthz` — always `200 {"status":"ok"}`; never touches dependencies.
- `GET /readyz` — runs each check concurrently with a 2s deadline and returns
  `200` only when all pass, otherwise `503` with `{"status":"not_ready","checks":{...}}`.
  The API checks PostgreSQL (`pool.Ping`) and Redis (`PING`).
- `GET /metrics` — Prometheus text format (Go and process collectors plus the
  OTel instruments).

## 3. Identity and token lifecycle

**Passwords.** bcrypt with cost `BCRYPT_COST` (default 12; must be >= 10 in
production). Passwords must be 8–72 bytes (the bcrypt input limit). Unknown
emails still trigger a bcrypt comparison against a fixed dummy hash so login
timing does not reveal whether an account exists; the error is always
`401 invalid_credentials`.

**Access token.** HS256 JWT signed with `JWT_SECRET`, lifetime
`ACCESS_TOKEN_TTL` (default 15m). Claims: `sub` (user ID), `roles`, `iss`,
`aud`, `iat`, `exp`, `jti`. Verification enforces signature, issuer, audience,
expiry and the presence of `sub` and `jti`. Verification is stateless: an
access token stays valid until `exp` even after logout.

**Refresh token.** 32 random bytes from `crypto/rand`, encoded base64url. Only
its SHA-256 hex digest is stored (`refresh_sessions.token_hash`), so a leaked
database snapshot does not yield usable refresh tokens.

**Login** creates a session and a new `family_id`. **Refresh** looks the token
up by hash:

- unknown token → `401 unauthorized`;
- token whose session is already revoked → this is a replay of a rotated token:
  `RevokeFamily` revokes every session in the family and the response is
  `401 refresh_token_reused`;
- expired session → `401 unauthorized`;
- otherwise a new session row is inserted and the old row is marked revoked
  with `replaced_by`, atomically in one transaction
  (`UPDATE ... WHERE revoked_at IS NULL`). If that update loses a race with a
  concurrent refresh of the same token, the request is treated as reuse: the
  family is revoked and `refresh_token_reused` is returned.

**Logout** requires a valid access token and revokes the session matching the
supplied refresh token only if it is active and belongs to the caller. It always
returns `204`, so it is idempotent and does not reveal whether the token
existed or belonged to someone else. Revoking one session does not revoke
sibling sessions (other devices) in the same family; reuse detection does.

Details and alternatives: [ADR-0002](adr/0002-refresh-token-rotation.md).

## 4. Orders

**Pricing and validation.** All money is integer minor units. The request
supplies currency, items (SKU, name, quantity, unit price) and optionally an
idempotency key. The server normalises the currency to upper case, trims text,
rejects unknown shapes and computes `line_total_minor = quantity * unit_price_minor`
and `total_minor` itself. Limits: 1–50 items, quantity 1–1000, unit price
0–1,000,000,000,000 minor units, SKU `[A-Za-z0-9._-]{1,64}`, name 1–200
characters. There is no product catalogue: prices come from the request and are
trusted only as input to server-side arithmetic, which is sufficient for a
synthetic demo and is called out as an extension point for a real catalogue.

**Idempotent creation.** The key comes from the `Idempotency-Key` header, the
`idempotency_key` body field, or both (they must match, otherwise 422). Keys
are 1–128 characters of `[A-Za-z0-9_.:-]` and are scoped to
`(user_id, 'create_order', key)`.

1. The normalised request is hashed (`hashCreateRequest`).
2. Fast path: if a record exists, a matching hash returns the stored order with
   `replayed = true`; a different hash returns `409 idempotency_conflict`.
3. Otherwise one transaction inserts the order, its items, the idempotency
   record (request hash, status 201 and the serialised order) and the outbox
   row. The idempotency insert happens first so a concurrent duplicate fails
   with `ErrIdempotencyExists` and the whole transaction — order, items, outbox
   — rolls back.
4. On `ErrIdempotencyExists` the losing request re-reads the stored record: it
   replays on a matching hash or returns `409`.

A replay returns `201` with header `Idempotent-Replayed: true`. Requests
without a key are never deduplicated.

**Reads and cache.** `GET /orders/{id}` checks Redis key
`order:{userID}:{orderID}` before the database and fills it after a miss. The
key includes the owner ID, so a cached order can never be served to another
user; the database query is owner-scoped as well and returns `404` for both
missing and foreign orders. Creation also primes the cache. Orders are
immutable in this scope, so entries simply expire after `CACHE_TTL` (default
60s).

**Listing.** `GET /orders?limit=&cursor=` uses keyset pagination ordered by
`created_at DESC, id DESC`. The cursor is base64url-encoded JSON with the last
row's `created_at` and `id`; the query returns `limit + 1` rows to compute
`has_more` and `next_cursor`. `limit` defaults to 20 and must be 1–100. Items
are loaded for all rows in the page. A malformed cursor is a 422.

## 5. Transactional outbox and relay

**Write side.** `orders.PostgresRepository.CreateOrder` runs order, items,
idempotency record and outbox row in a single transaction. The outbox payload
is the event envelope:

```json
{
  "id": "event uuid",
  "type": "order.created",
  "schema_version": 1,
  "occurred_at": "RFC 3339 timestamp",
  "data": { "...the order as returned by the API..." }
}
```

The outbox row also stores the routing key (`order.created`), the aggregate
type and ID (`order`, order ID) and headers — including the W3C
`traceparent` extracted from the request context — so the relay can continue
the original trace.

**Relay loop** (`internal/outbox`):

1. `Claim` selects up to `OUTBOX_BATCH_SIZE` rows where `published_at IS NULL`
   and `next_attempt_at <= now`, ordered by `created_at, id`, with
   `FOR UPDATE SKIP LOCKED`. It increments `attempts` and pushes
   `next_attempt_at` forward by the lease (`OUTBOX_LEASE`), all in one
   statement. Concurrent relays therefore skip each other's rows, and rows
   claimed by a crashed relay become claimable again after the lease expires.
2. Each claimed row is published to the durable topic exchange with publisher
   confirms enabled (`Confirm(false)`); a missing or negative confirm is a
   failure. The broker `message_id` is the event ID, delivery mode is
   persistent, and headers carry `x-event-id`, `x-event-type`,
   `x-event-schema-version`, `x-content-type` and the stored trace headers.
3. Success → `MarkPublished` sets `published_at` and clears `last_error`.
   Failure → `MarkFailed` stores the (truncated) error and sets
   `next_attempt_at = now + jitter(backoff(attempts))`, where backoff is
   `min(BaseBackoff * 2^(attempts-1), MaxBackoff)` with jitter between 50% and
   100%. Failures do not stop the rest of the batch.
4. An empty or partial batch waits `OUTBOX_POLL_INTERVAL`; a full batch is
   followed immediately by another claim.

Accuracy over convenience: delivery is **at-least-once**. A crash after the
broker confirmed but before `MarkPublished` commits results in the same event
being published again after the lease expires; the relay logs that case.
Consumers must deduplicate on the event ID. Events are never dropped: after
`OUTBOX_MAX_ATTEMPTS` the row keeps being retried with the capped backoff and
each failure is logged at error level.

Details and alternatives: [ADR-0003](adr/0003-transactional-outbox.md).

## 6. Redis: cache and rate limiting

Both use cases share one Redis client and are deliberately independent of
correctness:

- **Cache** (`internal/platform/cache`): JSON values with a fixed TTL
  (`CACHE_TTL`, default 60s). Keys: `user:me:{userID}` and
  `order:{userID}:{orderID}`. Redis errors or corrupt values are logged at
  warn and treated as misses, so PostgreSQL stays the source of truth. Keys
  contain no secrets and no email addresses.
- **Rate limiter** (`internal/platform/ratelimit`): fixed window via one Lua
  script that `INCR`s the key and sets `PEXPIRE` when the counter is first
  created, returning the count and remaining TTL atomically. Prefixes:
  `ratelimit:auth:ip:{ip}` and `ratelimit:api:user:{userID}`. Keyed 429s set
  `Retry-After` (ceiling of the remaining window in seconds) and
  `X-RateLimit-Remaining: 0`. If Redis is unavailable the limiter **fails
  open** and logs a warning: availability of the API is preferred over strict
  limiting when the limiter dependency is down.

The API still starts when Redis is unreachable; `/readyz` reports Redis as
unavailable. See [ADR-0004](adr/0004-redis-cache-and-rate-limit.md) for the TTL
justification.

## 7. Data model

One migration, `migrations/00001_init.sql`, applied by goose from an embedded
filesystem (`migrations/embed.go`) when `AUTO_MIGRATE=true`:

| Table | Purpose | Keys and constraints |
| --- | --- | --- |
| `roles` | Seeded `admin`, `user`. | `name` unique. |
| `users` | Accounts. | unique index on `lower(email)`. |
| `user_roles` | User ↔ role. | composite PK, FK cascade on user delete. |
| `refresh_sessions` | One row per refresh token; only the SHA-256 hash is stored. | `token_hash` unique; indexes on `user_id`, `family_id`; `revoked_at`, `replaced_by` for rotation. |
| `orders` | Order header. | `status` check (`pending`, `confirmed`, `cancelled`), `total_minor >= 0`, index `(user_id, created_at DESC, id DESC)`. |
| `order_items` | Order lines. | FK to order (cascade), `line_no`, quantity and amount checks. |
| `idempotency_records` | Stored response per key. | PK `(user_id, operation, idempotency_key)`, body as `jsonb`. |
| `outbox_events` | Pending and published events. | Partial index on `(next_attempt_at, created_at) WHERE published_at IS NULL`. |

The relay never runs migrations (`AUTO_MIGRATE=false` in Compose); the API is
the single migrator for the local stack.

## 8. Observability

- **Logs:** `log/slog` JSON on stdout, level from `LOG_LEVEL`. One access line
  per request with `request_id`, `method`, `path`, `route`, `status`,
  `latency_ms`, `client_ip` and `user_id` when authenticated. No bodies, query
  strings, tokens or passwords are logged.
- **Traces:** OTLP/HTTP export only when `OTEL_EXPORTER_OTLP_ENDPOINT` is set;
  otherwise a no-op tracer provider is installed so nothing blocks or retries
  in the background. The W3C propagator is always installed so `traceparent`
  flows from the API into the outbox row and then to RabbitMQ. The relay starts
  an `outbox.publish` producer span from the stored context and attaches
  `messaging.message.id`, destination, event type and attempt.
- **Metrics:** OTel instruments exported through the Prometheus exporter:
  `app_http_server_requests` (counter; method, route, status),
  `app_http_server_duration` (histogram; seconds), `app_orders_created`
  (counter), plus Go runtime and process collectors.

## 9. Failure behaviour summary

| Failure | Effect |
| --- | --- |
| PostgreSQL down | API: `/readyz` 503; requests that need the database return a 500 envelope (or 504 if the deadline expires). Relay: logs iteration errors and retries on the next poll. |
| Redis down | API starts and stays ready=false; cache acts as miss; rate limiter fails open; profile and order reads fall through to PostgreSQL. |
| RabbitMQ down | API unaffected; orders and outbox rows commit normally. Relay retries with backoff and never drops events. |
| Relay crashes mid-batch | Leased rows become claimable after `OUTBOX_LEASE`; already-confirmed events may be published twice (at-least-once). |
| API crashes | In-flight requests fail; clients retry. With an idempotency key, a retry after a committed-but-unacknowledged create replays the original order. |
| OTLP collector unreachable | Traces are dropped by the exporter; requests are unaffected. |

## 10. Path to more services

The seams that make later extraction mechanical:

1. `internal/orders` and `internal/identity` already talk through repository
   and service ports; moving one behind an RPC or HTTP client means
   implementing the same port.
2. The outbox is transport-neutral: a new consumer only needs to bind a queue
   to `platform.events` with routing key `order.created` and deduplicate on the
   event ID.
3. Middleware in `internal/platform/httpx` and `internal/server` can move into
   a standalone gateway (see [ADR-0005](adr/0005-in-process-gateway.md)).
4. `cmd/relay` scales horizontally as-is (multiple relays are safe), and would
   become its own deployment before the API would need splitting.

## 11. Retention, backup and recovery

- **Retention today:** application rows, refresh sessions (including revoked and
  expired ones), idempotency records and outbox rows (including published ones)
  are kept until the PostgreSQL volume is deleted. There is no pruning job; the
  README table "Data retention, backup and recovery" lists what each store
  keeps and what a real deployment would need to add.
- **Durability boundary:** PostgreSQL is the source of truth. Redis holds only
  TTL-bound cache values and rate-limit counters, and RabbitMQ carries only
  events that are still recorded in `outbox_events` until marked published.
- **Backup:** manual `pg_dump` from the Compose PostgreSQL container; nothing
  is scheduled and no restore procedure is tested.
- **Recovery:** restart the processes. The API re-runs the embedded migrations
  (already-applied versions are skipped); the relay re-claims unpublished
  outbox rows once their lease has expired. Consumers must tolerate duplicate
  deliveries (at-least-once), which is why the event ID is the deduplication
  key.
