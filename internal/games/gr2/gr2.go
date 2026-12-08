// Package gr2 is the Ghost Recon 2 adapter: bootstrap, shared authentication,
// parent-lobby discovery, the ladderquery proxy and, with a validated worker
// directory, joining a dedicated gameplay worker. See docs/games/gr2/network.md.
package gr2

import (
	"context"
	"errors"
	"slices"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/friends"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/proxy"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/router"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/title"
)

var Info = game.Info{
	Slug: "gr2", Product: "GHOSTRECON2PS2", DisplayName: "Ghost Recon 2", GameVersion: "1.0",
	SDKVersion: "GR2PS21.0", DefaultPorts: [3]int{30010, 30011, 30012},
	BootstrapSection: "Servers",
	BootstrapKeys:    []string{"RouterIP0", "RouterPort0", "RouterLauncherPort0", "NATServerIP0", "NATServerPort0"},
}

// WorkerStateSetting names the worker directory file. When it is set, GR2
// lists and joins the dedicated worker it advertises; otherwise GR2 is
// discovery-only.
const WorkerStateSetting = "TUBISOFT_GR2_WORKER_STATE"

// ProxyServices are the proxy directory's service names.
var ProxyServices = []string{"ladderquery"}

// Definition composes GR2: login notices, the ladderquery proxy (native
// rankings when the shared ladder is enabled), the default friends login and
// parent-lobby discovery, with dedicated worker rooms when WorkerStateSetting
// is configured.
func Definition() title.Definition {
	return title.Definition{Info: Info, Build: func(env title.Env) (title.Services, error) {
		path, _ := env.Getenv(WorkerStateSetting)
		rooms := path != ""
		info := env.Info
		opts := &lobby.Options{Codec: NewLobbyCodec(info, rooms), Discovery: true}
		if rooms {
			opts.Rooms = true
			opts.Dedicated = WorkerProvider(path, info)
			opts.IgnoreLateGameReports = true
		}
		rankings := func(_ context.Context, fields []gs.Value, _ string) ([]gs.Value, error) {
			return RankingTable(info, fields)
		}
		if env.Rankings != nil {
			store := Rankings(env.Rankings)
			rankings = func(ctx context.Context, fields []gs.Value, _ string) ([]gs.Value, error) {
				return StoreRankingTable(ctx, info, fields, store)
			}
		}
		return title.Services{
			Router: router.Options{Notices: func(fields []gs.Value) ([]gs.Value, error) { return LoginNotices(info, fields) }},
			Proxy:  &proxy.Options{Services: ProxyServices, SDKVersion: info.SDKVersion, Rankings: rankings},
			// The shared router answered friends login and the empty ignore
			// list for every title.
			Friends: &friends.Options{},
			Lobby:   opts,
			// Players connect out to the dedicated worker (docs/games/gr2).
			Connectivity: title.Connectivity{Dedicated: true},
		}, nil
	}}
}

// LobbyCodec is GR2's lobby codec. Without rooms (no worker directory) only
// the parent-lobby hooks are supported.
type LobbyCodec struct {
	lobby.Base
	Info  game.Info
	Rooms bool
}

var _ lobby.Codec = (*LobbyCodec)(nil)

func NewLobbyCodec(info game.Info, rooms bool) *LobbyCodec {
	c := &LobbyCodec{Base: lobby.Base{Slug: info.Slug}, Info: info, Rooms: rooms}
	c.Bind(c)
	return c
}

func (c *LobbyCodec) requireRooms() error {
	if !c.Rooms {
		return game.Unsupported(c.Info.Slug, "room operations")
	}
	return nil
}

func (c *LobbyCodec) GroupFlags(flags string) (string, error) {
	if err := c.requireRooms(); err != nil {
		return "", err
	}
	return flags, nil
}

// RoomJoinResult mirrors the parent-join reader (0x004d4860), including text.
func (c *LobbyCodec) RoomJoinResult(room *lobby.Room) ([]gs.Value, error) {
	if err := c.requireRooms(); err != nil {
		return nil, err
	}
	return game.Strs(room.IDString(), ""), nil
}

// GameStartedFields (0x004d9560): room ID, binary, u16 port, two addresses.
func (c *LobbyCodec) GameStartedFields(room *lobby.Room) ([]gs.Value, error) {
	if err := c.requireRooms(); err != nil {
		return nil, err
	}
	local := room.LocalIP
	if local == "" {
		local = room.PeerIP
	}
	return []gs.Value{gs.S("56"), gs.L(gs.S(room.IDString()), gs.B(nil), gs.S(room.GamePort), gs.S(room.PeerIP), gs.S(local))}, nil
}

