package storage

import (
	"context"
	"strings"
	"testing"
)

func TestMigrationsAreNumberedInOrder(t *testing.T) {
	list, err := migrationList()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) == 0 || list[0].name != "0001_accounts.sql" {
		t.Fatalf("migrations %v", list)
	}
}

func TestPostgresMigrations(t *testing.T) {
	ctx := context.Background()
	url := testSchemaURL(t)
	p, err := OpenPostgres(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	// Reopening is a no-op.
	again, err := OpenPostgres(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	again.Close()
	var version int
	must(t, p.Pool().QueryRow(ctx, `SELECT max(version) FROM tubisoft_migrations`).Scan(&version))
	list, _ := migrationList()
	if version != len(list) {
		t.Fatalf("schema version %d, want %d", version, len(list))
	}
	// A database migrated by a newer binary is refused.
	_, err = p.Pool().Exec(ctx, `INSERT INTO tubisoft_migrations (version) VALUES ($1)`, version+1)
	must(t, err)
	if newer, err := OpenPostgres(ctx, url); err == nil || !strings.Contains(err.Error(), "newer") {
		if newer != nil {
			newer.Close()
		}
		t.Fatalf("newer schema accepted: %v", err)
	}
}
