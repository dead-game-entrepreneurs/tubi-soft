package relay_test

// The relay engine with a title-neutral codec: rooms of more than two
// relayed players, address and port rewriting in room records, player data,
// lobby member events and host-channel events, and the adaptive policy's
// direct default.

import (
	"errors"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/rod"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/nat"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/relay"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/relaytest"
)

// textCodec is a fake title: player data "nat|address:port", room info
// "host=address:port", lobby event ["50", [name, address, data]] and
// host-channel event ["66", [name, address, port]].
type textCodec struct{}

func textInfo(nat bool, endpoint string) []byte {
	if nat {
		return []byte("nat|" + endpoint)
	}
	return []byte("direct|" + endpoint)
}

func (textCodec) PlayerEndpoint(info []byte) (relay.Endpoint, error) {
	kind, endpoint, ok := strings.Cut(string(info), "|")
	parsed, err := netip.ParseAddrPort(endpoint)
	if !ok || err != nil {
		return relay.Endpoint{}, errors.New("invalid player data")
	}
	return relay.Endpoint{NAT: kind == "nat", Address: parsed.Addr(), Port: int(parsed.Port())}, nil
}

func (textCodec) WithPlayerEndpoint(info []byte, endpoint netip.AddrPort) ([]byte, error) {
	kind, _, _ := strings.Cut(string(info), "|")
	return []byte(kind + "|" + endpoint.String()), nil
}

func (textCodec) RelayRoom(room *lobby.Room, host netip.AddrPort) error {
	room.Info = []byte("host=" + host.String())
	return nil
}

func (textCodec) MemberEvent(channel relay.Channel, event []gs.Value) (string, []byte, bool) {
	switch {
	case channel == relay.LobbyChannel && len(event) == 2 && event[0].Is("50"):
		return event[1].Items[0].Text, event[1].Items[2].Bytes, true
	case channel == relay.HostChannel && len(event) == 2 && event[0].Is("66"):
		return event[1].Items[0].Text, event[1].Items[3].Bytes, true
	}
	return "", nil, false
}

func (textCodec) ViewMemberEvent(channel relay.Channel, event []gs.Value, view relay.View) []gs.Value {
	fields := append([]gs.Value(nil), event[1].Items...)
	address := view.Relay.Addr()
	if view.Self {
		address = view.Real
	}
	fields[1] = gs.S(address.String())
	if channel == relay.HostChannel {
		fields[2] = gs.S(strconv.Itoa(int(view.Relay.Port())))
	} else if !view.Self && view.Relay.Port() != 0 {
		info, _ := textCodec{}.WithPlayerEndpoint(fields[2].Bytes, view.Relay)
		fields[2] = gs.B(info)
	}
	return []gs.Value{event[0], gs.L(fields...)}
}

const textRelay = "203.0.113.9"

type textHarness struct {
	t     *testing.T
	lobby *relaytest.Lobby
	relay *relay.Relay
	sinks map[int]*sink
}

func newTextHarness(t *testing.T, adaptive *relay.Adaptive) *textHarness {
	h := &textHarness{t: t, lobby: &relaytest.Lobby{Rooms: map[int]*lobby.Room{}}, sinks: map[int]*sink{}}
	cfg := &relay.Config{Bind: netip.MustParseAddr("127.0.0.1"), Address: netip.MustParseAddr(textRelay),
		First: 32400, Last: 32405, Adaptive: adaptive}
	require.NoError(t, cfg.Validate())
	h.relay = relay.New(relaytest.NewRuntime(), cfg, h.lobby, textCodec{})
	clock := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	h.relay.SetClock(func() time.Time { return clock })
	for port := cfg.First; port <= cfg.Last; port++ {
		h.sinks[port] = &sink{}
		h.relay.SetWriter(port, h.sinks[port])
	}
	return h
}

func (h *textHarness) member(name, address string) *lobby.LobbyMember {
	m := &lobby.LobbyMember{Name: name, Product: rod.Info.Product, Address: address, Send: func([]gs.Value) {},
		Group: "1", Lobby: "1"}
	h.lobby.Members = append(h.lobby.Members, m)
	return m
}

// admit runs the NAT proof from address:port and confirms the published
// relay endpoint, returning the lease port.
func (h *textHarness) admit(m *lobby.LobbyMember, port int) int {
	h.t.Helper()
	mapped, ok := h.relay.Observe(nat.Request{Username: m.Name, Product: rod.Info.Product, SDK: rod.Info.SDKVersion},
		endpoint(m.Address, port))
	require.True(h.t, ok, "no mapping for %s", m.Name)
	info, err := h.relay.Confirm(relaytest.Peer(m), textInfo(true, mapped.String()))
	require.NoError(h.t, err)
	m.Info = info
	return int(mapped.Port())
}

