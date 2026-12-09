package relay_test

// Player data that names only a port (XIII's four-byte guest data), player
// data that names no endpoint (XIII's empty self-join data), and a room whose
// registered game port is its owner's pending lease (XIII's launcher
// registration of its NAT-reported port).

import (
	"context"
	"encoding/binary"
	"net/netip"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/rod"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/xiii"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/nat"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/relay"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/relaytest"
)

type portOnlyHarness struct {
	t     *testing.T
	relay *relay.Relay
	lobby *relaytest.Lobby
	rt    *service.Runtime
}

func newPortOnly(t *testing.T) *portOnlyHarness {
	first := relayPorts(t)
	cfg := &relay.Config{Bind: netip.MustParseAddr("127.0.0.1"), Address: netip.MustParseAddr(relayAddress),
		First: first, Last: first + 1}
	rt := relaytest.NewRuntime()
	lob := &relaytest.Lobby{Rooms: map[int]*lobby.Room{}}
	r := relay.New(rt, cfg, lob, xiii.RelayCodec{})
	require.NoError(t, r.Start(context.Background()))
	t.Cleanup(r.Close)
	return &portOnlyHarness{t: t, relay: r, lobby: lob, rt: rt}
}

// member signs in a player from address and proves its NAT mapping; it
// returns the leased port.
func (h *portOnlyHarness) member(name, address string) (*lobby.LobbyMember, int) {
	m := &lobby.LobbyMember{Name: name, Address: address, Group: "1", Lobby: "1"}
	h.rt.Mu.Lock()
	h.lobby.Members = append(h.lobby.Members, m)
	h.rt.Mu.Unlock()
	mapped, ok := h.relay.Observe(nat.Request{Username: name, Product: rod.Info.Product, SDK: rod.Info.SDKVersion},
		netip.AddrPortFrom(netip.MustParseAddr(address), 7777))
	require.True(h.t, ok, "%s: NAT proof declined", name)
	// XIII's NAT reply names the player's own address (NATOwnAddress) with the lease port.
	require.Equal(h.t, address, mapped.Addr().String())
	return m, int(mapped.Port())
}

func (h *portOnlyHarness) confirm(m *lobby.LobbyMember, info []byte) ([]byte, error) {
	h.rt.Mu.Lock()
	defer h.rt.Mu.Unlock()
	return h.relay.Confirm(relaytest.Peer(m), info)
}

func (h *portOnlyHarness) room(room *lobby.Room) error {
	h.rt.Mu.Lock()
	defer h.rt.Mu.Unlock()
	return h.relay.Room(room)
}

func le32(n int) []byte { return binary.LittleEndian.AppendUint32(nil, uint32(n)) }

func TestPortOnlyPlayerDataNamesThePlayersOwnLease(t *testing.T) {
	h := newPortOnly(t)
	guest, port := h.member("Guest", "198.51.100.20")
	other, _ := h.member("Other", "198.51.100.30")
	_, err := h.confirm(other, le32(port))
	require.ErrorIs(t, err, relay.ErrNoProof, "another player's lease port")
	_, err = h.confirm(guest, le32(7777))
	require.ErrorIs(t, err, relay.ErrNoProof, "the real game port")
	info, err := h.confirm(guest, le32(port))
	require.NoError(t, err)
	require.Equal(t, le32(port), info)
	// Confirmed: the published data stays valid.
	info, err = h.confirm(guest, le32(port))
	require.NoError(t, err)
	require.Equal(t, le32(port), info)
	_, err = h.confirm(guest, []byte{1, 2, 3})
	require.Error(t, err, "malformed data")
}

func TestPlayerDataWithoutAnEndpointIsPublishedUnchanged(t *testing.T) {
	h := newPortOnly(t)
	m := &lobby.LobbyMember{Name: "Host", Address: "198.51.100.10"}
	h.rt.Mu.Lock()
	h.lobby.Members = append(h.lobby.Members, m)
	h.rt.Mu.Unlock()
	for _, info := range [][]byte{nil, {}} {
		got, err := h.confirm(m, info)
		require.NoError(t, err)
		require.Equal(t, info, got)
	}
}

func TestRegisteredGamePortConfirmsTheOwnersPendingLease(t *testing.T) {
	h := newPortOnly(t)
	host, port := h.member("Host", "198.51.100.10")
	h.member("Guest", "198.51.100.20")
	room := func(gamePort string) *lobby.Room {
		return &lobby.Room{RoomSpec: lobby.RoomSpec{Product: rod.Info.Product, GamePort: gamePort, LocalIP: "203.0.113.110",
			Info: []byte("2?17?20?10?N?8:" + gamePort)}, ID: 1000, Owner: storage.Fold(host.Name), PeerIP: host.Address,
			Active: true}
	}
	require.ErrorIs(t, h.room(room("7777")), relay.ErrNoOwnerEndpoint, "a port other than the lease")
	stranger := room(strconv.Itoa(port))
	stranger.Owner, stranger.PeerIP = "guest", "198.51.100.20"
	require.ErrorIs(t, h.room(stranger), relay.ErrNoOwnerEndpoint, "another player's lease port")
	relayed := room(strconv.Itoa(port))
	require.NoError(t, h.room(relayed))
	require.True(t, relayed.Relayed())
	require.Equal(t, relayAddress, relayed.HostAddress())
	require.Equal(t, relayAddress, relayed.HostLocalAddress())
	require.Equal(t, strconv.Itoa(port), relayed.GamePort)
	require.Equal(t, "2?17?20?10?N?8:"+strconv.Itoa(port), string(relayed.Info))
	// The registration confirmed the lease: later rooms need no port match.
	again := room("7777")
	require.NoError(t, h.room(again))
	require.Equal(t, strconv.Itoa(port), again.GamePort)
	require.Equal(t, "2?17?20?10?N?8:"+strconv.Itoa(port), string(again.Info))
}
