package storage

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// The shared match-result ladder (ladder_events and ladder_results; the Python
// service's LadderStore). Validation, normalization and digests belong to
// internal/ladder; these methods store and aggregate what it hands them.

var (
	// ErrLadderConflict: the round's identity is already stored with a
	// different digest. Nothing was changed.
	ErrLadderConflict = errors.New("storage: result identity already has different content")
	// ErrLadderUnknownAccount: a participant's name_key is not an account.
	// Nothing was stored.
	ErrLadderUnknownAccount = errors.New("storage: result account does not exist")
)

// LadderCounters are one participant's raw counters, or their sums.
type LadderCounters struct {
	Kills     int64 `json:"kills"`
	Deaths    int64 `json:"deaths"`
	TeamKills int64 `json:"team_kills"`
	Suicides  int64 `json:"suicides"`
	Shots     int64 `json:"shots"`
	Hits      int64 `json:"hits"`
	PlayMS    int64 `json:"play_ms"`
	RoundsWon int64 `json:"rounds_won"`
}

// LadderResult is one participant of a round (a ladder_results row).
type LadderResult struct {
	Slot int
	// Account is the participant's name_key; "" for a guest (NULL).
	Account string
	Team    int
	LadderCounters
}

// LadderRound is one recorded round (a ladder_events row and its results).
type LadderRound struct {
	Worker, Match string
	Round         int
	Product, Mode string
	// Digest is the hex SHA-256 of Payload, the canonical JSON document.
	Digest, Payload string
	Ranked          bool
	// Winner is the winning team (2 or 3); 0 for a draw (NULL).
	Winner int
	// CreatedAt is set by the store; RecordLadderRound ignores it.
	CreatedAt time.Time
	// Results in slot order.
	Results []LadderResult
}

// LadderTotals are an account's ranked totals on one board. The JSON field
// order is the Python board's row order.
type LadderTotals struct {
	Rank         int64  `json:"rank"`
	Account      string `json:"account"` // name_key
	Name         string `json:"name"`    // display spelling
	RoundsPlayed int64  `json:"rounds_played"`
	LadderCounters
	TeamWins int64 `json:"team_wins"`
}

// ResultLadder stores the shared match-result ladder. *Postgres and *Memory
// implement it.
//
// Boards count ranked rounds of one product, of one mode when mode is not
// "", for participants with an account, ordered by team wins (descending),
// kills (descending), deaths (ascending) and name_key (code points).
type ResultLadder interface {
	// RecordLadderRound stores a round and its results atomically. A round
	// whose identity (worker, match, round) is already stored with the same
	// digest stores nothing and returns inserted false with the stored
	// round's ranked flag; with another digest it returns ErrLadderConflict.
	// A participant name_key that is not an account returns
	// ErrLadderUnknownAccount. Concurrent identical calls insert once.
	RecordLadderRound(ctx context.Context, round LadderRound) (inserted, ranked bool, err error)
	// FindLadderRound returns a stored round with its results.
	FindLadderRound(ctx context.Context, worker, match string, round int) (LadderRound, bool, error)
	// LadderBoard returns limit rows from offset, ranked from offset+1.
	LadderBoard(ctx context.Context, product, mode string, limit, offset int) ([]LadderTotals, error)
	// LadderAccount returns one name_key's row of the full board.
	LadderAccount(ctx context.Context, nameKey, product, mode string) (LadderTotals, bool, error)
}

var (
	_ ResultLadder = (*Memory)(nil)
	_ ResultLadder = (*Postgres)(nil)
)

type ladderKey struct {
	worker, match string
	round         int
}

type ladderMemory struct {
	rounds map[ladderKey]LadderRound
}

func (m *Memory) ladder() *ladderMemory {
	return m.state("ladder", func() any { return &ladderMemory{rounds: map[ladderKey]LadderRound{}} }).(*ladderMemory)
}

func (m *Memory) RecordLadderRound(ctx context.Context, round LadderRound) (bool, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l := m.ladder()
	k := ladderKey{round.Worker, round.Match, round.Round}
	if old, ok := l.rounds[k]; ok {
		if old.Digest != round.Digest {
			return false, false, ErrLadderConflict
		}
		return false, old.Ranked, nil
	}
	for _, r := range round.Results {
		if r.Account != "" && m.accounts[r.Account] == nil {
			return false, false, ErrLadderUnknownAccount
		}
	}
	round.CreatedAt = time.Now().UTC().Truncate(time.Microsecond)
	round.Results = slices.Clone(round.Results)
	slices.SortFunc(round.Results, func(a, b LadderResult) int { return cmp.Compare(a.Slot, b.Slot) })
	l.rounds[k] = round
	return true, round.Ranked, nil
}

func (m *Memory) FindLadderRound(ctx context.Context, worker, match string, round int) (LadderRound, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.ladder().rounds[ladderKey{worker, match, round}]
	r.Results = slices.Clone(r.Results)
	return r, ok, nil
}

