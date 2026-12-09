package r6_test

// R6's relay codec and connectivity declaration
// (docs/games/r6/network.md#connectivity).

import (
	"encoding/binary"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/r6"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/relay"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/servicetest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/titletest"
)

var relayCodec = r6.RelayCodec{}

// natWord is the NAT reply's address for R6 (little-endian: first octet in
// the low byte).
func natWord(address string) uint32 {
	return binary.LittleEndian.Uint32(netip.MustParseAddr(address).AsSlice())
}

// playerRecord is a 24-byte record as 0x004013a0 publishes it: the NAT
// word stored natively, the little-endian port, then 18 bytes kept as is.
func playerRecord(address string, port int) []byte {
	record := make([]byte, 24)
	binary.LittleEndian.PutUint32(record, natWord(address))
	binary.LittleEndian.PutUint16(record[4:], uint16(port))
	for i := 6; i < len(record); i++ {
		record[i] = byte(0xa0 + i)
	}
	return record
}

// gameData is 84 bytes of host game data: +0x48 is 1 for a player-hosted
// game and the last eight bytes hold the NAT endpoint and two more bytes.
func gameData(address string, port int) []byte {
	data := make([]byte, 84)
	for i := range data {
		data[i] = byte(i)
	}
	binary.LittleEndian.PutUint32(data[0x48:], 1)
	binary.LittleEndian.PutUint32(data[0x4c:], natWord(address))
	binary.LittleEndian.PutUint16(data[0x50:], uint16(port))
	return data
}

// R6 defaults to adaptive: operation 34 is its success signal, and the lease
// its sign-in NAT proof holds relays a failed host without a new probe.
func TestR6DefaultsToForcedRelay(t *testing.T) {
	conn := newTitle(t).Title.Services.Connectivity
	require.NoError(t, conn.Validate())
	require.IsType(t, r6.RelayCodec{}, conn.Relay)
	require.NoError(t, relay.Implemented(conn.Relay))
	require.Equal(t, &relay.Adaptive{ConnectTimeout: 90 * time.Second, Success: relay.GameConnectedReport}, conn.Adaptive)
	// A relay-address NAT reply sent the retail guest to relay:3658, and a host whose own game data
	// named the relay skipped NAT ENABLE for every relayed member.
	require.Equal(t, relay.NATOwnAddress, r6.RelayCodec{}.NATView())
	require.True(t, r6.RelayCodec{}.OwnerSeesRealAddress())
	for requested, want := range map[string]relay.Mode{"": relay.ModeRelay, "adaptive": relay.ModeAdaptive,
		"relay": relay.ModeRelay, "direct": relay.ModeDirect} {
		mode, fallback, err := conn.Mode(r6.Info.Slug, requested)
		require.NoError(t, err, requested)
		require.Equal(t, want, mode, requested)
		require.False(t, fallback, requested)
	}
}

func TestPlayerRecordEndpointByteOrder(t *testing.T) {
	record := playerRecord("203.0.113.9", 32201)
	// The octets in order, then 32201 (0x7dc9) little-endian.
	require.Equal(t, []byte{203, 0, 113, 9, 0xc9, 0x7d}, record[:6])
	parsed, err := relayCodec.PlayerEndpoint(record)
	require.NoError(t, err)
	require.Equal(t, relay.Endpoint{NAT: true, Address: netip.MustParseAddr("203.0.113.9"), Port: 32201}, parsed)
	// The lobby's endpoint log reads the same order.
	require.Equal(t, "203.0.113.9:32201 (other)", lobby.EndpointShape(record, "198.51.100.10", false))

	for name, info := range map[string][]byte{
		"no address": playerRecord("0.0.0.0", 32201),
		"no port":    playerRecord("203.0.113.9", 0),
	} {
		parsed, err := relayCodec.PlayerEndpoint(info)
		require.NoError(t, err, name)
		require.False(t, parsed.NAT, name)
	}
	for _, size := range []int{0, 12, 23, 25, 28} {
		_, err := relayCodec.PlayerEndpoint(make([]byte, size))
		require.Error(t, err, "%d bytes", size)
	}
}

