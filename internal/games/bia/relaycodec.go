package bia

import (
	"encoding/binary"
	"errors"
	"net/netip"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/relay"
)

// PlayerInfoBytes is the operation-42 player record (0x00528cb0, player
// record +0x68c): IPv4 address, port and four more bytes.
const PlayerInfoBytes = 12

// sessionEndpoint is the offset of the host's NAT address and port in the
// session info (entry +0x28/+0x2c).
const sessionEndpoint = 4

// RelayCodec is the endpoint codec Brothers in Arms and Earned in Blood give
// the relay; see docs/games/bia/network.md#connectivity.
type RelayCodec struct{}

var (
	_ relay.Codec     = RelayCodec{}
	_ relay.NATViewer = RelayCodec{}
)

// NATView reports the client's own address with its lease port: 0x0052b2c0
// swaps a member address equal to the player's own NAT result (+0x68c) for
// the member's LAN address on port 7777, and every relayed member appears at
// the relay address.
func (RelayCodec) NATView() relay.NATView { return relay.NATOwnAddress }

// endpointAt reads a host-order IPv4 word (stored little-endian) and the
// little-endian u16 port after it.
func endpointAt(b []byte, offset int) netip.AddrPort {
	address := netip.AddrFrom4([4]byte{b[offset+3], b[offset+2], b[offset+1], b[offset]})
	return netip.AddrPortFrom(address, binary.LittleEndian.Uint16(b[offset+4:]))
}

// putEndpoint stores endpoint as endpointAt reads it; the two bytes after
// the port keep the client's value.
func putEndpoint(b []byte, offset int, endpoint netip.AddrPort) {
	octets := endpoint.Addr().As4()
	b[offset], b[offset+1], b[offset+2], b[offset+3] = octets[3], octets[2], octets[1], octets[0]
	binary.LittleEndian.PutUint16(b[offset+4:], endpoint.Port())
}

var errPlayerInfo = errors.New("invalid BiA player data")

// PlayerEndpoint decodes the NAT address and port at +0. The record has no
// NAT flag: an endpoint with an address and a port counts as negotiated.
func (RelayCodec) PlayerEndpoint(info []byte) (relay.Endpoint, error) {
	if len(info) != PlayerInfoBytes {
		return relay.Endpoint{}, errPlayerInfo
	}
	endpoint := endpointAt(info, 0)
	return relay.Endpoint{NAT: !endpoint.Addr().IsUnspecified() && endpoint.Port() != 0, Address: endpoint.Addr(),
		Port: int(endpoint.Port())}, nil
}

// WithPlayerEndpoint returns a copy of the record naming endpoint.
func (RelayCodec) WithPlayerEndpoint(info []byte, endpoint netip.AddrPort) ([]byte, error) {
	if len(info) != PlayerInfoBytes || !endpoint.Addr().Is4() {
		return nil, errPlayerInfo
	}
	out := append([]byte(nil), info...)
	putEndpoint(out, 0, endpoint)
	return out, nil
}

// RelayRoom stores host in a copy of session info bytes 4-11, which guests
// dial (GetCurrentRoomIPAddress 0x00526450, GetCurrentRoomPort 0x005264f0).
func (RelayCodec) RelayRoom(room *lobby.Room, host netip.AddrPort) error {
	if len(room.Info) != SessionInfoBytes || !host.Addr().Is4() {
		return errors.New("invalid BiA session info")
	}
	out := append([]byte(nil), room.Info...)
	putEndpoint(out, sessionEndpoint, host)
	room.Info = out
	return nil
}

// MemberEvent reads lobby event 50 (reader 0x00502aa0): name, flag, group,
// address, local address, player data and a u16.
func (RelayCodec) MemberEvent(channel relay.Channel, event []gs.Value) (string, []byte, bool) {
	if channel != relay.LobbyChannel || len(event) != 2 || !event[0].Is("50") || !event[1].IsList() ||
		len(event[1].Items) != 7 || !event[1].Items[0].IsString() || !event[1].Items[5].IsBinary() {
		return "", nil, false
	}
	return event[1].Items[0].Text, event[1].Items[5].Bytes, true
}

// ViewMemberEvent: the member's own view keeps its real address with its
// relay port (0x0052b2c0's own-address rule); others appear at the relay,
// in both addresses and in the record PERMIT PING is sent to.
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
		} else if view.Self {
			return event
		}
	}
	return []gs.Value{event[0], gs.L(fields...)}
}

// Adaptive is the adaptive relay signal of Brothers in Arms and Earned in
// Blood: operation 34 from a guest in a working match (EiB retail run 4); a
// guest that cannot connect leaves after 60 s (retail run 6), so 90 s leaves
// room for a slow load before the report.
var Adaptive = relay.Adaptive{ConnectTimeout: 90 * time.Second, Success: relay.GameConnectedReport}
