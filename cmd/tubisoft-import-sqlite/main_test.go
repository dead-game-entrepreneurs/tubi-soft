package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/scrypt"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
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
	if err != nil {
		t.Fatal(err)
	}
	return sum
}

// writeSource builds an account database in the Python schema. With legacy, it
// stops at user_version 0 (no timestamps); social adds the lazily created tables.
func writeSource(t *testing.T, legacy, social bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "accounts.sqlite3")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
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
	if err != nil {
		t.Fatal(err)
	}
	pem, err := key.MarshalPKCS8PEM()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "router-private.pem")
	if err := os.WriteFile(path, pem, 0o600); err != nil {
		t.Fatal(err)
	}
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
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			// Read-only: writes must fail.
			if _, err := db.Exec(`INSERT INTO accounts (name_key, name, salt, password_hash) VALUES ('x', 'x', x'00', x'00')`); err == nil {
				t.Fatal("source database is writable")
			}
		})
	}
	newer := writeSource(t, false, false)
	setPragma(t, newer, `PRAGMA user_version=2`)
	if _, err := openSource(ctx, newer); err == nil || !strings.Contains(err.Error(), "version 2") {
		t.Fatalf("newer schema: %v", err)
	}
	half := writeSource(t, true, false) // version 1 claimed without the timestamp columns
	setPragma(t, half, `PRAGMA user_version=1`)
	if _, err := openSource(ctx, half); err == nil {
		t.Fatal("version 1 without timestamps accepted")
	}
	empty := filepath.Join(t.TempDir(), "empty.sqlite3")
	setPragma(t, empty, `CREATE TABLE other (x)`)
	if _, err := openSource(ctx, empty); err == nil || !strings.Contains(err.Error(), "not a Tubisoft") {
		t.Fatalf("unrelated database: %v", err)
	}
	if _, err := openSource(ctx, filepath.Join(t.TempDir(), "missing.sqlite3")); err == nil {
		t.Fatal("missing file accepted")
	}
	corrupt := writeSource(t, false, true)
	data, _ := os.ReadFile(corrupt)
	for i := 4096; i < len(data) && i < 4096+512; i++ { // damage the second page
		data[i] = 0xa5
	}
	os.WriteFile(corrupt, data, 0o600)
	if _, err := openSource(ctx, corrupt); err == nil {
		t.Fatal("corrupt database accepted")
	}
}

func setPragma(t *testing.T, path, statement string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(statement); err != nil {
		t.Fatal(err)
	}
}

func TestRouterKeyChecks(t *testing.T) {
	path, pem := writeKey(t, 512)
	if got, err := readRouterKey(path); err != nil || !bytes.Equal(got, pem) {
		t.Fatalf("512-bit key: %v", err)
	}
	big, _ := writeKey(t, 1024)
	if _, err := readRouterKey(big); err == nil || !strings.Contains(err.Error(), "1024 bits") {
		t.Fatalf("1024-bit key: %v", err)
	}
	junk := filepath.Join(t.TempDir(), "junk.pem")
	os.WriteFile(junk, []byte("not a key"), 0o600)
	if _, err := readRouterKey(junk); err == nil {
		t.Fatal("junk key accepted")
	}
}

func TestArguments(t *testing.T) {
	ctx := context.Background()
	env := func(string) string { return "" }
	var out bytes.Buffer
	if err := run(ctx, nil, env, &out); err == nil {
		t.Fatal("missing -sqlite accepted")
	}
	if err := run(ctx, []string{"-sqlite", "x"}, env, &out); err == nil || !strings.Contains(err.Error(), "TUBISOFT_DATABASE_URL") {
		t.Fatalf("missing database URL: %v", err)
	}
}

