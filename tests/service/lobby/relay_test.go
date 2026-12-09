package lobby_test

// The lobby's relay hook points and adaptive-relay signals, with a
// recording relay: launcher rooms are rewritten on activation, players are
// listed as relay peers, published player data is confirmed (also for
// titles without parent-lobby members), and guests' room steps are
// published.

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/lobbytest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/servicetest"
)

const relayIP = "203.0.113.9"

// recordingRelay advertises every room at relayIP:32000 and prefixes
// confirmed player data. Guarded by Runtime.Mu.
type recordingRelay struct {
	rooms     []*lobby.Room
	confirmed []lobby.Peer
	moved     []any
}

func (r *recordingRelay) MemberEvent(event []gs.Value, _ string) []gs.Value { return event }
func (r *recordingRelay) MembershipChanged(key any)                         { r.moved = append(r.moved, key) }
func (r *recordingRelay) Confirm(peer lobby.Peer, info []byte) ([]byte, error) {
	r.confirmed = append(r.confirmed, peer)
	return append([]byte("relayed:"), info...), nil
}
func (r *recordingRelay) Room(room *lobby.Room) error {
	r.rooms = append(r.rooms, room)
	room.PublicAddress, room.LocalIP, room.GamePort = relayIP, relayIP, "32000"
	return nil
}

func (r *recordingRelay) OwnerRoom(room *lobby.Room) *lobby.Room { return room }

type guestStep struct {
	kind, name, reason string
	room               int
}

func recordGuests(h *lobbytest.Harness) *[]guestStep {
	var steps []guestStep
	h.Locked(func() {
		for kind, topic := range map[string]*service.Topic[lobby.RoomGuest]{
			"joined": lobby.GuestJoined, "connected": lobby.GameConnected, "left": lobby.GuestLeft,
		} {
			service.Subscribe(h.RT, topic, func(g lobby.RoomGuest) {
				steps = append(steps, guestStep{kind, g.Name, g.Reason, g.Room.ID})
			})
		}
	})
	return &steps
}

func peerNames(peers []lobby.Peer) map[string]*lobby.Room {
	out := map[string]*lobby.Room{}
	for _, p := range peers {
		out[p.Name+"@"+p.Address] = p.Room
	}
	return out
}

func TestLauncherRoomRelayHooksAndGuestSignals(t *testing.T) {
	h := newXIII(t)
	host := &lobbytest.HostChannel{}
	r := &recordingRelay{}
	h.Locked(func() {
		h.Lobby.AttachHostChannel(host)
		h.Lobby.AttachRelay(r)
	})
	steps := recordGuests(h)
	room := activeRoom(t, h, "host", hostIP, lobbytest.XIIIRegistration("Example", "description:7777", hostIP))
	h.Locked(func() {
		require.Equal(t, []*lobby.Room{room}, r.rooms, "activation rewrites the room")
		require.Equal(t, relayIP, room.HostAddress())
		require.True(t, room.Relayed())
		// The host signed in on the host channel only: its room stands for it.
		peers := h.Lobby.RelayPeers()
		require.Len(t, peers, 1)
		require.Equal(t, lobby.Peer{Key: lobby.Member{IP: hostIP, User: "host"}, Name: "host", Address: hostIP, Room: room}, peers[0])
	})
	guest := h.PlainLobbyLogin(guestIP, "guest")
	id := room.IDString()
	h.Locked(func() {
		require.Equal(t, map[string]*lobby.Room{"host@" + hostIP: room, "guest@" + guestIP: nil},
			peerNames(h.Lobby.RelayPeers()), "a guest outside the room")
	})
	guest.Send(0xd1, joinRequest(room, xiiiProduct)...)
	expectLobby(guest, ok38("24", gs.L(gs.S(id))))
	guest.Receive() // room record
	h.Locked(func() {
		require.Equal(t, map[string]*lobby.Room{"host@" + hostIP: room, "guest@" + guestIP: room},
			peerNames(h.Lobby.RelayPeers()), "a joined guest")
		require.Len(t, r.moved, 1, "join reported")
	})
	guest.Send(0xd1, op("42", lobbytest.LE32(64510))...)
	expectLobby(guest, ok38("42"))
	// GAME_STARTED names the relay's advertisement.
	expectLobby(guest, []gs.Value{gs.S("56"), gs.L(gs.S(id), gs.B(nil), gs.S("32000"), gs.S(relayIP), gs.S(relayIP))})
	h.Locked(func() {
		require.Len(t, r.confirmed, 1)
		require.Equal(t, "guest", r.confirmed[0].Name)
		require.Same(t, room, r.confirmed[0].Room)
		require.Equal(t, append([]byte("relayed:"), lobbytest.LE32(64510).Bytes...), room.MemberInfo[lobby.Member{IP: guestIP, User: "guest"}])
	})
	calls := host.Calls()
	require.Len(t, calls, 1)
	require.Equal(t, append([]byte("relayed:"), lobbytest.LE32(64510).Bytes...), calls[0].Info, "the host sees confirmed data")
	guest.Send(0xd1, op("8", gs.S(id))...)
	expectLobby(guest, ok38("8", gs.L(gs.S(id))))
	h.Locked(func() {
		require.Len(t, r.moved, 2, "leave reported")
		require.Equal(t, r.moved[0], r.moved[1], "keyed by the guest's session")
	})
	h.Locked(func() {
		require.Equal(t, []guestStep{{"joined", "guest", "", room.ID}, {"left", "guest", "left", room.ID}}, *steps)
	})
}

