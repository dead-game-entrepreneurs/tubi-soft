// Package r6 is the experimental Rainbow Six 3 (PS2, SLUS-20883) title: lobby rooms, Elo-rated
// matches and the adaptive relay. Addresses are in expanded MP.SOZ; see docs/games/r6/network.md.
package r6

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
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

var Info = game.Info{
	Slug: "r6", Name: "Tom Clancy's Rainbow Six 3", Platform: "PS2", Product: "RAINBOWSIX3PS2US", DisplayName: "Rainbow Six 3",
	// Setup 0x003ff3d0: product, SDK version "RSPS21.0", game version "1.0".
	GameVersion: "1.0", SDKVersion: "RSPS21.0", DefaultPorts: [3]int{30020, 30021, 30022},
	RelayPool: [2]int{32200, 32299},
	News: [2]string{
		"Welcome to Tubisoft, a community revival of the Rainbow Six 3 online service.",
		"Ladder ratings use Tubisoft's own Elo system, not Ubisoft's original formula.",
	},
	// Reader 0x003ff9c0 looks up keys in [Servers] (GP-0x7880) and reads
	// RouterLauncherPortN separately, defaulting to 40005.
	BootstrapSection: "Servers",
	BootstrapKeys:    []string{"RouterIP0", "RouterPort0", "RouterLauncherPort0", "NATServerIP0", "NATServerPort0"},
}

// ProxyServices is the proxy directory: the ranking service.
var ProxyServices = []string{"ladderquery"}

// RoomNoticeSubtypes are the one-way room reports that carry only the room ID; only 45 has a
// completion reader. See docs/games/r6/network.md#creating-a-game-lobby-operation-12.
var RoomNoticeSubtypes = []int{34, 35, 44, 45, 70}

// Languages are the codes login state machine 0x00541c70 selects. Its two
// branches use "ge" (0x005129a8) and "de" (0x00542dd4) respectively for German.
var Languages = map[string]bool{"en": true, "ge": true, "de": true, "fr": true, "es": true, "it": true}

// Definition composes R6's router, ladder-backed proxy, friends, lobby, match and relay services;
// env.Store must implement storage.R6Ladders. See docs/games/r6/network.md#implemented-profile.
func Definition() title.Definition {
	return title.Definition{Info: Info, Build: func(env title.Env) (title.Services, error) {
		store, ok := env.Store.(storage.R6Ladders)
		if !ok {
			return title.Services{}, fmt.Errorf("r6: store %T does not keep R6 ladders", env.Store)
		}
		ladder := NewLadder(store)
		product := env.Info.Product
		return title.Services{
			Router: router.Options{Notices: notices(env.Info.News)},
			Proxy: &proxy.Options{Services: ProxyServices, SDKVersion: env.Info.SDKVersion,
				Rankings: func(ctx context.Context, fields []gs.Value, _ string) ([]gs.Value, error) {
					return ladder.RankingTable(ctx, product, fields)
				}},
			// Encrypted 0x62 is the personal-info update; only its country
			// is stored (ladder rows carry it as COUNTRY_ID).
			Friends: &friends.Options{Full: true, ProfileCountryUpdate: true},
			Lobby: &lobby.Options{Codec: NewLobbyCodec(env.Info), Discovery: true, Rooms: true, LobbyCreate: true,
				Members: true,
				// Game rooms have IDs <= 0: the member callbacks count players only for
				// those. See docs/games/r6/network.md#player-counts-and-joining.
				NegativeRoomIDs: true,
				// The GAME_STARTED callback (0x00402520, via reader
				// 0x004168e0) is empty, so it is sent to nobody.
				NoGameStarted: true, NoOwnerGameStarted: true,
				RoomNoticeSubtypes: RoomNoticeSubtypes},
			Match: &match.Options{Codec: MatchCodec{}, Ladder: ladder},
			// Adaptive: operation 34 reports a working join; a failed host is relayed through
			// its sign-in NAT proof's lease. See docs/games/r6/network.md#adaptive-route.
			Connectivity: title.Connectivity{Relay: RelayCodec{}, Adaptive: &Adaptive},
		}, nil
	}}
}