// memoryBoard is the full sorted board; the caller holds m.mu.
func (m *Memory) memoryBoard(product, mode string) []LadderTotals {
	totals := map[string]*LadderTotals{}
	for _, round := range m.ladder().rounds {
		if !round.Ranked || round.Product != product || mode != "" && round.Mode != mode {
			continue
		}
		for _, r := range round.Results {
			account := m.accounts[r.Account]
			if r.Account == "" || account == nil {
				continue
			}
			t := totals[r.Account]
			if t == nil {
				t = &LadderTotals{Account: r.Account, Name: account.name}
				totals[r.Account] = t
			}
			t.RoundsPlayed++
			t.Kills += r.Kills
			t.Deaths += r.Deaths
			t.TeamKills += r.TeamKills
			t.Suicides += r.Suicides
			t.Shots += r.Shots
			t.Hits += r.Hits
			t.PlayMS += r.PlayMS
			t.RoundsWon += r.RoundsWon
			if round.Winner == r.Team {
				t.TeamWins++
			}
		}
	}
	board := make([]LadderTotals, 0, len(totals))
	for _, t := range totals {
		board = append(board, *t)
	}
	slices.SortFunc(board, func(a, b LadderTotals) int {
		return cmp.Or(cmp.Compare(b.TeamWins, a.TeamWins), cmp.Compare(b.Kills, a.Kills),
			cmp.Compare(a.Deaths, b.Deaths), strings.Compare(a.Account, b.Account))
	})
	for i := range board {
		board[i].Rank = int64(i + 1)
	}
	return board
}

func (m *Memory) LadderBoard(ctx context.Context, product, mode string, limit, offset int) ([]LadderTotals, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	board := m.memoryBoard(product, mode)
	if offset >= len(board) {
		return []LadderTotals{}, nil
	}
	board = board[offset:]
	if limit >= 0 && len(board) > limit {
		board = board[:limit]
	}
	return board, nil
}

func (m *Memory) LadderAccount(ctx context.Context, nameKey, product, mode string) (LadderTotals, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range m.memoryBoard(product, mode) {
		if t.Account == nameKey {
			return t, true, nil
		}
	}
	return LadderTotals{}, false, nil
}

func nullable[T comparable](v T) *T {
	var zero T
	if v == zero {
		return nil
	}
	return &v
}

