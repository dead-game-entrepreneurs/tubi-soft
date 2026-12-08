package storage

import (
	"context"
	"testing"
)

var biaTests = []struct {
	name string
	run  func(*testing.T, BIALadders, Accounts)
}{
	{"VersusTotalsAndBoard", testBIAVersus},
	{"SkirmishBoards", testEIBSkirmish},
}

func TestMemoryBIALadders(t *testing.T) {
	for _, test := range biaTests {
		t.Run(test.name, func(t *testing.T) {
			m := NewMemory()
			test.run(t, m, m)
		})
	}
}

func TestPostgresBIALadders(t *testing.T) {
	testSchemaURL(t) // skips without a database
	for _, test := range biaTests {
		t.Run(test.name, func(t *testing.T) {
			p := openTestPostgres(t)
			test.run(t, p, p)
		})
	}
}

func biaAccounts(t *testing.T, accounts Accounts, names ...string) {
	t.Helper()
	for _, name := range names {
		ok, err := accounts.CreateAccount(context.Background(), name, "fixture-only")
		if err != nil || !ok {
			t.Fatalf("create %s: %v", name, err)
		}
	}
}

func testBIAVersus(t *testing.T, store BIALadders, accounts Accounts) {
	ctx := context.Background()
	biaAccounts(t, accounts, "Able", "Baker", "Charlie")
	able := BIACounters{Score: 3, Kills: 3, Deaths: 1, Fired: 20, Hits: 10, RankedRounds: 1, RankedWins: 1,
		AxisMatches: 1, PlayTime: 300}
	baker := BIACounters{Score: 1, Kills: 1, Deaths: 3, Fired: 10, Hits: 2, RankedRounds: 1, AllyMatches: 1, PlayTime: 300}
	results := []BIAResult{{"able", able}, {"baker", baker}, {"noaccount", able}, {"Able", able}}
	first, err := store.BIAAddVersus(ctx, BIALadder, results)
	if err != nil {
		t.Fatal(err)
	}
	// Unknown and unfolded keys are skipped.
	if len(first) != 2 || first["able"] != able || first["baker"] != baker {
		t.Fatalf("first totals %+v", first)
	}
	second, err := store.BIAAddVersus(ctx, BIALadder, results[:1])
	if err != nil {
		t.Fatal(err)
	}
	if got := second["able"]; got.Score != 6 || got.Kills != 6 || got.RankedWins != 2 || got.PlayTime != 600 {
		t.Fatalf("second totals %+v", got)
	}
	// Charlie ties Baker on score and ranked wins; the key decides.
	if _, err := store.BIAAddVersus(ctx, BIALadder, []BIAResult{{"charlie", BIACounters{Score: 1}}}); err != nil {
		t.Fatal(err)
	}
	board, err := store.BIAVersusBoard(ctx, BIALadder)
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, row := range board {
		order = append(order, row.Name)
	}
	if len(board) != 3 || order[0] != "Able" || order[1] != "Baker" || order[2] != "Charlie" {
		t.Fatalf("board %v", order)
	}
	if board[0].Matches != 2 || board[0].Key != "able" || board[0].UpdatedAt.IsZero() {
		t.Fatalf("row %+v", board[0])
	}
	// Earned in Blood's versus table is separate.
	other, err := store.BIAVersusBoard(ctx, EIBLadder)
	if err != nil || len(other) != 0 {
		t.Fatalf("eib board %v %v", other, err)
	}
	if _, err := store.BIAVersusBoard(ctx, BIATable(9)); err == nil {
		t.Fatal("unknown table accepted")
	}
}

func testEIBSkirmish(t *testing.T, store BIALadders, accounts Accounts) {
	ctx := context.Background()
	biaAccounts(t, accounts, "Able", "Baker")
	round := func(seconds, completion int64) EIBSkirmishCounters {
		return EIBSkirmishCounters{Played: 1, Wins: 1, Allies: 1, BestTime: seconds, CompletionBest: completion,
			CompletionTotal: completion, Hits: 1, Fired: 4}
	}
	totals, err := store.EIBAddSkirmish(ctx, []EIBSkirmishResult{
		{"able", 15, round(500, 2)}, {"baker", 15, round(300, 0)}, {"nobody", 15, round(1, 1)}})
	if err != nil {
		t.Fatal(err)
	}
	if len(totals) != 2 || totals["able"].BestTime != 500 {
		t.Fatalf("totals %+v", totals)
	}
	// Best values keep the maximum; the rest add up.
	totals, err = store.EIBAddSkirmish(ctx, []EIBSkirmishResult{{"able", 15, round(431, 1)}})
	if err != nil {
		t.Fatal(err)
	}
	if got := totals["able"]; got.Played != 2 || got.BestTime != 500 || got.CompletionBest != 2 ||
		got.CompletionTotal != 3 || got.Fired != 8 {
		t.Fatalf("second totals %+v", got)
	}
	if _, err := store.EIBAddSkirmish(ctx, []EIBSkirmishResult{{"able", 22, round(900, 0)}}); err != nil {
		t.Fatal(err)
	}
	board, err := store.EIBSkirmishBoard(ctx, 15)
	if err != nil {
		t.Fatal(err)
	}
	if len(board) != 2 || board[0].Key != "able" || board[0].Name != "Able" || board[0].Played != 2 || board[1].Key != "baker" {
		t.Fatalf("map board %+v", board)
	}
	overall, err := store.EIBSkirmishBoard(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(overall) != 2 || overall[0].Played != 3 || overall[0].BestTime != 900 || overall[0].CompletionBest != 2 {
		t.Fatalf("overall %+v", overall)
	}
	empty, err := store.EIBSkirmishBoard(ctx, 1)
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty board %v %v", empty, err)
	}
}
