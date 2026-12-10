// Package bia is Brothers in Arms: Road to Hill 30 (SLUS-21163), which internal/games/eib builds on.
// Addresses refer to MP.SOZ; see docs/games/bia/network.md.
package bia

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"unicode/utf8"

	"github.com/dead-game-entrepreneurs/tubi-soft/internal/game"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/service/friends"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/service/match"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/service/proxy"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/service/router"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/storage"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/title"
)

// Notice request 0x0051cd40 picks one of these codes from the language
// setting before calling the 0xde sender 0x004f0f60.
var languages = []string{"en", "fr", "de", "it", "es"}

// SessionInfoBytes is the session info size LobbyRcv_NewRoom (0x0052b370) accepts; the host's NAT
// address is at +4 and its port at +8. See docs/games/bia/network.md#matches-retail-run-4-then-static.
const SessionInfoBytes = 0x50

// JoinRoomReply (0x0052afc0) gives reason 11 its own event; Pending a retail
// check as the wrong-password reason.
const wrongPassword = "11"

// LobbyLimit is the advertised parent lobby limit; JoinLobby does not check it.
const LobbyLimit = 100

// RoomNoticeSubtypes are senders 0x004f8f00 (34), 0x004f8d50 (35), 0x004f8220
// (44), 0x004f80b0 (45) and 0x004f8390 (70), which send only the room ID.
var RoomNoticeSubtypes = []int{34, 35, 44, 45, 70}

// ProxyServices is the proxy directory: the ranking service.
var ProxyServices = []string{"ladderquery"}

var Info = game.Info{
	Slug: "bia", Name: "Brothers in Arms: Road to Hill 30", Platform: "PS2", Product: "BROTHERSINARMSPS2US", DisplayName: "Brothers in Arms",
	// Pointer table 0x0065fe10: product (0x0065fe20), SDK version (0x0065fe28)
	// and game version (0x0065fe30).
	GameVersion: "1.0", SDKVersion: "BIAPS2US1.0", DefaultPorts: [3]int{30030, 30031, 30032},
	RelayPool: [2]int{32300, 32399},
	News: [2]string{"Welcome to Tubisoft, a community revival of the Brothers in Arms online service.",
		"Brothers in Arms online play on Tubisoft is still in development."},
	// Reader 0x005300b0 reads [Servers] keys through 0x004ed130.
	BootstrapSection: "Servers",
	BootstrapKeys:    []string{"RouterIP0", "RouterPort0", "RouterLauncherPort0", "NATServerIP0", "NATServerPort0"},
}

// Definition composes Services with the stored versus ladder in bia_ladder; a nil env.Store runs
// without one, and any other store must implement storage.BIALadders.
func Definition() title.Definition {
	return title.Definition{Info: Info, Build: func(env title.Env) (title.Services, error) {
		var ladder *Ladder
		if env.Store != nil {
			store, ok := env.Store.(storage.BIALadders)
			if !ok {
				return title.Services{}, errors.New("bia: the store does not keep Brothers in Arms ladders")
			}
			ladder = NewLadder(store, storage.BIALadder)
		}
		var matchLadder match.Ladder
		product := env.Info.Product
		rankings := func(_ context.Context, fields []gs.Value, _ string) ([]gs.Value, error) {
			return DefaultRanking(product, fields)
		}
		if ladder != nil {
			matchLadder = ladder
			rankings = func(ctx context.Context, fields []gs.Value, _ string) ([]gs.Value, error) {
				return RankingTable(ctx, product, ladder, fields)
			}
		}
		return Services(env.Info, NewLobbyCodec(env.Info), MatchCodec{}, matchLadder, rankings), nil
	}}
}

