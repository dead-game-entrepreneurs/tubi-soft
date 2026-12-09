// Package storagetest gives storage tests a disposable PostgreSQL schema.
//
// Tests that use it run only when TUBISOFT_TEST_DATABASE_URL is set, e.g.
// postgres://postgres:secret@127.0.0.1/postgres?sslmode=disable;
// scripts/test-postgres starts a disposable database and sets it.
package storagetest

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// SchemaURL creates a schema that is dropped when the test ends and returns
// the database URL with its search_path set to it. It skips the test when
// TUBISOFT_TEST_DATABASE_URL is not set.
func SchemaURL(t *testing.T) string {
	t.Helper()
	base := os.Getenv("TUBISOFT_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("TUBISOFT_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, base)
	require.NoError(t, err)
	schema := fmt.Sprintf("storage_test_%d", time.Now().UnixNano())
	_, err = conn.Exec(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	t.Cleanup(func() {
		conn.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		conn.Close(ctx)
	})
	u, err := url.Parse(base)
	require.NoError(t, err)
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String()
}
