# Security policy

## Reporting a vulnerability

Please do not open a public issue for a security problem. Use GitHub's
**Report a vulnerability** button under the repository's **Security** tab
(private vulnerability reporting), or contact the maintainer through the
contact details on the GitHub profile
[@Arshad1996](https://github.com/Arshad1996). Include the affected endpoint or
file, a minimal reproduction and the impact you believe it has. This is a
portfolio project maintained on a best-effort basis; there is no bug bounty and
no formal response SLA.

## Supported versions

Only the latest commit on `main` is supported. There are no released versions
or backport branches.

## What this project does for security

- **Secrets:** configuration is loaded from environment variables only. The
  repository contains no real credentials; `.env.example` holds obvious local
  placeholders and `.env` is git-ignored. The API refuses to start in
  `APP_ENV=production` with the example JWT placeholder or a bcrypt cost below
  10. `JWT_SECRET` must be at least 32 characters.
- **Passwords:** bcrypt (cost 12 by default). Passwords are never logged,
  returned or stored in plain text. Login errors are generic and unknown
  emails still trigger a bcrypt comparison to equalise timing.
- **Tokens:** refresh tokens are 32 random bytes from `crypto/rand`, stored only
  as SHA-256 hashes, rotated on every use; replay of a rotated token revokes
  the token family. Access tokens are short-lived (15 minutes by default) and
  verified for algorithm, issuer, audience and expiry.
- **Input handling:** strict JSON binding, field-level validation, maximum
  request body size (1 MiB default), parameterised SQL everywhere (pgx),
  integer minor-unit money with server-side totals, owner-scoped order reads.
- **Error handling:** clients receive a stable code and a safe message only;
  internal causes and stack traces stay in logs. The 404 response for a foreign
  order is identical to the one for a missing order.
- **HTTP:** security headers on every response, no CORS headers (the API is not
  intended for browser cross-origin use as configured), trusted proxies
  disabled by default, server read/write/idle timeouts set.
- **Containers:** multi-stage build, static binaries, non-root runtime user,
  no shell tooling beyond `wget` for healthchecks. Compose uses a non-guest
  RabbitMQ user. Image tags are pinned; nothing uses `latest`.
- **Logging:** access logs exclude bodies, query strings, tokens and
  passwords; the JWT secret and database URL are never logged.
- **Data:** only synthetic demo data belongs in this stack; no retention or
  backup job is automated, and the README states exactly what is kept where.

## Known limitations relevant to security

- HS256 uses a shared secret suitable for a single API service. A multi-service
  deployment should move to asymmetric signing or an identity provider.
- Access tokens cannot be revoked before they expire; logout revokes the refresh
  session only.
- The rate limiter is in-process Redis fixed-window and fails open by design;
  it is not DDoS protection. Terminate TLS and add edge protection in any
  public deployment.
- No account lockout, email verification, password reset or MFA.
- `/metrics` is unauthenticated, as is typical for scrape endpoints; do not
  expose it publicly without network controls. It contains only
  low-cardinality request metrics and Go runtime metrics.
- CI runs `go vet`, the race detector and `govulncheck` (pinned version), and
  Dependabot opens weekly update pull requests. CodeQL static analysis,
  container image scanning and SBOM generation are not configured yet.
- The local Compose stack stores PostgreSQL data in a Docker volume and uses
  placeholder credentials by design; it is not a hardened deployment template.

## Dependency and update practice

- Dependabot ([.github/dependabot.yml](.github/dependabot.yml)) opens weekly
  pull requests for Go modules, GitHub Actions, the Dockerfile base image and
  Compose images. Pull requests are reviewed and never auto-merged.
- `govulncheck` runs in CI on every push and pull request with the tool
  version pinned
  (`golang.org/x/vuln/cmd/govulncheck@v1.11.0`). Run the same command locally
  before and after changing dependencies.
- Go toolchain patch releases are applied to `go.mod`, the `Dockerfile` and CI
  together, followed by the full check list in [CONTRIBUTING.md](CONTRIBUTING.md).
- Dependencies are pinned in `go.mod` / `go.sum` and image tags, and updated
  deliberately, re-running the full check list afterwards.
- Do not include credentials, tokens, personal data or internal URLs in issues,
  pull requests, screenshots or logs.

## Data handling

This project is for local synthetic demo data only; the repository contains no
real personal data. Retention, backup and recovery behaviour — and what is not
automated — is documented under
[Data retention, backup and recovery](README.md#data-retention-backup-and-recovery).
