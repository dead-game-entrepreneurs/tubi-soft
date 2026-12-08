package main

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

// r6LadderSQL is R6Ladder.__init__'s table (the Python service's games/r6_ladder.py).
const r6LadderSQL = `CREATE TABLE r6_ladder (name_key TEXT NOT NULL REFERENCES accounts(name_key),
	ladder INTEGER NOT NULL, rating INTEGER NOT NULL, frag_score INTEGER NOT NULL,
	kills INTEGER NOT NULL, deaths INTEGER NOT NULL, team_kills INTEGER NOT NULL,
	rounds INTEGER NOT NULL, team_rounds INTEGER NOT NULL, team_wins INTEGER NOT NULL,
	seconds INTEGER NOT NULL, matches INTEGER NOT NULL, updated_at INTEGER NOT NULL,
	PRIMARY KEY(name_key, ladder));
	CREATE INDEX r6_ladder_rank ON r6_ladder(ladder, rating)`

func TestImportR6Ladder(t *testing.T) {
	ctx := context.Background()
	dbURL := testSchemaURL(t)
	env := func(string) string { return dbURL }
	source := writeSource(t, false, true)
	setPragma(t, source, r6LadderSQL)
	setPragma(t, source, `INSERT INTO r6_ladder VALUES ('exampleone', 3, 1016, -1, 3, 1, 4, 1, 0, 0, 120, 1, 1700000200)`)
	setPragma(t, source, `INSERT INTO r6_ladder VALUES ('exampleone', 0, 1016, -1, 3, 1, 4, 1, 0, 0, 120, 1, 1700000200)`)
	setPragma(t, source, `INSERT INTO r6_ladder VALUES ('strasse', 0, 984, 0, 1, 3, 1, 1, 0, 0, 120, 1, 1700000300)`)
	var out bytes.Buffer
	if err := run(ctx, []string{"-sqlite", source}, env, &out); err != nil {
		t.Fatal(err)
	}
	checkSummary(t, out.String(), "accounts", "3", "r6_ladder", "3")
	store, err := storage.OpenPostgres(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	board, err := store.R6Board(ctx, 0)
	if err != nil || len(board) != 2 {
		t.Fatalf("board %+v %v", board, err)
	}
	first := board[0]
	if first.Key != "exampleone" || first.Name != "ExampleOne" || first.Rating != 1016 || first.Matches != 1 ||
		first.R6Counters != (storage.R6Counters{FragScore: -1, Kills: 3, Deaths: 1, TeamKills: 4, Rounds: 1, Seconds: 120}) ||
		!first.UpdatedAt.Equal(time.Unix(1700000200, 0)) || first.Country != "CA" {
		t.Fatalf("row %+v", first)
	}
	if board[1].Key != "strasse" || board[1].Name != "Straße" || board[1].Rating != 984 {
		t.Fatalf("row %+v", board[1])
	}
}

func TestImportWithoutR6Ladder(t *testing.T) {
	ctx := context.Background()
	dbURL := testSchemaURL(t)
	var out bytes.Buffer
	if err := run(ctx, []string{"-sqlite", writeSource(t, false, true)}, func(string) string { return dbURL }, &out); err != nil {
		t.Fatal(err)
	}
	checkSummary(t, out.String(), "r6_ladder", "absent")
}
