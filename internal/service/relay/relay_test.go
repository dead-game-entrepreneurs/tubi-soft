package relay_test

// Ports internal/games/rod/relay_test.go (tests/test_rod_relay.py
// RelayAdmissionTests) to the generic relay with the 187 codec and a fake
// lobby. These drive the relay through export_test.go's bridge (clock,
// writers, forwarding and lease state); the configuration and socket tests
// live in tests/service/relay.

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/rod"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/nat"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/relay"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/relaytest"
)

var (
	relayPlayerInfo  = relaytest.PlayerInfo
	relaySessionInfo = relaytest.SessionInfo
)

type sent struct {
	packet []byte
	peer   netip.AddrPort
}

type sink struct{ sent []sent }

func (s *sink) WriteToUDPAddrPort(b []byte, addr netip.AddrPort) (int, error) {
	s.sent = append(s.sent, sent{append([]byte(nil), b...), addr})
	return len(b), nil
}

type admission struct {
	t           *testing.T
	rt          *service.Runtime
	lobby       *relaytest.Lobby
	relay       *relay.Relay
	clock       time.Time
	sinks       map[int]*sink
	host, guest *lobby.LobbyMember
}

func newAdmission(t *testing.T) *admission {
	a := &admission{t: t, clock: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC), sinks: map[int]*sink{},
		lobby: &relaytest.Lobby{Rooms: map[int]*lobby.Room{}, NextID: 1}}
	a.rt = relaytest.NewRuntime()
	cfg := &relay.Config{Bind: netip.MustParseAddr("127.0.0.1"), Address: netip.MustParseAddr("203.0.113.9"), First: 30400, Last: 30403}
	a.relay = relay.New(a.rt, cfg, a.lobby, rod.RelayCodec{})
	a.relay.SetClock(func() time.Time { return a.clock })
	for port := 30400; port <= 30403; port++ {
		a.sinks[port] = &sink{}
		a.relay.SetWriter(port, a.sinks[port])
	}
	a.host = a.member("Host", "192.0.2.10")
	a.guest = a.member("Guest", "192.0.2.20")
	return a
}

func (a *admission) member(name, address string) *lobby.LobbyMember {
	m := &lobby.LobbyMember{Name: name, Product: rod.Info.Product, Address: address, Send: func([]gs.Value) {}, Group: "1", Lobby: "1"}
	a.lobby.Members = append(a.lobby.Members, m)
	return m
}

func endpoint(address string, port int) netip.AddrPort {
	return netip.AddrPortFrom(netip.MustParseAddr(address), uint16(port))
}

func (a *admission) proof(m *lobby.LobbyMember, port int) (netip.AddrPort, bool) {
	return a.relay.Observe(nat.Request{Username: m.Name, Product: rod.Info.Product, SDK: rod.Info.SDKVersion}, endpoint(m.Address, port))
}

func (a *admission) admitted(m *lobby.LobbyMember, port int) int {
	a.t.Helper()
	mapped, ok := a.proof(m, port)
	require.True(a.t, ok, "no mapping for %s", m.Name)
	m.Info = relayPlayerInfo(mapped.Addr().String(), int(mapped.Port()))
	_, err := a.relay.Confirm(relaytest.Peer(m), m.Info)
	require.NoError(a.t, err)
	return int(mapped.Port())
}

// memberEvent is 187's lobby member event 50 (rod's LobbyMemberEvent).
func memberEvent(m *lobby.LobbyMember) []gs.Value {
	local := m.LocalAddress
	if local == "" {
		local = m.Address
	}
	return []gs.Value{gs.S("50"), gs.L(gs.S(m.Name), gs.S("0"), gs.S(m.Group), gs.S(m.Address), gs.S(local),
		gs.B(m.Info), gs.S("0"))}
}

func playerPort(t *testing.T, info []byte) int {
	t.Helper()
	parsed, err := rod.DecodePlayerInfo(info)
	require.NoError(t, err)
	return parsed.Port
}

