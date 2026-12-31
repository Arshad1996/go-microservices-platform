package httpx

import (
	"github.com/gin-gonic/gin"

	"github.com/Arshad1996/go-microservices-platform/internal/platform/auth"
)

const (
	ctxLoggerKey    = "platform.logger"
	ctxRequestIDKey = "platform.request_id"
	ctxPrincipalKey = "platform.principal"
)

// RequestIDFrom returns the request ID assigned by the RequestID middleware.
func RequestIDFrom(c *gin.Context) string {
	if v, ok := c.Get(ctxRequestIDKey); ok {
		if id, ok := v.(string); ok {
			return id
		}
	}
	return ""
}

// SetPrincipal stores the authenticated principal for downstream handlers.
func SetPrincipal(c *gin.Context, p auth.Principal) {
	c.Set(ctxPrincipalKey, p)
}

// Principal returns the authenticated principal, if any.
func Principal(c *gin.Context) (auth.Principal, bool) {
	v, ok := c.Get(ctxPrincipalKey)
	if !ok {
		return auth.Principal{}, false
	}
	p, ok := v.(auth.Principal)
	return p, ok
}

// MustPrincipal returns the principal or aborts with 401. It must only be used
// behind the Auth middleware.
func MustPrincipal(c *gin.Context) (auth.Principal, bool) {
	p, ok := Principal(c)
	if !ok {
		WriteError(c, auth.ErrMissingToken)
		return auth.Principal{}, false
	}
	return p, true
}
