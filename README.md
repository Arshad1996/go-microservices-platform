# go-microservices-platform

[![CI](https://github.com/Arshad1996/go-microservices-platform/actions/workflows/ci.yml/badge.svg)](https://github.com/Arshad1996/go-microservices-platform/actions/workflows/ci.yml)

A small, complete commerce-style backend written in Go that demonstrates the
patterns behind a microservices platform **without pretending to be one**:
an in-process API gateway with a strict middleware chain, an identity context
with rotating refresh tokens, an orders context with server-side pricing,
idempotent creation and cursor pagination, a transactional outbox published to
RabbitMQ by a separate relay binary, Redis-backed caching and rate limiting,
OpenTelemetry traces and Prometheus metrics, versioned SQL migrations and a
one-command local stack.

It is deliberately a **modular monolith with two deployables** — the
`api` and the `relay` — because that is the smallest architecture in which
every pattern in scope is real, testable and observable. Splitting it into more
network services would add operational cost without adding behaviour at this
size; the seams for doing so later are documented in
[docs/adr/0001-modular-monolith.md](docs/adr/0001-modular-monolith.md).

> Portfolio / reference project. It is not a product, has no real customers,
> and the repository contains only synthetic demo data. See
> [Limitations](#limitations--not-included) for an honest scope list.

## Contents

- [Features](#features)
- [Architecture at a glance](#architecture-at-a-glance)
- [Tech stack and pinned versions](#tech-stack-and-pinned-versions)
- [Repository layout](#repository-layout)
- [Prerequisites](#prerequisites)
- [Quick start with Docker Compose](#quick-start-with-docker-compose)
- [Running without the Compose stack](#running-without-the-compose-stack)
- [Demo walkthrough](#demo-walkthrough)
- [Seed data](#seed-data)
- [Data retention, backup and recovery](#data-retention-backup-and-recovery)
- [Maintenance and dependency updates](#maintenance-and-dependency-updates)
- [Tests and verification](#tests-and-verification)
- [Configuration reference](#configuration-reference)
- [API overview](#api-overview)
- [Documentation index](#documentation-index)
- [Limitations / not included](#limitations--not-included)
- [License](#license)

## Features

| Area | What is implemented |
| --- | --- |
| API gateway | One middleware chain: request IDs, structured access logs, panic recovery, JSON error envelopes, security headers, request body limit, per-request timeout, OTel tracing, Prometheus RED metrics, health and readiness endpoints. |
| Identity | Register, login, refresh, logout, profile. Access token is a short-lived HS256 JWT; refresh token is an opaque 32-byte value stored only as a SHA-256 hash, rotated on every use. Replaying a rotated token revokes the whole token family. Generic login errors and a dummy bcrypt comparison for unknown emails keep timing and messaging uniform. |
| Users / orders | Orders priced and validated server-side from integer minor units; idempotent creation via `Idempotency-Key` header or `idempotency_key` body field with stored-response replay and conflict detection; owner-scoped reads; keyset cursor pagination; read-through Redis cache with TTL. |
| Messaging | Transactional outbox: the `order.created` event is written in the same PostgreSQL transaction as the order. A separate `relay` process claims rows with `FOR UPDATE SKIP LOCKED` plus a lease, publishes to a RabbitMQ topic exchange with publisher confirms, and applies capped exponential backoff with jitter on failure. |
| Rate limiting | Redis fixed-window Lua limiter. Auth routes are limited per client IP, protected routes per authenticated user; `429` responses include `Retry-After`. The limiter fails open with a warning log if Redis is down. |
| Observability | JSON structured logs with request IDs, OTLP/HTTP traces with W3C context propagation into outbox headers (traceparent is forwarded to RabbitMQ), Prometheus metrics at `/metrics` with low-cardinality labels. |
| Operations | Fail-fast config validation, versioned embedded migrations (goose), graceful shutdown on SIGINT/SIGTERM for both binaries, non-root Docker image, Compose healthchecks, optional collector profile for traces. |
| Quality | 63 unit and router-level tests (including migration content checks), env-gated PostgreSQL, migration and RabbitMQ integration tests, GitHub Actions CI (format, vet, race-enabled unit tests, build, govulncheck, integration job), weekly Dependabot update PRs. |

## Architecture at a glance

```text
                     +--------------------------------------------+
  HTTP clients ----> | api (cmd/api)                              |
                     |                                            |
                     |  middleware: logger > request ID > tracing |
                     |  > metrics > security headers > access log |
                     |  > recovery > max body > timeout           |
                     |                                            |
                     |  /healthz /readyz /metrics                 |
                     |  /api/v1/auth/*   (identity)               |
                     |  /api/v1/users/me (identity + cache)       |
                     |  /api/v1/orders*  (orders + cache)         |
                     +-----------+------------------+-------------+
                                 |                  |
                    one SQL tx   v                  v  cache / rate limits
                     +------------------+    +------------------+
                     |   PostgreSQL     |    |      Redis       |
                     | users, sessions, |    | rate limit keys  |
                     | orders, items,   |    | profile / order  |
                     | idempotency,     |    | cache (TTL)      |
                     | outbox_events    |    +------------------+
                     +--------+---------+
                              |  claim due rows (SKIP LOCKED + lease)
                     +--------v---------+     publish + confirms     +------------------+
                     | relay (cmd/relay)| -------------------------> | RabbitMQ topic   |
                     |                  |   order.created (persist.) | platform.events  |
                     +------------------+                            +------------------+
```

Two processes, three backing services, one database. The API never talks to
RabbitMQ: if the broker is down, orders are still created and events wait in
the outbox until the relay can deliver them. Full detail, data flows and the
reasoning behind each choice are in [docs/architecture.md](docs/architecture.md).

## Tech stack and pinned versions

Versions are the ones recorded in `go.mod` at implementation time (2026-12-31)
on Go 1.26.12. Dependabot opens weekly update pull requests for Go modules,
GitHub Actions, the Dockerfile and Compose images (see
[Maintenance and dependency updates](#maintenance-and-dependency-updates)); every
update is re-verified with the commands in [Tests and verification](#tests-and-verification)
before merging.

| Component | Version | Notes |
| --- | --- | --- |
| Go | 1.26.12 | `go.mod` pins the toolchain version. |
| Gin | v1.13.0 | HTTP router and middleware. |
| pgx | v5.14.1 | PostgreSQL driver and pool. |
| goose | v3.30.2 | Embedded SQL migrations via `migrations/embed.go`. |
| golang-jwt/jwt | v5.4.0 | HS256 access tokens. |
| x/crypto | v0.62.0 | bcrypt password hashing (cost 12 by default). |
| go-redis | v9.24.1 | Cache and rate limiting client. |
| amqp091-go | v1.17.0 | RabbitMQ publisher with confirms. |
| OpenTelemetry Go | v1.48.0 (SDK/API), otelgin v0.73.0, Prometheus exporter v0.70.0 | Traces and metrics. |
| Prometheus client_golang | v1.25.0 | Scrape endpoint. |
| google/uuid | v1.6.0 | IDs. |
| miniredis | v2.41.0 | Test-only in-process Redis for unit tests. |

Container images used by Compose and CI (tags are pinned to stable release
lines, not floating `latest`): `golang:1.26.12-alpine` (build stage),
`alpine:3.22` (runtime), `postgres:17-alpine`, `redis:7-alpine`,
`rabbitmq:4-management-alpine`, and `otel/opentelemetry-collector-contrib:0.140.0`
(optional tracing profile).

## Repository layout

```text
cmd/api/                  API binary: config, database, Redis, telemetry, router, graceful shutdown
cmd/relay/                Outbox relay binary: claims outbox rows and publishes to RabbitMQ
internal/server/          Router composition, middleware chain, route table, Run()
internal/identity/        Users, roles, sessions: model, repository port, PostgreSQL adapter, service, HTTP handler
internal/orders/          Orders: model, repository port, PostgreSQL adapter (tx + outbox), service, HTTP handler
internal/outbox/          Outbox relay loop, backoff, PostgreSQL store
internal/platform/        Shared plumbing with no domain knowledge:
  apperr/                   typed application errors -> safe HTTP envelopes
  auth/                     JWT issue/verify, bcrypt hashing, refresh token generation and hashing
  cache/                    Redis JSON cache with TTL
  config/                   environment loading and validation
  database/                 pgx pool, transaction helper, migration runner
  httpx/                    error envelope, context helpers, middleware, health, metrics
  logging/                  slog JSON logger
  messaging/                RabbitMQ publisher with confirms
  observability/            OTel setup, Prometheus handler, trace context helpers
  ratelimit/                Redis fixed-window limiter
internal/testutil/        In-memory repository fakes for router tests (test-only imports)
migrations/               Embedded goose SQL migrations (00001_init.sql), embed unit test and migration integration test
api/openapi.yaml          OpenAPI 3.0.3 contract for every endpoint
docs/                     Architecture notes and ADRs
deploy/otel-collector.yaml  Minimal collector config for the optional tracing profile
scripts/                  PowerShell demo and seed scripts
.github/workflows/ci.yml  CI: format, vet, unit tests with -race, build, govulncheck, integration job
.github/dependabot.yml    Weekly update PRs for Go modules, Actions, Dockerfile and Compose images
Dockerfile                Multi-stage, non-root runtime image with both binaries
docker-compose.yml        postgres, redis, rabbitmq, api, relay, optional otel-collector
```

## Prerequisites

- **Go 1.26.12** for running tests or the binaries directly.
- **Docker Desktop** (or Docker Engine + Compose v2) for the full local stack.
  Docker is only needed for the Compose stack and the integration tests; unit
  tests need nothing but Go.
- **PowerShell** on Windows 11 (Windows PowerShell 5.1 or PowerShell 7).
  The commands below use PowerShell syntax only.
- Optional: an OTLP/HTTP collector (Compose includes one under the `tracing`
  profile) or the RabbitMQ management UI for inspecting the exchange.

## Quick start with Docker Compose

Run these from the repository root in PowerShell:

```powershell
# 1. Clone the repository and enter it
git clone https://github.com/Arshad1996/go-microservices-platform.git
Set-Location go-microservices-platform

# 2. Local demo configuration (placeholder secrets only)
Copy-Item .env.example .env

# 3. Download Go modules (needed to test or build outside Docker)
go mod download

# 4. Build and start postgres, redis, rabbitmq, api and relay
#    The api applies the embedded migrations on start (AUTO_MIGRATE=true);
#    there is no separate migrate step.
docker compose up --build -d

# 5. Watch until api and relay are running and the stack is healthy
docker compose ps

# 6. Readiness (runs PostgreSQL + Redis checks)
Invoke-RestMethod http://localhost:8080/readyz

# 7. Seed synthetic demo data, then run the end-to-end demo script
./scripts/seed.ps1
./scripts/demo.ps1

# 8. Run the unit/router tests and build from source
go test -count=1 ./...
go build ./...
```

If PowerShell blocks local scripts, run
`powershell -ExecutionPolicy Bypass -File .\scripts\demo.ps1` instead.

Useful endpoints once the stack is up:

| URL | What |
| --- | --- |
| `http://localhost:8080/healthz` | Liveness (never touches dependencies) |
| `http://localhost:8080/readyz` | Readiness (PostgreSQL and Redis) |
| `http://localhost:8080/metrics` | Prometheus metrics |
| `http://localhost:15672` | RabbitMQ management UI (credentials from `.env`, default `platform` / `change-me-local-rabbitmq-password`) |

To enable trace export, start the optional collector and point the apps at it:

```powershell
$env:OTEL_EXPORTER_OTLP_ENDPOINT = "http://otel-collector:4318"
docker compose --profile tracing up --build -d
docker compose logs -f otel-collector   # spans printed by the debug exporter
```

Stop the stack with `docker compose down` (add `-v` to delete the PostgreSQL
volume and start from an empty database).

The `.env` file created above contains only local demo placeholders. Every
credential can be overridden by editing `.env`; never reuse these values
anywhere real. The API refuses to start in `APP_ENV=production` with the
example JWT placeholder or a bcrypt cost below 10.

## Running without the Compose stack

The API and relay are ordinary Go binaries. They need a reachable PostgreSQL
(17+), Redis (7+) and — for the relay only — RabbitMQ. If Docker is available
you can still use Compose just for the backing services:

```powershell
docker compose up -d postgres redis rabbitmq

# Terminal 1: API (applies embedded migrations on start when AUTO_MIGRATE=true)
$env:DATABASE_URL = "postgres://platform:change-me-local-db-password@localhost:5432/platform?sslmode=disable"
$env:JWT_SECRET   = "change-me-local-only-jwt-secret-0123456789abcdef"
go run ./cmd/api

# Terminal 2: relay
$env:DATABASE_URL = "postgres://platform:change-me-local-db-password@localhost:5432/platform?sslmode=disable"
$env:JWT_SECRET   = "change-me-local-only-jwt-secret-0123456789abcdef"
$env:RABBITMQ_URL = "amqp://platform:change-me-local-rabbitmq-password@localhost:5672/"
go run ./cmd/relay
```

The API and relay read all other settings from their defaults (see
[Configuration reference](#configuration-reference)). Build standalone
binaries with `go build -o bin/api ./cmd/api` and
`go build -o bin/relay ./cmd/relay`; both accept
`-ldflags "-X main.version=1.0.0"` to stamp a version into the startup log.

Graceful shutdown: send Ctrl+C (or SIGTERM in a container). The API stops
accepting connections and drains in-flight requests within
`HTTP_SHUTDOWN_TIMEOUT` (default 15s); the relay finishes the current batch and
exits.

## Demo walkthrough

`./scripts/demo.ps1` exercises the whole public flow against a running API and
fails loudly if any step does not behave as documented:

1. `GET /healthz` — liveness.
2. `POST /api/v1/auth/register` with a throwaway synthetic user — `201`.
3. `POST /api/v1/auth/login` — `200` with access and refresh tokens.
4. `GET /api/v1/users/me` with the bearer token — `200`, profile cached in Redis.
5. `POST /api/v1/orders` with an `Idempotency-Key` — `201`, total computed by the server, `order.created` written to the outbox in the same transaction.
6. The same request again with the same key — `201`, header `Idempotent-Replayed: true`, same order ID, no duplicate order or event.
7. `GET /api/v1/orders/{id}` — read-through cache.
8. `GET /api/v1/orders?limit=10` — list with `page.has_more`.
9. `GET /api/v1/users/me` without a token — `401` error envelope.

Prefer typing the calls by hand? This is the same flow in PowerShell:

```powershell
$base = "http://localhost:8080"
$json = @{ email = "ada@example.com"; password = "DemoPassw0rd!"; display_name = "Ada" } | ConvertTo-Json
Invoke-RestMethod -Method Post -Uri "$base/api/v1/auth/register" -ContentType "application/json" -Body $json

$login = Invoke-RestMethod -Method Post -Uri "$base/api/v1/auth/login" -ContentType "application/json" -Body (@{ email = "ada@example.com"; password = "DemoPassw0rd!" } | ConvertTo-Json)
$headers = @{ Authorization = "Bearer $($login.tokens.access_token)"; "Idempotency-Key" = "demo-order-001" }

$orderBody = @{
    currency = "USD"
    items    = @(@{ sku = "sku-keyboard-01"; name = "Mechanical Keyboard"; quantity = 1; unit_price_minor = 7999 })
} | ConvertTo-Json -Depth 5

# First call creates the order; call it twice to see the idempotent replay.
$response = Invoke-WebRequest -Method Post -Uri "$base/api/v1/orders" -Headers $headers -ContentType "application/json" -Body $orderBody -UseBasicParsing
$response.Headers["Idempotent-Replayed"]
$response.Content | ConvertFrom-Json | Select-Object -ExpandProperty order
```

To watch the event flow through RabbitMQ (with `docker compose up` running):
open `http://localhost:15672`, go to **Exchanges → platform.events** and
observe that the relay has declared the durable topic exchange. The platform
does not declare any queues (no consumer is in scope); bind a queue to
`order.created` in the management UI and create an order to see the JSON
payload arrive with `x-event-id`, `x-event-type`, `x-event-schema-version`
and `traceparent` headers and the event ID as the AMQP `message_id`.

## Seed data

`./scripts/seed.ps1` creates synthetic demo data **through the public API**
(no direct database access):

- Accounts `demo1@example.com` and `demo2@example.com` with password
  `DemoPassw0rd!` (demo-only credentials, clearly synthetic). Existing
  accounts are reused.
- Two small USD/EUR orders per account with fixed idempotency keys, so running
  the script again replays the original orders instead of duplicating them.

There is no production seed and no admin account. The only rows created outside
the API are the `admin` and `user` roles inserted by the initial migration.
To reset, run `docker compose down -v` and start again.

## Data retention, backup and recovery

This is a local demonstration stack holding synthetic data only. The table
below describes what the code and Compose file actually do; there are no
automated retention or backup jobs.

| Data | Where | Retention and cleanup today | Would need for a real deployment |
| --- | --- | --- | --- |
| Users, roles, orders, order items | PostgreSQL (Compose volume `postgres_data`) | Kept until the volume is deleted. There is no user-deletion endpoint; demo accounts are synthetic. | A deletion/erasure path for user data and a documented retention period. |
| Refresh sessions (`refresh_sessions`) | PostgreSQL | Rows stay after logout, rotation and expiry; only `revoked_at` / `expires_at` change. No pruning job. | Periodic deletion of rows past `expires_at` (with a grace period for revoked rows). |
| Idempotency records | PostgreSQL | Kept indefinitely; replay depends on them. | A time-boxed retention window based on client retry behaviour. |
| Outbox events (`outbox_events`) | PostgreSQL | Published rows are never removed (no retention job). Unpublished rows are never dropped by the relay. | Delete rows where `published_at` is older than N days, once they are no longer needed for replay. |
| Redis cache and rate-limit keys | Redis (no persistence configured in Compose) | Expire by TTL (`CACHE_TTL`, rate-limit window). A Redis restart clears them. | Nothing required: the cache repopulates and counters reset. |

- **Backup:** nothing is scheduled. For a manual snapshot of the local stack run
  `docker compose exec postgres pg_dump -U platform platform > backup.sql`.
  The Compose volume survives `docker compose down` and is deleted only by
  `docker compose down -v`.
- **Recovery:** restart the stack with `docker compose up -d`. The API re-runs
  the embedded migrations (already-applied versions are skipped) and the relay
  picks up unpublished outbox rows once their lease has expired. Events that
  RabbitMQ already confirmed before a crash may be delivered again
  (at-least-once; deduplicate on the event ID). RabbitMQ queues and Redis data
  are not backed up and do not need to be: PostgreSQL holds the durable state.
- **Restore:** with the stack running,
  `Get-Content backup.sql | docker compose exec -T postgres psql -U platform -d platform`.
  This is operator guidance, not a tested procedure in this project.

## Maintenance and dependency updates

- **Dependency update PRs:** [.github/dependabot.yml](.github/dependabot.yml)
  asks Dependabot for weekly pull requests covering Go modules
  (`go.mod` / `go.sum`), GitHub Actions, the Dockerfile base image and Compose
  images. Every PR is a reviewed change, never an auto-merge; versions stay
  pinned explicitly in `go.mod`, `Dockerfile` and `docker-compose.yml`.
- **Vulnerability checks:** CI runs
  `go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...` on every push and
  pull request (tool version pinned in the workflow). Run the same command
  locally before and after changing dependencies.
- **Go toolchain:** `go.mod` pins the `go` directive (`1.26.12` at the time of
  writing), and `Dockerfile` and CI use the matching image and toolchain.
  Upgrade patch releases promptly and re-run the full check list.
- **Triage:** a finding in a third-party module is fixed by upgrading to a
  patched release; a standard-library finding is fixed by bumping the Go
  toolchain in `go.mod`, `Dockerfile` and CI together.

## Tests and verification

All test commands are run from the repository root.

| What | Command |
| --- | --- |
| Formatting check | `gofmt -l .` (must print nothing) |
| Vet, including integration build tag | `go vet ./...` and `go vet -tags=integration ./...` |
| Unit + router tests (no Docker needed) | `go test -count=1 ./...` |
| Unit + router tests with race detector | `go test -race -count=1 ./...` (needs a C toolchain, e.g. gcc; not available on Windows without one) |
| Build both binaries | `go build ./...` |
| Vulnerability check | `go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...` |
| Integration tests (PostgreSQL + RabbitMQ) | `go test -tags=integration -count=1 -p 1 ./...` with `TEST_DATABASE_URL` and `TEST_RABBITMQ_URL` set |

**What the unit tests cover** (in-memory or miniredis; no external services):
config validation and secret rules; JWT/bcrypt/refresh-token primitives; Redis
cache and rate limiter behaviour against miniredis (including fail-open);
HTTP middleware, error envelopes, health/readiness and rate-limit headers;
identity service (registration, login, rotation, reuse detection, logout) and
HTTP flow; orders service (pricing, validation, idempotent replay, race
handling, cache, pagination, cursor round-trip) and HTTP flow; outbox relay
(claim/publish/mark, retry scheduling, backoff cap, context cancellation);
publisher validation and failure handling against an unreachable broker;
migration content checks (embedded numbering, goose Up/Down markers, required
tables); and the full router end to end (health/readiness, headers, metrics, 404/405,
register → login → me → idempotent order create/replay → get → list → refresh
reuse → logout, per-IP and per-user 429s, 413 on oversized bodies).

**Integration tests** are compiled only with `-tags=integration` and skip when
their environment variables are unset, so the default `go test ./...` never
fails for lack of services:

```powershell
$env:TEST_DATABASE_URL = "postgres://platform:change-me-local-db-password@localhost:5432/platform?sslmode=disable"
$env:TEST_RABBITMQ_URL = "amqp://platform:change-me-local-rabbitmq-password@localhost:5672/"
go test -tags=integration -count=1 -p 1 ./...
```

They exercise the real PostgreSQL repository (user/session lifecycle, atomic
order + items + outbox + idempotency insert, rollback on idempotency duplicate,
keyset pagination), the outbox store (lease, retry scheduling, publish
stamping), the embedded migrations (applied twice to prove idempotency, then
the expected tables and seeded roles are verified) and the RabbitMQ publisher
(publisher confirms, message ID and headers on a bound queue). The RabbitMQ URL
must use a non-guest user, because
the guest account is restricted to loopback connections inside the broker
container.

**Verification status on the development machine (Windows 11, Go 1.26.12, 2026-12-31).**
See the report in [CHANGELOG.md](CHANGELOG.md) for exact commands and results.
In short: formatting, vet (both build tags), build, the full unit/router
suite (11 test packages) and `govulncheck` (no vulnerabilities found) passed;
the integration suite compiles and skips without Docker; `-race` was not run
because no C compiler (gcc) is installed on that machine; the Compose stack,
the scripts and the integration tests against live PostgreSQL/RabbitMQ were
**not** executed there because Docker was not installed. CI runs all of them on
`ubuntu-latest`; check the badge above or the repository's Actions tab for the
authoritative result.

## Configuration reference

Every variable is read once at startup by `internal/platform/config`, validated,
and reported together with all other problems in one error message.

| Variable | Default | Used by | Notes |
| --- | --- | --- | --- |
| `APP_ENV` | `development` | both | `development`, `test` or `production`. Production requires bcrypt cost >= 10 and a non-placeholder JWT secret. |
| `LOG_LEVEL` | `info` | both | `debug`, `info`, `warn`, `error`. |
| `HTTP_ADDR` | `:8080` | api | Listen address. |
| `HTTP_READ_TIMEOUT` / `HTTP_WRITE_TIMEOUT` / `HTTP_IDLE_TIMEOUT` | `5s` / `15s` / `60s` | api | Server timeouts. |
| `HTTP_SHUTDOWN_TIMEOUT` | `15s` | api | Graceful drain budget. |
| `HTTP_REQUEST_TIMEOUT` | `10s` | api | Per-request context deadline. |
| `HTTP_MAX_BODY_BYTES` | `1048576` | api | Body limit; larger bodies get `413 payload_too_large`. Minimum 1024. |
| `DATABASE_URL` | — (required) | both | `postgres://` or `postgresql://` URL. |
| `AUTO_MIGRATE` | `true` | api | Apply embedded migrations on start. Compose sets it to `false` for the relay. |
| `REDIS_ADDR` / `REDIS_PASSWORD` / `REDIS_DB` | `localhost:6379` / empty / `0` | api | Cache and rate limiting. The API starts even if Redis is unreachable; `/readyz` reports it. |
| `CACHE_TTL` | `60s` | api | TTL for cached profile and order reads. |
| `JWT_SECRET` | — (required) | api | At least 32 characters. HS256 signing key. |
| `JWT_ISSUER` / `JWT_AUDIENCE` | `go-microservices-platform` / `platform-api` | api | Verified on every access token. |
| `ACCESS_TOKEN_TTL` | `15m` | api | Access token lifetime. |
| `REFRESH_TOKEN_TTL` | `168h` | api | Refresh session lifetime; must exceed the access TTL. |
| `BCRYPT_COST` | `12` | api | 4–14 (>= 10 in production). |
| `RATE_LIMIT_AUTH_PER_MINUTE` | `10` | api | Per client IP, for `/api/v1/auth/{register,login,refresh}`. |
| `RATE_LIMIT_API_PER_MINUTE` | `120` | api | Per authenticated user, for all protected routes. |
| `RABBITMQ_URL` | — (required for relay) | relay | `amqp://` or `amqps://`. |
| `RABBITMQ_EXCHANGE` | `platform.events` | relay | Durable topic exchange declared by the relay. |
| `OUTBOX_POLL_INTERVAL` | `1s` | relay | Idle poll interval. |
| `OUTBOX_BATCH_SIZE` | `50` | relay | Rows claimed per poll (1–1000). |
| `OUTBOX_MAX_ATTEMPTS` | `10` | relay | After this many failures the relay logs an error on each further attempt; events are never dropped. |
| `OUTBOX_BASE_BACKOFF` / `OUTBOX_MAX_BACKOFF` | `2s` / `5m` | relay | Exponential retry base and cap, with 50–100% jitter. |
| `OUTBOX_LEASE` | `30s` | relay | How long a claimed row is hidden from other relays. |
| `OTEL_SERVICE_NAME` | `go-microservices-platform` | both | Relay appends `-relay`. |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | empty | both | OTLP/HTTP endpoint (e.g. `http://localhost:4318`). Empty disables trace export with a no-op tracer; bad endpoints log a warning and also disable export. |
| `OTEL_TRACE_SAMPLE_RATIO` | `1.0` | both | 0–1, parent-based ratio sampler. |

Compose also reads `POSTGRES_USER`, `POSTGRES_PASSWORD`, `POSTGRES_DB`,
`POSTGRES_PORT`, `REDIS_PORT`, `RABBITMQ_USER`, `RABBITMQ_PASSWORD`,
`RABBITMQ_PORT`, `RABBITMQ_MANAGEMENT_PORT` and `HTTP_PORT`; see
[.env.example](.env.example).

## API overview

The full contract — schemas, examples, headers and every error response — is in
[api/openapi.yaml](api/openapi.yaml).

| Method | Path | Auth | Success | Purpose |
| --- | --- | --- | --- | --- |
| GET | `/healthz` | none | 200 | Liveness. |
| GET | `/readyz` | none | 200 / 503 | Dependency checks (PostgreSQL, Redis). |
| GET | `/metrics` | none | 200 | Prometheus metrics. |
| POST | `/api/v1/auth/register` | none, per-IP limit | 201 `{user}` | Create an account. |
| POST | `/api/v1/auth/login` | none, per-IP limit | 200 `{user, tokens}` | Start a refresh-token family. |
| POST | `/api/v1/auth/refresh` | none, per-IP limit | 200 `{tokens}` | Rotate an opaque refresh token. |
| POST | `/api/v1/auth/logout` | bearer, per-user limit | 204 | Revoke the caller's refresh session. |
| GET | `/api/v1/users/me` | bearer, per-user limit | 200 `{user}` | Caller profile (cached). |
| POST | `/api/v1/orders` | bearer, per-user limit | 201 `{order}` | Create an order; optional `Idempotency-Key`. |
| GET | `/api/v1/orders` | bearer, per-user limit | 200 `{orders, page}` | List the caller's orders (`limit`, `cursor`). |
| GET | `/api/v1/orders/{id}` | bearer, per-user limit | 200 `{order}` | Read one of the caller's orders (cached). |

Errors always use one envelope:

```json
{
  "error": {
    "code": "validation_error",
    "message": "request validation failed",
    "details": [{ "field": "items", "issue": "must contain between 1 and 50 items" }],
    "request_id": "5f0c5a5e-2a5f-4e0e-9d1e-2f6a7b8c9d10"
  }
}
```

`code` is stable and meant for clients; `message` is safe to display;
`details` appears only for validation errors; `request_id` matches the
`X-Request-ID` response header and lets you find the request in the logs.
Unexpected failures return `500 internal_error` with no internal detail.

## Documentation index

- [docs/architecture.md](docs/architecture.md) — components, request lifecycle, data flows, data model, consistency and failure behaviour.
- [docs/adr/0001-modular-monolith.md](docs/adr/0001-modular-monolith.md) — why two binaries and a modular monolith.
- [docs/adr/0002-refresh-token-rotation.md](docs/adr/0002-refresh-token-rotation.md) — rotating refresh tokens with reuse detection.
- [docs/adr/0003-transactional-outbox.md](docs/adr/0003-transactional-outbox.md) — outbox relay with leases, confirms and backoff.
- [docs/adr/0004-redis-cache-and-rate-limit.md](docs/adr/0004-redis-cache-and-rate-limit.md) — what is cached, TTLs, and the fail-open rate limiter.
- [docs/adr/0005-in-process-gateway.md](docs/adr/0005-in-process-gateway.md) — gateway middleware as a package, not a separate service.
- [SECURITY.md](SECURITY.md) — threat model notes, secret handling, reporting a vulnerability.
- [CONTRIBUTING.md](CONTRIBUTING.md) — local workflow and the checks a change must pass.
- [CHANGELOG.md](CHANGELOG.md) — what was built and how it was verified.
- [AGENTS.md](AGENTS.md) — contract for coding agents working in this repository.

## Limitations / not included

Stated plainly so nothing here is mistaken for more than it is:

- **No consumer.** The relay publishes `order.created` to RabbitMQ, but no
  service consumes it. Delivery is at-least-once by design; a consumer would
  need to deduplicate on the event ID (`message_id` / `x-event-id`).
- **Order lifecycle is minimal.** Orders are created `pending` and never change
  state. Confirmation, cancellation, payments and inventory are out of scope;
  the `status` check constraint already allows the future values.
- **Identity is deliberately small.** No email verification, password reset,
  multi-factor authentication, account lockout, admin user management or
  Admin-only endpoints. Only the `user` role is assigned by the API; `admin`
  exists as a seeded role for future use.
- **HS256 with a shared secret.** Fine for a single API service and simple to
  run locally; a multi-service deployment should move to asymmetric signing
  (RS256/EdDSA) or an identity provider. Access tokens are stateless, so logout
  revokes the refresh session only — an already-issued access token remains
  valid until it expires (at most `ACCESS_TOKEN_TTL`).
- **Single-region, single-database.** No sharding, read replicas or
  multi-tenancy. Outbox claiming and idempotency rely on PostgreSQL semantics.
- **Rate limiting is a fixed window**, which permits a small burst at window
  boundaries; it fails open when Redis is unavailable. It is a guard rail, not
  DDoS protection — put a reverse proxy/WAF in front in any public deployment.
- **Read cache has no explicit invalidation** because orders are immutable and
  profile data is not editable in this scope. If profile updates were added,
  the `user:me:{id}` key would need deletion on write.
- **Tracing exports only when a collector is configured**, and the bundled
  collector prints spans to its log with a debug exporter — no hosted backend,
  dashboards or alert rules are included.
- **No Kubernetes/Terraform/Helm manifests**, no SBOM or image signing, no
  load or performance benchmarks, and no claims about throughput, latency or
  production usage.
- **Local verification gaps on the development machine:** Docker was not
  installed, so the Compose stack, both PowerShell scripts and the live
  PostgreSQL/RabbitMQ integration tests were not executed there; and no C
  compiler was available for `go test -race`. CI is set up to cover all of
  these.

## License

[MIT](LICENSE) © 2026 Arshad Jamal Khan. All code and documentation is original
work; no third-party assets are bundled.
