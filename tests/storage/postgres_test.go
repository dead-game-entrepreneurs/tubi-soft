package storage_test

import (
	"context"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/storagetest"
)

func TestOpenPostgresKeepsPasswordsOutOfParseErrors(t *testing.T) {
	for _, dsn := range []string{
		"postgres://tubisoft:p/fixture-secret@127.0.0.1/tubisoft",
		"host=127.0.0.1 password =fixture-secret port=notaport",
	} {
		_, err := storage.OpenPostgres(context.Background(), dsn)
		require.ErrorIs(t, err, storage.ErrDatabaseURL, dsn)
		require.NotContains(t, err.Error(), "fixture-secret", dsn)
	}
}

// Compose passes the password as PGPASSWORD, outside the URL, so URL syntax
// characters in it need no escaping.
func TestOpenPostgresReadsPGPASSWORD(t *testing.T) {
	u, err := url.Parse(storagetest.SchemaURL(t))
	require.NoError(t, err)
	password, ok := u.User.Password()
	require.True(t, ok, "TUBISOFT_TEST_DATABASE_URL has no password to move")
	t.Setenv("PGPASSWORD", password)
	u.User = url.User(u.User.Username())
	p, err := storage.OpenPostgres(context.Background(), u.String())
	require.NoError(t, err)
	p.Close()
}
