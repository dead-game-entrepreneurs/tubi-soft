package storage

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"
)

// ResultLadder behavior below internal/ladder's validation, against Memory
// and (with TUBISOFT_TEST_DATABASE_URL) PostgreSQL.

var ladderStoreTests = []struct {
	name string
	run  func(*testing.T, testStore)
}{
	{"RoundTripAndIdempotence", testLadderRoundTrip},
	{"UnknownAccountStoresNothing", testLadderUnknownAccount},
	{"ConcurrentIdenticalRounds", testLadderConcurrent},
	{"BoardsAndRanks", testLadderBoards},
}

func TestMemoryLadderStore(t *testing.T) {
	for _, test := range ladderStoreTests {
		t.Run(test.name, func(t *testing.T) { test.run(t, NewMemory()) })
	}
}

func TestPostgresLadderStore(t *testing.T) {
	testSchemaURL(t) // skips without a database
	for _, test := range ladderStoreTests {
		t.Run(test.name, func(t *testing.T) { test.run(t, openTestPostgres(t)) })
	}
}

func ladderOf(t *testing.T, s testStore) ResultLadder {
	l, ok := s.(ResultLadder)
	if !ok {
		t.Fatalf("%T does not implement ResultLadder", s)
	}
	return l
}

func fixtureRound(round int, product, mode string, ranked bool, winner int, results ...LadderResult) LadderRound {
	return LadderRound{Worker: "fixture-worker", Match: "fixture-match", Round: round, Product: product, Mode: mode,
		Digest: "digest-" + product + mode, Payload: `{"fixture":true}`, Ranked: ranked, Winner: winner, Results: results}
}

func result(slot int, account string, team int, kills, deaths int64) LadderResult {
	return LadderResult{Slot: slot, Account: account, Team: team,
		LadderCounters: LadderCounters{Kills: kills, Deaths: deaths, TeamKills: 1, Suicides: 2, Shots: 3, Hits: 4, PlayMS: 5, RoundsWon: 6}}
}

func testLadderRoundTrip(t *testing.T, s testStore) {
	ctx := context.Background()
	insertAccounts(t, s, "First")
	l := ladderOf(t, s)
	round := fixtureRound(1, "GHOSTRECON2PS2", "assault", false, 0, result(3, "", 2, 0, 1), result(1, "first", 3, 7, 0))
	round.Payload = `{"account":"fïrst","x":[1,2]}`
	inserted, ranked, err := l.RecordLadderRound(ctx, round)
	if err != nil || !inserted || ranked {
		t.Fatalf("record: %v %v %v", inserted, ranked, err)
	}
	got, ok, err := l.FindLadderRound(ctx, "fixture-worker", "fixture-match", 1)
	if err != nil || !ok {
		t.Fatalf("find: %v", err)
	}
	if got.CreatedAt.IsZero() || time.Since(got.CreatedAt) > time.Minute {
		t.Fatalf("created %v", got.CreatedAt)
	}
	got.CreatedAt = time.Time{}
	round.Results = []LadderResult{round.Results[1], round.Results[0]} // slot order
	if !reflect.DeepEqual(got, round) {
		t.Fatalf("round\n got %+v\nwant %+v", got, round)
	}
	// Same digest: no change, the stored ranked flag; another digest: conflict.
	again := round
	again.Ranked = true
	if inserted, ranked, err := l.RecordLadderRound(ctx, again); err != nil || inserted || ranked {
		t.Fatalf("retry: %v %v %v", inserted, ranked, err)
	}
	again.Digest = "other"
	if _, _, err := l.RecordLadderRound(ctx, again); !errors.Is(err, ErrLadderConflict) {
		t.Fatalf("conflict: %v", err)
	}
	if _, ok, err := l.FindLadderRound(ctx, "fixture-worker", "fixture-match", 2); ok || err != nil {
		t.Fatalf("absent round: %v %v", ok, err)
	}
}

func testLadderUnknownAccount(t *testing.T, s testStore) {
	ctx := context.Background()
	insertAccounts(t, s, "First")
	l := ladderOf(t, s)
	round := fixtureRound(1, "P", "m", true, 2, result(0, "first", 2, 1, 0), result(1, "absent", 3, 0, 1))
	if _, _, err := l.RecordLadderRound(ctx, round); !errors.Is(err, ErrLadderUnknownAccount) {
		t.Fatalf("unknown account: %v", err)
	}
	if _, ok, err := l.FindLadderRound(ctx, round.Worker, round.Match, round.Round); ok || err != nil {
		t.Fatalf("event stored: %v %v", ok, err)
	}
	insertAccounts(t, s, "Absent")
	if inserted, ranked, err := l.RecordLadderRound(ctx, round); err != nil || !inserted || !ranked {
		t.Fatalf("retry: %v %v %v", inserted, ranked, err)
	}
}

