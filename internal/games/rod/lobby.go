package rod

import (
	"encoding/binary"
	"errors"
	"net/netip"
	"strconv"

	"github.com/dead-game-entrepreneurs/tubi-soft/internal/game"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/service/lobby"
)

// LobbyCodec is 187's lobby codec: parent folder, 11-field room creation, 36-byte session
// settings, 12-byte player data and member events 50/51/66. See docs/games/rod/network.md.
type LobbyCodec struct {
	lobby.Base
	info game.Info
}

var _ lobby.Codec = (*LobbyCodec)(nil)

// NewLobbyCodec returns the codec for info (the title's identity after
// configuration overrides).
func NewLobbyCodec(info game.Info) *LobbyCodec {
	// Player data addresses are host-order words, as the NAT service
	// reports them; parent joins already seed all members (GroupRefresh).
	c := &LobbyCodec{Base: lobby.Base{Slug: info.Slug, BigEndianAddresses: true, NoRefreshMemberResend: true}, info: info}
	c.Bind(c)
	return c
}

// DiscoveryLogin: 0x00370450 sends operation 21 with exactly the product.
func (c *LobbyCodec) DiscoveryLogin(fields []gs.Value) error {
	if !game.StringsEqual(fields, c.info.Product) {
		return errors.New("unsupported 187 discovery product")
	}
	return nil
}

// RoomCatalog: 0x00368400 sends 109 on the router connection, with no
// completion reader in 0x00367ca0. Groups arrive through operation 53.
func (c *LobbyCodec) RoomCatalog(fields []gs.Value) error {
	if !game.StringsEqual(fields, c.info.Product) {
		return errors.New("unsupported 187 room catalog product")
	}
	return nil
}

// ParentLobby: 0x0036fd90 reads the 14-field folder; 0x0037d000 dispatches
// operation 53 with flag 0x100 to the folder-added callback.
func (c *LobbyCodec) ParentLobby(players int) ([]gs.Value, error) {
	return []gs.Value{gs.S("0"), gs.S(c.info.DisplayName), gs.S("1"), gs.S("1"), gs.S("0"), gs.S("0"), gs.S("1"),
		gs.S(""), gs.S(""), gs.S(c.info.Product), gs.B(nil), gs.S("0"), gs.S("100"), gs.S(strconv.Itoa(players))}, nil
}

// JoinParentLobby: sender 0x003707a0, reader 0x00372fe0: ID and optional
// success text.
func (c *LobbyCodec) JoinParentLobby(fields []gs.Value) ([]gs.Value, error) {
	if len(fields) != 3 || !fields[0].Is("1") || !fields[1].Is("") {
		return nil, errors.New("unsupported 187 parent join")
	}
	if _, err := number32(fields[2]); err != nil {
		return nil, err
	}
	return game.Strs("1", ""), nil
}

func (c *LobbyCodec) ParentPlayerInfo(fields []gs.Value) ([]byte, error) {
	if len(fields) != 1 || !fields[0].IsBinary() {
		return nil, errors.New("invalid 187 player data structure")
	}
	if _, err := DecodePlayerInfo(fields[0].Bytes); err != nil {
		return nil, err
	}
	return fields[0].Bytes, nil
}

// RoomPlayerInfo: 0x003b5770 copies the supplied byte count into the same
// record. Enforce its actual size before publishing to any other client.
func (c *LobbyCodec) RoomPlayerInfo(fields []gs.Value) ([]byte, error) {
	return c.ParentPlayerInfo(fields)
}

func (c *LobbyCodec) PlayerEndpoint(info []byte, peerIP string) string {
	if _, err := DecodePlayerInfo(info); err != nil {
		return "none"
	}
	return lobby.EndpointShape(info[4:10], peerIP, c.BigEndianAddresses)
}

// LobbyMemberEvent: seven fields for 0x0037ec00 -> 0x003b5280; empty data only in the initial
// self event. See docs/games/rod/network.md#creation-joins-and-peer-membership.
func (c *LobbyCodec) LobbyMemberEvent(m *lobby.LobbyMember) ([]gs.Value, error) {
	if len(m.Info) > 0 {
		if _, err := DecodePlayerInfo(m.Info); err != nil {
			return nil, err
		}
	}
	local := m.LocalAddress
	if local == "" {
		local = m.Address
	}
	return []gs.Value{gs.S("50"), gs.L(gs.S(m.Name), gs.S("0"), gs.S(m.Group), gs.S(m.Address), gs.S(local),
		gs.B(m.Info), gs.S("0"))}, nil
}

