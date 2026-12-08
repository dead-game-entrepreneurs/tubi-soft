package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/ladder"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

func TestArguments(t *testing.T) {
	ctx := context.Background()
	noEnv := func(string) string { return "" }
	for _, args := range [][]string{nil, {"init-db"}, {"backup"}, {"ladder"}, {"ladder", "-product", "bad product"},
		{"ladder", "-product", "P", "-mode", "bad mode"}, {"ladder", "-product", "P", "extra"}} {
		if err := run(ctx, args, noEnv, &bytes.Buffer{}); err == nil {
			t.Fatalf("%v accepted", args)
		}
	}
	if err := run(ctx, []string{"ladder", "-product", "P"}, noEnv, &bytes.Buffer{}); err == nil ||
		!strings.Contains(err.Error(), "TUBISOFT_DATABASE_URL") {
		t.Fatalf("missing database: %v", err)
	}
}

func TestPrintBoard(t *testing.T) {
	ctx := context.Background()
	memory := storage.NewMemory()
	for _, name := range []string{"First", "Second"} {
		if ok, err := memory.CreateAccount(ctx, name, "fixture-password"); !ok || err != nil {
			t.Fatal(err)
		}
	}
	l := ladder.New(memory)
	r := ladder.Report{Schema: ladder.Schema, Product: "GHOSTRECON2PS2", Mode: "assault", Worker: "w", Match: "m",
		Round: 1, Winner: 2, Ranked: true, Players: []ladder.Player{
			{Slot: 0, Account: "First", Team: 2, Stats: ladder.Stats{Kills: 3}},
			{Slot: 1, Account: "Second", Team: 3},
		}}
	if _, err := l.Record(ctx, r); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := printBoard(ctx, l, "GHOSTRECON2PS2", "", &out); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.String(), "[\n  {\n    \"rank\": 1,\n    \"account\": \"first\",\n    \"name\": \"First\",\n    \"rounds_played\": 1,\n    \"kills\": 3,") {
		t.Fatalf("output %s", out.String())
	}
	var rows []map[string]any
	if err := json.Unmarshal(out.Bytes(), &rows); err != nil || len(rows) != 2 || rows[0]["team_wins"] != 1.0 || len(rows[0]) != 13 {
		t.Fatalf("rows %v %v", rows, err)
	}
	out.Reset()
	if err := printBoard(ctx, l, "GHOSTRECON2PS2", "onslaught", &out); err != nil || out.String() != "[]\n" {
		t.Fatalf("empty board %q %v", out.String(), err)
	}
}
