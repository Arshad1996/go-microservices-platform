// Package httpx contains the HTTP plumbing shared by every bounded context:
// consistent error envelopes, middleware and health endpoints.
package httpx

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/Arshad1996/go-microservices-platform/internal/platform/apperr"
)

// ErrorBody is the single error envelope returned for every failed request.
type ErrorBody struct {
	Error ErrorDetail `json:"error"`
}

// ErrorDetail carries a stable code, a safe message and optional field details.
type ErrorDetail struct {
	Code      string          `json:"code"`
	Message   string          `json:"message"`
	Details   []apperr.Detail `json:"details,omitempty"`
	RequestID string          `json:"request_id,omitempty"`
}

// WriteError renders err as the standard envelope and aborts the handler chain.
// Internal causes of 5xx errors are logged with the request ID, never returned.
func WriteError(c *gin.Context, err error) {
	appErr := classify(c, err)

	if appErr.Status >= 500 && appErr.Cause != nil {
		logger(c).Error("request failed",
			"request_id", RequestIDFrom(c),
			"code", appErr.Code,
			"status", appErr.Status,
			"error", appErr.Cause.Error(),
		)
	}

	c.AbortWithStatusJSON(appErr.Status, ErrorBody{Error: ErrorDetail{
		Code:      appErr.Code,
		Message:   appErr.Message,
		Details:   appErr.Details,
		RequestID: RequestIDFrom(c),
	}})
}

// classify maps unknown errors to a generic internal error and recognises
// transport-level failures such as oversized bodies and expired deadlines.
func classify(c *gin.Context, err error) *apperr.Error {
	if err == nil {
		return apperr.Internal(errors.New("nil error"))
	}
	var maxBytes *http.MaxBytesError
	if errors.As(err, &maxBytes) {
		return apperr.PayloadTooLarge()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return apperr.Timeout()
	}
	if errors.Is(err, context.Canceled) && c.Request != nil && c.Request.Context().Err() != nil {
		return apperr.Timeout()
	}
	appErr := apperr.From(err)
	return appErr
}

func apperrInternalPanic() *apperr.Error {
	return apperr.Internal(errors.New("handler panic"))
}

func forbiddenErr() *apperr.Error {
	return apperr.Forbidden("you do not have permission to perform this action")
}

func tooManyRequestsErr() *apperr.Error {
	return apperr.TooManyRequests()
}

func logger(c *gin.Context) *slog.Logger {
	if v, ok := c.Get(ctxLoggerKey); ok {
		if l, ok := v.(*slog.Logger); ok && l != nil {
			return l
		}
	}
	return slog.Default()
}
