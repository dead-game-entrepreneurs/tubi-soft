package r6_test

// Ports tests/test_r6_ladder.py: stored ladders and the Tubisoft Elo rating
// (not Ubisoft's formula).

import (
	"context"
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/r6"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/proxy"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/servicetest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/storagetest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/titletest"
)

type entryOpts struct {
	kills, deaths, teamKills, victimLevel int
	seconds                               int
}

// entry is an operation 30 entry: name, highest field ID, count, mask, fields 0-19.
func entry(name string, team int, o entryOpts) gs.Value {
	if o.seconds == 0 {
		o.seconds = 60
	}
	fields := make([]int, 20)
	fields[0], fields[1+o.victimLevel], fields[17], fields[18], fields[19] = team, o.kills, o.deaths, o.teamKills, o.seconds
	values := make([]gs.Value, 20)
	for i, f := range fields {
		values[i] = gs.S(strconv.Itoa(f))
	}
	return gs.L(gs.S(name), gs.S("19"), gs.S("20"), gs.S("1048575"), gs.L(values...))
}

// countryFilter is the 0x8c-byte filter built by 0x00518af0.
func countryFilter(value, operator int32) gs.Value {
	b := make([]byte, r6.FilterSize)
	copy(b, "COUNTRY_ID")
	binary.LittleEndian.PutUint32(b[r6.FilterNameSize:], uint32(operator))
	binary.LittleEndian.PutUint32(b[r6.FilterNameSize+4:], uint32(value))
	return gs.B(b)
}

func player(name string, team, frag, deaths, wins int) r6.Summary {
	return r6.Summary{Name: name, Team: team, FragScore: frag, Kills: frag, Deaths: deaths, Rounds: 1, TeamWins: wins, Seconds: 60}
}

func TestCountryIDsFollowTheGameLists(t *testing.T) {
	require.Len(t, r6.CountryIDs, 240)
	var got []int
	for _, code := range []string{"ca", "CA", "us", "uk", "de", "nll", "", "zz"} {
		got = append(got, r6.CountryID(code))
	}
	require.Equal(t, []int{153, 153, 309, 308, 35, 0, 0, 0}, got)
	filters, err := r6.RankingFilters(gs.L(countryFilter(153, 0)))
	require.NoError(t, err)
	require.Equal(t, []r6.Filter{{Field: "COUNTRY_ID", Operator: 0, Value: 153}}, filters)
	_, err = r6.RankingFilters(gs.L(gs.S("COUNTRY_ID")))
	require.Error(t, err, "text filter accepted")
	_, err = r6.RankingFilters(gs.L(gs.B([]byte("COUNTRY_ID"))))
	require.Error(t, err, "short filter accepted")
}

func TestSummaryFields(t *testing.T) {
	got, err := r6.Summarize([]gs.Value{entry("One", 5, entryOpts{kills: 2, deaths: 3, teamKills: 1, seconds: 90, victimLevel: 4})}, gs.S("3"))
	require.NoError(t, err)
	require.Equal(t, []r6.Summary{{Name: "One", Team: 5, FragScore: 1, Kills: 2, Deaths: 3, TeamKills: 1, Rounds: 1,
		TeamRounds: 0, TeamWins: 0, Seconds: 90}}, got)
	_, err = r6.Summarize([]gs.Value{gs.L(gs.S("One"), gs.S("19"), gs.S("20"), gs.S("1"), gs.L(gs.S("x")))}, gs.S("3"))
	require.Error(t, err, "non-numeric value accepted")
	// The game only counts up: negative and out-of-range values are rejected
	// before anything is rated or stored.
	for _, c := range []struct {
		field int
		value string
	}{{1, "-1"}, {17, "-5"}, {18, "-1"}, {19, "-30"}, {0, "256"}, {5, "10000"}, {19, "86401"}, {3, "+1"}, {3, "１"}} {
		values := make([]gs.Value, 20)
		for i := range values {
			values[i] = gs.S("0")
		}
		values[c.field] = gs.S(c.value)
		_, err := r6.Summarize([]gs.Value{gs.L(gs.S("One"), gs.S("19"), gs.S("20"), gs.S("1048575"), gs.L(values...))}, gs.S("3"))
		require.Error(t, err, "field %d = %q accepted", c.field, c.value)
	}
	// A player may appear only once in a report.
	_, err = r6.Summarize([]gs.Value{entry("One", 5, entryOpts{}), entry("ONE", 6, entryOpts{})}, gs.S("3"))
	require.Error(t, err, "duplicate player accepted")
	values := []gs.Value{gs.S("255")}
	for range 18 {
		values = append(values, gs.S("9999"))
	}
	values = append(values, gs.S("86400"))
	top, err := r6.Summarize([]gs.Value{gs.L(gs.S("One"), gs.S("19"), gs.S("20"), gs.S("1048575"), gs.L(values...))}, gs.S("3"))
	require.NoError(t, err)
	require.Equal(t, 16*9999, top[0].Kills)
	require.Equal(t, 9999, top[0].Deaths)
	require.Equal(t, 86400, top[0].Seconds)
}

