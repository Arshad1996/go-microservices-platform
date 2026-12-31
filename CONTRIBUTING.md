# Contributing

Thanks for taking a look. This is a portfolio reference project; issues and
focused pull requests are welcome.

## Ground rules

- Keep the architecture small. The gateway stays in-process, the two binaries
  stay two binaries, and no new backing service or dependency is added without
  a documented reason (an ADR for anything structural).
- Never commit real credentials, production URLs, client data or personal
  data. Use `.env.example` placeholders only; demo data must be synthetic.
- Every behaviour change comes with a test that would fail without it.
- Do not claim a check passed unless you ran it.

## Local workflow

1. Install Go 1.26.12 and (for the full stack and integration tests) Docker
   Desktop with Compose v2.
2. Copy the environment template:
   `Copy-Item .env.example .env` and adjust as needed.
3. Start the stack: `docker compose up --build -d`.
4. Run the demo: `./scripts/demo.ps1`.

## Checks before opening a pull request

Run all of these from the repository root in PowerShell (bash equivalents are
identical except for the formatting snippet):

```powershell
gofmt -w .                       # then confirm: gofmt -l . prints nothing
go vet ./...
go vet -tags=integration ./...
go test -count=1 ./...           # unit + router tests only; no Docker required
go build ./...
go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...   # same pinned version as CI

# If a C compiler is installed (on Linux/macOS or with mingw-w64 on Windows):
go test -race -count=1 ./...

# Integration tests need PostgreSQL and RabbitMQ; with Compose running:
$env:TEST_DATABASE_URL = "postgres://platform:change-me-local-db-password@localhost:5432/platform?sslmode=disable"
$env:TEST_RABBITMQ_URL = "amqp://platform:change-me-local-rabbitmq-password@localhost:5672/"
go test -tags=integration -count=1 -p 1 ./...
```

CI (`.github/workflows/ci.yml`) runs the same checks on `ubuntu-latest`,
including the race detector, `govulncheck` and an integration job with
PostgreSQL and RabbitMQ service containers. Dependabot opens weekly update pull
requests (Go modules, GitHub Actions, Dockerfile and Compose images); review
the diff and wait for CI before merging.

## Changing the schema

Add a new numbered migration in `migrations/` (for example
`00002_add_something.sql`) with both `-- +goose Up` and `-- +goose Down`
sections. Never edit a migration that has already shipped. The embedded
filesystem in `migrations/embed.go` picks up new `.sql` files automatically.

## Changing the API

Update `api/openapi.yaml` together with the handler, the tests and the summary
table in `README.md`. Error codes are part of the contract: add new ones rather
than renaming existing ones.

## Changing configuration

Add the variable to `internal/platform/config/config.go` with a safe default,
validation and a test in `config_test.go`, and document it in `.env.example`,
the README configuration table and (if relevant) `docker-compose.yml`.

## Documentation

Update the README, `docs/architecture.md`, the relevant ADR and
`CHANGELOG.md` when behaviour, setup or design changes. Windows instructions
must use PowerShell syntax.
