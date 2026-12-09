// Command tubisoft-import-sqlite copies the Python service's accounts.sqlite3
// into PostgreSQL once, at cutover:
//
//	TUBISOFT_DATABASE_URL=postgres://... tubisoft-import-sqlite -sqlite /state/accounts.sqlite3 [-router-key /state/router-private.pem]
//
// Stop the Python service first. The SQLite file is opened read-only. The
// target database is migrated, must not hold any account yet, and receives
// every row in one transaction, so a failed import leaves it unchanged.
// Stored name_key values and scrypt hashes are copied verbatim. Only row
// counts are printed.
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	_ "modernc.org/sqlite"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

// importer copies one SQLite table. Importers run in slice order inside the
// import transaction; the account tables come first because the others
// reference them. Title ladder files of this package append their own in
// init().
type importer struct {
	table    string // SQLite table
	target   string // PostgreSQL table it alone fills, for the row-count check; defaults to table
	optional bool   // the Python service creates the table lazily; skip it when absent
	copy     func(ctx context.Context, src *sql.DB, tx pgx.Tx) (int, error)
}

var importers = []importer{
	{table: "accounts", copy: copyAccounts},
	{table: "friends", optional: true, copy: copyFriends},
	{table: "ignores", optional: true, copy: copyIgnores},
	{table: "countries", optional: true, copy: copyCountries},
}

func main() {
	if err := run(context.Background(), os.Args[1:], os.Getenv, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "tubisoft-import-sqlite:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, getenv func(string) string, out io.Writer) error {
	flags := flag.NewFlagSet("tubisoft-import-sqlite", flag.ContinueOnError)
	sqlitePath := flags.String("sqlite", "", "path to the Python service's accounts.sqlite3 (required)")
	keyPath := flags.String("router-key", "", "path to the Python service's router-private.pem (optional)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *sqlitePath == "" || flags.NArg() != 0 {
		flags.Usage()
		return errors.New("-sqlite is required and no other arguments are accepted")
	}
	databaseURL := getenv("TUBISOFT_DATABASE_URL")
	if databaseURL == "" {
		return errors.New("TUBISOFT_DATABASE_URL is not set")
	}
	var routerKey []byte
	if *keyPath != "" {
		var err error
		if routerKey, err = readRouterKey(*keyPath); err != nil {
			return err
		}
	}
	src, err := openSource(ctx, *sqlitePath)
	if err != nil {
		return err
	}
	defer src.Close()

	store, err := storage.OpenPostgres(ctx, databaseURL)
	if err != nil {
		return err
	}
	defer store.Close()
	counts, err := importAll(ctx, src, store, routerKey)
	if err != nil {
		return err
	}
	for _, c := range counts {
		fmt.Fprintf(out, "%-12s %s\n", c.table+":", c.result)
	}
	return nil
}

func readRouterKey(path string) ([]byte, error) {
	pem, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	key, err := gs.ParsePrivateKeyPEM(pem)
	if err != nil {
		return nil, fmt.Errorf("router key: %w", err)
	}
	if key.N.BitLen() != 512 {
		return nil, fmt.Errorf("router key: %d bits; retail clients need a 512-bit key", key.N.BitLen())
	}
	return pem, nil
}

// openSource opens the account database read-only and checks that it is
// intact and in a schema this importer understands.
func openSource(ctx context.Context, path string) (*sql.DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if info, err := os.Stat(abs); err != nil {
		return nil, err
	} else if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	dsn := "file:" + (&url.URL{Path: abs}).EscapedPath() + "?mode=ro"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	if err := checkSource(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return db, nil
}

func checkSource(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `PRAGMA integrity_check`)
	if err != nil {
		return err
	}
	var results []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			rows.Close()
			return err
		}
		results = append(results, line)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(results) != 1 || results[0] != "ok" {
		return fmt.Errorf("integrity check failed: %s", strings.Join(results, "; "))
	}
	var version int
	if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	columns, err := tableColumns(ctx, db, "accounts")
	if err != nil {
		return err
	}
	for _, c := range []string{"name_key", "name", "salt", "password_hash"} {
		if !columns[c] {
			return fmt.Errorf("not a Tubisoft account database (accounts.%s missing)", c)
		}
	}
	switch version {
	case 1:
		if !columns["created_at"] || !columns["last_login_at"] {
			return errors.New("schema version 1 without accounts.created_at and last_login_at")
		}
	case 0: // before initialize_database added the timestamps
		if columns["created_at"] || columns["last_login_at"] {
			return errors.New("schema version 0 with version 1 columns")
		}
	default:
		return fmt.Errorf("account database schema version %d is not supported", version)
	}
	return nil
}

