package gr2_test

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/gr2"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/ladder"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/proxy"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/servicetest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/titletest"
)

// Ported from tests/test_gr2_ladder.py. Its configuration test (results port
// and keyring configured together, native rankings off by default) is
// internal/app's TestResultsAndRankings.

func matchReport(mode string, round int64, product string) ladder.Report {
	r := ladder.Report{Schema: ladder.Schema, Product: product, Mode: mode, Worker: "fixture-worker",
		Match: "fixture-match", Round: round, Winner: 2, Ranked: true}
	r.Players = []ladder.Player{
		{Slot: 0, Account: "First", Team: 2, Stats: ladder.Stats{Kills: 3, Deaths: 1, Shots: 4, Hits: 5, PlayMS: 1000}},
		{Slot: 1, Account: "Second", Team: 3, Stats: ladder.Stats{Kills: 1, Deaths: 1, Shots: 4, Hits: 5, PlayMS: 1000}},
	}
	return r
}

type rankingFixture struct {
	t        *testing.T
	ladder   *ladder.Ladder
	rankings proxy.RankingStore
}

func newRankingFixture(t *testing.T) *rankingFixture {
	memory := storage.NewMemory()
	for _, name := range []string{"First", "Second"} {
		ok, err := memory.CreateAccount(context.Background(), name, "fixture-password")
		require.NoError(t, err)
		require.True(t, ok, "create %s", name)
	}
	f := &rankingFixture{t: t, ladder: ladder.New(memory)}
	f.rankings = gr2.Rankings(f.ladder)
	f.record(matchReport("assault", 1, gr2.Info.Product))
	return f
}

func (f *rankingFixture) record(r ladder.Report) {
	f.t.Helper()
	_, err := f.ladder.Record(context.Background(), r)
	require.NoError(f.t, err)
}

// request is test_proxy's query() with a ladder number and alias selection.
func request(ladderNumber string, aliases ...string) []gs.Value {
	if aliases == nil {
		aliases = []string{"FIRST", "Second", "first", "unknown"}
	}
	return []gs.Value{gs.S("1281"), gs.S("17"), gs.L(gs.S("1"), gs.L(
		gs.S("900"), gs.S("GHOSTRECON2PS2"), gs.S("0"), gs.S(ladderNumber),
		gs.L(gs.S("4"), gs.L(strs(aliases...)...)), gs.L(gs.L(), gs.L(), gs.L())))}
}

// query is proxy.QueryReply over GR2's tables: the native store's when
// rankings is not nil, else the empty table.
func query(fields []gs.Value, rankings proxy.RankingStore) ([]gs.Value, error) {
	return proxy.QueryReply(context.Background(), fields, "First",
		func(ctx context.Context, fields []gs.Value, _ string) ([]gs.Value, error) {
			if rankings == nil {
				return gr2.RankingTable(gr2.Info, fields)
			}
			return gr2.StoreRankingTable(ctx, gr2.Info, fields, rankings)
		})
}

func (f *rankingFixture) reply(fields []gs.Value, rankings proxy.RankingStore) []gs.Value {
	f.t.Helper()
	reply, err := query(fields, rankings)
	require.NoError(f.t, err)
	return reply
}

// table is the reply's ['1', [app id, total, columns, rows]].
func table(reply []gs.Value) []gs.Value { return reply[2].Items[1].Items }

var emptyTable = []gs.Value{gs.S("1"), gs.L(gs.S("900"), gs.S("0"), gs.L(), gs.L())}