// GameConnected (operation 34) has no completion; the GS session stays alive.
func (c *LobbyCodec) GameConnected(room *lobby.Room, fields []gs.Value) error {
	if err := c.requireRooms(); err != nil {
		return err
	}
	if !room.Dedicated || !game.StringsEqual(fields, room.IDString()) {
		return errors.New("invalid GR2 game-connected room")
	}
	return nil
}

// GameTransition (operation 70) marks a round boundary; it is not a leave.
func (c *LobbyCodec) GameTransition(room *lobby.Room, fields []gs.Value) error {
	if err := c.requireRooms(); err != nil {
		return err
	}
	if !room.Dedicated || !game.StringsEqual(fields, room.IDString()) {
		return errors.New("invalid GR2 game-transition room")
	}
	return nil
}

// ParentPlayerInfo is exactly 0x1c bytes from the player's GS record.
func (c *LobbyCodec) ParentPlayerInfo(fields []gs.Value) ([]byte, error) {
	if len(fields) != 1 || !fields[0].IsBinary() || len(fields[0].Bytes) != 28 {
		return nil, errors.New("invalid GR2 parent player data")
	}
	return fields[0].Bytes, nil
}

// JoinParentLobby: group ID, password and a numeric option (0x004d1610).
func (c *LobbyCodec) JoinParentLobby(fields []gs.Value) ([]gs.Value, error) {
	if len(fields) != 3 || !game.AllStrings(fields) || !fields[0].Is("1") || !fields[1].Is("") {
		return nil, errors.New("unsupported GR2 parent lobby join")
	}
	if _, err := game.Unsigned(fields[2], 32); err != nil {
		return nil, err
	}
	return game.Strs("1", ""), nil
}

func (c *LobbyCodec) DiscoveryLogin(fields []gs.Value) error {
	if !game.StringsEqual(fields, c.Info.Product) {
		return errors.New("unsupported GR2 discovery product")
	}
	return nil
}

// ParentLobby is the 14-field folder record read at 0x004d0d90.
func (c *LobbyCodec) ParentLobby(int) ([]gs.Value, error) {
	return []gs.Value{gs.S("0"), gs.S(c.Info.DisplayName), gs.S("1"), gs.S("1"), gs.S("0"), gs.S("0"), gs.S("1"),
		gs.S(""), gs.S(""), gs.S(c.Info.Product), gs.B(nil), gs.S("0"), gs.S("8"), gs.S("0")}, nil
}

// RankingTable answers operation 1 with an empty type-1 table so the game
// follows its unranked-player path without invented scores.
func RankingTable(info game.Info, fields []gs.Value) ([]gs.Value, error) {
	if len(fields) != 2 || !fields[0].Is("1") || !fields[1].IsList() || len(fields[1].Items) != 6 {
		return nil, errors.New("unsupported GR2 ranking request")
	}
	q := fields[1].Items
	if _, err := game.Unsigned(q[0], 32); err != nil {
		return nil, err
	}
	if _, err := game.Unsigned(q[2], 32); err != nil {
		return nil, err
	}
	ladder, err := game.Unsigned(q[3], 32)
	if err != nil {
		return nil, err
	}
	bad := !q[1].Is(info.Product) || ladder > 4 || !q[4].IsList() || len(q[4].Items) != 2
	if !bad {
		selection, err := game.Unsigned(q[4].Items[0], 32)
		if err != nil {
			return nil, err
		}
		bad = selection > 4 || !q[4].Items[1].IsList() || !q[5].IsList() || len(q[5].Items) != 3
	}
	if !bad {
		for _, part := range q[5].Items {
			bad = bad || !part.IsList()
		}
	}
	if bad {
		return nil, errors.New("unsupported GR2 ranking selection")
	}
	return []gs.Value{gs.S("1"), gs.L(q[0], gs.S("0"), gs.L(), gs.L())}, nil
}

// LoginNotices: one language string in, the configured news pair out.
func LoginNotices(info game.Info, fields []gs.Value) ([]gs.Value, error) {
	if len(fields) != 1 || !fields[0].IsString() || !slices.Contains([]string{"en", "de", "fr", "es", "it"}, fields[0].Text) {
		return nil, errors.New("unsupported GR2 notice language")
	}
	return game.Strs(info.News[0], info.News[1]), nil
}
