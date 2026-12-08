package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/scrypt"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/storagetest"
)

// The Python service's schema (the Python service's accounts.py) after
// initialize_database and the lazily created social tables.
const (
	legacyAccountsSQL = `CREATE TABLE accounts (name_key TEXT PRIMARY KEY, name TEXT NOT NULL, salt BLOB NOT NULL, password_hash BLOB NOT NULL)`
	timestampsSQL     = `ALTER TABLE accounts ADD COLUMN created_at INTEGER NOT NULL DEFAULT 0;
		ALTER TABLE accounts ADD COLUMN last_login_at INTEGER;
		PRAGMA user_version=1`
	socialSQL = `CREATE TABLE friends (owner TEXT NOT NULL REFERENCES accounts(name_key), friend TEXT NOT NULL REFERENCES accounts(name_key), friend_group TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL, PRIMARY KEY(owner, friend));
		CREATE TABLE ignores (owner TEXT NOT NULL REFERENCES accounts(name_key), ignored TEXT NOT NULL REFERENCES accounts(name_key), created_at INTEGER NOT NULL, PRIMARY KEY(owner, ignored));
		CREATE TABLE countries (name_key TEXT PRIMARY KEY REFERENCES accounts(name_key), country TEXT NOT NULL, updated_at INTEGER NOT NULL)`
)

type fixtureAccount struct {
	key, name, password string
	created             int64
	lastLogin           any
}

// Synthetic fixtures, never deployed accounts. The Cherokee key is Python's
// casefold (capitals kept), which a naive x/text fold would not reproduce.
var fixtureAccounts = []fixtureAccount{
	{"exampleone", "ExampleOne", "fixture-one", 1700000000, int64(1700000500)},
	{"strasse", "Straße", "fixture-pässword", 1700000100, nil},
	{"ᏣᎳᎩ", "ᏣᎳᎩ", "fixture-three", 0, nil}, // created before timestamps: unknown
}

func hash(t *testing.T, password string, salt []byte) []byte {
	sum, err := scrypt.Key([]byte(password), salt, 16384, 8, 1, 32)
	require.NoError(t, err)
	return sum
}

// writeSource builds an account database in the Python schema. With legacy, it
// stops at user_version 0 (no timestamps); social adds the lazily created tables.
func writeSource(t *testing.T, legacy, social bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "accounts.sqlite3")
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	defer db.Close()
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := db.Exec(query, args...)
		require.NoError(t, err, query)
	}
	exec(legacyAccountsSQL)
	if !legacy {
		exec(timestampsSQL)
	}
	for i, a := range fixtureAccounts {
		salt := bytes.Repeat([]byte{byte(i + 1)}, 16)
		if legacy {
			exec(`INSERT INTO accounts VALUES (?, ?, ?, ?)`, a.key, a.name, salt, hash(t, a.password, salt))
		} else {
			exec(`INSERT INTO accounts VALUES (?, ?, ?, ?, ?, ?)`, a.key, a.name, salt, hash(t, a.password, salt), a.created, a.lastLogin)
		}
	}
	if social {
		exec(socialSQL)
		exec(`INSERT INTO friends VALUES ('exampleone', 'strasse', 'crew', 1700001000), ('exampleone', 'ᏣᎳᎩ', '', 1700001001)`)
		exec(`INSERT INTO ignores VALUES ('strasse', 'exampleone', 1700002000)`)
		exec(`INSERT INTO countries VALUES ('exampleone', 'CA', 1700003000)`)
	}
	return path
}

func writeKey(t *testing.T, bits int) (string, []byte) {
	t.Helper()
	key, err := gs.GenerateKey(rand.Reader, bits)
	require.NoError(t, err)
	pem, err := key.MarshalPKCS8PEM()
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "router-private.pem")
	require.NoError(t, os.WriteFile(path, pem, 0o600))
	return path, pem
}