// notices answers 0xde (sender 0x00410aa0, reader 0x00411f80) with two strings, the game's
// "Latest News" items 1 and 2. See docs/games/r6/network.md#latest-news.
func notices(news [2]string) func([]gs.Value) ([]gs.Value, error) {
	return func(fields []gs.Value) ([]gs.Value, error) {
		if len(fields) != 1 || !fields[0].IsString() || !Languages[fields[0].Text] {
			return nil, errors.New("unsupported R6 notice language")
		}
		return game.Strs(news[0], news[1]), nil
	}
}

// LobbyCodec is R6's lobby codec: discovery, the parent lobby, operation-12
// rooms, owner room updates and reports, and member announcements.
type LobbyCodec struct {
	lobby.Base
	Info game.Info
}

func NewLobbyCodec(info game.Info) *LobbyCodec {
	c := &LobbyCodec{Base: lobby.Base{Slug: info.Slug}, Info: info}
	c.Bind(c)
	return c
}

// decimal ports _decimal: 1-10 ASCII digits, at most maximum.
func decimal(v gs.Value, maximum uint64) (uint64, error) {
	if !v.IsString() || len(v.Text) > 10 || !game.IsDecimal(v.Text) {
		return 0, errors.New("invalid R6 numeric field")
	}
	n, _ := strconv.ParseUint(v.Text, 10, 64)
	if n > maximum {
		return 0, errors.New("R6 numeric field out of range")
	}
	return n, nil
}

// encodedLen is len(text.encode()) for a wire string: Python decodes with
// surrogateescape, so text that is not UTF-8 fails to encode (a ValueError).
func encodedLen(text string) (int, bool) {
	return len(text), utf8.ValidString(text)
}

// Registration ports lobby operation 12 (sender 0x00417dd0): eleven values whose u16s are group
// type, player limit and 0. See docs/games/r6/network.md#creating-a-game-lobby-operation-12.
func (c *LobbyCodec) Registration(fields []gs.Value, peerIP string) (lobby.RoomSpec, error) {
	binary := [11]bool{6: true, 10: true}
	if len(fields) != len(binary) {
		return lobby.RoomSpec{}, errors.New("unsupported R6 room creation structure")
	}
	for i, v := range fields {
		if binary[i] && !v.IsBinary() || !binary[i] && !v.IsString() {
			return lobby.RoomSpec{}, errors.New("unsupported R6 room creation structure")
		}
	}
	parent, name, product, groupType, players, spectators := fields[0], fields[1], fields[2], fields[3], fields[4], fields[5]
	info, password, version, sdk, extra := fields[6], fields[7], fields[8], fields[9], fields[10]
	if !parent.Is("1") || !product.Is(c.Info.Product) {
		return lobby.RoomSpec{}, errors.New("unsupported R6 room parent or product")
	}
	if password.Text != "" {
		return lobby.RoomSpec{}, errors.New("password-protected room creation is not implemented")
	}
	for _, text := range []string{name.Text, version.Text, sdk.Text} {
		if n, ok := encodedLen(text); !ok || n > 32 {
			return lobby.RoomSpec{}, errors.New("invalid R6 room text field")
		}
	}
	if name.Text == "" {
		return lobby.RoomSpec{}, errors.New("invalid R6 room text field")
	}
	if n, err := decimal(groupType, 0xffff); err != nil {
		return lobby.RoomSpec{}, err
	} else if n < 1 {
		return lobby.RoomSpec{}, errors.New("invalid R6 room type")
	}
	if n, err := decimal(players, 0xffff); err != nil {
		return lobby.RoomSpec{}, err
	} else if n < 1 || n > 64 {
		return lobby.RoomSpec{}, errors.New("invalid R6 player limit")
	}
	if _, err := decimal(spectators, 0xffff); err != nil {
		return lobby.RoomSpec{}, err
	}
	if len(info.Bytes) > 16384 || len(extra.Bytes) > 16384 {
		return lobby.RoomSpec{}, errors.New("R6 room data exceeds local limit")
	}
	// The record's type is the creator's own (op-53 field 0 becomes the
	// entry's +0x00). The game port is learned from later room updates.
	return lobby.RoomSpec{
		Name: name.Text, Product: product.Text, GroupType: groupType.Text, ParentID: parent.Text, Flags: "0",
		MaxPlayers: players.Text, MaxSpectators: spectators.Text, Info: info.Bytes, AdditionalInfo: extra.Bytes,
		GamePort: "0", GameVersion: version.Text, SDKVersion: sdk.Text, LocalIP: peerIP,
	}, nil
}

