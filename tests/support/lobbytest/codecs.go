package lobbytest

import (
	"encoding/binary"
	"errors"
	"net/netip"
	"strconv"
	"strings"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
)

func strs(texts ...string) []gs.Value {
	out := make([]gs.Value, len(texts))
	for i, t := range texts {
		out[i] = gs.S(t)
	}
	return out
}

func decimal(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// XIIIInfo is XIII USA's identity (launcher-registered rooms).
var XIIIInfo = game.Info{
	Slug: "xiii", Product: "XIIIPS2US", DisplayName: "XIII", GameVersion: "1.0",
	SDKVersion: "XIIIPS21.0", DefaultPorts: [3]int{30000, 30001, 30002},
}

// XIIIOptions are XIII's lobby options with a fresh codec.
func XIIIOptions() lobby.Options {
	return lobby.Options{Codec: NewXIII(XIIIInfo), Rooms: true}
}

// XIII is a copy of the XIII title's lobby codec (internal/games/xiii).
type XIII struct {
	lobby.Base
	Info game.Info
}

func NewXIII(info game.Info) *XIII {
	c := &XIII{Base: lobby.Base{Slug: info.Slug}, Info: info}
	c.Bind(c)
	return c
}

func (c *XIII) ParentLobby(int) ([]gs.Value, error) {
	return []gs.Value{gs.S("0"), gs.S(c.Info.DisplayName), gs.S("1"), gs.S("1"), gs.S("0"), gs.S("0"), gs.S("1"),
		gs.S(""), gs.S(""), gs.S(""), gs.B(nil), gs.S("0"), gs.S("8"), gs.S("0")}, nil
}

func (c *XIII) LauncherGroups() ([]gs.Value, error) {
	return []gs.Value{gs.L(strs("1", "1", c.Info.DisplayName, "0", "8")...)}, nil
}

func (c *XIII) Registration(fields []gs.Value, peerIP string) (lobby.RoomSpec, error) {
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
		if !decimal(v[i].Text) {
			return lobby.RoomSpec{}, errors.New("invalid registration numeric field")
		}
	}
	if port, err := strconv.Atoi(v[14].Text); err != nil || port < 1 || port > 65535 {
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
		GamePort: v[14].Text, GameVersion: v[10].Text, SDKVersion: v[11].Text,
		LocalIP: usableIPv4(v[13].Text, peerIP),
	}, nil
}

