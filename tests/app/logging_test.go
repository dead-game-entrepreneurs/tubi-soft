package app_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/app"
)

func TestLoggerWritesJSONAtTheConfiguredLevel(t *testing.T) {
	var out bytes.Buffer
	log := app.NewLogger(&out, slog.LevelInfo)
	log.Debug("packet", "type", "0xdb")
	require.Zero(t, out.Len(), "debug lines are dropped at info")

	log.Info("login accepted", "ip", "192.0.2.2", "user", "Fixture")
	var line map[string]any
	require.NoError(t, json.Unmarshal(out.Bytes(), &line))
	require.Equal(t, "login accepted", line["msg"])
	require.Equal(t, "192.0.2.2", line["ip"], "addresses are logged as they are")
	require.Equal(t, "Fixture", line["user"])
}