func TestNativeTablePreservesBothIDsMetadataAndStringCells(t *testing.T) {
	f := newRankingFixture(t)
	reply := f.reply(request("1"), f.rankings)
	encoded, err := gs.Encode(reply)
	require.NoError(t, err)
	decoded, err := gs.Decode(encoded)
	require.NoError(t, err)
	titletest.RequireValues(t, reply, decoded, "round trip")
	titletest.RequireValues(t, strs("1281", "17"), reply[:2], "envelope")
	titletest.RequireValue(t, gs.S("38"), reply[2].Items[0], "envelope")
	tbl := table(reply)
	titletest.RequireValue(t, gs.S("1"), tbl[0], "table")
	body := tbl[1].Items
	titletest.RequireValues(t, strs("900", "2"), body[:2], "ids")
	columns := []gs.Value{
		gs.L(strs("GLOBAL_RANK", "integer")...), gs.L(strs("ALIAS", "string")...), gs.L(strs("COUNTRY", "string")...),
		gs.L(strs("COUNTRY_ID", "integer")...), gs.L(strs("GRADE", "integer")...), gs.L(strs("SCORE", "integer")...),
		gs.L(strs("KILL", "integer")...), gs.L(strs("TEAMKILL", "integer")...), gs.L(strs("DEATH", "integer")...),
	}
	titletest.RequireValues(t, columns, body[2].Items, "columns")
	rows := body[3].Items
	require.Len(t, rows, 2)
	titletest.RequireValues(t, strs("1", "First", "", "0", "0", "1", "3", "0", "1"), rows[0].Items, "first row")
	titletest.RequireValues(t, strs("2", "Second", "", "0", "0", "0", "1", "0", "1"), rows[1].Items, "second row")
}

func TestLadderScopesAndDefaultUnrankedReplyRemainSeparate(t *testing.T) {
	f := newRankingFixture(t)
	titletest.RequireValues(t, emptyTable, table(f.reply(request("1"), nil)), "without a store")
	for _, number := range []string{"2", "3", "4"} {
		titletest.RequireValues(t, emptyTable, table(f.reply(request(number), f.rankings)), "ladder %s", number)
	}
	f.record(matchReport("sabotage", 2, gr2.Info.Product))
	overall := f.reply(request("0"), f.rankings)
	first := table(overall)[1].Items[3].Items[0].Items
	titletest.RequireValues(t, strs("2", "6"), first[5:7], "overall %s", servicetest.Show(first))
	f.record(matchReport("deathmatch", 3, "XIIIPS2US"))
	titletest.RequireValues(t, overall, f.reply(request("0"), f.rankings), "another title changed the board")
}

func TestUnknownSelectionSortOrColumnKeepsEmptySuccess(t *testing.T) {
	f := newRankingFixture(t)
	for _, c := range []struct {
		part  int
		value gs.Value
	}{
		{4, gs.L(gs.S("0"), gs.L(strs("1", "10")...))},
		{5, gs.L(gs.L(gs.S("NOT_A_COLUMN")), gs.L(), gs.L())},
		{5, gs.L(gs.L(), gs.L(gs.S("SCORE")), gs.L())},
		{5, gs.L(gs.L(), gs.L(), gs.L(gs.S("opaque-filter")))},
	} {
		fields := request("1")
		fields[2].Items[1].Items[c.part] = c.value
		titletest.RequireValues(t, emptyTable, table(f.reply(fields, f.rankings)), "part %d", c.part)
	}
	many := make([]string, 101)
	for i := range many {
		many[i] = "First"
	}
	_, err := query(request("1", many...), f.rankings)
	require.Error(t, err, "101 aliases accepted")
	for _, bad := range [][]string{{""}, {strings.Repeat("é", 129)}} {
		_, err := query(request("1", bad...), f.rankings)
		require.Error(t, err, "alias %q accepted", bad)
	}
	titletest.RequireValues(t, emptyTable, table(f.reply(request("1", "unknown"), f.rankings)), "unknown alias")
	// The known column names alone select the full table.
	fields := request("1")
	fields[2].Items[1].Items[5] = gs.L(gs.L(strs("ALIAS", "SCORE")...), gs.L(), gs.L())
	got := table(f.reply(fields, f.rankings))
	titletest.RequireValue(t, gs.S("2"), got[1].Items[1], "known columns %s", servicetest.Show(got))
	// RankingTable's validation still applies first.
	fields = request("5")
	_, err = query(fields, f.rankings)
	require.Error(t, err, "ladder 5 accepted")
}