// Services is Road to Hill 30's composition for info with the given codecs, match ladder (nil for
// none) and ranking hook; Earned in Blood starts from it.
func Services(info game.Info, codec lobby.Codec, matchCodec match.Codec, ladder match.Ladder,
	rankings func(ctx context.Context, fields []gs.Value, username string) ([]gs.Value, error)) title.Services {
	return title.Services{
		Router:  router.Options{Notices: notices(info.News)},
		Proxy:   &proxy.Options{Services: ProxyServices, SDKVersion: info.SDKVersion, Rankings: rankings},
		Friends: &friends.Options{Full: true, Presence: presence(info.Product)},
		Lobby: &lobby.Options{Codec: codec, Discovery: true, Rooms: true, LobbyCreate: true, Members: true,
			NoOwnerGameStarted: true, NoGameStarted: true,
			// JoinFriend's location callback (0x0052dbd0) files groups by
			// sign.
			NegativeRoomIDs: true, FriendJoining: true, CreatorRoomListing: true,
			// LobbyRcv_MemberJoined (0x0052bf00) sends operation 42 only on
			// seeing the player's own name (retail run 1).
			SelfMemberEvent:    true,
			RoomNoticeSubtypes: RoomNoticeSubtypes},
		Match: &match.Options{Codec: matchCodec, Ladder: ladder},
		// CNatService::CBRequestFinished (0x0060f230) reads the NAT address word byte 3 first.
		// See docs/games/bia/network.md#nat-address-byte-order-retail-run-7.
		NATBigEndian: true,
		// Adaptive: operation 34 reports a working join; a host that fails is relayed through
		// its sign-in NAT proof's lease. See docs/games/bia/network.md#adaptive-route.
		Connectivity: title.Connectivity{Relay: RelayCodec{}, Adaptive: &Adaptive},
	}
}

// notices answers 0xde: reader 0x004f2040 copies two strings into 0x201-byte
// buffers.
func notices(news [2]string) func([]gs.Value) ([]gs.Value, error) {
	return func(fields []gs.Value) ([]gs.Value, error) {
		if len(fields) != 1 || !fields[0].IsString() || !slices.Contains(languages, fields[0].Text) {
			return nil, errors.New("unsupported BiA notice language")
		}
		return game.Strs(news[0], news[1]), nil
	}
}

// presence: JoinFriend needs BiA status 5 (GS 8) to join a lobby and 7 (GS
// 9) to join a game (retail run 13).
func presence(product string) func(inRoom bool) (int, string) {
	return func(inRoom bool) (int, string) {
		if inRoom {
			return 9, product
		}
		return 8, product
	}
}

// LobbyCodec is Road to Hill 30's lobby codec. Earned in Blood embeds it and calls Bind with its
// own codec, so hooks that consult others (LobbyIDs) see its overrides.
type LobbyCodec struct {
	lobby.Base
	Info game.Info
	self lobby.Codec
}

// NewLobbyCodec builds and binds the codec. Player data addresses are
// host-order words (BigEndianAddresses), as the NAT service reports them.
func NewLobbyCodec(info game.Info) *LobbyCodec {
	c := &LobbyCodec{Base: lobby.Base{Slug: info.Slug, BigEndianAddresses: true}, Info: info}
	c.Bind(c)
	return c
}

// Bind sets the codec whose hooks this one dispatches through.
func (c *LobbyCodec) Bind(self lobby.Codec) {
	c.Base.Bind(self)
	c.self = self
}

// Decimal parses an ASCII decimal of at most ten digits no larger than maximum.
func Decimal(v gs.Value, maximum uint64) (uint64, error) {
	if !v.IsString() || len(v.Text) > 10 || !game.IsDecimal(v.Text) {
		return 0, errors.New("invalid BiA numeric field")
	}
	n, _ := strconv.ParseUint(v.Text, 10, 64)
	if n > maximum {
		return 0, errors.New("BiA numeric field out of range")
	}
	return n, nil
}

// printable reports printable ASCII of at most limit bytes.
func printable(v gs.Value, limit int) bool {
	if !v.IsString() || len(v.Text) > limit {
		return false
	}
	for i := 0; i < len(v.Text); i++ {
		if v.Text[i] < ' ' || v.Text[i] > '~' {
			return false
		}
	}
	return true
}

func (c *LobbyCodec) DiscoveryLogin(fields []gs.Value) error {
	// 0x004f7340 sends 0xd1 [21, [product]].
	if !game.StringsEqual(fields, c.Info.Product) {
		return errors.New("unsupported BiA discovery product")
	}
	return nil
}

