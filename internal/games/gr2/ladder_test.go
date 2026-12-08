package gr2_test

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/gr2"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/ladder"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/proxy"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

// Ported from tests/test_gr2_ladder.py. Its configuration test (results port
// and keyring configured together, native rankings off by default) is
// internal/app's TestResultsAndRankings.

func strs(texts ...string) []gs.Value {
	out := make([]gs.Value, len(texts))
	for i, t := range texts {
		out[i] = gs.S(t)
	}
	return out
}

// show renders values compactly for failure messages.
func show(values []gs.Value) string {
	parts := make([]string, len(values))
	for i, v := range values {
		switch v.Kind {
		case gs.String:
			parts[i] = strconv.Quote(v.Text)
		case gs.Binary:
			parts[i] = "b" + strconv.Quote(string(v.Bytes))
		case gs.List:
			parts[i] = show(v.Items)
		}
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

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
	profile  *gr2.Profile
	rankings proxy.RankingStore
}

func newRankingFixture(t *testing.T) *rankingFixture {
	memory := storage.NewMemory()
	for _, name := range []string{"First", "Second"} {
		if ok, err := memory.CreateAccount(context.Background(), name, "fixture-password"); !ok || err != nil {
			t.Fatal(err)
		}
	}
	f := &rankingFixture{t: t, ladder: ladder.New(memory), profile: gr2.New(gr2.Info)}
	f.rankings = gr2.Rankings(f.ladder)
	f.record(matchReport("assault", 1, gr2.Info.Product))
	return f
}

func (f *rankingFixture) record(r ladder.Report) {
	f.t.Helper()
	if _, err := f.ladder.Record(context.Background(), r); err != nil {
		f.t.Fatal(err)
	}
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

func (f *rankingFixture) reply(fields []gs.Value, rankings proxy.RankingStore) []gs.Value {
	f.t.Helper()
	reply, err := proxy.QueryReply(context.Background(), f.profile, fields, "First", rankings)
	if err != nil {
		f.t.Fatal(err)
	}
	return reply
}

// table is the reply's ['1', [app id, total, columns, rows]].
func table(reply []gs.Value) []gs.Value { return reply[2].Items[1].Items }

var emptyTable = []gs.Value{gs.S("1"), gs.L(gs.S("900"), gs.S("0"), gs.L(), gs.L())}

func TestNativeTablePreservesBothIDsMetadataAndStringCells(t *testing.T) {
	f := newRankingFixture(t)
	reply := f.reply(request("1"), f.rankings)
	encoded, err := gs.Encode(reply)
	if err != nil {
		t.Fatal(err)
	}
	if decoded, err := gs.Decode(encoded); err != nil || !gs.EqualValues(decoded, reply) {
		t.Fatalf("round trip %s, %v", show(decoded), err)
	}
	if !gs.EqualValues(reply[:2], strs("1281", "17")) || !reply[2].Items[0].Is("38") {
		t.Fatalf("envelope %s", show(reply))
	}
	tbl := table(reply)
	if !tbl[0].Is("1") {
		t.Fatalf("table %s", show(tbl))
	}
	body := tbl[1].Items
	if !gs.EqualValues(body[:2], strs("900", "2")) {
		t.Fatalf("ids %s", show(body))
	}
	var columns []gs.Value
	for _, c := range gr2.Columns {
		columns = append(columns, gs.L(gs.S(c[0]), gs.S(c[1])))
	}
	if !gs.EqualValues(body[2].Items, columns) {
		t.Fatalf("columns %s", show(body[2].Items))
	}
	rows := body[3].Items
	if len(rows) != 2 ||
		!gs.EqualValues(rows[0].Items, strs("1", "First", "", "0", "0", "1", "3", "0", "1")) ||
		!gs.EqualValues(rows[1].Items, strs("2", "Second", "", "0", "0", "0", "1", "0", "1")) {
		t.Fatalf("rows %s", show(rows))
	}
}

func TestLadderScopesAndDefaultUnrankedReplyRemainSeparate(t *testing.T) {
	f := newRankingFixture(t)
	if got := table(f.reply(request("1"), nil)); !gs.EqualValues(got, emptyTable) {
		t.Fatalf("without a store %s", show(got))
	}
	for _, number := range []string{"2", "3", "4"} {
		if got := table(f.reply(request(number), f.rankings)); !gs.EqualValues(got, emptyTable) {
			t.Fatalf("ladder %s: %s", number, show(got))
		}
	}
	f.record(matchReport("sabotage", 2, gr2.Info.Product))
	overall := f.reply(request("0"), f.rankings)
	first := table(overall)[1].Items[3].Items[0].Items
	if !gs.EqualValues(first[5:7], strs("2", "6")) {
		t.Fatalf("overall %s", show(first))
	}
	f.record(matchReport("deathmatch", 3, "XIIIPS2US"))
	if got := f.reply(request("0"), f.rankings); !gs.EqualValues(got, overall) {
		t.Fatalf("another title changed the board: %s", show(got))
	}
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
		if got := table(f.reply(fields, f.rankings)); !gs.EqualValues(got, emptyTable) {
			t.Fatalf("part %d: %s", c.part, show(got))
		}
	}
	many := make([]string, 101)
	for i := range many {
		many[i] = "First"
	}
	if _, err := proxy.QueryReply(context.Background(), f.profile, request("1", many...), "First", f.rankings); err == nil {
		t.Fatal("101 aliases accepted")
	}
	for _, bad := range [][]string{{""}, {strings.Repeat("é", 129)}} {
		if _, err := proxy.QueryReply(context.Background(), f.profile, request("1", bad...), "First", f.rankings); err == nil {
			t.Fatalf("alias %q accepted", bad)
		}
	}
	if got := table(f.reply(request("1", "unknown"), f.rankings)); !gs.EqualValues(got, emptyTable) {
		t.Fatalf("unknown alias %s", show(got))
	}
	// The known column names alone select the full table.
	fields := request("1")
	fields[2].Items[1].Items[5] = gs.L(gs.L(strs("ALIAS", "SCORE")...), gs.L(), gs.L())
	if got := table(f.reply(fields, f.rankings)); !got[1].Items[1].Is("2") {
		t.Fatalf("known columns %s", show(got))
	}
	// RankingTable's validation still applies first.
	fields = request("5")
	if _, err := proxy.QueryReply(context.Background(), f.profile, fields, "First", f.rankings); err == nil {
		t.Fatal("ladder 5 accepted")
	}
}
