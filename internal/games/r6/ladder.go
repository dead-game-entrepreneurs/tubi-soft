package r6

// Rainbow Six 3 ladders: per-account statistics and Tubisoft's own Elo rating, not Ubisoft's
// formula. See docs/games/r6/network.md#ladders-and-the-tubisoft-elo-rating.

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/match"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

const (
	StartRating = 1000
	KFactor     = 32
	LevelStep   = 50 // rating points per level above StartRating; levels 0-15
)

// Modes maps an operation 17 mode to its ladder index.
var Modes = map[string]int{"1": 1, "2": 2, "3": 3}

var (
	teamModes     = map[string]bool{"2": true}
	survivalModes = map[string]bool{"1": true, "2": true} // no respawn
)

// Columns is column index table 0x0058f4c0 (getters 0x004861b0..0x004862d0).
var Columns = []string{"GLOBAL_RANK", "ALIAS", "LEVEL", "RATING", "FRAGSCORE", "KILLS", "DEATHS", "RATIO",
	"TEAMKILLS", "ROUND", "TEAMROUND", "TEAMWIN", "TEAMRATIO", "TIMEPLAYED", "COUNTRY_ID"}

// A ranking filter is a 0x8c-byte binary (0x004863f0): a field name padded to 0x84 bytes, then
// LE operator and value words. See docs/games/r6/network.md#country-ids-and-the-country-filter.
const (
	FilterSize     = 0x8c
	FilterNameSize = 0x84
)

// Level is the 0-15 level for a rating.
func Level(rating int) int {
	return max(0, min(15, floorDiv(rating-StartRating, LevelStep)))
}

func floorDiv(a, b int) int {
	q := a / b
	if (a%b != 0) && (a < 0) != (b < 0) {
		q--
	}
	return q
}

// Summary is one player's statistics for one match (operation 30 entry).
type Summary struct {
	Name                                              string
	Team, FragScore, Kills, Deaths, TeamKills, Rounds int
	TeamRounds, TeamWins, Seconds                     int
}

// fieldLimits bounds each operation 30 value by field ID; the game only counts up, so negative
// values are rejected. See docs/games/r6/network.md#ladders-and-the-tubisoft-elo-rating.
var fieldLimits = func() [20]int {
	var l [20]int
	l[0] = 255
	for i := 1; i <= 18; i++ {
		l[i] = 9_999
	}
	l[19] = 86_400
	return l
}()

const extraFieldLimit = 1<<31 - 1 // IDs past 19 are not used by the ladder

func fieldValue(v gs.Value, fieldID int) (int, error) {
	if !v.IsString() || len(v.Text) > 10 || !game.IsDecimal(v.Text) {
		return 0, errors.New("invalid R6 match result value")
	}
	n, _ := strconv.Atoi(v.Text)
	limit := extraFieldLimit
	if fieldID < len(fieldLimits) {
		limit = fieldLimits[fieldID]
	}
	if n > limit {
		return 0, errors.New("R6 match result value out of range")
	}
	return n, nil
}

// unicodeDecimal is Python's str.isdecimal() with a code-point bound; invalid UTF-8 (surrogates
// under surrogateescape) is never decimal.
func unicodeDecimal(text string, maxRunes int) bool {
	if text == "" || !utf8.ValidString(text) || utf8.RuneCountInString(text) > maxRunes {
		return false
	}
	for _, r := range text {
		if !unicode.Is(unicode.Nd, r) {
			return false
		}
	}
	return true
}

func modeText(mode gs.Value) (string, bool) {
	if !mode.IsString() {
		return "", false
	}
	return mode.Text, true
}

