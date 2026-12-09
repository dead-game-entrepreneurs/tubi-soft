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

// RelayCodec is XIII's relay endpoint codec: guest four-byte port, registration description and
// host-channel events 50 and 66. See docs/games/xiii/network-protocol.md#connectivity.
type RelayCodec struct{}

var (
	_ relay.Codec     = RelayCodec{}
	_ relay.NATViewer = RelayCodec{}
)

// NATView reports the player's own address with its lease port. 0x00382670 dials
// <alternate address>:<its own configured port, 7777> when GAME_STARTED's host address equals the
// guest's NAT address (only 0x00383c60 stores it, at +0x37c), so a relay address would send every
// relayed guest to the relay's port 7777. See docs/games/xiii/network-protocol.md#connectivity.
func (RelayCodec) NATView() relay.NATView { return relay.NATOwnAddress }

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

// RelayRoom stores the relay port in the description's ":port" suffix (read by 0x00381a80);
// other descriptions are left alone. See docs/games/xiii/network-protocol.md#connectivity.
func (RelayCodec) RelayRoom(room *lobby.Room, host netip.AddrPort) error {
	room.Info = descriptionWithPort(room.Info, int(host.Port()))
	return nil
}

// descriptionWithPort returns a copy of info whose single ":port" suffix (before trailing NULs)
// names port; info without one is returned unchanged.
func descriptionWithPort(info []byte, port int) []byte {
	// The game reads a C string; bytes after its NUL (a fixed-size buffer) are kept as they are.
	text := string(info)
	if i := strings.IndexByte(text, 0); i >= 0 {
		text = text[:i]
	}
	body, old, ok := strings.Cut(text, ":")
	if !ok || strings.Contains(old, ":") || !game.IsDecimal(old) {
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

// ViewMemberEvent puts the relay address in both event-50 address fields (0x00383400) and the
// guest relay port in event 66 (0x00383b00). See docs/games/xiii/network-protocol.md#connectivity.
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

// Adaptive counts a guest still in the room after 60 s as connected (failed guests leave first).
// See docs/games/xiii/network-protocol.md#connectivity.
var Adaptive = relay.Adaptive{ConnectTimeout: 60 * time.Second, Success: relay.StayedInRoom}
