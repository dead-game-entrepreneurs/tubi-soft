// Package r6 is the Rainbow Six 3 (PS2, SLUS-20883) title: sign-in,
// discovery, ranking, the parent lobby, lobby-created rooms and matches whose
// results feed Tubisoft's own Elo ladder (ladder.go), and the adaptive peer
// relay (relaycodec.go).
//
// Addresses refer to the expanded multiplayer image (MP.SOZ inflated to
// 0x00100000; GP 0x0065cf70). See docs/games/r6/network.md for the
// evidence and the remaining gaps. The title is experimental and opt-in.
// Two retail clients have created and joined lobby rooms (operations 12 and
// 24), played rounds whose results feed the ladder, and used friends,
// messages, the ignore list and the profile country. Remaining gaps: only
// two-player games have been tested, the DEDICATE sign-in stages are
// untraced, and the lobby player count is not pushed live.
package r6

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"unicode/utf8"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/friends"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/match"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/proxy"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/router"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/title"
)

var Info = game.Info{
	Slug: "r6", Product: "RAINBOWSIX3PS2US", DisplayName: "Rainbow Six 3",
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

// RoomNoticeSubtypes: senders 0x00419440 (34), 0x00419270 (35), 0x004184b0
// (44), 0x00418320 (45) and 0x00418640 (70) each send only the room ID. The
// host sends 34 about three seconds after creating a room, while its match
// loads; 44 follows operation 62 (0x00402100) and the round-end handler
// 0x00475e50 sends 70 (0x004020c0) and, from the owner, 45 (0x00402860).
// Only 45 has a completion reader (dispatcher 0x0040e470 -> 0x00424410).
var RoomNoticeSubtypes = []int{34, 35, 44, 45, 70}

// Languages are the codes login state machine 0x00541c70 selects. Its two
// branches use "ge" (0x005129a8) and "de" (0x00542dd4) respectively for German.
var Languages = map[string]bool{"en": true, "ge": true, "de": true, "fr": true, "es": true, "it": true}

// Definition composes R6: router notices, the proxy's ranking service
// answered from the stored ladder, the full friends service with the
// profile country, the lobby's parent lobby, lobby-created rooms and member
// announcements, and matches rated on the ladder. env.Store must implement
// storage.R6Ladders.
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
				// Game rooms have non-positive IDs: member callbacks
				// 0x004034a0/0x00403220 count players (entry +0xcc, shown as
				// the list's current players) and set the in-room state only
				// for IDs <= 0, and the group-change callback 0x00401dd0
				// files IDs <= 0 as games.
				NegativeRoomIDs: true,
				// The GAME_STARTED callback (0x00402520, via reader
				// 0x004168e0) is empty, so it is sent to nobody.
				NoGameStarted: true, NoOwnerGameStarted: true,
				RoomNoticeSubtypes: RoomNoticeSubtypes},
			Match: &match.Options{Codec: MatchCodec{}, Ladder: ladder},
			// Adaptive: operation 34 reports a working join; a host that
			// fails is relayed through the lease its sign-in NAT proof holds
			// (network.md#connectivity).
			Connectivity: title.Connectivity{Relay: RelayCodec{}, Adaptive: &Adaptive},
		}, nil
	}}
}

// notices answers 0xde. 0x00410aa0 sends it with one language string. Reader
// 0x00411f80 requires a nested list at field 1 holding two strings, each
// bounded to a 0x201-byte buffer. The game lists them as "Latest News" items
// 1 and 2 (retail run 22 showed both numbers with empty text).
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

// Registration ports lobby operation 12, sender 0x00417dd0: parent ID, room
// name, product, three u16 values, game data, password, two version strings
// and additional data. Caller 0x00404080 passes the new room's group type
// (its entry +0x00, 5 in retail), the player limit (entry +0xc8, shown as
// the list's maximum) and a constant 0 (spectators, entry +0xd0). The
// launcher 0xd5 path (0x00453ca0) is not used by the retail Create Game menu.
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

