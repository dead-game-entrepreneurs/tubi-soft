// Package rod is the 187 Ride or Die USA (RODPS2US) adapter: opt-in
// experimental GS matchmaking, lobby-created rooms and, optionally, the forced
// two-player UDP relay (relay.go).
//
// Native addresses refer to SLUS-21116, SHA-256 in the protocol notes. Keep
// the 36-byte game settings and 12-byte player data distinct from other
// titles. See docs/games/rod/network.md for the traces and test coverage.
package rod

import (
	"encoding/binary"
	"errors"
	"net/netip"
	"strconv"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
)

const (
	SessionInfoBytes = 36
	PlayerInfoBytes  = 12
	GamePort         = 3658
	PasswordFlag     = 0x01
	// MaxPlayers is a local service bound, not a claim about the retail menu.
	MaxPlayers = 64
	maxData    = 16384
)

// Info is the title's identity and capability flags (rod.py PROFILE).
var Info = game.Info{
	Slug: "rod", Product: "RODPS2US", DisplayName: "187 Ride or Die",
	GameVersion: "1.0", SDKVersion: "RODPS21.0", DefaultPorts: [3]int{30040, 30041, 30042},
	SupportsDiscovery: true, SupportsRooms: true, LobbyCreate: true,
	LobbyMembers: true, NegativeRoomIDs: true, CreatorRoomListing: true,
	// NAT completion 0x0043eda0 -> 0x003b6580 needs the client's own member
	// entry before it can publish player data. Seed it after the parent join.
	SelfMemberEvent: true, SelfRoomMemberEvent: true, ProductRoomCatalog: true,
	NoRoomJoinMemberResend: true, NoRefreshMemberResend: true,
	// 0x0041ea10 uses the NAT word directly, or ntohl(parsed GS address).
	NATAddressBigEndian: true, NoGameStarted: true, NoOwnerGameStarted: true,
	News: [2]string{"Welcome to Tubisoft's 187 Ride or Die online service.",
		"This service is being tested. Thanks for helping bring the game back online."},
	RoomNoticeSubtypes: []int{34, 35, 44, 45, 70},
}

func Definition() game.Definition {
	return game.Definition{Info: Info, New: func(o game.Options) (game.Profile, error) { return New(o.Info), nil }}
}

type Profile struct{ game.Base }

func New(info game.Info) *Profile {
	p := &Profile{Base: game.NewBase(info)}
	p.Bind(p)
	return p
}

var errNumeric = errors.New("invalid 187 numeric field")

// number parses a decimal string of at most ten ASCII digits up to maximum.
func number(v gs.Value, maximum uint64) (uint64, error) {
	if !v.IsString() || len(v.Text) > 10 || !game.IsDecimal(v.Text) {
		return 0, errNumeric
	}
	n, err := strconv.ParseUint(v.Text, 10, 64)
	if err != nil || n > maximum {
		return 0, errNumeric
	}
	return n, nil
}

func number32(v gs.Value) (uint64, error) { return number(v, 0xffffffff) }

// text is printable ASCII of at most 32 bytes.
func text(v gs.Value) bool {
	if !v.IsString() || len(v.Text) > 32 {
		return false
	}
	for i := 0; i < len(v.Text); i++ {
		if v.Text[i] < ' ' || v.Text[i] > '~' {
			return false
		}
	}
	return true
}

// SessionPort is the owner's game port in the 36-byte session settings.
// CreateRoom 0x0041e580 stores the owner's NAT port at +0x20; the direct
// endpoint path uses 3658 (0x0041ea10).
func SessionPort(info []byte) (int, error) {
	if len(info) != SessionInfoBytes {
		return 0, errors.New("invalid 187 session info")
	}
	if port := binary.LittleEndian.Uint16(info[32:]); port != 0 {
		return int(port), nil
	}
	return GamePort, nil
}

// PlayerInfo is the 12-byte member record +0x40: NAT flag at +1, host-order
// IPv4 word at +4, u16 port at +8. 0x003b6580 publishes exactly these bytes.
type PlayerInfo struct {
	NAT     bool
	Address netip.Addr
	Port    int
}

