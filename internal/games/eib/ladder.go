package eib

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strconv"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/bia"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/match"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

// The Earned in Blood ladder keeps Road to Hill 30's versus totals in
// eib_ladder and skirmish totals per account and board in eib_skirmish. The
// board is the game mode (1-40) operation 17 started the match with; the
// results' own MAP_ID does not follow it (retail run 8: game mode 11 reported
// MAP_ID 1).
//
// The ladder request (0x004fb3d0) puts (0, 0) in query fields 2 and 3 for the
// versus board, (1, 0) for the overall skirmish board and (1, game mode) for
// one mission's board.
//
// Ubisoft's server computed the skirmish columns. Tubisoft's meanings, chosen
// by the project owner after retail runs 7-9: WINS and W_RATIO are 0 (both
// players send WIN_STATUS 1 for every finished round, so a win cannot be told
// apart; completed rounds are still stored as wins); PLAYED counts rounds;
// P_ALLIES and P_AXIS count rounds per side; COMPLETION is the best single
// round's maps reached (Tour of Duty) or objectives (Objective) and
// AVG_COMPLETION the average; TIME is the longest survival (Timed Assault);
// HITS, FIRED and DEF_KILLS are totals and ACCURACY hits x 100 / fired.
//
// A mission's board ranks by its statistic (Objective and Tour of Duty by
// COMPLETION, Timed Assault by TIME, Defense by DEF_KILLS), the overall board
// by PLAYED; ties go to PLAYED, then the name.
//
// RequestAroundMe (0x004fb570) is passed the current game mode, so after an
// Adversarial match (mode 0) its My Rank asks for the overall skirmish board,
// and its handler (0x00500980) reads the versus columns by name. Every reply
// carries every column, and an around-me list on board 0 follows the versus
// order over everyone who has played either kind (run 11).

var identity = []string{"QUERY_RANK", "GLOBAL_RANK", "ALIAS", "COUNTRY", "COUNTRY_ID"}

// SkirmishValues are LobbyRcv_FinalMatchResults' twelve skirmish values
// (0x005007b4-0x00500930), the column table 0x0061dfd0 after COUNTRY_ID.
var SkirmishValues = []string{"WINS", "PLAYED", "W_RATIO", "P_ALLIES", "P_AXIS", "COMPLETION", "AVG_COMPLETION",
	"TIME", "HITS", "FIRED", "ACCURACY", "DEF_KILLS"}

// AllColumns are every column a reply carries: versus, then the skirmish
// values the versus columns lack.
var AllColumns = func() []string {
	all := append(append([]string{}, identity...), bia.Values...)
	for _, c := range SkirmishValues {
		if !slices.Contains(bia.Values, c) {
			all = append(all, c)
		}
	}
	return all
}()

// BoardStatistic is the column a mission's board ranks by; "" for the
// overall board or one out of range.
func BoardStatistic(board int) string {
	if board < 1 || board > MaxMapID {
		return ""
	}
	switch MissionType(board) {
	case TimedAssault:
		return "TIME"
	case Defense:
		return "DEF_KILLS"
	}
	return "COMPLETION"
}

// SkirmishIncrements are the counter changes for one player's eleven values.
func SkirmishIncrements(values []int) storage.EIBSkirmishCounters {
	status, side, kills, objectives, survivors := values[0], values[2], values[3], values[4], values[5]
	seconds, hits, fired, defKills, maps := values[6], values[7], values[8], values[9], values[10]
	// The host reports OBJECTIVES as -1 (retail run 7): none counted.
	objectives = max(objectives, 0)
	completion := maps
	if completion == 0 {
		completion = objectives
	}
	c := storage.EIBSkirmishCounters{
		Played: 1, Kills: int64(kills), Objectives: int64(objectives), Survivors: int64(survivors),
		CompletionBest: int64(completion), CompletionTotal: int64(completion), BestTime: int64(seconds),
		Hits: int64(hits), Fired: int64(fired), DefKills: int64(defKills), MapsReached: int64(maps),
	}
	// WIN_STATUS 1 marks a completed round, won or lost (runs 7-9).
	if status == 1 {
		c.Wins = 1
	}
	if side == 0 {
		c.Allies = 1
	} else {
		c.Axis = 1
	}
	return c
}

