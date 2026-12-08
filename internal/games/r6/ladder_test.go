package r6

// Ports tests/test_r6_ladder.py: stored ladders and the Tubisoft Elo rating
// (not Ubisoft's formula).

import (
	"context"
	"encoding/binary"
	"fmt"
	"net/url"
	"os"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/proxy"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/title/titletest"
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
	b := make([]byte, FilterSize)
	copy(b, "COUNTRY_ID")
	binary.LittleEndian.PutUint32(b[FilterNameSize:], uint32(operator))
	binary.LittleEndian.PutUint32(b[FilterNameSize+4:], uint32(value))
	return gs.B(b)
}

func player(name string, team, frag, deaths, wins int) Summary {
	return Summary{Name: name, Team: team, FragScore: frag, Kills: frag, Deaths: deaths, Rounds: 1, TeamWins: wins, Seconds: 60}
}

func TestCountryIDsFollowTheGameLists(t *testing.T) {
	if len(CountryIDs) != 240 {
		t.Fatalf("%d country IDs", len(CountryIDs))
	}
	var got []int
	for _, code := range []string{"ca", "CA", "us", "uk", "de", "nll", "", "zz"} {
		got = append(got, CountryID(code))
	}
	if !reflect.DeepEqual(got, []int{153, 153, 309, 308, 35, 0, 0, 0}) {
		t.Fatalf("country IDs %v", got)
	}
	filters, err := RankingFilters(gs.L(countryFilter(153, 0)))
	if err != nil || !reflect.DeepEqual(filters, []Filter{{"COUNTRY_ID", 0, 153}}) {
		t.Fatalf("filters %v %v", filters, err)
	}
	if _, err := RankingFilters(gs.L(gs.S("COUNTRY_ID"))); err == nil {
		t.Fatal("text filter accepted")
	}
	if _, err := RankingFilters(gs.L(gs.B([]byte("COUNTRY_ID")))); err == nil {
		t.Fatal("short filter accepted")
	}
}

func TestSummaryFields(t *testing.T) {
	got, err := Summarize([]gs.Value{entry("One", 5, entryOpts{kills: 2, deaths: 3, teamKills: 1, seconds: 90, victimLevel: 4})}, gs.S("3"))
	want := Summary{"One", 5, 1, 2, 3, 1, 1, 0, 0, 90}
	if err != nil || len(got) != 1 || got[0] != want {
		t.Fatalf("summary %+v %v", got, err)
	}
	if _, err := Summarize([]gs.Value{gs.L(gs.S("One"), gs.S("19"), gs.S("20"), gs.S("1"), gs.L(gs.S("x")))}, gs.S("3")); err == nil {
		t.Fatal("non-numeric value accepted")
	}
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
		if _, err := Summarize([]gs.Value{gs.L(gs.S("One"), gs.S("19"), gs.S("20"), gs.S("1048575"), gs.L(values...))}, gs.S("3")); err == nil {
			t.Fatalf("field %d = %q accepted", c.field, c.value)
		}
	}
	// A player may appear only once in a report.
	if _, err := Summarize([]gs.Value{entry("One", 5, entryOpts{}), entry("ONE", 6, entryOpts{})}, gs.S("3")); err == nil {
		t.Fatal("duplicate player accepted")
	}
	values := []gs.Value{gs.S("255")}
	for range 18 {
		values = append(values, gs.S("9999"))
	}
	values = append(values, gs.S("86400"))
	top, err := Summarize([]gs.Value{gs.L(gs.S("One"), gs.S("19"), gs.S("20"), gs.S("1048575"), gs.L(values...))}, gs.S("3"))
	if err != nil || top[0].Kills != 16*9999 || top[0].Deaths != 9999 || top[0].Seconds != 86400 {
		t.Fatalf("maximum %+v %v", top, err)
	}
}

func TestLevelsFollowTheRating(t *testing.T) {
	var got []int
	for _, r := range []int{0, 1000, 1049, 1050, 1749, 1750, 9999} {
		got = append(got, Level(r))
	}
	if !reflect.DeepEqual(got, []int{0, 0, 0, 1, 14, 15, 15}) {
		t.Fatalf("levels %v", got)
	}
}

func checkChanges(t *testing.T, got, want map[string]int) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("changes %v, want %v", got, want)
	}
}