func DecodePlayerInfo(info []byte) (PlayerInfo, error) {
	if len(info) != PlayerInfoBytes {
		return PlayerInfo{}, errors.New("invalid 187 player info")
	}
	return PlayerInfo{
		NAT:     info[1] != 0,
		Address: netip.AddrFrom4([4]byte{info[7], info[6], info[5], info[4]}),
		Port:    int(binary.LittleEndian.Uint16(info[8:])),
	}, nil
}

// putAddress stores a host-order IPv4 word at +4.
func putAddress(info []byte, address netip.Addr) {
	octets := address.As4()
	info[4], info[5], info[6], info[7] = octets[3], octets[2], octets[1], octets[0]
}

// LoginNotices: 0x00367820 sends one language string. Reader 0x0036a800
// requires two nested strings, each in a 0x201-byte buffer.
func (p *Profile) LoginNotices(fields []gs.Value) ([]gs.Value, error) {
	if len(fields) != 1 || !fields[0].IsString() {
		return nil, errors.New("unsupported 187 news language")
	}
	switch fields[0].Text {
	case "en", "fr", "es", "de", "it":
		return game.Strs(p.Meta.News[0], p.Meta.News[1]), nil
	}
	return nil, errors.New("unsupported 187 news language")
}

// AccountFailure (0x00368a20): original operation byte, then a nested
// four-byte little-endian error. 0x003b4010 / menu 0x0033f580 map 4 to
// InvalidName and 15 to InvalidPassword. Create callback 0x003b3f00 maps 1
// to AccountExist.
func (p *Profile) AccountFailure(messageType int, reason string) []gs.Value {
	var code byte
	switch {
	case messageType == 0x66 && reason == "unknown-account":
		code = 4
	case messageType == 0x66 && reason == "password":
		code = 15
	case messageType == 1 && reason == "duplicate":
		code = 1
	default:
		return nil
	}
	return []gs.Value{gs.B([]byte{byte(messageType)}), gs.L(gs.B([]byte{code, 0, 0, 0}))}
}

// DiscoveryLogin: 0x00370450 sends operation 21 with exactly the product.
func (p *Profile) DiscoveryLogin(fields []gs.Value) error {
	if err := p.RequireDiscovery(); err != nil {
		return err
	}
	if !game.StringsEqual(fields, p.Meta.Product) {
		return errors.New("unsupported 187 discovery product")
	}
	return nil
}

// RoomCatalog: 0x00368400 sends 109 on the router connection, with no
// completion reader in 0x00367ca0. Groups arrive through operation 53.
func (p *Profile) RoomCatalog(fields []gs.Value) error {
	if err := p.RequireRooms(); err != nil {
		return err
	}
	if !game.StringsEqual(fields, p.Meta.Product) {
		return errors.New("unsupported 187 room catalog product")
	}
	return nil
}

// ParentLobby: 0x0036fd90 reads the 14-field folder; 0x0037d000 dispatches
// operation 53 with flag 0x100 to the folder-added callback.
func (p *Profile) ParentLobby(players int) ([]gs.Value, error) {
	if err := p.RequireDiscovery(); err != nil {
		return nil, err
	}
	return []gs.Value{gs.S("0"), gs.S(p.Meta.DisplayName), gs.S("1"), gs.S("1"), gs.S("0"), gs.S("0"), gs.S("1"),
		gs.S(""), gs.S(""), gs.S(p.Meta.Product), gs.B(nil), gs.S("0"), gs.S("100"), gs.S(strconv.Itoa(players))}, nil
}

// JoinParentLobby: sender 0x003707a0, reader 0x00372fe0: ID and optional
// success text.
func (p *Profile) JoinParentLobby(fields []gs.Value) ([]gs.Value, error) {
	if len(fields) != 3 || !fields[0].Is("1") || !fields[1].Is("") {
		return nil, errors.New("unsupported 187 parent join")
	}
	if _, err := number32(fields[2]); err != nil {
		return nil, err
	}
	return game.Strs("1", ""), nil
}