// roomFor creates an active 187 room (negative IDs) with members in it.
func (a *admission) roomFor(owner *lobby.LobbyMember, members ...*lobby.LobbyMember) *lobby.Room {
	room := &lobby.Room{
		RoomSpec: lobby.RoomSpec{Name: "Fixture room", Product: rod.Info.Product, GroupType: "5", ParentID: "1",
			MaxPlayers: "4", MaxSpectators: "0", Info: relaySessionInfo(7777), GamePort: "7777",
			GameVersion: "1.0", SDKVersion: rod.Info.SDKVersion, LocalIP: owner.Address},
		ID: -a.lobby.NextID, Owner: storage.Fold(owner.Name), OwnerName: owner.Name, PeerIP: owner.Address,
		Active: true, Members: map[lobby.Member]struct{}{}, MemberInfo: map[lobby.Member][]byte{},
		HostConnections: map[any]struct{}{},
	}
	a.lobby.NextID++
	a.lobby.Rooms[room.ID] = room
	for _, m := range members {
		m.Group = strconv.Itoa(room.ID)
		room.Members[lobby.Member{IP: m.Address, User: storage.Fold(m.Name)}] = struct{}{}
	}
	return room
}

func (a *admission) forward(port int, packet string, from *lobby.LobbyMember, fromPort int) {
	a.relay.Forward(port, []byte(packet), endpoint(from.Address, fromPort))
}

func (a *admission) nothingSent() bool {
	for _, s := range a.sinks {
		if len(s.sent) > 0 {
			return false
		}
	}
	return true
}

func TestTCPConfirmationAndSameRoomRequiredThenOpaqueBidirectional(t *testing.T) {
	a := newAdmission(t)
	hp := a.admitted(a.host, 41000)
	mapped, _ := a.proof(a.guest, 42000)
	gp := int(mapped.Port())
	a.guest.Info = relayPlayerInfo(mapped.Addr().String(), gp)
	_, err := a.relay.Confirm(relaytest.Peer(a.guest), a.guest.Info)
	require.NoError(t, err)
	a.forward(hp, "parent only", a.guest, 42000)
	require.Empty(t, a.sinks[gp].sent, "parent-lobby members forwarded")
	room := a.roomFor(a.host, a.host, a.guest)
	require.NoError(t, a.relay.Room(room))
	require.Equal(t, a.host.Address, room.PeerIP, "ownership changed") // ownership remains real
	require.Equal(t, "203.0.113.9", room.PublicAddress, "advertised address")
	require.Equal(t, "203.0.113.9", room.LocalIP, "advertised local address")
	require.Equal(t, hp, int(binary.LittleEndian.Uint16(room.Info[32:])), "room info port")
	require.Equal(t, strconv.Itoa(hp), room.GamePort, "room game port")
	packet := make([]byte, 0, 2048)
	for i := 0; i < 8; i++ {
		for b := 0; b < 256; b++ {
			packet = append(packet, byte(b))
		}
	}
	a.relay.Forward(hp, packet, endpoint(a.guest.Address, 42000))
	// The host has not opened a socket path to the guest's relay yet.
	require.Empty(t, a.sinks[gp].sent, "forwarded before the reverse path opened")
	a.forward(gp, "", a.host, 41000)
	s := a.sinks[gp].sent
	require.Len(t, s, 1, "guest socket sent %v", s)
	require.Equal(t, packet, s[0].packet, "guest socket packet")
	require.Equal(t, endpoint(a.host.Address, 41000), s[0].peer, "guest socket peer")
	s = a.sinks[hp].sent
	require.Len(t, s, 1, "host socket sent %v", s)
	require.Empty(t, s[0].packet, "host socket packet")
	require.Equal(t, endpoint(a.guest.Address, 42000), s[0].peer, "host socket peer")
	a.guest.Group = "1"
	a.forward(hp, "after leave", a.guest, 42000)
	require.Len(t, a.sinks[gp].sent, 1, "forwarded after leaving the room")
}

