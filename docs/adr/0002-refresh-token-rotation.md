# ADR-0002: Short-lived JWT access tokens with rotating opaque refresh tokens

- **Status:** Accepted
- **Date:** 2026-12-31

## Context

The auth boundary needs a complete access/refresh lifecycle without inventing
cryptography. Requirements from the brief:

- Access and refresh token lifecycle, including logout.
- No custom crypto (use vetted libraries and standard primitives).
- Errors must not reveal whether an email exists.
- Tokens must be safe at rest if the database is leaked.

## Decision

**Access token** — HS256 JWT signed with `JWT_SECRET` using
`golang-jwt/jwt/v5`, 15 minute default TTL. Claims: `sub`, `roles`, `iss`,
`aud`, `iat`, `exp`, `jti`. Verification enforces signing method, issuer,
audience and expiry.

**Refresh token** — opaque 32-byte random value (base64url) from `crypto/rand`.
Only the SHA-256 hex digest is stored in `refresh_sessions.token_hash`; a
lookup is by hash.

**Rotation with reuse detection** — every login creates a new `family_id`.
Refreshing revokes the presented session and inserts its successor atomically
(`UPDATE ... WHERE revoked_at IS NULL`, insert replacement, one transaction).
Presenting a token whose session is already revoked — or losing a race to a
concurrent refresh of the same token — is treated as theft: the entire family is
revoked and the response is `401 refresh_token_reused`. The user must log in
again.

**Logout** revokes the session matching the supplied refresh token if it
belongs to the caller and is active; it always returns 204 so it is idempotent
and does not confirm whether a token existed.

**Password hashing** — bcrypt (`golang.org/x/crypto/bcrypt`), cost 12 default,
minimum 10 in production, maximum 14. Passwords are 8–72 bytes (bcrypt limit).
Unknown emails run a bcrypt comparison against a fixed dummy hash so response
timing is similar to a wrong password, and both cases return the same
`401 invalid_credentials` envelope.

## Consequences

Positive:

- No token database lookup on normal API requests; access tokens are stateless.
- A stolen refresh token can be used at most once before rotation; replay
  reveals itself and kills the family.
- A database leak exposes only hashes; refresh tokens cannot be reconstructed.
- Uses only standard-library crypto and two well-known libraries; no custom
  token format, JWE or encryption scheme.

Negative / accepted trade-offs:

- Logout and reuse detection cannot revoke an already-issued access token. It
  stays valid until `exp`, at most `ACCESS_TOKEN_TTL` (15 minutes by default).
  If immediate revocation is needed, add a `jti` deny-list in Redis or shorten
  the TTL.
- HS256 requires every verifier to hold the signing secret. Appropriate for one
  API service; a multi-service deployment should move to RS256/EdDSA with a
  published JWKS or to an identity provider.
- Every refresh is one transaction with an update and an insert; refresh
  throughput is bounded by PostgreSQL.
- Rotation means clients must persist the newest refresh token before retrying;
  a client that loses a refresh response will trigger reuse detection on its
  next attempt and have to log in again. The API documents this in the OpenAPI
  description.

## Alternatives considered

- **Long-lived JWTs without refresh tokens.** Rejected: cannot log out or
  revoke, and a long expiry is risky for a token that cannot be withdrawn.
- **Server-side opaque access tokens** (lookup on every request). Simpler to
  revoke, but adds a database or Redis round trip to every request and does
  not demonstrate the JWT boundary the brief asks for.
- **Refresh tokens stored in plaintext.** Rejected: a read-only database leak
  would hand over live sessions.
- **RS256/EdDSA.** More moving parts (key management, rotation, JWKS endpoint)
  than a single API needs; recorded as the path for later.
