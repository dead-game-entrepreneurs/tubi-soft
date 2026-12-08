package bia

import (
	"context"
	"errors"
	"slices"
	"strconv"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/match"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

// The ladder keeps per-account totals and a Tubisoft SCORE. Ubisoft's server
// computed SCORE and its formula is not in the game; Tubisoft's, chosen by
// the project owner, is 3 points for a Ladder win and 1 for any other Ladder
// match. Friendly matches add to the totals but not to SCORE.
//
// Operation 30 values come from SubmitMatchResults (0x00524570): status (1
// win, -1 loss, 0), kills, deaths, shots fired, hits, time, team and match
// type. Retail run 8 showed match type 0 for Friendly and team 1 for the Axis
// side; type 1 is taken to be Ladder.
const (
	friendly, ladderMatch = 0, 1
	allies                = 0
	winPoints, playPoints = 3, 1
)

// Limit bounds one result value by field ID: lowest and highest.
type Limit [2]int

// ResultLimits bound SubmitMatchResults' eight versus values by field ID:
// status, kills, deaths, shots fired, hits, time, team and match type.
var ResultLimits = []Limit{{-1, 1}, {0, 9_999}, {0, 9_999}, {0, 999_999}, {0, 999_999}, {0, 86_400}, {0, 255}, {0, 255}}

// Values are the final statistics' thirteen columns (LobbyRcv_FinalMatchResults
// 0x0052dd40), the ladder columns after COUNTRY_ID in table 0x0065fe40.
var Values = []string{"SCORE", "KILLS", "DEATHS", "FIRED", "HITS", "ACCURACY", "RANKED_RNDS", "RANKED_WINS",
	"FRIEND_RNDS", "FRIEND_WINS", "ALLY_MATCHES", "AXIS_MATCHES", "PLAY_TIME"}

// Columns a ranking reply can carry; every cell but ALIAS is an integer.
var Columns = append([]string{"QUERY_RANK", "GLOBAL_RANK", "ALIAS", "COUNTRY_ID"}, Values...)

// Player is one validated operation 30 entry: the name as reported and its
// values by field ID.
type Player struct {
	Name   string
	Values []int
}

// Summarize validates operation 30 entries against limits (one per field ID):
// name, highest field ID, field count, mask and the values.
func Summarize(entries []gs.Value, limits []Limit) ([]Player, error) {
	if len(entries) > 16 {
		return nil, errors.New("BiA match results exceed local limit")
	}
	players := make([]Player, 0, len(entries))
	seen := map[string]bool{}
	for _, entry := range entries {
		items := entry.Items
		if !entry.IsList() || len(items) != 5 || !items[0].IsString() || !validName(items[0].Text) ||
			!items[4].IsList() || len(items[4].Items) != len(limits) {
			return nil, errors.New("unsupported BiA match result entry")
		}
		for _, v := range items[1:4] {
			if !v.IsString() || len(v.Text) > 10 || !game.IsDecimal(v.Text) {
				return nil, errors.New("invalid BiA match result header")
			}
		}
		values := make([]int, len(limits))
		for i, v := range items[4].Items {
			digits := v.Text
			if len(digits) > 0 && digits[0] == '-' {
				digits = digits[1:]
			}
			if !v.IsString() || len(digits) > 10 || !game.IsDecimal(digits) {
				return nil, errors.New("invalid BiA match result value")
			}
			n, err := strconv.Atoi(v.Text)
			if err != nil || n < limits[i][0] || n > limits[i][1] {
				return nil, errors.New("BiA match result value out of range")
			}
			values[i] = n
		}
		players = append(players, Player{items[0].Text, values})
	}
	for _, p := range players {
		key := storage.Fold(p.Name)
		if seen[key] {
			return nil, errors.New("duplicate BiA match result player")
		}
		seen[key] = true
	}
	return players, nil
}

// Increments are the counter increments for one player's eight values.
func Increments(values []int) storage.BIACounters {
	status, kills, deaths, fired, hits, seconds, team, matchType := values[0], values[1], values[2], values[3],
		values[4], values[5], values[6], values[7]
	won := status == 1
	c := storage.BIACounters{Kills: int64(kills), Deaths: int64(deaths), Fired: int64(fired), Hits: int64(hits),
		PlayTime: int64(seconds)}
	if matchType == ladderMatch {
		c.Score = playPoints
		if won {
			c.Score = winPoints
		}
		c.RankedRounds = 1
		c.RankedWins = flag(won)
	}
	if matchType == friendly {
		c.FriendRounds = 1
		c.FriendWins = flag(won)
	}
	c.AllyMatches = flag(team == allies)
	c.AxisMatches = flag(team != allies)
	return c
}

func flag(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// FinalValues are the thirteen final-statistics values in Values order;
// ACCURACY is hits x 100 / shots fired.
func FinalValues(t storage.BIACounters) []int64 {
	var accuracy int64
	if t.Fired != 0 {
		accuracy = t.Hits * 100 / t.Fired
	}
	return []int64{t.Score, t.Kills, t.Deaths, t.Fired, t.Hits, accuracy, t.RankedRounds, t.RankedWins,
		t.FriendRounds, t.FriendWins, t.AllyMatches, t.AxisMatches, t.PlayTime}
}

// Ladder is a stored versus ladder: Road to Hill 30's bia_ladder, or Earned in
// Blood's eib_ladder (the same totals in their own table). It is the match
// service's ladder.
type Ladder struct {
	Store storage.BIALadders
	Table storage.BIATable
}

var _ match.Ladder = (*Ladder)(nil)

func NewLadder(store storage.BIALadders, table storage.BIATable) *Ladder {
	return &Ladder{Store: store, Table: table}
}

// Provisional validates a report; results are applied once, at the end of
// the round (operation 45), so nothing is returned.
func (l *Ladder) Provisional(ctx context.Context, entries []gs.Value, mode gs.Value) (any, error) {
	_, err := Summarize(entries, ResultLimits)
	return nil, err
}

// Record adds a finished match; the changes are each account's final values
// by case-folded name (map[string][]int64).
func (l *Ladder) Record(ctx context.Context, entries []gs.Value, mode gs.Value) (any, error) {
	players, err := Summarize(entries, ResultLimits)
	if err != nil {
		return nil, err
	}
	return l.AddVersus(ctx, players)
}

// AddVersus adds validated versus results (eight values per player).
func (l *Ladder) AddVersus(ctx context.Context, players []Player) (map[string][]int64, error) {
	results := make([]storage.BIAResult, 0, len(players))
	for _, p := range players {
		results = append(results, storage.BIAResult{Key: storage.Fold(p.Name), BIACounters: Increments(p.Values)})
	}
	totals, err := l.Store.BIAAddVersus(ctx, l.Table, results)
	if err != nil {
		return nil, err
	}
	changes := make(map[string][]int64, len(totals))
	for key, t := range totals {
		changes[key] = FinalValues(t)
	}
	return changes, nil
}

// Board returns the ranked versus rows.
func (l *Ladder) Board(ctx context.Context) ([]storage.BIARow, error) {
	return l.Store.BIAVersusBoard(ctx, l.Table)
}

// Window picks the board rows a ranking query asks for: type 1 [alias,
// count] around a player (ok false when the player is unranked), or type 3
// [start, count]. names lists the board's names in rank order.
func Window(selection gs.Value, values []gs.Value, names []string) (start, count int, ok bool) {
	switch {
	case selection.Is("1") && len(values) == 2 && values[0].IsString() && values[1].IsString() &&
		game.IsDecimal(values[1].Text):
		target := storage.Fold(values[0].Text)
		position := slices.IndexFunc(names, func(name string) bool { return storage.Fold(name) == target })
		if position < 0 {
			return 0, 0, false
		}
		count = max(1, saturating(values[1].Text, 100))
		start = max(0, min(position-count/2, len(names)-count))
		return start, count, true
	case selection.Is("3") && len(values) == 2 && values[0].IsString() && values[1].IsString() &&
		game.IsDecimal(values[0].Text) && game.IsDecimal(values[1].Text):
		return saturating(values[0].Text, len(names)), saturating(values[1].Text, 100), true
	}
	return 0, 0, false
}

// saturating parses ASCII digits, stopping at limit.
func saturating(digits string, limit int) int {
	n := 0
	for i := 0; i < len(digits); i++ {
		n = n*10 + int(digits[i]-'0')
		if n >= limit {
			return limit
		}
	}
	return n
}

// OrderColumns puts every column after the requested ones: the game's column
// tables are read by name, and R6 showed that a parser can read a column it
// did not request.
func OrderColumns(requested []gs.Value, all []string) []string {
	columns := make([]string, 0, len(requested)+len(all))
	asked := map[string]bool{}
	for _, c := range requested {
		columns = append(columns, c.Text)
		asked[c.Text] = true
	}
	for _, c := range all {
		if !asked[c] {
			columns = append(columns, c)
		}
	}
	return columns
}

// KnownColumns reports whether every requested column is a string in all.
func KnownColumns(requested []gs.Value, all []string) bool {
	for _, c := range requested {
		if !c.IsString() || !slices.Contains(all, c.Text) {
			return false
		}
	}
	return true
}

// Table builds a ranking reply from rows of cells by column.
func Table(appID gs.Value, total int, columns []string, rows [][]gs.Value) []gs.Value {
	header := make([]gs.Value, len(columns))
	for i, c := range columns {
		header[i] = gs.L(gs.S(c), gs.S(c))
	}
	cells := make([]gs.Value, len(rows))
	for i, row := range rows {
		cells[i] = gs.L(row...)
	}
	return []gs.Value{gs.S("1"), gs.L(appID, gs.S(strconv.Itoa(total)), gs.L(header...), gs.L(cells...))}
}

// Cells renders one row: integers by column, and ALIAS.
func Cells(columns []string, numbers map[string]int64, alias string) []gs.Value {
	out := make([]gs.Value, len(columns))
	for i, c := range columns {
		if c == "ALIAS" {
			out[i] = gs.S(alias)
		} else {
			out[i] = gs.S(strconv.FormatInt(numbers[c], 10))
		}
	}
	return out
}

// RankingTable answers a ranking query (operation 1) for product from the
// stored ladder; DefaultRanking validates it and gives the empty default.
func RankingTable(ctx context.Context, product string, ladder *Ladder, fields []gs.Value) ([]gs.Value, error) {
	empty, err := DefaultRanking(product, fields)
	if err != nil {
		return nil, err
	}
	query := fields[1].Items
	selection, values := query[4].Items[0], query[4].Items[1].Items
	requested := query[5].Items[0].Items
	if !KnownColumns(requested, Columns) {
		return empty, nil
	}
	columns := OrderColumns(requested, Columns)
	board, err := ladder.Board(ctx)
	if err != nil {
		return nil, err
	}
	names := make([]string, len(board))
	for i, row := range board {
		names[i] = row.Name
	}
	start, count, ok := Window(selection, values, names)
	if !ok {
		return empty, nil
	}
	var rows [][]gs.Value
	for offset, row := range board[min(start, len(board)):min(start+count, len(board))] {
		numbers := map[string]int64{"QUERY_RANK": int64(start + offset + 1), "GLOBAL_RANK": int64(start + offset + 1)}
		for i, v := range FinalValues(row.BIACounters) {
			numbers[Values[i]] = v
		}
		rows = append(rows, Cells(columns, numbers, row.Name))
	}
	if len(rows) == 0 {
		return empty, nil
	}
	return Table(query[0], len(board), columns, rows), nil
}