// An unconfirmed lease's NAT-proved endpoint may send before its player publishes (a Brothers in
// Arms member pings the lobby first): the datagram is held and replayed only once the lease is
// confirmed, then waits like any first datagram for the reverse path.
func TestUnconfirmedSourceIsHeldUntilConfirmed(t *testing.T) {
	a := newAdmission(t)
	hp := a.admitted(a.host, 41000)
	mapped, _ := a.proof(a.guest, 42000)
	gp := int(mapped.Port())
	room := a.roomFor(a.host, a.host, a.guest)
	require.NoError(t, a.relay.Room(room))
	a.forward(gp, "permit", a.host, 41000) // dropped: the guest's lease is unconfirmed
	a.forward(hp, "early", a.guest, 42000)
	require.True(t, a.nothingSent(), "unconfirmed source forwarded")
	a.forward(hp, "stranger", a.guest, 42999) // not the NAT-proved endpoint: dropped

	a.guest.Info = relayPlayerInfo(mapped.Addr().String(), gp)
	_, err := a.relay.Confirm(relaytest.Peer(a.guest), a.guest.Info)
	require.NoError(t, err)
	require.True(t, a.nothingSent(), "released before the reverse path opened")
	a.forward(gp, "permit", a.host, 41000)
	s := a.sinks[hp].sent
	require.Len(t, s, 1, "host socket sent %v", s)
	require.Equal(t, "permit", string(s[0].packet))
	s = a.sinks[gp].sent
	require.Len(t, s, 1, "guest socket sent %v", s)
	require.Equal(t, "early", string(s[0].packet), "the early datagram after confirmation")
	require.Equal(t, endpoint(a.host.Address, 41000), s[0].peer)
}

// Expired early datagrams make room for fresh ones, and only the fresh ones are replayed.
func TestExpiredEarlyDatagramsYieldToFreshOnes(t *testing.T) {
	a := newAdmission(t)
	hp := a.admitted(a.host, 41000)
	mapped, _ := a.proof(a.guest, 42000)
	gp := int(mapped.Port())
	require.NoError(t, a.relay.Room(a.roomFor(a.host, a.host, a.guest)))
	for range relay.StartupPackets {
		a.forward(hp, "stale", a.guest, 42000)
	}
	a.clock = a.clock.Add(relay.StartupDuration + time.Second)
	a.forward(hp, "fresh", a.guest, 42000)
	a.guest.Info = relayPlayerInfo(mapped.Addr().String(), gp)
	_, err := a.relay.Confirm(relaytest.Peer(a.guest), a.guest.Info)
	require.NoError(t, err)
	a.forward(gp, "permit", a.host, 41000)
	s := a.sinks[gp].sent
	require.Len(t, s, 1, "guest socket sent %v", s)
	require.Equal(t, "fresh", string(s[0].packet))
}

// A membership change drops early datagrams, as it drops held ones: they were sent under the old
// membership.
func TestMembershipChangeDropsEarlyDatagrams(t *testing.T) {
	a := newAdmission(t)
	hp := a.admitted(a.host, 41000)
	mapped, _ := a.proof(a.guest, 42000)
	gp := int(mapped.Port())
	require.NoError(t, a.relay.Room(a.roomFor(a.host, a.host, a.guest)))
	a.forward(hp, "early", a.guest, 42000)
	a.relay.MembershipChanged(a.guest)
	a.guest.Info = relayPlayerInfo(mapped.Addr().String(), gp)
	_, err := a.relay.Confirm(relaytest.Peer(a.guest), a.guest.Info)
	require.NoError(t, err)
	a.forward(gp, "permit", a.host, 41000)
	require.True(t, a.nothingSent(), "early datagram replayed after a membership change")
	a.forward(hp, "fresh", a.guest, 42000)
	s := a.sinks[gp].sent
	require.Len(t, s, 1, "guest socket sent %v", s)
	require.Equal(t, "fresh", string(s[0].packet))
	require.Len(t, a.sinks[hp].sent, 1, "held permit flushed")
}

