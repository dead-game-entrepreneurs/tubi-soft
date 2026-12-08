package ladder

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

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
func fixture(mode string, round int64, product string) Report {
	r := Report{Schema: Schema, Product: product, Mode: mode, Worker: "fixture-worker", Match: "fixture-match",
		Round: round, Winner: 2, Ranked: true}
	for _, p := range []struct {
		slot  int
		name  string
		team  int
		kills int64
	}{{0, "First", 2, 3}, {1, "Second", 3, 1}} {
		r.Players = append(r.Players, Player{Slot: p.slot, Account: p.name, Team: p.team,
			Stats: Stats{Kills: p.kills, Deaths: 1, Shots: 4, Hits: 5, PlayMS: 1000}})
	}
	return r
}

func report() Report { return fixture("assault", 1, "GHOSTRECON2PS2") }

// document is the report as a decoded JSON document, for schema tests.
func document(t *testing.T, r Report) map[string]any {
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
	if err != nil {
		t.Fatal(err)
	}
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
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("ladder_test_%d", time.Now().UnixNano())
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
	return u.String()
}

func newStore(t *testing.T, postgres bool, accounts ...string) (*Ladder, store) {
	t.Helper()
	var s store = storage.NewMemory()
	if postgres {
		p, err := storage.OpenPostgres(context.Background(), testSchemaURL(t))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)
		s = p
	}
	for _, name := range accounts {
		if ok, err := s.CreateAccount(context.Background(), name, "fixture-password"); err != nil || !ok {
			t.Fatalf("create %s: %v", name, err)
		}
	}
	return New(s), s
}

