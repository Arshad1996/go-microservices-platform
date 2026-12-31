package migrations

import (
	"fmt"
	"io/fs"
	"strings"
	"testing"
)

// requiredTables are the tables the initial migration must create (see
// migrations/00001_init.sql and docs/architecture.md section 7).
var requiredTables = []string{
	"roles",
	"users",
	"user_roles",
	"refresh_sessions",
	"orders",
	"order_items",
	"idempotency_records",
	"outbox_events",
}

// TestEmbeddedMigrations checks the static shape of the embedded migration
// set: sequentially numbered files, goose Up/Down markers and the required
// tables in the initial migration. It needs no database, so it runs as part of
// the ordinary unit test suite.
func TestEmbeddedMigrations(t *testing.T) {
	files, err := fs.Glob(FS, "*.sql")
	if err != nil {
		t.Fatalf("glob embedded migrations: %v", err)
	}
	if len(files) == 0 {
		t.Fatal("no embedded SQL migrations found")
	}

	for i, name := range files {
		prefix, _, hasUnderscore := strings.Cut(name, "_")
		if !hasUnderscore {
			t.Errorf("migration %q does not follow the NNNNN_name.sql pattern", name)
		} else if prefix != fmt.Sprintf("%05d", i+1) {
			t.Errorf("migration %d is %q; want a numeric prefix of %05d (sequential numbering, no gaps)", i+1, name, i+1)
		}
		body, err := FS.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		text := string(body)
		up := strings.Index(text, "-- +goose Up")
		down := strings.Index(text, "-- +goose Down")
		if up == -1 {
			t.Errorf("%s: missing -- +goose Up marker", name)
		}
		if down == -1 {
			t.Errorf("%s: missing -- +goose Down marker", name)
		}
		if up != -1 && down != -1 {
			if down < up {
				t.Errorf("%s: -- +goose Down appears before -- +goose Up", name)
			}
			if strings.TrimSpace(text[down+len("-- +goose Down"):]) == "" {
				t.Errorf("%s: Down section is empty", name)
			}
		}
	}

	initSQL, err := FS.ReadFile("00001_init.sql")
	if err != nil {
		t.Fatalf("read 00001_init.sql: %v", err)
	}
	text := string(initSQL)
	upEnd := strings.Index(text, "-- +goose Down")
	if upEnd == -1 {
		t.Fatal("00001_init.sql has no Down section")
	}
	upSection := text[:upEnd]
	for _, table := range requiredTables {
		if !strings.Contains(upSection, "CREATE TABLE "+table+" (") {
			t.Errorf("00001_init.sql Up section does not create table %q", table)
		}
	}
}