// A launcher host proves its NAT mapping before it registers, and its lease
// must outlive the launcher connection: its sign-ins and rooms are one peer.
func TestLauncherHostIsOneRelayPeerFromSignInToItsActiveRoom(t *testing.T) {
	h := newXIII(t)
	key := lobby.Member{IP: hostIP, User: "host"}
	peers := func() []lobby.Peer {
		var out []lobby.Peer
		h.Locked(func() { out = h.Lobby.RelayPeers() })
		return out
	}
	h.CreateAccount("host", "fixture-password")
	l := h.Launcher(hostIP, "Host", "fixture-password")
	l.Expect(0x26, gs.B([]byte{0x66}), gs.L(gs.S("")))
	require.Equal(t, []lobby.Peer{{Key: key, Name: "host", Address: hostIP}}, peers(), "signed in on the launcher")
	browser := h.PlainLobbyLogin(hostIP, "Host")
	require.Equal(t, []lobby.Peer{{Key: key, Name: "Host", Address: hostIP}}, peers(), "with a lobby session")
	l.Send(0xd5, lobbytest.XIIIRegistration("Example", "description:7777", hostIP)...)
	expectRegistered(l, "1000")
	l.Close()
	browser.Close()
	require.Equal(t, []lobby.Peer{{Key: key, Name: "host", Address: hostIP}}, peers(), "a pending room")
	browser = h.PlainLobbyLogin(hostIP, "Host")
	var room *lobby.Room
	h.Locked(func() { room = h.Lobby.Activate(1000, "host", hostIP) })
	require.NotNil(t, room)
	require.Equal(t, []lobby.Peer{{Key: key, Name: "Host", Address: hostIP, Room: room}}, peers(),
		"an idle lobby session plays in the room it hosts")
	browser.Close()
	require.Equal(t, []lobby.Peer{{Key: key, Name: "host", Address: hostIP, Room: room}}, peers(), "the active room")

	// A registration that never completes stops standing for its owner.
	h.CreateAccount("other", "fixture-password")
	l = h.Launcher(guestIP, "other", "fixture-password")
	l.Expect(0x26, gs.B([]byte{0x66}), gs.L(gs.S("")))
	l.Send(0xd5, lobbytest.XIIIRegistration("Other", "description:7777", guestIP)...)
	expectRegistered(l, "1001")
	l.Close()
	require.Len(t, peers(), 2, "a pending registration")
	h.Clock.Advance(lobby.PendingRoomDuration)
	require.Equal(t, []lobby.Peer{{Key: key, Name: "host", Address: hostIP, Room: room}}, peers(), "an expired registration")
}

