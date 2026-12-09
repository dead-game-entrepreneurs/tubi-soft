package bia_test

import (
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/bia"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/relay"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/servicetest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/titletest"
)

func TestConnectivityDefaultsToForcedRelay(t *testing.T) {
	h, _ := newTitle(t)
	conn := h.Title.Services.Connectivity
	require.IsType(t, bia.RelayCodec{}, conn.Relay)
	require.NoError(t, relay.Implemented(conn.Relay))
	// Operation 34 reports a working join; the lease the sign-in NAT proof
	// holds relays a failed host without a new probe.
	require.Equal(t, &relay.Adaptive{ConnectTimeout: 90 * time.Second, Success: relay.GameConnectedReport},
		conn.Adaptive, "adaptive signal")
	require.Equal(t, relay.NATOwnAddress, bia.RelayCodec{}.NATView())
	for requested, want := range map[string]relay.Mode{"": relay.ModeRelay, "adaptive": relay.ModeAdaptive,
		"relay": relay.ModeRelay, "direct": relay.ModeDirect} {
		mode, fallback, err := conn.Mode(bia.Info.Slug, requested)
		require.NoError(t, err, requested)
		require.False(t, fallback, requested)
		require.Equal(t, want, mode, requested)
	}
	// Operation 34 is a room notice, which the lobby publishes as
	// GameConnected.
	require.Contains(t, h.Title.Services.Lobby.RoomNoticeSubtypes, 34)
}

// record is a player record: 198.51.100.7:7777 (host-order word, u16 port,
// two zero bytes) and four opaque bytes.
var record = []byte{7, 100, 51, 198, 0x61, 0x1e, 0, 0, 0xa1, 0xa2, 0xa3, 0xa4}

func TestRelayCodecPlayerRecord(t *testing.T) {
	c := bia.RelayCodec{}
	endpoint, err := c.PlayerEndpoint(record)
	require.NoError(t, err)
	require.Equal(t, relay.Endpoint{NAT: true, Address: netip.MustParseAddr("198.51.100.7"), Port: 7777}, endpoint)
	// The lobby's log decoder reads the same layout (retail runs 3 and 7).
	require.Equal(t, "198.51.100.7:7777 (other)", lobby.EndpointShape(record, "192.0.2.1", true))
	unset, err := c.PlayerEndpoint(make([]byte, bia.PlayerInfoBytes))
	require.NoError(t, err)
	require.False(t, unset.NAT, "empty record counts as negotiated")
	for _, bad := range [][]byte{nil, record[:11], append(append([]byte(nil), record...), 0)} {
		_, err := c.PlayerEndpoint(bad)
		require.Error(t, err, "record of %d bytes", len(bad))
	}
	original := append([]byte(nil), record...)
	relayed, err := c.WithPlayerEndpoint(record, netip.MustParseAddrPort("203.0.113.9:32301"))
	require.NoError(t, err)
	require.Equal(t, []byte{9, 113, 0, 203, 0x2d, 0x7e, 0, 0, 0xa1, 0xa2, 0xa3, 0xa4}, relayed)
	require.Equal(t, original, record, "record modified in place")
	marked := append([]byte(nil), record...)
	marked[6], marked[7] = 0x55, 0x66
	relayed, err = c.WithPlayerEndpoint(marked, netip.MustParseAddrPort("203.0.113.9:32301"))
	require.NoError(t, err)
	require.Equal(t, []byte{0x55, 0x66}, relayed[6:8], "bytes after the port")
	_, err = c.WithPlayerEndpoint(record[:11], netip.MustParseAddrPort("203.0.113.9:1"))
	require.Error(t, err, "short record")
	_, err = c.WithPlayerEndpoint(record, netip.MustParseAddrPort("[2001:db8::1]:1"))
	require.Error(t, err, "IPv6 endpoint")
}

