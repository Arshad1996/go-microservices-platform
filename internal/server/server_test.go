package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"

	"github.com/Arshad1996/go-microservices-platform/internal/identity"
	"github.com/Arshad1996/go-microservices-platform/internal/orders"
	"github.com/Arshad1996/go-microservices-platform/internal/platform/auth"
	"github.com/Arshad1996/go-microservices-platform/internal/platform/cache"
	"github.com/Arshad1996/go-microservices-platform/internal/platform/config"
	"github.com/Arshad1996/go-microservices-platform/internal/platform/httpx"
	"github.com/Arshad1996/go-microservices-platform/internal/platform/logging"
	"github.com/Arshad1996/go-microservices-platform/internal/platform/observability"
	"github.com/Arshad1996/go-microservices-platform/internal/platform/ratelimit"
	"github.com/Arshad1996/go-microservices-platform/internal/testutil"
)

const testJWTSecret = "0123456789abcdef0123456789abcdef"

type testEnv struct {
	router    http.Handler
	identity  *testutil.IdentityRepo
	orders    *testutil.OrdersRepo
	providers *observability.Providers
	redis     *miniredis.Miniredis
}

// newTestEnv assembles the real router, the real Redis-backed cache and rate
// limiters (against miniredis) and in-memory repositories. mutate can adjust
// the configuration before wiring, e.g. to lower a rate limit.
func newTestEnv(t *testing.T, mutate func(*config.Config)) *testEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	logger := logging.NewForTest()
	cfg := &config.Config{
		Env:         "test",
		Role:        config.RoleAPI,
		AutoMigrate: false,
		HTTP: config.HTTP{
			Addr:            ":0",
			ReadTimeout:     5 * time.Second,
			WriteTimeout:    15 * time.Second,
			IdleTimeout:     60 * time.Second,
			ShutdownTimeout: 5 * time.Second,
			RequestTimeout:  2 * time.Second,
			MaxBodyBytes:    1 << 20,
		},
		Redis: config.Redis{Addr: mr.Addr(), CacheTTL: 60 * time.Second},
		Auth: config.Auth{
			JWTSecret:  testJWTSecret,
			Issuer:     "test-issuer",
			Audience:   "test-audience",
			AccessTTL:  15 * time.Minute,
			RefreshTTL: 24 * time.Hour,
			BcryptCost: 4,
		},
		RateLimit: config.RateLimit{AuthPerMinute: 100, APIPerMinute: 100},
		OTel:      config.OTel{ServiceName: "server-test", TraceSamplePct: 1},
	}
	if mutate != nil {
		mutate(cfg)
	}

	providers, err := observability.Setup(context.Background(), observability.Options{
		ServiceName:    cfg.OTel.ServiceName,
		OTLPEndpoint:   cfg.OTel.OTLPEndpoint,
		TraceSamplePct: cfg.OTel.TraceSamplePct,
	}, logger)
	if err != nil {
		t.Fatalf("observability.Setup: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = providers.Shutdown(ctx)
	})

	tm := auth.NewTokenManager(cfg.Auth.JWTSecret, cfg.Auth.Issuer, cfg.Auth.Audience, cfg.Auth.AccessTTL)
	cacheClient := cache.New(rdb, cfg.Redis.CacheTTL, logger)
	identityRepo := testutil.NewIdentityRepo()
	ordersRepo := testutil.NewOrdersRepo()

	identitySvc := identity.NewService(identityRepo, tm, identity.ServiceOptions{
		BcryptCost: cfg.Auth.BcryptCost,
		AccessTTL:  cfg.Auth.AccessTTL,
		RefreshTTL: cfg.Auth.RefreshTTL,
	})
	ordersSvc := orders.NewService(ordersRepo, cacheClient)

	var readiness []httpx.Check
	if cfg.Role == config.RoleAPI {
		readiness = append(readiness, httpx.Check{Name: "postgres", Fn: func(ctx context.Context) error { return nil }})
	}
	readiness = append(readiness, httpx.Check{Name: "redis", Fn: func(ctx context.Context) error { return cacheClient.Ping(ctx) }})

	router := NewRouter(Dependencies{
		Config:        cfg,
		Logger:        logger,
		TokenVerifier: tm,
		Identity:      identity.NewHandler(identitySvc, cacheClient),
		Orders:        orders.NewHandler(ordersSvc),
		AuthLimiter:   ratelimit.New(rdb, cfg.RateLimit.AuthPerMinute, time.Minute, "ratelimit:auth:", logger),
		APILimiter:    ratelimit.New(rdb, cfg.RateLimit.APIPerMinute, time.Minute, "ratelimit:api:", logger),
		Readiness:     readiness,
		Prometheus:    providers.Prometheus,
	})

	return &testEnv{router: router, identity: identityRepo, orders: ordersRepo, providers: providers, redis: mr}
}

