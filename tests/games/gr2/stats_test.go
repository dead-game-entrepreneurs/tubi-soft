package gr2_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubi-soft/internal/games/gr2"
	"github.com/dead-game-entrepreneurs/tubi-soft/tests/support/statstest"
	"github.com/dead-game-entrepreneurs/tubi-soft/tests/support/titletest"
)

// GR2 reports its dedicated worker's match: map and mode from the description, playing while the
// worker reports players (docs/games/gr2/workers.md#stats).
func TestStatsReportTheDedicatedServerMatch(t *testing.T) {
	path := workerPath(t)
	now := 100.0
	writeRecord(t, path, workerRecord(now, map[string]any{"map": "st05_map", "mode": "team-survival", "players": 3}))
	h := registry(t, path, &now)
	game, body := statstest.Title(t, h)
	require.Zero(t, game.PlayersOnline, "worker players are not signed-in accounts")
	require.Len(t, game.Lobbies, 1)
	lobby := game.Lobbies[0]
	require.Equal(t, "playing", lobby.State)
	require.NotNil(t, lobby.StartedAt)
	require.Equal(t, 3, lobby.Players)
	require.Equal(t, 8, *lobby.MaxPlayers)
	require.Equal(t, "Team Survival", *lobby.GameType)
	require.Equal(t, "ST05", *lobby.Map)
	require.Empty(t, lobby.Attributes)
	statstest.RequireAbsent(t, body, "Tubisoft GR2", "192.0.2.1", "3659")

	now = 101
	writeRecord(t, path, workerRecord(now, map[string]any{"players": 0}))
	game, _ = statstest.Title(t, h)
	require.Equal(t, "waiting", game.Lobbies[0].State)
	require.Nil(t, game.Lobbies[0].StartedAt)
	require.Equal(t, "Assault", *game.Lobbies[0].GameType)
	require.Equal(t, "ST01", *game.Lobbies[0].Map)
}

// Without a worker GR2 still appears, with no lobbies.
func TestStatsWithoutAWorkerListNoLobbies(t *testing.T) {
	game, _ := statstest.Title(t, titletest.New(t, gr2.Definition(), nil))
	require.Equal(t, "gr2", game.Slug)
	require.Empty(t, game.Lobbies)
}