// The destination's membership change drops early datagrams addressed to it too.
func TestDestinationMembershipChangeDropsEarlyDatagrams(t *testing.T) {
	a := newAdmission(t)
	hp := a.admitted(a.host, 41000)
	mapped, _ := a.proof(a.guest, 42000)
	gp := int(mapped.Port())
	require.NoError(t, a.relay.Room(a.roomFor(a.host, a.host, a.guest)))
	a.forward(hp, "early", a.guest, 42000)
	a.relay.MembershipChanged(a.host)
	a.guest.Info = relayPlayerInfo(mapped.Addr().String(), gp)
	_, err := a.relay.Confirm(relaytest.Peer(a.guest), a.guest.Info)
	require.NoError(t, err)
	a.forward(gp, "permit", a.host, 41000)
	require.True(t, a.nothingSent(), "early datagram to a moved player replayed")
}

// A sign-in lease held for the player (no lobby presence bound yet) loses its early datagrams on a
// membership change too.
func TestMembershipChangeDropsAHeldLeasesEarlyDatagrams(t *testing.T) {
	a := newAdmission(t)
	hp := a.admitted(a.host, 41000)
	guest := a.lobby.Members[1]
	a.lobby.Members = a.lobby.Members[:1]
	a.lobby.Sessions = append(a.lobby.Sessions, lobby.Member{IP: guest.Address, User: storage.Fold(guest.Name)})
	mapped, ok := a.proof(guest, 42000)
	require.True(t, ok, "no sign-in lease")
	gp := int(mapped.Port())
	a.forward(hp, "early", guest, 42000)
	a.lobby.Members = append(a.lobby.Members, guest)
	require.NoError(t, a.relay.Room(a.roomFor(a.host, a.host, guest)))
	a.relay.MembershipChanged(guest)
	guest.Info = relayPlayerInfo(mapped.Addr().String(), gp)
	_, err := a.relay.Confirm(relaytest.Peer(guest), guest.Info)
	require.NoError(t, err)
	a.forward(gp, "permit", a.host, 41000)
	require.True(t, a.nothingSent(), "a held lease's early datagram replayed after a membership change")
}

func TestSpoofedClaimSameNATCannotReplaceConfirmedMapping(t *testing.T) {
	a := newAdmission(t)
	hp := a.admitted(a.host, 41000)
	// Another token request can claim the same name/IP, but only the owner's
	// authenticated TCP publication can confirm that candidate.
	mapped, _ := a.proof(a.host, 49999)
	pending := int(mapped.Port())
	_, err := a.relay.Confirm(relaytest.Peer(a.guest), relayPlayerInfo("203.0.113.9", pending))
	require.Error(t, err, "another member confirmed the claim")
	_, confirmed := a.relay.Lease(hp)
	require.True(t, confirmed, "confirmed lease lost")
	leased, confirmed := a.relay.Lease(pending)
	require.True(t, leased, "pending lease lost")
	require.False(t, confirmed, "pending lease confirmed")
	a.admitted(a.guest, 42000)
	a.roomFor(a.host, a.host, a.guest)
	a.forward(hp, "spoofed port", a.guest, 42001)
	a.forward(hp, "unconfirmed claim", a.host, 49999)
	require.True(t, a.nothingSent(), "spoofed datagram forwarded")
}

