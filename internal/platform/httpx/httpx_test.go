package httpx

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/Arshad1996/go-microservices-platform/internal/platform/apperr"
	"github.com/Arshad1996/go-microservices-platform/internal/platform/auth"
	"github.com/Arshad1996/go-microservices-platform/internal/platform/logging"
)

func newTestEngine() *gin.Engine {
	gin.SetMode(gin.TestMode)
	e := gin.New()
	e.Use(WithLogger(logging.NewForTest()))
	e.Use(RequestID())
	e.Use(Recovery(logging.NewForTest()))
	return e
}

func decodeErrorBody(t *testing.T, rec *httptest.ResponseRecorder) ErrorBody {
	t.Helper()
	var body ErrorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("response is not an error envelope: %v; body=%s", err, rec.Body.String())
	}
	return body
}

func TestRequestIDMiddleware(t *testing.T) {
	e := newTestEngine()
	e.GET("/rid", func(c *gin.Context) {
		c.String(http.StatusOK, RequestIDFrom(c))
	})

	// Generated when absent.
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/rid", nil))
	generated := rec.Header().Get("X-Request-ID")
	if generated == "" {
		t.Fatal("missing X-Request-ID response header")
	}
	if _, err := uuid.Parse(generated); err != nil {
		t.Errorf("generated request id %q is not a uuid", generated)
	}
	if rec.Body.String() != generated {
		t.Errorf("context id %q != header %q", rec.Body.String(), generated)
	}

	// A well-formed caller ID is preserved.
	req := httptest.NewRequest(http.MethodGet, "/rid", nil)
	req.Header.Set("X-Request-ID", "client-req-12345")
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if got := rec.Header().Get("X-Request-ID"); got != "client-req-12345" {
		t.Errorf("X-Request-ID = %q, want client-req-12345", got)
	}

	// Malformed IDs (too short / illegal characters) are replaced.
	for _, bad := range []string{"short", "has spaces in it", strings.Repeat("a", 65)} {
		req = httptest.NewRequest(http.MethodGet, "/rid", nil)
		req.Header.Set("X-Request-ID", bad)
		rec = httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		if got := rec.Header().Get("X-Request-ID"); got == bad || got == "" {
			t.Errorf("malformed X-Request-ID %q was accepted (got %q)", bad, got)
		}
	}
}

func TestWriteErrorEnvelope(t *testing.T) {
	e := newTestEngine()
	e.GET("/validation", func(c *gin.Context) {
		WriteError(c, apperr.Validation("request validation failed",
			apperr.Detail{Field: "email", Issue: "must be a valid email address"}))
	})
	e.GET("/unknown", func(c *gin.Context) {
		WriteError(c, errors.New("pq: password authentication failed for user secret"))
	})

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/validation", nil))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422", rec.Code)
	}
	body := decodeErrorBody(t, rec)
	if body.Error.Code != "validation_error" || body.Error.Message != "request validation failed" {
		t.Errorf("unexpected error body: %+v", body.Error)
	}
	if len(body.Error.Details) != 1 || body.Error.Details[0].Field != "email" {
		t.Errorf("unexpected details: %+v", body.Error.Details)
	}
	if body.Error.RequestID == "" || body.Error.RequestID != rec.Header().Get("X-Request-ID") {
		t.Errorf("request id mismatch: body=%q header=%q", body.Error.RequestID, rec.Header().Get("X-Request-ID"))
	}

	// Unknown errors must never leak their cause or internal details.
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/unknown", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "pq:") || strings.Contains(rec.Body.String(), "secret") || strings.Contains(rec.Body.String(), "password") {
		t.Errorf("internal error details leaked to client: %s", rec.Body.String())
	}
	body = decodeErrorBody(t, rec)
	if body.Error.Code != "internal_error" {
		t.Errorf("code = %q, want internal_error", body.Error.Code)
	}
}

func TestRecoveryMiddleware(t *testing.T) {
	e := newTestEngine()
	e.GET("/panic", func(c *gin.Context) { panic("boom with secrets") })

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/panic", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "boom with secrets") {
		t.Errorf("panic value leaked: %s", rec.Body.String())
	}
	if body := decodeErrorBody(t, rec); body.Error.Code != "internal_error" {
		t.Errorf("code = %q, want internal_error", body.Error.Code)
	}
}

func TestMaxBodyMiddleware(t *testing.T) {
	e := newTestEngine()
	e.Use(MaxBody(32))
	e.POST("/upload", func(c *gin.Context) {
		if _, err := io.ReadAll(c.Request.Body); err != nil {
			WriteError(c, err)
			return
		}
		c.Status(http.StatusOK)
	})

	small := httptest.NewRequest(http.MethodPost, "/upload", strings.NewReader("ok"))
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, small)
	if rec.Code != http.StatusOK {
		t.Fatalf("small body status = %d, want 200", rec.Code)
	}

	big := httptest.NewRequest(http.MethodPost, "/upload", strings.NewReader(strings.Repeat("x", 4096)))
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, big)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("big body status = %d, want 413", rec.Code)
	}
	if body := decodeErrorBody(t, rec); body.Error.Code != "payload_too_large" {
		t.Errorf("code = %q, want payload_too_large", body.Error.Code)
	}
}