var ladderTests = []struct {
	name string
	run  func(*testing.T, *Ladder, store)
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

func board(t *testing.T, l *Ladder, product, mode string, limit, offset int) []Totals {
	t.Helper()
	rows, err := l.Leaderboard(context.Background(), product, mode, limit, offset)
	if err != nil {
		t.Fatal(err)
	}
	if rows == nil {
		t.Fatal("nil board")
	}
	return rows
}

func record(t *testing.T, l *Ladder, r Report) Receipt {
	t.Helper()
	receipt, err := l.Record(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	return receipt
}

func testRecordRetry(t *testing.T, l *Ladder, s store) {
	ctx := context.Background()
	if !record(t, l, report()).Inserted {
		t.Fatal("first report not inserted")
	}
	retry := report()
	retry.Players[0], retry.Players[1] = retry.Players[1], retry.Players[0]
	retry.Players[0].Account = "SECOND"
	if got := record(t, l, retry); got != (Receipt{false, true}) {
		t.Fatalf("retry receipt %+v", got)
	}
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
	if !reflect.DeepEqual(got, want) || rows[0].Rank != 1 || rows[1].Rank != 2 || rows[0].Account != "first" ||
		rows[0].Shots != 4 || rows[0].Hits != 5 || rows[0].PlayMS != 1000 {
		t.Fatalf("board %+v", rows)
	}
	if ok, err := s.VerifyAccount(ctx, "FIRST", "fixture-password"); err != nil || !ok {
		t.Fatalf("credentials changed: %v", err)
	}
	stats, err := l.AccountStatistics(ctx, "FIRST", "GHOSTRECON2PS2", "")
	if err != nil || stats == nil || *stats != rows[0] {
		t.Fatalf("account statistics %+v, %v; board row %+v", stats, err, rows[0])
	}
	stats, err = l.AccountStatistics(ctx, "second", "GHOSTRECON2PS2", "")
	if err != nil || stats == nil || *stats != rows[1] {
		t.Fatalf("second statistics %+v, %v", stats, err)
	}
	if stats, err := l.AccountStatistics(ctx, "absent", "GHOSTRECON2PS2", ""); err != nil || stats != nil {
		t.Fatalf("absent statistics %+v, %v", stats, err)
	}
	if _, err := l.AccountStatistics(ctx, "", "GHOSTRECON2PS2", ""); !IsInvalid(err) {
		t.Fatalf("empty account: %v", err)
	}
}

func testConflictingRetry(t *testing.T, l *Ladder, s store) {
	record(t, l, report())
	changed := report()
	changed.Players[0].Stats.Kills = 999
	if _, err := l.Record(context.Background(), changed); !errors.Is(err, ErrConflictingReport) {
		t.Fatalf("conflict: %v", err)
	}
	if rows := board(t, l, "GHOSTRECON2PS2", "", 100, 0); rows[0].Kills != 3 {
		t.Fatalf("totals changed: %+v", rows)
	}
}

func testConcurrentRetries(t *testing.T, l *Ladder, s store) {
	var wg sync.WaitGroup
	receipts := make([]Receipt, 4)
	errs := make([]error, 4)
	for i := range 4 {
		wg.Go(func() { receipts[i], errs[i] = l.Record(context.Background(), report()) })
	}
	wg.Wait()
	inserted := 0
	for i, r := range receipts {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		if r.Inserted {
			inserted++
		}
	}
	if inserted != 1 {
		t.Fatalf("%d inserts", inserted)
	}
	if rows := board(t, l, "GHOSTRECON2PS2", "", 100, 0); rows[0].RoundsPlayed != 1 {
		t.Fatalf("board %+v", rows)
	}
}

func testGuestRound(t *testing.T, l *Ladder, s store) {
	r := report()
	r.Ranked = false
	r.Players[0].Account = ""
	if got := record(t, l, r); got != (Receipt{true, false}) {
		t.Fatalf("receipt %+v", got)
	}
	if rows := board(t, l, "GHOSTRECON2PS2", "", 100, 0); len(rows) != 0 {
		t.Fatalf("unranked round credited: %+v", rows)
	}
	r = fixture("assault", 2, "GHOSTRECON2PS2")
	r.Players[0].Account = ""
	if _, err := l.Record(context.Background(), r); !IsInvalid(err) {
		t.Fatalf("ranked guest round: %v", err)
	}
}

func testUnknownAccount(t *testing.T, l *Ladder, s store) {
	r := report()
	r.Players[1].Account = "Third"
	if _, err := l.Record(context.Background(), r); !errors.Is(err, ErrUnknownAccount) {
		t.Fatalf("unknown account: %v", err)
	}
	if rows := board(t, l, "GHOSTRECON2PS2", "", 100, 0); len(rows) != 0 {
		t.Fatalf("partial round stored: %+v", rows)
	}
	if _, ok, err := s.FindLadderRound(context.Background(), "fixture-worker", "fixture-match", 1); ok || err != nil {
		t.Fatalf("event stored: %v", err)
	}
	if ok, err := s.CreateAccount(context.Background(), "Third", "fixture-password"); !ok || err != nil {
		t.Fatal(err)
	}
	if !record(t, l, r).Inserted {
		t.Fatal("retry after account creation not inserted")
	}
}

func testBoards(t *testing.T, l *Ladder, s store) {
	record(t, l, report())
	record(t, l, fixture("sabotage", 2, "GHOSTRECON2PS2"))
	record(t, l, fixture("deathmatch", 3, "XIIIPS2US"))
	if rows := board(t, l, "GHOSTRECON2PS2", "", 100, 0); rows[0].RoundsPlayed != 2 {
		t.Fatalf("product board %+v", rows)
	}
	if rows := board(t, l, "GHOSTRECON2PS2", "assault", 100, 0); rows[0].RoundsPlayed != 1 {
		t.Fatalf("mode board %+v", rows)
	}
	if rows := board(t, l, "XIIIPS2US", "", 100, 0); rows[0].RoundsPlayed != 1 {
		t.Fatalf("other product %+v", rows)
	}
	if rows := board(t, l, "GHOSTRECON2PS2", "", 1, 1); len(rows) != 1 || rows[0].Rank != 2 || rows[0].Name != "Second" {
		t.Fatalf("offset board %+v", rows)
	}
	if rows := board(t, l, "GHOSTRECON2PS2", "onslaught", 100, 0); len(rows) != 0 {
		t.Fatalf("empty mode %+v", rows)
	}
	ctx := context.Background()
	for _, bad := range []struct {
		product, mode string
		limit, offset int
	}{{"", "", 100, 0}, {"bad product", "", 100, 0}, {"GHOSTRECON2PS2", "bad mode", 100, 0},
		{"GHOSTRECON2PS2", "", 0, 0}, {"GHOSTRECON2PS2", "", 101, 0}, {"GHOSTRECON2PS2", "", -1, 0},
		{"GHOSTRECON2PS2", "", 100, -1}, {"GHOSTRECON2PS2", "", 100, 100001}} {
		if _, err := l.Leaderboard(ctx, bad.product, bad.mode, bad.limit, bad.offset); !IsInvalid(err) {
			t.Fatalf("board %+v accepted: %v", bad, err)
		}
	}
	// Ties: equal wins and kills order by fewer deaths, then name_key.
	if ok, err := s.CreateAccount(ctx, "Alpha", "fixture-password"); !ok || err != nil {
		t.Fatal(err)
	}
	tie := fixture("assault", 4, "TIEPRODUCT")
	tie.Players[0].Account, tie.Players[1].Account = "Second", "Alpha"
	tie.Winner = 0
	tie.Players[0].Stats.Kills, tie.Players[1].Stats.Kills = 1, 1
	record(t, l, tie)
	rows := board(t, l, "TIEPRODUCT", "", 100, 0)
	if len(rows) != 2 || rows[0].Account != "alpha" || rows[1].Account != "second" || rows[0].TeamWins != 0 {
		t.Fatalf("tie order %+v", rows)
	}
}

func testSchema(t *testing.T, l *Ladder, s store) {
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
		if _, err := Parse(raw); !IsInvalid(err) {
			t.Fatalf("accepted %s: %v", raw, err)
		}
	}
	for _, raw := range []string{`{`, `{"schema":"one","schema":"two"}`, `[]`, `{"kills":NaN}`, `{} {}`, "\xff"} {
		if _, err := Parse([]byte(raw)); !IsInvalid(err) {
			t.Fatalf("accepted %q: %v", raw, err)
		}
	}
	// Duplicate fields are refused at any depth.
	raw := encode(t, document(t, report()))
	nested := []byte(string(raw[:len(raw)-1]) + `,"players":[]}`)
	if _, err := Parse(nested); !IsInvalid(err) {
		t.Fatalf("duplicate players accepted: %v", err)
	}
	if rows := board(t, l, "GHOSTRECON2PS2", "", 100, 0); len(rows) != 0 {
		t.Fatalf("board %+v", rows)
	}
	// The valid document parses to the fixture's normalized form; a draw is null.
	draw := report()
	draw.Winner = 0
	parsed, err := Parse(encode(t, document(t, draw)))
	want, _ := draw.Normalized()
	if err != nil || !reflect.DeepEqual(parsed, want) {
		t.Fatalf("parse %+v, %v", parsed, err)
	}
}

func testRoundTrip(t *testing.T, l *Ladder, s store) {
	r := report()
	r.Players[0].Account = "Fïrst"
	if ok, err := s.CreateAccount(context.Background(), "Fïrst", "fixture-password"); !ok || err != nil {
		t.Fatal(err)
	}
	r.Players[0], r.Players[1] = r.Players[1], r.Players[0]
	record(t, l, r)
	got, ok, err := s.FindLadderRound(context.Background(), "fixture-worker", "fixture-match", 1)
	if err != nil || !ok {
		t.Fatalf("find: %v", err)
	}
	want := `{"match":"fixture-match","mode":"assault","players":[` +
		`{"account":"f\u00efrst","slot":0,"stats":{"deaths":1,"hits":5,"kills":3,"play_ms":1000,"rounds_won":0,"shots":4,"suicides":0,"team_kills":0},"team":2},` +
		`{"account":"second","slot":1,"stats":{"deaths":1,"hits":5,"kills":1,"play_ms":1000,"rounds_won":0,"shots":4,"suicides":0,"team_kills":0},"team":3}],` +
		`"product":"GHOSTRECON2PS2","ranked":true,"round":1,"schema":"tubisoft-match-result-v1","winner":2,"worker":"fixture-worker"}`
	sum := sha256.Sum256([]byte(want))
	if got.Payload != want || got.Digest != hex.EncodeToString(sum[:]) {
		t.Fatalf("payload %s digest %s", got.Payload, got.Digest)
	}
	if got.Product != "GHOSTRECON2PS2" || got.Mode != "assault" || !got.Ranked || got.Winner != 2 ||
		time.Since(got.CreatedAt) > time.Minute || len(got.Results) != 2 ||
		got.Results[0].Account != "fïrst" || got.Results[1].Account != "second" || got.Results[0].Kills != 3 {
		t.Fatalf("round %+v", got)
	}
	// The stored payload is itself a valid document that normalizes to the same bytes.
	again, err := Parse([]byte(got.Payload))
	if err != nil || string(again.Canonical()) != want {
		t.Fatalf("payload does not round-trip: %v", err)
	}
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
	if err != nil {
		t.Fatal(err)
	}
	want := `{"match":"fixture-match","mode":"assault","players":[` +
		`{"account":"\u00e9\ud83d\ude00<>&\"\\","slot":0,"stats":{"deaths":1,"hits":5,"kills":3,"play_ms":1000,"rounds_won":0,"shots":4,"suicides":0,"team_kills":0},"team":2},` +
		`{"account":null,"slot":1,"stats":{"deaths":1,"hits":5,"kills":1,"play_ms":1000,"rounds_won":0,"shots":4,"suicides":0,"team_kills":0},"team":3}],` +
		`"product":"GHOSTRECON2PS2","ranked":false,"round":1,"schema":"tubisoft-match-result-v1","winner":null,"worker":"fixture-worker"}`
	if got := string(value.Canonical()); got != want {
		t.Fatalf("canonical\n got %s\nwant %s", got, want)
	}
}