func TestLevelsFollowTheRating(t *testing.T) {
	var got []int
	for _, r := range []int{0, 1000, 1049, 1050, 1749, 1750, 9999} {
		got = append(got, r6.Level(r))
	}
	require.Equal(t, []int{0, 0, 0, 1, 14, 15, 15}, got)
}

func TestSharpshooterPairsCompareFragScores(t *testing.T) {
	ratings := map[string]int{"one": 1000, "two": 1000, "three": 1000}
	require.Equal(t, map[string]int{"one": 8, "two": 8, "three": -16},
		r6.EloChanges([]r6.Summary{player("One", 5, 5, 0, 0), player("Two", 5, 5, 0, 0), player("Three", 5, 1, 0, 0)}, ratings, gs.S("3")))
	// A stronger winner gains less than an even match would give.
	require.Equal(t, map[string]int{"one": 8, "two": -8},
		r6.EloChanges([]r6.Summary{player("One", 5, 2, 0, 0), player("Two", 5, 0, 0, 0)}, map[string]int{"one": 1200, "two": 1000}, gs.S("3")))
	// Players without an account are neither rated nor opponents.
	require.Equal(t, map[string]int{"one": 0},
		r6.EloChanges([]r6.Summary{player("One", 5, 2, 0, 0), player("Guest", 5, 0, 0, 0)}, map[string]int{"one": 1000}, gs.S("3")))
}

func TestSurvivalRewardsSurvivingFirst(t *testing.T) {
	require.Equal(t, map[string]int{"one": 16, "two": -16},
		r6.EloChanges([]r6.Summary{player("One", 5, 0, 0, 0), player("Two", 5, 3, 1, 0)}, map[string]int{"one": 1000, "two": 1000}, gs.S("1")))
}

func TestTeamSurvivalComparesOpposingTeamsOnly(t *testing.T) {
	players := []r6.Summary{player("One", 2, 0, 0, 1), player("Two", 2, 0, 0, 1), player("Three", 3, 0, 0, 0)}
	require.Equal(t, map[string]int{"one": 16, "two": 16, "three": -16},
		r6.EloChanges(players, map[string]int{"one": 1000, "two": 1000, "three": 1000}, gs.S("2")))
}

// Stored ladders run against Memory, and PostgreSQL when
// TUBISOFT_TEST_DATABASE_URL is set (scripts/test-postgres).

type ladderStore interface {
	storage.Store
	storage.R6Ladders
}

func testPostgres(t *testing.T) *storage.Postgres {
	t.Helper()
	p, err := storage.OpenPostgres(context.Background(), storagetest.SchemaURL(t))
	require.NoError(t, err)
	t.Cleanup(p.Close)
	return p
}

func eachStore(t *testing.T, run func(*testing.T, ladderStore)) {
	t.Run("Memory", func(t *testing.T) { run(t, storage.NewMemory()) })
	t.Run("Postgres", func(t *testing.T) { run(t, testPostgres(t)) })
}

