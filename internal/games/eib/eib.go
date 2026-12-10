// Package eib is Brothers in Arms: Earned in Blood (SLUS-21310), built on internal/games/bia.
// Addresses refer to MP.SOZ; see docs/games/eib/network.md.
package eib

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/dead-game-entrepreneurs/tubi-soft/internal/game"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/games/bia"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/service/match"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/storage"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/title"
)

// Result kinds.
const (
	Versus   = "versus"
	Skirmish = "skirmish"
)

// SkirmishLimits bound SubmitMatchResults' (0x004f4af0) eleven skirmish values by field ID, to the
// ranges retail runs 6-9 reported. See docs/games/eib/network.md#retail-runs.
var SkirmishLimits = []bia.Limit{
	{-1, 9},      // 0 WIN_STATUS_SKR: 1 for a completed round
	{0, 255},     // 1 MAP_ID_SKR
	{0, 255},     // 2 SIDE_SKR: 0 Allies
	{0, 9_999},   // 3 KILLS_SKR
	{-1, 999},    // 4 OBJECTIVES_SKR
	{0, 99},      // 5 SURVIVORS_SKR
	{0, 86_400},  // 6 TIME_SKR: seconds survived
	{0, 999_999}, // 7 HITS_SKR
	{0, 999_999}, // 8 FIRED_SKR
	{0, 9_999},   // 9 DEF_KILLS_SKR
	{0, 999},     // 10 MAPS_REACHED_SKR
}

// Mission types by (game mode - 1) / 10, the order SubmitMatchResults and the
// ladder request (0x004fb3d0) branch in.
const (
	Objective = iota
	TimedAssault
	Defense
	TourOfDuty
)

// MaxMapID is the last game mode with its own board.
const MaxMapID = 40

func MissionType(gameMode int) int { return (gameMode - 1) / 10 }

// Parent lobbies by group ID: name and lobby type (record field 11, read by
// NewLobby 0x004fdb80). Retail run 2 listed type 0 as Adversarial.
var lobbies = map[string][2]string{"1": {"Earned in Blood", "0"}, "2": {"Earned in Blood Skirmish", "1"}}

var lobbyIDs = []string{"1", "2"}

var Info = game.Info{
	Slug: "eib", Name: "Brothers in Arms: Earned in Blood", Platform: "PS2", Product: "BIAEIBPS2US", DisplayName: "Earned in Blood",
	// Pointer table 0x0061df50: product (0x006642e8), SDK version
	// (0x006642f8) and game version (0x00664308).
	GameVersion: "1.0", SDKVersion: "BIAEIBPS2US1.0", DefaultPorts: [3]int{30050, 30051, 30052},
	RelayPool: [2]int{32500, 32599},
	News: [2]string{"Welcome to Tubisoft, a community revival of the Brothers in Arms: Earned in Blood online service.",
		"Earned in Blood online play on Tubisoft is still in development."},
	// Reader 0x004bca20 also reads IRCIP%d and IRCPort%d; without them the
	// Tick (0x004ed060) never connects to chat (retail runs 1-12).
	BootstrapSection: "Servers", ChatPort: 30053,
	BootstrapKeys: []string{"RouterIP0", "RouterPort0", "RouterLauncherPort0", "NATServerIP0", "NATServerPort0",
		"IRCIP0", "IRCPort0"},
}

// Definition is bia.Services with Earned in Blood's codecs, ladders, account refusals, chat IDs and
// chat server; a nil env.Store runs without ladders. See docs/games/eib/network.md#library-layout.
func Definition() title.Definition {
	return title.Definition{Info: Info, Build: func(env title.Env) (title.Services, error) {
		var ladder *Ladder
		if env.Store != nil {
			store, ok := env.Store.(storage.BIALadders)
			if !ok {
				return title.Services{}, errors.New("eib: the store does not keep Brothers in Arms ladders")
			}
			ladder = NewLadder(store)
		}
		var matchLadder match.Ladder
		product := env.Info.Product
		rankings := func(_ context.Context, fields []gs.Value, _ string) ([]gs.Value, error) {
			return bia.DefaultRanking(product, fields)
		}
		if ladder != nil {
			matchLadder = ladder
			rankings = func(ctx context.Context, fields []gs.Value, _ string) ([]gs.Value, error) {
				return RankingTable(ctx, product, ladder, fields)
			}
		}
		svcs := bia.Services(env.Info, NewLobbyCodec(env.Info), MatchCodec{}, matchLadder, rankings)
		svcs.Router.AccountFailure = AccountFailure
		svcs.Friends.PlayerInfoID = ChatID
		svcs.Chat = true
		return svcs, nil
	}}
}

// LobbyCodec embeds Road to Hill 30's and overrides what Earned in Blood
// changes: two parent lobbies and the refresh flags.
type LobbyCodec struct {
	*bia.LobbyCodec
}

// NewLobbyCodec builds the codec and binds Road to Hill 30's hooks to it.
func NewLobbyCodec(info game.Info) *LobbyCodec {
	c := &LobbyCodec{bia.NewLobbyCodec(info)}
	c.Bind(c)
	return c
}

func (c *LobbyCodec) LobbyIDs() []string { return append([]string(nil), lobbyIDs...) }

