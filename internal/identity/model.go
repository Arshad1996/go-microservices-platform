// Package identity is the identity/authentication bounded context: users,
// roles, credentials and rotating refresh sessions. It exposes explicit
// interfaces so other contexts never reach into its persistence.
package identity

import (
	"errors"
	"time"

	"github.com/google/uuid"
)

// Domain errors. Handlers translate these into safe HTTP errors.
var (
	ErrNotFound        = errors.New("identity: not found")
	ErrEmailTaken      = errors.New("identity: email already registered")
	ErrSessionNotFound = errors.New("identity: session not found")
	ErrSessionConflict = errors.New("identity: session was revoked concurrently")
)

// Role names seeded by the migrations.
const (
	RoleAdmin = "admin"
	RoleUser  = "user"
)

// User is an authenticated account. PasswordHash is never serialized.
type User struct {
	ID           uuid.UUID `json:"id"`
	Email        string    `json:"email"`
	DisplayName  string    `json:"display_name"`
	PasswordHash string    `json:"-"`
	Roles        []string  `json:"roles"`
	CreatedAt    time.Time `json:"created_at"`
}

// Session is one refresh-token record. Only the token hash is stored.
type Session struct {
	ID         uuid.UUID
	UserID     uuid.UUID
	FamilyID   uuid.UUID
	TokenHash  string
	ExpiresAt  time.Time
	RevokedAt  *time.Time
	ReplacedBy *uuid.UUID
	CreatedAt  time.Time
}

// TokenPair is returned by login and refresh. ExpiresIn values are seconds.
type TokenPair struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	TokenType        string `json:"token_type"`
	ExpiresIn        int64  `json:"expires_in"`
	RefreshExpiresIn int64  `json:"refresh_expires_in"`
}

// RegisterInput is the use-case input for account creation.
type RegisterInput struct {
	Email       string
	Password    string
	DisplayName string
}

// LoginInput is the use-case input for login.
type LoginInput struct {
	Email    string
	Password string
}

// AuthResult bundles the authenticated user and freshly issued tokens.
type AuthResult struct {
	User   *User
	Tokens TokenPair
}
