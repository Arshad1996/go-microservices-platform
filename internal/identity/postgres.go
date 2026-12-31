package identity

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PostgresRepository is the pgx implementation of Repository.
type PostgresRepository struct {
	pool *pgxpool.Pool
}

// NewPostgresRepository builds the repository over a pgx pool.
func NewPostgresRepository(pool *pgxpool.Pool) *PostgresRepository {
	return &PostgresRepository{pool: pool}
}

// CreateUser inserts the user and role assignments in one transaction.
func (r *PostgresRepository) CreateUser(ctx context.Context, u *User) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin create user: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	_, err = tx.Exec(ctx,
		`INSERT INTO users (id, email, display_name, password_hash, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $5)`,
		u.ID, u.Email, u.DisplayName, u.PasswordHash, u.CreatedAt)
	if err != nil {
		if isUniqueViolation(err) {
			return ErrEmailTaken
		}
		return fmt.Errorf("insert user: %w", err)
	}
	for _, role := range u.Roles {
		tag, err := tx.Exec(ctx,
			`INSERT INTO user_roles (user_id, role_id)
			 SELECT $1, id FROM roles WHERE name = $2`, u.ID, role)
		if err != nil {
			return fmt.Errorf("assign role %q: %w", role, err)
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("assign role %q: role is not seeded", role)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit create user: %w", err)
	}
	return nil
}

// FindUserByEmail loads a user by case-insensitive email.
func (r *PostgresRepository) FindUserByEmail(ctx context.Context, email string) (*User, error) {
	return r.findUser(ctx, `WHERE lower(u.email) = lower($1)`, email)
}

// FindUserByID loads a user and roles by id.
func (r *PostgresRepository) FindUserByID(ctx context.Context, id uuid.UUID) (*User, error) {
	return r.findUser(ctx, `WHERE u.id = $1`, id)
}

func (r *PostgresRepository) findUser(ctx context.Context, where string, arg any) (*User, error) {
	row := r.pool.QueryRow(ctx,
		`SELECT u.id, u.email, u.display_name, u.password_hash, u.created_at
		 FROM users u `+where, arg)
	var u User
	if err := row.Scan(&u.ID, &u.Email, &u.DisplayName, &u.PasswordHash, &u.CreatedAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("find user: %w", err)
	}
	roles, err := r.rolesFor(ctx, u.ID)
	if err != nil {
		return nil, err
	}
	u.Roles = roles
	return &u, nil
}

func (r *PostgresRepository) rolesFor(ctx context.Context, userID uuid.UUID) ([]string, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT ro.name
		 FROM roles ro
		 JOIN user_roles ur ON ur.role_id = ro.id
		 WHERE ur.user_id = $1
		 ORDER BY ro.name`, userID)
	if err != nil {
		return nil, fmt.Errorf("load roles: %w", err)
	}
	defer rows.Close()

	roles := make([]string, 0, 2)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("scan role: %w", err)
		}
		roles = append(roles, name)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate roles: %w", err)
	}
	return roles, nil
}

// CreateSession inserts a refresh session.
func (r *PostgresRepository) CreateSession(ctx context.Context, s *Session) error {
	_, err := r.pool.Exec(ctx,
		`INSERT INTO refresh_sessions (id, user_id, family_id, token_hash, expires_at, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6)`,
		s.ID, s.UserID, s.FamilyID, s.TokenHash, s.ExpiresAt, s.CreatedAt)
	if err != nil {
		return fmt.Errorf("insert refresh session: %w", err)
	}
	return nil
}

// FindSessionByTokenHash loads a session by hashed token.
func (r *PostgresRepository) FindSessionByTokenHash(ctx context.Context, hash string) (*Session, error) {
	row := r.pool.QueryRow(ctx,
		`SELECT id, user_id, family_id, token_hash, expires_at, revoked_at, replaced_by, created_at
		 FROM refresh_sessions WHERE token_hash = $1`, hash)
	var s Session
	if err := row.Scan(&s.ID, &s.UserID, &s.FamilyID, &s.TokenHash, &s.ExpiresAt, &s.RevokedAt, &s.ReplacedBy, &s.CreatedAt); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrSessionNotFound
		}
		return nil, fmt.Errorf("find refresh session: %w", err)
	}
	return &s, nil
}

// RotateSession revokes the old session and inserts the replacement in one
// transaction. The conditional UPDATE makes a concurrent double-use lose the
// race and surface ErrSessionConflict, which triggers reuse handling.
func (r *PostgresRepository) RotateSession(ctx context.Context, oldSessionID uuid.UUID, newSession *Session) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin rotate session: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	tag, err := tx.Exec(ctx,
		`UPDATE refresh_sessions
		 SET revoked_at = now(), replaced_by = $2
		 WHERE id = $1 AND revoked_at IS NULL`, oldSessionID, newSession.ID)
	if err != nil {
		return fmt.Errorf("revoke old session: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrSessionConflict
	}

	_, err = tx.Exec(ctx,
		`INSERT INTO refresh_sessions (id, user_id, family_id, token_hash, expires_at, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6)`,
		newSession.ID, newSession.UserID, newSession.FamilyID, newSession.TokenHash, newSession.ExpiresAt, newSession.CreatedAt)
	if err != nil {
		return fmt.Errorf("insert rotated session: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit rotate session: %w", err)
	}
	return nil
}

// RevokeSession revokes one active session.
func (r *PostgresRepository) RevokeSession(ctx context.Context, id uuid.UUID) error {
	if _, err := r.pool.Exec(ctx,
		`UPDATE refresh_sessions SET revoked_at = now() WHERE id = $1 AND revoked_at IS NULL`, id); err != nil {
		return fmt.Errorf("revoke session: %w", err)
	}
	return nil
}

// RevokeFamily revokes every active session in a family.
func (r *PostgresRepository) RevokeFamily(ctx context.Context, familyID uuid.UUID) error {
	if _, err := r.pool.Exec(ctx,
		`UPDATE refresh_sessions SET revoked_at = now() WHERE family_id = $1 AND revoked_at IS NULL`, familyID); err != nil {
		return fmt.Errorf("revoke session family: %w", err)
	}
	return nil
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// Ensure the pgx time type is referenced (timestamptz scans into time.Time).
var _ = time.Time{}