func TestWithPlayerEndpointKeepsTheRestOfTheRecord(t *testing.T) {
	record := playerRecord("192.0.2.100", 3658)
	original := append([]byte(nil), record...)
	out, err := relayCodec.WithPlayerEndpoint(record, netip.MustParseAddrPort("203.0.113.9:32202"))
	require.NoError(t, err)
	require.Equal(t, playerRecord("203.0.113.9", 32202), out)
	require.Equal(t, original, record, "input modified")
	_, err = relayCodec.WithPlayerEndpoint(record, netip.MustParseAddrPort("[2001:db8::1]:32202"))
	require.Error(t, err)
	_, err = relayCodec.WithPlayerEndpoint(make([]byte, 28), netip.MustParseAddrPort("203.0.113.9:32202"))
	require.Error(t, err)
}

func TestRelayRoomRewritesTheHostEndpointInTheGameData(t *testing.T) {
	data := gameData("192.0.2.100", 3658)
	room := &lobby.Room{RoomSpec: lobby.RoomSpec{Info: data}}
	host := netip.MustParseAddrPort("203.0.113.9:32200")
	require.NoError(t, relayCodec.RelayRoom(room, host))
	want := gameData("203.0.113.9", 32200)
	require.Equal(t, want, room.Info)
	require.Equal(t, gameData("192.0.2.100", 3658), data, "input modified")
	// Only +0x4c-0x51 change: +0x48 and the last two bytes are kept.
	require.Equal(t, data[:0x4c], room.Info[:0x4c])
	require.Equal(t, data[0x52:], room.Info[0x52:])
	require.NoError(t, relayCodec.RelayRoom(room, host), "idempotent")
	require.Equal(t, want, room.Info)

	for _, size := range []int{0, 9, 83, 85} {
		room := &lobby.Room{RoomSpec: lobby.RoomSpec{Info: make([]byte, size)}}
		require.Error(t, relayCodec.RelayRoom(room, host), "%d bytes", size)
	}
}

func TestMemberEventReadsTheLobbyCodecsOperation50(t *testing.T) {
	info := playerRecord("203.0.113.9", 32201)
	event, err := r6.NewLobbyCodec(r6.Info).LobbyMemberEvent(&lobby.LobbyMember{Name: "Fixture", Group: "-1000",
		Address: "198.51.100.10", LocalAddress: "203.0.113.120", Info: info})
	require.NoError(t, err)
	name, got, ok := relayCodec.MemberEvent(relay.LobbyChannel, event)
	require.True(t, ok)
	require.Equal(t, "Fixture", name)
	require.Equal(t, info, got)
	_, _, ok = relayCodec.MemberEvent(relay.HostChannel, event)
	require.False(t, ok, "R6 has no host channel")
	for name, other := range map[string][]gs.Value{
		"member left": {gs.S("51"), gs.L(gs.S("Fixture"), gs.S("1"))},
		"no list":     {gs.S("50"), gs.S("Fixture")},
		"short":       {gs.S("50"), gs.L(gs.S("Fixture"), gs.S("0"), gs.S("1"))},
		"text data": {gs.S("50"), gs.L(gs.S("Fixture"), gs.S("0"), gs.S("1"), gs.S("198.51.100.10"),
			gs.S("198.51.100.10"), gs.S("data"), gs.S("0"))},
	} {
		_, _, ok := relayCodec.MemberEvent(relay.LobbyChannel, other)
		require.False(t, ok, name)
	}
}

func TestViewMemberEventPerViewer(t *testing.T) {
	canonical := playerRecord("203.0.113.9", 32201)
	event := []gs.Value{gs.S("50"), gs.L(gs.S("Fixture"), gs.S("0"), gs.S("-1000"), gs.S("198.51.100.10"),
		gs.S("203.0.113.120"), gs.B(canonical), gs.S("0"))}
	shown := servicetest.Show(event)
	view := func(v relay.View) []gs.Value { return relayCodec.ViewMemberEvent(relay.LobbyChannel, event, v) }
	member := func(address, local string, info []byte) []gs.Value {
		return []gs.Value{gs.S("50"), gs.L(gs.S("Fixture"), gs.S("0"), gs.S("-1000"), gs.S(address), gs.S(local),
			gs.B(info), gs.S("0"))}
	}

	// Another member holding a lease: the relay in both addresses and its data.
	titletest.RequireValues(t, member("203.0.113.9", "203.0.113.9", canonical),
		view(relay.View{Relay: netip.MustParseAddrPort("203.0.113.9:32201"), Real: netip.MustParseAddr("198.51.100.10")}))
	// Without a lease (forced mode): relay addresses, data unchanged.
	titletest.RequireValues(t, member("203.0.113.9", "203.0.113.9", canonical),
		view(relay.View{Relay: netip.AddrPortFrom(netip.MustParseAddr("203.0.113.9"), 0)}))
	// The member itself: its real address with its relay port.
	titletest.RequireValues(t, member("198.51.100.10", "203.0.113.120", playerRecord("198.51.100.10", 32201)),
		view(relay.View{Self: true, Real: netip.MustParseAddr("198.51.100.10"),
			Relay: netip.MustParseAddrPort("203.0.113.9:32201")}))
	require.Equal(t, shown, servicetest.Show(event), "shared event modified")
}

