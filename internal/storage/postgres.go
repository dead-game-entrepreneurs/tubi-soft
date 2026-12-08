package storage

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Postgres is the production Store.
type Postgres struct{ pool *pgxpool.Pool }

var _ Store = (*Postgres)(nil)

// ErrDatabaseURL reports an unparsable connection string. The driver's own
// parse error is dropped because it can quote the password.
var ErrDatabaseURL = errors.New("storage: the database URL is not a valid PostgreSQL connection string")

// OpenPostgres connects, checks the connection and applies pending migrations.
func OpenPostgres(ctx context.Context, url string) (*Postgres, error) {
	config, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, ErrDatabaseURL
	}
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("storage: connect: %w", err)
	}
	if err := migrate(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	return &Postgres{pool: pool}, nil
}

func (p *Postgres) Close() { p.pool.Close() }

// Pool exposes the connection pool to title ladder files and the importer.
func (p *Postgres) Pool() *pgxpool.Pool { return p.pool }

func (p *Postgres) CreateAccount(ctx context.Context, username, password string) (bool, error) {
	if !validCredentials(username, password, true) {
		return false, ErrInvalidAccount
	}
	salt, hash := newCredentials(password)
	tag, err := p.pool.Exec(ctx, `INSERT INTO accounts (name_key, name, salt, password_hash)
		VALUES ($1, $2, $3, $4) ON CONFLICT (name_key) DO NOTHING`, Fold(username), username, salt, hash)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

func (p *Postgres) VerifyAccount(ctx context.Context, username, password string) (bool, error) {
	if !validCredentials(username, password, false) {
		return false, nil
	}
	k := Fold(username)
	var salt, hash []byte
	err := p.pool.QueryRow(ctx, `SELECT salt, password_hash FROM accounts WHERE name_key = $1`, k).Scan(&salt, &hash)
	found := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	if !checkPassword(password, salt, hash, found) {
		return false, nil
	}
	if _, err := p.pool.Exec(ctx, `UPDATE accounts SET last_login_at = now() WHERE name_key = $1`, k); err != nil {
		return false, err
	}
	return true, nil
}

func (p *Postgres) FindAccount(ctx context.Context, username string) (string, bool, error) {
	if username == "" || runeLen(username) > maxUsername {
		return "", false, nil
	}
	k, ok := key(username)
	if !ok {
		return "", false, nil
	}
	var name string
	err := p.pool.QueryRow(ctx, `SELECT name FROM accounts WHERE name_key = $1`, k).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	return name, err == nil, err
}

func (p *Postgres) SearchAccounts(ctx context.Context, text string, limit int) ([]string, error) {
	pattern, ok := searchPattern(text)
	if !ok {
		return []string{}, nil
	}
	var lim *int // SQLite treats a negative LIMIT as none; NULL does that here
	if limit >= 0 {
		lim = &limit
	}
	return p.queryStrings(ctx, `SELECT name FROM accounts WHERE name_key LIKE $1 ESCAPE '\'
		ORDER BY name_key LIMIT $2`, pattern, lim)
}

func (p *Postgres) queryStrings(ctx context.Context, sql string, args ...any) ([]string, error) {
	rows, err := p.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if list == nil && err == nil {
		list = []string{}
	}
	return list, err
}

func (p *Postgres) Friends(ctx context.Context, owner string) ([]Friend, error) {
	o, ok := key(owner)
	if !ok {
		return []Friend{}, nil
	}
	rows, err := p.pool.Query(ctx, `SELECT accounts.name, friends.friend_group FROM friends
		JOIN accounts ON accounts.name_key = friends.friend
		WHERE friends.owner = $1 ORDER BY friends.friend`, o)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Friend, error) {
		var f Friend
		err := row.Scan(&f.Name, &f.Group)
		return f, err
	})
	if list == nil && err == nil {
		list = []Friend{}
	}
	return list, err
}

// pair locks the owner's account row (serializing list-size checks for that
// owner) and returns the other account's display name. NO KEY UPDATE leaves
// the foreign-key share lock free for a concurrent reciprocal add.
func pair(ctx context.Context, tx pgx.Tx, owner, other string) (string, bool, error) {
	var ignored string
	err := tx.QueryRow(ctx, `SELECT name FROM accounts WHERE name_key = $1 FOR NO KEY UPDATE`, owner).Scan(&ignored)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	} else if err != nil {
		return "", false, err
	}
	var name string
	err = tx.QueryRow(ctx, `SELECT name FROM accounts WHERE name_key = $1`, other).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	return name, err == nil, err
}