// AccountFailure is GSFAIL with a four-byte reason (callback 0x004fc2c0): 1 name exists, 3 name not
// allowed, 11 password not allowed. See docs/games/eib/network.md#account-creation-retail-run-1.
func AccountFailure(messageType int, reason string) []gs.Value {
	codes := map[string]byte{"duplicate": 1, "username": 3, "password": 11}
	code, ok := codes[reason]
	if messageType != 1 || !ok {
		return nil
	}
	return []gs.Value{gs.B([]byte{byte(messageType)}), gs.L(gs.B([]byte{code, 0, 0, 0}))}
}

// ChatID is the IRCID (player-info field 0, copied in 10 bytes by 0x004fba00): "p" and eight
// base-32 characters of the name's hash. See docs/games/eib/network.md#sign-in.
func ChatID(name string) string {
	digest := sha256.Sum256([]byte(storage.Fold(name)))
	return "p" + strings.ToLower(base32.StdEncoding.EncodeToString(digest[:5]))
}

// GroupRefreshFlags echoes the request's 0x40 (the lobby's own record,
// handler 0x004d0cc0) and 0x100 (its rooms); retail run 10.
func (c *LobbyCodec) GroupRefreshFlags(values []gs.Value) (string, error) {
	flags := uint64(0x100)
	if len(values) > 1 {
		n, err := bia.Decimal(values[1], 0xffffffff)
		if err != nil {
			return "", err
		}
		flags = n
	}
	if flags&0x140 == 0 {
		return "256", nil
	}
	return strconv.FormatUint(flags&0x140, 10), nil
}

// LobbyRecord is Road to Hill 30's record with the lobby's name, ID and type.
func (c *LobbyCodec) LobbyRecord(lobby string, players int) ([]gs.Value, error) {
	meta, ok := lobbies[lobby]
	if !ok {
		return nil, fmt.Errorf("eib: unknown parent lobby")
	}
	record, err := c.ParentLobby(players)
	if err != nil {
		return nil, err
	}
	record[1], record[2], record[11] = gs.S(meta[0]), gs.S(lobby), gs.S(meta[1])
	return record, nil
}

// Summarize validates operation 30 entries: Versus with eight values or Skirmish with eleven on one
// map; another shape is unsupported (the match service logs it).
func Summarize(entries []gs.Value) (string, []bia.Player, error) {
	lengths := map[int]bool{}
	for _, e := range entries {
		if e.IsList() && len(e.Items) == 5 && e.Items[4].IsList() {
			lengths[len(e.Items[4].Items)] = true
		}
	}
	versus := len(bia.ResultLimits)
	switch {
	case len(lengths) == 0 || (len(lengths) == 1 && lengths[versus]):
		players, err := bia.Summarize(entries, bia.ResultLimits)
		return Versus, players, err
	case len(lengths) == 1 && lengths[len(SkirmishLimits)]:
		players, err := bia.Summarize(entries, SkirmishLimits)
		if err != nil {
			return Skirmish, nil, err
		}
		for _, player := range players {
			if player.Values[1] != players[0].Values[1] {
				return Skirmish, nil, errors.New("EiB skirmish results name more than one map")
			}
		}
		return Skirmish, players, nil
	}
	return "", nil, game.Unsupported("eib", "match result shape")
}

// MatchCodec is Road to Hill 30's match events with Earned in Blood's
// results.
type MatchCodec struct{ bia.MatchCodec }

// MatchResultsEvent sends operation 71 (0x00500440): thirteen versus values per player for game
// mode 0, else twelve skirmish values. See docs/games/eib/network.md#match-results.
func (MatchCodec) MatchResultsEvent(matchID string, entries []gs.Value, mode gs.Value, changes any) ([]gs.Value, error) {
	if _, err := bia.Decimal(gs.S(matchID), 0xffffffff); err != nil {
		return nil, err
	}
	kind, players, err := Summarize(entries)
	if err != nil {
		return nil, err
	}
	if changes == nil {
		return nil, nil
	}
	values, ok := changes.(map[string][]int64)
	if !ok {
		return nil, fmt.Errorf("eib: unexpected ladder changes %T", changes)
	}
	empty := bia.FinalValues(storage.BIACounters{})
	if kind == Skirmish {
		empty = make([]int64, len(SkirmishValues))
	}
	return bia.FinalResults(matchID, players, values, empty), nil
}

// eibLobbyTypes name the parent lobbies a room belongs to (retail runs 2 and 3).
var eibLobbyTypes = map[string]string{"1": "Adversarial", "2": "Skirmish"}

// eibMissionTypes are the skirmish mission types by MissionType.
var eibMissionTypes = [...]string{Objective: "Objective", TimedAssault: "Timed Assault", Defense: "Defense",
	TourOfDuty: "Tour of Duty"}

// RoomStats names the room's lobby type and, for a skirmish round, its game mode and mission
// type. See docs/games/eib/network.md#stats.
func (c *LobbyCodec) RoomStats(room *lobby.Room) lobby.RoomStats {
	out := c.LobbyCodec.RoomStats(room)
	out.GameType = eibLobbyTypes[room.ParentID]
	if room.ParentID == "2" && game.IsDecimal(room.RoundState) {
		if mode, err := strconv.Atoi(room.RoundState); err == nil && mode >= 1 && mode <= MaxMapID {
			out.Attributes["game_mode"] = mode
			out.Attributes["mission_type"] = eibMissionTypes[MissionType(mode)]
		}
	}
	return out
}
