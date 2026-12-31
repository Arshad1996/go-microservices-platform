package identity

import (
	"context"

	"github.com/google/uuid"
)

// Repository is the persistence port for the identity context. Implementations
// must be safe for concurrent use.
type Repository interface {
	// CreateUser inserts the user and its role assignments atomically.
	// It returns ErrEmailTaken when the normalized email already exists.
	CreateUser(ctx context.Context, user *User) error
	// FindUserByEmail looks up a user by case-insensitive email.
	FindUserByEmail(ctx context.Context, email string) (*User, error)
	// FindUserByID loads a user and its roles. Returns ErrNotFound.
	FindUserByID(ctx context.Context, id uuid.UUID) (*User, error)

	// CreateSession stores a new refresh session.
	CreateSession(ctx context.Context, s *Session) error
	// FindSessionByTokenHash loads a session by its hashed refresh token.
	// Returns ErrSessionNotFound.
	FindSessionByTokenHash(ctx context.Context, hash string) (*Session, error)
	// RotateSession atomically revokes oldSessionID (only if still active) and
	// inserts newSession. It returns ErrSessionConflict when the old session
	// was already revoked by a concurrent request.
	RotateSession(ctx context.Context, oldSessionID uuid.UUID, newSession *Session) error
	// RevokeSession revokes one session if active.
	RevokeSession(ctx context.Context, id uuid.UUID) error
	// RevokeFamily revokes every session in a token family (reuse response).
	RevokeFamily(ctx context.Context, familyID uuid.UUID) error
}
