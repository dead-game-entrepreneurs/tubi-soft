package storage

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

// R6Counters are Rainbow Six 3 match statistics: one match's increments in an
// R6Result, running totals in an R6Row.
type R6Counters struct {
	FragScore, Kills, Deaths, TeamKills, Rounds, TeamRounds, TeamWins, Seconds int64
}

func (c *R6Counters) add(o R6Counters) {
	c.FragScore += o.FragScore
	c.Kills += o.Kills
	c.Deaths += o.Deaths
	c.TeamKills += o.TeamKills
	c.Rounds += o.Rounds
	c.TeamRounds += o.TeamRounds
	c.TeamWins += o.TeamWins
	c.Seconds += o.Seconds
}

// R6Rating is an account's rating on one ladder. Stored is false for an
// account that has no row on that ladder yet; the title supplies its start.
type R6Rating struct {
	Rating int64
	Stored bool
}

// R6Result is one player's finished match applied to one ladder: the new
// rating and the counters to add. Matches grows by one.
type R6Result struct {
	Key    string // case-folded account name
	Rating int64
	R6Counters
}

// R6Row is one account's stored totals on one ladder.
type R6Row struct {
	Key, Name string // case-folded key and display spelling
	Rating    int64
	R6Counters
	Matches int64
	// Country is the account's stored profile code, "" for none.
	Country   string
	UpdatedAt time.Time
}

// R6Ladders stores Rainbow Six 3 ladders (the Python service's r6_ladder
// table). The rating rules live in internal/games/r6; storage only keeps rows.
type R6Ladders interface {
	// R6Ratings returns the rating on ladder of each key that names an
	// account. Keys without an account are absent.
	R6Ratings(ctx context.Context, ladder int, keys []string) (map[string]R6Rating, error)
	// R6Record applies one finished match to each ladder in order, in one
	// transaction that excludes concurrent records: for each ladder it reads
	// the ratings as R6Ratings does and stores the results apply returns. An
	// error from apply rolls everything back. apply must not call the store.
	R6Record(ctx context.Context, ladders []int, keys []string,
		apply func(ladder int, ratings map[string]R6Rating) ([]R6Result, error)) error
	// R6Board returns every row of ladder in rank order: rating descending,
	// then kills descending, then key ascending (code-point order).
	R6Board(ctx context.Context, ladder int) ([]R6Row, error)
}

var (
	_ R6Ladders = (*Memory)(nil)
	_ R6Ladders = (*Postgres)(nil)
)

// SortR6Board orders rows as R6Board returns them.
func SortR6Board(rows []R6Row) {
	slices.SortStableFunc(rows, func(a, b R6Row) int {
		if c := cmp.Compare(b.Rating, a.Rating); c != 0 {
			return c
		}
		if c := cmp.Compare(b.Kills, a.Kills); c != 0 {
			return c
		}
		return cmp.Compare(a.Key, b.Key)
	})
}

// r6ValidKeys drops keys that no account can have (and PostgreSQL cannot bind).
// Keys are stored name_key values, used verbatim.
func r6ValidKeys(keys []string) []string {
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		if _, ok := key(k); ok {
			out = append(out, k)
		}
	}
	return out
}

// Memory

type r6MemoryRow struct {
	rating int64
	R6Counters
	matches   int64
	updatedAt time.Time
}

// r6Memory holds the ladders by ladder index and key; guarded by Memory.mu.
type r6Memory struct {
	ladders map[int]map[string]*r6MemoryRow
}

func (m *Memory) r6() *r6Memory {
	return m.state("r6", func() any { return &r6Memory{ladders: map[int]map[string]*r6MemoryRow{}} }).(*r6Memory)
}

// r6Ratings must be called with m.mu held.
func (m *Memory) r6Ratings(ladder int, keys []string) map[string]R6Rating {
	rows := m.r6().ladders[ladder]
	ratings := map[string]R6Rating{}
	for _, k := range r6ValidKeys(keys) {
		if m.accounts[k] == nil {
			continue
		}
		if row := rows[k]; row != nil {
			ratings[k] = R6Rating{Rating: row.rating, Stored: true}
		} else {
			ratings[k] = R6Rating{}
		}
	}
	return ratings
}

func (m *Memory) R6Ratings(ctx context.Context, ladder int, keys []string) (map[string]R6Rating, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.r6Ratings(ladder, keys), nil
}

func (m *Memory) R6Record(ctx context.Context, ladders []int, keys []string,
	apply func(int, map[string]R6Rating) ([]R6Result, error)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Compute every ladder before changing any, so an error leaves no trace.
	type pending struct {
		ladder  int
		results []R6Result
	}
	var all []pending
	written := map[int]map[string]R6Rating{}
	for _, ladder := range ladders {
		ratings := m.r6Ratings(ladder, keys)
		// A ladder listed twice sees the first pass's ratings.
		for k, r := range written[ladder] {
			if _, ok := ratings[k]; ok {
				ratings[k] = r
			}
		}
		results, err := apply(ladder, ratings)
		if err != nil {
			return err
		}
		for _, r := range results {
			if m.accounts[r.Key] == nil {
				return ErrNotFound // a foreign-key violation in PostgreSQL
			}
			if written[ladder] == nil {
				written[ladder] = map[string]R6Rating{}
			}
			written[ladder][r.Key] = R6Rating{Rating: r.Rating, Stored: true}
		}
		all = append(all, pending{ladder, results})
	}
	now := time.Now()
	state := m.r6()
	for _, p := range all {
		rows := state.ladders[p.ladder]
		if rows == nil {
			rows = map[string]*r6MemoryRow{}
			state.ladders[p.ladder] = rows
		}
		for _, r := range p.results {
			row := rows[r.Key]
			if row == nil {
				row = &r6MemoryRow{}
				rows[r.Key] = row
			}
			row.rating = r.Rating
			row.add(r.R6Counters)
			row.matches++
			row.updatedAt = now
		}
	}
	return nil
}