// ladderTitle assembles R6 on store and returns it with its match ladder.
func ladderTitle(t *testing.T, store ladderStore) (*titletest.Harness, *r6.Ladder) {
	t.Helper()
	for _, name := range []string{"LadderOne", "LadderTwo"} {
		ok, err := store.CreateAccount(context.Background(), name, "fixture-only")
		require.NoError(t, err, "create %s", name)
		require.True(t, ok, "create %s", name)
	}
	h := titletest.New(t, r6.Definition(), store)
	return h, h.Title.Services.Match.Ladder.(*r6.Ladder)
}

// rankings is the title's proxy ranking hook.
func rankings(h *titletest.Harness) func(context.Context, []gs.Value, string) ([]gs.Value, error) {
	return h.Title.Services.Proxy.Rankings
}

type row struct {
	rank                                                        int
	name                                                        string
	rating, frag, kills, deaths, teamKills, rounds, tr, tw, sec int64
	country                                                     int
}

func boardRows(t *testing.T, l *r6.Ladder, ladder int) []row {
	t.Helper()
	board, err := l.Board(context.Background(), ladder)
	require.NoError(t, err)
	rows := []row{}
	for _, b := range board {
		c := b.R6Counters
		rows = append(rows, row{b.Rank, b.Name, b.Rating, c.FragScore, c.Kills, c.Deaths, c.TeamKills, c.Rounds,
			c.TeamRounds, c.TeamWins, c.Seconds, b.CountryID})
	}
	return rows
}

func TestFinishedMatchesUpdateModeAndOverallLadders(t *testing.T) {
	eachStore(t, func(t *testing.T, store ladderStore) {
		ctx := context.Background()
		_, l := ladderTitle(t, store)
		match := []gs.Value{entry("LadderOne", 5, entryOpts{kills: 3, deaths: 1, seconds: 120}),
			entry("laddertwo", 6, entryOpts{kills: 1, deaths: 3, teamKills: 1, seconds: 120}),
			entry("NoAccount", 7, entryOpts{kills: 9})}
		want := r6.Changes{"ladderone": {Rating: 16, Level: 0}, "laddertwo": {Rating: -16, Level: 0}}
		got, err := l.Provisional(ctx, match, gs.S("3"))
		require.NoError(t, err)
		require.Equal(t, want, got, "provisional")
		require.Empty(t, boardRows(t, l, 3), "provisional stored")
		got, err = l.Record(ctx, match, gs.S("3"))
		require.NoError(t, err)
		require.Equal(t, want, got, "record")
		for _, ladder := range []int{3, 0} {
			require.Equal(t, []row{
				{1, "LadderOne", 1016, 3, 3, 1, 0, 1, 0, 0, 120, 0},
				{2, "LadderTwo", 984, 0, 1, 3, 1, 1, 0, 0, 120, 0}}, boardRows(t, l, ladder), "ladder %d", ladder)
		}
		require.Empty(t, boardRows(t, l, 1), "ladder 1")
		// Unknown modes are not rated.
		got, err = l.Record(ctx, match, gs.Value{})
		require.NoError(t, err)
		require.Equal(t, r6.Changes{}, got, "no mode")
		// Levels change once the rating crosses a 50-point step.
		var result any
		for range 3 {
			result, err = l.Record(ctx, match, gs.S("3"))
			require.NoError(t, err)
		}
		require.IsType(t, r6.Changes{}, result)
		require.Equal(t, 1, result.(r6.Changes)["ladderone"].Level, "level change %v", result)
		board, err := l.Board(ctx, 0)
		require.NoError(t, err)
		require.Equal(t, int64(4), board[0].Matches)
		// Invalid reports store nothing.
		_, err = l.Record(ctx, []gs.Value{gs.S("x")}, gs.S("3"))
		require.Error(t, err, "invalid report recorded")
	})
}

// query is r6_query from tests/test_r6_profile.py.
func query(appID int, product, selection string, columns ...string) []gs.Value {
	values := []gs.Value{gs.S("SharedFixture")}
	if selection == "0" || selection == "3" {
		values = game.Strs("0", "10")
	}
	if selection == "1" {
		values = append(values, gs.S("1"))
	}
	return []gs.Value{gs.S("1"), gs.L(gs.S(strconv.Itoa(appID)), gs.S(product), gs.S("0"), gs.S("1"),
		gs.L(gs.S(selection), gs.L(values...)), gs.L(gs.L(game.Strs(columns...)...), gs.L(), gs.L()))}
}