// LobbyCreateResult (reader 0x0041ba60): room ID, text (empty on success) and
// the parent group ID, which 0x004284f0 uses to file the new child.
func (c *LobbyCodec) LobbyCreateResult(room *lobby.Room) ([]gs.Value, error) {
	return game.Strs(room.IDString(), "", room.ParentID), nil
}

// RoomJoinResult (reader 0x0041ab90): the room ID and a text field.
func (c *LobbyCodec) RoomJoinResult(room *lobby.Room) ([]gs.Value, error) {
	return game.Strs(room.IDString(), ""), nil
}

func (c *LobbyCodec) GroupFlags(flags string) (string, error) { return flags, nil }

func (c *LobbyCodec) RoomNotice(room *lobby.Room, _ int, values []gs.Value) error {
	if !game.StringsEqual(values, room.IDString()) {
		return errors.New("R6 room report does not name the joined room")
	}
	return nil
}

// RoomNoticeReply completes the owner's round-end operation 45 (reader 0x00424410, callback
// 0x004027e0). See docs/games/r6/network.md#match-start-and-results.
func (c *LobbyCodec) RoomNoticeReply(room *lobby.Room, subtype int) []gs.Value {
	if subtype == 45 {
		return []gs.Value{gs.S("38"), gs.L(gs.S("45"), gs.L(gs.S(room.IDString())))}
	}
	return nil
}

// emulatedNet is PCSX2's Sockets backend address range: every emulated PS2 is
// 192.0.2.100 (documentation range), never a reachable LAN address.
var emulatedNet = netip.MustParsePrefix("192.0.2.0/24")

// RoomUpdate ports owner-only room operations 15, 17, 30, 31 and 33 (via 0x0042a1d0); each reader
// reads only the room ID. See docs/games/r6/network.md#creating-a-game-lobby-operation-12.
func (c *LobbyCodec) RoomUpdate(room *lobby.Room, subtype int, values []gs.Value) ([]gs.Value, error) {
	if len(values) == 0 || !values[0].Is(room.IDString()) {
		return nil, errors.New("R6 room update does not name the owner's room")
	}
	switch subtype {
	case 33:
		// Sender 0x00418f70: room ID, binary, number, address string.
		if len(values) != 4 || !values[1].IsBinary() || len(values[1].Bytes) > 16384 || !values[3].IsString() {
			return nil, errors.New("unsupported R6 room address update")
		}
		port, err := decimal(values[2], 0xffff)
		if err != nil {
			return nil, err
		}
		if port != 0 {
			room.GamePort = strconv.FormatUint(port, 10)
		}
		if local, err := netip.ParseAddr(values[3].Text); err == nil && local.Is4() &&
			!local.IsUnspecified() && !local.IsMulticast() && !local.IsLoopback() && !emulatedNet.Contains(local) {
			room.LocalIP = local.String()
		}
	case 31:
		// Sender 0x004189d0 replaces the advertised game data.
		var first []byte
		found := false
		for _, v := range values[1:] {
			if !v.IsBinary() {
				continue
			}
			if len(v.Bytes) > 16384 {
				return nil, errors.New("R6 room data exceeds local limit")
			}
			if !found {
				first, found = v.Bytes, true
			}
		}
		if found {
			room.Info = first
		}
	case 17:
		if len(values) != 2 {
			return nil, errors.New("unsupported R6 room state update")
		}
		if _, err := decimal(values[1], 0xffffffff); err != nil {
			return nil, err
		}
	default:
		if len(values) != 1 {
			return nil, errors.New("unsupported R6 room update")
		}
	}
	return game.Strs(room.IDString()), nil
}

// LobbyMemberEvent builds operation 50 (reader 0x004237f0 -> 0x004034a0); a player-hosted game is
// listed only once its owner is a member. See docs/games/r6/network.md#listing-a-hosted-game.
func (c *LobbyCodec) LobbyMemberEvent(member *lobby.LobbyMember) ([]gs.Value, error) {
	local := member.LocalAddress
	if local == "" {
		local = member.Address
	}
	return []gs.Value{gs.S("50"), gs.L(gs.S(member.Name), gs.S("0"), gs.S(member.Group), gs.S(member.Address),
		gs.S(local), gs.B(member.Info), gs.S("0"))}, nil
}

