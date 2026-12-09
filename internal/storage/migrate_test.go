package storage

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// In-package: both tests read the embedded migration list.

func TestMigrationsAreNumberedInOrder(t *testing.T) {
	list, err := migrationList()
	require.NoError(t, err)
	require.NotEmpty(t, list, "migrations")
	require.Equal(t, "0001_accounts.sql", list[0].name, "migrations %v", list)
}

func TestPostgresMigrations(t *testing.T) {
	ctx := context.Background()
	url := testSchemaURL(t)
	p, err := OpenPostgres(ctx, url)
	require.NoError(t, err)
	defer p.Close()
	// Reopening is a no-op.
	again, err := OpenPostgres(ctx, url)
	require.NoError(t, err)
	again.Close()
	var version int
	must(t, p.Pool().QueryRow(ctx, `SELECT max(version) FROM tubisoft_migrations`).Scan(&version))
	list, _ := migrationList()
	require.Equal(t, len(list), version, "schema version")
	// A database migrated by a newer binary is refused.
	_, err = p.Pool().Exec(ctx, `INSERT INTO tubisoft_migrations (version) VALUES ($1)`, version+1)
	must(t, err)
	newer, err := OpenPostgres(ctx, url)
	if newer != nil {
		newer.Close()
	}
	require.ErrorContains(t, err, "newer", "newer schema accepted")
}
