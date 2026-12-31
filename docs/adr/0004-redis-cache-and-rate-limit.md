# ADR-0004: Redis for read-through caching and fixed-window rate limiting

- **Status:** Accepted
- **Date:** 2026-12-31

## Context

The brief asks for Redis-backed caching and rate limiting with explicit TTLs
and a justification for their use. Both must not become single points of
failure for a demo that should start and stay useful when one backing service
is missing.

## Decision

Use one Redis instance (in-memory, no persistence configured in Compose) for
two independent concerns.

### Cache

- **What is cached:** the authenticated profile (`user:me:{userID}` → ~200
  bytes) and single-order reads (`order:{userID}:{orderID}` → 0.5–2 KB with
  items). List responses are not cached.
- **TTL:** one fixed `CACHE_TTL`, default **60 seconds**.
- **Why 60s:** orders are immutable in this scope, so the order entry only
  guards against repeated reads of the same order; the profile entry would
  otherwise be stale for at most a minute if profile editing were added. A
  short TTL makes correctness independent of explicit invalidation and bounds
  memory: 60s at 50 reads/second/user is far below any meaningful Redis
  footprint.
- **Keys never include secrets or emails**, only UUIDs, and include the owner
  ID so a cache hit can never cross users.
- **Failure policy:** every Redis error is logged at warn and treated as a
  miss; the database remains the source of truth. Values that fail to decode
  are ignored.

### Rate limiting

- **Algorithm:** fixed window through one Lua script: `INCR` the key, set
  `PEXPIRE` on first use, return count and remaining TTL atomically.
- **Buckets:** auth endpoints (`register`, `login`, `refresh`) are limited per
  client IP (`RATE_LIMIT_AUTH_PER_MINUTE`, default 10/min) because there is no
  user yet; protected routes are limited per authenticated user
  (`RATE_LIMIT_API_PER_MINUTE`, default 120/min).
- **Response:** `429` with the standard error envelope, `Retry-After` set to
  the ceiling of the remaining window in seconds, and
  `X-RateLimit-Remaining: 0`.
- **Why fixed window:** one round trip and a tiny atomic script; adequate for
  protecting login and write endpoints from accidental floods and credential
  stuffing. The boundary burst (up to 2x the limit across a window edge) is an
  accepted trade-off.
- **Failure policy:** fail **open** with a warning log. If Redis is down the
  API is still available; the limiter is a guard rail, not DDoS protection
  (that belongs at the edge proxy/WAF).

## Consequences

Positive:

- Both features delete cleanly if Redis disappears: cache degrades to
  database reads and limits stop enforcing.
- Memory is bounded by TTLs and short windows; nothing needs manual expiry.
- The key prefixes (`ratelimit:auth:`, `ratelimit:api:`, `user:me:`,
  `order:`) make Redis `SCAN` inspection self-explanatory.

Negative / accepted trade-offs:

- Fixed window allows boundary bursts; sliding-window or token-bucket would be
  fairer at the cost of more Redis state.
- Per-IP limiting uses the TCP peer address because trusted proxies are
  disabled; behind a reverse proxy the proxy must be configured as trusted for
  client IPs to be meaningful.
- Redis has no persistence in Compose, so a Redis restart clears rate-limit
  counters (and cache entries, which is harmless).
- Cache invalidation is by TTL only; adding profile mutation would require
  deleting `user:me:{id}` on write.

## Alternatives considered

- **Token bucket via Redis**, or a sliding-window log. Better fairness, more
  state and complexity; not needed at this scale.
- **In-process rate limiting.** Cheaper, but per-replica and lost on restart;
  not representative of a shared gateway need.
- **Fail-closed rate limiter.** Safer against abuse but turns a Redis outage
  into a full API outage; rejected for this project's availability
  preference.
- **Caching list endpoints or sessions.** Lists change with every create and
  would need invalidation; sessions are already indexed in PostgreSQL and only
  touched on refresh.
