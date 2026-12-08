package match

import (
	"context"
	"strconv"
	"testing"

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
		if err := m.RoundStarted(context.Background(), s, room, []gs.Value{gs.S(room.IDString()), gs.S("3")}); err != nil {
			t.Fatal(err)
		}
		id, _ := m.RoomMatch(room.ID)
		m.setResult(id, Result{RoomID: room.ID})
		m.players[id] = map[string]bool{"owner": true}
	}
	keptID, _ := m.RoomMatch(kept.ID)
	service.Publish(rt, lobby.RoomRemoved, removed)
	if len(m.rooms) != 1 || m.rooms[kept.ID] != keptID {
		t.Fatalf("room matches %v", m.rooms)
	}
	for name, keys := range map[string][]string{"results": m.results.keys, "modes": m.modes.keys} {
		if len(keys) != 1 || keys[0] != keptID {
			t.Fatalf("%s %v", name, keys)
		}
	}
	if _, ok := m.players[keptID]; !ok || len(m.players) != 1 {
		t.Fatalf("players %v", m.players)
	}
	if _, ok := m.Forget(removed.ID); ok {
		t.Fatal("removed room still had a match")
	}
}

func TestModesAndResultsAreBounded(t *testing.T) {
	_, m, _ := newService(t)
	for i := range MaxMatchModes + 10 {
		m.nextID(gs.S("1"), true)
		m.setResult(strconv.Itoa(i+1), Result{})
	}
	if m.modes.Len() != MaxMatchModes || m.modes.keys[0] != "11" {
		t.Fatalf("modes %d, oldest %s", m.modes.Len(), m.modes.keys[0])
	}
	if m.results.Len() != MaxMatchResults || m.results.keys[0] != strconv.Itoa(MaxMatchModes+10-MaxMatchResults+1) {
		t.Fatalf("results %d, oldest %s", m.results.Len(), m.results.keys[0])
	}
	// A round without a mode records none.
	id := m.nextID(gs.Value{}, false)
	if _, ok := m.modes.Get(strconv.Itoa(id)); ok {
		t.Fatal("mode recorded without one")
	}
}
