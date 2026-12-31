package identity

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/Arshad1996/go-microservices-platform/internal/platform/auth"
	"github.com/Arshad1996/go-microservices-platform/internal/platform/httpx"
	"github.com/Arshad1996/go-microservices-platform/internal/platform/logging"
)

type memCache struct {
	mu   sync.Mutex
	data map[string][]byte
}

func (m *memCache) GetJSON(_ context.Context, key string, dst any) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	raw, ok := m.data[key]
	if !ok {
		return false
	}
	return json.Unmarshal(raw, dst) == nil
}

func (m *memCache) SetJSON(_ context.Context, key string, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[key] = raw
}

func newAuthRouter(t *testing.T) (*gin.Engine, *fakeRepo, *memCache, *auth.TokenManager) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	repo := newFakeRepo()
	svc, tm := newTestService(repo)
	c := &memCache{data: map[string][]byte{}}
	h := NewHandler(svc, c)

	r := gin.New()
	r.Use(httpx.WithLogger(logging.NewForTest()), httpx.RequestID())
	r.POST("/api/v1/auth/register", h.Register)
	r.POST("/api/v1/auth/login", h.Login)
	r.POST("/api/v1/auth/refresh", h.Refresh)
	prot := r.Group("")
	prot.Use(httpx.Auth(tm))
	prot.POST("/api/v1/auth/logout", h.Logout)
	prot.GET("/api/v1/users/me", h.Me)
	return r, repo, c, tm
}

