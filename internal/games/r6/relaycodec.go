package r6

import (
	"encoding/binary"
	"errors"
	"net/netip"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/relay"
)

// Layouts and evidence: docs/games/r6/network.md#connectivity.
const (
	// playerInfoBytes: operation 42's record (0x004013a0), IPv4 at +0, port at +4.
	playerInfoBytes = 24
	// gameDataBytes: the only size 0x00404780 lists; the host's NAT endpoint is at +0x4c.
	gameDataBytes    = 84
	gameDataEndpoint = 0x4c
)

// RelayCodec is R6's relay endpoint codec: the 24-byte player record, the
// 84-byte game data and lobby member event 50.
type RelayCodec struct{}

var (
	_ relay.Codec       = RelayCodec{}
	_ relay.NATViewer   = RelayCodec{}
	_ relay.OwnerViewer = RelayCodec{}
)

// OwnerSeesRealAddress gives the host its own room at its real address: the host's match server
// (0x0020fe40) sends NAT ENABLE only to members whose address differs from its game data's
// (+0x1f0, compared at 0x00210130), and every relayed member is at the relay address. A retail
// host whose game data named the relay never opened a guest's path. See
// docs/games/r6/network.md#connectivity.
func (RelayCodec) OwnerSeesRealAddress() bool { return true }

// NATView reports the player's own address with its lease port. A retail guest whose NAT reply
// named the relay address connected to relay:3658 instead of the host's relay port, as XIII does
// when the host's address equals its own NAT address. See docs/games/r6/network.md#connectivity.
func (RelayCodec) NATView() relay.NATView { return relay.NATOwnAddress }

// readEndpoint reads the NAT word as the client stores it (octets in order)
// and a little-endian port.
func readEndpoint(b []byte) netip.AddrPort {
	return netip.AddrPortFrom(netip.AddrFrom4([4]byte(b[:4])), binary.LittleEndian.Uint16(b[4:6]))
}

func putEndpoint(b []byte, endpoint netip.AddrPort) {
	octets := endpoint.Addr().As4()
	copy(b, octets[:])
	binary.LittleEndian.PutUint16(b[4:], endpoint.Port())
}

// PlayerEndpoint decodes the record's endpoint. R6 has no NAT flag, so any
// address with a nonzero port counts as the NAT-reported endpoint.
func (RelayCodec) PlayerEndpoint(info []byte) (relay.Endpoint, error) {
	if len(info) != playerInfoBytes {
		return relay.Endpoint{}, errors.New("invalid R6 player data")
	}
	endpoint := readEndpoint(info)
	return relay.Endpoint{NAT: !endpoint.Addr().IsUnspecified() && endpoint.Port() != 0,
		Address: endpoint.Addr(), Port: int(endpoint.Port())}, nil
}

// WithPlayerEndpoint stores the endpoint in a copy; the other 18 bytes are kept.
func (RelayCodec) WithPlayerEndpoint(info []byte, endpoint netip.AddrPort) ([]byte, error) {
	if len(info) != playerInfoBytes || !endpoint.Addr().Is4() {
		return nil, errors.New("invalid R6 player data")
	}
	out := append([]byte(nil), info...)
	putEndpoint(out, endpoint)
	return out, nil
}

// RelayRoom stores the owner's relay endpoint at +0x4c (IPv4) and +0x50
// (port) of a copy of the game data, where the host embeds its NAT endpoint.
func (RelayCodec) RelayRoom(room *lobby.Room, host netip.AddrPort) error {
	if len(room.Info) != gameDataBytes || !host.Addr().Is4() {
		return errors.New("invalid R6 game data")
	}
	out := append([]byte(nil), room.Info...)
	putEndpoint(out[gameDataEndpoint:], host)
	room.Info = out
	return nil
}

// MemberEvent reads lobby event 50: name, flag, group, address, local
// address, player data, u16. R6 has no host channel.
func (RelayCodec) MemberEvent(channel relay.Channel, event []gs.Value) (string, []byte, bool) {
	if channel != relay.LobbyChannel || len(event) != 2 || !event[0].Is("50") || !event[1].IsList() ||
		len(event[1].Items) != 7 || !event[1].Items[5].IsBinary() {
		return "", nil, false
	}
	return event[1].Items[0].Text, event[1].Items[5].Bytes, true
}

// ViewMemberEvent copies event 50: other members appear at the relay in both
// addresses and their player data; a member's own data keeps its real address.
func (c RelayCodec) ViewMemberEvent(_ relay.Channel, event []gs.Value, view relay.View) []gs.Value {
	fields := append([]gs.Value(nil), event[1].Items...)
	endpoint := view.Relay
	if view.Self {
		endpoint = netip.AddrPortFrom(view.Real, view.Relay.Port())
	} else {
		address := view.Relay.Addr().String()
		fields[3], fields[4] = gs.S(address), gs.S(address)
	}
	if endpoint.Port() != 0 {
		if info, err := c.WithPlayerEndpoint(fields[5].Bytes, endpoint); err == nil {
			fields[5] = gs.B(info)
		}
	}
	return []gs.Value{event[0], gs.L(fields...)}
}

// Adaptive is R6's adaptive relay signal: operation 34, accepted as a room notice; without it a
// host is relayed after 90 s. See docs/games/r6/network.md#adaptive-route.
var Adaptive = relay.Adaptive{ConnectTimeout: 90 * time.Second, Success: relay.GameConnectedReport}