// ParentLobby is the 14-field folder record (reader 0x004f6d80), R6's
// layout: field 12 is the limit and field 13 the players in the lobby.
func (c *LobbyCodec) ParentLobby(players int) ([]gs.Value, error) {
	return []gs.Value{gs.S("0"), gs.S(c.Info.DisplayName), gs.S("1"), gs.S("1"), gs.S("0"), gs.S("0"), gs.S("1"),
		gs.S(""), gs.S(""), gs.S(c.Info.Product), gs.B(nil), gs.S("0"), gs.S(strconv.Itoa(LobbyLimit)),
		gs.S(strconv.Itoa(players))}, nil
}

// JoinParentLobby: group ID, password and a numeric option (sender 0x004f7600).
func (c *LobbyCodec) JoinParentLobby(fields []gs.Value) ([]gs.Value, error) {
	if len(fields) != 3 || !game.AllStrings(fields) || !slices.Contains(c.self.LobbyIDs(), fields[0].Text) ||
		!fields[1].Is("") {
		return nil, errors.New("unsupported BiA parent lobby join")
	}
	if _, err := game.Unsigned(fields[2], 32); err != nil {
		return nil, err
	}
	return []gs.Value{fields[0], gs.S("")}, nil
}

// ParentPlayerInfo is the 12-byte player record (0x00528cb0): IPv4 address,
// port and four more bytes.
func (c *LobbyCodec) ParentPlayerInfo(fields []gs.Value) ([]byte, error) {
	if len(fields) != 1 || !fields[0].IsBinary() || len(fields[0].Bytes) != 12 {
		return nil, errors.New("invalid BiA parent player data")
	}
	return fields[0].Bytes, nil
}

// LobbyMemberEvent is reader 0x00502aa0 (operation 50): name, flag, group,
// two addresses, the member's data and a u16.
func (c *LobbyCodec) LobbyMemberEvent(member *lobby.LobbyMember) ([]gs.Value, error) {
	local := member.LocalAddress
	if local == "" {
		local = member.Address
	}
	return []gs.Value{gs.S("50"), gs.L(gs.S(member.Name), gs.S("0"), gs.S(member.Group), gs.S(member.Address),
		gs.S(local), gs.B(member.Info), gs.S("0"))}, nil
}

// LobbyMemberLeft is reader 0x00503140 (operation 51): name and group ID.
func (c *LobbyCodec) LobbyMemberLeft(member *lobby.LobbyMember) ([]gs.Value, error) {
	return []gs.Value{gs.S("51"), gs.L(gs.S(member.Name), gs.S(member.Group))}, nil
}

// Registration is lobby operation 12 (sender 0x004f7b90) with its eleven fields.
// See docs/games/bia/network.md#lobby-operations.
func (c *LobbyCodec) Registration(fields []gs.Value, peerIP string) (lobby.RoomSpec, error) {
	const binaries = 1<<6 | 1<<10
	if len(fields) != 11 {
		return lobby.RoomSpec{}, errors.New("unsupported BiA room creation structure")
	}
	for i, v := range fields {
		if (binaries&(1<<i) != 0 && !v.IsBinary()) || (binaries&(1<<i) == 0 && !v.IsString()) {
			return lobby.RoomSpec{}, errors.New("unsupported BiA room creation structure")
		}
	}
	parent, name, product, groupType, players, spectators := fields[0], fields[1], fields[2], fields[3], fields[4], fields[5]
	info, password, first, second, extra := fields[6], fields[7], fields[8], fields[9], fields[10]
	if !slices.Contains(c.self.LobbyIDs(), parent.Text) || product.Text != c.Info.Product {
		return lobby.RoomSpec{}, errors.New("unsupported BiA room parent or product")
	}
	if name.Text == "" || !printable(name, 32) || !printable(password, 32) {
		return lobby.RoomSpec{}, errors.New("invalid BiA room text field")
	}
	if !printable(first, 32) || !printable(second, 32) {
		return lobby.RoomSpec{}, errors.New("invalid BiA room version field")
	}
	if n, err := Decimal(groupType, 0xffff); err != nil || n < 1 {
		return lobby.RoomSpec{}, errors.New("invalid BiA room type")
	}
	if n, err := Decimal(players, 0xffff); err != nil || n < 2 || n > 4 {
		return lobby.RoomSpec{}, errors.New("invalid BiA player limit")
	}
	if _, err := Decimal(spectators, 0xffff); err != nil {
		return lobby.RoomSpec{}, err
	}
	if len(info.Bytes) != SessionInfoBytes || len(extra.Bytes) > 16384 {
		return lobby.RoomSpec{}, errors.New("invalid BiA room data")
	}
	return lobby.RoomSpec{
		Name: name.Text, Product: product.Text, GroupType: groupType.Text, ParentID: parent.Text, Flags: "0",
		MaxPlayers: players.Text, MaxSpectators: spectators.Text, Info: info.Bytes, AdditionalInfo: extra.Bytes,
		GamePort: "0", GameVersion: first.Text, SDKVersion: second.Text, LocalIP: peerIP, Password: password.Text,
	}, nil
}