func doReq(r http.Handler, method, path, body, token string) *httptest.ResponseRecorder {
	var reader *strings.Reader
	if body != "" {
		reader = strings.NewReader(body)
	} else {
		reader = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, reader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func decodeBody(t *testing.T, rec *httptest.ResponseRecorder, dst any) {
	t.Helper()
	if err := json.Unmarshal(rec.Body.Bytes(), dst); err != nil {
		t.Fatalf("decode response: %v; body=%s", err, rec.Body.String())
	}
}

func errorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body httpx.ErrorBody
	decodeBody(t, rec, &body)
	return body.Error.Code
}

func TestHTTPRegisterLoginMeFlow(t *testing.T) {
	r, repo, _, _ := newAuthRouter(t)

	rec := doReq(r, http.MethodPost, "/api/v1/auth/register",
		`{"email":"User@Example.com","password":"password123","display_name":"Arshad"}`, "")
	if rec.Code != http.StatusCreated {
		t.Fatalf("register status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "password") {
		t.Errorf("register response leaks password data: %s", rec.Body.String())
	}

	rec = doReq(r, http.MethodPost, "/api/v1/auth/login",
		`{"email":"user@example.com","password":"password123"}`, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("login status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var login struct {
		User   User      `json:"user"`
		Tokens TokenPair `json:"tokens"`
	}
	decodeBody(t, rec, &login)
	if login.User.Email != "user@example.com" || login.Tokens.AccessToken == "" || login.Tokens.RefreshToken == "" {
		t.Fatalf("unexpected login payload: %+v", login)
	}

	rec = doReq(r, http.MethodGet, "/api/v1/users/me", "", login.Tokens.AccessToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("me status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var me struct {
		User User `json:"user"`
	}
	decodeBody(t, rec, &me)
	if me.User.ID != login.User.ID || len(me.User.Roles) != 1 || me.User.Roles[0] != RoleUser {
		t.Errorf("unexpected me payload: %+v", me.User)
	}

	// Second call is served from the cache: the repository is not hit again.
	repo.mu.Lock()
	callsAfterFirst := repo.findByIDCall
	repo.mu.Unlock()
	rec = doReq(r, http.MethodGet, "/api/v1/users/me", "", login.Tokens.AccessToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("second me status = %d", rec.Code)
	}
	repo.mu.Lock()
	callsAfterSecond := repo.findByIDCall
	repo.mu.Unlock()
	if callsAfterFirst != 1 || callsAfterSecond != 1 {
		t.Errorf("profile cache was not used: calls after first=%d after second=%d", callsAfterFirst, callsAfterSecond)
	}
}

func TestHTTPMeRejectsBadTokens(t *testing.T) {
	r, _, _, _ := newAuthRouter(t)

	for _, tc := range []struct{ name, token string }{
		{"no token", ""},
		{"garbage token", "not-a-jwt"},
	} {
		rec := doReq(r, http.MethodGet, "/api/v1/users/me", "", tc.token)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: status = %d, want 401", tc.name, rec.Code)
		}
		if code := errorCode(t, rec); code != "unauthorized" {
			t.Errorf("%s: code = %q, want unauthorized", tc.name, code)
		}
	}
}

func TestHTTPValidationAndAuthErrors(t *testing.T) {
	r, _, _, _ := newAuthRouter(t)

	// Invalid registration input -> 422 with details.
	rec := doReq(r, http.MethodPost, "/api/v1/auth/register", `{"email":"bad","password":"short","display_name":""}`, "")
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422", rec.Code)
	}
	var env httpx.ErrorBody
	decodeBody(t, rec, &env)
	if env.Error.Code != "validation_error" || len(env.Error.Details) != 3 {
		t.Errorf("unexpected validation envelope: %+v", env.Error)
	}

	// Malformed JSON -> 400.
	rec = doReq(r, http.MethodPost, "/api/v1/auth/login", `{"email": `, "")
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "bad_request" {
		t.Errorf("malformed JSON: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Wrong credentials -> generic 401.
	rec = doReq(r, http.MethodPost, "/api/v1/auth/login", `{"email":"nobody@example.com","password":"password123"}`, "")
	if rec.Code != http.StatusUnauthorized || errorCode(t, rec) != "invalid_credentials" {
		t.Errorf("wrong credentials: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Register + login, then invalid refresh token.
	doReq(r, http.MethodPost, "/api/v1/auth/register", `{"email":"u@example.com","password":"password123","display_name":"U"}`, "")
	rec = doReq(r, http.MethodPost, "/api/v1/auth/login", `{"email":"u@example.com","password":"password123"}`, "")
	var login struct {
		Tokens TokenPair `json:"tokens"`
	}
	decodeBody(t, rec, &login)
	rec = doReq(r, http.MethodPost, "/api/v1/auth/refresh", `{"refresh_token":"nope"}`, "")
	if rec.Code != http.StatusUnauthorized || errorCode(t, rec) != "unauthorized" {
		t.Errorf("unknown refresh token: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestHTTPRefreshRotationLogout(t *testing.T) {
	r, _, _, _ := newAuthRouter(t)
	doReq(r, http.MethodPost, "/api/v1/auth/register", `{"email":"u@example.com","password":"password123","display_name":"U"}`, "")
	rec := doReq(r, http.MethodPost, "/api/v1/auth/login", `{"email":"u@example.com","password":"password123"}`, "")
	var login struct {
		Tokens TokenPair `json:"tokens"`
	}
	decodeBody(t, rec, &login)

	// Refresh rotates.
	rec = doReq(r, http.MethodPost, "/api/v1/auth/refresh", `{"refresh_token":"`+login.Tokens.RefreshToken+`"}`, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var refreshed struct {
		Tokens TokenPair `json:"tokens"`
	}
	decodeBody(t, rec, &refreshed)
	if refreshed.Tokens.RefreshToken == login.Tokens.RefreshToken || refreshed.Tokens.AccessToken == "" {
		t.Fatalf("tokens were not rotated: %+v", refreshed.Tokens)
	}

	// Reusing the old refresh token -> 401 refresh_token_reused.
	rec = doReq(r, http.MethodPost, "/api/v1/auth/refresh", `{"refresh_token":"`+login.Tokens.RefreshToken+`"}`, "")
	if rec.Code != http.StatusUnauthorized || errorCode(t, rec) != "refresh_token_reused" {
		t.Errorf("reuse: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// The rotated token is now revoked by reuse detection.
	rec = doReq(r, http.MethodPost, "/api/v1/auth/refresh", `{"refresh_token":"`+refreshed.Tokens.RefreshToken+`"}`, "")
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("family was not revoked: status=%d", rec.Code)
	}

	// Fresh login, then logout with access token + refresh token.
	rec = doReq(r, http.MethodPost, "/api/v1/auth/login", `{"email":"u@example.com","password":"password123"}`, "")
	decodeBody(t, rec, &login)
	rec = doReq(r, http.MethodPost, "/api/v1/auth/logout", `{"refresh_token":"`+login.Tokens.RefreshToken+`"}`, login.Tokens.AccessToken)
	if rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
		t.Fatalf("logout: status=%d body=%q", rec.Code, rec.Body.String())
	}
	rec = doReq(r, http.MethodPost, "/api/v1/auth/refresh", `{"refresh_token":"`+login.Tokens.RefreshToken+`"}`, "")
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("refresh after logout: status=%d, want 401", rec.Code)
	}

	// Logout requires authentication.
	rec = doReq(r, http.MethodPost, "/api/v1/auth/logout", `{"refresh_token":"x"}`, "")
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated logout: status=%d, want 401", rec.Code)
	}
}
