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

// Adaptive counts a guest still in the room after 30 s as connected: 187 sends no game-connected
// report and failed joins left after ~15 s. See docs/games/rod/network.md#forced-udp-relay.
var Adaptive = relay.Adaptive{ConnectTimeout: 30 * time.Second, Success: relay.StayedInRoom}
