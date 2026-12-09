package rod

import (
	"encoding/binary"
	"errors"
	"net/netip"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/relay"
)

// RelayCodec is 187's peer relay endpoint codec: 12-byte player data, 36-byte session settings
// and lobby member event 50; no host channel. See docs/games/rod/network.md#forced-udp-relay.
type RelayCodec struct{}

var (
	_ relay.Codec          = RelayCodec{}
	_ relay.PacketRewriter = RelayCodec{}
)

// PlayerEndpoint decodes the player data's NAT flag, host-order IPv4 word
// at +4 and port at +8 (DecodePlayerInfo).
func (RelayCodec) PlayerEndpoint(info []byte) (relay.Endpoint, error) {
	parsed, err := DecodePlayerInfo(info)
	if err != nil {
		return relay.Endpoint{}, err
	}
	return relay.Endpoint{NAT: parsed.NAT, Address: parsed.Address, Port: parsed.Port}, nil
}

// WithPlayerEndpoint stores the host-order IPv4 word at +4 and the port at
// +8 in a copy.
func (RelayCodec) WithPlayerEndpoint(info []byte, endpoint netip.AddrPort) ([]byte, error) {
	if len(info) != PlayerInfoBytes || !endpoint.Addr().Is4() {
		return nil, errors.New("invalid 187 player info")
	}
	out := append([]byte(nil), info...)
	putAddress(out, endpoint.Addr())
	binary.LittleEndian.PutUint16(out[8:], endpoint.Port())
	return out, nil
}

// RelayRoom stores the owner's relay port at +0x20 of a copy of the session settings (see
// SessionPort); the group record's addresses and game port are the relay's.
func (RelayCodec) RelayRoom(room *lobby.Room, host netip.AddrPort) error {
	if len(room.Info) < 34 {
		return errors.New("invalid 187 session info")
	}
	out := append([]byte(nil), room.Info...)
	binary.LittleEndian.PutUint16(out[32:], host.Port())
	room.Info = out
	return nil
}

// MemberEvent reads lobby event 50 (LobbyMemberEvent): name, ..., address,
// local address, player data.
func (RelayCodec) MemberEvent(channel relay.Channel, event []gs.Value) (string, []byte, bool) {
	if channel != relay.LobbyChannel || len(event) != 2 || !event[0].Is("50") || !event[1].IsList() ||
		len(event[1].Items) < 6 {
		return "", nil, false
	}
	return event[1].Items[0].Text, event[1].Items[5].Bytes, true
}

// ViewMemberEvent copies event 50: the self view keeps its real address with its relay port,
// others get the relay address and endpoint. See docs/games/rod/network.md#forced-udp-relay.
func (c RelayCodec) ViewMemberEvent(_ relay.Channel, event []gs.Value, view relay.View) []gs.Value {
	fields := append([]gs.Value(nil), event[1].Items...)
	endpoint := view.Relay
	if view.Self {
		endpoint = netip.AddrPortFrom(view.Real, view.Relay.Port())
	} else {
		address := view.Relay.Addr().String()
		fields[3], fields[4] = gs.S(address), gs.S(address)
		if view.Owner && view.Relay.Port() != 0 {
			// Only the host introduces players (0x00463560 reads the local address via 0x0041f270):
			// a marker naming the member's relay port lets RewritePacket address it.
			fields[4] = gs.S(Marker(view.Relay.Port()).String())
		}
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

// Marker is the local address other players see for the member whose relay port is port:
// 198.18.<port high>.<port low>, in the benchmarking range 198.18.0.0/15 that no host uses.
func Marker(port uint16) netip.Addr {
	return netip.AddrFrom4([4]byte{198, 18, byte(port >> 8), byte(port)})
}

// PacketKey is the XOR key of 187's peer datagrams (the 22-byte string and its NUL at 0x00524510),
// applied from the first byte after the 12-byte GARANTEE header.
var PacketKey = []byte{0xbb, 0x7a, 0x3e, 0x6b, 0x20, 0x65, 0x73, 0xdd, 0xef, 0x23, 0x54, 0x22, 0xaa, 0x72, 0xbf, 0x22,
	0x12, 0x20, 0x22, 0x5a, 0x05, 0x5a, 0x00}

// Introduction layout: a reliable datagram ("GARANTEE", u32 sequence) whose body is one message,
// [flag][u32][u32][type 0x87][target][u16 12][introduced player u32][address][port u32].
const (
	introHeader = 12
	introBody   = 25
	introType   = 0x87
)

// RewritePacket rewrites the host's 0x87 introduction (0x00463560). With one relay address every
// pair of guests has equal NAT words, so the host tells one to reach the other at its local address
// on 3658; that address is the other's Marker, which becomes the relay address and its relay port.
// An introduction naming a member's relay port at another address (the host's real address, in the
// private-address branch) gets the relay address. Anything else is forwarded unchanged.
// See docs/games/rod/network.md#forced-udp-relay.
func (RelayCodec) RewritePacket(packet []byte, relayAddr netip.Addr, member func(port int) bool) []byte {
	if len(packet) != introHeader+introBody || string(packet[:8]) != "GARANTEE" || !relayAddr.Is4() {
		return nil
	}
	body := make([]byte, introBody)
	for i := range body {
		body[i] = packet[introHeader+i] ^ PacketKey[i%len(PacketKey)]
	}
	if body[9] != introType || binary.LittleEndian.Uint16(body[11:]) != 12 {
		return nil
	}
	address, portField := body[17:21], body[21:25]
	relayIP := relayAddr.As4()
	hostOrder := [4]byte{relayIP[3], relayIP[2], relayIP[1], relayIP[0]}
	port := binary.LittleEndian.Uint32(portField)
	var target int
	var write [4]byte
	switch {
	case address[0] == 198 && address[1] == 18:
		target, write = int(address[2])<<8|int(address[3]), relayIP
	case address[3] == 198 && address[2] == 18:
		target, write = int(address[1])<<8|int(address[0]), hostOrder
	case port <= 0xffff && [4]byte(address) != relayIP && [4]byte(address) != hostOrder:
		target, write = int(port), hostOrder
	default:
		return nil
	}
	if !member(target) {
		return nil
	}
	copy(address, write[:])
	binary.LittleEndian.PutUint32(portField, uint32(target))
	out := append([]byte(nil), packet...)
	for i := range body {
		out[introHeader+i] = body[i] ^ PacketKey[i%len(PacketKey)]
	}
	return out
}

// Adaptive counts a guest still in the room after 30 s as connected: 187 sends no game-connected
// report and failed joins left after ~15 s. See docs/games/rod/network.md#forced-udp-relay.
var Adaptive = relay.Adaptive{ConnectTimeout: 30 * time.Second, Success: relay.StayedInRoom}