// SkirmishFinalValues are the twelve values in SkirmishValues order; WINS and
// W_RATIO stay 0.
func SkirmishFinalValues(t storage.EIBSkirmishCounters) []int64 {
	var average, accuracy int64
	if t.Played != 0 {
		average = t.CompletionTotal / t.Played
	}
	if t.Fired != 0 {
		accuracy = t.Hits * 100 / t.Fired
	}
	return []int64{0, t.Played, 0, t.Allies, t.Axis, t.CompletionBest, average, t.BestTime, t.Hits, t.Fired,
		accuracy, t.DefKills}
}

// Ladder is Earned in Blood's stored ladder: versus totals and skirmish
// boards. It is the match service's ladder.
type Ladder struct {
	Versus *bia.Ladder
	Store  storage.BIALadders
}

var _ match.Ladder = (*Ladder)(nil)

func NewLadder(store storage.BIALadders) *Ladder {
	return &Ladder{Versus: bia.NewLadder(store, storage.EIBLadder), Store: store}
}

// Provisional validates a report; the ladder changes when the round ends
// (operation 45). An unsupported shape is left to MatchResultsEvent.
func (l *Ladder) Provisional(ctx context.Context, entries []gs.Value, mode gs.Value) (any, error) {
	if _, _, err := Summarize(entries); err != nil && !errors.Is(err, game.ErrUnsupported) {
		return nil, err
	}
	return nil, nil
}

// Record adds a finished match and returns each account's values
// (map[string][]int64). mode is the operation-17 value the match started
// with: the game mode, which names the skirmish board.
func (l *Ladder) Record(ctx context.Context, entries []gs.Value, mode gs.Value) (any, error) {
	kind, players, err := Summarize(entries)
	if err != nil {
		return nil, err
	}
	if kind == Versus {
		return l.Versus.AddVersus(ctx, players)
	}
	board := 0
	if mode.IsString() && game.IsDecimal(mode.Text) {
		if n, err := strconv.Atoi(mode.Text); err == nil && n >= 1 && n <= MaxMapID {
			board = n
		}
	}
	return l.AddSkirmish(ctx, players, board)
}

// AddSkirmish adds validated skirmish results to a game mode's board (the
// results' MAP_ID for board 0) and returns each account's values there.
func (l *Ladder) AddSkirmish(ctx context.Context, players []bia.Player, board int) (map[string][]int64, error) {
	results := make([]storage.EIBSkirmishResult, 0, len(players))
	for _, p := range players {
		mapID := board
		if mapID == 0 {
			mapID = p.Values[1]
		}
		results = append(results, storage.EIBSkirmishResult{Key: storage.Fold(p.Name), MapID: mapID,
			EIBSkirmishCounters: SkirmishIncrements(p.Values)})
	}
	totals, err := l.Store.EIBAddSkirmish(ctx, results)
	if err != nil {
		return nil, err
	}
	changes := make(map[string][]int64, len(totals))
	for key, t := range totals {
		changes[key] = SkirmishFinalValues(t)
	}
	return changes, nil
}

// Row is one ranked board row: values by column.
type Row struct {
	Rank   int
	Name   string
	Values map[string]int64
}

func valued(columns []string, values []int64) map[string]int64 {
	out := make(map[string]int64, len(columns))
	for i, c := range columns {
		out[c] = values[i]
	}
	return out
}

// VersusBoard returns the ranked versus rows.
func (l *Ladder) VersusBoard(ctx context.Context) ([]Row, error) {
	rows, err := l.Versus.Board(ctx)
	if err != nil {
		return nil, err
	}
	board := make([]Row, len(rows))
	for i, r := range rows {
		board[i] = Row{i + 1, r.Name, valued(bia.Values, bia.FinalValues(r.BIACounters))}
	}
	return board, nil
}

