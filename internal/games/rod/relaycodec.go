package rod

import (
	"encoding/binary"
	"errors"
	"net/netip"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/relay"
)

// RelayEnvPrefix names 187's forced-relay settings for relay.LoadConfig
// (TUBISOFT_ROD_RELAY_MODE, _BIND_IP, _ADVERTISE_IP, _FIRST_PORT, _LAST_PORT).
const RelayEnvPrefix = "TUBISOFT_ROD_RELAY"

// RelayCodec is 187's endpoint codec for the forced peer relay
// (internal/service/relay): the 12-byte player data, the 36-byte session
// settings and lobby member event 50.
type RelayCodec struct{}

var _ relay.Codec = RelayCodec{}

// PlayerEndpoint decodes the player data's NAT flag, host-order IPv4 word
// at +4 and port at +8 (DecodePlayerInfo).
func (RelayCodec) PlayerEndpoint(info []byte) (relay.Endpoint, error) {
	parsed, err := DecodePlayerInfo(info)
	if err != nil {
		return relay.Endpoint{}, err
	}
	return relay.Endpoint{NAT: parsed.NAT, Address: parsed.Address, Port: parsed.Port}, nil
}

// WithPlayerAddress stores the host-order IPv4 word at +4 in a copy.
func (RelayCodec) WithPlayerAddress(info []byte, address netip.Addr) []byte {
	out := append([]byte(nil), info...)
	putAddress(out, address)
	return out
}

// WithRoomPort stores the owner's NAT port at +0x20 of a copy of the session
// settings (CreateRoom 0x0041e580; see SessionPort).
func (RelayCodec) WithRoomPort(info []byte, port int) ([]byte, error) {
	if len(info) < 34 {
		return nil, errors.New("invalid 187 session info")
	}
	out := append([]byte(nil), info...)
	binary.LittleEndian.PutUint16(out[32:], uint16(port))
	return out, nil
}

// MemberEvent reads lobby event 50 (LobbyMemberEvent): name, ..., address,
// local address, player data.
func (RelayCodec) MemberEvent(event []gs.Value) (string, []byte, bool) {
	if len(event) != 2 || !event[0].Is("50") || !event[1].IsList() || len(event[1].Items) < 6 {
		return "", nil, false
	}
	return event[1].Items[0].Text, event[1].Items[5].Bytes, true
}

// SelfMemberEvent replaces the player data in a copy of event 50.
func (RelayCodec) SelfMemberEvent(event []gs.Value, info []byte) []gs.Value {
	fields := append([]gs.Value(nil), event[1].Items...)
	fields[5] = gs.B(info)
	return []gs.Value{event[0], gs.L(fields...)}
}

// RelayedMemberEvent replaces both addresses in a copy of event 50, matching
// UDP sources and the native member-to-address callback 0x0041f270.
func (RelayCodec) RelayedMemberEvent(event []gs.Value, address string) []gs.Value {
	fields := append([]gs.Value(nil), event[1].Items...)
	fields[3], fields[4] = gs.S(address), gs.S(address)
	return []gs.Value{event[0], gs.L(fields...)}
}
