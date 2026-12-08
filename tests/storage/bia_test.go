package storage_test

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/storagetest"
)

// Brothers in Arms ladders against Memory and (with
// TUBISOFT_TEST_DATABASE_URL) PostgreSQL, through the public interfaces.

var biaTests = []struct {
	name string
	run  func(*testing.T, storage.BIALadders, storage.Accounts)
}{
	{"VersusTotalsAndBoard", testBIAVersus},
	{"SkirmishBoards", testEIBSkirmish},
	{"ConcurrentReversedReports", testBIAConcurrentReversedReports},
}

func TestMemoryBIALadders(t *testing.T) {
	for _, test := range biaTests {
		t.Run(test.name, func(t *testing.T) {
			m := storage.NewMemory()
			test.run(t, m, m)
		})
	}
}

func TestPostgresBIALadders(t *testing.T) {
	storagetest.SchemaURL(t) // skips without a database
	for _, test := range biaTests {
		t.Run(test.name, func(t *testing.T) {
			p, err := storage.OpenPostgres(context.Background(), storagetest.SchemaURL(t))
			require.NoError(t, err)
			t.Cleanup(p.Close)
			test.run(t, p, p)
		})
	}
}

func biaAccounts(t *testing.T, accounts storage.Accounts, names ...string) {
	t.Helper()
	for _, name := range names {
		ok, err := accounts.CreateAccount(context.Background(), name, "fixture-only")
		require.NoError(t, err, "create %s", name)
		require.True(t, ok, "create %s", name)
	}
}

func testBIAVersus(t *testing.T, store storage.BIALadders, accounts storage.Accounts) {
	ctx := context.Background()
	biaAccounts(t, accounts, "Able", "Baker", "Charlie")
	able := storage.BIACounters{Score: 3, Kills: 3, Deaths: 1, Fired: 20, Hits: 10, RankedRounds: 1, RankedWins: 1,
		AxisMatches: 1, PlayTime: 300}
	baker := storage.BIACounters{Score: 1, Kills: 1, Deaths: 3, Fired: 10, Hits: 2, RankedRounds: 1, AllyMatches: 1, PlayTime: 300}
	results := []storage.BIAResult{{Key: "able", BIACounters: able}, {Key: "baker", BIACounters: baker},
		{Key: "noaccount", BIACounters: able}, {Key: "Able", BIACounters: able}}
	first, err := store.BIAAddVersus(ctx, storage.BIALadder, results)
	require.NoError(t, err)
	// Unknown and unfolded keys are skipped.
	require.Equal(t, map[string]storage.BIACounters{"able": able, "baker": baker}, first, "first totals")
	second, err := store.BIAAddVersus(ctx, storage.BIALadder, results[:1])
	require.NoError(t, err)
	got := second["able"]
	require.Equal(t, int64(6), got.Score, "second totals %+v", got)
	require.Equal(t, int64(6), got.Kills, "second totals %+v", got)
	require.Equal(t, int64(2), got.RankedWins, "second totals %+v", got)
	require.Equal(t, int64(600), got.PlayTime, "second totals %+v", got)
	// Charlie ties Baker on score and ranked wins; the key decides.
	_, err = store.BIAAddVersus(ctx, storage.BIALadder, []storage.BIAResult{{Key: "charlie", BIACounters: storage.BIACounters{Score: 1}}})
	require.NoError(t, err)
	board, err := store.BIAVersusBoard(ctx, storage.BIALadder)
	require.NoError(t, err)
	var order []string
	for _, row := range board {
		order = append(order, row.Name)
	}
	require.Equal(t, []string{"Able", "Baker", "Charlie"}, order, "board")
	require.Equal(t, int64(2), board[0].Matches, "row %+v", board[0])
	require.Equal(t, "able", board[0].Key, "row %+v", board[0])
	require.False(t, board[0].UpdatedAt.IsZero(), "row %+v", board[0])
	// Earned in Blood's versus table is separate.
	other, err := store.BIAVersusBoard(ctx, storage.EIBLadder)
	require.NoError(t, err, "eib board")
	require.Empty(t, other, "eib board")
	_, err = store.BIAVersusBoard(ctx, storage.BIATable(9))
	require.Error(t, err, "unknown table accepted")
}