func (c *LobbyCodec) LobbyMemberLeft(m *lobby.LobbyMember) ([]gs.Value, error) {
	return []gs.Value{gs.S("51"), gs.L(gs.S(m.Name), gs.S(m.Group))}, nil
}

// LobbyPlayerUpdate: 0x003b5770 updates an existing player. Repeating
// operation 50 would run 0x0041ea10 again and duplicate the in-room peer.
func (c *LobbyCodec) LobbyPlayerUpdate(m *lobby.LobbyMember) ([]gs.Value, error) {
	if _, err := DecodePlayerInfo(m.Info); err != nil {
		return nil, err
	}
	return []gs.Value{gs.S("66"), gs.L(gs.S(m.Name), gs.B(m.Info))}, nil
}

// Registration: 0x0041e580 -> 0x00370e90, lobby operation 12, no launcher.
func (c *LobbyCodec) Registration(fields []gs.Value, peerIP string) (lobby.RoomSpec, error) {
	if len(fields) != 11 {
		return lobby.RoomSpec{}, errors.New("unsupported 187 room creation structure")
	}
	for i, v := range fields {
		if binary := i == 6 || i == 10; binary != v.IsBinary() || (!binary && !v.IsString()) {
			return lobby.RoomSpec{}, errors.New("unsupported 187 room creation structure")
		}
	}
	parent, name, product, kind, players, spectators := fields[0], fields[1], fields[2], fields[3], fields[4], fields[5]
	info, password, version, sdk, extra := fields[6].Bytes, fields[7], fields[8].Text, fields[9].Text, fields[10].Bytes
	if parent.Text != "1" || product.Text != c.info.Product || kind.Text != "5" || spectators.Text != "0" {
		return lobby.RoomSpec{}, errors.New("unsupported 187 room identity or type")
	}
	if name.Text == "" || !text(name) || !text(password) {
		return lobby.RoomSpec{}, errors.New("invalid 187 room text")
	}
	if version != c.info.GameVersion || sdk != c.info.SDKVersion {
		return lobby.RoomSpec{}, errors.New("unsupported 187 room version")
	}
	limit, err := number(players, 0xffff)
	if err != nil {
		return lobby.RoomSpec{}, err
	}
	if limit < 1 || limit > MaxPlayers || len(extra) > maxData {
		return lobby.RoomSpec{}, errors.New("invalid 187 room limits")
	}
	port, err := SessionPort(info)
	if err != nil {
		return lobby.RoomSpec{}, err
	}
	// Room flags & 1 makes browser 0x00346df0 prompt for the password.
	// See docs/games/rod/network.md#creation-joins-and-peer-membership.
	flags := "0"
	if password.Text != "" {
		flags = strconv.Itoa(PasswordFlag)
	}
	return lobby.RoomSpec{
		Name: name.Text, Product: product.Text, GroupType: kind.Text, ParentID: parent.Text, Flags: flags,
		MaxPlayers: players.Text, MaxSpectators: spectators.Text, Info: info, AdditionalInfo: extra,
		GamePort: strconv.Itoa(port), GameVersion: version, SDKVersion: sdk, LocalIP: peerIP,
		Password: password.Text,
	}, nil
}

// LobbyCreateResult: 0x0041ded0 immediately self-joins with the returned
// ID and server.
func (c *LobbyCodec) LobbyCreateResult(room *lobby.Room) ([]gs.Value, error) {
	return game.Strs(room.IDString(), "", room.ParentID), nil
}

// RoomJoinResult: 0x00373590 -> 0x0041df90, room ID and optional text.
func (c *LobbyCodec) RoomJoinResult(room *lobby.Room) ([]gs.Value, error) {
	return game.Strs(room.IDString(), ""), nil
}

// RoomJoinFailure: 0x0041df90 maps 7 to the unavailable/full state (8), and
// gives wrong-password reason 11 its own failure state (9).
func (c *LobbyCodec) RoomJoinFailure(room *lobby.Room, reason string) []gs.Value {
	switch reason {
	case "password":
		return game.Strs("11", room.IDString(), "")
	case "full":
		return game.Strs("7", room.IDString(), "")
	}
	return nil
}