// RoomNoticeReply: reader 0x00424410 reads ["38", ["45", [number]]] and
// callback slot +0x4c (0x004027e0) completes the owner's end-of-round request
// state (+0x15c), which 0x00402860 left pending.
func (c *LobbyCodec) RoomNoticeReply(room *lobby.Room, subtype int) []gs.Value {
	if subtype == 45 {
		return []gs.Value{gs.S("38"), gs.L(gs.S("45"), gs.L(gs.S(room.IDString())))}
	}
	return nil
}

// emulatedNet is PCSX2's Sockets backend address range: every emulated PS2 is
// 192.0.2.100 (documentation range), never a reachable LAN address.
var emulatedNet = netip.MustParsePrefix("192.0.2.0/24")

// RoomUpdate ports the owner-only room operations issued through 0x0042a1d0.
// Their readers (15: 0x0041f1e0, 17: 0x0041c0a0, 30: 0x0041e8c0, 31:
// 0x0041e420, 33: 0x0041f680) each check the envelope and read only the
// room ID.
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

// LobbyMemberEvent: reader 0x004237f0 (operation 50) -> callback 0x004034a0
// takes a name, a flag character, one group ID, two address strings, binary
// player data and a u16. The callback files the member with that group and
// the connection's lobby server ID. Match-list filler 0x004e1ea0 hides a
// player-hosted game (game data +0x48 nonzero) unless 0x00401720 finds its
// owner among the members with the room's ID. With 24 bytes of data (IPv4 +
// port, from 0x004013a0) a room owner sends "PERMIT PING" (0x0050e2a0) to the
// member's game socket.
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

// ParentLobby: folder reader 0x00416f00 consumes 14 fields: u32 ID, name
// (33), four numbers, u32, strings of 16/132/99 bytes, binary data, then
// three numbers. The 20-field child-game reader is 0x00416c20. Its last three
// numbers line up with the child record's fields 11-13, so field 13 carries
// the players in the lobby (field 12 the limit). Member events (0x004034a0)
// count only games (IDs <= 0), so the lobby list shows this number as sent.
// Updates (operation 54, 0x00421cd0) go to callback slot +0x24, which R6
// never registers: the count changes when the list is fetched again.
func (c *LobbyCodec) ParentLobby(players int) ([]gs.Value, error) {
	return []gs.Value{gs.S("0"), gs.S(c.Info.DisplayName), gs.S("1"), gs.S("1"), gs.S("0"), gs.S("0"), gs.S("1"),
		gs.S(""), gs.S(""), gs.S(c.Info.Product), gs.B(nil), gs.S("0"), gs.S("8"), gs.S(strconv.Itoa(players))}, nil
}

// JoinParentLobby: sender 0x004177e0 issues operation 23 through 0x0042a1d0
// with group ID, password and a numeric option. Completion reader 0x0041a730
// checks the operation-23 envelope, then reads the group ID and an optional
// string (default empty) from the nested list.
func (c *LobbyCodec) JoinParentLobby(fields []gs.Value) ([]gs.Value, error) {
	if len(fields) != 3 || !game.AllStrings(fields) || !fields[0].Is("1") || !fields[1].Is("") {
		return nil, errors.New("unsupported R6 parent lobby join")
	}
	if _, err := game.Unsigned(fields[2], 32); err != nil {
		return nil, err
	}
	return game.Strs("1", ""), nil
}

// ParentPlayerInfo: game function 0x004013a0 publishes 0x18 bytes from its
// GS player record (via 0x0040b4a0 -> 0x00419980, operation 42) after
// joining the parent and marks completion at offset 0x184. Reader 0x00421710
// only checks the operation-42 success envelope.
func (c *LobbyCodec) ParentPlayerInfo(fields []gs.Value) ([]byte, error) {
	if len(fields) != 1 || !fields[0].IsBinary() || len(fields[0].Bytes) != 24 {
		return nil, errors.New("invalid R6 parent player data")
	}
	return fields[0].Bytes, nil
}