func (m *Memory) R6Board(ctx context.Context, ladder int) ([]R6Row, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	board := []R6Row{}
	for k, row := range m.r6().ladders[ladder] {
		account := m.accounts[k]
		if account == nil {
			continue
		}
		board = append(board, R6Row{Key: k, Name: account.name, Rating: row.rating, R6Counters: row.R6Counters,
			Matches: row.matches, Country: m.countries[k], UpdatedAt: row.updatedAt})
	}
	SortR6Board(board)
	return board, nil
}

// PostgreSQL

// r6LadderLock is the pg_advisory_xact_lock key serializing R6 records, as
// the Python service's BEGIN IMMEDIATE did ("r6lad" in ASCII).
const r6LadderLock = 0x72366c6164

type r6Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func r6Ratings(ctx context.Context, q r6Querier, ladder int, keys []string) (map[string]R6Rating, error) {
	ratings := map[string]R6Rating{}
	keys = r6ValidKeys(keys)
	if len(keys) == 0 {
		return ratings, nil
	}
	rows, err := q.Query(ctx, `SELECT a.name_key, l.rating FROM accounts a
		LEFT JOIN r6_ladder l ON l.name_key = a.name_key AND l.ladder = $1
		WHERE a.name_key = ANY($2)`, ladder, keys)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		var rating *int64
		if err := rows.Scan(&k, &rating); err != nil {
			return nil, err
		}
		if rating != nil {
			ratings[k] = R6Rating{Rating: *rating, Stored: true}
		} else {
			ratings[k] = R6Rating{}
		}
	}
	return ratings, rows.Err()
}

func (p *Postgres) R6Ratings(ctx context.Context, ladder int, keys []string) (map[string]R6Rating, error) {
	return r6Ratings(ctx, p.pool, ladder, keys)
}

func (p *Postgres) R6Record(ctx context.Context, ladders []int, keys []string,
	apply func(int, map[string]R6Rating) ([]R6Result, error)) error {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, int64(r6LadderLock)); err != nil {
		return err
	}
	for _, ladder := range ladders {
		ratings, err := r6Ratings(ctx, tx, ladder, keys)
		if err != nil {
			return err
		}
		results, err := apply(ladder, ratings)
		if err != nil {
			return err
		}
		for _, r := range results {
			c := r.R6Counters
			if _, err := tx.Exec(ctx, `INSERT INTO r6_ladder (name_key, ladder, rating, frag_score, kills, deaths,
				team_kills, rounds, team_rounds, team_wins, seconds, matches, updated_at)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, 1, now())
				ON CONFLICT (name_key, ladder) DO UPDATE SET rating = excluded.rating,
				frag_score = r6_ladder.frag_score + excluded.frag_score, kills = r6_ladder.kills + excluded.kills,
				deaths = r6_ladder.deaths + excluded.deaths, team_kills = r6_ladder.team_kills + excluded.team_kills,
				rounds = r6_ladder.rounds + excluded.rounds, team_rounds = r6_ladder.team_rounds + excluded.team_rounds,
				team_wins = r6_ladder.team_wins + excluded.team_wins, seconds = r6_ladder.seconds + excluded.seconds,
				matches = r6_ladder.matches + 1, updated_at = excluded.updated_at`,
				r.Key, ladder, r.Rating, c.FragScore, c.Kills, c.Deaths, c.TeamKills, c.Rounds, c.TeamRounds,
				c.TeamWins, c.Seconds); err != nil {
				return err
			}
		}
	}
	return tx.Commit(ctx)
}

func (p *Postgres) R6Board(ctx context.Context, ladder int) ([]R6Row, error) {
	rows, err := p.pool.Query(ctx, `SELECT l.name_key, a.name, l.rating, l.frag_score, l.kills, l.deaths,
		l.team_kills, l.rounds, l.team_rounds, l.team_wins, l.seconds, l.matches, COALESCE(c.country, ''), l.updated_at
		FROM r6_ladder l JOIN accounts a ON a.name_key = l.name_key
		LEFT JOIN countries c ON c.name_key = l.name_key WHERE l.ladder = $1
		ORDER BY l.rating DESC, l.kills DESC, l.name_key ASC`, ladder)
	if err != nil {
		return nil, err
	}
	board, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (R6Row, error) {
		var r R6Row
		c := &r.R6Counters
		err := row.Scan(&r.Key, &r.Name, &r.Rating, &c.FragScore, &c.Kills, &c.Deaths, &c.TeamKills, &c.Rounds,
			&c.TeamRounds, &c.TeamWins, &c.Seconds, &r.Matches, &r.Country, &r.UpdatedAt)
		return r, err
	})
	if board == nil && err == nil {
		board = []R6Row{}
	}
	return board, err
}