// LobbyMemberLeft: reader 0x00423ea0 (operation 51) takes the name (32 bytes
// max) and group ID.
func (c *LobbyCodec) LobbyMemberLeft(member *lobby.LobbyMember) ([]gs.Value, error) {
	return []gs.Value{gs.S("51"), gs.L(gs.S(member.Name), gs.S(member.Group))}, nil
}

// DiscoveryLogin: 0x00417500 sends 0xd1 ["21", [product]].
func (c *LobbyCodec) DiscoveryLogin(fields []gs.Value) error {
	if !game.StringsEqual(fields, c.Info.Product) {
		return errors.New("unsupported R6 discovery product")
	}
	return nil
}

// ParentLobby is the 14-field folder record (reader 0x00416f00); field 13 is the lobby's player
// count, shown only as fetched. See docs/games/r6/network.md#lobby-player-count.
func (c *LobbyCodec) ParentLobby(players int) ([]gs.Value, error) {
	return []gs.Value{gs.S("0"), gs.S(c.Info.DisplayName), gs.S("1"), gs.S("1"), gs.S("0"), gs.S("0"), gs.S("1"),
		gs.S(""), gs.S(""), gs.S(c.Info.Product), gs.B(nil), gs.S("0"), gs.S("8"), gs.S(strconv.Itoa(players))}, nil
}

// JoinParentLobby answers operation 23 (sender 0x004177e0; reader 0x0041a730 reads the group ID
// and an optional string). See docs/games/r6/network.md#entering-the-parent-lobby.
func (c *LobbyCodec) JoinParentLobby(fields []gs.Value) ([]gs.Value, error) {
	if len(fields) != 3 || !game.AllStrings(fields) || !fields[0].Is("1") || !fields[1].Is("") {
		return nil, errors.New("unsupported R6 parent lobby join")
	}
	if _, err := game.Unsigned(fields[2], 32); err != nil {
		return nil, err
	}
	return game.Strs("1", ""), nil
}

// ParentPlayerInfo reads operation 42's 24-byte player record (0x004013a0 -> 0x00419980; reader
// 0x00421710 checks only the envelope). See docs/games/r6/network.md#entering-the-parent-lobby.
func (c *LobbyCodec) ParentPlayerInfo(fields []gs.Value) ([]byte, error) {
	if len(fields) != 1 || !fields[0].IsBinary() || len(fields[0].Bytes) != 24 {
		return nil, errors.New("invalid R6 parent player data")
	}
	return fields[0].Bytes, nil
}

// MatchCodec is R6's match events.
type MatchCodec struct{}

// MatchStartedEvent builds operation 62 (reader 0x0041e1b0 -> 0x00402320), which every member
// needs per match before it submits results. See docs/games/r6/network.md#match-start-and-results.
func (MatchCodec) MatchStartedEvent(room *lobby.Room, matchID int) ([]gs.Value, error) {
	return []gs.Value{gs.S("62"), gs.L(gs.S(room.IDString()), gs.S(strconv.Itoa(matchID)))}, nil
}

// MatchResultsEvent builds operation 71 (reader 0x00426040); changes is nil or the Changes from
// Ladder.Provisional or Ladder.Record. See docs/games/r6/network.md#match-start-and-results.
func (MatchCodec) MatchResultsEvent(matchID string, entries []gs.Value, mode gs.Value, changes any) ([]gs.Value, error) {
	if _, err := decimal(gs.S(matchID), 0xffffffff); err != nil {
		return nil, err
	}
	var byKey Changes
	switch c := changes.(type) {
	case nil:
	case Changes:
		byKey = c
	default:
		return nil, fmt.Errorf("unexpected R6 ladder changes %T", changes)
	}
	players, err := Summarize(entries, mode)
	if err != nil {
		return nil, err
	}
	records := make([]gs.Value, 0, len(players))
	for _, pl := range players {
		change := byKey[storage.Fold(pl.Name)]
		values := []int{change.Level, change.Rating, pl.FragScore, pl.Kills, pl.Deaths, 0, pl.TeamKills,
			pl.Rounds, pl.TeamRounds, pl.TeamWins, 0, pl.Seconds}
		texts := make([]gs.Value, len(values))
		for i, v := range values {
			texts[i] = gs.S(strconv.Itoa(v))
		}
		records = append(records, gs.L(gs.S(pl.Name), gs.L(texts...)))
	}
	return []gs.Value{gs.S("71"), gs.L(gs.S(matchID), gs.S("38"), gs.L(records...))}, nil
}