// testSchemaURL returns TUBISOFT_TEST_DATABASE_URL pointed at a fresh schema
// that is dropped when the test ends.
func testSchemaURL(t *testing.T) string {
	t.Helper()
	base := os.Getenv("TUBISOFT_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("TUBISOFT_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("import_test_%d", time.Now().UnixNano())
	if _, err := conn.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		conn.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		conn.Close(ctx)
	})
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String()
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
		if results[pairs[i]] != pairs[i+1] {
			t.Fatalf("summary %s = %q, want %q:\n%s", pairs[i], results[pairs[i]], pairs[i+1], summary)
		}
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
	if err := run(ctx, []string{"-sqlite", source, "-router-key", keyPath}, env, &out); err != nil {
		t.Fatal(err)
	}
	summary := out.String()
	checkSummary(t, summary, "accounts", "3", "friends", "2", "ignores", "1", "countries", "1", "router key", "imported")
	for _, a := range fixtureAccounts {
		if strings.Contains(summary, a.name) || strings.Contains(summary, a.key) {
			t.Fatalf("summary names an account:\n%s", summary)
		}
	}

	store, err := storage.OpenPostgres(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, a := range fixtureAccounts {
		if ok, err := store.VerifyAccount(ctx, strings.ToUpper(a.name), a.password); err != nil || !ok {
			t.Fatalf("verify %q: %v %v", a.name, ok, err)
		}
	}
	var created time.Time
	var lastLogin *time.Time
	if err := store.Pool().QueryRow(ctx, `SELECT created_at, last_login_at FROM accounts WHERE name_key = $1`,
		"ᏣᎳᎩ").Scan(&created, &lastLogin); err != nil {
		t.Fatal(err) // the key was copied verbatim
	}
	if created.Unix() != 0 {
		t.Fatalf("unknown creation time imported as %v", created)
	}
	if lastLogin == nil { // set by the VerifyAccount above
		t.Fatal("login not recorded")
	}
	if err := store.Pool().QueryRow(ctx, `SELECT created_at FROM accounts WHERE name_key = 'exampleone'`).Scan(&created); err != nil || created.Unix() != 1700000000 {
		t.Fatalf("created_at %v %v", created, err)
	}
	friends, err := store.Friends(ctx, "ExampleOne")
	if err != nil || len(friends) != 2 || friends[0] != (storage.Friend{Name: "Straße", Group: "crew"}) ||
		friends[1] != (storage.Friend{Name: "ᏣᎳᎩ"}) {
		t.Fatalf("friends %v %v", friends, err)
	}
	ignored, err := store.Ignored(ctx, "STRASSE")
	if err != nil || len(ignored) != 1 || ignored[0] != "ExampleOne" {
		t.Fatalf("ignored %v %v", ignored, err)
	}
	if code, err := store.Country(ctx, "exampleone"); err != nil || code != "CA" {
		t.Fatalf("country %q %v", code, err)
	}
	stored, err := store.RouterKey(ctx, func() ([]byte, error) {
		t.Fatal("router key was not imported")
		return nil, nil
	})
	if err != nil || !bytes.Equal(stored, pem) {
		t.Fatalf("router key %v", err)
	}

	// A second import is refused and changes nothing.
	out.Reset()
	if err := run(ctx, []string{"-sqlite", source}, env, &out); err == nil || !strings.Contains(err.Error(), "already has accounts") {
		t.Fatalf("second import: %v", err)
	}
}

func TestImportLegacyWithoutSocialTables(t *testing.T) {
	ctx := context.Background()
	dbURL := testSchemaURL(t)
	env := func(string) string { return dbURL }
	// A server started first generates its own router key; the import replaces it.
	store, err := storage.OpenPostgres(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.RouterKey(ctx, func() ([]byte, error) { return []byte("generated"), nil }); err != nil {
		t.Fatal(err)
	}
	keyPath, pem := writeKey(t, 512)
	var out bytes.Buffer
	if err := run(ctx, []string{"-sqlite", writeSource(t, true, false), "-router-key", keyPath}, env, &out); err != nil {
		t.Fatal(err)
	}
	checkSummary(t, out.String(), "accounts", "3", "friends", "absent", "ignores", "absent", "countries", "absent",
		"router key", "imported")
	if ok, err := store.VerifyAccount(ctx, "straße", "fixture-pässword"); err != nil || !ok {
		t.Fatalf("verify legacy account: %v %v", ok, err)
	}
	var zero int
	if err := store.Pool().QueryRow(ctx, `SELECT count(*) FROM accounts WHERE created_at = 'epoch'`).Scan(&zero); err != nil || zero != 3 {
		t.Fatalf("legacy created_at: %d %v", zero, err)
	}
	if key, err := store.RouterKey(ctx, nil); err != nil || !bytes.Equal(key, pem) {
		t.Fatalf("router key not replaced: %v", err)
	}
}

func TestImportRollsBackOnFailure(t *testing.T) {
	ctx := context.Background()
	dbURL := testSchemaURL(t)
	env := func(string) string { return dbURL }
	source := writeSource(t, false, true)
	setPragma(t, source, `INSERT INTO friends VALUES ('exampleone', 'nobody', '', 1)`) // orphan: breaks the foreign key
	var out bytes.Buffer
	if err := run(ctx, []string{"-sqlite", source}, env, &out); err == nil {
		t.Fatal("orphaned friend imported")
	}
	store, err := storage.OpenPostgres(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, found, err := store.FindAccount(ctx, "ExampleOne"); err != nil || found {
		t.Fatalf("partial import left accounts: %v %v", found, err)
	}
}