func TestSourceChecks(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name           string
		legacy, social bool
	}{{"current", false, true}, {"legacy version 0", true, false}, {"no social tables", false, false}} {
		t.Run(c.name, func(t *testing.T) {
			db, err := openSource(ctx, writeSource(t, c.legacy, c.social))
			require.NoError(t, err)
			defer db.Close()
			// Read-only: writes must fail.
			_, err = db.Exec(`INSERT INTO accounts (name_key, name, salt, password_hash) VALUES ('x', 'x', x'00', x'00')`)
			require.Error(t, err, "source database is writable")
		})
	}
	newer := writeSource(t, false, false)
	setPragma(t, newer, `PRAGMA user_version=2`)
	_, err := openSource(ctx, newer)
	require.ErrorContains(t, err, "version 2", "newer schema")
	half := writeSource(t, true, false) // version 1 claimed without the timestamp columns
	setPragma(t, half, `PRAGMA user_version=1`)
	_, err = openSource(ctx, half)
	require.Error(t, err, "version 1 without timestamps accepted")
	empty := filepath.Join(t.TempDir(), "empty.sqlite3")
	setPragma(t, empty, `CREATE TABLE other (x)`)
	_, err = openSource(ctx, empty)
	require.ErrorContains(t, err, "not a Tubisoft", "unrelated database")
	_, err = openSource(ctx, filepath.Join(t.TempDir(), "missing.sqlite3"))
	require.Error(t, err, "missing file accepted")
	corrupt := writeSource(t, false, true)
	data, _ := os.ReadFile(corrupt)
	for i := 4096; i < len(data) && i < 4096+512; i++ { // damage the second page
		data[i] = 0xa5
	}
	os.WriteFile(corrupt, data, 0o600)
	_, err = openSource(ctx, corrupt)
	require.Error(t, err, "corrupt database accepted")
}

func setPragma(t *testing.T, path, statement string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	defer db.Close()
	_, err = db.Exec(statement)
	require.NoError(t, err)
}

func TestRouterKeyChecks(t *testing.T) {
	path, pem := writeKey(t, 512)
	got, err := readRouterKey(path)
	require.NoError(t, err, "512-bit key")
	require.Equal(t, pem, got, "512-bit key")
	big, _ := writeKey(t, 1024)
	_, err = readRouterKey(big)
	require.ErrorContains(t, err, "1024 bits", "1024-bit key")
	junk := filepath.Join(t.TempDir(), "junk.pem")
	os.WriteFile(junk, []byte("not a key"), 0o600)
	_, err = readRouterKey(junk)
	require.Error(t, err, "junk key accepted")
}

func TestArguments(t *testing.T) {
	ctx := context.Background()
	env := func(string) string { return "" }
	var out bytes.Buffer
	require.Error(t, run(ctx, nil, env, &out), "missing -sqlite accepted")
	require.ErrorContains(t, run(ctx, []string{"-sqlite", "x"}, env, &out), "TUBISOFT_DATABASE_URL", "missing database URL")
}

// testSchemaURL returns TUBISOFT_TEST_DATABASE_URL pointed at a fresh schema
// that is dropped when the test ends.
func testSchemaURL(t *testing.T) string {
	t.Helper()
	return storagetest.SchemaURL(t)
}

// checkSummary checks "table: result" lines, given as table, result pairs.
func checkSummary(t *testing.T, summary string, pairs ...string) {
	t.Helper()
	results := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(summary), "\n") {
		table, result, _ := strings.Cut(line, ":")
		results[table] = strings.TrimSpace(result)
	}
	for i := 0; i < len(pairs); i += 2 {
		require.Equal(t, pairs[i+1], results[pairs[i]], "summary %s:\n%s", pairs[i], summary)
	}
}