func (e *testEnv) do(method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	return rec
}

func decodeJSON(t *testing.T, rec *httptest.ResponseRecorder, dst any) {
	t.Helper()
	if err := json.Unmarshal(rec.Body.Bytes(), dst); err != nil {
		t.Fatalf("decode response: %v; body=%s", err, rec.Body.String())
	}
}

func errorEnvelope(t *testing.T, rec *httptest.ResponseRecorder) httpx.ErrorBody {
	t.Helper()
	var env httpx.ErrorBody
	decodeJSON(t, rec, &env)
	return env
}

const registerBody = `{"email":"demo@example.com","password":"password123","display_name":"Demo User"}`
const loginBody = `{"email":"demo@example.com","password":"password123"}`

func TestOperationalEndpointsAndHeaders(t *testing.T) {
	env := newTestEnv(t, nil)

	// Liveness never touches dependencies.
	rec := env.do(http.MethodGet, "/healthz", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("healthz status = %d", rec.Code)
	}
	var health map[string]string
	decodeJSON(t, rec, &health)
	if health["status"] != "ok" {
		t.Errorf("healthz body = %v", health)
	}

	// Readiness reports each dependency.
	rec = env.do(http.MethodGet, "/readyz", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("readyz status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var ready struct {
		Status string            `json:"status"`
		Checks map[string]string `json:"checks"`
	}
	decodeJSON(t, rec, &ready)
	if ready.Status != "ready" || ready.Checks["postgres"] != "ok" || ready.Checks["redis"] != "ok" {
		t.Errorf("readyz body = %+v", ready)
	}

	// Request ID: a valid caller ID is echoed; an invalid one is replaced.
	rec = env.do(http.MethodGet, "/healthz", "", map[string]string{"X-Request-ID": "client-req-12345"})
	if got := rec.Header().Get("X-Request-ID"); got != "client-req-12345" {
		t.Errorf("X-Request-ID echo = %q, want client-req-12345", got)
	}
	rec = env.do(http.MethodGet, "/healthz", "", map[string]string{"X-Request-ID": "bad id with spaces"})
	if got := rec.Header().Get("X-Request-ID"); got == "" || got == "bad id with spaces" {
		t.Errorf("X-Request-ID was not regenerated: %q", got)
	}
	// Without a header a new ID is generated for every request.
	a, b := env.do(http.MethodGet, "/healthz", "", nil), env.do(http.MethodGet, "/healthz", "", nil)
	if a.Header().Get("X-Request-ID") == "" || a.Header().Get("X-Request-ID") == b.Header().Get("X-Request-ID") {
		t.Errorf("generated request IDs are missing or identical: %q %q", a.Header().Get("X-Request-ID"), b.Header().Get("X-Request-ID"))
	}

	// Security headers on API responses too.
	rec = env.do(http.MethodGet, "/api/v1/users/me", "", nil)
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" || rec.Header().Get("X-Frame-Options") != "DENY" ||
		rec.Header().Get("Referrer-Policy") != "no-referrer" || rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("missing security headers: %v", rec.Header())
	}

	// A business request is recorded in Prometheus metrics.
	rec = env.do(http.MethodPost, "/api/v1/auth/register", registerBody, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("register status = %d, body=%s", rec.Code, rec.Body.String())
	}
	rec = env.do(http.MethodGet, "/metrics", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("metrics status = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"app_http_server_requests", "app_http_server_duration"} {
		if !strings.Contains(body, want) {
			t.Errorf("/metrics does not expose %q", want)
		}
	}
	if strings.Contains(body, "user_id") || strings.Contains(body, "password") {
		t.Error("/metrics leaks unexpected high-cardinality or sensitive labels")
	}
}

func TestReadinessFailsWhenDependencyIsDown(t *testing.T) {
	env := newTestEnv(t, nil)
	// Stop the Redis backing the readiness check.
	env.redis.Close()

	rec := env.do(http.MethodGet, "/readyz", "", nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("readyz status = %d, want 503; body=%s", rec.Code, rec.Body.String())
	}
	var ready struct {
		Status string            `json:"status"`
		Checks map[string]string `json:"checks"`
	}
	decodeJSON(t, rec, &ready)
	if ready.Status != "not_ready" || ready.Checks["redis"] != "unavailable" || ready.Checks["postgres"] != "ok" {
		t.Errorf("readyz body = %+v", ready)
	}
	// Liveness is unaffected by dependency outages.
	if rec := env.do(http.MethodGet, "/healthz", "", nil); rec.Code != http.StatusOK {
		t.Errorf("healthz status = %d during dependency outage, want 200", rec.Code)
	}
}

func TestNotFoundAndMethodNotAllowedEnvelopes(t *testing.T) {
	env := newTestEnv(t, nil)

	rec := env.do(http.MethodGet, "/api/v1/does-not-exist", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown route status = %d, want 404", rec.Code)
	}
	env404 := errorEnvelope(t, rec)
	if env404.Error.Code != "not_found" || env404.Error.Message == "" {
		t.Errorf("404 envelope = %+v", env404.Error)
	}
	if env404.Error.RequestID == "" || env404.Error.RequestID != rec.Header().Get("X-Request-ID") {
		t.Errorf("404 request_id = %q, header = %q", env404.Error.RequestID, rec.Header().Get("X-Request-ID"))
	}

	rec = env.do(http.MethodDelete, "/healthz", "", nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("wrong method status = %d, want 405", rec.Code)
	}
	if env405 := errorEnvelope(t, rec); env405.Error.Code != "method_not_allowed" {
		t.Errorf("405 code = %q", env405.Error.Code)
	}
}

func TestFullHappyPathThroughRouter(t *testing.T) {
	env := newTestEnv(t, nil)

	// 1. Register (201).
	rec := env.do(http.MethodPost, "/api/v1/auth/register", registerBody, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("register status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var reg struct {
		User identity.User `json:"user"`
	}
	decodeJSON(t, rec, &reg)
	if reg.User.ID.String() == "" || reg.User.Email != "demo@example.com" {
		t.Errorf("unexpected register payload: %+v", reg.User)
	}

	// 2. Protected route without a token -> 401 envelope.
	rec = env.do(http.MethodGet, "/api/v1/users/me", "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /users/me status = %d, want 401", rec.Code)
	}
	if env401 := errorEnvelope(t, rec); env401.Error.Code != "unauthorized" {
		t.Errorf("unauthenticated code = %q", env401.Error.Code)
	}

	// 3. Login (200) returns user + token pair.
	rec = env.do(http.MethodPost, "/api/v1/auth/login", loginBody, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("login status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var login struct {
		User   identity.User      `json:"user"`
		Tokens identity.TokenPair `json:"tokens"`
	}
	decodeJSON(t, rec, &login)
	if login.Tokens.AccessToken == "" || login.Tokens.RefreshToken == "" || login.User.ID != reg.User.ID {
		t.Fatalf("unexpected login payload: %+v", login)
	}
	authHeader := map[string]string{"Authorization": "Bearer " + login.Tokens.AccessToken}

	// 4. GET /users/me with the access token.
	rec = env.do(http.MethodGet, "/api/v1/users/me", "", authHeader)
	if rec.Code != http.StatusOK {
		t.Fatalf("me status = %d, body=%s", rec.Code, rec.Body.String())
	}

	// 5. Create an order with an Idempotency-Key.
	orderBody := `{"currency":"usd","items":[{"sku":"sku-1","name":"Widget","quantity":2,"unit_price_minor":1999},{"sku":"sku-2","name":"Gadget","quantity":1,"unit_price_minor":500}]}`
	idemHeaders := map[string]string{
		"Authorization":   authHeader["Authorization"],
		"Idempotency-Key": "demo-order-1",
	}
	rec = env.do(http.MethodPost, "/api/v1/orders", orderBody, idemHeaders)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create order status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Idempotent-Replayed") != "" {
		t.Error("first create was marked as replayed")
	}
	var created struct {
		Order orders.Order `json:"order"`
	}
	decodeJSON(t, rec, &created)
	if created.Order.TotalMinor != 4498 || created.Order.Status != orders.StatusPending || len(created.Order.Items) != 2 {
		t.Errorf("unexpected order: %+v", created.Order)
	}

	// 6. Retrying with the same key replays the response without a new order.
	rec = env.do(http.MethodPost, "/api/v1/orders", orderBody, idemHeaders)
	if rec.Code != http.StatusCreated {
		t.Fatalf("replay status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Idempotent-Replayed") != "true" {
		t.Error("replay is missing Idempotent-Replayed: true")
	}
	var replayed struct {
		Order orders.Order `json:"order"`
	}
	decodeJSON(t, rec, &replayed)
	if replayed.Order.ID != created.Order.ID {
		t.Errorf("replay returned a different order: %s vs %s", replayed.Order.ID, created.Order.ID)
	}
	if env.orders.CreateCalls != 1 {
		t.Errorf("CreateOrder calls = %d, want 1", env.orders.CreateCalls)
	}
	// The outbox event travels in the same repository call as the order: one
	// order row and one outbox row were created with the same order ID.
	if len(env.orders.OrderIDs()) != 1 {
		t.Errorf("persisted orders = %d, want 1", len(env.orders.OrderIDs()))
	}

	// 7. Same key with a different payload -> 409 idempotency_conflict.
	changed := `{"currency":"usd","items":[{"sku":"sku-1","name":"Widget","quantity":9,"unit_price_minor":1999}]}`
	rec = env.do(http.MethodPost, "/api/v1/orders", changed, idemHeaders)
	if rec.Code != http.StatusConflict || errorEnvelope(t, rec).Error.Code != "idempotency_conflict" {
		t.Errorf("changed payload: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 8. GET the order by ID (first read from the DB after the cache is cleared).
	env.redis.FlushAll()
	rec = env.do(http.MethodGet, "/api/v1/orders/"+created.Order.ID.String(), "", authHeader)
	if rec.Code != http.StatusOK {
		t.Fatalf("get order status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var got struct {
		Order orders.Order `json:"order"`
	}
	decodeJSON(t, rec, &got)
	if got.Order.ID != created.Order.ID || got.Order.TotalMinor != 4498 {
		t.Errorf("unexpected fetched order: %+v", got.Order)
	}

	// 9. List orders with pagination metadata.
	rec = env.do(http.MethodGet, "/api/v1/orders?limit=10", "", authHeader)
	if rec.Code != http.StatusOK {
		t.Fatalf("list orders status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var list struct {
		Orders []orders.Order `json:"orders"`
		Page   orders.Page    `json:"page"`
	}
	decodeJSON(t, rec, &list)
	if len(list.Orders) != 1 || list.Orders[0].ID != created.Order.ID || list.Page.HasMore || list.Page.NextCursor != "" {
		t.Errorf("unexpected order list: %+v", list)
	}

	// 10. Refresh rotates the token; the old refresh token is rejected as reused.
	rec = env.do(http.MethodPost, "/api/v1/auth/refresh", `{"refresh_token":"`+login.Tokens.RefreshToken+`"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var refreshed struct {
		Tokens identity.TokenPair `json:"tokens"`
	}
	decodeJSON(t, rec, &refreshed)
	if refreshed.Tokens.RefreshToken == "" || refreshed.Tokens.RefreshToken == login.Tokens.RefreshToken {
		t.Fatalf("refresh token was not rotated")
	}
	rec = env.do(http.MethodPost, "/api/v1/auth/refresh", `{"refresh_token":"`+login.Tokens.RefreshToken+`"}`, nil)
	if rec.Code != http.StatusUnauthorized || errorEnvelope(t, rec).Error.Code != "refresh_token_reused" {
		t.Errorf("reused refresh token: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 11. Logout requires auth and returns 204 with no body.
	newAuth := map[string]string{"Authorization": "Bearer " + refreshed.Tokens.AccessToken}
	rec = env.do(http.MethodPost, "/api/v1/auth/logout", `{"refresh_token":"`+refreshed.Tokens.RefreshToken+`"}`, newAuth)
	if rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
		t.Errorf("logout: status=%d body=%q", rec.Code, rec.Body.String())
	}
	rec = env.do(http.MethodPost, "/api/v1/auth/refresh", `{"refresh_token":"`+refreshed.Tokens.RefreshToken+`"}`, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("refresh after logout: status=%d, want 401", rec.Code)
	}
}

func TestAuthRateLimitPerIP(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) { c.RateLimit.AuthPerMinute = 2 })

	if rec := env.do(http.MethodPost, "/api/v1/auth/register", registerBody, nil); rec.Code != http.StatusCreated {
		t.Fatalf("register status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.do(http.MethodPost, "/api/v1/auth/login", loginBody, nil); rec.Code != http.StatusOK {
		t.Fatalf("login status = %d, body=%s", rec.Code, rec.Body.String())
	}
	rec := env.do(http.MethodPost, "/api/v1/auth/refresh", `{"refresh_token":"anything"}`, nil)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("third auth request status = %d, want 429", rec.Code)
	}
	if errorEnvelope(t, rec).Error.Code != "rate_limited" {
		t.Errorf("429 envelope code = %q", errorEnvelope(t, rec).Error.Code)
	}
	if rec.Header().Get("Retry-After") == "" || rec.Header().Get("X-RateLimit-Remaining") != "0" {
		t.Errorf("429 headers: Retry-After=%q X-RateLimit-Remaining=%q", rec.Header().Get("Retry-After"), rec.Header().Get("X-RateLimit-Remaining"))
	}
	// The limiter is per IP: a different client address still gets through.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"email":"x@example.com","password":"password123"}`))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "198.51.100.7:4321"
	other := httptest.NewRecorder()
	env.router.ServeHTTP(other, req)
	if other.Code == http.StatusTooManyRequests {
		t.Errorf("a different client IP was rate limited: %s", other.Body.String())
	}
}

func TestAPIRateLimitPerUser(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) { c.RateLimit.APIPerMinute = 2 })

	if rec := env.do(http.MethodPost, "/api/v1/auth/register", registerBody, nil); rec.Code != http.StatusCreated {
		t.Fatalf("register status = %d", rec.Code)
	}
	rec := env.do(http.MethodPost, "/api/v1/auth/login", loginBody, nil)
	var login struct {
		Tokens identity.TokenPair `json:"tokens"`
	}
	decodeJSON(t, rec, &login)
	hdr := map[string]string{"Authorization": "Bearer " + login.Tokens.AccessToken}

	for i := 0; i < 2; i++ {
		if rec := env.do(http.MethodGet, "/api/v1/users/me", "", hdr); rec.Code != http.StatusOK {
			t.Fatalf("me call %d status = %d", i+1, rec.Code)
		}
	}
	rec = env.do(http.MethodGet, "/api/v1/users/me", "", hdr)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("third API call status = %d, want 429", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Error("missing Retry-After header on 429")
	}
}

func TestOversizedBodyRejectedWith413(t *testing.T) {
	env := newTestEnv(t, func(c *config.Config) { c.HTTP.MaxBodyBytes = 1024 })

	huge := `{"email":"demo@example.com","password":"` + strings.Repeat("a", 4096) + `","display_name":"Demo"}`
	rec := env.do(http.MethodPost, "/api/v1/auth/register", huge, nil)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body status = %d, want 413; body=%s", rec.Code, rec.Body.String())
	}
	if env413 := errorEnvelope(t, rec); env413.Error.Code != "payload_too_large" {
		t.Errorf("413 code = %q", env413.Error.Code)
	}
	// A normal-sized request still succeeds.
	if rec := env.do(http.MethodPost, "/api/v1/auth/register", registerBody, nil); rec.Code != http.StatusCreated {
		t.Errorf("normal register after 413: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestRegistrationConflictAndInvalidLoginEnvelopes(t *testing.T) {
	env := newTestEnv(t, nil)

	if rec := env.do(http.MethodPost, "/api/v1/auth/register", registerBody, nil); rec.Code != http.StatusCreated {
		t.Fatalf("register status = %d", rec.Code)
	}
	rec := env.do(http.MethodPost, "/api/v1/auth/register", registerBody, nil)
	if rec.Code != http.StatusConflict || errorEnvelope(t, rec).Error.Code != "email_taken" {
		t.Errorf("duplicate register: status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.do(http.MethodPost, "/api/v1/auth/login", `{"email":"demo@example.com","password":"wrong-password"}`, nil)
	if rec.Code != http.StatusUnauthorized || errorEnvelope(t, rec).Error.Code != "invalid_credentials" {
		t.Errorf("wrong password: status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.do(http.MethodPost, "/api/v1/auth/register", `{"email":"bad","password":"x","display_name":""}`, nil)
	if rec.Code != http.StatusUnprocessableEntity || errorEnvelope(t, rec).Error.Code != "validation_error" {
		t.Errorf("invalid register: status=%d body=%s", rec.Code, rec.Body.String())
	}
}
