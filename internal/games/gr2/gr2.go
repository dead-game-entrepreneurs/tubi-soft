// Package gr2 is the Ghost Recon 2 adapter: bootstrap, shared authentication,
// parent-lobby discovery and, with a validated worker directory, joining a
// dedicated gameplay worker. See docs/games/gr2/network.md.
package gr2

import (
	"errors"
	"slices"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
)

var Info = game.Info{
	Slug: "gr2", Product: "GHOSTRECON2PS2", DisplayName: "Ghost Recon 2", GameVersion: "1.0",
	SDKVersion: "GR2PS21.0", DefaultPorts: [3]int{30010, 30011, 30012}, SupportsDiscovery: true,
	ProxyServices:    []string{"ladderquery"},
	BootstrapSection: "Servers",
	BootstrapKeys:    []string{"RouterIP0", "RouterPort0", "RouterLauncherPort0", "NATServerIP0", "NATServerPort0"},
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

func (p *Profile) GroupFlags(flags string) (string, error) {
	if err := p.RequireRooms(); err != nil {
		return "", err
	}
	return flags, nil
}

// RoomJoinResult mirrors the parent-join reader (0x004d4860), including text.
func (p *Profile) RoomJoinResult(room *game.Room) ([]gs.Value, error) {
	if err := p.RequireRooms(); err != nil {
		return nil, err
	}
	return game.Strs(room.IDString(), ""), nil
}

// GameStartedFields (0x004d9560): room ID, binary, u16 port, two addresses.
func (p *Profile) GameStartedFields(room *game.Room) ([]gs.Value, error) {
	if err := p.RequireRooms(); err != nil {
		return nil, err
	}
	local := room.LocalIP
	if local == "" {
		local = room.PeerIP
	}
	return []gs.Value{gs.S("56"), gs.L(gs.S(room.IDString()), gs.B(nil), gs.S(room.GamePort), gs.S(room.PeerIP), gs.S(local))}, nil
}

// GameConnected (operation 34) has no completion; the GS session stays alive.
func (p *Profile) GameConnected(room *game.Room, fields []gs.Value) error {
	if err := p.RequireRooms(); err != nil {
		return err
	}
	if !room.Dedicated || !game.StringsEqual(fields, room.IDString()) {
		return errors.New("invalid GR2 game-connected room")
	}
	return nil
}

// GameTransition (operation 70) marks a round boundary; it is not a leave.
func (p *Profile) GameTransition(room *game.Room, fields []gs.Value) error {
	if err := p.RequireRooms(); err != nil {
		return err
	}
	if !room.Dedicated || !game.StringsEqual(fields, room.IDString()) {
		return errors.New("invalid GR2 game-transition room")
	}
	return nil
}

// ParentPlayerInfo is exactly 0x1c bytes from the player's GS record.
func (p *Profile) ParentPlayerInfo(fields []gs.Value) ([]byte, error) {
	if len(fields) != 1 || !fields[0].IsBinary() || len(fields[0].Bytes) != 28 {
		return nil, errors.New("invalid GR2 parent player data")
	}
	return fields[0].Bytes, nil
}

// JoinParentLobby: group ID, password and a numeric option (0x004d1610).
func (p *Profile) JoinParentLobby(fields []gs.Value) ([]gs.Value, error) {
	if len(fields) != 3 || !game.AllStrings(fields) || !fields[0].Is("1") || !fields[1].Is("") {
		return nil, errors.New("unsupported GR2 parent lobby join")
	}
	if _, err := game.Unsigned(fields[2], 32); err != nil {
		return nil, err
	}
	return game.Strs("1", ""), nil
}

// RankingTable answers operation 1 with an empty type-1 table so the game
// follows its unranked-player path without invented scores.
func (p *Profile) RankingTable(fields []gs.Value, _ string) ([]gs.Value, error) {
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
	bad := !q[1].Is(p.Meta.Product) || ladder > 4 || !q[4].IsList() || len(q[4].Items) != 2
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

// LoginNotices: one language string in, a pair of strings out.
func (p *Profile) LoginNotices(fields []gs.Value) ([]gs.Value, error) {
	if len(fields) != 1 || !fields[0].IsString() || !slices.Contains([]string{"en", "de", "fr", "es", "it"}, fields[0].Text) {
		return nil, errors.New("unsupported GR2 notice language")
	}
	return game.Strs(p.Meta.News[0], p.Meta.News[1]), nil
}

func (p *Profile) DiscoveryLogin(fields []gs.Value) error {
	if err := p.RequireDiscovery(); err != nil {
		return err
	}
	if !game.StringsEqual(fields, p.Meta.Product) {
		return errors.New("unsupported GR2 discovery product")
	}
	return nil
}

// ParentLobby is the 14-field folder record read at 0x004d0d90.
func (p *Profile) ParentLobby(int) ([]gs.Value, error) {
	return []gs.Value{gs.S("0"), gs.S(p.Meta.DisplayName), gs.S("1"), gs.S("1"), gs.S("0"), gs.S("0"), gs.S("1"),
		gs.S(""), gs.S(""), gs.S(p.Meta.Product), gs.B(nil), gs.S("0"), gs.S("8"), gs.S("0")}, nil
}