func TestTimeoutMiddleware(t *testing.T) {
	e := newTestEngine()
	e.Use(Timeout(20 * time.Millisecond))
	e.GET("/slow", func(c *gin.Context) {
		select {
		case <-c.Request.Context().Done():
			WriteError(c, c.Request.Context().Err())
		case <-time.After(2 * time.Second):
			c.Status(http.StatusOK)
		}
	})

	rec := httptest.NewRecorder()
	start := time.Now()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/slow", nil))
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("request was not cancelled by the timeout: %v", elapsed)
	}
	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want 504", rec.Code)
	}
	if body := decodeErrorBody(t, rec); body.Error.Code != "timeout" {
		t.Errorf("code = %q, want timeout", body.Error.Code)
	}
}

func TestAuthAndRequireRole(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tm := auth.NewTokenManager("0123456789abcdef0123456789abcdef", "iss", "aud", 5*time.Minute)
	uid := uuid.New()
	userToken, _, _ := tm.Issue(uid, []string{"user"})
	adminToken, _, _ := tm.Issue(uid, []string{"user", "admin"})

	e := newTestEngine()
	e.GET("/protected", Auth(tm), func(c *gin.Context) {
		p, _ := Principal(c)
		c.JSON(http.StatusOK, gin.H{"user_id": p.UserID.String(), "roles": p.Roles})
	})
	e.GET("/admin", Auth(tm), RequireRole("admin"), func(c *gin.Context) { c.Status(http.StatusOK) })

	cases := []struct {
		name   string
		path   string
		header string
		want   int
	}{
		{"missing header", "/protected", "", http.StatusUnauthorized},
		{"wrong scheme", "/protected", "Basic abc", http.StatusUnauthorized},
		{"garbage token", "/protected", "Bearer not.a.token", http.StatusUnauthorized},
		{"non-admin on admin route", "/admin", "Bearer " + userToken, http.StatusForbidden},
		{"admin on admin route", "/admin", "Bearer " + adminToken, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Errorf("status = %d, want %d; body=%s", rec.Code, tc.want, rec.Body.String())
			}
		})
	}

	req := httptest.NewRequest(http.MethodGet, "/protected", nil)
	req.Header.Set("Authorization", "Bearer "+userToken)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var payload struct {
		UserID string   `json:"user_id"`
		Roles  []string `json:"roles"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if payload.UserID != uid.String() || len(payload.Roles) != 1 || payload.Roles[0] != "user" {
		t.Errorf("unexpected principal: %+v", payload)
	}
}

type stubLimiter struct {
	allow      bool
	remaining  int
	retryAfter time.Duration
}

func (s stubLimiter) Allow(context.Context, string) (bool, int, time.Duration) {
	return s.allow, s.remaining, s.retryAfter
}

func TestRateLimitMiddleware(t *testing.T) {
	e := newTestEngine()
	e.GET("/allowed", RateLimit(stubLimiter{allow: true, remaining: 4}, IPKey), func(c *gin.Context) { c.Status(http.StatusOK) })
	e.GET("/denied", RateLimit(stubLimiter{allow: false, retryAfter: 1500 * time.Millisecond}, IPKey), func(c *gin.Context) { c.Status(http.StatusOK) })

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/allowed", nil))
	if rec.Code != http.StatusOK || rec.Header().Get("X-RateLimit-Remaining") != "4" {
		t.Errorf("allowed request: status=%d remaining=%q", rec.Code, rec.Header().Get("X-RateLimit-Remaining"))
	}

	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/denied", nil))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", rec.Code)
	}
	if got := rec.Header().Get("Retry-After"); got != "2" {
		t.Errorf("Retry-After = %q, want 2 (ceil of 1.5s)", got)
	}
	if body := decodeErrorBody(t, rec); body.Error.Code != "rate_limited" {
		t.Errorf("code = %q, want rate_limited", body.Error.Code)
	}
}

func TestHealthEndpoints(t *testing.T) {
	e := newTestEngine()
	e.GET("/healthz", Healthz())
	e.GET("/readyz", Readyz([]Check{
		{Name: "postgres", Fn: func(context.Context) error { return nil }},
		{Name: "redis", Fn: func(context.Context) error { return errors.New("connection refused") }},
	}, time.Second))

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("healthz status = %d, want 200", rec.Code)
	}

	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("readyz status = %d, want 503", rec.Code)
	}
	var body struct {
		Status string            `json:"status"`
		Checks map[string]string `json:"checks"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Status != "not_ready" || body.Checks["postgres"] != "ok" || body.Checks["redis"] != "unavailable" {
		t.Errorf("unexpected readiness body: %+v", body)
	}
	if strings.Contains(rec.Body.String(), "connection refused") {
		t.Errorf("readiness leaked dependency error: %s", rec.Body.String())
	}
}