func (h *textHarness) room(id int, owner *lobby.LobbyMember, members ...*lobby.LobbyMember) *lobby.Room {
	room := &lobby.Room{RoomSpec: lobby.RoomSpec{Product: rod.Info.Product, Info: []byte("host=direct"), GamePort: "7777",
		MaxPlayers: "8"}, ID: id, Owner: storage.Fold(owner.Name), OwnerName: owner.Name, PeerIP: owner.Address,
		Active: true, Members: map[lobby.Member]struct{}{}, MemberInfo: map[lobby.Member][]byte{}}
	h.lobby.Rooms[id] = room
	for _, m := range members {
		m.Group = strconv.Itoa(id)
		room.Members[lobby.Member{IP: m.Address, User: storage.Fold(m.Name)}] = struct{}{}
	}
	return room
}

func TestRoomsRelayMoreThanTwoPlayers(t *testing.T) {
	h := newTextHarness(t, nil)
	players := []*lobby.LobbyMember{h.member("Host", "192.0.2.10"), h.member("Second", "192.0.2.20"),
		h.member("Third", "198.51.100.30"), h.member("Fourth", "198.51.100.30")}
	game := map[*lobby.LobbyMember]int{}
	leases := map[*lobby.LobbyMember]int{}
	for i, m := range players {
		game[m] = 41000 + i
		leases[m] = h.admit(m, game[m])
		require.Equal(t, textInfo(true, textRelay+":"+strconv.Itoa(leases[m])), m.Info, "canonical data")
	}
	outsider := h.member("Outsider", "192.0.2.50")
	outsiderLease := h.admit(outsider, 45000)
	room := h.room(-1, players[0], players...)
	h.room(-2, outsider, outsider)
	require.NoError(t, h.relay.Room(room))
	require.Equal(t, textRelay, room.HostAddress())
	require.Equal(t, strconv.Itoa(leases[players[0]]), room.GamePort)
	require.Equal(t, "host="+textRelay+":"+room.GamePort, string(room.Info))
	require.Equal(t, players[0].Address, room.PeerIP, "ownership changed")
	require.NoError(t, h.relay.Room(room), "rewriting again")
	require.Equal(t, "host="+textRelay+":"+room.GamePort, string(room.Info), "not idempotent")

	// Every ordered pair opens its path, then delivers from the sender's
	// relay socket to the receiver's game endpoint.
	for _, from := range players {
		for _, to := range players {
			if from != to {
				h.relay.Forward(leases[to], []byte("permit"), endpoint(from.Address, game[from]))
			}
		}
	}
	for port := range h.sinks {
		h.sinks[port].sent = nil
	}
	for _, from := range players {
		for _, to := range players {
			if from == to {
				continue
			}
			packet := from.Name + ">" + to.Name
			h.relay.Forward(leases[to], []byte(packet), endpoint(from.Address, game[from]))
			sent := h.sinks[leases[from]].sent
			require.NotEmpty(t, sent, packet)
			require.Equal(t, packet, string(sent[len(sent)-1].packet))
			require.Equal(t, endpoint(to.Address, game[to]), sent[len(sent)-1].peer, packet)
		}
	}
	for port := range h.sinks {
		h.sinks[port].sent = nil
	}
	// Another room's player cannot reach in or out.
	h.relay.Forward(leases[players[1]], []byte("foreign"), endpoint(outsider.Address, 45000))
	h.relay.Forward(outsiderLease, []byte("foreign"), endpoint(players[1].Address, game[players[1]]))
	for port, s := range h.sinks {
		require.Empty(t, s.sent, "port %d forwarded across rooms", port)
	}
	// A player leaving the room loses its paths at once.
	players[3].Group = "1"
	h.relay.MembershipChanged(players[3])
	h.relay.Forward(leases[players[0]], []byte("left"), endpoint(players[3].Address, game[players[3]]))
	require.Empty(t, h.sinks[leases[players[3]]].sent, "forwarded after leaving")
}