// HostEndpoint describes the address and port guests dial: session info
// bytes 4-11 (GetCurrentRoomIPAddress 0x00526450, GetCurrentRoomPort 0x005264f0).
func (c *LobbyCodec) HostEndpoint(room *lobby.Room, peerIP string) string {
	info := room.Info
	if len(info) < 4 {
		info = nil
	} else {
		info = info[4:min(len(info), 10)]
	}
	return lobby.EndpointShape(info, peerIP, c.BigEndianAddresses)
}

// LobbyCreateResult is reader 0x004fb380: room ID, text and the lobby server
// ID, which CreateRoomReply joins the room through (Tubisoft has one, 1).
func (c *LobbyCodec) LobbyCreateResult(room *lobby.Room) ([]gs.Value, error) {
	return game.Strs(room.IDString(), "", "1"), nil
}

// RoomJoinResult is reader 0x004fa540: room ID and text.
func (c *LobbyCodec) RoomJoinResult(room *lobby.Room) ([]gs.Value, error) {
	return game.Strs(room.IDString(), ""), nil
}

// RoomJoinFailure: on GSFAIL the reader starts at the reason.
func (c *LobbyCodec) RoomJoinFailure(room *lobby.Room, reason string) []gs.Value {
	if reason == "password" {
		return game.Strs(wrongPassword, room.IDString(), "")
	}
	return nil
}

func (c *LobbyCodec) GroupFlags(flags string) (string, error) { return flags, nil }

// RoomUpdate handles the owner operations 15, 17, 31 and 33.
func (c *LobbyCodec) RoomUpdate(room *lobby.Room, subtype int, values []gs.Value) ([]gs.Value, error) {
	if len(values) == 0 || !values[0].Is(room.IDString()) {
		return nil, errors.New("BiA room update does not name the owner's room")
	}
	switch subtype {
	case 33:
		// Room ID, binary, port and address.
		if len(values) != 4 || !values[1].IsBinary() || len(values[1].Bytes) > 16384 || !values[3].IsString() {
			return nil, errors.New("unsupported BiA room address update")
		}
		port, err := Decimal(values[2], 0xffff)
		if err != nil {
			return nil, err
		}
		if port != 0 {
			room.GamePort = strconv.FormatUint(port, 10)
		}
		if local, err := netip.ParseAddr(values[3].Text); err == nil && local.Is4() && !local.IsUnspecified() &&
			!local.IsMulticast() && !local.IsLoopback() && !netip.MustParsePrefix("192.0.2.0/24").Contains(local) {
			room.LocalIP = local.String()
		}
	case 31:
		if err := RoomDataUpdate(room, values[1:]); err != nil {
			return nil, err
		}
	case 17:
		if len(values) != 2 {
			return nil, errors.New("unsupported BiA match start")
		}
		if _, err := Decimal(values[1], 0xffffffff); err != nil {
			return nil, err
		}
	case 15:
		if len(values) != 1 {
			return nil, errors.New("unsupported BiA room update")
		}
	default:
		return nil, errors.New("unsupported BiA room update")
	}
	return []gs.Value{gs.S(room.IDString())}, nil
}

// Operation 31 (sender 0x004f8500) puts a mask after the room ID, then the fields it names in this
// order. See docs/games/bia/network.md#matches-retail-run-4-then-static.
var roomDataFields = []struct {
	bit uint64
	key string
}{{0x8, "players"}, {0x10, "spectators"}, {0x20, "name"}, {0x40, "info"}, {0x400, "additional"}}