func (p *Postgres) RecordLadderRound(ctx context.Context, round LadderRound) (bool, bool, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return false, false, err
	}
	defer tx.Rollback(ctx)
	// ON CONFLICT DO NOTHING waits for a concurrent insert of the same
	// identity to commit or roll back, so exactly one of them inserts.
	tag, err := tx.Exec(ctx, `INSERT INTO ladder_events
		(worker, match_id, round_no, product, mode, digest, ranked, winner, payload)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (worker, match_id, round_no) DO NOTHING`,
		round.Worker, round.Match, round.Round, round.Product, round.Mode, round.Digest, round.Ranked,
		nullable(round.Winner), round.Payload)
	if err != nil {
		return false, false, err
	}
	if tag.RowsAffected() == 0 {
		var digest string
		var ranked bool
		if err := tx.QueryRow(ctx, `SELECT digest, ranked FROM ladder_events
			WHERE worker = $1 AND match_id = $2 AND round_no = $3`,
			round.Worker, round.Match, round.Round).Scan(&digest, &ranked); err != nil {
			return false, false, err
		}
		if digest != round.Digest {
			return false, false, ErrLadderConflict
		}
		return false, ranked, nil
	}
	var accounts []string
	for _, r := range round.Results {
		if r.Account != "" && !slices.Contains(accounts, r.Account) {
			accounts = append(accounts, r.Account)
		}
	}
	if len(accounts) > 0 {
		var found int
		// FOR KEY SHARE holds the accounts for the results' foreign keys.
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM (SELECT 1 FROM accounts
			WHERE name_key = ANY($1) FOR KEY SHARE) AS present`, accounts).Scan(&found); err != nil {
			return false, false, err
		}
		if found != len(accounts) {
			return false, false, ErrLadderUnknownAccount
		}
	}
	rows := make([][]any, len(round.Results))
	for i, r := range round.Results {
		rows[i] = []any{round.Worker, round.Match, round.Round, r.Slot, nullable(r.Account), r.Team,
			r.Kills, r.Deaths, r.TeamKills, r.Suicides, r.Shots, r.Hits, r.PlayMS, r.RoundsWon}
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"ladder_results"}, ladderResultColumns, pgx.CopyFromRows(rows)); err != nil {
		return false, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, false, err
	}
	return true, round.Ranked, nil
}

var ladderResultColumns = []string{"worker", "match_id", "round_no", "slot", "account", "team",
	"kills", "deaths", "team_kills", "suicides", "shots", "hits", "play_ms", "rounds_won"}

func (p *Postgres) FindLadderRound(ctx context.Context, worker, match string, round int) (LadderRound, bool, error) {
	r := LadderRound{Worker: worker, Match: match, Round: round}
	var winner *int
	err := p.pool.QueryRow(ctx, `SELECT product, mode, digest, payload, ranked, winner, created_at
		FROM ladder_events WHERE worker = $1 AND match_id = $2 AND round_no = $3`, worker, match, round).
		Scan(&r.Product, &r.Mode, &r.Digest, &r.Payload, &r.Ranked, &winner, &r.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return LadderRound{}, false, nil
	} else if err != nil {
		return LadderRound{}, false, err
	}
	if winner != nil {
		r.Winner = *winner
	}
	r.CreatedAt = r.CreatedAt.UTC()
	rows, err := p.pool.Query(ctx, `SELECT slot, coalesce(account, ''), team, kills, deaths, team_kills,
		suicides, shots, hits, play_ms, rounds_won FROM ladder_results
		WHERE worker = $1 AND match_id = $2 AND round_no = $3 ORDER BY slot`, worker, match, round)
	if err != nil {
		return LadderRound{}, false, err
	}
	r.Results, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (LadderResult, error) {
		var x LadderResult
		err := row.Scan(&x.Slot, &x.Account, &x.Team, &x.Kills, &x.Deaths, &x.TeamKills,
			&x.Suicides, &x.Shots, &x.Hits, &x.PlayMS, &x.RoundsWon)
		return x, err
	})
	return r, err == nil, err
}

// ladderTotalsSQL aggregates a board; $1 is the product and $2, when mode is
// set, the mode.
func ladderTotalsSQL(mode string) string {
	where := `e.ranked AND e.product = $1 AND r.account IS NOT NULL`
	if mode != "" {
		where += ` AND e.mode = $2`
	}
	return `SELECT r.account AS account, a.name AS name, count(*) AS rounds_played,
		sum(r.kills) AS kills, sum(r.deaths) AS deaths, sum(r.team_kills) AS team_kills,
		sum(r.suicides) AS suicides, sum(r.shots) AS shots, sum(r.hits) AS hits,
		sum(r.play_ms) AS play_ms, sum(r.rounds_won) AS rounds_won,
		sum(CASE WHEN e.winner = r.team THEN 1 ELSE 0 END) AS team_wins
		FROM ladder_results r JOIN ladder_events e USING (worker, match_id, round_no)
		JOIN accounts a ON a.name_key = r.account
		WHERE ` + where + ` GROUP BY r.account, a.name`
}

const ladderOrder = `team_wins DESC, kills DESC, deaths ASC, account ASC`

func scanLadderTotals(row pgx.CollectableRow) (LadderTotals, error) {
	var t LadderTotals
	err := row.Scan(&t.Rank, &t.Account, &t.Name, &t.RoundsPlayed, &t.Kills, &t.Deaths, &t.TeamKills,
		&t.Suicides, &t.Shots, &t.Hits, &t.PlayMS, &t.RoundsWon, &t.TeamWins)
	return t, err
}

const ladderColumns = `rank, account, name, rounds_played, kills, deaths, team_kills, suicides, shots, hits,
	play_ms, rounds_won, team_wins`

func ladderArgs(product, mode string, extra ...any) []any {
	args := []any{product}
	if mode != "" {
		args = append(args, mode)
	}
	return append(args, extra...)
}

func (p *Postgres) LadderBoard(ctx context.Context, product, mode string, limit, offset int) ([]LadderTotals, error) {
	n := 2
	if mode != "" {
		n = 3
	}
	var lim *int // NULL: no limit
	if limit >= 0 {
		lim = &limit
	}
	rows, err := p.pool.Query(ctx, fmt.Sprintf(`WITH totals AS (%s)
		SELECT row_number() OVER (ORDER BY %s) AS rank, account, name, rounds_played, kills, deaths,
		team_kills, suicides, shots, hits, play_ms, rounds_won, team_wins
		FROM totals ORDER BY %s LIMIT $%d OFFSET $%d`, ladderTotalsSQL(mode), ladderOrder, ladderOrder, n, n+1),
		ladderArgs(product, mode, lim, offset)...)
	if err != nil {
		return nil, err
	}
	board, err := pgx.CollectRows(rows, scanLadderTotals)
	if board == nil && err == nil {
		board = []LadderTotals{}
	}
	return board, err
}

func (p *Postgres) LadderAccount(ctx context.Context, nameKey, product, mode string) (LadderTotals, bool, error) {
	n := 2
	if mode != "" {
		n = 3
	}
	rows, err := p.pool.Query(ctx, fmt.Sprintf(`WITH totals AS (%s),
		ranked AS (SELECT row_number() OVER (ORDER BY %s) AS rank, * FROM totals)
		SELECT %s FROM ranked WHERE account = $%d`, ladderTotalsSQL(mode), ladderOrder, ladderColumns, n),
		ladderArgs(product, mode, nameKey)...)
	if err != nil {
		return LadderTotals{}, false, err
	}
	t, err := pgx.CollectExactlyOneRow(rows, scanLadderTotals)
	if errors.Is(err, pgx.ErrNoRows) {
		return LadderTotals{}, false, nil
	}
	return t, err == nil, err
}