// tableColumns returns the table's column names; none if it does not exist.
func tableColumns(ctx context.Context, db *sql.DB, table string) (map[string]bool, error) {
	rows, err := db.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	columns := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		columns[name] = true
	}
	return columns, rows.Err()
}

func tableExists(ctx context.Context, db *sql.DB, table string) (bool, error) {
	var n int
	err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&n)
	return n > 0, err
}

type tableCount struct{ table, result string }

func importAll(ctx context.Context, src *sql.DB, store *storage.Postgres, routerKey []byte) ([]tableCount, error) {
	tx, err := store.Pool().Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	// Keep a server started against this database from creating accounts mid-import.
	if _, err := tx.Exec(ctx, `LOCK TABLE accounts IN EXCLUSIVE MODE`); err != nil {
		return nil, err
	}
	var existing bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM accounts)`).Scan(&existing); err != nil {
		return nil, err
	}
	if existing {
		return nil, errors.New("the PostgreSQL database already has accounts; import only into a new database")
	}
	var counts []tableCount
	for _, imp := range importers {
		present, err := tableExists(ctx, src, imp.table)
		if err != nil {
			return nil, err
		}
		if !present {
			if !imp.optional {
				return nil, fmt.Errorf("SQLite table %s is missing", imp.table)
			}
			counts = append(counts, tableCount{imp.table, "absent"})
			continue
		}
		n, err := imp.copy(ctx, src, tx)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", imp.table, err)
		}
		if err := verifyCount(ctx, src, tx, imp, n); err != nil {
			return nil, err
		}
		counts = append(counts, tableCount{imp.table, fmt.Sprint(n)})
	}
	if routerKey != nil {
		tag, err := tx.Exec(ctx, `INSERT INTO router_keys (id, pem) VALUES (1, $1)
			ON CONFLICT (id) DO UPDATE SET pem = excluded.pem, created_at = now()
			WHERE router_keys.pem <> excluded.pem`, string(routerKey))
		if err != nil {
			return nil, err
		}
		result := "imported"
		if tag.RowsAffected() == 0 {
			result = "already stored"
		}
		counts = append(counts, tableCount{"router key", result})
	} else {
		counts = append(counts, tableCount{"router key", "not given"})
	}
	return counts, tx.Commit(ctx)
}

func verifyCount(ctx context.Context, src *sql.DB, tx pgx.Tx, imp importer, copied int) error {
	var source, target int
	if err := src.QueryRowContext(ctx, `SELECT count(*) FROM "`+imp.table+`"`).Scan(&source); err != nil {
		return err
	}
	name := imp.target
	if name == "" {
		name = imp.table
	}
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM `+pgx.Identifier{name}.Sanitize()).Scan(&target); err != nil {
		return err
	}
	if source != copied || target != copied {
		return fmt.Errorf("%s: %d rows in SQLite, %d copied, %d in PostgreSQL", imp.table, source, copied, target)
	}
	return nil
}

// epoch converts the Python service's Unix-second timestamps. 0 (an account
// from before timestamps were recorded) stays the Unix epoch, meaning unknown.
func epoch(seconds int64) time.Time { return time.Unix(seconds, 0).UTC() }