// Summarize parses operation 30 entries (0x00457370) into per-player totals; the zero mode is no
// mode. Field meanings: docs/games/r6/network.md#match-start-and-results.
func Summarize(entries []gs.Value, mode gs.Value) ([]Summary, error) {
	if len(entries) > 64 {
		return nil, errors.New("R6 match results exceed local limit")
	}
	type player struct {
		name   string
		fields []int
	}
	players := make([]player, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsList() || len(entry.Items) != 5 || !entry.Items[0].IsString() || !entry.Items[4].IsList() ||
			len(entry.Items[4].Items) > 64 {
			return nil, errors.New("unsupported R6 match result entry")
		}
		name := entry.Items[0].Text
		if n, ok := encodedLen(name); !ok || n == 0 || n > 32 {
			return nil, errors.New("unsupported R6 match result entry")
		}
		for _, v := range entry.Items[1:4] {
			if !v.IsString() || !unicodeDecimal(v.Text, 10) {
				return nil, errors.New("invalid R6 match result header")
			}
		}
		values := entry.Items[4].Items
		fields := make([]int, max(20, len(values)))
		for id, v := range values {
			n, err := fieldValue(v, id)
			if err != nil {
				return nil, err
			}
			fields[id] = n
		}
		players = append(players, player{name, fields})
	}
	seen := map[string]bool{}
	for _, p := range players {
		k := storage.Fold(p.name)
		if seen[k] {
			return nil, errors.New("duplicate R6 match result player")
		}
		seen[k] = true
	}
	text, _ := modeText(mode)
	teamMode := teamModes[text]
	// Survival modes have no respawn: a team with a player who did not die is
	// still standing, and it wins when it is the only one.
	standing := map[int]bool{}
	for _, p := range players {
		if p.fields[17] == 0 {
			standing[p.fields[0]] = true
		}
	}
	summaries := make([]Summary, 0, len(players))
	for _, p := range players {
		f := p.fields
		kills := 0
		for _, k := range f[1:17] {
			kills += k
		}
		won := teamMode && len(standing) == 1 && standing[f[0]]
		s := Summary{Name: p.name, Team: f[0], FragScore: kills - f[18], Kills: kills, Deaths: f[17],
			TeamKills: f[18], Seconds: f[19]}
		if teamMode {
			s.TeamRounds = 1
		} else {
			s.Rounds = 1
		}
		if won {
			s.TeamWins = 1
		}
		summaries = append(summaries, s)
	}
	return summaries, nil
}

// outcome is the Elo score of one pairing: 1 win, 0.5 draw, 0 loss; false
// when the pair is not compared.
func outcome(mine, other Summary, mode string) (float64, bool) {
	if teamModes[mode] {
		if mine.Team == other.Team {
			return 0, false
		}
		if mine.TeamWins != other.TeamWins {
			if mine.TeamWins != 0 {
				return 1, true
			}
			return 0, true
		}
		return 0.5, true
	}
	compare := func(a, b int) float64 {
		switch {
		case a > b:
			return 1
		case a < b:
			return 0
		}
		return 0.5
	}
	if survivalModes[mode] {
		mineAlive, otherAlive := mine.Deaths == 0, other.Deaths == 0
		if mineAlive != otherAlive {
			if mineAlive {
				return 1, true
			}
			return 0, true
		}
	}
	return compare(mine.FragScore, other.FragScore), true
}

// EloChanges returns the rating change per player key (case-folded name), one Elo game per pair
// of rated players. See docs/games/r6/network.md#ladders-and-the-tubisoft-elo-rating.
func EloChanges(players []Summary, ratings map[string]int, mode gs.Value) map[string]int {
	text, _ := modeText(mode)
	changes := map[string]int{}
	for _, mine := range players {
		k := storage.Fold(mine.Name)
		own, ok := ratings[k]
		if !ok {
			continue
		}
		total, opponents := 0.0, 0
		for _, other := range players {
			otherKey := storage.Fold(other.Name)
			theirs, ok := ratings[otherKey]
			if otherKey == k || !ok {
				continue
			}
			score, compared := outcome(mine, other, text)
			if !compared {
				continue
			}
			expected := 1 / (1 + math.Pow(10, float64(theirs-own)/400))
			total += score - expected
			opponents++
		}
		if opponents > 0 {
			changes[k] = int(math.RoundToEven(KFactor * total / float64(opponents)))
		} else {
			changes[k] = 0
		}
	}
	return changes
}

// Change is one player's ladder change for operation 71: the rating change
// and the level change (0 for provisional results).
type Change struct{ Rating, Level int }

// Changes are the title-defined ladder changes by case-folded name, as
// returned by Ladder.Provisional and Ladder.Record.
type Changes map[string]Change

// Ladder is the stored R6 ladder, the match service's ladder.
type Ladder struct{ store storage.R6Ladders }

