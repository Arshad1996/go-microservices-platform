# ADR-0005: The API gateway is an in-process middleware chain

- **Status:** Accepted
- **Date:** 2026-12-31

## Context

The brief lists gateway responsibilities: request IDs, timeouts,
health/readiness, consistent error envelopes, authentication boundary and rate
limiting. A literal reading could put these in a separate gateway service (or
a third-party gateway product) in front of the contexts. That would add a
network hop, a second configuration surface and token-forwarding concerns while
both contexts currently live in the same process.

## Decision

Implement the gateway as a versioned package (`internal/server` +
`internal/platform/httpx`) inside `cmd/api`:

- Middleware order is fixed in `server.NewRouter`: logger → request ID →
  tracing → metrics → security headers → access log → recovery → body limit →
  timeout, then routes and per-group `Auth` and `RateLimit`.
- Cross-cutting responses (404, 405, 413, 401, 429, 500, 504 and validation
  errors) all use `httpx.WriteError` and the same envelope, including the
  request ID.
- `/healthz`, `/readyz` and `/metrics` are registered outside `/api/v1` so
  infrastructure can be exposed separately from business routes.
- `server.Dependencies` is an explicit struct, so a different composition (or a
  test) can assemble the same router with different implementations.

## Consequences

Positive:

- Zero extra network hops and no token forwarding between gateway and
  services; the authenticated principal is attached to the request context.
- One `httptest` router test verifies the entire chain end to end.
- The gateway can be extracted later by moving the middleware and route prefixes
  into a dedicated binary that reverse-proxies to the contexts, without
  changing handler code.

Negative / accepted trade-offs:

- Gateway concerns and business handlers scale and deploy together.
- A dedicated gateway product (Kong, Envoy, API Management) has richer
  features — circuit breaking, request transformation, WAF — none of which are
  in scope here.
- Per-IP rate limiting sees the TCP peer because trusted proxies are disabled;
  a real edge deployment must configure trusted proxies or move IP limiting to
  the edge.

## Alternatives considered

- **Separate gateway binary from day one.** More faithful to a large
  microservices topology, but adds a service with no independent logic and
  makes the local demo heavier.
- **Off-the-shelf gateway in Compose (e.g. an API gateway container).**
  Demonstrates configuration rather than the middleware behaviour the brief
  asks for, and would move request IDs, error envelopes and rate limiting out
  of the tested Go code.
