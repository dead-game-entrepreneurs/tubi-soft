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

// BIATable names a Brothers in Arms versus totals table: Road to Hill 30's
// bia_ladder or Earned in Blood's eib_ladder (the same columns).
type BIATable int

const (
	BIALadder BIATable = iota // bia_ladder
	EIBLadder                 // eib_ladder
)

func (t BIATable) name() (string, error) {
	switch t {
	case BIALadder:
		return "bia_ladder", nil
	case EIBLadder:
		return "eib_ladder", nil
	}
	return "", fmt.Errorf("storage: unknown Brothers in Arms ladder %d", t)
}

// BIACounters are the stored versus counters (bia_ladder's columns): one
// match's increments in a BIAResult, running totals elsewhere.
type BIACounters struct {
	Score, Kills, Deaths, Fired, Hits, RankedRounds, RankedWins  int64
	FriendRounds, FriendWins, AllyMatches, AxisMatches, PlayTime int64
}

var biaColumns = []string{"score", "kills", "deaths", "fired", "hits", "ranked_rnds", "ranked_wins",
	"friend_rnds", "friend_wins", "ally_matches", "axis_matches", "play_time"}

func (c *BIACounters) fields() []*int64 {
	return []*int64{&c.Score, &c.Kills, &c.Deaths, &c.Fired, &c.Hits, &c.RankedRounds, &c.RankedWins,
		&c.FriendRounds, &c.FriendWins, &c.AllyMatches, &c.AxisMatches, &c.PlayTime}
}

func (c BIACounters) values() []any {
	out := make([]any, 0, len(biaColumns))
	for _, f := range c.fields() {
		out = append(out, *f)
	}
	return out
}

// BIAResult is one player's versus increments; Matches grows by one.
type BIAResult struct {
	Key string // case-folded account name
	BIACounters
}

// BIARow is one account's versus totals.
type BIARow struct {
	Key, Name string // case-folded key and display spelling
	BIACounters
	Matches   int64
	UpdatedAt time.Time
}

// EIBSkirmishCounters are Earned in Blood's stored skirmish counters
// (eib_skirmish's columns). CompletionBest and BestTime keep the largest
// value reported; the others are totals.
type EIBSkirmishCounters struct {
	Played, Wins, Allies, Axis, Kills, Objectives, Survivors int64
	CompletionBest, CompletionTotal, BestTime, Hits, Fired   int64
	DefKills, MapsReached                                    int64
}

var eibSkirmishColumns = []string{"played", "wins", "allies", "axis", "kills", "objectives", "survivors",
	"completion_best", "completion_total", "best_time", "hits", "fired", "def_kills", "maps_reached"}

// eibBest marks the columns that keep a maximum rather than a total.
var eibBest = map[string]bool{"completion_best": true, "best_time": true}

func (c *EIBSkirmishCounters) fields() []*int64 {
	return []*int64{&c.Played, &c.Wins, &c.Allies, &c.Axis, &c.Kills, &c.Objectives, &c.Survivors,
		&c.CompletionBest, &c.CompletionTotal, &c.BestTime, &c.Hits, &c.Fired, &c.DefKills, &c.MapsReached}
}

func (c *EIBSkirmishCounters) add(o EIBSkirmishCounters) {
	mine, theirs := c.fields(), o.fields()
	for i, column := range eibSkirmishColumns {
		if eibBest[column] {
			*mine[i] = max(*mine[i], *theirs[i])
		} else {
			*mine[i] += *theirs[i]
		}
	}
}

// EIBSkirmishResult is one player's skirmish increments on one board.
type EIBSkirmishResult struct {
	Key   string // case-folded account name
	MapID int
	EIBSkirmishCounters
}

// EIBSkirmishRow is one account's skirmish totals on a board.
type EIBSkirmishRow struct {
	Key, Name string
	EIBSkirmishCounters
}