func TestSharpshooterPairsCompareFragScores(t *testing.T) {
	ratings := map[string]int{"one": 1000, "two": 1000, "three": 1000}
	checkChanges(t, EloChanges([]Summary{player("One", 5, 5, 0, 0), player("Two", 5, 5, 0, 0), player("Three", 5, 1, 0, 0)}, ratings, gs.S("3")),
		map[string]int{"one": 8, "two": 8, "three": -16})
	// A stronger winner gains less than an even match would give.
	checkChanges(t, EloChanges([]Summary{player("One", 5, 2, 0, 0), player("Two", 5, 0, 0, 0)}, map[string]int{"one": 1200, "two": 1000}, gs.S("3")),
		map[string]int{"one": 8, "two": -8})
	// Players without an account are neither rated nor opponents.
	checkChanges(t, EloChanges([]Summary{player("One", 5, 2, 0, 0), player("Guest", 5, 0, 0, 0)}, map[string]int{"one": 1000}, gs.S("3")),
		map[string]int{"one": 0})
}

func TestSurvivalRewardsSurvivingFirst(t *testing.T) {
	checkChanges(t, EloChanges([]Summary{player("One", 5, 0, 0, 0), player("Two", 5, 3, 1, 0)}, map[string]int{"one": 1000, "two": 1000}, gs.S("1")),
		map[string]int{"one": 16, "two": -16})
}

func TestTeamSurvivalComparesOpposingTeamsOnly(t *testing.T) {
	players := []Summary{player("One", 2, 0, 0, 1), player("Two", 2, 0, 0, 1), player("Three", 3, 0, 0, 0)}
	checkChanges(t, EloChanges(players, map[string]int{"one": 1000, "two": 1000, "three": 1000}, gs.S("2")),
		map[string]int{"one": 16, "two": 16, "three": -16})
}

// Stored ladders run against Memory, and PostgreSQL when
// TUBISOFT_TEST_DATABASE_URL is set (scripts/test-postgres).

type ladderStore interface {
	storage.Store
	storage.R6Ladders
}