func (c *LobbyCodec) GroupFlags(flags string) (string, error) {
	if _, err := number32(gs.S(flags)); err != nil {
		return "", err
	}
	return flags, nil
}

// GroupRefresh never resends members (repeated joins duplicate 0x0041ea10 peers); an unsupported
// refresh closes the connection. See docs/games/rod/network.md#creation-joins-and-peer-membership.
func (c *LobbyCodec) GroupRefresh(values []gs.Value) (bool, bool, error) {
	mask, ok := refreshMask(values)
	if !ok {
		return false, false, errors.New("unsupported 187 group refresh")
	}
	return mask&0x100 != 0, false, nil
}

func refreshMask(values []gs.Value) (uint64, bool) {
	if len(values) == 0 || !values[0].Is("1") || len(values) > 2 {
		return 0, false
	}
	if len(values) == 1 {
		return 0x1c0, true
	}
	mask, err := number32(values[1])
	return mask, err == nil
}

// HostEndpoint is the room owner's address and its session-info port, for
// logs: "address:port (kind)".
func (c *LobbyCodec) HostEndpoint(room *lobby.Room, peerIP string) string {
	kind := "other"
	if room.PeerIP == peerIP {
		kind = "peer"
	}
	port, err := SessionPort(room.Info)
	if err != nil {
		return room.PeerIP + ":invalid (" + kind + ")"
	}
	return room.PeerIP + ":" + strconv.Itoa(port) + " (" + kind + ")"
}

var roomFields = []struct {
	bit uint64
	key string
}{{0x8, "players"}, {0x10, "spectators"}, {0x20, "name"}, {0x40, "info"}, {0x400, "extra"}}

const roomMask = 0x206 | 0x8 | 0x10 | 0x20 | 0x40 | 0x400

var documentation = netip.MustParsePrefix("192.0.2.0/24")

func (c *LobbyCodec) RoomUpdate(room *lobby.Room, subtype int, values []gs.Value) ([]gs.Value, error) {
	if len(values) == 0 || !values[0].Is(room.IDString()) {
		return nil, errors.New("187 update does not name the owner's room")
	}
	switch {
	case subtype == 31:
		if err := roomDataUpdate(room, values[1:]); err != nil {
			return nil, err
		}
	case subtype == 33:
		// 0x00371b70: room ID, binary, port, local address string.
		if len(values) != 4 || !values[1].IsBinary() || len(values[1].Bytes) > maxData || !values[3].IsString() {
			return nil, errors.New("invalid 187 endpoint update")
		}
		port, err := number(values[2], 0xffff)
		if err != nil {
			return nil, err
		}
		var address netip.Addr
		if values[3].Text != "" {
			if address, err = parseIPv4(values[3].Text); err != nil {
				return nil, errors.New("invalid 187 endpoint address")
			}
		}
		if port != 0 {
			// Guests dial the session record's port, so it carries the new one.
			if _, err := SessionPort(room.Info); err != nil {
				return nil, err
			}
			info := append([]byte(nil), room.Info...)
			binary.LittleEndian.PutUint16(info[32:], uint16(port))
			room.Info, room.GamePort = info, strconv.FormatUint(port, 10)
		}
		if address.IsValid() && !(address.IsUnspecified() || address.IsMulticast() || address.IsLoopback() ||
			documentation.Contains(address)) {
			room.LocalIP = address.String()
		}
	case subtype == 17:
		// 0x00371170 includes a third numeric u8 (unlike R6/BiA).
		if len(values) != 3 {
			return nil, errors.New("invalid 187 match start")
		}
		if _, err := number32(values[1]); err != nil {
			return nil, err
		}
		if _, err := number(values[2], 255); err != nil {
			return nil, err
		}
	case subtype != 15 || len(values) != 1:
		return nil, errors.New("unsupported 187 room update")
	}
	return game.Strs(room.IDString()), nil
}

// parseIPv4 accepts a strict dotted quad, as Python's IPv4Address does.
func parseIPv4(s string) (netip.Addr, error) {
	address, err := netip.ParseAddr(s)
	if err != nil || !address.Is4() {
		return netip.Addr{}, errors.New("invalid IPv4 address")
	}
	return address, nil
}