func TestSharedNATDistinctPortsAndPerViewerMemberAddresses(t *testing.T) {
	a := newAdmission(t)
	a.guest.Address = a.host.Address
	hp, gp := a.admitted(a.host, 41000), a.admitted(a.guest, 42000)
	a.roomFor(a.host, a.host, a.guest)
	a.forward(gp, "permit", a.host, 41000)
	a.forward(hp, "shared NAT", a.guest, 42000)
	s := a.sinks[gp].sent
	require.Len(t, s, 1, "sent %v", s)
	require.Equal(t, "shared NAT", string(s[0].packet))
	require.Equal(t, endpoint(a.host.Address, 41000), s[0].peer)
	event := memberEvent(a.host)
	viewed := a.relay.MemberEvent(event, a.guest.Name)
	require.True(t, gs.EqualValues(viewed[1].Items[3:5], []gs.Value{gs.S("203.0.113.9"), gs.S("203.0.113.9")}),
		"other view %v", viewed[1].Items[3:5])
	// The room owner sees a guest's local address as the marker of its relay port (187's introduction).
	byOwner := a.relay.MemberEvent(memberEvent(a.guest), a.host.Name)
	require.True(t, gs.EqualValues(byOwner[1].Items[3:5], []gs.Value{gs.S("203.0.113.9"), gs.S(rod.Marker(uint16(gp)).String())}),
		"owner view %v", byOwner[1].Items[3:5])
	self := a.relay.MemberEvent(event, "HOST")
	require.Equal(t, hp, playerPort(t, self[1].Items[5].Bytes), "self view port")
	require.Equal(t, []byte{10, 2, 0, 192}, self[1].Items[5].Bytes[4:8], "self view address")
	// The shared event is never modified.
	require.Equal(t, a.host.Info, event[1].Items[5].Bytes, "event mutated")
	require.Equal(t, "192.0.2.10", a.host.Address, "event mutated")
	require.True(t, gs.EqualValues(event[1].Items[3:5], []gs.Value{gs.S(a.host.Address), gs.S(a.host.Address)}), "event mutated")
	// Other events pass through unchanged.
	left := []gs.Value{gs.S("51"), gs.L(gs.S(a.host.Name), gs.S("1"))}
	got := a.relay.MemberEvent(left, a.guest.Name)
	require.True(t, gs.EqualValues(got, left), "other event %v", got)
}

func TestSelfNATViewPreventsFalseSameNATAndRoundTripsCanonically(t *testing.T) {
	a := newAdmission(t)
	hp, _ := a.admitted(a.host, 41000), a.admitted(a.guest, 42000)
	own := a.relay.MemberEvent(memberEvent(a.host), a.host.Name)
	other := a.relay.MemberEvent(memberEvent(a.guest), a.host.Name)
	ownInfo, otherInfo := own[1].Items[5].Bytes, other[1].Items[5].Bytes
	for _, info := range [][]byte{ownInfo, otherInfo} {
		_, err := rod.DecodePlayerInfo(info)
		require.NoError(t, err)
	}
	// An equal pair triggers native 0x00463560's local-address/3658
	// announcement, overriding a successfully negotiated relay endpoint.
	require.NotEqual(t, ownInfo[4:8], otherInfo[4:8], "self view address equals the other member's")
	require.Equal(t, a.guest.Info, otherInfo, "other member's view changed")
	published := append([]byte(nil), ownInfo...)
	published[0] = 2
	canonical, err := a.relay.Confirm(relaytest.Peer(a.host), published)
	require.NoError(t, err)
	require.Equal(t, append([]byte{2}, a.host.Info[1:]...), canonical, "canonical")
	require.Equal(t, ownInfo[1:], published[1:], "published data modified in place")
	_, err = a.relay.Confirm(relaytest.Peer(a.host), relayPlayerInfo(a.guest.Address, hp))
	require.Error(t, err, "foreign address confirmed")
	mapped, _ := a.proof(a.host, 49999)
	_, err = a.relay.Confirm(relaytest.Peer(a.host), relayPlayerInfo(a.host.Address, int(mapped.Port())))
	require.Error(t, err, "self view of an unconfirmed lease confirmed")
}

func TestAnotherRoomCannotUseAConfirmedEndpoint(t *testing.T) {
	a := newAdmission(t)
	hp := a.admitted(a.host, 41000)
	a.admitted(a.guest, 42000)
	a.roomFor(a.host, a.host, a.guest)
	other := a.member("Other", "192.0.2.30")
	op := a.admitted(other, 43000)
	a.roomFor(other, other)
	a.forward(op, "foreign room", a.host, 41000)
	a.forward(hp, "foreign room", other, 43000)
	require.True(t, a.nothingSent(), "cross-room datagram forwarded")
}

