//go:build integration

package identity

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Arshad1996/go-microservices-platform/internal/platform/database"
	"github.com/Arshad1996/go-microservices-platform/migrations"
)

// setupIntegration connects to TEST_DATABASE_URL, applies migrations and
// returns a repository backed by real PostgreSQL. Without TEST_DATABASE_URL the
// test is skipped so the default unit-test run never needs Docker.
func setupIntegration(t *testing.T) (*pgxpool.Pool, *PostgresRepository) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set; skipping PostgreSQL integration test")
	}
	ctx := context.Background()
	if err := database.Migrate(ctx, dsn, migrations.FS, nil); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	pool, err := database.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool, NewPostgresRepository(pool)
}

func TestPostgresUserAndSessionLifecycle(t *testing.T) {
	pool, repo := setupIntegration(t)
	ctx := context.Background()

	user := &User{
		ID:           uuid.New(),
		Email:        "it-" + uuid.NewString() + "@example.com",
		DisplayName:  "Integration Test",
		PasswordHash: "not-a-real-hash",
		Roles:        []string{RoleUser},
		CreatedAt:    time.Now().UTC().Truncate(time.Microsecond),
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), "DELETE FROM users WHERE id = $1", user.ID)
	})

	if err := repo.CreateUser(ctx, user); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	// Case-insensitive duplicate is rejected by the functional unique index.
	dup := *user
	dup.ID = uuid.New()
	dup.Email = "IT-" + user.Email[3:]
	if err := repo.CreateUser(ctx, &dup); !errors.Is(err, ErrEmailTaken) {
		t.Fatalf("duplicate CreateUser error = %v, want ErrEmailTaken", err)
	}

	// Lookup by email is case-insensitive and returns roles.
	byEmail, err := repo.FindUserByEmail(ctx, "IT-"+user.Email[3:])
	if err != nil {
		t.Fatalf("FindUserByEmail: %v", err)
	}
	if byEmail.ID != user.ID || len(byEmail.Roles) != 1 || byEmail.Roles[0] != RoleUser {
		t.Errorf("unexpected user by email: %+v", byEmail)
	}
	byID, err := repo.FindUserByID(ctx, user.ID)
	if err != nil || byID.Email != user.Email {
		t.Errorf("FindUserByID = (%+v, %v)", byID, err)
	}
	if _, err := repo.FindUserByID(ctx, uuid.New()); !errors.Is(err, ErrNotFound) {
		t.Errorf("FindUserByID unknown error = %v, want ErrNotFound", err)
	}
	if _, err := repo.FindUserByEmail(ctx, "missing-"+user.Email); !errors.Is(err, ErrNotFound) {
		t.Errorf("FindUserByEmail unknown error = %v, want ErrNotFound", err)
	}

	// Sessions: create, rotate, reuse conflict, family revocation.
	now := time.Now().UTC().Truncate(time.Microsecond)
	familyID := uuid.New()
	first := &Session{
		ID: uuid.New(), UserID: user.ID, FamilyID: familyID,
		TokenHash: "hash-1-" + uuid.NewString(), ExpiresAt: now.Add(time.Hour), CreatedAt: now,
	}
	if err := repo.CreateSession(ctx, first); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	got, err := repo.FindSessionByTokenHash(ctx, first.TokenHash)
	if err != nil || got.ID != first.ID || got.FamilyID != familyID || got.RevokedAt != nil {
		t.Fatalf("FindSessionByTokenHash = (%+v, %v)", got, err)
	}
	if _, err := repo.FindSessionByTokenHash(ctx, "no-such-hash"); !errors.Is(err, ErrSessionNotFound) {
		t.Errorf("unknown session error = %v, want ErrSessionNotFound", err)
	}

	second := &Session{
		ID: uuid.New(), UserID: user.ID, FamilyID: familyID,
		TokenHash: "hash-2-" + uuid.NewString(), ExpiresAt: now.Add(2 * time.Hour), CreatedAt: now,
	}
	if err := repo.RotateSession(ctx, first.ID, second); err != nil {
		t.Fatalf("RotateSession: %v", err)
	}
	old, err := repo.FindSessionByTokenHash(ctx, first.TokenHash)
	if err != nil {
		t.Fatalf("find rotated session: %v", err)
	}
	if old.RevokedAt == nil || old.ReplacedBy == nil || *old.ReplacedBy != second.ID {
		t.Errorf("old session not marked replaced: %+v", old)
	}
	// A concurrent rotation of an already-revoked session must conflict.
	third := &Session{
		ID: uuid.New(), UserID: user.ID, FamilyID: familyID,
		TokenHash: "hash-3-" + uuid.NewString(), ExpiresAt: now.Add(2 * time.Hour), CreatedAt: now,
	}
	if err := repo.RotateSession(ctx, first.ID, third); !errors.Is(err, ErrSessionConflict) {
		t.Errorf("second rotation error = %v, want ErrSessionConflict", err)
	}

	// Family revocation revokes the active descendant session.
	if err := repo.RevokeFamily(ctx, familyID); err != nil {
		t.Fatalf("RevokeFamily: %v", err)
	}
	descendant, err := repo.FindSessionByTokenHash(ctx, second.TokenHash)
	if err != nil {
		t.Fatalf("find descendant: %v", err)
	}
	if descendant.RevokedAt == nil {
		t.Error("family revocation did not revoke the descendant session")
	}
	// Revoking an unknown session is a no-op.
	if err := repo.RevokeSession(ctx, uuid.New()); err != nil {
		t.Errorf("RevokeSession unknown id: %v", err)
	}
}