func TestMembersRoomSignalsIncludeGameConnectedNotices(t *testing.T) {
	h := lobbytest.New(t, lobbytest.MembersInfo, lobbytest.MembersOptions())
	r := &recordingRelay{}
	h.Locked(func() { h.Lobby.AttachRelay(r) })
	steps := recordGuests(h)
	enter := func(ip, name string) *servicetest.Client {
		c := h.PlainLobbyLogin(ip, name)
		c.Send(0xd1, op("23", strs("1", "", "256")...)...)
		c.Receive()
		c.Receive()
		return c
	}
	host := enter(hostIP, "HostFixture")
	host.Send(0xd1, op("12", lobbytest.MembersCreate("8")...)...)
	expectLobby(host, ok38("12", gs.L(strs("1000", "", "1")...)))
	h.Locked(func() {
		require.Len(t, r.rooms, 1, "creation rewrites the room before activation")
		peers := h.Lobby.RelayPeers()
		require.Len(t, peers, 1)
		require.IsType(t, &lobby.LobbyMember{}, peers[0].Key, "members are keyed by their lobby member")
		require.Nil(t, peers[0].Room, "the owner is not yet recorded in its room")
	})
	enter(guestIP, "GuestFixture")
	guest := enter("192.0.2.4", "Second")
	guest.Send(0xd1, joinRequest(&lobby.Room{ID: 1000}, "1.0")...)
	expectLobby(guest, ok38("24", gs.L(strs("1000", "")...)))
	guest.Send(0xd1, op("34", gs.S("1000"))...)
	guest.Close()
	h.Locked(func() {
		require.Len(t, h.Lobby.RelayPeers(), 2, "the departed guest is no peer")
	})
	h.Locked(func() {
		require.Equal(t, []guestStep{{"joined", "Second", "", 1000}, {"connected", "Second", "", 1000},
			{"left", "Second", "disconnected", 1000}}, *steps)
	})
}

// refusingRelay fails every room advertisement, as a forced relay does for
// an owner without a confirmed lease; with direct set it leaves rooms
// alone, as adaptive mode does for a direct room.
type refusingRelay struct {
	recordingRelay
	direct bool
}

func (r *refusingRelay) Room(room *lobby.Room) error {
	r.rooms = append(r.rooms, room)
	if r.direct {
		return nil
	}
	return errors.New("relay room owner has no confirmed endpoint")
}

func TestLauncherRoomActivationNeedsTheRelaysAdvertisement(t *testing.T) {
	h := newXIII(t)
	r := &refusingRelay{}
	h.Locked(func() { h.Lobby.AttachRelay(r) })
	var room *lobby.Room
	h.Locked(func() {
		var err error
		room, err = h.Lobby.Register("host", hostIP, lobbytest.XIIIRegistration("Example", "description:7777", hostIP))
		require.NoError(t, err)
		require.Nil(t, h.Lobby.Activate(room.ID, room.Owner, room.PeerIP), "activated without the relay")
		require.False(t, room.Active)
		require.Nil(t, h.Lobby.ActiveRoom(room.ID))
		require.Len(t, r.rooms, 1)
	})
	guest := h.PlainLobbyLogin(guestIP, "guest")
	guest.Send(0xd1, op("9", gs.S("1"))...)
	expectLobby(guest, parentRefresh(t, h.Lobby.Codec()))

	// The registration stays pending: the direct path (adaptive) activates it.
	h.Locked(func() {
		r.direct = true
		require.Same(t, room, h.Lobby.Activate(room.ID, room.Owner, room.PeerIP))
		require.False(t, room.Relayed())
		// An active room is not deactivated by a later refusal.
		r.direct = false
		require.Same(t, room, h.Lobby.Activate(room.ID, room.Owner, room.PeerIP))
		require.True(t, room.Active)
	})
}