func TestRoomRemovalSizeRateExpiryAndDisconnectCleanup(t *testing.T) {
	a := newAdmission(t)
	hp, gp := a.admitted(a.host, 41000), a.admitted(a.guest, 42000)
	room := a.roomFor(a.host, a.host, a.guest)
	a.forward(gp, "permit", a.host, 41000)
	a.relay.Forward(hp, make([]byte, relay.MaxPacket+1), endpoint(a.guest.Address, 42000))
	require.True(t, a.nothingSent(), "oversized datagram forwarded")
	for i := 0; i < relay.PacketsPerSecond+5; i++ {
		a.forward(hp, "game", a.guest, 42000)
	}
	require.Len(t, a.sinks[gp].sent, relay.PacketsPerSecond)
	a.clock = a.clock.Add(time.Second)
	a.forward(hp, "refilled", a.guest, 42000)
	require.Len(t, a.sinks[gp].sent, relay.PacketsPerSecond+1, "after refill")
	delete(a.lobby.Rooms, room.ID)
	room.Active = false
	a.forward(hp, "room removed", a.guest, 42000)
	require.Len(t, a.sinks[gp].sent, relay.PacketsPerSecond+1, "forwarded after room removal")
	stranger := a.member("Pending", "192.0.2.30")
	mapped, _ := a.proof(stranger, 43000)
	a.clock = a.clock.Add(31 * time.Second)
	a.relay.Sweep()
	leased, _ := a.relay.Lease(int(mapped.Port()))
	require.False(t, leased, "unconfirmed lease survived")
	// The live owner's waiting room mapping outlives a NAT-control FIN.
	leased, _ = a.relay.Lease(hp)
	require.True(t, leased, "live lease expired")
	a.lobby.Leave(a.guest)
	a.relay.Sweep()
	leased, _ = a.relay.Lease(gp)
	require.False(t, leased, "departed member's lease survived")
	require.True(t, a.relay.ReuseAfter(gp).After(a.clock), "released port is immediately reusable")
}

func TestStartupQueueIsBoundedExpiresAndDoesNotSurviveRoomChanges(t *testing.T) {
	a := newAdmission(t)
	hp, gp := a.admitted(a.host, 41000), a.admitted(a.guest, 42000)
	a.roomFor(a.host, a.host, a.guest)
	for i := 0; i < 20; i++ {
		a.relay.Forward(hp, []byte{byte(i)}, endpoint(a.guest.Address, 42000))
	}
	require.Empty(t, a.sinks[gp].sent, "forwarded before the reverse path opened")
	a.forward(gp, "permit", a.host, 41000)
	var got []byte
	for _, s := range a.sinks[gp].sent {
		got = append(got, s.packet...)
	}
	require.Equal(t, []byte{0, 1, 2, 3, 4, 5, 6, 7}, got, "flushed")
	// A membership event within the same room (XIII's host joining its own room) keeps the paths.
	a.sinks[gp].sent = nil
	a.relay.MembershipChanged(a.guest)
	a.forward(hp, "same room", a.guest, 42000)
	require.Len(t, a.sinks[gp].sent, 1, "same-room membership event closed the path")
	// Moving to another room closes them.
	a.roomFor(a.host, a.host, a.guest)
	a.relay.MembershipChanged(a.guest)
	a.sinks[gp].sent = nil
	a.forward(hp, "expired", a.guest, 42000)
	a.clock = a.clock.Add(6 * time.Second)
	a.forward(gp, "permit", a.host, 41000)
	require.Empty(t, a.sinks[gp].sent, "expired packet flushed")
	a.forward(hp, "fresh", a.guest, 42000)
	s := a.sinks[gp].sent
	require.Len(t, s, 1, "sent %v", s)
	require.Equal(t, "fresh", string(s[0].packet))
	require.Equal(t, endpoint(a.host.Address, 41000), s[0].peer)
	a.roomFor(a.host, a.host, a.guest)
	a.relay.MembershipChanged(a.guest)
	a.forward(hp, "left room", a.guest, 42000)
	a.roomFor(a.host, a.host, a.guest)
	a.relay.MembershipChanged(a.guest)
	a.forward(gp, "new room permit", a.host, 41000)
	require.Len(t, a.sinks[gp].sent, 1, "held packet survived a membership change")
}

