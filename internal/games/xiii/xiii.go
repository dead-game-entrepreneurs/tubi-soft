// Package xiii is the XIII USA (SLUS-20677) adapter: launcher registration,
// the host's reliable UDP channel and relayed peer gameplay.
package xiii

import (
	"encoding/binary"
	"errors"
	"net/netip"
	"strconv"
	"strings"

	"github.com/dead-game-entrepreneurs/tubi-soft/internal/game"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/service/friends"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/service/hostchannel"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/title"
)

var Info = game.Info{
	Slug: "xiii", Name: "XIII", Platform: "PS2", Product: "XIIIPS2US", DisplayName: "XIII", GameVersion: "1.0",
	SDKVersion: "XIIIPS21.0", DefaultPorts: [3]int{30000, 30001, 30002},
	RelayPool: [2]int{32000, 32099},
}

// Definition composes XIII: launcher-registered lobby rooms, the host's reliable UDP channel and
// the default friends login. See docs/games/xiii/network-protocol.md#launcher-and-registration.
func Definition() title.Definition {
	return title.Definition{Info: Info, Build: func(env title.Env) (title.Services, error) {
		return title.Services{
			// The shared router answered friends login and the empty ignore
			// list for every title.
			Friends:     &friends.Options{},
			Lobby:       &lobby.Options{Codec: NewLobbyCodec(env.Info), Rooms: true},
			HostChannel: HostCodec{},
			// XIII's NAT lookup is [id, product, sdk, version] (docs/games/xiii/network-protocol.md#connectivity).
			NATAnonymous: true,
			// Adaptive: a guest still in the room after the timeout counts
			// as connected (docs/games/xiii/network-protocol.md#connectivity).
			Connectivity: title.Connectivity{Relay: RelayCodec{}, Adaptive: &Adaptive},
		}, nil
	}}
}

// LobbyCodec is XIII's lobby codec: the parent lobby, launcher groups and
// registration, group flags and GAME_STARTED.
type LobbyCodec struct {
	lobby.Base
	Info game.Info
}

func NewLobbyCodec(info game.Info) *LobbyCodec {
	c := &LobbyCodec{Base: lobby.Base{Slug: info.Slug}, Info: info}
	c.Bind(c)
	return c
}

// PlayerPort reads the native u32 port XIII sends as its player-info blob.
func PlayerPort(info []byte) (int, error) {
	if len(info) != 4 {
		return 0, errors.New("XIII player info requires one four-byte port")
	}
	port := binary.LittleEndian.Uint32(info)
	if port < 1 || port > 65535 {
		return 0, errors.New("invalid XIII player-info port")
	}
	return int(port), nil
}

func (c *LobbyCodec) ParentLobby(int) ([]gs.Value, error) {
	return []gs.Value{gs.S("0"), gs.S(c.Info.DisplayName), gs.S("1"), gs.S("1"), gs.S("0"), gs.S("0"), gs.S("1"),
		gs.S(""), gs.S(""), gs.S(""), gs.B(nil), gs.S("0"), gs.S("8"), gs.S("0")}, nil
}

func (c *LobbyCodec) LauncherGroups() ([]gs.Value, error) {
	return []gs.Value{gs.L(game.Strs("1", "1", c.Info.DisplayName, "0", "8")...)}, nil
}