// addListed ports the add_friend/add_ignored body: both accounts must exist and
// a new entry must fit under the limit. upsert receives the owner and other key.
func (p *Postgres) addListed(ctx context.Context, owner, other, table, column string, limit int, upsert string, args ...any) (string, bool, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback(ctx)
	name, ok, err := pair(ctx, tx, owner, other)
	if err != nil || !ok {
		return "", false, err
	}
	var count int
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT count(*), coalesce(bool_or(`+column+` = $2), false)
		FROM `+table+` WHERE owner = $1`, owner, other).Scan(&count, &exists); err != nil {
		return "", false, err
	}
	if !exists && count >= limit {
		return "", false, nil
	}
	if _, err := tx.Exec(ctx, upsert, append([]any{owner, other}, args...)...); err != nil {
		return "", false, err
	}
	return name, true, tx.Commit(ctx)
}

func (p *Postgres) AddFriend(ctx context.Context, owner, friend, group string) (string, bool, error) {
	if friend == "" || Fold(friend) == Fold(owner) || !validGroup(group) {
		return "", false, nil
	}
	o, ok1 := key(owner)
	f, ok2 := key(friend)
	if !ok1 || !ok2 {
		return "", false, nil
	}
	return p.addListed(ctx, o, f, "friends", "friend", MaxFriends,
		`INSERT INTO friends (owner, friend, friend_group) VALUES ($1, $2, $3)
		ON CONFLICT (owner, friend) DO UPDATE SET friend_group = excluded.friend_group`, group)
}

func (p *Postgres) RemoveFriend(ctx context.Context, owner, friend string) (bool, error) {
	if friend == "" {
		return false, nil
	}
	o, ok1 := key(owner)
	f, ok2 := key(friend)
	if !ok1 || !ok2 {
		return false, nil
	}
	tag, err := p.pool.Exec(ctx, `DELETE FROM friends WHERE owner = $1 AND friend = $2`, o, f)
	return err == nil && tag.RowsAffected() > 0, err
}

func (p *Postgres) Ignored(ctx context.Context, owner string) ([]string, error) {
	o, ok := key(owner)
	if !ok {
		return []string{}, nil
	}
	return p.queryStrings(ctx, `SELECT accounts.name FROM ignores
		JOIN accounts ON accounts.name_key = ignores.ignored
		WHERE ignores.owner = $1 ORDER BY ignores.ignored`, o)
}

func (p *Postgres) AddIgnored(ctx context.Context, owner, name string) (string, bool, error) {
	if name == "" || runeLen(name) > maxUsername || Fold(name) == Fold(owner) {
		return "", false, nil
	}
	o, ok1 := key(owner)
	n, ok2 := key(name)
	if !ok1 || !ok2 {
		return "", false, nil
	}
	return p.addListed(ctx, o, n, "ignores", "ignored", MaxIgnored,
		`INSERT INTO ignores (owner, ignored) VALUES ($1, $2) ON CONFLICT DO NOTHING`)
}

func (p *Postgres) RemoveIgnored(ctx context.Context, owner, name string) (bool, error) {
	if name == "" || runeLen(name) > maxUsername {
		return false, nil
	}
	o, ok1 := key(owner)
	n, ok2 := key(name)
	if !ok1 || !ok2 {
		return false, nil
	}
	tag, err := p.pool.Exec(ctx, `DELETE FROM ignores WHERE owner = $1 AND ignored = $2`, o, n)
	return err == nil && tag.RowsAffected() > 0, err
}

func (p *Postgres) Ignoring(ctx context.Context, owner string, names []string) (map[string]bool, error) {
	found := map[string]bool{}
	o, ok := key(owner)
	if !ok {
		return found, nil
	}
	listed, err := p.queryStrings(ctx, `SELECT ignored FROM ignores WHERE owner = $1`, o)
	if err != nil {
		return nil, err
	}
	set := make(map[string]bool, len(listed))
	for _, k := range listed {
		set[k] = true
	}
	for _, name := range names {
		if k := Fold(name); set[k] {
			found[k] = true
		}
	}
	return found, nil
}

func (p *Postgres) SetCountry(ctx context.Context, owner, code string) (bool, error) {
	if !ValidCountry(code) {
		return false, nil
	}
	o, ok := key(owner)
	if !ok {
		return false, nil
	}
	var exists bool
	if err := p.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM accounts WHERE name_key = $1)`, o).Scan(&exists); err != nil || !exists {
		return false, err
	}
	var err error
	if code != "" {
		_, err = p.pool.Exec(ctx, `INSERT INTO countries (name_key, country) VALUES ($1, $2)
			ON CONFLICT (name_key) DO UPDATE SET country = excluded.country, updated_at = now()`, o, code)
	} else {
		_, err = p.pool.Exec(ctx, `DELETE FROM countries WHERE name_key = $1`, o)
	}
	return err == nil, err
}

func (p *Postgres) Country(ctx context.Context, name string) (string, error) {
	k, ok := key(name)
	if !ok {
		return "", nil
	}
	var code string
	err := p.pool.QueryRow(ctx, `SELECT country FROM countries WHERE name_key = $1`, k).Scan(&code)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return code, err
}

func (p *Postgres) RouterKey(ctx context.Context, generate func() ([]byte, error)) ([]byte, error) {
	var pem string
	err := p.pool.QueryRow(ctx, `SELECT pem FROM router_keys WHERE id = 1`).Scan(&pem)
	if err == nil {
		return []byte(pem), nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	generated, err := generate()
	if err != nil {
		return nil, err
	}
	if _, err := p.pool.Exec(ctx, `INSERT INTO router_keys (id, pem) VALUES (1, $1) ON CONFLICT (id) DO NOTHING`,
		string(generated)); err != nil {
		return nil, err
	}
	// Re-read so concurrent first starts all use whichever key was stored.
	if err := p.pool.QueryRow(ctx, `SELECT pem FROM router_keys WHERE id = 1`).Scan(&pem); err != nil {
		return nil, err
	}
	return []byte(pem), nil
}