func TestImport(t *testing.T) {
	ctx := context.Background()
	dbURL := testSchemaURL(t)
	env := func(name string) string {
		if name == "TUBISOFT_DATABASE_URL" {
			return dbURL
		}
		return ""
	}
	source := writeSource(t, false, true)
	keyPath, pem := writeKey(t, 512)
	var out bytes.Buffer
	require.NoError(t, run(ctx, []string{"-sqlite", source, "-router-key", keyPath}, env, &out))
	summary := out.String()
	checkSummary(t, summary, "accounts", "3", "friends", "2", "ignores", "1", "countries", "1", "router key", "imported")
	for _, a := range fixtureAccounts {
		require.NotContains(t, summary, a.name, "summary names an account")
		require.NotContains(t, summary, a.key, "summary names an account")
	}

	store, err := storage.OpenPostgres(ctx, dbURL)
	require.NoError(t, err)
	defer store.Close()
	for _, a := range fixtureAccounts {
		ok, err := store.VerifyAccount(ctx, strings.ToUpper(a.name), a.password)
		require.NoError(t, err, "verify %q", a.name)
		require.True(t, ok, "verify %q", a.name)
	}
	var created time.Time
	var lastLogin *time.Time
	err = store.Pool().QueryRow(ctx, `SELECT created_at, last_login_at FROM accounts WHERE name_key = $1`,
		"ᏣᎳᎩ").Scan(&created, &lastLogin)
	require.NoError(t, err) // the key was copied verbatim
	require.Zero(t, created.Unix(), "unknown creation time imported as %v", created)
	require.NotNil(t, lastLogin, "login not recorded") // set by the VerifyAccount above
	err = store.Pool().QueryRow(ctx, `SELECT created_at FROM accounts WHERE name_key = 'exampleone'`).Scan(&created)
	require.NoError(t, err, "created_at")
	require.Equal(t, int64(1700000000), created.Unix(), "created_at")
	friends, err := store.Friends(ctx, "ExampleOne")
	require.NoError(t, err)
	require.Equal(t, []storage.Friend{{Name: "Straße", Group: "crew"}, {Name: "ᏣᎳᎩ"}}, friends)
	ignored, err := store.Ignored(ctx, "STRASSE")
	require.NoError(t, err)
	require.Equal(t, []string{"ExampleOne"}, ignored)
	code, err := store.Country(ctx, "exampleone")
	require.NoError(t, err, "country")
	require.Equal(t, "CA", code, "country")
	stored, err := store.RouterKey(ctx, func() ([]byte, error) {
		require.FailNow(t, "router key was not imported")
		return nil, nil
	})
	require.NoError(t, err, "router key")
	require.Equal(t, pem, stored, "router key")

	// A second import is refused and changes nothing.
	out.Reset()
	require.ErrorContains(t, run(ctx, []string{"-sqlite", source}, env, &out), "already has accounts", "second import")
}

func TestImportLegacyWithoutSocialTables(t *testing.T) {
	ctx := context.Background()
	dbURL := testSchemaURL(t)
	env := func(string) string { return dbURL }
	// A server started first generates its own router key; the import replaces it.
	store, err := storage.OpenPostgres(ctx, dbURL)
	require.NoError(t, err)
	defer store.Close()
	_, err = store.RouterKey(ctx, func() ([]byte, error) { return []byte("generated"), nil })
	require.NoError(t, err)
	keyPath, pem := writeKey(t, 512)
	var out bytes.Buffer
	require.NoError(t, run(ctx, []string{"-sqlite", writeSource(t, true, false), "-router-key", keyPath}, env, &out))
	checkSummary(t, out.String(), "accounts", "3", "friends", "absent", "ignores", "absent", "countries", "absent",
		"router key", "imported")
	ok, err := store.VerifyAccount(ctx, "straße", "fixture-pässword")
	require.NoError(t, err, "verify legacy account")
	require.True(t, ok, "verify legacy account")
	var zero int
	err = store.Pool().QueryRow(ctx, `SELECT count(*) FROM accounts WHERE created_at = 'epoch'`).Scan(&zero)
	require.NoError(t, err, "legacy created_at")
	require.Equal(t, 3, zero, "legacy created_at")
	key, err := store.RouterKey(ctx, nil)
	require.NoError(t, err, "router key not replaced")
	require.Equal(t, pem, key, "router key not replaced")
}

func TestImportRollsBackOnFailure(t *testing.T) {
	ctx := context.Background()
	dbURL := testSchemaURL(t)
	env := func(string) string { return dbURL }
	source := writeSource(t, false, true)
	setPragma(t, source, `INSERT INTO friends VALUES ('exampleone', 'nobody', '', 1)`) // orphan: breaks the foreign key
	var out bytes.Buffer
	require.Error(t, run(ctx, []string{"-sqlite", source}, env, &out), "orphaned friend imported")
	store, err := storage.OpenPostgres(ctx, dbURL)
	require.NoError(t, err)
	defer store.Close()
	_, found, err := store.FindAccount(ctx, "ExampleOne")
	require.NoError(t, err, "partial import left accounts")
	require.False(t, found, "partial import left accounts")
}