var _ match.Ladder = (*Ladder)(nil)

func NewLadder(store storage.R6Ladders) *Ladder { return &Ladder{store: store} }

func playerKeys(players []Summary) []string {
	keys := make([]string, len(players))
	for i, p := range players {
		keys[i] = storage.Fold(p.Name)
	}
	return keys
}

func startRatings(stored map[string]storage.R6Rating) map[string]int {
	ratings := make(map[string]int, len(stored))
	for k, r := range stored {
		ratings[k] = StartRating
		if r.Stored {
			ratings[k] = int(r.Rating)
		}
	}
	return ratings
}

// Provisional returns the rating change so far on the mode's ladder, with no
// level change, without storing anything. Unknown modes are not rated.
func (l *Ladder) Provisional(ctx context.Context, entries []gs.Value, mode gs.Value) (any, error) {
	players, err := Summarize(entries, mode)
	if err != nil {
		return nil, err
	}
	text, _ := modeText(mode)
	ladder, ok := Modes[text]
	if !ok {
		return Changes{}, nil
	}
	stored, err := l.store.R6Ratings(ctx, ladder, playerKeys(players))
	if err != nil {
		return nil, err
	}
	changes := Changes{}
	for k, c := range EloChanges(players, startRatings(stored), mode) {
		changes[k] = Change{Rating: c}
	}
	return changes, nil
}