func testLadderConcurrent(t *testing.T, s testStore) {
	insertAccounts(t, s, "First", "Second")
	l := ladderOf(t, s)
	round := fixtureRound(1, "P", "m", true, 2, result(0, "first", 2, 1, 0), result(1, "second", 3, 0, 1))
	var wg sync.WaitGroup
	var mu sync.Mutex
	inserts := 0
	for range 8 {
		wg.Go(func() {
			inserted, _, err := l.RecordLadderRound(context.Background(), round)
			if err != nil {
				t.Error(err)
			}
			mu.Lock()
			if inserted {
				inserts++
			}
			mu.Unlock()
		})
	}
	wg.Wait()
	if inserts != 1 {
		t.Fatalf("%d inserts", inserts)
	}
}

func testLadderBoards(t *testing.T, s testStore) {
	ctx := context.Background()
	insertAccounts(t, s, "Alpha", "Bravo", "Charlie", "Delta")
	l := ladderOf(t, s)
	record := func(round LadderRound) {
		t.Helper()
		if _, _, err := l.RecordLadderRound(ctx, round); err != nil {
			t.Fatal(err)
		}
	}
	// Delta's kills are unranked or in another product, and a guest is never
	// listed.
	record(fixtureRound(1, "P", "a", true, 2, result(0, "bravo", 2, 1, 9), result(1, "alpha", 3, 5, 1)))
	record(fixtureRound(2, "P", "b", true, 3, result(0, "bravo", 3, 0, 0), result(1, "charlie", 2, 5, 2), result(2, "", 2, 50, 0)))
	record(fixtureRound(3, "P", "a", true, 0, result(0, "alpha", 2, 0, 0), result(1, "charlie", 3, 0, 0)))
	record(fixtureRound(4, "P", "a", true, 2, result(0, "charlie", 2, 0, 0), result(1, "delta", 3, 0, 0)))
	record(fixtureRound(5, "P", "a", false, 2, result(0, "delta", 2, 99, 0), result(1, "alpha", 3, 0, 0)))
	record(fixtureRound(6, "Q", "a", true, 2, result(0, "delta", 2, 99, 0), result(1, "bravo", 3, 0, 0)))
	board, err := l.LadderBoard(ctx, "P", "", 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, row := range board {
		order = append(order, row.Name)
	}
	// Bravo: 2 wins; Charlie: 1; Alpha: 0 wins and 5 kills; Delta: 0 and 0.
	if !reflect.DeepEqual(order, []string{"Bravo", "Charlie", "Alpha", "Delta"}) {
		t.Fatalf("order %v", order)
	}
	charlie := board[1]
	want := LadderTotals{Rank: 2, Account: "charlie", Name: "Charlie", RoundsPlayed: 3, TeamWins: 1,
		LadderCounters: LadderCounters{Kills: 5, Deaths: 2, TeamKills: 3, Suicides: 6, Shots: 9, Hits: 12, PlayMS: 15, RoundsWon: 18}}
	if charlie != want {
		t.Fatalf("totals\n got %+v\nwant %+v", charlie, want)
	}
	page, err := l.LadderBoard(ctx, "P", "", 2, 1)
	if err != nil || len(page) != 2 || page[0] != charlie || page[1].Rank != 3 || page[1].Name != "Alpha" {
		t.Fatalf("page %+v %v", page, err)
	}
	if page, err := l.LadderBoard(ctx, "P", "", 10, 10); err != nil || page == nil || len(page) != 0 {
		t.Fatalf("past end %+v %v", page, err)
	}
	// Mode a: Bravo and Charlie 1 win each; Bravo has more kills.
	modeBoard, err := l.LadderBoard(ctx, "P", "a", 100, 0)
	if err != nil || len(modeBoard) != 4 || modeBoard[0].Name != "Bravo" || modeBoard[1].Name != "Charlie" {
		t.Fatalf("mode board %+v %v", modeBoard, err)
	}
	row, ok, err := l.LadderAccount(ctx, "alpha", "P", "")
	if err != nil || !ok || row != board[2] {
		t.Fatalf("account %+v %v %v", row, ok, err)
	}
	row, ok, err = l.LadderAccount(ctx, "alpha", "P", "a")
	if err != nil || !ok || row.Rank != 3 || row.RoundsPlayed != 2 {
		t.Fatalf("mode account %+v %v %v", row, ok, err)
	}
	if _, ok, err := l.LadderAccount(ctx, "absent", "P", ""); ok || err != nil {
		t.Fatalf("absent account %v %v", ok, err)
	}
}