// rankingQuery is query for R6's own product.
func rankingQuery(appID int, selection string, columns ...string) []gs.Value {
	return query(appID, r6.Info.Product, selection, columns...)
}

func setLadder(fields []gs.Value, ladder string) []gs.Value {
	fields[1].Items[3] = gs.S(ladder)
	return fields
}

func setSelection(fields []gs.Value, values ...string) []gs.Value {
	fields[1].Items[4].Items[1] = gs.L(game.Strs(values...)...)
	return fields
}

func setFilters(fields []gs.Value, filters ...gs.Value) []gs.Value {
	fields[1].Items[5].Items[2] = gs.L(filters...)
	return fields
}

func table(t *testing.T, h *titletest.Harness, fields []gs.Value) []gs.Value {
	t.Helper()
	result, err := rankings(h)(context.Background(), fields, "x")
	require.NoError(t, err)
	return result
}

func texts(v gs.Value) []string {
	out := make([]string, len(v.Items))
	for i, item := range v.Items {
		out[i] = item.Text
	}
	return out
}

func rowPrefixes(tab []gs.Value, n int) [][]string {
	out := [][]string{}
	for _, r := range tab[1].Items[3].Items {
		out = append(out, texts(r)[:n])
	}
	return out
}

func TestRankingQueriesReadTheStoredLadder(t *testing.T) {
	eachStore(t, func(t *testing.T, store ladderStore) {
		ctx := context.Background()
		h, l := ladderTitle(t, store)
		_, err := l.Record(ctx, []gs.Value{entry("LadderOne", 5, entryOpts{kills: 3, deaths: 2}), entry("LadderTwo", 6, entryOpts{kills: 1})}, gs.S("3"))
		require.NoError(t, err)
		columns := []string{"ALIAS", "LEVEL", "RATING", "KILLS", "DEATHS", "RATIO", "GLOBAL_RANK", "TIMEPLAYED"}
		fields := setSelection(setLadder(rankingQuery(5, "2", columns...), "3"), "laddertwo", "Unplayed")
		// Requested columns come first; the rest follow (top-list parser
		// 0x00485410 also reads COUNTRY_ID, which it does not request).
		tab, err := rankings(h)(ctx, fields, "laddertwo")
		require.NoError(t, err)
		inner := tab[1].Items
		titletest.RequireValue(t, gs.S("5"), inner[0], "table %s", servicetest.Show(tab))
		titletest.RequireValue(t, gs.S("2"), inner[1], "table %s", servicetest.Show(tab))
		require.Len(t, inner[2].Items, len(r6.Columns), "table %s", servicetest.Show(tab))
		for i, c := range columns {
			titletest.RequireValue(t, gs.S(c), inner[2].Items[i].Items[0], "column %d", i)
		}
		require.Equal(t, [][]string{
			{"LadderTwo", "0", "984", "1", "0", "100", "2", "60"},
			{"Unplayed", "0", "0", "0", "0", "0", "0", "0"}}, rowPrefixes(tab, len(columns)), "self rows")
		top := setLadder(rankingQuery(6, "3", "ALIAS", "GLOBAL_RANK", "RATING"), "3")
		tab = table(t, h, top)
		found := false
		for _, c := range tab[1].Items[2].Items {
			found = found || gs.L(gs.S("COUNTRY_ID"), gs.S("COUNTRY_ID")).Equal(c)
		}
		require.True(t, found, "COUNTRY_ID column missing")
		require.Equal(t, [][]string{{"LadderOne", "1", "1016"}, {"LadderTwo", "2", "984"}}, rowPrefixes(tab, 3), "top rows")
		around := setSelection(setLadder(rankingQuery(7, "1", "ALIAS", "GLOBAL_RANK"), "0"), "laddertwo", "1")
		require.Equal(t, [][]string{{"LadderTwo", "2"}}, rowPrefixes(table(t, h, around), 2), "around rows")
		// My Rank and the ladder screens send no columns: all are returned.
		mine := setSelection(setLadder(rankingQuery(9, "1"), "3"), "ladderone", "1")
		tab = table(t, h, mine)
		var names []string
		for _, c := range tab[1].Items[2].Items {
			names = append(names, c.Items[0].Text)
		}
		require.Equal(t, r6.Columns, names)
		require.Equal(t, [][]string{{"1", "LadderOne", "0", "1016", "3", "3", "2", "150",
			"0", "1", "0", "0", "0", "60", "0"}}, rowPrefixes(tab, 15), "my rank")
		// Every cell but ALIAS is an integer string (strtol in 0x0043c650).
		for _, r := range tab[1].Items[3].Items {
			for i, cell := range r.Items {
				if i == 1 {
					continue
				}
				_, err := strconv.Atoi(cell.Text)
				require.NoError(t, err, "cell %d %q", i, cell.Text)
			}
		}
		browse := setLadder(rankingQuery(10, "3"), "0")
		require.Len(t, table(t, h, browse)[1].Items[3].Items, 2, "browse rows")
		// Windows take any Unicode decimal digits, as Python's isdecimal did; offsets saturate.
		window := setSelection(setLadder(rankingQuery(13, "3", "ALIAS"), "3"), "0", "\u0661")
		require.Equal(t, [][]string{{"LadderOne"}}, rowPrefixes(table(t, h, window), 1), "Unicode window")
		for _, bad := range [][]string{{"4294967295", "1"}, {"99999999999999999999", "1"}, {"0", "1x"}} {
			titletest.RequireValues(t, []gs.Value{gs.S("1"), gs.L(gs.S("13"), gs.S("0"), gs.L(), gs.L())},
				table(t, h, setSelection(window, bad...)), "window %q", bad)
		}
		// Empty ladders and unranked players keep the empty form.
		empty := rankingQuery(8, "3", "ALIAS", "GLOBAL_RANK", "RATING")
		titletest.RequireValues(t, []gs.Value{gs.S("1"), gs.L(gs.S("8"), gs.S("0"), gs.L(), gs.L())}, table(t, h, empty))
		// COUNTRY_ID is the numeric ID of the stored profile code.
		for name, code := range map[string]string{"LadderOne": "ca", "LadderTwo": "us"} {
			ok, err := store.SetCountry(ctx, name, code)
			require.NoError(t, err, "set country")
			require.True(t, ok, "set country")
		}
		titletest.RequireValue(t, gs.S("153"), table(t, h, mine)[1].Items[3].Items[0].Items[14], "country")
		// A COUNTRY_ID filter keeps that country's rows and global ranks.
		us := setFilters(setLadder(rankingQuery(11, "3", "ALIAS", "GLOBAL_RANK", "COUNTRY_ID"), "3"), countryFilter(309, 0))
		require.Equal(t, [][]string{{"LadderTwo", "2", "309"}}, rowPrefixes(table(t, h, us), 3), "filtered")
		around = setFilters(setSelection(setLadder(rankingQuery(12, "1", "ALIAS", "GLOBAL_RANK"), "3"), "laddertwo", "1"), countryFilter(309, 0))
		require.Equal(t, [][]string{{"LadderTwo", "2"}}, rowPrefixes(table(t, h, around), 2), "filtered around")
		around = setSelection(around, "ladderone", "1")
		titletest.RequireValues(t, []gs.Value{gs.S("1"), gs.L(gs.S("12"), gs.S("0"), gs.L(), gs.L())}, table(t, h, around))
		us = setFilters(us, countryFilter(0, 0))
		require.Len(t, table(t, h, us)[1].Items[3].Items, 2, "No Limit rows")
		us = setFilters(us, gs.B([]byte("COUNTRY_ID")))
		titletest.RequireValues(t, []gs.Value{gs.S("1"), gs.L(gs.S("11"), gs.S("0"), gs.L(), gs.L())}, table(t, h, us))
		// The proxy answers R6 queries from the stored ladder.
		reply, err := proxy.QueryReply(ctx, []gs.Value{gs.S("1281"), gs.S("4"), gs.L(top...)}, "x", rankings(h))
		require.NoError(t, err)
		titletest.RequireValues(t, game.Strs("LadderOne", "1", "1016"), reply[2].Items[1].Items[1].Items[3].Items[0].Items[:3], "proxy reply")
		// Invalid queries are still rejected by the title's validation.
		_, err = rankings(h)(ctx, query(1, "GHOSTRECON2PS2", "2", "ALIAS"), "x")
		require.Error(t, err, "foreign product answered")
	})
}