// Operation 34 is a room notice for R6; the lobby publishes it as
// lobby.GameConnected (R6's adaptive success signal).
func TestRoomOperation34ReachesTheGameConnectedTopic(t *testing.T) {
	h := harness(t)
	var joined, connected, left []lobby.RoomGuest
	h.Locked(func() {
		service.Subscribe(h.RT, lobby.GuestJoined, func(g lobby.RoomGuest) { joined = append(joined, g) })
		service.Subscribe(h.RT, lobby.GameConnected, func(g lobby.RoomGuest) { connected = append(connected, g) })
		service.Subscribe(h.RT, lobby.GuestLeft, func(g lobby.RoomGuest) { left = append(left, g) })
	})
	snapshot := func() (j, c, l []lobby.RoomGuest) {
		h.Locked(func() { j, c, l = append(j, joined...), append(c, connected...), append(l, left...) })
		return
	}
	host := lobbyMember(h, "HostFixture")
	send(host.lobby, "42", gs.B(playerRecord(clientIP, 3658)))
	expect(host.lobby, gs.S("38"), strs("42"))
	send(host.lobby, "12", create("8")...)
	roomID := recv(host.lobby)[1].Items[1].Items[0].Text
	send(host.lobby, "24", joinRoom(roomID)...)
	expect(host.lobby, gs.S("38"), gs.L(gs.S("24"), strs(roomID, "")))
	recv(host.lobby)
	// The owner reports 34 while its match loads; it is published but is no
	// guest's attempt.
	send(host.lobby, "34", gs.S(roomID))
	host.lobby.SendEmpty(0x3a)
	host.lobby.Expect(0x3a)

	guest := lobbyMember(h, "GuestFixture")
	recv(guest.lobby) // the owner as a room member
	send(guest.lobby, "42", gs.B(playerRecord(clientIP, 3659)))
	expect(guest.lobby, gs.S("38"), strs("42"))
	send(guest.lobby, "24", joinRoom(roomID)...)
	expect(guest.lobby, gs.S("38"), gs.L(gs.S("24"), strs(roomID, "")))
	expectPrefix(guest.lobby, "53", roomID)
	expectPrefix(guest.lobby, "50", "HostFixture")
	j, c, _ := snapshot()
	require.Len(t, j, 1)
	require.Equal(t, "GuestFixture", j[0].Name)
	require.Equal(t, lobby.Member{IP: clientIP, User: "guestfixture"}, j[0].Member)
	require.Equal(t, roomID, j[0].Room.IDString())
	require.Len(t, c, 1)
	require.Equal(t, lobby.Member{IP: clientIP, User: "hostfixture"}, c[0].Member, "owner report")

	send(guest.lobby, "34", gs.S(roomID))
	guest.lobby.SendEmpty(0x3a)
	guest.lobby.Expect(0x3a)
	_, c, _ = snapshot()
	require.Len(t, c, 2)
	require.Equal(t, lobby.Member{IP: clientIP, User: "guestfixture"}, c[1].Member)
	require.Equal(t, "GuestFixture", c[1].Name)
	require.Same(t, j[0].Room, c[1].Room)

	send(guest.lobby, "8", gs.S(roomID))
	expect(guest.lobby, gs.S("38"), gs.L(gs.S("8"), strs(roomID)))
	_, _, l := snapshot()
	require.Len(t, l, 1)
	require.Equal(t, "left", l[0].Reason)
	require.Equal(t, lobby.Member{IP: clientIP, User: "guestfixture"}, l[0].Member)
}
