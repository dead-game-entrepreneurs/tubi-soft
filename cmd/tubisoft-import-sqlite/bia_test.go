package main

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

// The Brothers in Arms tables as BIALadder.__init__ and EIBLadder.__init__
// create them (the Python service's games/bia_ladder.py, eib_ladder.py).
const (
	biaCounterColumns = `score INTEGER NOT NULL, kills INTEGER NOT NULL, deaths INTEGER NOT NULL,
		fired INTEGER NOT NULL, hits INTEGER NOT NULL, ranked_rnds INTEGER NOT NULL, ranked_wins INTEGER NOT NULL,
		friend_rnds INTEGER NOT NULL, friend_wins INTEGER NOT NULL, ally_matches INTEGER NOT NULL,
		axis_matches INTEGER NOT NULL, play_time INTEGER NOT NULL, matches INTEGER NOT NULL, updated_at INTEGER NOT NULL`
	biaLadderSQL = `CREATE TABLE bia_ladder (name_key TEXT PRIMARY KEY REFERENCES accounts(name_key), ` +
		biaCounterColumns + `); CREATE INDEX bia_ladder_rank ON bia_ladder(score);
		CREATE TABLE eib_ladder (name_key TEXT PRIMARY KEY REFERENCES accounts(name_key), ` +
		biaCounterColumns + `); CREATE INDEX eib_ladder_rank ON eib_ladder(score)`
	eibSkirmishSQL = `CREATE TABLE eib_skirmish (name_key TEXT NOT NULL REFERENCES accounts(name_key),
		map_id INTEGER NOT NULL, played INTEGER NOT NULL, wins INTEGER NOT NULL, allies INTEGER NOT NULL,
		axis INTEGER NOT NULL, kills INTEGER NOT NULL, objectives INTEGER NOT NULL, survivors INTEGER NOT NULL,
		completion_best INTEGER NOT NULL, completion_total INTEGER NOT NULL, best_time INTEGER NOT NULL,
		hits INTEGER NOT NULL, fired INTEGER NOT NULL, def_kills INTEGER NOT NULL, maps_reached INTEGER NOT NULL,
		updated_at INTEGER NOT NULL, PRIMARY KEY (name_key, map_id))`
)

func TestImportBIALadders(t *testing.T) {
	ctx := context.Background()
	dbURL := testSchemaURL(t)
	source := writeSource(t, false, true)
	setPragma(t, source, biaLadderSQL)
	setPragma(t, source, eibSkirmishSQL)
	setPragma(t, source, `INSERT INTO bia_ladder VALUES ('exampleone', 6, 6, 2, 40, 20, 2, 2, 0, 0, 0, 2, 600, 2, 1700000200)`)
	setPragma(t, source, `INSERT INTO bia_ladder VALUES ('strasse', 2, 2, 6, 20, 4, 2, 0, 0, 0, 2, 0, 600, 2, 1700000300)`)
	setPragma(t, source, `INSERT INTO eib_ladder VALUES ('strasse', 3, 1, 0, 0, 0, 1, 1, 0, 0, 1, 0, 60, 1, 1700000400)`)
	setPragma(t, source, `INSERT INTO eib_skirmish VALUES ('exampleone', 11, 2, 2, 2, 0, 0, 0, 0, 0, 0, 334, 0, 0, 0, 0, 1700000500)`)
	setPragma(t, source, `INSERT INTO eib_skirmish VALUES ('exampleone', 22, 1, 0, 0, 1, 0, 0, 0, 0, 0, 0, 30, 120, 7, 0, 1700000600)`)
	var out bytes.Buffer
	if err := run(ctx, []string{"-sqlite", source}, func(string) string { return dbURL }, &out); err != nil {
		t.Fatal(err)
	}
	checkSummary(t, out.String(), "bia_ladder", "2", "eib_ladder", "1", "eib_skirmish", "2")
	store, err := storage.OpenPostgres(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	board, err := store.BIAVersusBoard(ctx, storage.BIALadder)
	if err != nil || len(board) != 2 {
		t.Fatalf("board %+v %v", board, err)
	}
	first := board[0]
	if first.Key != "exampleone" || first.Name != "ExampleOne" || first.Matches != 2 ||
		first.BIACounters != (storage.BIACounters{Score: 6, Kills: 6, Deaths: 2, Fired: 40, Hits: 20, RankedRounds: 2,
			RankedWins: 2, AxisMatches: 2, PlayTime: 600}) || !first.UpdatedAt.Equal(time.Unix(1700000200, 0)) {
		t.Fatalf("row %+v", first)
	}
	if board[1].Key != "strasse" || board[1].Name != "Straße" || board[1].Score != 2 {
		t.Fatalf("row %+v", board[1])
	}
	eibBoard, err := store.BIAVersusBoard(ctx, storage.EIBLadder)
	if err != nil || len(eibBoard) != 1 || eibBoard[0].Key != "strasse" || eibBoard[0].Score != 3 {
		t.Fatalf("eib board %+v %v", eibBoard, err)
	}
	timed, err := store.EIBSkirmishBoard(ctx, 11)
	if err != nil || len(timed) != 1 || timed[0].BestTime != 334 || timed[0].Played != 2 {
		t.Fatalf("skirmish board %+v %v", timed, err)
	}
	overall, err := store.EIBSkirmishBoard(ctx, 0)
	if err != nil || len(overall) != 1 || overall[0].Played != 3 || overall[0].DefKills != 7 || overall[0].BestTime != 334 {
		t.Fatalf("overall %+v %v", overall, err)
	}
}

func TestImportWithoutBIALadders(t *testing.T) {
	ctx := context.Background()
	dbURL := testSchemaURL(t)
	var out bytes.Buffer
	if err := run(ctx, []string{"-sqlite", writeSource(t, false, true)}, func(string) string { return dbURL }, &out); err != nil {
		t.Fatal(err)
	}
	checkSummary(t, out.String(), "bia_ladder", "absent", "eib_ladder", "absent", "eib_skirmish", "absent")
}
