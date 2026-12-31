// Package apperr defines the application error type used across contexts and
// the HTTP layer. It carries a stable machine-readable code, a safe message
// and an optional list of field-level details; internal causes are never
// serialized to clients.
package apperr

import (
	"errors"
	"fmt"
	"net/http"
)

// Detail describes a single field-level validation problem.
type Detail struct {
	Field string `json:"field"`
	Issue string `json:"issue"`
}

// Error is a safe, classifyable application error.
type Error struct {
	Status  int
	Code    string
	Message string
	Details []Detail
	Cause   error
}

func (e *Error) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("%s: %s: %v", e.Code, e.Message, e.Cause)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// Unwrap exposes the internal cause to errors.Is/As.
func (e *Error) Unwrap() error { return e.Cause }

// WithCause attaches an internal cause for logging without exposing it.
func (e *Error) WithCause(err error) *Error {
	c := *e
	c.Cause = err
	return &c
}

// New builds an application error.
func New(status int, code, message string) *Error {
	return &Error{Status: status, Code: code, Message: message}
}

// BadRequest is a 400 for malformed input such as invalid JSON.
func BadRequest(message string) *Error {
	return New(http.StatusBadRequest, "bad_request", message)
}

// Validation is a 422 with field details.
func Validation(message string, details ...Detail) *Error {
	return &Error{Status: http.StatusUnprocessableEntity, Code: "validation_error", Message: message, Details: details}
}

// Unauthorized is a 401 for missing or invalid credentials/tokens.
func Unauthorized(message string) *Error {
	return New(http.StatusUnauthorized, "unauthorized", message)
}

// InvalidCredentials is a generic login failure that does not reveal which
// field was wrong.
func InvalidCredentials() *Error {
	return New(http.StatusUnauthorized, "invalid_credentials", "invalid email or password")
}

// Forbidden is a 403 for authenticated but not permitted callers.
func Forbidden(message string) *Error {
	return New(http.StatusForbidden, "forbidden", message)
}

// NotFound is a 404 that does not reveal whether a resource exists elsewhere.
func NotFound(message string) *Error {
	return New(http.StatusNotFound, "not_found", message)
}

// Conflict is a 409 with a caller-supplied stable code.
func Conflict(code, message string) *Error {
	return New(http.StatusConflict, code, message)
}

// PayloadTooLarge is a 413.
func PayloadTooLarge() *Error {
	return New(http.StatusRequestEntityTooLarge, "payload_too_large", "request body is too large")
}

// TooManyRequests is a 429.
func TooManyRequests() *Error {
	return New(http.StatusTooManyRequests, "rate_limited", "too many requests; slow down and retry later")
}

// Internal is a 500 that hides the cause from clients.
func Internal(cause error) *Error {
	return &Error{Status: http.StatusInternalServerError, Code: "internal_error", Message: "an unexpected error occurred", Cause: cause}
}

// Unavailable is a 503.
func Unavailable(message string) *Error {
	return New(http.StatusServiceUnavailable, "service_unavailable", message)
}

// Timeout is a 504.
func Timeout() *Error {
	return New(http.StatusGatewayTimeout, "timeout", "the request took too long to process")
}

// From converts any error into an *Error. Unknown errors become a generic 500
// so internal details never leak to clients.
func From(err error) *Error {
	if err == nil {
		return nil
	}
	var appErr *Error
	if errors.As(err, &appErr) {
		return appErr
	}
	return Internal(err)
}