const roomDataMask = 0x2 | 0x4 | 0x200 | 0x8 | 0x10 | 0x20 | 0x40 | 0x400

// RoomDataUpdate applies operation 31's values after the room ID. Retail run
// 8 sent every field; run 10's Play Next Game sent [mask 0x40, info].
func RoomDataUpdate(room *lobby.Room, values []gs.Value) error {
	if len(values) == 0 {
		return errors.New("BiA room data update has no mask")
	}
	mask, err := Decimal(values[0], 0xffffffff)
	if err != nil {
		return err
	}
	if mask&^roomDataMask != 0 {
		return errors.New("unsupported BiA room data mask")
	}
	short := errors.New("BiA room data update is short")
	rest := values[1:]
	if mask&0x206 != 0 {
		if len(rest) == 0 {
			return short
		}
		if _, err := Decimal(rest[0], 0xffffffff); err != nil {
			return err
		}
		rest = rest[1:]
	}
	update := map[string]gs.Value{}
	for _, field := range roomDataFields {
		if mask&field.bit == 0 {
			continue
		}
		if len(rest) == 0 {
			return short
		}
		update[field.key], rest = rest[0], rest[1:]
	}
	if len(rest) > 0 {
		return errors.New("BiA room data update is long")
	}
	limits := map[string]uint64{}
	for _, key := range []string{"players", "spectators"} {
		if v, ok := update[key]; ok {
			n, err := Decimal(v, 0xffff)
			if err != nil {
				return err
			}
			limits[key] = n
		}
	}
	if v, ok := update["name"]; ok && !printable(v, 32) {
		return errors.New("invalid BiA room name")
	}
	for _, key := range []string{"info", "additional"} {
		if v, ok := update[key]; ok && (!v.IsBinary() || len(v.Bytes) > 16384) {
			return errors.New("invalid BiA room data")
		}
	}
	// Keep the limit within registration's bounds, and the session info only
	// when NewRoom would accept it.
	if n, ok := limits["players"]; ok && n >= 2 && n <= 4 {
		room.MaxPlayers = strconv.FormatUint(n, 10)
	}
	if v, ok := update["info"]; ok && len(v.Bytes) == SessionInfoBytes {
		room.Info = v.Bytes
	}
	return nil
}

// RoomUpdateEvent: Play Next Game completes when the room's record arrives as
// operation 53 with flags 0x40 (handler 0x005013d0); retail run 11.
func (c *LobbyCodec) RoomUpdateEvent(room *lobby.Room, subtype int) ([]gs.Value, error) {
	if subtype != 31 {
		return nil, nil
	}
	fields, err := lobby.GroupRecord(room, c.self)
	if err != nil {
		return nil, err
	}
	return []gs.Value{gs.S("53"), gs.L(gs.S(room.IDString()), gs.S("64"), gs.L(fields...))}, nil
}

func (c *LobbyCodec) RoomNotice(room *lobby.Room, subtype int, values []gs.Value) error {
	if !game.StringsEqual(values, room.IDString()) {
		return errors.New("BiA room report does not name the joined room")
	}
	return nil
}

// RoomNoticeReply: reader 0x00503690 reads the group ID and the lobby server ID.
func (c *LobbyCodec) RoomNoticeReply(room *lobby.Room, subtype int) []gs.Value {
	if subtype == 45 {
		return []gs.Value{gs.S("38"), gs.L(gs.S("45"), gs.L(gs.S(room.IDString()), gs.S("1")))}
	}
	return nil
}

// MatchCodec is Road to Hill 30's match events.
type MatchCodec struct{}

// MatchStartedEvent is reader 0x004fd990 (operation 62): room and match ID.
func (MatchCodec) MatchStartedEvent(room *lobby.Room, matchID int) ([]gs.Value, error) {
	return []gs.Value{gs.S("62"), gs.L(gs.S(room.IDString()), gs.S(strconv.Itoa(matchID)))}, nil
}