func (p *Profile) ParentPlayerInfo(fields []gs.Value) ([]byte, error) {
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
func (p *Profile) RoomPlayerInfo(fields []gs.Value) ([]byte, error) {
	return p.ParentPlayerInfo(fields)
}

func (p *Profile) PlayerPort(info []byte) (int, error) {
	parsed, err := DecodePlayerInfo(info)
	if err != nil {
		return 0, err
	}
	return parsed.Port, nil
}

func (p *Profile) PlayerEndpoint(info []byte, peerIP string) string {
	if _, err := DecodePlayerInfo(info); err != nil {
		return "none"
	}
	return game.EndpointShape(info[4:10], peerIP, p.Meta.NATAddressBigEndian)
}

// LobbyMemberEvent: 0x0037ec00 -> 0x003b5280: seven fields, one group
// normalized to an array by the SDK. Empty data is allowed for the initial
// self event.
func (p *Profile) LobbyMemberEvent(m *game.LobbyMember) ([]gs.Value, error) {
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

func (p *Profile) LobbyMemberLeft(m *game.LobbyMember) ([]gs.Value, error) {
	return []gs.Value{gs.S("51"), gs.L(gs.S(m.Name), gs.S(m.Group))}, nil
}

// LobbyPlayerUpdate: 0x003b5770 updates an existing player. Repeating
// operation 50 would run 0x0041ea10 again and duplicate the in-room peer.
func (p *Profile) LobbyPlayerUpdate(m *game.LobbyMember) ([]gs.Value, error) {
	if _, err := DecodePlayerInfo(m.Info); err != nil {
		return nil, err
	}
	return []gs.Value{gs.S("66"), gs.L(gs.S(m.Name), gs.B(m.Info))}, nil
}

// Registration: 0x0041e580 -> 0x00370e90, lobby operation 12, no launcher.
func (p *Profile) Registration(fields []gs.Value, peerIP string) (game.RoomSpec, error) {
	if len(fields) != 11 {
		return game.RoomSpec{}, errors.New("unsupported 187 room creation structure")
	}
	for i, v := range fields {
		if binary := i == 6 || i == 10; binary != v.IsBinary() || (!binary && !v.IsString()) {
			return game.RoomSpec{}, errors.New("unsupported 187 room creation structure")
		}
	}
	parent, name, product, kind, players, spectators := fields[0], fields[1], fields[2], fields[3], fields[4], fields[5]
	info, password, version, sdk, extra := fields[6].Bytes, fields[7], fields[8].Text, fields[9].Text, fields[10].Bytes
	if parent.Text != "1" || product.Text != p.Meta.Product || kind.Text != "5" || spectators.Text != "0" {
		return game.RoomSpec{}, errors.New("unsupported 187 room identity or type")
	}
	if name.Text == "" || !text(name) || !text(password) {
		return game.RoomSpec{}, errors.New("invalid 187 room text")
	}
	if version != p.Meta.GameVersion || sdk != p.Meta.SDKVersion {
		return game.RoomSpec{}, errors.New("unsupported 187 room version")
	}
	limit, err := number(players, 0xffff)
	if err != nil {
		return game.RoomSpec{}, err
	}
	if limit < 1 || limit > MaxPlayers || len(extra) > maxData {
		return game.RoomSpec{}, errors.New("invalid 187 room limits")
	}
	port, err := SessionPort(info)
	if err != nil {
		return game.RoomSpec{}, err
	}
	// Browser 0x00346df0 calls 0x003b64f0: room flags & 1 controls the
	// password prompt. A checked password without this flag cannot be
	// entered through the normal retail join flow.
	flags := "0"
	if password.Text != "" {
		flags = strconv.Itoa(PasswordFlag)
	}
	return game.RoomSpec{
		Name: name.Text, Product: product.Text, GroupType: kind.Text, ParentID: parent.Text, Flags: flags,
		MaxPlayers: players.Text, MaxSpectators: spectators.Text, Info: info, AdditionalInfo: extra,
		GamePort: strconv.Itoa(port), GameVersion: version, SDKVersion: sdk, LocalIP: peerIP,
		Password: password.Text,
	}, nil
}

// LobbyCreateResult: 0x0041ded0 immediately self-joins with the returned
// ID and server.
func (p *Profile) LobbyCreateResult(room *game.Room) ([]gs.Value, error) {
	return game.Strs(room.IDString(), "", room.ParentID), nil
}

// RoomJoinResult: 0x00373590 -> 0x0041df90, room ID and optional text.
func (p *Profile) RoomJoinResult(room *game.Room) ([]gs.Value, error) {
	return game.Strs(room.IDString(), ""), nil
}

// RoomJoinFailure: 0x0041df90 maps 7 to the unavailable/full state (8), and
// gives wrong-password reason 11 its own failure state (9).
func (p *Profile) RoomJoinFailure(room *game.Room, reason string) []gs.Value {
	switch reason {
	case "password":
		return game.Strs("11", room.IDString(), "")
	case "full":
		return game.Strs("7", room.IDString(), "")
	}
	return nil
}

func (p *Profile) GroupFlags(flags string) (string, error) {
	if _, err := number32(gs.S(flags)); err != nil {
		return "", err
	}
	return flags, nil
}

// GroupRefresh: parent joins already seed all members. 0x003b4f90 retains
// them on a game leave, and repeating joins duplicates 0x0041ea10 peers.
// An unsupported refresh closes the connection, as rod.py raised.
func (p *Profile) GroupRefresh(values []gs.Value) (bool, bool, error) {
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

func (p *Profile) HostEndpoint(room *game.Room, peerIP string) string {
	kind := "other"
	if room.PeerIP == peerIP {
		kind = "peer"
	}
	port, err := SessionPort(room.Info)
	if err != nil {
		return kind + ":invalid"
	}
	return kind + ":" + strconv.Itoa(port)
}

var roomFields = []struct {
	bit uint64
	key string
}{{0x8, "players"}, {0x10, "spectators"}, {0x20, "name"}, {0x40, "info"}, {0x400, "extra"}}

const roomMask = 0x206 | 0x8 | 0x10 | 0x20 | 0x40 | 0x400

var documentation = netip.MustParsePrefix("192.0.2.0/24")

func (p *Profile) RoomUpdate(room *game.Room, subtype int, values []gs.Value) ([]gs.Value, error) {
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
			room.GamePort = strconv.FormatUint(port, 10)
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
func roomDataUpdate(room *game.Room, values []gs.Value) error {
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
func (p *Profile) RoomUpdateEvent(room *game.Room, subtype int) ([]gs.Value, error) {
	if subtype != 17 && subtype != 31 && subtype != 33 {
		return nil, nil
	}
	group, err := room.GroupFields()
	if err != nil {
		return nil, err
	}
	return []gs.Value{gs.S("53"), gs.L(gs.S(room.IDString()), gs.S("64"), gs.L(group...))}, nil
}

// MatchStartedEvent: SDK 0x00377f40 reads room ID and match ID (62).
func (p *Profile) MatchStartedEvent(room *game.Room, matchID int) ([]gs.Value, error) {
	return []gs.Value{gs.S("62"), gs.L(gs.S(room.IDString()), gs.S(strconv.Itoa(matchID)))}, nil
}

func (p *Profile) RoomNotice(room *game.Room, _ int, values []gs.Value) error {
	if !game.StringsEqual(values, room.IDString()) {
		return errors.New("187 report does not name the joined room")
	}
	return nil
}

// RoomNoticeReply: 0x0037f900 reads the room ID; the server ID comes from
// SDK context.
func (p *Profile) RoomNoticeReply(room *game.Room, subtype int) []gs.Value {
	if subtype == 45 {
		return []gs.Value{gs.S("38"), gs.L(gs.S("45"), gs.L(gs.S(room.IDString())))}
	}
	return nil
}