func TestFullBoardPagesFitTheProxyEncoder(t *testing.T) {
	ctx := context.Background()
	store := storage.NewMemory()
	h, l := ladderTitle(t, store)
	for i := 0; i < 100; i += 2 {
		a, b := fmt.Sprintf("Board%03d", i), fmt.Sprintf("Board%03d", i+1)
		for _, name := range []string{a, b} {
			ok, err := store.CreateAccount(ctx, name, "fixture-only")
			require.NoError(t, err)
			require.True(t, ok)
		}
		_, err := l.Record(ctx, []gs.Value{entry(a, 5, entryOpts{kills: 3}), entry(b, 6, entryOpts{deaths: 3})}, gs.S("3"))
		require.NoError(t, err)
	}
	pages := map[string][]gs.Value{
		"top":    setSelection(setLadder(rankingQuery(6, "3", "ALIAS"), "3"), "0", "100"),
		"around": setSelection(setLadder(rankingQuery(7, "1"), "3"), "Board050", "100"),
	}
	for name, fields := range pages {
		reply, err := proxy.QueryReply(ctx, []gs.Value{gs.S("1281"), gs.S("4"), gs.L(fields...)}, "x", rankings(h))
		require.NoError(t, err, name)
		_, err = gs.Encode(reply)
		require.NoError(t, err, "%s page does not encode", name)
		inner := reply[2].Items[1].Items[1].Items
		titletest.RequireValue(t, gs.S("100"), inner[1], "%s total", name)
		require.Len(t, inner[2].Items, len(r6.Columns), "%s columns", name)
		require.NotEmpty(t, inner[3].Items, name)
		require.LessOrEqual(t, len(inner[3].Items), 100, "%s rows", name)
	}
	// Duplicate requested columns fall back to the empty table.
	dup := setLadder(rankingQuery(8, "3", "ALIAS", "ALIAS"), "3")
	titletest.RequireValues(t, []gs.Value{gs.S("1"), gs.L(gs.S("8"), gs.S("0"), gs.L(), gs.L())}, table(t, h, dup))
}

