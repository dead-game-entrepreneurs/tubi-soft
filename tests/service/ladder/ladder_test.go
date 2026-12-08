package ladder_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/ladder"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

// Ported from tests/test_ladder.py. Every store test runs against Memory, and
// against PostgreSQL when TUBISOFT_TEST_DATABASE_URL is set (scripts/test-postgres).

type store interface {
	storage.Accounts
	storage.ResultLadder
}

// Fixture builds the Python test's report(): First (team 2, 3 kills) and
// Second (team 3, 1 kill), Alpha wins, ranked.
func fixture(mode string, round int64, product string) ladder.Report {
	r := ladder.Report{Schema: ladder.Schema, Product: product, Mode: mode, Worker: "fixture-worker", Match: "fixture-match",
		Round: round, Winner: 2, Ranked: true}
	for _, p := range []struct {
		slot  int
		name  string
		team  int
		kills int64
	}{{0, "First", 2, 3}, {1, "Second", 3, 1}} {
		r.Players = append(r.Players, ladder.Player{Slot: p.slot, Account: p.name, Team: p.team,
			Stats: ladder.Stats{Kills: p.kills, Deaths: 1, Shots: 4, Hits: 5, PlayMS: 1000}})
	}
	return r
}

func report() ladder.Report { return fixture("assault", 1, "GHOSTRECON2PS2") }

// document is the report as a decoded JSON document, for schema tests.
func document(t *testing.T, r ladder.Report) map[string]any {
	t.Helper()
	players := []any{}
	for _, p := range r.Players {
		var account any
		if p.Account != "" {
			account = p.Account
		}
		stats := map[string]any{}
		raw, _ := json.Marshal(p.Stats)
		json.Unmarshal(raw, &stats)
		players = append(players, map[string]any{"slot": p.Slot, "account": account, "team": p.Team, "stats": stats})
	}
	var winner any
	if r.Winner != 0 {
		winner = r.Winner
	}
	return map[string]any{"schema": r.Schema, "product": r.Product, "mode": r.Mode, "worker": r.Worker,
		"match": r.Match, "round": r.Round, "winner": winner, "ranked": r.Ranked, "players": players}
}

func encode(t *testing.T, doc map[string]any) []byte {
	t.Helper()
	raw, err := json.Marshal(doc)
	require.NoError(t, err)
	return raw
}