// Record applies a finished match to its mode ladder and to ladder 0, and
// returns the rating and level changes on the mode's ladder.
func (l *Ladder) Record(ctx context.Context, entries []gs.Value, mode gs.Value) (any, error) {
	players, err := Summarize(entries, mode)
	if err != nil {
		return nil, err
	}
	text, _ := modeText(mode)
	modeLadder, ok := Modes[text]
	if !ok {
		return Changes{}, nil
	}
	var result Changes
	err = l.store.R6Record(ctx, []int{modeLadder, 0}, playerKeys(players),
		func(ladder int, stored map[string]storage.R6Rating) ([]storage.R6Result, error) {
			ratings := startRatings(stored)
			changes := EloChanges(players, ratings, mode)
			var results []storage.R6Result
			current := Changes{}
			for _, p := range players {
				k := storage.Fold(p.Name)
				before, ok := ratings[k]
				if !ok {
					continue
				}
				rating := before + changes[k]
				results = append(results, storage.R6Result{Key: k, Rating: int64(rating), R6Counters: storage.R6Counters{
					FragScore: int64(p.FragScore), Kills: int64(p.Kills), Deaths: int64(p.Deaths),
					TeamKills: int64(p.TeamKills), Rounds: int64(p.Rounds), TeamRounds: int64(p.TeamRounds),
					TeamWins: int64(p.TeamWins), Seconds: int64(p.Seconds)}})
				current[k] = Change{Rating: changes[k], Level: Level(rating) - Level(before)}
			}
			if ladder == modeLadder {
				result = current
			}
			return results, nil
		})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// BoardRow is one ranked ladder row.
type BoardRow struct {
	Rank int
	storage.R6Row
	CountryID int
}

// Board returns ladder's rows ranked from 1.
func (l *Ladder) Board(ctx context.Context, ladder int) ([]BoardRow, error) {
	rows, err := l.store.R6Board(ctx, ladder)
	if err != nil {
		return nil, err
	}
	board := make([]BoardRow, len(rows))
	for i, r := range rows {
		board[i] = BoardRow{Rank: i + 1, R6Row: r, CountryID: CountryID(r.Country)}
	}
	return board, nil
}

// CountryID is the numeric COUNTRY_ID for a stored profile country code; 0 is
// No Limit (and any unknown code).
func CountryID(code string) int { return CountryIDs[storage.Fold(code)] }

// Filter is one decoded ranking filter.
type Filter struct {
	Field           string
	Operator, Value int32
}

// RankingFilters decodes the query's filter list; a non-list has none.
func RankingFilters(filters gs.Value) ([]Filter, error) {
	var decoded []Filter
	if !filters.IsList() {
		return decoded, nil
	}
	for _, item := range filters.Items {
		if !item.IsBinary() || len(item.Bytes) != FilterSize {
			return nil, errors.New("invalid R6 ranking filter")
		}
		name := item.Bytes[:FilterNameSize]
		if i := strings.IndexByte(string(name), 0); i >= 0 {
			name = name[:i]
		}
		var field strings.Builder
		for _, b := range name { // decode("ascii", "replace")
			if b < 0x80 {
				field.WriteByte(b)
			} else {
				field.WriteRune(utf8.RuneError)
			}
		}
		decoded = append(decoded, Filter{
			Field:    field.String(),
			Operator: int32(binary.LittleEndian.Uint32(item.Bytes[FilterNameSize:])),
			Value:    int32(binary.LittleEndian.Uint32(item.Bytes[FilterNameSize+4:])),
		})
	}
	return decoded, nil
}

func unranked(alias gs.Value, columns []string) []gs.Value {
	// No finished match yet: unranked, as before stored ladders existed.
	cells := make([]gs.Value, len(columns))
	for i, c := range columns {
		cells[i] = gs.S("0")
		if c == "ALIAS" {
			cells[i] = alias
		}
	}
	return cells
}

func cells(row BoardRow, columns []string) []gs.Value {
	c := row.R6Counters
	// Every cell but ALIAS must be an integer (int getter 0x00427530 throws otherwise), so ratios
	// are sent x100, rounded down. See docs/games/r6/network.md#ladders-and-the-tubisoft-elo-rating.
	ratio := c.Kills * 100
	if c.Deaths != 0 {
		ratio = floorDiv64(c.Kills*100, c.Deaths)
	}
	var teamRatio int64
	if c.TeamRounds != 0 {
		teamRatio = floorDiv64(c.TeamWins*100, c.TeamRounds)
	}
	number := func(n int64) string { return strconv.FormatInt(n, 10) }
	values := map[string]string{
		"GLOBAL_RANK": strconv.Itoa(row.Rank), "ALIAS": row.Name, "LEVEL": strconv.Itoa(Level(int(row.Rating))),
		"RATING": number(row.Rating), "FRAGSCORE": number(c.FragScore), "KILLS": number(c.Kills),
		"DEATHS": number(c.Deaths), "RATIO": number(ratio), "TEAMKILLS": number(c.TeamKills),
		"ROUND": number(c.Rounds), "TEAMROUND": number(c.TeamRounds), "TEAMWIN": number(c.TeamWins),
		"TEAMRATIO": number(teamRatio), "TIMEPLAYED": number(c.Seconds), "COUNTRY_ID": strconv.Itoa(row.CountryID),
	}
	out := make([]gs.Value, len(columns))
	for i, column := range columns {
		out[i] = gs.S(values[column])
	}
	return out
}

// rowBudget is how many full rows fit gs.MaxItems beside the table header and
// proxy.QueryReply's five-item envelope.
func rowBudget(columns int) int {
	const envelope, header = 5, 5
	return (gs.MaxItems - envelope - header - (1 + 3*columns)) / (1 + columns)
}

func floorDiv64(a, b int64) int64 {
	q := a / b
	if (a%b != 0) && (a < 0) != (b < 0) {
		q--
	}
	return q
}

// count parses a non-negative decimal in any Unicode digits (Python's isdecimal and int),
// saturating at MaxInt32 before int can overflow.
func count(v gs.Value) (int, bool) {
	if !v.IsString() || v.Text == "" {
		return 0, false
	}
	n := 0
	for _, r := range v.Text {
		d, ok := decimalDigit(r)
		if !ok {
			return 0, false
		}
		if n > (math.MaxInt32-d)/10 {
			n = math.MaxInt32
		} else {
			n = n*10 + d
		}
	}
	return n, true
}

// decimalDigit is r's value as a Unicode decimal digit (category Nd, whose
// ranges are runs of ten starting at zero).
func decimalDigit(r rune) (int, bool) {
	if r >= '0' && r <= '9' {
		return int(r - '0'), true
	}
	for _, g := range unicode.Nd.R16 {
		if r >= rune(g.Lo) && r <= rune(g.Hi) {
			return int(r-rune(g.Lo)) % 10, true
		}
	}
	for _, g := range unicode.Nd.R32 {
		if r >= rune(g.Lo) && r <= rune(g.Hi) {
			return int(r-rune(g.Lo)) % 10, true
		}
	}
	return 0, false
}

// RankingTable answers a ranking query (operation 1) from the stored ladders.
// DefaultRanking validates the query and supplies the empty forms.
func (l *Ladder) RankingTable(ctx context.Context, product string, fields []gs.Value) ([]gs.Value, error) {
	def, err := DefaultRanking(product, fields)
	if err != nil {
		return nil, err
	}
	query := fields[1].Items
	selection, values := query[4].Items[0], query[4].Items[1].Items
	// Every column is returned, requested ones first: some screens request none, and parser
	// 0x00485410 needs COUNTRY_ID. See docs/games/r6/network.md#ladders-and-the-tubisoft-elo-rating.
	requested := query[5].Items[0].Items
	ladder, ok := count(query[3])
	if !ok || ladder > 3 {
		return def, nil
	}
	known := map[string]bool{}
	for _, c := range Columns {
		known[c] = true
	}
	var columns []string
	listed := map[string]bool{}
	for _, c := range requested {
		if !c.IsString() || !known[c.Text] || listed[c.Text] {
			return def, nil
		}
		columns = append(columns, c.Text)
		listed[c.Text] = true
	}
	for _, c := range Columns {
		if !listed[c] {
			columns = append(columns, c)
		}
	}
	filters, err := RankingFilters(query[5].Items[2])
	if err != nil {
		return def, nil
	}
	board, err := l.Board(ctx, ladder)
	if err != nil {
		return nil, err
	}
	pageRows := min(100, rowBudget(len(columns)))
	if selection.Is("2") {
		// Sign-in parser 0x00485250 needs a row for each requested alias.
		byKey := make(map[string]BoardRow, len(board))
		for _, row := range board {
			byKey[storage.Fold(row.Name)] = row
		}
		rows := make([]gs.Value, len(values))
		for i, alias := range values {
			if !alias.IsString() {
				return nil, errors.New("unsupported R6 ranking alias")
			}
			if row, ok := byKey[storage.Fold(alias.Text)]; ok {
				rows[i] = gs.L(cells(row, columns)...)
			} else {
				rows[i] = gs.L(unranked(alias, columns)...)
			}
		}
		return []gs.Value{gs.S("1"), gs.L(query[0], gs.S(strconv.Itoa(len(rows))), columnPairs(columns), gs.L(rows...))}, nil
	}
	// The ladder screen's country choice arrives as COUNTRY_ID = ID (operator
	// 0); "No Limit" sends no filter. GLOBAL_RANK stays the overall position.
	for _, f := range filters {
		if f.Field == "COUNTRY_ID" && f.Operator == 0 && f.Value != 0 {
			kept := board[:0:0]
			for _, row := range board {
				if row.CountryID == int(f.Value) {
					kept = append(kept, row)
				}
			}
			board = kept
		}
	}
	var selected []BoardRow
	switch {
	case selection.Is("1") && len(values) == 2 && values[0].IsString():
		n, ok := count(values[1])
		if !ok {
			return def, nil
		}
		// Rows around the player; an unranked player keeps the empty table.
		position := -1
		for i, row := range board {
			if storage.Fold(row.Name) == storage.Fold(values[0].Text) {
				position = i
				break
			}
		}
		if position < 0 {
			return def, nil
		}
		n = max(1, min(n, pageRows))
		start := max(0, min(position-n/2, len(board)-n))
		selected = board[start:min(start+n, len(board))]
	case selection.Is("3") && len(values) == 2:
		start, ok1 := count(values[0])
		n, ok2 := count(values[1])
		if !ok1 || !ok2 {
			return def, nil
		}
		n = max(0, min(n, pageRows))
		if start < len(board) {
			selected = board[start:min(start+n, len(board))]
		}
	default:
		return def, nil
	}
	if len(selected) == 0 {
		// Keep the empty form the sign-in stage already accepts.
		return def, nil
	}
	rows := make([]gs.Value, len(selected))
	for i, row := range selected {
		rows[i] = gs.L(cells(row, columns)...)
	}
	return []gs.Value{gs.S("1"), gs.L(query[0], gs.S(strconv.Itoa(len(board))), columnPairs(columns), gs.L(rows...))}, nil
}