// MatchCodec is R6's match events.
type MatchCodec struct{}

// MatchStartedEvent: reader 0x0041e1b0 (operation 62) -> callback 0x00402320
// takes the room ID and match ID. The callback stores the match ID (+0x10c)
// and sets the flag (+0x18d) that end-of-match handler 0x00400520 requires
// before it submits operation 30. The owner's operation 17 (0x00402990)
// clears that flag, so every member needs this event per match.
func (MatchCodec) MatchStartedEvent(room *lobby.Room, matchID int) ([]gs.Value, error) {
	return []gs.Value{gs.S("62"), gs.L(gs.S(room.IDString()), gs.S(strconv.Itoa(matchID)))}, nil
}

// MatchResultsEvent builds pushed operation 71 (reader 0x00426040 -> callback
// slot +0xb4, 0x00400c40): [match ID, result, [[name, [values]], ...]]. The
// callback ignores a match ID other than the one from operation 62 (+0x10c),
// keeps the records (+0x200), copies the first 12 values (0x30 bytes,
// whatever the count) into the player's statistics (+0x1c8 entry +0x24,
// 0x00400e10) and completes the results request (+0x17c). Value 0 is added
// to the player's level for the room's ladder (+0x1f8), clamped to 0-15. The
// scoreboard row filler 0x00478590 shows value 3 (0x00400300, KILLS, the
// operative column in retail run 19) and value 1 (0x00400410, RATING);
// 0x003f63b0 picks the player with the highest value 3. The values follow
// the ladder columns after GLOBAL_RANK and ALIAS (table 0x0058f4c0): LEVEL,
// RATING, FRAGSCORE, KILLS, DEATHS, RATIO, TEAMKILLS, ROUND, TEAMROUND,
// TEAMWIN, TEAMRATIO, TIMEPLAYED. LEVEL and RATING carry this match's
// changes from the ladder; the per-match ratios are 0.
//
// changes is nil or the Changes that Ladder.Provisional or Ladder.Record
// returned.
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

// DefaultRanking validates operation 1 and answers it without stored
// results. Serializer 0x004379d0 builds it with a six-field query:
// application ID, product (copied by 0x00427d30), two unsigned ladder/table
// values, [selection type 0-3, values] and three column/sort/filter lists.
// Selection setters: type 1 [alias, count] (0x00427910), type 2 [aliases]
// (0x00427a00), type 3 [start, count] (0x00427b20). The transport envelope
// is the shared SDK form.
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
	if selection.Is("2") && len(columns) > 0 {
		// Sign-in callback 0x00485940 accepts an empty table as native status
		// -10 only for the type-1 "around player" and type-3 top list
		// queries. The three type-2 self queries (0x00485f50, columns ALIAS
		// and LEVEL) must parse a row in 0x00485250, otherwise the LADDER
		// stage of 0x00541c70 fails ("service not available").
		bad := len(values) == 0 || len(values) > 16 || len(columns) > 32
		for _, v := range values {
			n, ok := encodedLen(v.Text)
			bad = bad || !v.IsString() || !ok || n == 0 || n >= 0x81
		}
		seen := map[string]bool{}
		for _, c := range columns {
			n, ok := encodedLen(c.Text)
			bad = bad || !c.IsString() || !ok || n == 0 || n >= 0x21 || seen[c.Text]
			seen[c.Text] = true
		}
		if bad {
			return nil, errors.New("unsupported R6 ranking player selection")
		}
		// Deserializer 0x0043d330: version "1", then [query ID, total, columns
		// as [field, name] pairs, rows of strings]. Field lookup (0x0043d190)
		// uses the first string; both carry the name. Without stored results
		// every non-alias field is an unranked 0.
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
