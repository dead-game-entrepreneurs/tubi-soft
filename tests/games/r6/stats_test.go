package r6_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubi-soft/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubi-soft/tests/support/statstest"
)

// A whole R6 title with a hosted Team Survival round reports both players, the room and its mode
// in a schema-valid document that carries no account, room name or address (docs/stats-api.md).
func TestStatsReportTheRoomAndItsRoundWithoutNames(t *testing.T) {
	h := harness(t)
	game, _ := statstest.Title(t, h)
	require.Equal(t, "r6", game.Slug)
	require.Equal(t, "Tom Clancy's Rainbow Six 3", game.Name)
	require.Zero(t, game.PlayersOnline)
	require.Empty(t, game.Lobbies)

	host := lobbyMember(h, "HostFixture")
	send(host.lobby, "42", gs.B(make([]byte, 24)))
	expect(host.lobby, gs.S("38"), strs("42"))
	send(host.lobby, "12", create("8")...)
	roomID := recv(host.lobby)[1].Items[1].Items[0].Text
	send(host.lobby, "24", joinRoom(roomID)...)
	recv(host.lobby)
	recv(host.lobby)
	guest := lobbyMember(h, "GuestFixture")
	recv(guest.lobby)
	game, _ = statstest.Title(t, h)
	require.Equal(t, 2, game.PlayersOnline)
	require.Equal(t, 1, game.PlayersInLobbies, "the guest is in the parent lobby, not the room")
	require.Len(t, game.Lobbies, 1)
	room := game.Lobbies[0]
	require.Equal(t, roomID, room.ID)
	require.Equal(t, "waiting", room.State)
	require.Nil(t, room.GameType, "no round has named a mode yet")
	require.Nil(t, room.StartedAt)

	send(guest.lobby, "42", gs.B(make([]byte, 24)))
	expect(guest.lobby, gs.S("38"), strs("42"))
	recv(host.lobby)
	send(guest.lobby, "24", joinRoom(roomID)...)
	recv(guest.lobby)
	recv(guest.lobby)
	recv(guest.lobby)
	recv(host.lobby)
	send(host.lobby, "17", gs.S(roomID), gs.S("2"))
	recv(host.lobby)
	recv(host.lobby)
	recv(guest.lobby)

	game, body := statstest.Title(t, h)
	require.Equal(t, 2, game.PlayersOnline)
	require.Equal(t, 2, game.PlayersInLobbies)
	require.Len(t, game.Lobbies, 1)
	room = game.Lobbies[0]
	require.Equal(t, "playing", room.State)
	require.Equal(t, 2, room.Players)
	require.Equal(t, 8, *room.MaxPlayers)
	require.Equal(t, "Team Survival", *room.GameType)
	require.Nil(t, room.Map)
	require.NotNil(t, room.StartedAt)
	require.Empty(t, room.Attributes)
	statstest.RequireAbsent(t, body, "HostFixture", "GuestFixture", "Fixture room", clientIP, "192.0.2.5")

	send(host.lobby, "45", gs.S(roomID))
	expect(host.lobby, gs.S("38"), gs.L(gs.S("45"), strs(roomID)))
	game, _ = statstest.Title(t, h)
	room = game.Lobbies[0]
	require.Equal(t, "waiting", room.State, "the round ended")
	require.Nil(t, room.StartedAt)
	require.Equal(t, "Team Survival", *room.GameType, "the latest round's mode")
}
