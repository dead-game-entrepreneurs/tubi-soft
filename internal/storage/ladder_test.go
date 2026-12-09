package storage

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ResultLadder behavior below internal/ladder's validation, against Memory
// and (with TUBISOFT_TEST_DATABASE_URL) PostgreSQL. In-package: accounts are
// inserted directly (insertAccounts) to skip scrypt.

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
	require.True(t, ok, "%T does not implement ResultLadder", s)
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
	require.NoError(t, err, "record")
	require.True(t, inserted, "record: inserted")
	require.False(t, ranked, "record: ranked")
	got, ok, err := l.FindLadderRound(ctx, "fixture-worker", "fixture-match", 1)
	require.NoError(t, err, "find")
	require.True(t, ok, "find")
	require.False(t, got.CreatedAt.IsZero(), "created %v", got.CreatedAt)
	require.WithinDuration(t, time.Now(), got.CreatedAt, time.Minute, "created")
	got.CreatedAt = time.Time{}
	round.Results = []LadderResult{round.Results[1], round.Results[0]} // slot order
	require.Equal(t, round, got)
	// Same digest: no change, the stored ranked flag; another digest: conflict.
	again := round
	again.Ranked = true
	inserted, ranked, err = l.RecordLadderRound(ctx, again)
	require.NoError(t, err, "retry")
	require.False(t, inserted, "retry: inserted")
	require.False(t, ranked, "retry: ranked")
	again.Digest = "other"
	_, _, err = l.RecordLadderRound(ctx, again)
	require.ErrorIs(t, err, ErrLadderConflict, "conflict")
	_, ok, err = l.FindLadderRound(ctx, "fixture-worker", "fixture-match", 2)
	require.NoError(t, err, "absent round")
	require.False(t, ok, "absent round")
}

func testLadderUnknownAccount(t *testing.T, s testStore) {
	ctx := context.Background()
	insertAccounts(t, s, "First")
	l := ladderOf(t, s)
	round := fixtureRound(1, "P", "m", true, 2, result(0, "first", 2, 1, 0), result(1, "absent", 3, 0, 1))
	_, _, err := l.RecordLadderRound(ctx, round)
	require.ErrorIs(t, err, ErrLadderUnknownAccount, "unknown account")
	_, ok, err := l.FindLadderRound(ctx, round.Worker, round.Match, round.Round)
	require.NoError(t, err, "event stored")
	require.False(t, ok, "event stored")
	insertAccounts(t, s, "Absent")
	inserted, ranked, err := l.RecordLadderRound(ctx, round)
	require.NoError(t, err, "retry")
	require.True(t, inserted, "retry: inserted")
	require.True(t, ranked, "retry: ranked")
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
			assert.NoError(t, err) // not require: this runs off the test goroutine
			mu.Lock()
			if inserted {
				inserts++
			}
			mu.Unlock()
		})
	}
	wg.Wait()
	require.Equal(t, 1, inserts, "inserts")
}

func testLadderBoards(t *testing.T, s testStore) {
	ctx := context.Background()
	insertAccounts(t, s, "Alpha", "Bravo", "Charlie", "Delta")
	l := ladderOf(t, s)
	record := func(round LadderRound) {
		t.Helper()
		_, _, err := l.RecordLadderRound(ctx, round)
		require.NoError(t, err)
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
	require.NoError(t, err)
	var order []string
	for _, row := range board {
		order = append(order, row.Name)
	}
	// Bravo: 2 wins; Charlie: 1; Alpha: 0 wins and 5 kills; Delta: 0 and 0.
	require.Equal(t, []string{"Bravo", "Charlie", "Alpha", "Delta"}, order)
	charlie := board[1]
	want := LadderTotals{Rank: 2, Account: "charlie", Name: "Charlie", RoundsPlayed: 3, TeamWins: 1,
		LadderCounters: LadderCounters{Kills: 5, Deaths: 2, TeamKills: 3, Suicides: 6, Shots: 9, Hits: 12, PlayMS: 15, RoundsWon: 18}}
	require.Equal(t, want, charlie, "totals")
	page, err := l.LadderBoard(ctx, "P", "", 2, 1)
	require.NoError(t, err, "page")
	require.Len(t, page, 2, "page")
	require.Equal(t, charlie, page[0], "page")
	require.Equal(t, int64(3), page[1].Rank, "page")
	require.Equal(t, "Alpha", page[1].Name, "page")
	page, err = l.LadderBoard(ctx, "P", "", 10, 10)
	require.NoError(t, err, "past end")
	require.NotNil(t, page, "past end")
	require.Empty(t, page, "past end")
	// Mode a: Bravo and Charlie 1 win each; Bravo has more kills.
	modeBoard, err := l.LadderBoard(ctx, "P", "a", 100, 0)
	require.NoError(t, err, "mode board")
	require.Len(t, modeBoard, 4, "mode board")
	require.Equal(t, "Bravo", modeBoard[0].Name, "mode board")
	require.Equal(t, "Charlie", modeBoard[1].Name, "mode board")
	row, ok, err := l.LadderAccount(ctx, "alpha", "P", "")
	require.NoError(t, err, "account")
	require.True(t, ok, "account")
	require.Equal(t, board[2], row, "account")
	row, ok, err = l.LadderAccount(ctx, "alpha", "P", "a")
	require.NoError(t, err, "mode account")
	require.True(t, ok, "mode account")
	require.Equal(t, int64(3), row.Rank, "mode account")
	require.Equal(t, int64(2), row.RoundsPlayed, "mode account")
	_, ok, err = l.LadderAccount(ctx, "absent", "P", "")
	require.NoError(t, err, "absent account")
	require.False(t, ok, "absent account")
}