// BIALadders stores the Brothers in Arms ladders (the Python service's
// bia_ladder, eib_ladder and eib_skirmish tables). The scoring rules live in
// internal/games/bia and internal/games/eib; storage only keeps rows.
type BIALadders interface {
	// BIAAddVersus adds each result whose key names an account to table, in
	// one transaction, and returns those accounts' new totals by key. Keys
	// without an account are skipped.
	BIAAddVersus(ctx context.Context, table BIATable, results []BIAResult) (map[string]BIACounters, error)
	// BIAVersusBoard returns every row of table in rank order: score
	// descending, ranked wins descending, then key ascending (code points).
	BIAVersusBoard(ctx context.Context, table BIATable) ([]BIARow, error)
	// EIBAddSkirmish adds each result whose key names an account to its
	// board (name_key, map_id), in one transaction, and returns those
	// accounts' new totals on that board by key.
	EIBAddSkirmish(ctx context.Context, results []EIBSkirmishResult) (map[string]EIBSkirmishCounters, error)
	// EIBSkirmishBoard returns each account's totals on one board, or with
	// mapID 0 across every board (best values the maximum, the others
	// summed), in key order.
	EIBSkirmishBoard(ctx context.Context, mapID int) ([]EIBSkirmishRow, error)
}

var (
	_ BIALadders = (*Memory)(nil)
	_ BIALadders = (*Postgres)(nil)
)

// biaValidKey reports a case-folded key that an account can have.
func biaValidKey(k string) bool {
	folded, ok := key(k)
	return ok && folded == k
}

// Memory

type biaMemoryRow struct {
	BIACounters
	matches   int64
	updatedAt time.Time
}

type eibSkirmishKey struct {
	key   string
	mapID int
}

// biaMemory holds the three tables; guarded by Memory.mu.
type biaMemory struct {
	versus   map[BIATable]map[string]*biaMemoryRow
	skirmish map[eibSkirmishKey]*EIBSkirmishCounters
}

func (m *Memory) bia() *biaMemory {
	return m.state("bia", func() any {
		return &biaMemory{versus: map[BIATable]map[string]*biaMemoryRow{}, skirmish: map[eibSkirmishKey]*EIBSkirmishCounters{}}
	}).(*biaMemory)
}

