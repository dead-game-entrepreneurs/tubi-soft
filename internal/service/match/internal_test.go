package match

import (
	"context"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
)

type noLobby struct{}

func (noLobby) HostRoom(*service.Session) *lobby.Room { return nil }
func (noLobby) InRoom(int) []*lobby.LobbyMember       { return nil }

type startCodec struct{}

func (startCodec) MatchStartedEvent(*lobby.Room, int) ([]gs.Value, error) { return nil, nil }
func (startCodec) MatchResultsEvent(string, []gs.Value, gs.Value, any) ([]gs.Value, error) {
	return nil, nil
}

func newService(t *testing.T) (*service.Runtime, *Service, *service.Session) {
	t.Helper()
	rt := service.NewRuntime(&game.Info{Slug: "fixture"}, nil, nil)
	return rt, New(rt, noLobby{}, Options{Codec: startCodec{}}), &service.Session{RT: rt, Log: rt.Log}
}

// Port of internal/rooms TestRemoveDropsTheRoomsUnrecordedMatch.
func TestRoomRemovalDropsOnlyThatRoomsUnrecordedMatch(t *testing.T) {
	rt, m, s := newService(t)
	removed, kept := &lobby.Room{ID: 1000}, &lobby.Room{ID: 1001}
	for _, room := range []*lobby.Room{removed, kept} {
		require.NoError(t, m.RoundStarted(context.Background(), s, room, []gs.Value{gs.S(room.IDString()), gs.S("3")}))
		id, _ := m.RoomMatch(room.ID)
		m.setResult(id, Result{RoomID: room.ID})
		m.players[id] = map[string]bool{"owner": true}
	}
	keptID, _ := m.RoomMatch(kept.ID)
	service.Publish(rt, lobby.RoomRemoved, removed)
	require.Equal(t, map[int]string{kept.ID: keptID}, m.rooms)
	for name, keys := range map[string][]string{"results": m.results.keys, "modes": m.modes.keys} {
		require.Equal(t, []string{keptID}, keys, name)
	}
	require.Len(t, m.players, 1, "players %v", m.players)
	require.Contains(t, m.players, keptID)
	_, ok := m.Forget(removed.ID)
	require.False(t, ok, "removed room still had a match")
}

func TestModesAndResultsAreBounded(t *testing.T) {
	_, m, _ := newService(t)
	for i := range MaxMatchModes + 10 {
		m.nextID(gs.S("1"), true)
		m.setResult(strconv.Itoa(i+1), Result{})
	}
	require.Equal(t, MaxMatchModes, m.modes.Len())
	require.Equal(t, "11", m.modes.keys[0], "oldest mode")
	require.Equal(t, MaxMatchResults, m.results.Len())
	require.Equal(t, strconv.Itoa(MaxMatchModes+10-MaxMatchResults+1), m.results.keys[0], "oldest result")
	// A round without a mode records none.
	id := m.nextID(gs.Value{}, false)
	_, ok := m.modes.Get(strconv.Itoa(id))
	require.False(t, ok, "mode recorded without one")
}