// SkirmishBoard returns the ranked rows of one mission's board, or every
// board together (0).
func (l *Ladder) SkirmishBoard(ctx context.Context, mapID int) ([]Row, error) {
	rows, err := l.Store.EIBSkirmishBoard(ctx, mapID)
	if err != nil {
		return nil, err
	}
	type entry struct {
		key string
		row Row
	}
	entries := make([]entry, len(rows))
	for i, r := range rows {
		entries[i] = entry{r.Key, Row{Name: r.Name, Values: valued(SkirmishValues, SkirmishFinalValues(r.EIBSkirmishCounters))}}
	}
	stat := BoardStatistic(mapID)
	slices.SortStableFunc(entries, func(a, b entry) int {
		if stat != "" {
			if c := cmp.Compare(b.row.Values[stat], a.row.Values[stat]); c != 0 {
				return c
			}
		}
		if c := cmp.Compare(b.row.Values["PLAYED"], a.row.Values["PLAYED"]); c != 0 {
			return c
		}
		return cmp.Compare(a.key, b.key)
	})
	board := make([]Row, len(entries))
	for i, e := range entries {
		e.row.Rank = i + 1
		board[i] = e.row
	}
	return board, nil
}

// RankingTable answers a ranking query (operation 1) for product from the
// stored boards; bia.DefaultRanking validates it and gives the empty default.
func RankingTable(ctx context.Context, product string, ladder *Ladder, fields []gs.Value) ([]gs.Value, error) {
	empty, err := bia.DefaultRanking(product, fields)
	if err != nil {
		return nil, err
	}
	query := fields[1].Items
	kind, _ := game.Unsigned(query[2], 32)
	boardID, _ := game.Unsigned(query[3], 32)
	selection, values := query[4].Items[0], query[4].Items[1].Items
	requested := query[5].Items[0].Items
	if !(kind == 0 && boardID == 0) && !(kind == 1 && boardID <= MaxMapID) {
		return empty, nil
	}
	if !bia.KnownColumns(requested, AllColumns) {
		return empty, nil
	}
	versus, err := ladder.VersusBoard(ctx)
	if err != nil {
		return nil, err
	}
	skirmishID := 0
	if kind == 1 {
		skirmishID = int(boardID)
	}
	skirmish, err := ladder.SkirmishBoard(ctx, skirmishID)
	if err != nil {
		return nil, err
	}
	byName := func(rows []Row) map[string]map[string]int64 {
		out := make(map[string]map[string]int64, len(rows))
		for _, r := range rows {
			out[storage.Fold(r.Name)] = r.Values
		}
		return out
	}
	versusValues, skirmishValues := byName(versus), byName(skirmish)
	var board []Row
	switch {
	case kind == 0:
		board = versus
	case boardID == 0 && selection.Is("1"):
		// The Adversarial My Rank asks this too: versus order, everyone.
		seen := map[string]bool{}
		for _, r := range versus {
			seen[storage.Fold(r.Name)] = true
			board = append(board, Row{Rank: len(board) + 1, Name: r.Name})
		}
		for _, r := range skirmish {
			if !seen[storage.Fold(r.Name)] {
				board = append(board, Row{Rank: len(board) + 1, Name: r.Name})
			}
		}
	default:
		board = skirmish
	}
	columns := bia.OrderColumns(requested, AllColumns)
	names := make([]string, len(board))
	for i, r := range board {
		names[i] = r.Name
	}
	start, count, ok := bia.Window(selection, values, names)
	if !ok {
		return empty, nil
	}
	own, other := skirmishValues, versusValues
	if kind == 0 {
		own, other = versusValues, skirmishValues
	}
	var rows [][]gs.Value
	for offset, r := range board[min(start, len(board)):min(start+count, len(board))] {
		key := storage.Fold(r.Name)
		numbers := map[string]int64{}
		for c, v := range other[key] {
			numbers[c] = v
		}
		for c, v := range own[key] {
			numbers[c] = v
		}
		numbers["QUERY_RANK"], numbers["GLOBAL_RANK"] = int64(start+offset+1), int64(r.Rank)
		numbers["COUNTRY"], numbers["COUNTRY_ID"] = 0, 0
		rows = append(rows, bia.Cells(columns, numbers, r.Name))
	}
	if len(rows) == 0 {
		return empty, nil
	}
	return bia.Table(query[0], len(board), columns, rows), nil
}