// DefaultRanking validates operation 1 (serializer 0x004379d0) and answers it without stored
// results. See docs/games/r6/network.md#ladder-stage-requirements.
func DefaultRanking(product string, fields []gs.Value) ([]gs.Value, error) {
	if len(fields) != 2 || !fields[0].Is("1") || !fields[1].IsList() || len(fields[1].Items) != 6 {
		return nil, errors.New("unsupported R6 ranking request")
	}
	query := fields[1].Items
	for _, i := range []int{0, 2, 3} {
		if _, err := game.Unsigned(query[i], 32); err != nil {
			return nil, err
		}
	}
	bad := !query[1].Is(product) || !query[4].IsList() || len(query[4].Items) != 2
	if !bad {
		selection, err := game.Unsigned(query[4].Items[0], 32)
		if err != nil {
			return nil, err
		}
		bad = selection > 3 || !query[4].Items[1].IsList() || !query[5].IsList() || len(query[5].Items) != 3
	}
	if !bad {
		for _, part := range query[5].Items {
			bad = bad || !part.IsList()
		}
	}
	if bad {
		return nil, errors.New("unsupported R6 ranking selection")
	}
	selection, values := query[4].Items[0], query[4].Items[1].Items
	columns := query[5].Items[0].Items
	if selection.Is("2") {
		bad := len(values) == 0 || len(values) > 16
		for _, v := range values {
			n, ok := encodedLen(v.Text)
			bad = bad || !v.IsString() || !ok || n == 0 || n >= 0x81
		}
		if bad {
			return nil, errors.New("unsupported R6 ranking player selection")
		}
	}
	if selection.Is("2") && len(columns) > 0 {
		// Sign-in's type-2 self queries (0x00485f50) must parse a row in 0x00485250, or the
		// LADDER stage fails. See docs/games/r6/network.md#ladder-stage-requirements.
		bad := len(columns) > 32
		seen := map[string]bool{}
		for _, c := range columns {
			n, ok := encodedLen(c.Text)
			bad = bad || !c.IsString() || !ok || n == 0 || n >= 0x21 || seen[c.Text]
			seen[c.Text] = true
		}
		if bad {
			return nil, errors.New("unsupported R6 ranking player selection")
		}
		// Rows for deserializer 0x0043d330, one per alias, every cell but ALIAS an unranked 0.
		// See docs/games/r6/network.md#ladder-stage-requirements.
		rows := make([]gs.Value, len(values))
		for i, alias := range values {
			cells := make([]gs.Value, len(columns))
			for j, c := range columns {
				cells[j] = gs.S("0")
				if c.Text == "ALIAS" {
					cells[j] = alias
				}
			}
			rows[i] = gs.L(cells...)
		}
		return []gs.Value{gs.S("1"), gs.L(query[0], gs.S(strconv.Itoa(len(rows))), columnPairs(textsOf(columns)), gs.L(rows...))}, nil
	}
	// No ranking records: the empty table keeps the application's own query
	// ID; 0x00485940 maps it to the native unranked status.
	return emptyTable(query[0]), nil
}

func emptyTable(queryID gs.Value) []gs.Value {
	return []gs.Value{gs.S("1"), gs.L(queryID, gs.S("0"), gs.L(), gs.L())}
}

func textsOf(values []gs.Value) []string {
	out := make([]string, len(values))
	for i, v := range values {
		out[i] = v.Text
	}
	return out
}

func columnPairs(columns []string) gs.Value {
	pairs := make([]gs.Value, len(columns))
	for i, c := range columns {
		pairs[i] = gs.L(gs.S(c), gs.S(c))
	}
	return gs.L(pairs...)
}

// r6Modes are the owner's operation-17 states (docs/games/r6/network.md#stats).
var r6Modes = map[string]string{"1": "Survival", "2": "Team Survival", "3": "Sharpshooter"}

// RoomStats names the game mode of the room's latest round; the map is not on the wire.
func (c *LobbyCodec) RoomStats(room *lobby.Room) lobby.RoomStats {
	n, err := strconv.ParseUint(room.RoundState, 10, 32)
	if err != nil || !game.IsDecimal(room.RoundState) {
		return lobby.RoomStats{}
	}
	state := strconv.FormatUint(n, 10)
	if name := r6Modes[state]; name != "" {
		return lobby.RoomStats{GameType: name}
	}
	return lobby.RoomStats{GameType: "mode " + state}
}