func testSchemaURL(t *testing.T) string {
	t.Helper()
	base := os.Getenv("TUBISOFT_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("TUBISOFT_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, base)
	require.NoError(t, err)
	schema := fmt.Sprintf("ladder_test_%d", time.Now().UnixNano())
	_, err = conn.Exec(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	t.Cleanup(func() {
		conn.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		conn.Close(ctx)
	})
	u, err := url.Parse(base)
	require.NoError(t, err)
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String()
}

func newStore(t *testing.T, postgres bool, accounts ...string) (*ladder.Ladder, store) {
	t.Helper()
	var s store = storage.NewMemory()
	if postgres {
		p, err := storage.OpenPostgres(context.Background(), testSchemaURL(t))
		require.NoError(t, err)
		t.Cleanup(p.Close)
		s = p
	}
	for _, name := range accounts {
		ok, err := s.CreateAccount(context.Background(), name, "fixture-password")
		require.NoError(t, err, "create %s", name)
		require.True(t, ok, "create %s", name)
	}
	return ladder.New(s), s
}

var ladderTests = []struct {
	name string
	run  func(*testing.T, *ladder.Ladder, store)
}{
	{"RecordRetryAndCasefoldKeepSharedCredentialsAndCreditOnce", testRecordRetry},
	{"ConflictingRetryIsAtomic", testConflictingRetry},
	{"ConcurrentRetriesHaveOneWinner", testConcurrentRetries},
	{"GuestOrMixedRoundIsRetainedWithoutCredit", testGuestRound},
	{"UnknownAccountRollsBackAndCanRetry", testUnknownAccount},
	{"ProductAndModeBoards", testBoards},
	{"SchemaRejectsUnknownIdentityAndStatistics", testSchema},
	{"StoredDocumentRoundTrips", testRoundTrip},
}

func TestMemoryLadder(t *testing.T) {
	for _, test := range ladderTests {
		t.Run(test.name, func(t *testing.T) {
			l, s := newStore(t, false, "First", "Second")
			test.run(t, l, s)
		})
	}
}

func TestPostgresLadder(t *testing.T) {
	testSchemaURL(t) // skips without a database
	for _, test := range ladderTests {
		t.Run(test.name, func(t *testing.T) {
			l, s := newStore(t, true, "First", "Second")
			test.run(t, l, s)
		})
	}
}

func board(t *testing.T, l *ladder.Ladder, product, mode string, limit, offset int) []ladder.Totals {
	t.Helper()
	rows, err := l.Leaderboard(context.Background(), product, mode, limit, offset)
	require.NoError(t, err)
	require.NotNil(t, rows, "nil board")
	return rows
}

func record(t *testing.T, l *ladder.Ladder, r ladder.Report) ladder.Receipt {
	t.Helper()
	receipt, err := l.Record(context.Background(), r)
	require.NoError(t, err)
	return receipt
}

func testRecordRetry(t *testing.T, l *ladder.Ladder, s store) {
	ctx := context.Background()
	require.True(t, record(t, l, report()).Inserted, "first report not inserted")
	retry := report()
	retry.Players[0], retry.Players[1] = retry.Players[1], retry.Players[0]
	retry.Players[0].Account = "SECOND"
	require.Equal(t, ladder.Receipt{Inserted: false, Credited: true}, record(t, l, retry), "retry receipt")
	rows := board(t, l, "GHOSTRECON2PS2", "", 100, 0)
	type summary struct {
		name                            string
		played, kills, teamWins, deaths int64
	}
	var got []summary
	for _, r := range rows {
		got = append(got, summary{r.Name, r.RoundsPlayed, r.Kills, r.TeamWins, r.Deaths})
	}
	want := []summary{{"First", 1, 3, 1, 1}, {"Second", 1, 1, 0, 1}}
	require.Equal(t, want, got, "board %+v", rows)
	require.EqualValues(t, 1, rows[0].Rank, "board %+v", rows)
	require.EqualValues(t, 2, rows[1].Rank, "board %+v", rows)
	require.Equal(t, "first", rows[0].Account, "board %+v", rows)
	require.Equal(t, int64(4), rows[0].Shots, "board %+v", rows)
	require.Equal(t, int64(5), rows[0].Hits, "board %+v", rows)
	require.Equal(t, int64(1000), rows[0].PlayMS, "board %+v", rows)
	ok, err := s.VerifyAccount(ctx, "FIRST", "fixture-password")
	require.NoError(t, err)
	require.True(t, ok, "credentials changed")
	stats, err := l.AccountStatistics(ctx, "FIRST", "GHOSTRECON2PS2", "")
	require.NoError(t, err)
	require.NotNil(t, stats)
	require.Equal(t, rows[0], *stats, "account statistics")
	stats, err = l.AccountStatistics(ctx, "second", "GHOSTRECON2PS2", "")
	require.NoError(t, err)
	require.NotNil(t, stats)
	require.Equal(t, rows[1], *stats, "second statistics")
	stats, err = l.AccountStatistics(ctx, "absent", "GHOSTRECON2PS2", "")
	require.NoError(t, err)
	require.Nil(t, stats, "absent statistics")
	_, err = l.AccountStatistics(ctx, "", "GHOSTRECON2PS2", "")
	require.ErrorIs(t, err, ladder.ErrInvalid, "empty account")
}

func testConflictingRetry(t *testing.T, l *ladder.Ladder, s store) {
	record(t, l, report())
	changed := report()
	changed.Players[0].Stats.Kills = 999
	_, err := l.Record(context.Background(), changed)
	require.ErrorIs(t, err, ladder.ErrConflictingReport)
	rows := board(t, l, "GHOSTRECON2PS2", "", 100, 0)
	require.Equal(t, int64(3), rows[0].Kills, "totals changed: %+v", rows)
}

func testConcurrentRetries(t *testing.T, l *ladder.Ladder, s store) {
	var wg sync.WaitGroup
	receipts := make([]ladder.Receipt, 4)
	errs := make([]error, 4)
	for i := range 4 {
		wg.Go(func() { receipts[i], errs[i] = l.Record(context.Background(), report()) })
	}
	wg.Wait()
	inserted := 0
	for i, r := range receipts {
		require.NoError(t, errs[i])
		if r.Inserted {
			inserted++
		}
	}
	require.Equal(t, 1, inserted, "inserts")
	rows := board(t, l, "GHOSTRECON2PS2", "", 100, 0)
	require.Equal(t, int64(1), rows[0].RoundsPlayed, "board %+v", rows)
}

func testGuestRound(t *testing.T, l *ladder.Ladder, s store) {
	r := report()
	r.Ranked = false
	r.Players[0].Account = ""
	require.Equal(t, ladder.Receipt{Inserted: true, Credited: false}, record(t, l, r))
	require.Empty(t, board(t, l, "GHOSTRECON2PS2", "", 100, 0), "unranked round credited")
	r = fixture("assault", 2, "GHOSTRECON2PS2")
	r.Players[0].Account = ""
	_, err := l.Record(context.Background(), r)
	require.ErrorIs(t, err, ladder.ErrInvalid, "ranked guest round")
}

func testUnknownAccount(t *testing.T, l *ladder.Ladder, s store) {
	r := report()
	r.Players[1].Account = "Third"
	_, err := l.Record(context.Background(), r)
	require.ErrorIs(t, err, ladder.ErrUnknownAccount)
	require.Empty(t, board(t, l, "GHOSTRECON2PS2", "", 100, 0), "partial round stored")
	_, ok, err := s.FindLadderRound(context.Background(), "fixture-worker", "fixture-match", 1)
	require.NoError(t, err)
	require.False(t, ok, "event stored")
	ok, err = s.CreateAccount(context.Background(), "Third", "fixture-password")
	require.NoError(t, err)
	require.True(t, ok)
	require.True(t, record(t, l, r).Inserted, "retry after account creation not inserted")
}

func testBoards(t *testing.T, l *ladder.Ladder, s store) {
	record(t, l, report())
	record(t, l, fixture("sabotage", 2, "GHOSTRECON2PS2"))
	record(t, l, fixture("deathmatch", 3, "XIIIPS2US"))
	rows := board(t, l, "GHOSTRECON2PS2", "", 100, 0)
	require.Equal(t, int64(2), rows[0].RoundsPlayed, "product board %+v", rows)
	rows = board(t, l, "GHOSTRECON2PS2", "assault", 100, 0)
	require.Equal(t, int64(1), rows[0].RoundsPlayed, "mode board %+v", rows)
	rows = board(t, l, "XIIIPS2US", "", 100, 0)
	require.Equal(t, int64(1), rows[0].RoundsPlayed, "other product %+v", rows)
	rows = board(t, l, "GHOSTRECON2PS2", "", 1, 1)
	require.Len(t, rows, 1, "offset board %+v", rows)
	require.EqualValues(t, 2, rows[0].Rank, "offset board %+v", rows)
	require.Equal(t, "Second", rows[0].Name, "offset board %+v", rows)
	require.Empty(t, board(t, l, "GHOSTRECON2PS2", "onslaught", 100, 0), "empty mode")
	ctx := context.Background()
	for _, bad := range []struct {
		product, mode string
		limit, offset int
	}{{"", "", 100, 0}, {"bad product", "", 100, 0}, {"GHOSTRECON2PS2", "bad mode", 100, 0},
		{"GHOSTRECON2PS2", "", 0, 0}, {"GHOSTRECON2PS2", "", 101, 0}, {"GHOSTRECON2PS2", "", -1, 0},
		{"GHOSTRECON2PS2", "", 100, -1}, {"GHOSTRECON2PS2", "", 100, 100001}} {
		_, err := l.Leaderboard(ctx, bad.product, bad.mode, bad.limit, bad.offset)
		require.ErrorIs(t, err, ladder.ErrInvalid, "board %+v accepted", bad)
	}
	// Ties: equal wins and kills order by fewer deaths, then name_key.
	ok, err := s.CreateAccount(ctx, "Alpha", "fixture-password")
	require.NoError(t, err)
	require.True(t, ok)
	tie := fixture("assault", 4, "TIEPRODUCT")
	tie.Players[0].Account, tie.Players[1].Account = "Second", "Alpha"
	tie.Winner = 0
	tie.Players[0].Stats.Kills, tie.Players[1].Stats.Kills = 1, 1
	record(t, l, tie)
	rows = board(t, l, "TIEPRODUCT", "", 100, 0)
	require.Len(t, rows, 2, "tie order %+v", rows)
	require.Equal(t, "alpha", rows[0].Account, "tie order %+v", rows)
	require.Equal(t, "second", rows[1].Account, "tie order %+v", rows)
	require.Equal(t, int64(0), rows[0].TeamWins, "tie order %+v", rows)
}

func testSchema(t *testing.T, l *ladder.Ladder, s store) {
	var rows []map[string]any
	for _, c := range []struct {
		key   string
		value any
	}{{"winner", json.Number("2.0")}, {"winner", true}, {"winner", 1}, {"round", 0}, {"round", json.Number("1e0")},
		{"ranked", "yes"}, {"players", []any{}}, {"schema", "other"}, {"product", "bad product"}, {"match", 7}} {
		d := document(t, report())
		d[c.key] = c.value
		rows = append(rows, d)
	}
	for _, value := range []any{-1, true, int64(1) << 31, json.Number("1.5"), nil} {
		d := document(t, report())
		d["players"].([]any)[0].(map[string]any)["stats"].(map[string]any)["kills"] = value
		rows = append(rows, d)
	}
	d := document(t, report())
	d["players"].([]any)[1].(map[string]any)["account"] = "FIRST"
	rows = append(rows, d)
	d = document(t, report())
	d["players"].([]any)[0].(map[string]any)["password"] = "refused"
	rows = append(rows, d)
	d = document(t, report())
	d["players"].([]any)[1].(map[string]any)["slot"] = 0
	rows = append(rows, d)
	d = document(t, report())
	d["players"].([]any)[1].(map[string]any)["team"] = 4
	rows = append(rows, d)
	d = document(t, report())
	d["players"].([]any)[0].(map[string]any)["account"] = "bad\x7fname"
	rows = append(rows, d)
	d = document(t, report())
	delete(d["players"].([]any)[0].(map[string]any)["stats"].(map[string]any), "hits")
	rows = append(rows, d)
	d = document(t, report())
	d["peer"] = "refused"
	rows = append(rows, d)
	for _, row := range rows {
		raw := encode(t, row)
		_, err := ladder.Parse(raw)
		require.ErrorIs(t, err, ladder.ErrInvalid, "accepted %s", raw)
	}
	for _, raw := range []string{`{`, `[]`, `{"kills":NaN}`, `{} {}`, "\xff"} {
		_, err := ladder.Parse([]byte(raw))
		require.ErrorIs(t, err, ladder.ErrInvalid, "accepted %q", raw)
	}
	// Duplicate fields are refused at any depth, even when the last copy is valid.
	raw := encode(t, document(t, report()))
	_, err := ladder.Parse([]byte(`{"schema":"one",` + string(raw[1:])))
	require.ErrorIs(t, err, ladder.ErrInvalid, "duplicate schema accepted")
	nested := []byte(string(raw[:len(raw)-1]) + `,"players":[]}`)
	_, err = ladder.Parse(nested)
	require.ErrorIs(t, err, ladder.ErrInvalid, "duplicate players accepted")
	require.Empty(t, board(t, l, "GHOSTRECON2PS2", "", 100, 0))
	// The valid document parses to the fixture's normalized form; a draw is null.
	draw := report()
	draw.Winner = 0
	parsed, err := ladder.Parse(encode(t, document(t, draw)))
	require.NoError(t, err)
	want, _ := draw.Normalized()
	require.Equal(t, want, parsed)
}

func testRoundTrip(t *testing.T, l *ladder.Ladder, s store) {
	r := report()
	r.Players[0].Account = "Fïrst"
	ok, err := s.CreateAccount(context.Background(), "Fïrst", "fixture-password")
	require.NoError(t, err)
	require.True(t, ok)
	r.Players[0], r.Players[1] = r.Players[1], r.Players[0]
	record(t, l, r)
	got, ok, err := s.FindLadderRound(context.Background(), "fixture-worker", "fixture-match", 1)
	require.NoError(t, err, "find")
	require.True(t, ok, "find")
	want := `{"match":"fixture-match","mode":"assault","players":[` +
		`{"account":"f\u00efrst","slot":0,"stats":{"deaths":1,"hits":5,"kills":3,"play_ms":1000,"rounds_won":0,"shots":4,"suicides":0,"team_kills":0},"team":2},` +
		`{"account":"second","slot":1,"stats":{"deaths":1,"hits":5,"kills":1,"play_ms":1000,"rounds_won":0,"shots":4,"suicides":0,"team_kills":0},"team":3}],` +
		`"product":"GHOSTRECON2PS2","ranked":true,"round":1,"schema":"tubisoft-match-result-v1","winner":2,"worker":"fixture-worker"}`
	sum := sha256.Sum256([]byte(want))
	require.Equal(t, want, got.Payload)
	require.Equal(t, hex.EncodeToString(sum[:]), got.Digest)
	require.Equal(t, "GHOSTRECON2PS2", got.Product, "round %+v", got)
	require.Equal(t, "assault", got.Mode, "round %+v", got)
	require.True(t, got.Ranked, "round %+v", got)
	require.EqualValues(t, 2, got.Winner, "round %+v", got)
	require.WithinDuration(t, time.Now(), got.CreatedAt, time.Minute, "round %+v", got)
	require.Len(t, got.Results, 2, "round %+v", got)
	require.Equal(t, "fïrst", got.Results[0].Account, "round %+v", got)
	require.Equal(t, "second", got.Results[1].Account, "round %+v", got)
	require.EqualValues(t, 3, got.Results[0].Kills, "round %+v", got)
	// The stored payload is itself a valid document that normalizes to the same bytes.
	again, err := ladder.Parse([]byte(got.Payload))
	require.NoError(t, err, "payload does not round-trip")
	require.Equal(t, want, string(again.Canonical()), "payload does not round-trip")
}

// Python's json.dumps(..., sort_keys=True, separators=(',',':'),
// ensure_ascii=True) for the same value (recorded with CPython 3.14).
func TestCanonicalMatchesPython(t *testing.T) {
	r := report()
	r.Winner = 0
	r.Ranked = false
	r.Players[0].Account = "é😀<>&\"\\"
	r.Players[1].Account = ""
	value, err := r.Normalized()
	require.NoError(t, err)
	want := `{"match":"fixture-match","mode":"assault","players":[` +
		`{"account":"\u00e9\ud83d\ude00<>&\"\\","slot":0,"stats":{"deaths":1,"hits":5,"kills":3,"play_ms":1000,"rounds_won":0,"shots":4,"suicides":0,"team_kills":0},"team":2},` +
		`{"account":null,"slot":1,"stats":{"deaths":1,"hits":5,"kills":1,"play_ms":1000,"rounds_won":0,"shots":4,"suicides":0,"team_kills":0},"team":3}],` +
		`"product":"GHOSTRECON2PS2","ranked":false,"round":1,"schema":"tubisoft-match-result-v1","winner":null,"worker":"fixture-worker"}`
	require.Equal(t, want, string(value.Canonical()))
}

// Go's decoder turns an unpaired UTF-16 surrogate escape into U+FFFD, a
// different account name; Python's store refused it (400).
func TestUnpairedSurrogateEscapesAreRefused(t *testing.T) {
	raw := string(encode(t, document(t, report())))
	require.Contains(t, raw, `"First"`)
	for _, account := range []string{`\ud800`, `\udc00irst`, `F\ud800A`, `F\ud83dx`, `\ude00\ud83d`} {
		doc := strings.Replace(raw, `"First"`, `"`+account+`"`, 1)
		_, err := ladder.Parse([]byte(doc))
		require.ErrorIs(t, err, ladder.ErrInvalid, "accepted %s", account)
	}
	for account, want := range map[string]string{`F😀`: "f😀", `F�`: "f�", `F\\ud800`: `f\ud800`} {
		doc := strings.Replace(raw, `"First"`, `"`+account+`"`, 1)
		parsed, err := ladder.Parse([]byte(doc))
		require.NoError(t, err, "refused %s", account)
		require.Equal(t, want, parsed.Players[0].Account, "account %s", account)
	}
}

// A parsed report's folded account may be longer than its 128-character
// spelling; recording it checks the account, not the length again.
func TestRecordAcceptsAParsedAccountThatFoldsLonger(t *testing.T) {
	l, _ := newStore(t, false, "First", "Second")
	doc := document(t, report())
	doc["players"].([]any)[0].(map[string]any)["account"] = strings.Repeat("ß", 65)
	parsed, err := ladder.Parse(encode(t, doc))
	require.NoError(t, err)
	require.Equal(t, strings.Repeat("ss", 65), parsed.Players[0].Account)
	_, err = l.Record(context.Background(), parsed)
	require.ErrorIs(t, err, ladder.ErrUnknownAccount)
	// A typed report is still held to 128 characters.
	typed := report()
	typed.Players[0].Account = strings.Repeat("s", 129)
	_, err = l.Record(context.Background(), typed)
	require.ErrorIs(t, err, ladder.ErrInvalid)
}
