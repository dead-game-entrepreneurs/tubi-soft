package xiii_test

import (
	"encoding/binary"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/xiii"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/relay"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/titletest"
)

func le32(n uint32) []byte { return binary.LittleEndian.AppendUint32(nil, n) }

// XIII's NAT reply must not name the relay address: 0x00382670 would then match GAME_STARTED's
// relay host address and dial its LAN branch (the alternate address on its own port 7777).
func TestNATReplyNamesThePlayersOwnAddress(t *testing.T) {
	var codec relay.Codec = xiii.RelayCodec{}
	viewer, ok := codec.(relay.NATViewer)
	require.True(t, ok)
	require.Equal(t, relay.NATOwnAddress, viewer.NATView())
}

func TestDefinitionDefaultsToForcedRelay(t *testing.T) {
	conn := build(t).Connectivity
	require.IsType(t, xiii.RelayCodec{}, conn.Relay)
	// No game-connected report: a guest still in the room counts as connected.
	require.Equal(t, &relay.Adaptive{ConnectTimeout: 60 * time.Second, Success: relay.StayedInRoom}, conn.Adaptive)
	require.NoError(t, relay.Implemented(conn.Relay))
	for requested, want := range map[string]relay.Mode{"": relay.ModeRelay, "adaptive": relay.ModeAdaptive,
		"relay": relay.ModeRelay, "direct": relay.ModeDirect} {
		mode, fallback, err := conn.Mode(xiii.Info.Slug, requested)
		require.NoError(t, err, requested)
		require.Equal(t, want, mode, requested)
		require.False(t, fallback, requested)
	}
}

func TestRelayCodecPlayerData(t *testing.T) {
	c := xiii.RelayCodec{}
	endpoint, err := c.PlayerEndpoint(le32(32001))
	require.NoError(t, err)
	require.Equal(t, relay.Endpoint{NAT: true, Port: 32001}, endpoint, "a port without an address")
	for _, empty := range [][]byte{nil, {}} {
		_, err = c.PlayerEndpoint(empty)
		require.ErrorIs(t, err, relay.ErrNoEndpoint, "the owner's self-join data")
	}
	for _, bad := range [][]byte{{1, 2, 3}, le32(0), le32(65536), {1, 0, 0, 0, 0}} {
		_, err = c.PlayerEndpoint(bad)
		require.Error(t, err, "% x", bad)
		require.NotErrorIs(t, err, relay.ErrNoEndpoint, "% x", bad)
	}
	info := le32(64510)
	out, err := c.WithPlayerEndpoint(info, netip.MustParseAddrPort("203.0.113.9:32001"))
	require.NoError(t, err)
	require.Equal(t, le32(32001), out)
	require.Equal(t, le32(64510), info, "input modified")
	_, err = c.WithPlayerEndpoint([]byte{1}, netip.MustParseAddrPort("203.0.113.9:32001"))
	require.Error(t, err)
	_, err = c.WithPlayerEndpoint(info, netip.MustParseAddrPort("203.0.113.9:0"))
	require.Error(t, err)
}

func TestRelayCodecRewritesTheRegisteredDescriptionPort(t *testing.T) {
	c := xiii.RelayCodec{}
	host := netip.MustParseAddrPort("203.0.113.9:32000")
	for _, tc := range []struct{ info, want string }{
		{"2?17?20?10?N?8:7777", "2?17?20?10?N?8:32000"},
		{"2?17?20?10?N?8:32000", "2?17?20?10?N?8:32000"},
		{"2?17?20?10?N?8:7777\x00", "2?17?20?10?N?8:32000\x00"},
		{"2?17?20?10?N?8:007777", "2?17?20?10?N?8:32000"},
		{"a:000000000000000000000000065536", "a:000000000000000000000000065536"},
		{"info", "info"},
		{"a:b", "a:b"},
		{"a:1:2", "a:1:2"},
		{"a:0", "a:0"},
		{"a:70000", "a:70000"},
		{"", ""},
	} {
		room := &lobby.Room{RoomSpec: lobby.RoomSpec{Info: []byte(tc.info)}}
		shared := room.Info
		require.NoError(t, c.RelayRoom(room, host), "%q", tc.info)
		require.Equal(t, tc.want, string(room.Info), "%q", tc.info)
		require.Equal(t, tc.info, string(shared), "%q modified in place", tc.info)
	}
}

func TestRelayCodecHostChannelEvents(t *testing.T) {
	c := xiii.RelayCodec{}
	joined := []gs.Value{gs.S("50"), gs.L(gs.S("guest"), gs.S("0"), gs.S("1000"), gs.S("198.51.100.20"), gs.S(""), gs.B(nil), gs.S("0"))}
	data := []gs.Value{gs.S("66"), gs.L(gs.S("guest"), gs.B(le32(32001)))}
	name, info, ok := c.MemberEvent(relay.HostChannel, joined)
	require.True(t, ok)
	require.Equal(t, "guest", name)
	require.Nil(t, info)
	name, info, ok = c.MemberEvent(relay.HostChannel, data)
	require.True(t, ok)
	require.Equal(t, "guest", name)
	require.Equal(t, le32(32001), info)
	for _, other := range [][]gs.Value{
		{gs.S("51"), gs.L(gs.S("guest"))},
		{gs.S("50"), gs.L(gs.S("guest"))},
		{gs.S("66"), gs.L(gs.S("guest"), gs.S("not binary"))},
		{gs.S("66")},
	} {
		_, _, ok = c.MemberEvent(relay.HostChannel, other)
		require.False(t, ok, "%v", other)
	}
	_, _, ok = c.MemberEvent(relay.LobbyChannel, data)
	require.False(t, ok, "XIII has no lobby member events")

	view := relay.View{Relay: netip.MustParseAddrPort("203.0.113.9:32001"), Real: netip.MustParseAddr("198.51.100.20")}
	titletest.RequireValues(t, []gs.Value{gs.S("50"), gs.L(gs.S("guest"), gs.S("0"), gs.S("1000"), gs.S("203.0.113.9"),
		gs.S("203.0.113.9"), gs.B(nil), gs.S("0"))}, c.ViewMemberEvent(relay.HostChannel, joined, view), "event 50")
	titletest.RequireValue(t, gs.S("198.51.100.20"), joined[1].Items[3], "shared event modified")
	stale := []gs.Value{gs.S("66"), gs.L(gs.S("guest"), gs.B(le32(64510)))}
	titletest.RequireValues(t, data, c.ViewMemberEvent(relay.HostChannel, stale, view), "event 66")
	require.Equal(t, le32(64510), stale[1].Items[1].Bytes, "shared event modified")
	self := relay.View{Self: true, Relay: view.Relay, Real: view.Real}
	titletest.RequireValues(t, joined, c.ViewMemberEvent(relay.HostChannel, joined, self), "self view")
}