func usableIPv4(text, fallback string) string {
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
func (c *XIII) GroupFlags(flags string) (string, error) {
	n, err := strconv.Atoi(flags)
	if err != nil {
		return "", err
	}
	return strconv.Itoa(n | 0x08), nil
}

func (c *XIII) GameStartedFields(room *lobby.Room) ([]gs.Value, error) {
	local := room.LocalIP
	if local == "" {
		local = room.PeerIP
	}
	return []gs.Value{gs.S("56"), gs.L(gs.S(room.IDString()), gs.B(nil), gs.S(room.GamePort), gs.S(room.PeerIP), gs.S(local))}, nil
}

// XIIIRegistration is a launcher 0xd5 registration body.
func XIIIRegistration(name, info, ip string) []gs.Value {
	return []gs.Value{gs.S("12"), gs.S("1"), gs.L(
		gs.S("launcher"), gs.S("1"), gs.S(name), gs.S(XIIIInfo.Product), gs.S("6"), gs.S("16"), gs.S("0"),
		gs.B([]byte(info)), gs.B([]byte{0}), gs.S(""), gs.S("1.0"), gs.S("XIIIPS21.0"), gs.S("8208"),
		gs.S(ip), gs.S("7777"), gs.B(nil))}
}

// DiscoveryInfo is a discovery-only title (GR2-style parent lobby).
var DiscoveryInfo = game.Info{Slug: "discovery", Product: "DISCOVERY", DisplayName: "Discovery"}

// DiscoveryOptions are a discovery-only title's lobby options.
func DiscoveryOptions() lobby.Options {
	c := &Discovery{}
	c.Slug = DiscoveryInfo.Slug
	c.Bind(c)
	return lobby.Options{Codec: c, Discovery: true}
}

// Discovery is a copy of GR2's parent-lobby codec.
type Discovery struct{ lobby.Base }

func (c *Discovery) ParentLobby(int) ([]gs.Value, error) {
	return []gs.Value{gs.S("0"), gs.S(DiscoveryInfo.DisplayName), gs.S("1"), gs.S("1"), gs.S("0"), gs.S("0"), gs.S("1"),
		gs.S(""), gs.S(""), gs.S(DiscoveryInfo.Product), gs.B(nil), gs.S("0"), gs.S("8"), gs.S("0")}, nil
}

func (c *Discovery) ParentPlayerInfo(fields []gs.Value) ([]byte, error) {
	if len(fields) != 1 || !fields[0].IsBinary() || len(fields[0].Bytes) != 28 {
		return nil, errors.New("invalid parent player data")
	}
	return fields[0].Bytes, nil
}

func (c *Discovery) JoinParentLobby(fields []gs.Value) ([]gs.Value, error) {
	if len(fields) != 3 || !fields[0].Is("1") || !fields[1].Is("") || !fields[2].IsString() || !decimal(fields[2].Text) {
		return nil, errors.New("unsupported parent lobby join")
	}
	return strs("1", ""), nil
}

// MembersInfo is a members title (R6-style lobby-created rooms with
// parent-lobby member announcements).
var MembersInfo = game.Info{Slug: "members", Product: "MEMBERS", DisplayName: "Members", SDKVersion: "MEMBERS1.0"}

// MembersOptions are the members title's lobby options.
func MembersOptions() lobby.Options {
	c := &Members{}
	c.Slug = MembersInfo.Slug
	c.Bind(c)
	return lobby.Options{Codec: c, Discovery: true, Rooms: true, LobbyCreate: true, Members: true,
		NoGameStarted: true, FriendJoining: true, RoomNoticeSubtypes: []int{34, 35, 44, 45, 70}}
}

// Members is an R6-like codec.
type Members struct{ lobby.Base }

func (c *Members) ParentLobby(players int) ([]gs.Value, error) {
	return []gs.Value{gs.S("0"), gs.S(MembersInfo.DisplayName), gs.S("1"), gs.S("1"), gs.S("0"), gs.S("0"), gs.S("1"),
		gs.S(""), gs.S(""), gs.S(MembersInfo.Product), gs.B(nil), gs.S("0"), gs.S("8"), gs.S(strconv.Itoa(players))}, nil
}

func (c *Members) JoinParentLobby(fields []gs.Value) ([]gs.Value, error) {
	if len(fields) == 0 || !fields[0].Is("1") {
		return nil, errors.New("unsupported parent lobby join")
	}
	return strs("1", ""), nil
}

func (c *Members) ParentPlayerInfo(fields []gs.Value) ([]byte, error) {
	if len(fields) != 1 || !fields[0].IsBinary() || len(fields[0].Bytes) > 64 {
		return nil, errors.New("invalid parent player data")
	}
	return fields[0].Bytes, nil
}

// Registration: parent, name, product, group type, players, spectators,
// info (binary), password, version, SDK version, extra (binary).
func (c *Members) Registration(fields []gs.Value, peerIP string) (lobby.RoomSpec, error) {
	if len(fields) != 11 || !fields[6].IsBinary() || !fields[10].IsBinary() {
		return lobby.RoomSpec{}, errors.New("unsupported room creation structure")
	}
	for _, i := range []int{0, 1, 2, 3, 4, 5, 7, 8, 9} {
		if !fields[i].IsString() {
			return lobby.RoomSpec{}, errors.New("unsupported room creation structure")
		}
	}
	if !fields[0].Is("1") || !fields[2].Is(MembersInfo.Product) || fields[7].Text != "" || !decimal(fields[4].Text) {
		return lobby.RoomSpec{}, errors.New("unsupported room creation")
	}
	return lobby.RoomSpec{
		Name: fields[1].Text, Product: fields[2].Text, GroupType: fields[3].Text, ParentID: "1", Flags: "0",
		MaxPlayers: fields[4].Text, MaxSpectators: fields[5].Text, Info: fields[6].Bytes, AdditionalInfo: fields[10].Bytes,
		GamePort: "0", GameVersion: fields[8].Text, SDKVersion: fields[9].Text, LocalIP: peerIP,
	}, nil
}

// MembersCreate is an operation-12 body for MembersInfo.
func MembersCreate(players string) []gs.Value {
	return []gs.Value{gs.S("1"), gs.S("Fixture room"), gs.S(MembersInfo.Product), gs.S("5"), gs.S(players), gs.S("0"),
		gs.B([]byte("game-data")), gs.S(""), gs.S("1.0"), gs.S(MembersInfo.SDKVersion), gs.B(nil)}
}

func (c *Members) LobbyCreateResult(room *lobby.Room) ([]gs.Value, error) {
	return strs(room.IDString(), "", room.ParentID), nil
}

func (c *Members) RoomJoinResult(room *lobby.Room) ([]gs.Value, error) {
	return strs(room.IDString(), ""), nil
}

func (c *Members) GroupFlags(flags string) (string, error) { return flags, nil }

func (c *Members) RoomUpdate(room *lobby.Room, subtype int, values []gs.Value) ([]gs.Value, error) {
	if len(values) == 0 || !values[0].Is(room.IDString()) {
		return nil, errors.New("room update does not name the owner's room")
	}
	if subtype == 17 && (len(values) != 2 || !values[1].IsString() || !decimal(values[1].Text)) {
		return nil, errors.New("unsupported room state update")
	}
	return strs(room.IDString()), nil
}

func (c *Members) RoomNotice(room *lobby.Room, _ int, values []gs.Value) error {
	if len(values) != 1 || !values[0].Is(room.IDString()) {
		return errors.New("room report does not name the joined room")
	}
	return nil
}

func (c *Members) RoomNoticeReply(room *lobby.Room, subtype int) []gs.Value {
	if subtype == 45 {
		return []gs.Value{gs.S("38"), gs.L(gs.S("45"), gs.L(gs.S(room.IDString())))}
	}
	return nil
}

func (c *Members) LobbyMemberEvent(m *lobby.LobbyMember) ([]gs.Value, error) {
	return MemberEvent(m.Name, m.Group, m.Address, m.Info), nil
}

func (c *Members) LobbyMemberLeft(m *lobby.LobbyMember) ([]gs.Value, error) {
	return []gs.Value{gs.S("51"), gs.L(gs.S(m.Name), gs.S(m.Group))}, nil
}

func (c *Members) FriendLocation(m *lobby.LobbyMember) ([]gs.Value, error) {
	return strs(m.Group), nil
}

// MemberEvent is Members' operation-50 member record.
func MemberEvent(name, group, address string, info []byte) []gs.Value {
	return []gs.Value{gs.S("50"), gs.L(gs.S(name), gs.S("0"), gs.S(group), gs.S(address), gs.S(address), gs.B(info), gs.S("0"))}
}

// LE32 is a little-endian u32 binary value.
func LE32(n uint32) gs.Value { return gs.B(binary.LittleEndian.AppendUint32(nil, n)) }