func TestMemberAndHostEventsShowRelayEndpointsPerViewer(t *testing.T) {
	h := newTextHarness(t, nil)
	host, guest := h.member("Host", "192.0.2.10"), h.member("Guest", "192.0.2.20")
	hostLease, guestLease := h.admit(host, 41000), h.admit(guest, 42000)
	room := h.room(-1, host, host, guest)

	event := []gs.Value{gs.S("50"), gs.L(gs.S("Guest"), gs.S(guest.Address), gs.B(guest.Info))}
	other := h.relay.MemberEvent(event, "host")
	require.True(t, other[1].Items[1].Is(textRelay), "other view %v", other)
	self := h.relay.MemberEvent(event, "GUEST")
	require.True(t, self[1].Items[1].Is(guest.Address), "self view %v", self)
	require.True(t, event[1].Items[1].Is(guest.Address), "shared event modified")

	notify := [][]gs.Value{
		{gs.S("66"), gs.L(gs.S("Guest"), gs.S(guest.Address), gs.S("42000"), gs.B(guest.Info))},
		{gs.S("51"), gs.L(gs.S("Guest"))},
	}
	viewed := h.relay.HostEvents(room, notify)
	require.Len(t, viewed, 2)
	require.True(t, viewed[0][1].Items[1].Is(textRelay), "host view %v", viewed[0])
	require.True(t, viewed[0][1].Items[2].Is(strconv.Itoa(guestLease)), "host view %v", viewed[0])
	require.True(t, gs.EqualValues(notify[1], viewed[1]), "unrecognized event changed")
	require.True(t, notify[0][1].Items[2].Is("42000"), "shared event modified")
	require.NotEqual(t, hostLease, guestLease)
}

func TestAdaptiveKeepsPlayersDirectUntilAFailureIsRecorded(t *testing.T) {
	h := newTextHarness(t, &relay.Adaptive{ConnectTimeout: 10 * time.Second})
	require.Equal(t, relay.ModeAdaptive, h.relay.Mode())
	host, guest := h.member("Host", "192.0.2.10"), h.member("Guest", "192.0.2.20")
	// NAT reports a direct player's observed endpoint, as without a relay.
	for _, name := range []string{host.Name, "unknown"} {
		mapped, ok := h.relay.Observe(nat.Request{Username: name, Product: rod.Info.Product, SDK: rod.Info.SDKVersion},
			endpoint(host.Address, 41000))
		require.True(t, ok, "%s: lookup declined", name)
		require.Equal(t, endpoint(host.Address, 41000), mapped, "%s: direct player mapped", name)
	}
	direct := textInfo(true, host.Address+":41000")
	info, err := h.relay.Confirm(relaytest.Peer(host), direct)
	require.NoError(t, err)
	require.Equal(t, direct, info, "direct player data rewritten")
	room := h.room(-1, host, host, guest)
	require.NoError(t, h.relay.Room(room))
	require.False(t, room.Relayed(), "direct room relayed")
	require.Equal(t, "host=direct", string(room.Info))
	event := []gs.Value{gs.S("50"), gs.L(gs.S("Host"), gs.S(host.Address), gs.B(direct))}
	require.True(t, gs.EqualValues(event, h.relay.MemberEvent(event, "Guest")), "direct member rewritten")
	// The host's lease is kept in reserve for a later failure; the unknown
	// player has none.
	require.Equal(t, 1, h.relay.Leases())

	forced := newTextHarness(t, nil)
	require.Equal(t, relay.ModeRelay, forced.relay.Mode())
}

// An owner that proves a new mapping retires the lease its relayed room
// advertises; the room moves to the new lease and is announced again.
func TestRelayedRoomFollowsItsOwnersReplacementLease(t *testing.T) {
	for name, adaptive := range map[string]*relay.Adaptive{"forced": nil, "adaptive": {ConnectTimeout: 10 * time.Second}} {
		t.Run(name, func(t *testing.T) {
			h := newTextHarness(t, adaptive)
			host := h.member("Host", "192.0.2.10")
			proof := func(port int) []byte {
				mapped, ok := h.relay.Observe(nat.Request{Username: host.Name, Product: rod.Info.Product,
					SDK: rod.Info.SDKVersion}, endpoint(host.Address, port))
				require.True(t, ok)
				return textInfo(true, mapped.String())
			}
			info, err := h.relay.Confirm(relaytest.Peer(host), proof(41000))
			require.NoError(t, err)
			host.Info = info
			room := h.room(-1, host, host)
			if adaptive != nil {
				// Stands for an earlier direct failure: the room stays relayed.
				room.PublicAddress = textRelay
			}
			require.NoError(t, h.relay.Room(room))
			require.True(t, room.Relayed())
			old, _ := strconv.Atoi(room.GamePort)
			require.Empty(t, h.lobby.Relayed)

			info, err = h.relay.Confirm(relaytest.Peer(host), proof(41001))
			require.NoError(t, err)
			host.Info = info
			leased, _ := h.relay.Lease(old)
			require.False(t, leased, "old lease kept")
			require.NotEqual(t, strconv.Itoa(old), room.GamePort, "room kept the retired lease port")
			current, _ := strconv.Atoi(room.GamePort)
			_, confirmed := h.relay.Lease(current)
			require.True(t, confirmed, "room names an unconfirmed lease")
			require.Equal(t, "host="+textRelay+":"+room.GamePort, string(room.Info))
			require.Equal(t, []*lobby.Room{room}, h.lobby.Relayed, "room not announced again")
		})
	}
}