func TestPoolBoundWrongProductUnknownMemberAndSameAddress(t *testing.T) {
	a := newAdmission(t)
	_, ok := a.relay.Observe(nat.Request{Username: "missing", Product: rod.Info.Product, SDK: rod.Info.SDKVersion}, endpoint(a.host.Address, 1))
	require.False(t, ok, "unknown member mapped")
	_, ok = a.relay.Observe(nat.Request{Username: a.host.Name, Product: "OTHER", SDK: rod.Info.SDKVersion}, endpoint(a.host.Address, 1))
	require.False(t, ok, "other product mapped")
	_, ok = a.relay.Observe(nat.Request{Username: a.host.Name, Product: rod.Info.Product, SDK: "OTHER"}, endpoint(a.host.Address, 1))
	require.False(t, ok, "other SDK mapped")
	same := a.member("Local", "203.0.113.9")
	_, ok = a.proof(same, 41000)
	require.False(t, ok, "relay-address member mapped")
	// A live player keeps one pending lease: a new endpoint replaces it.
	first, ok := a.proof(a.host, 41000)
	require.True(t, ok, "first proof")
	second, ok := a.proof(a.host, 41001)
	require.True(t, ok, "second proof")
	require.NotEqual(t, first.Port(), second.Port())
	leased, _ := a.relay.Lease(int(first.Port()))
	require.False(t, leased, "earlier pending lease kept")
	require.Equal(t, 1, a.relay.Leases(), "pending leases for one player")
	// A repeated proof from the same endpoint reuses its lease.
	again, ok := a.proof(a.host, 41001)
	require.True(t, ok, "repeated proof")
	require.Equal(t, second, again, "repeated proof")
	// Distinct players fill the pool (the replaced port is still in its reuse delay).
	for i := range 2 {
		_, ok := a.proof(a.member(fmt.Sprintf("Filler%d", i), fmt.Sprintf("198.51.100.%d", 10+i)), 41000)
		require.True(t, ok, "pool port for filler %d", i)
	}
	_, ok = a.proof(a.guest, 41000)
	require.False(t, ok, "mapped beyond the pool")
}

func TestConfirmAndRoomFailClosedThroughTheLobbyInterface(t *testing.T) {
	a := newAdmission(t)
	// No NAT proof: the lobby interface rejects the player data and the room.
	got, err := a.relay.Confirm(relaytest.Peer(a.guest), relayPlayerInfo("203.0.113.9", 30400))
	require.ErrorIs(t, err, relay.ErrNoProof)
	require.Nil(t, got)
	room := a.roomFor(a.host, a.host)
	require.ErrorIs(t, a.relay.Room(room), relay.ErrNoOwnerEndpoint)
	require.Equal(t, a.host.Address, room.PeerIP, "ownership changed")
	// Invalid player data and session settings are codec errors.
	_, err = a.relay.Confirm(relaytest.Peer(a.guest), []byte("short"))
	require.Error(t, err, "invalid player data confirmed")
	a.admitted(a.host, 41000)
	room.Info = make([]byte, 33)
	err = a.relay.Room(room)
	require.Error(t, err, "short session info")
	require.NotErrorIs(t, err, relay.ErrNoOwnerEndpoint, "short session info")
}

func TestCloseForgetsLeasesAndDeclinesProofs(t *testing.T) {
	a := newAdmission(t)
	a.admitted(a.host, 41000)
	a.relay.Close()
	require.Zero(t, a.relay.Leases(), "leases survived close")
	_, ok := a.proof(a.guest, 42000)
	require.False(t, ok, "closed relay mapped")
}

// Brothers in Arms and Earned in Blood end the NAT lookup with the game version ("1.0") where XIII,
// R6 and 187 send the SDK version; both identify the title.
func TestNATLookupMayCarryTheGameVersion(t *testing.T) {
	a := newAdmission(t)
	mapped, ok := a.relay.Observe(nat.Request{Username: a.host.Name, Product: rod.Info.Product, SDK: rod.Info.GameVersion},
		endpoint(a.host.Address, 41000))
	require.True(t, ok, "game-version lookup declined")
	leased, _ := a.relay.Lease(int(mapped.Port()))
	require.True(t, leased, "no lease for the game-version lookup")
}