func (m *Memory) BIAAddVersus(ctx context.Context, table BIATable, results []BIAResult) (map[string]BIACounters, error) {
	if _, err := table.name(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	state := m.bia()
	rows := state.versus[table]
	if rows == nil {
		rows = map[string]*biaMemoryRow{}
		state.versus[table] = rows
	}
	now := time.Now()
	totals := map[string]BIACounters{}
	for _, r := range results {
		if !biaValidKey(r.Key) || m.accounts[r.Key] == nil {
			continue
		}
		row := rows[r.Key]
		if row == nil {
			row = &biaMemoryRow{}
			rows[r.Key] = row
		}
		mine, theirs := row.BIACounters.fields(), r.BIACounters.fields()
		for i := range mine {
			*mine[i] += *theirs[i]
		}
		row.matches++
		row.updatedAt = now
		totals[r.Key] = row.BIACounters
	}
	return totals, nil
}

func (m *Memory) BIAVersusBoard(ctx context.Context, table BIATable) ([]BIARow, error) {
	if _, err := table.name(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	board := []BIARow{}
	for k, row := range m.bia().versus[table] {
		if a := m.accounts[k]; a != nil {
			board = append(board, BIARow{Key: k, Name: a.name, BIACounters: row.BIACounters, Matches: row.matches, UpdatedAt: row.updatedAt})
		}
	}
	slices.SortFunc(board, func(a, b BIARow) int {
		if c := cmp.Compare(b.Score, a.Score); c != 0 {
			return c
		}
		if c := cmp.Compare(b.RankedWins, a.RankedWins); c != 0 {
			return c
		}
		return cmp.Compare(a.Key, b.Key)
	})
	return board, nil
}

func (m *Memory) EIBAddSkirmish(ctx context.Context, results []EIBSkirmishResult) (map[string]EIBSkirmishCounters, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rows := m.bia().skirmish
	totals := map[string]EIBSkirmishCounters{}
	for _, r := range results {
		if !biaValidKey(r.Key) || m.accounts[r.Key] == nil {
			continue
		}
		k := eibSkirmishKey{r.Key, r.MapID}
		row := rows[k]
		if row == nil {
			row = &EIBSkirmishCounters{}
			rows[k] = row
		}
		row.add(r.EIBSkirmishCounters)
		totals[r.Key] = *row
	}
	return totals, nil
}

func (m *Memory) EIBSkirmishBoard(ctx context.Context, mapID int) ([]EIBSkirmishRow, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	byKey := map[string]*EIBSkirmishRow{}
	for k, row := range m.bia().skirmish {
		a := m.accounts[k.key]
		if a == nil || (mapID != 0 && k.mapID != mapID) {
			continue
		}
		total := byKey[k.key]
		if total == nil {
			total = &EIBSkirmishRow{Key: k.key, Name: a.name}
			byKey[k.key] = total
		}
		total.add(*row)
	}
	board := make([]EIBSkirmishRow, 0, len(byKey))
	for _, k := range sortedKeys(byKey) {
		board = append(board, *byKey[k])
	}
	return board, nil
}

// PostgreSQL

func (p *Postgres) BIAAddVersus(ctx context.Context, table BIATable, results []BIAResult) (map[string]BIACounters, error) {
	name, err := table.name()
	if err != nil {
		return nil, err
	}
	var params, updates []string
	for i, column := range biaColumns {
		params = append(params, fmt.Sprintf("$%d::bigint", i+2))
		updates = append(updates, column+" = l."+column+" + excluded."+column)
	}
	columns := strings.Join(biaColumns, ", ")
	// The SELECT finds no row, and so inserts nothing, without an account.
	query := `INSERT INTO ` + name + ` AS l (name_key, ` + columns + `, matches, updated_at)
		SELECT name_key, ` + strings.Join(params, ", ") + `, 1, now() FROM accounts WHERE name_key = $1
		ON CONFLICT (name_key) DO UPDATE SET ` + strings.Join(updates, ", ") + `,
		matches = l.matches + 1, updated_at = excluded.updated_at
		RETURNING ` + columns
	rows := make([]*BIACounters, len(results))
	err = p.biaTx(ctx, func(tx pgx.Tx) error {
		for _, i := range lockOrder(results, func(a, b BIAResult) int { return cmp.Compare(a.Key, b.Key) }) {
			r := results[i]
			if !biaValidKey(r.Key) {
				continue
			}
			var row BIACounters
			args := append([]any{r.Key}, r.BIACounters.values()...)
			err := tx.QueryRow(ctx, query, args...).Scan(biaScan(row.fields())...)
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			} else if err != nil {
				return err
			}
			rows[i] = &row
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	totals := map[string]BIACounters{}
	for i, row := range rows {
		if row != nil {
			totals[results[i].Key] = *row
		}
	}
	return totals, nil
}

// lockOrder returns the indices of results sorted by their row key, so
// concurrent transactions lock ladder rows in one order and cannot deadlock.
func lockOrder[T any](results []T, compare func(a, b T) int) []int {
	order := make([]int, len(results))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int { return compare(results[a], results[b]) })
	return order
}

func (p *Postgres) BIAVersusBoard(ctx context.Context, table BIATable) ([]BIARow, error) {
	name, err := table.name()
	if err != nil {
		return nil, err
	}
	rows, err := p.pool.Query(ctx, `SELECT l.name_key, a.name, l.`+strings.Join(biaColumns, ", l.")+`, l.matches, l.updated_at
		FROM `+name+` l JOIN accounts a ON a.name_key = l.name_key
		ORDER BY l.score DESC, l.ranked_wins DESC, l.name_key ASC`)
	if err != nil {
		return nil, err
	}
	board, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (BIARow, error) {
		var r BIARow
		targets := append([]any{&r.Key, &r.Name}, biaScan(r.BIACounters.fields())...)
		err := row.Scan(append(targets, &r.Matches, &r.UpdatedAt)...)
		return r, err
	})
	if board == nil && err == nil {
		board = []BIARow{}
	}
	return board, err
}

func (p *Postgres) EIBAddSkirmish(ctx context.Context, results []EIBSkirmishResult) (map[string]EIBSkirmishCounters, error) {
	var params, updates []string
	for i, column := range eibSkirmishColumns {
		param := fmt.Sprintf("$%d::bigint", i+3)
		if eibBest[column] {
			// A new row starts at 0, as the Python service's did.
			params = append(params, "GREATEST(0, "+param+")")
			updates = append(updates, column+" = GREATEST(s."+column+", excluded."+column+")")
		} else {
			params = append(params, param)
			updates = append(updates, column+" = s."+column+" + excluded."+column)
		}
	}
	columns := strings.Join(eibSkirmishColumns, ", ")
	query := `INSERT INTO eib_skirmish AS s (name_key, map_id, ` + columns + `, updated_at)
		SELECT name_key, $2::integer, ` + strings.Join(params, ", ") + `, now() FROM accounts WHERE name_key = $1
		ON CONFLICT (name_key, map_id) DO UPDATE SET ` + strings.Join(updates, ", ") + `,
		updated_at = excluded.updated_at
		RETURNING ` + columns
	rows := make([]*EIBSkirmishCounters, len(results))
	byRow := func(a, b EIBSkirmishResult) int {
		return cmp.Or(cmp.Compare(a.Key, b.Key), cmp.Compare(a.MapID, b.MapID))
	}
	err := p.biaTx(ctx, func(tx pgx.Tx) error {
		for _, i := range lockOrder(results, byRow) {
			r := results[i]
			if !biaValidKey(r.Key) {
				continue
			}
			var row EIBSkirmishCounters
			args := []any{r.Key, r.MapID}
			for _, f := range r.EIBSkirmishCounters.fields() {
				args = append(args, *f)
			}
			err := tx.QueryRow(ctx, query, args...).Scan(biaScan(row.fields())...)
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			} else if err != nil {
				return err
			}
			rows[i] = &row
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	totals := map[string]EIBSkirmishCounters{}
	for i, row := range rows {
		if row != nil {
			totals[results[i].Key] = *row
		}
	}
	return totals, nil
}

func (p *Postgres) EIBSkirmishBoard(ctx context.Context, mapID int) ([]EIBSkirmishRow, error) {
	var aggregates []string
	for _, column := range eibSkirmishColumns {
		if eibBest[column] {
			aggregates = append(aggregates, "max(s."+column+")")
		} else {
			aggregates = append(aggregates, "sum(s."+column+")::bigint")
		}
	}
	where, args := "", []any{}
	if mapID != 0 {
		where, args = "WHERE s.map_id = $1", []any{mapID}
	}
	rows, err := p.pool.Query(ctx, `SELECT a.name_key, a.name, `+strings.Join(aggregates, ", ")+`
		FROM eib_skirmish s JOIN accounts a ON a.name_key = s.name_key `+where+`
		GROUP BY a.name_key, a.name ORDER BY a.name_key`, args...)
	if err != nil {
		return nil, err
	}
	board, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (EIBSkirmishRow, error) {
		var r EIBSkirmishRow
		err := row.Scan(append([]any{&r.Key, &r.Name}, biaScan(r.EIBSkirmishCounters.fields())...)...)
		return r, err
	})
	if board == nil && err == nil {
		board = []EIBSkirmishRow{}
	}
	return board, err
}

func (p *Postgres) biaTx(ctx context.Context, fn func(pgx.Tx) error) error {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func biaScan(fields []*int64) []any {
	out := make([]any, len(fields))
	for i, f := range fields {
		out[i] = f
	}
	return out
}
