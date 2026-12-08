package storage

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// In-package: accounts are inserted directly (insertAccounts) to skip scrypt.
type r6TestStore interface {
	testStore
	R6Ladders
}

var r6Tests = []struct {
	name string
	run  func(*testing.T, r6TestStore)
}{
	{"RatingsAndRecord", testR6RatingsAndRecord},
	{"RecordRollsBack", testR6RecordRollsBack},
	{"BoardOrder", testR6BoardOrder},
	{"ConcurrentRecords", testR6ConcurrentRecords},
}

func TestMemoryR6Ladders(t *testing.T) {
	for _, test := range r6Tests {
		t.Run(test.name, func(t *testing.T) { test.run(t, NewMemory()) })
	}
}

func TestPostgresR6Ladders(t *testing.T) {
	testSchemaURL(t) // skips without a database
	for _, test := range r6Tests {
		t.Run(test.name, func(t *testing.T) { test.run(t, openTestPostgres(t)) })
	}
}

// bump returns an apply that sets each rated key to its rating (1000 when not
// yet stored) plus delta, adding one kill.
func bump(delta int64) func(int, map[string]R6Rating) ([]R6Result, error) {
	return func(_ int, ratings map[string]R6Rating) ([]R6Result, error) {
		var results []R6Result
		for _, k := range sortedKeys(ratings) {
			r := ratings[k].Rating
			if !ratings[k].Stored {
				r = 1000
			}
			results = append(results, R6Result{Key: k, Rating: r + delta, R6Counters: R6Counters{Kills: 1, Seconds: 60}})
		}
		return results, nil
	}
}

func testR6RatingsAndRecord(t *testing.T, s r6TestStore) {
	ctx := context.Background()
	insertAccounts(t, s, "LadderOne", "LadderTwo")
	ratings, err := s.R6Ratings(ctx, 3, []string{"ladderone", "laddertwo", "noaccount", "bad\xff", "nul\x00"})
	require.NoError(t, err)
	require.Equal(t, map[string]R6Rating{"ladderone": {}, "laddertwo": {}}, ratings)
	ratings, err = s.R6Ratings(ctx, 3, nil)
	require.NoError(t, err, "no keys")
	require.Empty(t, ratings, "no keys")
	var seen []int
	must(t, s.R6Record(ctx, []int{3, 0}, []string{"ladderone", "noaccount"}, func(ladder int, r map[string]R6Rating) ([]R6Result, error) {
		seen = append(seen, ladder)
		return []R6Result{{Key: "ladderone", Rating: 1016, R6Counters: R6Counters{
			FragScore: -1, Kills: 2, Deaths: 3, TeamKills: 3, Rounds: 1, TeamRounds: 0, TeamWins: 0, Seconds: 90}}}, nil
	}))
	require.Equal(t, []int{3, 0}, seen, "ladders")
	must(t, s.R6Record(ctx, []int{3}, []string{"ladderone"}, func(_ int, r map[string]R6Rating) ([]R6Result, error) {
		require.Equal(t, R6Rating{1016, true}, r["ladderone"], "stored rating")
		return []R6Result{{Key: "ladderone", Rating: 1030, R6Counters: R6Counters{FragScore: 2, Kills: 2, TeamRounds: 1, TeamWins: 1, Seconds: 10}}}, nil
	}))
	ratings, err = s.R6Ratings(ctx, 3, []string{"ladderone", "laddertwo"})
	require.NoError(t, err)
	require.Equal(t, map[string]R6Rating{"ladderone": {1030, true}, "laddertwo": {}}, ratings)
	board, err := s.R6Board(ctx, 3)
	require.NoError(t, err, "board")
	require.Len(t, board, 1, "board")
	got := board[0]
	require.Equal(t, "ladderone", got.Key, "row %+v", got)
	require.Equal(t, "LadderOne", got.Name, "row %+v", got)
	require.Equal(t, int64(1030), got.Rating, "row %+v", got)
	require.Equal(t, int64(2), got.Matches, "row %+v", got)
	require.Empty(t, got.Country, "row %+v", got)
	require.Equal(t, R6Counters{FragScore: 1, Kills: 4, Deaths: 3, TeamKills: 3, Rounds: 1, TeamRounds: 1, TeamWins: 1, Seconds: 100}, got.R6Counters, "row %+v", got)
	require.False(t, got.UpdatedAt.IsZero(), "row %+v", got)
	board, err = s.R6Board(ctx, 0)
	require.NoError(t, err, "overall")
	require.Len(t, board, 1, "overall")
	require.Equal(t, int64(1), board[0].Matches, "overall")
	require.Equal(t, int64(1016), board[0].Rating, "overall")
	board, err = s.R6Board(ctx, 1)
	require.NoError(t, err, "empty ladder")
	require.NotNil(t, board, "empty ladder")
	require.Empty(t, board, "empty ladder")
	_, err = s.SetCountry(ctx, "LadderOne", "ca")
	must(t, err)
	board, err = s.R6Board(ctx, 3)
	require.NoError(t, err, "country")
	require.NotEmpty(t, board, "country")
	require.Equal(t, "ca", board[0].Country, "country")
}