func (c *LobbyCodec) Registration(fields []gs.Value, peerIP string) (lobby.RoomSpec, error) {
	if len(fields) != 3 || !fields[0].Is("12") || !fields[1].Is("1") || !fields[2].IsList() || len(fields[2].Items) != 16 {
		return lobby.RoomSpec{}, errors.New("unsupported registration structure")
	}
	v := fields[2].Items
	for i, value := range v {
		binary := i == 7 || i == 8 || i == 15
		if binary != value.IsBinary() || (!binary && !value.IsString()) {
			return lobby.RoomSpec{}, errors.New("unsupported registration field types")
		}
	}
	if v[1].Text != "1" || v[3].Text != c.Info.Product {
		return lobby.RoomSpec{}, errors.New("unsupported registration parent or product")
	}
	if v[9].Text != "" {
		return lobby.RoomSpec{}, errors.New("password-protected room registration is not implemented")
	}
	for _, i := range []int{4, 5, 6, 12, 14} {
		if !game.IsDecimal(v[i].Text) {
			return lobby.RoomSpec{}, errors.New("invalid registration numeric field")
		}
	}
	if _, err := game.Unsigned(v[12], 32); err != nil {
		return lobby.RoomSpec{}, errors.New("invalid registration flags")
	}
	port, err := strconv.Atoi(v[14].Text)
	if err != nil || port < 1 || port > 65535 {
		return lobby.RoomSpec{}, errors.New("invalid registration game port")
	}
	for _, i := range []int{7, 8, 15} {
		if len(v[i].Bytes) > 16384 {
			return lobby.RoomSpec{}, errors.New("registration data exceeds local limit")
		}
	}
	return lobby.RoomSpec{
		Name: v[2].Text, Product: v[3].Text, GroupType: v[4].Text, ParentID: v[1].Text, Flags: v[12].Text,
		MaxPlayers: v[5].Text, MaxSpectators: v[6].Text, Info: v[7].Bytes, AdditionalInfo: v[15].Bytes,
		GamePort: strconv.Itoa(port), GameVersion: v[10].Text, SDKVersion: v[11].Text,
		LocalIP: UsableIPv4(v[13].Text, peerIP),
	}, nil
}

// UsableIPv4 returns a supplied dotted-quad address unless it is unusable for
// peers (unspecified, multicast, loopback or broadcast), else fallback.
func UsableIPv4(text, fallback string) string {
	addr, err := netip.ParseAddr(text)
	if err != nil || !addr.Is4() || strings.Contains(text, ":") {
		return fallback
	}
	if addr.IsUnspecified() || addr.IsMulticast() || addr.IsLoopback() || addr == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
		return fallback
	}
	return addr.String()
}

// GroupFlags sets bit 0x08, which XIII's child-group callback requires.
func (c *LobbyCodec) GroupFlags(flags string) (string, error) {
	n, err := game.Unsigned(gs.S(flags), 32)
	if err != nil {
		return "", err
	}
	return strconv.FormatUint(n|0x08, 10), nil
}

func (c *LobbyCodec) GameStartedFields(room *lobby.Room) ([]gs.Value, error) {
	// 0x00382670 dials the second address when the first is its own; relayed rooms name the relay.
	// See docs/games/xiii/network-protocol.md#owner-departure-and-the-two-join-addresses.
	return []gs.Value{gs.S("56"), gs.L(gs.S(room.IDString()), gs.B(nil), gs.S(room.GamePort), gs.S(room.HostAddress()),
		gs.S(room.HostLocalAddress()))}, nil
}

// HostCodec is XIII's host-channel codec.
type HostCodec struct{}

var (
	_ lobby.Codec       = (*LobbyCodec)(nil)
	_ hostchannel.Codec = HostCodec{}
)

func (HostCodec) PlayerPort(info []byte) (int, error) { return PlayerPort(info) }

func (HostCodec) MemberEvents(room *lobby.Room, username, ip string, info []byte, isNew bool) ([][]gs.Value, error) {
	var events [][]gs.Value
	if isNew {
		// 0x01d66be0 reads indices 0,1,3,4,5,6; index 2 is unused.
		events = append(events, []gs.Value{gs.S("50"), gs.L(gs.S(username), gs.S("0"), gs.S(room.IDString()), gs.S(ip), gs.S(""), gs.B(nil), gs.S("0"))})
	}
	// 0x00383b00 consumes the native port and opens a NAT peer connection.
	events = append(events, []gs.Value{gs.S("66"), gs.L(gs.S(username), gs.B(info))})
	return events, nil
}

func (HostCodec) MemberLeft(username string) ([]gs.Value, error) {
	return []gs.Value{gs.S("51"), gs.L(gs.S(username))}, nil
}

func (HostCodec) HostOperation(room *lobby.Room, fields []gs.Value) ([]gs.Value, error) {
	if !room.Active || len(fields) != 2 || !fields[0].IsString() || !fields[1].IsList() {
		return nil, nil
	}
	subtype, values := fields[0].Text, fields[1].Items
	if len(values) == 0 || !values[0].Is(room.IDString()) {
		return nil, nil
	}
	switch {
	case subtype == "17" && len(values) == 2 && values[1].IsString():
		if !game.IsDecimal(values[1].Text) {
			return nil, nil
		}
	case subtype == "45" && len(values) == 1:
	case subtype == "31" && len(values) == 3 && values[1].Is("1024") && values[2].IsBinary() && len(values[2].Bytes) <= 16384:
		room.AdditionalInfo = values[2].Bytes
	default:
		return nil, nil
	}
	return []gs.Value{gs.S(subtype), gs.L(gs.S(room.IDString()))}, nil
}

