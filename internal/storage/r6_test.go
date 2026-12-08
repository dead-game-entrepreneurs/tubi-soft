package storage

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
)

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
	if err != nil || !reflect.DeepEqual(ratings, map[string]R6Rating{"ladderone": {}, "laddertwo": {}}) {
		t.Fatalf("ratings %v %v", ratings, err)
	}
	if ratings, err := s.R6Ratings(ctx, 3, nil); err != nil || len(ratings) != 0 {
		t.Fatalf("no keys %v %v", ratings, err)
	}
	var seen []int
	must(t, s.R6Record(ctx, []int{3, 0}, []string{"ladderone", "noaccount"}, func(ladder int, r map[string]R6Rating) ([]R6Result, error) {
		seen = append(seen, ladder)
		return []R6Result{{Key: "ladderone", Rating: 1016, R6Counters: R6Counters{
			FragScore: -1, Kills: 2, Deaths: 3, TeamKills: 3, Rounds: 1, TeamRounds: 0, TeamWins: 0, Seconds: 90}}}, nil
	}))
	if !reflect.DeepEqual(seen, []int{3, 0}) {
		t.Fatalf("ladders %v", seen)
	}
	must(t, s.R6Record(ctx, []int{3}, []string{"ladderone"}, func(_ int, r map[string]R6Rating) ([]R6Result, error) {
		if r["ladderone"] != (R6Rating{1016, true}) {
			t.Fatalf("stored rating %v", r)
		}
		return []R6Result{{Key: "ladderone", Rating: 1030, R6Counters: R6Counters{FragScore: 2, Kills: 2, TeamRounds: 1, TeamWins: 1, Seconds: 10}}}, nil
	}))
	ratings, err = s.R6Ratings(ctx, 3, []string{"ladderone", "laddertwo"})
	if err != nil || !reflect.DeepEqual(ratings, map[string]R6Rating{"ladderone": {1030, true}, "laddertwo": {}}) {
		t.Fatalf("ratings %v %v", ratings, err)
	}
	board, err := s.R6Board(ctx, 3)
	if err != nil || len(board) != 1 {
		t.Fatalf("board %v %v", board, err)
	}
	got := board[0]
	if got.Key != "ladderone" || got.Name != "LadderOne" || got.Rating != 1030 || got.Matches != 2 || got.Country != "" ||
		got.R6Counters != (R6Counters{FragScore: 1, Kills: 4, Deaths: 3, TeamKills: 3, Rounds: 1, TeamRounds: 1, TeamWins: 1, Seconds: 100}) ||
		got.UpdatedAt.IsZero() {
		t.Fatalf("row %+v", got)
	}
	if board, err := s.R6Board(ctx, 0); err != nil || len(board) != 1 || board[0].Matches != 1 || board[0].Rating != 1016 {
		t.Fatalf("overall %+v %v", board, err)
	}
	if board, err := s.R6Board(ctx, 1); err != nil || board == nil || len(board) != 0 {
		t.Fatalf("empty ladder %#v %v", board, err)
	}
	_, err = s.SetCountry(ctx, "LadderOne", "ca")
	must(t, err)
	if board, err := s.R6Board(ctx, 3); err != nil || board[0].Country != "ca" {
		t.Fatalf("country %+v %v", board, err)
	}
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
	if !errors.Is(err, failure) {
		t.Fatalf("record: %v", err)
	}
	// A result for a key without an account is refused, also undoing the
	// ladders before it.
	err = s.R6Record(ctx, []int{3, 0}, []string{"ladderone"}, func(ladder int, r map[string]R6Rating) ([]R6Result, error) {
		if ladder == 0 {
			return []R6Result{{Key: "noaccount", Rating: 1}}, nil
		}
		return bump(16)(ladder, r)
	})
	if err == nil {
		t.Fatal("result without an account stored")
	}
	for _, ladder := range []int{3, 0} {
		if board, err := s.R6Board(ctx, ladder); err != nil || len(board) != 0 {
			t.Fatalf("ladder %d kept %v %v", ladder, board, err)
		}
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
	if want := []string{"Charlie", "bravo", "alpha", "Delta", "Echo"}; !reflect.DeepEqual(order, want) {
		t.Fatalf("order %v, want %v", order, want)
	}
	shuffled := []R6Row{board[4], board[2], board[0], board[3], board[1]}
	SortR6Board(shuffled)
	if !reflect.DeepEqual(shuffled, board) {
		t.Fatalf("SortR6Board %v", shuffled)
	}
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
		if err != nil || len(board) != 1 || board[0].Rating != 1000+n || board[0].Matches != n || board[0].Kills != n {
			t.Fatalf("ladder %d after concurrent records: %+v %v", ladder, board, err)
		}
	}
}
