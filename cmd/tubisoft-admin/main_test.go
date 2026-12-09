package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/ladder"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

func TestArguments(t *testing.T) {
	ctx := context.Background()
	noEnv := func(string) string { return "" }
	for _, args := range [][]string{nil, {"init-db"}, {"backup"}, {"ladder"}, {"ladder", "-product", "bad product"},
		{"ladder", "-product", "P", "-mode", "bad mode"}, {"ladder", "-product", "P", "extra"}} {
		require.Error(t, run(ctx, args, noEnv, &bytes.Buffer{}), "%v accepted", args)
	}
	err := run(ctx, []string{"ladder", "-product", "P"}, noEnv, &bytes.Buffer{})
	require.ErrorContains(t, err, "TUBISOFT_DATABASE_URL", "missing database")
}

func TestPrintBoard(t *testing.T) {
	ctx := context.Background()
	memory := storage.NewMemory()
	for _, name := range []string{"First", "Second"} {
		ok, err := memory.CreateAccount(ctx, name, "fixture-password")
		require.NoError(t, err)
		require.True(t, ok, "create %s", name)
	}
	l := ladder.New(memory)
	r := ladder.Report{Schema: ladder.Schema, Product: "GHOSTRECON2PS2", Mode: "assault", Worker: "w", Match: "m",
		Round: 1, Winner: 2, Ranked: true, Players: []ladder.Player{
			{Slot: 0, Account: "First", Team: 2, Stats: ladder.Stats{Kills: 3}},
			{Slot: 1, Account: "Second", Team: 3},
		}}
	_, err := l.Record(ctx, r)
	require.NoError(t, err)
	var out bytes.Buffer
	require.NoError(t, printBoard(ctx, l, "GHOSTRECON2PS2", "", &out))
	require.True(t, strings.HasPrefix(out.String(), "[\n  {\n    \"rank\": 1,\n    \"account\": \"first\",\n    \"name\": \"First\",\n    \"rounds_played\": 1,\n    \"kills\": 3,"),
		"output %s", out.String())
	var rows []map[string]any
	require.NoError(t, json.Unmarshal(out.Bytes(), &rows))
	require.Len(t, rows, 2, "rows %v", rows)
	require.Equal(t, 1.0, rows[0]["team_wins"], "rows %v", rows)
	require.Len(t, rows[0], 13, "rows %v", rows)
	out.Reset()
	require.NoError(t, printBoard(ctx, l, "GHOSTRECON2PS2", "onslaught", &out), "empty board")
	require.Equal(t, "[]\n", out.String(), "empty board")
}
