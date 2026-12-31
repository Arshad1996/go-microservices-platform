package httpx

import (
	"context"
	"io"
	"log/slog"
	"math"
	"net/http"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/Arshad1996/go-microservices-platform/internal/platform/auth"
)

var requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)

// WithLogger attaches the process logger to the request context.
func WithLogger(logger *slog.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Set(ctxLoggerKey, logger)
		c.Next()
	}
}

// RequestID accepts a well-formed caller-supplied X-Request-ID or generates a
// new one, and echoes it back on every response.
func RequestID() gin.HandlerFunc {
	return func(c *gin.Context) {
		id := c.GetHeader("X-Request-ID")
		if !requestIDPattern.MatchString(id) {
			id = uuid.NewString()
		}
		c.Set(ctxRequestIDKey, id)
		c.Writer.Header().Set("X-Request-ID", id)
		c.Next()
	}
}

// SecurityHeaders adds conservative headers appropriate for a JSON API.
func SecurityHeaders() gin.HandlerFunc {
	return func(c *gin.Context) {
		h := c.Writer.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		c.Next()
	}
}

// Recovery converts panics into the standard 500 envelope without leaking
// stack traces or request bodies to the client.
func Recovery(logger *slog.Logger) gin.HandlerFunc {
	// gin's default recovery writer prints the stack to stderr; we discard that
	// and emit a single structured log line with the stack instead.
	return gin.CustomRecoveryWithWriter(io.Discard, func(c *gin.Context, recovered any) {
		logger.Error("panic recovered",
			"request_id", RequestIDFrom(c),
			"panic", recovered,
			"stack", string(debug.Stack()))
		WriteError(c, apperrInternalPanic())
	})
}

// Timeout derives a per-request deadline. Handlers pass the request context to
// every dependency, so an expired deadline cancels in-flight work and maps to
// a 504 timeout envelope.
func Timeout(d time.Duration) gin.HandlerFunc {
	return func(c *gin.Context) {
		if d <= 0 {
			c.Next()
			return
		}
		ctx, cancel := context.WithTimeout(c.Request.Context(), d)
		defer cancel()
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}

// MaxBody caps the request body size. Oversized bodies surface as 413.
func MaxBody(limit int64) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Body != nil {
			c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, limit)
		}
		c.Next()
	}
}

// AccessLog emits one structured line per request. Request bodies, query
// strings and credentials are never logged.
func AccessLog(logger *slog.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()
		route := c.FullPath()
		latency := time.Since(start)

		attrs := []any{
			"request_id", RequestIDFrom(c),
			"method", c.Request.Method,
			"path", c.Request.URL.Path,
			"route", route,
			"status", c.Writer.Status(),
			"latency_ms", float64(latency.Microseconds()) / 1000.0,
			"client_ip", c.ClientIP(),
		}
		if p, ok := Principal(c); ok {
			attrs = append(attrs, "user_id", p.UserID.String())
		}
		if c.Request.URL.Path == "/healthz" || c.Request.URL.Path == "/readyz" || c.Request.URL.Path == "/metrics" {
			logger.Debug("request completed", attrs...)
			return
		}
		if c.Writer.Status() >= 500 {
			logger.Error("request completed", attrs...)
			return
		}
		logger.Info("request completed", attrs...)
	}
}

// TokenVerifier verifies an access token and returns the caller principal.
type TokenVerifier interface {
	Verify(raw string) (auth.Principal, error)
}

// Auth requires a valid Bearer access token. Missing, malformed or expired
// tokens are rejected with the standard 401 envelope.
func Auth(v TokenVerifier) gin.HandlerFunc {
	return func(c *gin.Context) {
		header := c.GetHeader("Authorization")
		parts := strings.SplitN(header, " ", 2)
		if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") || strings.TrimSpace(parts[1]) == "" {
			WriteError(c, auth.ErrMissingToken)
			return
		}
		principal, err := v.Verify(strings.TrimSpace(parts[1]))
		if err != nil {
			WriteError(c, auth.ErrInvalidToken)
			return
		}
		SetPrincipal(c, principal)
		c.Next()
	}
}

// RequireRole enforces that the authenticated caller holds at least one of the
// listed roles. It is deny-by-default: empty role lists reject everyone.
func RequireRole(roles ...string) gin.HandlerFunc {
	allowed := make(map[string]struct{}, len(roles))
	for _, r := range roles {
		allowed[r] = struct{}{}
	}
	return func(c *gin.Context) {
		p, ok := Principal(c)
		if !ok {
			WriteError(c, auth.ErrMissingToken)
			return
		}
		for _, r := range p.Roles {
			if _, ok := allowed[r]; ok {
				c.Next()
				return
			}
		}
		WriteError(c, forbiddenErr())
	}
}

// RateLimiter is implemented by the Redis-backed fixed-window limiter.
type RateLimiter interface {
	Allow(ctx context.Context, key string) (allowed bool, remaining int, retryAfter time.Duration)
}

// RateLimit middleware rejects requests over the limit with 429 and a
// Retry-After header. The key function selects the bucket (per IP or per user).
func RateLimit(limiter RateLimiter, keyFn func(*gin.Context) string) gin.HandlerFunc {
	return func(c *gin.Context) {
		allowed, remaining, retryAfter := limiter.Allow(c.Request.Context(), keyFn(c))
		c.Writer.Header().Set("X-RateLimit-Remaining", strconv.Itoa(max(remaining, 0)))
		if !allowed {
			secs := int(math.Ceil(retryAfter.Seconds()))
			if secs < 1 {
				secs = 1
			}
			c.Writer.Header().Set("Retry-After", strconv.Itoa(secs))
			WriteError(c, tooManyRequestsErr())
			return
		}
		c.Next()
	}
}

// IPKey buckets unauthenticated traffic by client IP.
func IPKey(c *gin.Context) string { return "ip:" + c.ClientIP() }

// UserKey buckets authenticated traffic by user ID.
func UserKey(c *gin.Context) string {
	if p, ok := Principal(c); ok {
		return "user:" + p.UserID.String()
	}
	return IPKey(c)
}