// MatchResultsEvent acknowledges operation 30 (changes nil) and at the round's end sends operation
// 71 (reader 0x00505260), each player's totals. See docs/games/bia/network.md#results-retail-run-8.
func (MatchCodec) MatchResultsEvent(matchID string, entries []gs.Value, mode gs.Value, changes any) ([]gs.Value, error) {
	if _, err := Decimal(gs.S(matchID), 0xffffffff); err != nil {
		return nil, err
	}
	players, err := Summarize(entries, ResultLimits)
	if err != nil {
		return nil, err
	}
	if changes == nil {
		return nil, nil
	}
	totals, ok := changes.(map[string][]int64)
	if !ok {
		return nil, fmt.Errorf("bia: unexpected ladder changes %T", changes)
	}
	return FinalResults(matchID, players, totals, FinalValues(storage.BIACounters{})), nil
}

// FinalResults is operation 71: match ID, GSSUCCESS and [name, [values]] per
// player, empty for a player without stored values.
func FinalResults(matchID string, players []Player, values map[string][]int64, empty []int64) []gs.Value {
	records := make([]gs.Value, 0, len(players))
	for _, player := range players {
		row, ok := values[storage.Fold(player.Name)]
		if !ok {
			row = empty
		}
		cells := make([]gs.Value, len(row))
		for i, v := range row {
			cells[i] = gs.S(strconv.FormatInt(v, 10))
		}
		records = append(records, gs.L(gs.S(player.Name), gs.L(cells...)))
	}
	return []gs.Value{gs.S("71"), gs.L(gs.S(matchID), gs.S("38"), gs.L(records...))}
}

// GroupRefresh: Tick's timed refresh (flags 0x40) gets the lobby record only;
// other requests get the rooms followed by the members (retail run 9).
func (c *LobbyCodec) GroupRefresh(values []gs.Value) (bool, bool, error) {
	if game.StringsEqual(values[min(1, len(values)):], "64") {
		return false, false, nil
	}
	return true, true, nil
}

// FriendLocation is the operation 106 reply (handler 0x00504ec0): [lobby
// server, ID] for the friend's lobby, then its room.
func (c *LobbyCodec) FriendLocation(member *lobby.LobbyMember) ([]gs.Value, error) {
	locations := []gs.Value{gs.L(gs.S("1"), gs.S(member.Lobby))}
	if member.InRoom() {
		locations = append(locations, gs.L(gs.S("1"), gs.S(member.Group)))
	}
	return locations, nil
}

// DefaultRanking validates a ladder query for product (thunks
// 0x0050b620-0x0050b670) and answers with the empty table.
func DefaultRanking(product string, fields []gs.Value) ([]gs.Value, error) {
	if len(fields) != 2 || !fields[0].Is("1") || !fields[1].IsList() || len(fields[1].Items) != 6 {
		return nil, errors.New("unsupported BiA ranking request")
	}
	q := fields[1].Items
	for _, i := range []int{0, 2, 3} {
		if _, err := game.Unsigned(q[i], 32); err != nil {
			return nil, err
		}
	}
	bad := !q[1].Is(product) || !q[4].IsList() || len(q[4].Items) != 2
	if !bad {
		selection, err := game.Unsigned(q[4].Items[0], 32)
		if err != nil {
			return nil, err
		}
		bad = selection > 3 || !q[4].Items[1].IsList() || !q[5].IsList() || len(q[5].Items) != 3
	}
	if !bad {
		for _, part := range q[5].Items {
			bad = bad || !part.IsList()
		}
	}
	if bad {
		return nil, errors.New("unsupported BiA ranking selection")
	}
	return EmptyTable(q[0]), nil
}

// EmptyTable is the type-1 ranking reply with no rows.
func EmptyTable(appID gs.Value) []gs.Value {
	return []gs.Value{gs.S("1"), gs.L(appID, gs.S("0"), gs.L(), gs.L())}
}

func validName(name string) bool {
	return name != "" && len(name) <= 32 && utf8.ValidString(name)
}

// RoomStats reports only the Protected setting: the session info's map and match-type fields are
// not located yet (docs/games/bia/network.md#stats).
func (c *LobbyCodec) RoomStats(room *lobby.Room) lobby.RoomStats {
	return lobby.RoomStats{Attributes: map[string]any{"password_protected": room.Password != ""}}
}
