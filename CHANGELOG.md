# Changelog

All notable changes to this project are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project uses
[Semantic Versioning](https://semver.org/spec/v2.0.0.html) for its binaries
(starting at 1.0.0 once the initial public release is verified in CI).

## [Unreleased] — initial implementation

Built on 2026-12-31 against the portfolio specification
`projects/01-go-microservices-platform.md` with Go 1.26.12 on Windows 11.
Everything below is new.

### Added — API and gateway

- `cmd/api` with a strict middleware chain: structured logging, request IDs,
  OTel tracing, Prometheus RED metrics, security headers, access log, panic
  recovery, request body limit (413), per-request timeout.
- JSON error envelope `{"error":{"code","message","details"?,"request_id"?}}`
  with stable codes for 400, 401, 404, 405, 409, 413, 422, 429, 500, 503, 504.
- `/healthz`, `/readyz` (PostgreSQL + Redis checks in parallel), `/metrics`.
- Redis fixed-window rate limiting: per-IP on auth routes, per-user on
  protected routes, `Retry-After` on 429, fail-open with warning log.

### Added — identity

- Register, login, refresh, logout and profile endpoints.
- HS256 access JWT (15m default) and opaque rotating refresh tokens stored as
  SHA-256 hashes with token families and reuse detection
  (`refresh_token_reused` revokes the family).
- Generic login failures and dummy bcrypt comparison for unknown emails.
- `RequireRole` middleware available (no route uses it yet).

### Added — orders

- `POST /api/v1/orders` with server-side integer minor-unit pricing,
  validation, and idempotent creation via `Idempotency-Key` header or body
  `idempotency_key` (stored-response replay with `Idempotent-Replayed: true`,
  `409 idempotency_conflict` on payload mismatch, transaction rollback on
  concurrent duplicates).
- `GET /api/v1/orders/{id}` owner-scoped with Redis read-through cache.
- `GET /api/v1/orders` keyset cursor pagination (limit 1–100, default 20).

### Added — messaging and data

- Initial migration `migrations/00001_init.sql` (roles, users, user_roles,
  refresh_sessions, orders, order_items, idempotency_records, outbox_events),
  embedded with goose.
- Migration tests: `migrations/embed_test.go` checks embedded migration
  numbering, goose Up/Down markers and the required tables without a database;
  `migrations/migrate_integration_test.go` (integration tag) applies the
  migrations twice to prove idempotency and verifies the tables, seeded roles
  and goose state against PostgreSQL.
- Transactional outbox written in the order transaction; `cmd/relay` claims
  rows with `FOR UPDATE SKIP LOCKED` and a lease, publishes to the durable
  `platform.events` topic exchange with publisher confirms, and schedules
  retries with capped exponential backoff and jitter. Never drops events.
- RabbitMQ publisher forwards `traceparent` and event metadata headers, sets
  the persistent delivery mode and uses the event ID as the AMQP message ID.

### Added — operations and docs

- Fail-fast configuration validation with an actionable multi-problem error.
- Graceful shutdown in both binaries.
- `Dockerfile` (multi-stage, non-root, both binaries), `docker-compose.yml`
  (PostgreSQL 17, Redis 7, RabbitMQ 4 management, api, relay, optional
  otel-collector profile), `deploy/otel-collector.yaml`.
- `api/openapi.yaml` (OpenAPI 3.0.3) covering every endpoint.
- `README.md`, `docs/architecture.md`, ADRs 0001–0005, `AGENTS.md`,
  `SECURITY.md`, `CONTRIBUTING.md`, `LICENSE` (MIT), `.env.example`,
  `.gitignore`, `.dockerignore`.
- PowerShell scripts `scripts/demo.ps1` (end-to-end walkthrough) and
  `scripts/seed.ps1` (synthetic demo users and orders through the API).
- GitHub Actions CI: formatting, vet (both tags), unit tests with `-race`,
  build, `govulncheck` (pinned v1.11.0), and an integration job with PostgreSQL
  and RabbitMQ services.
- `.github/dependabot.yml`: weekly update pull requests for Go modules,
  GitHub Actions, the Dockerfile base image and Compose images.
- README sections for data retention, backup and recovery, and for maintenance
  and dependency updates, with matching notes in `SECURITY.md`,
  `CONTRIBUTING.md` and `docs/architecture.md`.
- Go toolchain pinned to 1.26.12 (the first draft used 1.26.5, which
  `govulncheck` v1.11.0 reported as affected by 25 standard-library advisories
  fixed in 1.26.6–1.26.12).

### Verification performed (development machine, 2026-12-31)

Commands were run from the repository root with Go 1.26.12 on Windows 11:

| Command | Result |
| --- | --- |
| `go mod tidy` | Exit 0; `go.mod` pins `go 1.26.12`. |
| `gofmt -l .` | No output (all files formatted). |
| `go vet ./...` | Passed (exit 0). |
| `go vet -tags=integration ./...` | Passed (exit 0). |
| `go build ./...` | Passed (exit 0). |
| `go test -count=1 -p 1 ./...` | All 11 test packages passed; 63 unit/router tests (including the migration content test). |
| `go test -p 1 -count=1 -tags=integration -timeout 120s ./...` | All 11 packages passed with all 7 integration tests skipped (env vars unset), confirming they compile under the tag. |
| `go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...` | `No vulnerabilities found.` (exit 0). Before the Go 1.26.5 → 1.26.12 upgrade the same scan reported 25 reachable standard-library advisories in Go 1.26.5, fixed in 1.26.6–1.26.12. |
| `npx --yes js-yaml <file>` on the five YAML files | Exit 0 for `docker-compose.yml`, `.github/workflows/ci.yml`, `.github/dependabot.yml`, `deploy/otel-collector.yaml` and `api/openapi.yaml`. |
| PowerShell parser on `scripts/demo.ps1`, `scripts/seed.ps1` | 0 parse errors in both. |

Not verified on that machine, and why:

- `go test -race ./...` — no C compiler (gcc) installed; the command exits 2
  with `go: -race requires cgo; enable cgo by setting CGO_ENABLED=1`. CI runs
  it on `ubuntu-latest`.
- Integration tests (including the migration idempotency test) against live
  PostgreSQL and RabbitMQ, the Compose stack, `scripts/demo.ps1` and
  `scripts/seed.ps1` — Docker Desktop was not installed. The scripts were
  syntax-checked only; they have not been run against a live API. The first CI
  run on GitHub is the authoritative end-to-end verification.
