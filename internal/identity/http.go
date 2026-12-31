package identity

import (
	"context"
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/Arshad1996/go-microservices-platform/internal/platform/apperr"
	"github.com/Arshad1996/go-microservices-platform/internal/platform/httpx"
)

// Cache is the subset of the Redis cache used by the profile endpoint.
type Cache interface {
	GetJSON(ctx context.Context, key string, dst any) bool
	SetJSON(ctx context.Context, key string, v any)
}

// Handler exposes identity use cases over HTTP.
type Handler struct {
	svc   *Service
	cache Cache
}

// NewHandler builds the HTTP handler. cache may be nil to disable caching.
func NewHandler(svc *Service, cache Cache) *Handler {
	return &Handler{svc: svc, cache: cache}
}

type registerRequest struct {
	Email       string `json:"email"`
	Password    string `json:"password"`
	DisplayName string `json:"display_name"`
}

type loginRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

type refreshRequest struct {
	RefreshToken string `json:"refresh_token"`
}

// Register handles POST /api/v1/auth/register.
func (h *Handler) Register(c *gin.Context) {
	var req registerRequest
	if err := bindJSON(c, &req); err != nil {
		httpx.WriteError(c, err)
		return
	}
	user, err := h.svc.Register(c.Request.Context(), RegisterInput{
		Email:       req.Email,
		Password:    req.Password,
		DisplayName: req.DisplayName,
	})
	if err != nil {
		httpx.WriteError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"user": user})
}

// Login handles POST /api/v1/auth/login.
func (h *Handler) Login(c *gin.Context) {
	var req loginRequest
	if err := bindJSON(c, &req); err != nil {
		httpx.WriteError(c, err)
		return
	}
	res, err := h.svc.Login(c.Request.Context(), LoginInput{Email: req.Email, Password: req.Password})
	if err != nil {
		httpx.WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"user": res.User, "tokens": res.Tokens})
}

// Refresh handles POST /api/v1/auth/refresh.
func (h *Handler) Refresh(c *gin.Context) {
	var req refreshRequest
	if err := bindJSON(c, &req); err != nil {
		httpx.WriteError(c, err)
		return
	}
	tokens, err := h.svc.Refresh(c.Request.Context(), req.RefreshToken)
	if err != nil {
		httpx.WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"tokens": tokens})
}

// Logout handles POST /api/v1/auth/logout (authenticated).
func (h *Handler) Logout(c *gin.Context) {
	p, ok := httpx.MustPrincipal(c)
	if !ok {
		return
	}
	var req refreshRequest
	if err := bindJSON(c, &req); err != nil {
		httpx.WriteError(c, err)
		return
	}
	if err := h.svc.Logout(c.Request.Context(), p.UserID, req.RefreshToken); err != nil {
		httpx.WriteError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

// Me handles GET /api/v1/users/me. Responses are cached in Redis per user for
// the configured TTL; profile data is read-mostly in this scope.
func (h *Handler) Me(c *gin.Context) {
	p, ok := httpx.MustPrincipal(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	key := "user:me:" + p.UserID.String()

	var cached User
	if h.cache != nil && h.cache.GetJSON(ctx, key, &cached) {
		c.JSON(http.StatusOK, gin.H{"user": &cached})
		return
	}

	user, err := h.svc.Me(ctx, p.UserID)
	if err != nil {
		httpx.WriteError(c, err)
		return
	}
	if h.cache != nil {
		h.cache.SetJSON(ctx, key, user)
	}
	c.JSON(http.StatusOK, gin.H{"user": user})
}

// bindJSON decodes the request body, mapping decoding failures to safe errors.
// Oversized bodies are reported as 413 by httpx.WriteError.
func bindJSON(c *gin.Context, dst any) error {
	if err := c.ShouldBindJSON(dst); err != nil {
		var maxBytes *http.MaxBytesError
		if errors.As(err, &maxBytes) {
			return apperr.PayloadTooLarge()
		}
		return apperr.BadRequest("request body must be valid JSON")
	}
	return nil
}