// copyQuery streams every row of query, converted with scan, into table with
// COPY.
func copyQuery(ctx context.Context, src *sql.DB, tx pgx.Tx, query, table string, columns []string,
	scan func(*sql.Rows) ([]any, error)) (int, error) {
	rows, err := src.QueryContext(ctx, query)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	source := &rowSource{rows: rows, scan: scan}
	n, err := tx.CopyFrom(ctx, pgx.Identifier{table}, columns, source)
	if source.err != nil { // COPY reports it only as text
		return 0, source.err
	}
	if err == nil {
		err = rows.Err()
	}
	return int(n), err
}

// rowSource is a pgx.CopyFromSource converting SQLite rows as COPY reads them.
type rowSource struct {
	rows *sql.Rows
	scan func(*sql.Rows) ([]any, error)
	err  error // the first scan error
}

func (s *rowSource) Next() bool { return s.err == nil && s.rows.Next() }

func (s *rowSource) Values() ([]any, error) {
	values, err := s.scan(s.rows)
	if err != nil {
		s.err = err
	}
	return values, err
}

func (s *rowSource) Err() error {
	if s.err != nil {
		return s.err
	}
	return s.rows.Err()
}

func copyAccounts(ctx context.Context, src *sql.DB, tx pgx.Tx) (int, error) {
	columns, err := tableColumns(ctx, src, "accounts")
	if err != nil {
		return 0, err
	}
	created, lastLogin := "created_at", "last_login_at"
	if !columns["created_at"] { // schema version 0
		created, lastLogin = "0", "NULL"
	}
	return copyQuery(ctx, src, tx,
		`SELECT name_key, name, salt, password_hash, `+created+`, `+lastLogin+` FROM accounts`,
		"accounts", []string{"name_key", "name", "salt", "password_hash", "created_at", "last_login_at"},
		func(rows *sql.Rows) ([]any, error) {
			var key, name string
			var salt, hash []byte
			var createdAt int64
			var login sql.NullInt64
			if err := rows.Scan(&key, &name, &salt, &hash, &createdAt, &login); err != nil {
				return nil, err
			}
			var loginAt *time.Time
			if login.Valid {
				t := epoch(login.Int64)
				loginAt = &t
			}
			return []any{key, name, salt, hash, epoch(createdAt), loginAt}, nil
		})
}

func copyFriends(ctx context.Context, src *sql.DB, tx pgx.Tx) (int, error) {
	return copyQuery(ctx, src, tx, `SELECT owner, friend, friend_group, created_at FROM friends`,
		"friends", []string{"owner", "friend", "friend_group", "created_at"},
		func(rows *sql.Rows) ([]any, error) {
			var owner, friend, group string
			var created int64
			err := rows.Scan(&owner, &friend, &group, &created)
			return []any{owner, friend, group, epoch(created)}, err
		})
}

func copyIgnores(ctx context.Context, src *sql.DB, tx pgx.Tx) (int, error) {
	return copyQuery(ctx, src, tx, `SELECT owner, ignored, created_at FROM ignores`,
		"ignores", []string{"owner", "ignored", "created_at"},
		func(rows *sql.Rows) ([]any, error) {
			var owner, ignored string
			var created int64
			err := rows.Scan(&owner, &ignored, &created)
			return []any{owner, ignored, epoch(created)}, err
		})
}

func copyCountries(ctx context.Context, src *sql.DB, tx pgx.Tx) (int, error) {
	return copyQuery(ctx, src, tx, `SELECT name_key, country, updated_at FROM countries`,
		"countries", []string{"name_key", "country", "updated_at"},
		func(rows *sql.Rows) ([]any, error) {
			var key, code string
			var updated int64
			err := rows.Scan(&key, &code, &updated)
			return []any{key, code, epoch(updated)}, err
		})
}
