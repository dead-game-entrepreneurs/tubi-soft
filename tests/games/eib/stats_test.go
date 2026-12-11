package eib_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubi-soft/internal/games/bia"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/games/eib"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/games/rod"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/service/lobby"
)

// Earned in Blood names the room's lobby type and a skirmish round's mission type
// (docs/games/eib/network.md#stats); Road to Hill 30 and 187 report only protection.
func TestRoomStatsUseOnlyEstablishedFields(t *testing.T) {
	codec := eib.NewLobbyCodec(eib.Info)
	versus := codec.RoomStats(&lobby.Room{RoomSpec: lobby.RoomSpec{ParentID: "1"}, RoundState: "0"})
	require.Equal(t, lobby.RoomStats{GameType: "Adversarial", Attributes: map[string]any{"password_protected": false}}, versus)
	skirmish := codec.RoomStats(&lobby.Room{RoomSpec: lobby.RoomSpec{ParentID: "2", Password: "fixture"}, RoundState: "25"})
	require.Equal(t, lobby.RoomStats{GameType: "Skirmish", Attributes: map[string]any{
		"password_protected": true, "game_mode": 25, "mission_type": "Defense"}}, skirmish)
	outOfRange := codec.RoomStats(&lobby.Room{RoomSpec: lobby.RoomSpec{ParentID: "2"}, RoundState: "41"})
	require.Equal(t, map[string]any{"password_protected": false}, outOfRange.Attributes)

	room := &lobby.Room{RoomSpec: lobby.RoomSpec{ParentID: "1", Password: "fixture"}, RoundState: "3"}
	for _, c := range []lobby.Codec{bia.NewLobbyCodec(bia.Info), rod.NewLobbyCodec(rod.Info)} {
		require.Equal(t, lobby.RoomStats{Attributes: map[string]any{"password_protected": true}}, c.RoomStats(room))
	}
}
