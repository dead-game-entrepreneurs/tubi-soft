package main

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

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
	require.NoError(t, run(ctx, []string{"-sqlite", source}, func(string) string { return dbURL }, &out))
	checkSummary(t, out.String(), "bia_ladder", "2", "eib_ladder", "1", "eib_skirmish", "2")
	store, err := storage.OpenPostgres(ctx, dbURL)
	require.NoError(t, err)
	defer store.Close()
	board, err := store.BIAVersusBoard(ctx, storage.BIALadder)
	require.NoError(t, err, "board")
	require.Len(t, board, 2, "board %+v", board)
	first := board[0]
	require.Equal(t, "exampleone", first.Key, "row %+v", first)
	require.Equal(t, "ExampleOne", first.Name, "row %+v", first)
	require.Equal(t, int64(2), first.Matches, "row %+v", first)
	require.Equal(t, storage.BIACounters{Score: 6, Kills: 6, Deaths: 2, Fired: 40, Hits: 20, RankedRounds: 2,
		RankedWins: 2, AxisMatches: 2, PlayTime: 600}, first.BIACounters, "row %+v", first)
	require.True(t, first.UpdatedAt.Equal(time.Unix(1700000200, 0)), "row %+v", first)
	require.Equal(t, "strasse", board[1].Key, "row %+v", board[1])
	require.Equal(t, "Straße", board[1].Name, "row %+v", board[1])
	require.Equal(t, int64(2), board[1].Score, "row %+v", board[1])
	eibBoard, err := store.BIAVersusBoard(ctx, storage.EIBLadder)
	require.NoError(t, err, "eib board")
	require.Len(t, eibBoard, 1, "eib board %+v", eibBoard)
	require.Equal(t, "strasse", eibBoard[0].Key, "eib board %+v", eibBoard)
	require.Equal(t, int64(3), eibBoard[0].Score, "eib board %+v", eibBoard)
	timed, err := store.EIBSkirmishBoard(ctx, 11)
	require.NoError(t, err, "skirmish board")
	require.Len(t, timed, 1, "skirmish board %+v", timed)
	require.Equal(t, int64(334), timed[0].BestTime, "skirmish board %+v", timed)
	require.Equal(t, int64(2), timed[0].Played, "skirmish board %+v", timed)
	overall, err := store.EIBSkirmishBoard(ctx, 0)
	require.NoError(t, err, "overall")
	require.Len(t, overall, 1, "overall %+v", overall)
	require.Equal(t, int64(3), overall[0].Played, "overall %+v", overall)
	require.Equal(t, int64(7), overall[0].DefKills, "overall %+v", overall)
	require.Equal(t, int64(334), overall[0].BestTime, "overall %+v", overall)
}

func TestImportWithoutBIALadders(t *testing.T) {
	ctx := context.Background()
	dbURL := testSchemaURL(t)
	var out bytes.Buffer
	require.NoError(t, run(ctx, []string{"-sqlite", writeSource(t, false, true)}, func(string) string { return dbURL }, &out))
	checkSummary(t, out.String(), "bia_ladder", "absent", "eib_ladder", "absent", "eib_skirmish", "absent")
}
