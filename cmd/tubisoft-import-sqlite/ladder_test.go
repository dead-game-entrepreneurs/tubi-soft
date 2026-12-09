package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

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
	require.NoError(t, err)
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
	_, err = db.Exec(`INSERT INTO ladder_events VALUES(?,?,?,?,?,?,?,?,?,?)`, value.Worker, value.Match, value.Round,
		value.Product, value.Mode, hex.EncodeToString(sum[:]), ranked, winner, created, payload)
	require.NoError(t, err)
	for _, p := range value.Players {
		var account any
		if p.Account != "" {
			account = p.Account
		}
		s := p.Stats
		_, err := db.Exec(`INSERT INTO ladder_results VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, value.Worker, value.Match,
			value.Round, p.Slot, account, p.Team, s.Kills, s.Deaths, s.TeamKills, s.Suicides, s.Shots, s.Hits, s.PlayMS, s.RoundsWon)
		require.NoError(t, err)
	}
}

func writeLadderSource(t *testing.T, corrupt bool) string {
	t.Helper()
	path := writeSource(t, false, false)
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	defer db.Close()
	_, err = db.Exec(ladderSQL)
	require.NoError(t, err)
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
	require.NoError(t, run(ctx, []string{"-sqlite", writeLadderSource(t, false)}, env, &out))
	checkSummary(t, out.String(), "ladder_events", "2", "ladder_results", "4")
	store, err := storage.OpenPostgres(ctx, dbURL)
	require.NoError(t, err)
	defer store.Close()
	l := ladder.New(store)
	board, err := l.Leaderboard(ctx, "GHOSTRECON2PS2", "", 100, 0)
	require.NoError(t, err, "board")
	require.Len(t, board, 2, "board %+v", board)
	require.Equal(t, "ExampleOne", board[0].Name, "board %+v", board)
	require.Equal(t, int64(1), board[0].TeamWins, "board %+v", board)
	require.Equal(t, int64(3), board[0].Kills, "board %+v", board)
	require.Equal(t, "strasse", board[1].Account, "board %+v", board)
	require.Equal(t, int64(2), board[1].Deaths, "board %+v", board)
	round, ok, err := store.FindLadderRound(ctx, "fixture-worker", "fixture-match", 2)
	require.NoError(t, err, "round")
	require.True(t, ok, "round")
	require.False(t, round.Ranked, "round %+v", round)
	require.Equal(t, 2, round.Winner, "round %+v", round)
	require.Equal(t, int64(1700000060), round.CreatedAt.Unix(), "round %+v", round)
	require.Len(t, round.Results, 2, "round %+v", round)
	require.Empty(t, round.Results[1].Account, "round %+v", round)
	// A worker retrying a round recorded before the cutover is idempotent,
	// and different content under its identity still conflicts.
	for _, r := range []ladder.Report{ladderReport(1, true), ladderReport(2, false)} {
		receipt, err := l.Record(ctx, r)
		require.NoError(t, err, "retry %d", r.Round)
		require.False(t, receipt.Inserted, "retry %d: %+v", r.Round, receipt)
		require.Equal(t, r.Ranked, receipt.Credited, "retry %d: %+v", r.Round, receipt)
	}
	changed := ladderReport(1, true)
	changed.Players[0].Stats.Kills = 9
	_, err = l.Record(ctx, changed)
	require.ErrorIs(t, err, ladder.ErrConflictingReport, "conflict")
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
	require.ErrorContains(t, err, "digest", "corrupt ladder imported")
}

func TestLadderSchemaVersionCheck(t *testing.T) {
	path := writeSource(t, false, false)
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	defer db.Close()
	ctx := context.Background()
	require.NoError(t, checkLadderSchema(ctx, db), "no ladder")
	_, err = db.Exec(ladderSQL)
	require.NoError(t, err)
	require.NoError(t, checkLadderSchema(ctx, db), "version 1")
	_, err = db.Exec(`UPDATE ladder_schema SET version = 2`)
	require.NoError(t, err)
	require.Error(t, checkLadderSchema(ctx, db), "version 2 accepted")
}
