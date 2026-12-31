//go:build integration

package migrations_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/Arshad1996/go-microservices-platform/internal/platform/database"
	"github.com/Arshad1996/go-microservices-platform/migrations"
)

// TestMigrateIsIdempotentAndCreatesSchema applies the embedded migrations to
// TEST_DATABASE_URL twice (the second run must be a no-op), then checks that
// every expected table and the seeded roles exist. It is skipped when
// TEST_DATABASE_URL is unset so the default unit-test run never needs Docker.
func TestMigrateIsIdempotentAndCreatesSchema(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set; skipping migration integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// First run applies pending migrations; a second run must succeed without
	// re-applying anything.
	for run := 1; run <= 2; run++ {
		if err := database.Migrate(ctx, dsn, migrations.FS, nil); err != nil {
			t.Fatalf("migrate run %d: %v", run, err)
		}
	}

	pool, err := database.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(pool.Close)

	rows, err := pool.Query(ctx, `
		SELECT table_name
		FROM information_schema.tables
		WHERE table_schema = 'public' AND table_type = 'BASE TABLE'`)
	if err != nil {
		t.Fatalf("list tables: %v", err)
	}
	defer rows.Close()
	present := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan table name: %v", err)
		}
		present[name] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate tables: %v", err)
	}

	for _, table := range []string{
		"roles", "users", "user_roles", "refresh_sessions",
		"orders", "order_items", "idempotency_records", "outbox_events",
	} {
		if !present[table] {
			t.Errorf("table %q was not created by the migration", table)
		}
	}

	// The initial migration seeds the two roles the API depends on.
	roleRows, err := pool.Query(ctx, "SELECT name FROM roles ORDER BY name")
	if err != nil {
		t.Fatalf("query roles: %v", err)
	}
	defer roleRows.Close()
	got := map[string]bool{}
	for roleRows.Next() {
		var name string
		if err := roleRows.Scan(&name); err != nil {
			t.Fatalf("scan role: %v", err)
		}
		got[name] = true
	}
	if err := roleRows.Err(); err != nil {
		t.Fatalf("iterate roles: %v", err)
	}
	for _, role := range []string{"admin", "user"} {
		if !got[role] {
			t.Errorf("seeded role %q is missing", role)
		}
	}

	// goose must have recorded the initial migration exactly once as applied.
	var applied int
	if err := pool.QueryRow(ctx,
		"SELECT count(*) FROM goose_db_version WHERE version_id = 1 AND is_applied").Scan(&applied); err != nil {
		t.Fatalf("query goose_db_version: %v", err)
	}
	if applied != 1 {
		t.Errorf("goose_db_version rows for version 1 = %d, want 1", applied)
	}
}