func TestRelayCodecSessionInfo(t *testing.T) {
	h, _ := newTitle(t)
	c := bia.RelayCodec{}
	info := append([]byte(nil), session...)
	room := &lobby.Room{RoomSpec: lobby.RoomSpec{Info: info}}
	host := netip.MustParseAddrPort("203.0.113.9:32300")
	require.NoError(t, c.RelayRoom(room, host))
	want := append([]byte(nil), session...)
	copy(want[4:10], []byte{9, 113, 0, 203, 0x2c, 0x7e})
	require.Equal(t, want, room.Info, "only bytes 4-9 change")
	require.Equal(t, session, info, "session info modified in place")
	// Guests dial what the title's HostEndpoint reads (0x00526450,
	// 0x005264f0).
	require.Equal(t, "203.0.113.9:32300 (other)", codec(h).HostEndpoint(room, "192.0.2.1"))
	again := room.Info
	require.NoError(t, c.RelayRoom(room, host))
	require.Equal(t, again, room.Info, "not idempotent")
	for _, size := range []int{0, 36, bia.SessionInfoBytes + 1} {
		require.Error(t, c.RelayRoom(&lobby.Room{RoomSpec: lobby.RoomSpec{Info: make([]byte, size)}}, host), "%d bytes", size)
	}
}

func TestRelayCodecMemberEvents(t *testing.T) {
	h, _ := newTitle(t)
	c := bia.RelayCodec{}
	member := &lobby.LobbyMember{Name: "Fixture", Address: "198.51.100.7", LocalAddress: "203.0.113.77", Group: "-1000",
		Lobby: "1", Info: record}
	event, err := codec(h).LobbyMemberEvent(member)
	require.NoError(t, err)
	name, info, ok := c.MemberEvent(relay.LobbyChannel, event)
	require.True(t, ok, "member event not recognized")
	require.Equal(t, "Fixture", name)
	require.Equal(t, record, info)
	left, _ := codec(h).LobbyMemberLeft(member)
	for i, other := range [][]gs.Value{left, {gs.S("50")}, {gs.S("50"), gs.S("x")}, {gs.S("50"), gs.L(game.Strs("Fixture")...)},
		{gs.S("50"), gs.L(append(append([]gs.Value(nil), event[1].Items[:5]...), gs.S("data"), gs.S("0"))...)}} {
		_, _, ok := c.MemberEvent(relay.LobbyChannel, other)
		require.False(t, ok, "event %d recognized", i)
	}
	_, _, ok = c.MemberEvent(relay.HostChannel, event)
	require.False(t, ok, "host-channel event recognized")

	shown := servicetest.Show(event)
	// Other members appear at the relay, in both addresses and their record.
	viewed := c.ViewMemberEvent(relay.LobbyChannel, event,
		relay.View{Relay: netip.MustParseAddrPort("203.0.113.9:32301"), Real: netip.MustParseAddr("198.51.100.7")})
	titletest.RequireValues(t, []gs.Value{gs.S("50"), gs.L(gs.S("Fixture"), gs.S("0"), gs.S("-1000"),
		gs.S("203.0.113.9"), gs.S("203.0.113.9"), gs.B([]byte{9, 113, 0, 203, 0x2d, 0x7e, 0, 0, 0xa1, 0xa2, 0xa3, 0xa4}),
		gs.S("0"))}, viewed, "other view")
	// Without a lease port the record is left alone.
	viewed = c.ViewMemberEvent(relay.LobbyChannel, event, relay.View{Relay: netip.MustParseAddrPort("203.0.113.9:0")})
	titletest.RequireValue(t, gs.B(record), viewed[1].Items[5], "record without a lease port")
	// The member's own view keeps its real address with its relay port.
	viewed = c.ViewMemberEvent(relay.LobbyChannel, event, relay.View{Self: true,
		Real: netip.MustParseAddr("198.51.100.7"), Relay: netip.MustParseAddrPort("203.0.113.9:32301")})
	titletest.RequireValues(t, []gs.Value{gs.S("50"), gs.L(gs.S("Fixture"), gs.S("0"), gs.S("-1000"),
		gs.S("198.51.100.7"), gs.S("203.0.113.77"), gs.B([]byte{7, 100, 51, 198, 0x2d, 0x7e, 0, 0, 0xa1, 0xa2, 0xa3, 0xa4}),
		gs.S("0"))}, viewed, "self view")
	require.Equal(t, shown, servicetest.Show(event), "shared event modified")
	// The self event a parent join sends carries no data and stays as is.
	member.Info = nil
	empty, _ := codec(h).LobbyMemberEvent(member)
	titletest.RequireValues(t, empty, c.ViewMemberEvent(relay.LobbyChannel, empty, relay.View{Self: true,
		Real: netip.MustParseAddr("198.51.100.7"), Relay: netip.MustParseAddrPort("203.0.113.9:32301")}), "empty self view")
}
