// Package server composes the HTTP router: the API gateway middleware chain
// (request IDs, logging, recovery, body limits, timeouts, security headers,
// metrics, tracing) and the public routes of each bounded context. In this
// milestone the gateway is an in-process composition layer; extracting it into
// its own deployable is a documented future step (see ADR-0001).
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/contrib/instrumentation/github.com/gin-gonic/gin/otelgin"

	"github.com/Arshad1996/go-microservices-platform/internal/identity"
	"github.com/Arshad1996/go-microservices-platform/internal/orders"
	"github.com/Arshad1996/go-microservices-platform/internal/platform/apperr"
	"github.com/Arshad1996/go-microservices-platform/internal/platform/config"
	"github.com/Arshad1996/go-microservices-platform/internal/platform/httpx"
)

// Dependencies are everything the router needs. They are explicit so tests can
// assemble the same router with fakes.
type Dependencies struct {
	Config        *config.Config
	Logger        *slog.Logger
	TokenVerifier httpx.TokenVerifier
	Identity      *identity.Handler
	Orders        *orders.Handler
	AuthLimiter   httpx.RateLimiter
	APILimiter    httpx.RateLimiter
	Readiness     []httpx.Check
	Prometheus    http.Handler
}

// NewRouter builds the gin engine with the full middleware chain and routes.
func NewRouter(deps Dependencies) *gin.Engine {
	if deps.Config.Env == "production" {
		gin.SetMode(gin.ReleaseMode)
	} else {
		gin.SetMode(gin.TestMode)
	}
	if deps.Logger == nil {
		deps.Logger = slog.Default()
	}

	r := gin.New()
	r.HandleMethodNotAllowed = true
	// Do not trust X-Forwarded-For from arbitrary clients; the gateway sits
	// behind a known proxy only in deployments that configure one explicitly.
	_ = r.SetTrustedProxies(nil)

	r.Use(httpx.WithLogger(deps.Logger))
	r.Use(httpx.RequestID())
	r.Use(otelgin.Middleware(deps.Config.OTel.ServiceName, otelgin.WithFilter(func(req *http.Request) bool {
		switch req.URL.Path {
		case "/healthz", "/readyz", "/metrics":
			return false
		}
		return true
	})))
	r.Use(httpx.Metrics())
	r.Use(httpx.SecurityHeaders())
	r.Use(httpx.AccessLog(deps.Logger))
	r.Use(httpx.Recovery(deps.Logger))
	r.Use(httpx.MaxBody(deps.Config.HTTP.MaxBodyBytes))
	r.Use(httpx.Timeout(deps.Config.HTTP.RequestTimeout))

	r.NoRoute(func(c *gin.Context) {
		httpx.WriteError(c, apperr.NotFound("route not found"))
	})
	r.NoMethod(func(c *gin.Context) {
		httpx.WriteError(c, apperr.New(http.StatusMethodNotAllowed, "method_not_allowed", "method is not allowed for this route"))
	})

	// Operational endpoints. They are intentionally outside /api/v1 so they can
	// be exposed to infrastructure without exposing business routes.
	r.GET("/healthz", httpx.Healthz())
	r.GET("/readyz", httpx.Readyz(deps.Readiness, 2*time.Second))
	if deps.Prometheus != nil {
		r.GET("/metrics", gin.WrapH(deps.Prometheus))
	}

	v1 := r.Group("/api/v1")

	// Unauthenticated auth endpoints: throttled per client IP.
	authGroup := v1.Group("/auth")
	authGroup.Use(httpx.RateLimit(deps.AuthLimiter, httpx.IPKey))
	authGroup.POST("/register", deps.Identity.Register)
	authGroup.POST("/login", deps.Identity.Login)
	authGroup.POST("/refresh", deps.Identity.Refresh)

	// Authenticated routes: bearer token first, then throttled per user.
	protected := v1.Group("")
	protected.Use(httpx.Auth(deps.TokenVerifier))
	protected.Use(httpx.RateLimit(deps.APILimiter, httpx.UserKey))
	protected.POST("/auth/logout", deps.Identity.Logout)
	protected.GET("/users/me", deps.Identity.Me)
	protected.POST("/orders", deps.Orders.Create)
	protected.GET("/orders", deps.Orders.List)
	protected.GET("/orders/:id", deps.Orders.Get)

	return r
}

// Run serves handler until ctx is cancelled, then drains within the configured
// shutdown timeout.
func Run(ctx context.Context, handler http.Handler, cfg config.HTTP, logger *slog.Logger) error {
	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           handler,
		ReadTimeout:       cfg.ReadTimeout,
		ReadHeaderTimeout: cfg.ReadTimeout,
		WriteTimeout:      cfg.WriteTimeout,
		IdleTimeout:       cfg.IdleTimeout,
		MaxHeaderBytes:    1 << 20,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("http server listening", "addr", cfg.Addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case <-ctx.Done():
		logger.Info("shutting down http server")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("http server shutdown: %w", err)
		}
		return nil
	case err := <-errCh:
		if err != nil {
			return fmt.Errorf("http server: %w", err)
		}
		return nil
	}
}
