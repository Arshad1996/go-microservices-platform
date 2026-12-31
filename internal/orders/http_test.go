package orders

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/Arshad1996/go-microservices-platform/internal/platform/auth"
	"github.com/Arshad1996/go-microservices-platform/internal/platform/httpx"
	"github.com/Arshad1996/go-microservices-platform/internal/platform/logging"
)

type ordersTestEnv struct {
	router *gin.Engine
	repo   *fakeOrdersRepo
	svc    *Service
	userID uuid.UUID
	token  string
}

func newOrdersTestEnv(t *testing.T) *ordersTestEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)
	repo := newFakeOrdersRepo()
	svc := newTestOrderService(repo, nil)
	h := NewHandler(svc)
	tm := auth.NewTokenManager("0123456789abcdef0123456789abcdef", "iss", "aud", 15*time.Minute)
	userID := uuid.New()
	token, _, err := tm.Issue(userID, []string{"user"})
	if err != nil {
		t.Fatalf("issue token: %v", err)
	}

	r := gin.New()
	r.Use(httpx.WithLogger(logging.NewForTest()), httpx.RequestID())
	prot := r.Group("/api/v1")
	prot.Use(httpx.Auth(tm))
	prot.POST("/orders", h.Create)
	prot.GET("/orders", h.List)
	prot.GET("/orders/:id", h.Get)

	return &ordersTestEnv{router: r, repo: repo, svc: svc, userID: userID, token: token}
}

func (e *ordersTestEnv) do(method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+e.token)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	return rec
}

const orderBody = `{"currency":"USD","items":[{"sku":"sku-1","name":"Widget","quantity":2,"unit_price_minor":1999}]}`

func TestHTTPCreateGetList(t *testing.T) {
	e := newOrdersTestEnv(t)

	// Without Idempotency-Key: two identical requests create two orders.
	rec := e.do(http.MethodPost, "/api/v1/orders", orderBody, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Idempotent-Replayed") != "" {
		t.Error("first create was marked as replayed")
	}
	var created struct {
		Order Order `json:"order"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if created.Order.TotalMinor != 3998 || created.Order.Status != StatusPending || created.Order.UserID != e.userID {
		t.Errorf("unexpected order: %+v", created.Order)
	}

	// GET by id.
	rec = e.do(http.MethodGet, "/api/v1/orders/"+created.Order.ID.String(), "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get status = %d, body=%s", rec.Code, rec.Body.String())
	}

	// Unknown id -> 404 envelope.
	rec = e.do(http.MethodGet, "/api/v1/orders/"+uuid.New().String(), "", nil)
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown order status = %d, want 404", rec.Code)
	}
	// Malformed id -> 422.
	rec = e.do(http.MethodGet, "/api/v1/orders/not-a-uuid", "", nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("malformed id status = %d, want 422", rec.Code)
	}

	// List.
	rec = e.do(http.MethodGet, "/api/v1/orders?limit=10", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var list struct {
		Orders []Order `json:"orders"`
		Page   Page    `json:"page"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(list.Orders) != 1 || list.Page.HasMore {
		t.Errorf("unexpected list: %+v", list)
	}
	// Non-integer limit -> 422.
	rec = e.do(http.MethodGet, "/api/v1/orders?limit=abc", "", nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("limit=abc status = %d, want 422", rec.Code)
	}
}

func TestHTTPIdempotencyKeyHeaderAndBody(t *testing.T) {
	e := newOrdersTestEnv(t)

	rec := e.do(http.MethodPost, "/api/v1/orders", orderBody, map[string]string{"Idempotency-Key": "order-123"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var first struct {
		Order Order `json:"order"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &first)

	// Retry with the same header replays the stored response.
	rec = e.do(http.MethodPost, "/api/v1/orders", orderBody, map[string]string{"Idempotency-Key": "order-123"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("replay status = %d, want 201", rec.Code)
	}
	if rec.Header().Get("Idempotent-Replayed") != "true" {
		t.Error("replay is missing Idempotent-Replayed header")
	}
	var second struct {
		Order Order `json:"order"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &second)
	if second.Order.ID != first.Order.ID {
		t.Errorf("replay created a different order: %s vs %s", second.Order.ID, first.Order.ID)
	}
	if e.repo.createCalls != 1 {
		t.Errorf("repository createCalls = %d, want 1", e.repo.createCalls)
	}

	// Same key in body only behaves the same.
	body := `{"currency":"USD","idempotency_key":"order-456","items":[{"sku":"sku-1","name":"Widget","quantity":1,"unit_price_minor":100}]}`
	if rec := e.do(http.MethodPost, "/api/v1/orders", body, nil); rec.Code != http.StatusCreated {
		t.Fatalf("body-key create status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if rec := e.do(http.MethodPost, "/api/v1/orders", body, nil); rec.Code != http.StatusCreated || rec.Header().Get("Idempotent-Replayed") != "true" {
		t.Errorf("body-key replay: status=%d replayed=%q", rec.Code, rec.Header().Get("Idempotent-Replayed"))
	}

	// Conflicting header and body keys -> 422.
	conflict := `{"currency":"USD","idempotency_key":"body-key","items":[{"sku":"sku-1","name":"Widget","quantity":1,"unit_price_minor":100}]}`
	rec = e.do(http.MethodPost, "/api/v1/orders", conflict, map[string]string{"Idempotency-Key": "header-key"})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("conflicting keys status = %d, want 422", rec.Code)
	}

	// Same key, changed payload -> 409 idempotency_conflict.
	changed := `{"currency":"USD","items":[{"sku":"sku-1","name":"Widget","quantity":9,"unit_price_minor":1999}]}`
	rec = e.do(http.MethodPost, "/api/v1/orders", changed, map[string]string{"Idempotency-Key": "order-123"})
	if rec.Code != http.StatusConflict {
		t.Fatalf("conflict status = %d, want 409", rec.Code)
	}
	var env httpx.ErrorBody
	_ = json.Unmarshal(rec.Body.Bytes(), &env)
	if env.Error.Code != "idempotency_conflict" {
		t.Errorf("code = %q, want idempotency_conflict", env.Error.Code)
	}
}

func TestHTTPOrderValidationErrors(t *testing.T) {
	e := newOrdersTestEnv(t)

	rec := e.do(http.MethodPost, "/api/v1/orders", `{"currency":"USD","items":[]}`, nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("empty items status = %d, want 422", rec.Code)
	}
	rec = e.do(http.MethodPost, "/api/v1/orders", `{"currency":`, nil)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("malformed JSON status = %d, want 400", rec.Code)
	}

	// No token at all.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/orders", strings.NewReader(orderBody))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated create status = %d, want 401", rec.Code)
	}
}