func testEIBSkirmish(t *testing.T, store storage.BIALadders, accounts storage.Accounts) {
	ctx := context.Background()
	biaAccounts(t, accounts, "Able", "Baker")
	round := func(seconds, completion int64) storage.EIBSkirmishCounters {
		return storage.EIBSkirmishCounters{Played: 1, Wins: 1, Allies: 1, BestTime: seconds, CompletionBest: completion,
			CompletionTotal: completion, Hits: 1, Fired: 4}
	}
	totals, err := store.EIBAddSkirmish(ctx, []storage.EIBSkirmishResult{
		{Key: "able", MapID: 15, EIBSkirmishCounters: round(500, 2)},
		{Key: "baker", MapID: 15, EIBSkirmishCounters: round(300, 0)},
		{Key: "nobody", MapID: 15, EIBSkirmishCounters: round(1, 1)}})
	require.NoError(t, err)
	require.Len(t, totals, 2, "totals %+v", totals)
	require.Equal(t, int64(500), totals["able"].BestTime, "totals %+v", totals)
	// Best values keep the maximum; the rest add up.
	totals, err = store.EIBAddSkirmish(ctx, []storage.EIBSkirmishResult{{Key: "able", MapID: 15, EIBSkirmishCounters: round(431, 1)}})
	require.NoError(t, err)
	got := totals["able"]
	require.Equal(t, int64(2), got.Played, "second totals %+v", got)
	require.Equal(t, int64(500), got.BestTime, "second totals %+v", got)
	require.Equal(t, int64(2), got.CompletionBest, "second totals %+v", got)
	require.Equal(t, int64(3), got.CompletionTotal, "second totals %+v", got)
	require.Equal(t, int64(8), got.Fired, "second totals %+v", got)
	_, err = store.EIBAddSkirmish(ctx, []storage.EIBSkirmishResult{{Key: "able", MapID: 22, EIBSkirmishCounters: round(900, 0)}})
	require.NoError(t, err)
	board, err := store.EIBSkirmishBoard(ctx, 15)
	require.NoError(t, err)
	require.Len(t, board, 2, "map board %+v", board)
	require.Equal(t, "able", board[0].Key, "map board %+v", board)
	require.Equal(t, "Able", board[0].Name, "map board %+v", board)
	require.Equal(t, int64(2), board[0].Played, "map board %+v", board)
	require.Equal(t, "baker", board[1].Key, "map board %+v", board)
	overall, err := store.EIBSkirmishBoard(ctx, 0)
	require.NoError(t, err)
	require.Len(t, overall, 2, "overall %+v", overall)
	require.Equal(t, int64(3), overall[0].Played, "overall %+v", overall)
	require.Equal(t, int64(900), overall[0].BestTime, "overall %+v", overall)
	require.Equal(t, int64(2), overall[0].CompletionBest, "overall %+v", overall)
	empty, err := store.EIBSkirmishBoard(ctx, 1)
	require.NoError(t, err, "empty board")
	require.Empty(t, empty, "empty board")
}

// Reports naming the same accounts in opposite orders must not deadlock: rows
// are locked in key order whatever the report's order.
func testBIAConcurrentReversedReports(t *testing.T, store storage.BIALadders, accounts storage.Accounts) {
	ctx := context.Background()
	names := []string{"Able", "Baker", "Charlie", "Dog", "Easy", "Fox"}
	biaAccounts(t, accounts, names...)
	var versus []storage.BIAResult
	var skirmish []storage.EIBSkirmishResult
	for _, name := range names {
		key := storage.Fold(name)
		versus = append(versus, storage.BIAResult{Key: key, BIACounters: storage.BIACounters{Score: 1}})
		skirmish = append(skirmish, storage.EIBSkirmishResult{Key: key, MapID: 15,
			EIBSkirmishCounters: storage.EIBSkirmishCounters{Played: 1}})
	}
	reversedVersus, reversedSkirmish := slices.Clone(versus), slices.Clone(skirmish)
	slices.Reverse(reversedVersus)
	slices.Reverse(reversedSkirmish)
	const rounds = 20
	for range rounds {
		var wg sync.WaitGroup
		errs := make([]error, 4)
		wg.Go(func() { _, errs[0] = store.BIAAddVersus(ctx, storage.BIALadder, versus) })
		wg.Go(func() { _, errs[1] = store.BIAAddVersus(ctx, storage.BIALadder, reversedVersus) })
		wg.Go(func() { _, errs[2] = store.EIBAddSkirmish(ctx, skirmish) })
		wg.Go(func() { _, errs[3] = store.EIBAddSkirmish(ctx, reversedSkirmish) })
		wg.Wait()
		for i, err := range errs {
			require.NoError(t, err, "report %d", i)
		}
	}
	board, err := store.BIAVersusBoard(ctx, storage.BIALadder)
	require.NoError(t, err)
	require.Len(t, board, len(names))
	for _, row := range board {
		require.Equal(t, int64(2*rounds), row.Score, "row %+v", row)
	}
	skirmishBoard, err := store.EIBSkirmishBoard(ctx, 15)
	require.NoError(t, err)
	require.Len(t, skirmishBoard, len(names))
	for _, row := range skirmishBoard {
		require.Equal(t, int64(2*rounds), row.Played, "row %+v", row)
	}
}