func TestSelfQueriesValidateAliasesWithoutColumns(t *testing.T) {
	h, _ := ladderTitle(t, storage.NewMemory())
	for name, aliases := range map[string][]string{"empty alias": {""}, "none": {}, "too long": {strings.Repeat("a", 0x81)}} {
		fields := setSelection(setLadder(rankingQuery(5, "2"), "3"), aliases...)
		_, err := rankings(h)(context.Background(), fields, "x")
		require.Error(t, err, name)
		_, err = r6.DefaultRanking(r6.Info.Product, fields)
		require.Error(t, err, name)
	}
	ok := setSelection(setLadder(rankingQuery(5, "2"), "3"), "LadderOne")
	require.Len(t, table(t, h, ok)[1].Items[3].Items, 1, "valid self query")
}

// TestAFullRoomsResultsFitTheGSLimits: a report from the largest room R6
// registration accepts (64 players) decodes, and its results event encodes.
func TestAFullRoomsResultsFitTheGSLimits(t *testing.T) {
	entries := make([]gs.Value, 64)
	for i := range entries {
		entries[i] = entry(fmt.Sprintf("Player%02d", i), 2+i%2, entryOpts{kills: 3, deaths: 2})
	}
	report := []gs.Value{gs.S("30"), gs.L(append([]gs.Value{gs.S("1"), gs.S("0")}, entries...)...)}
	encoded, err := gs.Encode(report)
	require.NoError(t, err, "report encodes")
	decoded, err := gs.Decode(encoded)
	require.NoError(t, err, "report decodes")
	require.Len(t, decoded[1].Items, 66)

	event, err := matchCodec(newTitle(t)).MatchResultsEvent("1", entries, gs.S("3"), nil)
	require.NoError(t, err)
	_, err = gs.Encode(event)
	require.NoError(t, err, "results event encodes")
}