func testR6RecordRollsBack(t *testing.T, s r6TestStore) {
	ctx := context.Background()
	insertAccounts(t, s, "LadderOne")
	failure := errors.New("fixture failure")
	err := s.R6Record(ctx, []int{3, 0}, []string{"ladderone"}, func(ladder int, r map[string]R6Rating) ([]R6Result, error) {
		if ladder == 0 {
			return nil, failure
		}
		return bump(16)(ladder, r)
	})
	require.ErrorIs(t, err, failure, "record")
	// A result for a key without an account is refused, also undoing the
	// ladders before it.
	err = s.R6Record(ctx, []int{3, 0}, []string{"ladderone"}, func(ladder int, r map[string]R6Rating) ([]R6Result, error) {
		if ladder == 0 {
			return []R6Result{{Key: "noaccount", Rating: 1}}, nil
		}
		return bump(16)(ladder, r)
	})
	require.Error(t, err, "result without an account stored")
	for _, ladder := range []int{3, 0} {
		board, err := s.R6Board(ctx, ladder)
		require.NoError(t, err, "ladder %d", ladder)
		require.Empty(t, board, "ladder %d kept rows", ladder)
	}
}

func testR6BoardOrder(t *testing.T, s r6TestStore) {
	ctx := context.Background()
	names := []string{"Delta", "alpha", "Charlie", "bravo", "Echo"}
	insertAccounts(t, s, names...)
	results := []R6Result{
		{Key: "delta", Rating: 1000, R6Counters: R6Counters{Kills: 1}},
		{Key: "alpha", Rating: 1000, R6Counters: R6Counters{Kills: 1}},
		{Key: "charlie", Rating: 1100},
		{Key: "bravo", Rating: 1000, R6Counters: R6Counters{Kills: 5}},
		{Key: "echo", Rating: 900, R6Counters: R6Counters{Kills: 9}},
	}
	must(t, s.R6Record(ctx, []int{2}, nil, func(int, map[string]R6Rating) ([]R6Result, error) { return results, nil }))
	board, err := s.R6Board(ctx, 2)
	must(t, err)
	var order []string
	for _, r := range board {
		order = append(order, r.Name)
	}
	require.Equal(t, []string{"Charlie", "bravo", "alpha", "Delta", "Echo"}, order)
	shuffled := []R6Row{board[4], board[2], board[0], board[3], board[1]}
	SortR6Board(shuffled)
	require.Equal(t, board, shuffled, "SortR6Board")
}

func testR6ConcurrentRecords(t *testing.T, s r6TestStore) {
	ctx := context.Background()
	insertAccounts(t, s, "LadderOne")
	const n = 8
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- s.R6Record(ctx, []int{1, 0}, []string{"ladderone"}, bump(1))
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		must(t, err)
	}
	for _, ladder := range []int{1, 0} {
		board, err := s.R6Board(ctx, ladder)
		require.NoError(t, err, "ladder %d after concurrent records", ladder)
		require.Len(t, board, 1, "ladder %d after concurrent records", ladder)
		require.Equal(t, int64(1000+n), board[0].Rating, "ladder %d after concurrent records", ladder)
		require.Equal(t, int64(n), board[0].Matches, "ladder %d after concurrent records", ladder)
		require.Equal(t, int64(n), board[0].Kills, "ladder %d after concurrent records", ladder)
	}
}