// roomDataUpdate (0x00371770): field-selection mask, optional flag values,
// then player/spectator limits, name, game data and additional data.
func roomDataUpdate(room *lobby.Room, values []gs.Value) error {
	if len(values) == 0 {
		return errors.New("187 room update has no mask")
	}
	mask, err := number32(values[0])
	if err != nil {
		return err
	}
	if mask&^roomMask != 0 {
		return errors.New("unsupported 187 room update mask")
	}
	rest := values[1:]
	changes := map[string]gs.Value{}
	var flags uint64
	hasFlags := mask&0x206 != 0
	if hasFlags {
		if len(rest) == 0 {
			return errors.New("short 187 room update")
		}
		if flags, err = number32(rest[0]); err != nil {
			return err
		}
		rest = rest[1:]
	}
	for _, f := range roomFields {
		if mask&f.bit != 0 {
			if len(rest) == 0 {
				return errors.New("short 187 room update")
			}
			changes[f.key], rest = rest[0], rest[1:]
		}
	}
	if len(rest) != 0 {
		return errors.New("long 187 room update")
	}
	if v, ok := changes["players"]; ok {
		n, err := number(v, 0xffff)
		if err != nil {
			return err
		}
		if n < 1 || n > MaxPlayers {
			return errors.New("invalid 187 player limit")
		}
	}
	if v, ok := changes["spectators"]; ok {
		n, err := number(v, 0xffff)
		if err != nil {
			return err
		}
		if n != 0 {
			return errors.New("187 spectators are unsupported")
		}
	}
	if v, ok := changes["name"]; ok && (!v.IsString() || v.Text == "" || !text(v)) {
		return errors.New("invalid 187 room name")
	}
	var port int
	if v, ok := changes["info"]; ok {
		if !v.IsBinary() {
			return errors.New("invalid 187 session info")
		}
		if port, err = SessionPort(v.Bytes); err != nil {
			return err
		}
	}
	if v, ok := changes["extra"]; ok && (!v.IsBinary() || len(v.Bytes) > maxData) {
		return errors.New("invalid 187 additional data")
	}
	// Validate everything before changing a live room.
	var old uint64
	if hasFlags {
		if old, err = number32(gs.S(room.Flags)); err != nil {
			return err
		}
	}
	if hasFlags {
		for _, pair := range [][2]uint64{{0x200, 0x4000}, {0x2, 0x10}, {0x4, 0x800}} {
			if mask&pair[0] != 0 {
				old = (old &^ pair[1]) | (flags & pair[1])
			}
		}
		room.Flags = strconv.FormatUint(old, 10)
	}
	if v, ok := changes["players"]; ok {
		room.MaxPlayers = v.Text
	}
	if v, ok := changes["name"]; ok {
		room.Name = v.Text
	}
	if v, ok := changes["info"]; ok {
		room.Info = v.Bytes
		room.GamePort = strconv.Itoa(port)
	}
	if v, ok := changes["extra"]; ok {
		room.AdditionalInfo = v.Bytes
	}
	return nil
}

// RoomUpdateEvent: 0x003b4e60 refreshes settings and counts in an existing
// room record.
func (c *LobbyCodec) RoomUpdateEvent(room *lobby.Room, subtype int) ([]gs.Value, error) {
	if subtype != 17 && subtype != 31 && subtype != 33 {
		return nil, nil
	}
	group, err := lobby.GroupRecord(room, c)
	if err != nil {
		return nil, err
	}
	return []gs.Value{gs.S("53"), gs.L(gs.S(room.IDString()), gs.S("64"), gs.L(group...))}, nil
}

func (c *LobbyCodec) RoomNotice(room *lobby.Room, _ int, values []gs.Value) error {
	if !game.StringsEqual(values, room.IDString()) {
		return errors.New("187 report does not name the joined room")
	}
	return nil
}

// RoomNoticeReply: 0x0037f900 reads the room ID; the server ID comes from
// SDK context.
func (c *LobbyCodec) RoomNoticeReply(room *lobby.Room, subtype int) []gs.Value {
	if subtype == 45 {
		return []gs.Value{gs.S("38"), gs.L(gs.S("45"), gs.L(gs.S(room.IDString())))}
	}
	return nil
}

// RoomStats reports only whether the room is password-protected: the session settings' other
// fields are opaque (docs/games/rod/network.md#stats).
func (c *LobbyCodec) RoomStats(room *lobby.Room) lobby.RoomStats {
	return lobby.RoomStats{Attributes: map[string]any{"password_protected": room.Password != ""}}
}