// GameDescription is XIII's menu-level, question-mark-separated description.
type GameDescription struct{ GameTypeIndex, MapIndex, FragLimit, TimeLimit, PrivateFlag string }

func ParseGameDescription(value string) (GameDescription, error) {
	f := strings.Split(value, "?")
	if len(f) != 5 {
		return GameDescription{}, errors.New("XIII game descriptions require five fields")
	}
	return GameDescription{f[0], f[1], f[2], f[3], f[4]}, nil
}

func (d GameDescription) Encode() (string, error) {
	fields := []string{d.GameTypeIndex, d.MapIndex, d.FragLimit, d.TimeLimit, d.PrivateFlag}
	for _, f := range fields {
		if strings.Contains(f, "?") {
			return "", errors.New("XIII game description fields cannot contain '?'")
		}
	}
	return strings.Join(fields, "?"), nil
}

func (d GameDescription) Private() bool { return d.PrivateFlag == "Y" }

// HostDescription is candidate XIII registration info from both client paths.
type HostDescription struct {
	Description         GameDescription
	RequestedMaxPlayers int
	Port                int
}

func ParseHostDescription(value string) (HostDescription, error) {
	body, portText, ok := strings.Cut(value, ":")
	if !ok || strings.Contains(portText, ":") {
		return HostDescription{}, errors.New("XIII host description requires one port separator")
	}
	cut := strings.LastIndex(body, "?")
	if cut < 0 || !game.IsDecimal(body[cut+1:]) {
		return HostDescription{}, errors.New("invalid XIII player limit")
	}
	if !game.IsDecimal(portText) {
		return HostDescription{}, errors.New("invalid XIII game port")
	}
	maximum, err1 := strconv.Atoi(body[cut+1:])
	port, err2 := strconv.Atoi(portText)
	if err1 != nil || err2 != nil || maximum < 1 || port < 1 || port > 65535 {
		return HostDescription{}, errors.New("invalid XIII player limit or port")
	}
	description, err := ParseGameDescription(body[:cut])
	if err != nil {
		return HostDescription{}, err
	}
	return HostDescription{description, maximum, port}, nil
}

func (h HostDescription) Encode() (string, error) {
	if h.RequestedMaxPlayers < 1 || h.Port < 1 || h.Port > 65535 {
		return "", errors.New("invalid XIII player limit or port")
	}
	description, err := h.Description.Encode()
	if err != nil {
		return "", err
	}
	if strings.Contains(description, ":") {
		return "", errors.New("XIII host description fields cannot contain ':'")
	}
	return description + "?" + strconv.Itoa(h.RequestedMaxPlayers) + ":" + strconv.Itoa(h.Port), nil
}

// RoomStats reads the room's game description (docs/games/xiii/network-protocol.md#stats). The
// game-type and map label tables are not established, so their indices stay raw.
func (c *LobbyCodec) RoomStats(room *lobby.Room) lobby.RoomStats {
	text := strings.TrimRight(string(room.Info), "\x00")
	d, err := ParseGameDescription(text)
	if host, hostErr := ParseHostDescription(text); hostErr == nil {
		d, err = host.Description, nil
	}
	if err != nil {
		return lobby.RoomStats{}
	}
	out := lobby.RoomStats{Attributes: map[string]any{"private": d.Private()}}
	if game.IsDecimal(d.GameTypeIndex) {
		out.GameType = "game type " + d.GameTypeIndex
	}
	if game.IsDecimal(d.MapIndex) {
		out.Map = "map " + d.MapIndex
	}
	for key, value := range map[string]string{"frag_limit": d.FragLimit, "time_limit": d.TimeLimit} {
		if n, err := strconv.Atoi(value); err == nil && game.IsDecimal(value) {
			out.Attributes[key] = n
		}
	}
	return out
}