func testPostgres(t *testing.T) *storage.Postgres {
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
	schema := fmt.Sprintf("r6_test_%d", time.Now().UnixNano())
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
	p, err := storage.OpenPostgres(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

func eachStore(t *testing.T, run func(*testing.T, ladderStore)) {
	t.Run("Memory", func(t *testing.T) { run(t, storage.NewMemory()) })
	t.Run("Postgres", func(t *testing.T) { run(t, testPostgres(t)) })
}

// storedLadder assembles R6 on store and returns it with its match ladder.
func storedLadder(t *testing.T, store ladderStore) (*titletest.Harness, *Ladder) {
	t.Helper()
	for _, name := range []string{"LadderOne", "LadderTwo"} {
		if ok, err := store.CreateAccount(context.Background(), name, "fixture-only"); err != nil || !ok {
			t.Fatalf("create %s: %v", name, err)
		}
	}
	h := titletest.New(t, Definition(), store)
	return h, h.Title.Services.Match.Ladder.(*Ladder)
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

func boardRows(t *testing.T, l *Ladder, ladder int) []row {
	t.Helper()
	board, err := l.Board(context.Background(), ladder)
	if err != nil {
		t.Fatal(err)
	}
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
		_, l := storedLadder(t, store)
		match := []gs.Value{entry("LadderOne", 5, entryOpts{kills: 3, deaths: 1, seconds: 120}),
			entry("laddertwo", 6, entryOpts{kills: 1, deaths: 3, teamKills: 1, seconds: 120}),
			entry("NoAccount", 7, entryOpts{kills: 9})}
		want := Changes{"ladderone": {16, 0}, "laddertwo": {-16, 0}}
		if got, err := l.Provisional(ctx, match, gs.S("3")); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("provisional %v %v", got, err)
		}
		if rows := boardRows(t, l, 3); len(rows) != 0 {
			t.Fatalf("provisional stored %v", rows)
		}
		if got, err := l.Record(ctx, match, gs.S("3")); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("record %v %v", got, err)
		}
		for _, ladder := range []int{3, 0} {
			if rows := boardRows(t, l, ladder); !reflect.DeepEqual(rows, []row{
				{1, "LadderOne", 1016, 3, 3, 1, 0, 1, 0, 0, 120, 0},
				{2, "LadderTwo", 984, 0, 1, 3, 1, 1, 0, 0, 120, 0}}) {
				t.Fatalf("ladder %d: %v", ladder, rows)
			}
		}
		if rows := boardRows(t, l, 1); len(rows) != 0 {
			t.Fatalf("ladder 1: %v", rows)
		}
		// Unknown modes are not rated.
		if got, err := l.Record(ctx, match, gs.Value{}); err != nil || !reflect.DeepEqual(got, Changes{}) {
			t.Fatalf("no mode: %v %v", got, err)
		}
		// Levels change once the rating crosses a 50-point step.
		var result any
		for range 3 {
			var err error
			if result, err = l.Record(ctx, match, gs.S("3")); err != nil {
				t.Fatal(err)
			}
		}
		if result.(Changes)["ladderone"].Level != 1 {
			t.Fatalf("level change %v", result)
		}
		board, err := l.Board(ctx, 0)
		if err != nil || board[0].Matches != 4 {
			t.Fatalf("matches %v %v", board, err)
		}
		// Invalid reports store nothing.
		if _, err := l.Record(ctx, []gs.Value{gs.S("x")}, gs.S("3")); err == nil {
			t.Fatal("invalid report recorded")
		}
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

func r6Query(appID int, selection string, columns ...string) []gs.Value {
	return query(appID, Info.Product, selection, columns...)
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
	if err != nil {
		t.Fatal(err)
	}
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

func checkTable(t *testing.T, got []gs.Value, want ...gs.Value) {
	t.Helper()
	if !gs.EqualValues(got, want) {
		t.Fatalf("table %v, want %v", got, want)
	}
}

func TestRankingQueriesReadTheStoredLadder(t *testing.T) {
	eachStore(t, func(t *testing.T, store ladderStore) {
		ctx := context.Background()
		h, l := storedLadder(t, store)
		if _, err := l.Record(ctx, []gs.Value{entry("LadderOne", 5, entryOpts{kills: 3, deaths: 2}), entry("LadderTwo", 6, entryOpts{kills: 1})}, gs.S("3")); err != nil {
			t.Fatal(err)
		}
		columns := []string{"ALIAS", "LEVEL", "RATING", "KILLS", "DEATHS", "RATIO", "GLOBAL_RANK", "TIMEPLAYED"}
		fields := setSelection(setLadder(r6Query(5, "2", columns...), "3"), "laddertwo", "Unplayed")
		// Requested columns come first; the rest follow (top-list parser
		// 0x00485410 also reads COUNTRY_ID, which it does not request).
		tab, err := rankings(h)(ctx, fields, "laddertwo")
		if err != nil {
			t.Fatal(err)
		}
		inner := tab[1].Items
		if !inner[0].Is("5") || !inner[1].Is("2") || len(inner[2].Items) != len(Columns) {
			t.Fatalf("table %v", tab)
		}
		for i, c := range columns {
			if !inner[2].Items[i].Items[0].Is(c) {
				t.Fatalf("column %d %v", i, inner[2].Items[i])
			}
		}
		if got := rowPrefixes(tab, len(columns)); !reflect.DeepEqual(got, [][]string{
			{"LadderTwo", "0", "984", "1", "0", "100", "2", "60"},
			{"Unplayed", "0", "0", "0", "0", "0", "0", "0"}}) {
			t.Fatalf("self rows %v", got)
		}
		top := setLadder(r6Query(6, "3", "ALIAS", "GLOBAL_RANK", "RATING"), "3")
		tab = table(t, h, top)
		found := false
		for _, c := range tab[1].Items[2].Items {
			found = found || gs.L(gs.S("COUNTRY_ID"), gs.S("COUNTRY_ID")).Equal(c)
		}
		if !found {
			t.Fatal("COUNTRY_ID column missing")
		}
		if got := rowPrefixes(tab, 3); !reflect.DeepEqual(got, [][]string{{"LadderOne", "1", "1016"}, {"LadderTwo", "2", "984"}}) {
			t.Fatalf("top rows %v", got)
		}
		around := setSelection(setLadder(r6Query(7, "1", "ALIAS", "GLOBAL_RANK"), "0"), "laddertwo", "1")
		if got := rowPrefixes(table(t, h, around), 2); !reflect.DeepEqual(got, [][]string{{"LadderTwo", "2"}}) {
			t.Fatalf("around rows %v", got)
		}
		// My Rank and the ladder screens send no columns: all are returned.
		mine := setSelection(setLadder(r6Query(9, "1"), "3"), "ladderone", "1")
		tab = table(t, h, mine)
		var names []string
		for _, c := range tab[1].Items[2].Items {
			names = append(names, c.Items[0].Text)
		}
		if !reflect.DeepEqual(names, Columns) {
			t.Fatalf("columns %v", names)
		}
		if got := rowPrefixes(tab, 15); !reflect.DeepEqual(got, [][]string{{"1", "LadderOne", "0", "1016", "3", "3", "2", "150",
			"0", "1", "0", "0", "0", "60", "0"}}) {
			t.Fatalf("my rank %v", got)
		}
		// Every cell but ALIAS is an integer string (strtol in 0x0043c650).
		for _, r := range tab[1].Items[3].Items {
			for i, cell := range r.Items {
				if _, err := strconv.Atoi(cell.Text); i != 1 && err != nil {
					t.Fatalf("cell %d %q", i, cell.Text)
				}
			}
		}
		browse := setLadder(r6Query(10, "3"), "0")
		if n := len(table(t, h, browse)[1].Items[3].Items); n != 2 {
			t.Fatalf("browse rows %d", n)
		}
		// Empty ladders and unranked players keep the empty form.
		empty := r6Query(8, "3", "ALIAS", "GLOBAL_RANK", "RATING")
		checkTable(t, table(t, h, empty), gs.S("1"), gs.L(gs.S("8"), gs.S("0"), gs.L(), gs.L()))
		// COUNTRY_ID is the numeric ID of the stored profile code.
		for name, code := range map[string]string{"LadderOne": "ca", "LadderTwo": "us"} {
			if ok, err := store.SetCountry(ctx, name, code); err != nil || !ok {
				t.Fatalf("set country: %v", err)
			}
		}
		if cell := table(t, h, mine)[1].Items[3].Items[0].Items[14]; !cell.Is("153") {
			t.Fatalf("country %v", cell)
		}
		// A COUNTRY_ID filter keeps that country's rows and global ranks.
		us := setFilters(setLadder(r6Query(11, "3", "ALIAS", "GLOBAL_RANK", "COUNTRY_ID"), "3"), countryFilter(309, 0))
		if got := rowPrefixes(table(t, h, us), 3); !reflect.DeepEqual(got, [][]string{{"LadderTwo", "2", "309"}}) {
			t.Fatalf("filtered %v", got)
		}
		around = setFilters(setSelection(setLadder(r6Query(12, "1", "ALIAS", "GLOBAL_RANK"), "3"), "laddertwo", "1"), countryFilter(309, 0))
		if got := rowPrefixes(table(t, h, around), 2); !reflect.DeepEqual(got, [][]string{{"LadderTwo", "2"}}) {
			t.Fatalf("filtered around %v", got)
		}
		around = setSelection(around, "ladderone", "1")
		checkTable(t, table(t, h, around), gs.S("1"), gs.L(gs.S("12"), gs.S("0"), gs.L(), gs.L()))
		us = setFilters(us, countryFilter(0, 0))
		if n := len(table(t, h, us)[1].Items[3].Items); n != 2 {
			t.Fatalf("No Limit rows %d", n)
		}
		us = setFilters(us, gs.B([]byte("COUNTRY_ID")))
		checkTable(t, table(t, h, us), gs.S("1"), gs.L(gs.S("11"), gs.S("0"), gs.L(), gs.L()))
		// The proxy answers R6 queries from the stored ladder.
		reply, err := proxy.QueryReply(ctx, []gs.Value{gs.S("1281"), gs.S("4"), gs.L(top...)}, "x", rankings(h))
		if err != nil || !gs.EqualValues(reply[2].Items[1].Items[1].Items[3].Items[0].Items[:3], game.Strs("LadderOne", "1", "1016")) {
			t.Fatalf("proxy reply %v %v", reply, err)
		}
		// Invalid queries are still rejected by the title's validation.
		if _, err := rankings(h)(ctx, query(1, "GHOSTRECON2PS2", "2", "ALIAS"), "x"); err == nil {
			t.Fatal("foreign product answered")
		}
	})
}
