package xiii

import (
	"encoding/binary"
	"errors"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/relay"
)

// RelayCodec is XIII's endpoint codec for the relay
// (docs/games/xiii/network-protocol.md#connectivity): the guest's four-byte
// port, the registration's host description and host-channel events 50 and
// 66. GAME_STARTED and the group record read the room's relayed addresses
// and game port through the lobby's Room helpers.
type RelayCodec struct{}

var _ relay.Codec = RelayCodec{}

// PlayerEndpoint reads a guest's NAT-reported game port, a native u32 with
// no address. The owner's empty self-join data names no endpoint.
func (RelayCodec) PlayerEndpoint(info []byte) (relay.Endpoint, error) {
	if len(info) == 0 {
		return relay.Endpoint{}, relay.ErrNoEndpoint
	}
	port, err := PlayerPort(info)
	if err != nil {
		return relay.Endpoint{}, err
	}
	return relay.Endpoint{NAT: true, Port: port}, nil
}

// WithPlayerEndpoint returns the endpoint's port as player data; XIII's
// player data carries no address.
func (RelayCodec) WithPlayerEndpoint(info []byte, endpoint netip.AddrPort) ([]byte, error) {
	if _, err := PlayerPort(info); err != nil {
		return nil, err
	}
	if endpoint.Port() == 0 {
		return nil, errors.New("invalid XIII player-info port")
	}
	return binary.LittleEndian.AppendUint32(nil, uint32(endpoint.Port())), nil
}

// RelayRoom stores the relay port in the registration description's
// ":port" suffix (HostDescription), which the room-list callback 0x00381a80
// keeps as the server record's port. Other descriptions are left alone.
func (RelayCodec) RelayRoom(room *lobby.Room, host netip.AddrPort) error {
	room.Info = descriptionWithPort(room.Info, int(host.Port()))
	return nil
}

// descriptionWithPort returns a copy of registration info whose single
// ":port" suffix (before any trailing NULs) names port; info without one is
// returned unchanged.
func descriptionWithPort(info []byte, port int) []byte {
	text := strings.TrimRight(string(info), "\x00")
	body, old, ok := strings.Cut(text, ":")
	if !ok || strings.Contains(old, ":") || !game.IsDecimal(old) || len(old) > 5 {
		return info
	}
	if n, err := strconv.Atoi(old); err != nil || n < 1 || n > 65535 {
		return info
	}
	return []byte(body + ":" + strconv.Itoa(port) + string(info[len(text):]))
}

// MemberEvent reads host-channel event 50 (new guest: name, ..., address at
// index 3, alternate address at 4) and 66 (name, player data).
func (RelayCodec) MemberEvent(channel relay.Channel, event []gs.Value) (string, []byte, bool) {
	if channel != relay.HostChannel || len(event) != 2 || !event[1].IsList() {
		return "", nil, false
	}
	items := event[1].Items
	switch {
	case event[0].Is("50") && len(items) == 7 && items[0].IsString() && items[3].IsString() && items[4].IsString():
		return items[0].Text, nil, true
	case event[0].Is("66") && len(items) == 2 && items[0].IsString() && items[1].IsBinary():
		return items[0].Text, items[1].Bytes, true
	}
	return "", nil, false
}

// ViewMemberEvent copies event 50 with the relay address in both address
// fields, so whichever one 0x00383400 uses is the relay (the host's own NAT
// address is the relay's too), and event 66 with the guest's relay port,
// where 0x00383b00 sends its NAT\0 peer-opening packets.
func (c RelayCodec) ViewMemberEvent(_ relay.Channel, event []gs.Value, view relay.View) []gs.Value {
	if view.Self || !view.Relay.Addr().Is4() {
		return event
	}
	fields := append([]gs.Value(nil), event[1].Items...)
	switch {
	case event[0].Is("50"):
		address := gs.S(view.Relay.Addr().String())
		fields[3], fields[4] = address, address
	case event[0].Is("66"):
		info, err := c.WithPlayerEndpoint(fields[1].Bytes, view.Relay)
		if err != nil {
			return event
		}
		fields[1] = gs.B(info)
	}
	return []gs.Value{event[0], gs.L(fields...)}
}

// Adaptive is XIII's adaptive relay signal. XIII sends no game-connected
// report; a guest whose connection fails shows "connection failed" and
// leaves its room (operation 8), so a guest still in the room after 60 s
// counts as connected (pending a retail trace of the failure timing).
var Adaptive = relay.Adaptive{ConnectTimeout: 60 * time.Second, Success: relay.StayedInRoom}
