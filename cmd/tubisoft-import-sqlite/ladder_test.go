package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/ladder"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

// ladder.py's tables, as LadderStore created them in accounts.sqlite3.
const ladderSQL = `CREATE TABLE ladder_schema(component TEXT PRIMARY KEY,version INTEGER NOT NULL);
	CREATE TABLE ladder_events(worker TEXT NOT NULL,match_id TEXT NOT NULL,round_no INTEGER NOT NULL,
	  product TEXT NOT NULL,mode TEXT NOT NULL,digest TEXT NOT NULL,ranked INTEGER NOT NULL,
	  winner INTEGER,created_at INTEGER NOT NULL,payload TEXT NOT NULL,PRIMARY KEY(worker,match_id,round_no));
	CREATE TABLE ladder_results(worker TEXT NOT NULL,match_id TEXT NOT NULL,round_no INTEGER NOT NULL,slot INTEGER NOT NULL,
	  account TEXT,team INTEGER NOT NULL,kills INTEGER NOT NULL,deaths INTEGER NOT NULL,
	  team_kills INTEGER NOT NULL,suicides INTEGER NOT NULL,shots INTEGER NOT NULL,hits INTEGER NOT NULL,
	  play_ms INTEGER NOT NULL,rounds_won INTEGER NOT NULL,
	  PRIMARY KEY(worker,match_id,round_no,slot),FOREIGN KEY(account)REFERENCES accounts(name_key),
	  FOREIGN KEY(worker,match_id,round_no)REFERENCES ladder_events(worker,match_id,round_no));
	INSERT INTO ladder_schema VALUES('match-results',1)`

func ladderReport(round int64, ranked bool) ladder.Report {
	r := ladder.Report{Schema: ladder.Schema, Product: "GHOSTRECON2PS2", Mode: "assault", Worker: "fixture-worker",
		Match: "fixture-match", Round: round, Winner: 2, Ranked: ranked, Players: []ladder.Player{
			{Slot: 0, Account: "ExampleOne", Team: 2, Stats: ladder.Stats{Kills: 3, Deaths: 1, PlayMS: 1000}},
			{Slot: 1, Account: "Straße", Team: 3, Stats: ladder.Stats{Kills: 1, Deaths: 2, PlayMS: 1000}},
		}}
	if !ranked {
		r.Players[1].Account = ""
	}
	return r
}

// insertLadderRound writes a round as LadderStore.record did.
func insertLadderRound(t *testing.T, db *sql.DB, r ladder.Report, created int64, corrupt bool) {
	t.Helper()
	value, err := r.Normalized()
	if err != nil {
		t.Fatal(err)
	}
	payload := string(value.Canonical())
	sum := sha256.Sum256([]byte(payload))
	if corrupt {
		payload = strings.Replace(payload, `"kills":3`, `"kills":4`, 1)
	}
	var winner any
	if value.Winner != 0 {
		winner = value.Winner
	}
	ranked := 0
	if value.Ranked {
		ranked = 1
	}
	if _, err := db.Exec(`INSERT INTO ladder_events VALUES(?,?,?,?,?,?,?,?,?,?)`, value.Worker, value.Match, value.Round,
		value.Product, value.Mode, hex.EncodeToString(sum[:]), ranked, winner, created, payload); err != nil {
		t.Fatal(err)
	}
	for _, p := range value.Players {
		var account any
		if p.Account != "" {
			account = p.Account
		}
		s := p.Stats
		if _, err := db.Exec(`INSERT INTO ladder_results VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, value.Worker, value.Match,
			value.Round, p.Slot, account, p.Team, s.Kills, s.Deaths, s.TeamKills, s.Suicides, s.Shots, s.Hits, s.PlayMS, s.RoundsWon); err != nil {
			t.Fatal(err)
		}
	}
}

func writeLadderSource(t *testing.T, corrupt bool) string {
	t.Helper()
	path := writeSource(t, false, false)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(ladderSQL); err != nil {
		t.Fatal(err)
	}
	insertLadderRound(t, db, ladderReport(1, true), 1700000000, false)
	insertLadderRound(t, db, ladderReport(2, false), 1700000060, corrupt)
	return path
}

func TestImportLadder(t *testing.T) {
	ctx := context.Background()
	dbURL := testSchemaURL(t)
	env := func(name string) string {
		if name == "TUBISOFT_DATABASE_URL" {
			return dbURL
		}
		return ""
	}
	var out bytes.Buffer
	if err := run(ctx, []string{"-sqlite", writeLadderSource(t, false)}, env, &out); err != nil {
		t.Fatal(err)
	}
	checkSummary(t, out.String(), "ladder_events", "2", "ladder_results", "4")
	store, err := storage.OpenPostgres(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	l := ladder.New(store)
	board, err := l.Leaderboard(ctx, "GHOSTRECON2PS2", "", 100, 0)
	if err != nil || len(board) != 2 || board[0].Name != "ExampleOne" || board[0].TeamWins != 1 || board[0].Kills != 3 ||
		board[1].Account != "strasse" || board[1].Deaths != 2 {
		t.Fatalf("board %+v %v", board, err)
	}
	round, ok, err := store.FindLadderRound(ctx, "fixture-worker", "fixture-match", 2)
	if err != nil || !ok || round.Ranked || round.Winner != 2 || round.CreatedAt.Unix() != 1700000060 ||
		len(round.Results) != 2 || round.Results[1].Account != "" {
		t.Fatalf("round %+v %v", round, err)
	}
	// A worker retrying a round recorded before the cutover is idempotent,
	// and different content under its identity still conflicts.
	for _, r := range []ladder.Report{ladderReport(1, true), ladderReport(2, false)} {
		receipt, err := l.Record(ctx, r)
		if err != nil || receipt.Inserted || receipt.Credited != r.Ranked {
			t.Fatalf("retry %d: %+v %v", r.Round, receipt, err)
		}
	}
	changed := ladderReport(1, true)
	changed.Players[0].Stats.Kills = 9
	if _, err := l.Record(ctx, changed); !errors.Is(err, ladder.ErrConflictingReport) {
		t.Fatalf("conflict: %v", err)
	}
}

func TestImportLadderRejectsAPayloadThatDoesNotMatchItsDigest(t *testing.T) {
	ctx := context.Background()
	dbURL := testSchemaURL(t)
	env := func(name string) string {
		if name == "TUBISOFT_DATABASE_URL" {
			return dbURL
		}
		return ""
	}
	var out bytes.Buffer
	err := run(ctx, []string{"-sqlite", writeLadderSource(t, true)}, env, &out)
	if err == nil || !strings.Contains(err.Error(), "digest") {
		t.Fatalf("corrupt ladder imported: %v", err)
	}
}

func TestLadderSchemaVersionCheck(t *testing.T) {
	path := writeSource(t, false, false)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	if err := checkLadderSchema(ctx, db); err != nil {
		t.Fatalf("no ladder: %v", err)
	}
	if _, err := db.Exec(ladderSQL); err != nil {
		t.Fatal(err)
	}
	if err := checkLadderSchema(ctx, db); err != nil {
		t.Fatalf("version 1: %v", err)
	}
	if _, err := db.Exec(`UPDATE ladder_schema SET version = 2`); err != nil {
		t.Fatal(err)
	}
	if err := checkLadderSchema(ctx, db); err == nil {
		t.Fatal("version 2 accepted")
	}
}
