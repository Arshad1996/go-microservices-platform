// Package auth provides access-token signing/verification, password hashing
// and opaque refresh-token helpers. It never implements cryptographic
// primitives itself; it only composes maintained libraries.
package auth

import (
	"errors"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/Arshad1996/go-microservices-platform/internal/platform/apperr"
)

// ErrMissingToken is returned when a protected endpoint is called without a
// Bearer token.
var ErrMissingToken = apperr.Unauthorized("authentication is required")

// ErrInvalidToken is returned when the access token fails verification. The
// message deliberately stays generic.
var ErrInvalidToken = apperr.Unauthorized("invalid or expired access token")

// ErrInvalidCredentials is returned for any failed login.
var ErrInvalidCredentials = apperr.InvalidCredentials()

// ErrReuseDetected is returned when a rotated refresh token is presented again.
var ErrReuseDetected = apperr.New(401, "refresh_token_reused", "refresh token is no longer valid; please sign in again")

var (
	// ErrTokenSignature wraps signature/format failures for logs.
	ErrTokenSignature = errors.New("token signature or format invalid")
	// ErrTokenExpired wraps expiry failures for logs.
	ErrTokenExpired = errors.New("token expired")
)

// Principal is the authenticated caller identity derived from an access token.
type Principal struct {
	UserID uuid.UUID
	Roles  []string
}

// Claims is the access-token payload.
type Claims struct {
	Roles []string `json:"roles,omitempty"`
	jwt.RegisteredClaims
}

// TokenManager issues and verifies HMAC-SHA256 access tokens.
type TokenManager struct {
	secret    []byte
	issuer    string
	audience  string
	accessTTL time.Duration
	now       func() time.Time
}

// NewTokenManager builds a manager. OpenTelemetry-style clock injection is
// available through WithClock for tests.
func NewTokenManager(secret, issuer, audience string, accessTTL time.Duration) *TokenManager {
	return &TokenManager{
		secret:    []byte(secret),
		issuer:    issuer,
		audience:  audience,
		accessTTL: accessTTL,
		now:       time.Now,
	}
}

// WithClock overrides the time source (tests only).
func (m *TokenManager) WithClock(now func() time.Time) *TokenManager {
	m.now = now
	return m
}

// Issue signs a short-lived access token for the user.
func (m *TokenManager) Issue(userID uuid.UUID, roles []string) (string, time.Time, error) {
	now := m.now().UTC()
	expires := now.Add(m.accessTTL)
	claims := Claims{
		Roles: roles,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    m.issuer,
			Subject:   userID.String(),
			Audience:  jwt.ClaimStrings{m.audience},
			ExpiresAt: jwt.NewNumericDate(expires),
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			ID:        uuid.NewString(),
		},
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	signed, err := token.SignedString(m.secret)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("sign access token: %w", err)
	}
	return signed, expires, nil
}

// Verify parses and validates an access token, enforcing the algorithm,
// issuer, audience and expiry.
func (m *TokenManager) Verify(raw string) (Principal, error) {
	claims := &Claims{}
	_, err := jwt.ParseWithClaims(raw, claims,
		func(t *jwt.Token) (any, error) {
			if t.Method != jwt.SigningMethodHS256 {
				return nil, fmt.Errorf("unexpected signing method %q", t.Method.Alg())
			}
			return m.secret, nil
		},
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		jwt.WithIssuer(m.issuer),
		jwt.WithAudience(m.audience),
		jwt.WithExpirationRequired(),
		jwt.WithIssuedAt(),
		jwt.WithTimeFunc(m.now),
		jwt.WithLeeway(15*time.Second),
	)
	if err != nil {
		if errors.Is(err, jwt.ErrTokenExpired) {
			return Principal{}, fmt.Errorf("%w: %w", ErrInvalidToken, ErrTokenExpired)
		}
		return Principal{}, fmt.Errorf("%w: %v", ErrInvalidToken, err)
	}
	userID, err := uuid.Parse(claims.Subject)
	if err != nil {
		return Principal{}, fmt.Errorf("%w: subject is not a uuid", ErrInvalidToken)
	}
	roles := make([]string, len(claims.Roles))
	copy(roles, claims.Roles)
	return Principal{UserID: userID, Roles: roles}, nil
}
