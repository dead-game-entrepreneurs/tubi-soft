package xiii_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubi-soft/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubi-soft/tests/support/statstest"
	"github.com/dead-game-entrepreneurs/tubi-soft/tests/support/titletest"
)

// The host's game description and its host-channel round operations reach the stats document,
// with raw game-type and map indices (docs/games/xiii/network-protocol.md#stats).
func TestStatsReadTheHostDescriptionAndRound(t *testing.T) {
	h := newHarness(t)
	room := hostedRoom(t, h, "2?17?20?10?Y?16:7777")
	id := room.IDString()
	game, body := statstest.Title(t, h.Harness)
	require.Equal(t, 1, game.PlayersOnline)
	require.Equal(t, 1, game.PlayersInLobbies)
	require.Len(t, game.Lobbies, 1)
	lobby := game.Lobbies[0]
	require.Equal(t, id, lobby.ID)
	require.Equal(t, "waiting", lobby.State)
	require.Equal(t, 1, lobby.Players)
	require.Equal(t, 16, *lobby.MaxPlayers)
	require.Equal(t, "game type 2", *lobby.GameType)
	require.Equal(t, "map 17", *lobby.Map)
	require.Equal(t, map[string]any{"frag_limit": 20.0, "time_limit": 10.0, "private": true}, lobby.Attributes)
	statstest.RequireAbsent(t, body, "Example", hostIP)

	h.send(hostRequest(1, 0xd1, op("17", gs.S(id), gs.S("3"))))
	_, _, replies := frames(t, [][]byte{h.next()})
	titletest.RequireValues(t, op("17", gs.S(id)), replies[0], "round start")
	game, _ = statstest.Title(t, h.Harness)
	require.Equal(t, "playing", game.Lobbies[0].State)
	require.NotNil(t, game.Lobbies[0].StartedAt)

	h.send(hostRequest(2, 0xd1, op("45", gs.S(id))))
	frames(t, [][]byte{h.next()})
	game, _ = statstest.Title(t, h.Harness)
	require.Equal(t, "waiting", game.Lobbies[0].State)
	require.Nil(t, game.Lobbies[0].StartedAt)
}

// A description the profile cannot read leaves the game-dependent fields empty, not guessed.
func TestStatsLeaveAnUnreadableDescriptionNull(t *testing.T) {
	h := newHarness(t)
	hostedRoom(t, h, "info")
	game, _ := statstest.Title(t, h.Harness)
	require.Len(t, game.Lobbies, 1)
	require.Nil(t, game.Lobbies[0].GameType)
	require.Nil(t, game.Lobbies[0].Map)
	require.Empty(t, game.Lobbies[0].Attributes)
}
