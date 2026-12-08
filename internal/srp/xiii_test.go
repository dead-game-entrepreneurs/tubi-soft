package srp

import (
	"errors"
	"net/netip"
	"strconv"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
)

// xiiiProfile copies the XIII adapter hooks these tests need from
// the Python service's games/xiii.py. The real adapter lives in internal/games/xiii.
type xiiiProfile struct{ game.Base }

func newXIII() *xiiiProfile {
	p := &xiiiProfile{game.NewBase(game.Info{
		Slug: "xiii", Product: "XIIIPS2US", DisplayName: "XIII", GameVersion: "1.0",
		SDKVersion: "XIIIPS21.0", DefaultPorts: [3]int{30000, 30001, 30002}, SupportsRooms: true,
	})}
	p.Bind(p)
	return p
}

func (p *xiiiProfile) Registration(fields []gs.Value, peerIP string) (game.RoomSpec, error) {
	if len(fields) != 3 || !fields[0].Is("12") || !fields[1].Is("1") || !fields[2].IsList() ||
		len(fields[2].Items) != 16 {
		return game.RoomSpec{}, errors.New("unsupported registration structure")
	}
	values := fields[2].Items
	for i, value := range values {
		if binary := i == 7 || i == 8 || i == 15; binary && !value.IsBinary() || !binary && !value.IsString() {
			return game.RoomSpec{}, errors.New("unsupported registration field types")
		}
	}
	if !values[1].Is("1") || !values[3].Is(p.Meta.Product) {
		return game.RoomSpec{}, errors.New("unsupported registration parent or product")
	}
	if values[9].Text != "" {
		return game.RoomSpec{}, errors.New("password-protected room registration is not implemented")
	}
	for _, i := range []int{4, 5, 6, 12, 14} {
		if !isDecimal(values[i].Text) {
			return game.RoomSpec{}, errors.New("invalid registration numeric field")
		}
	}
	if port, err := strconv.Atoi(values[14].Text); err != nil || port < 1 || port > 65535 {
		return game.RoomSpec{}, errors.New("invalid registration game port")
	}
	for _, i := range []int{7, 8, 15} {
		if len(values[i].Bytes) > 16384 {
			return game.RoomSpec{}, errors.New("registration data exceeds local limit")
		}
	}
	local := peerIP
	if addr, err := netip.ParseAddr(values[13].Text); err == nil && addr.Is4() && !addr.IsUnspecified() &&
		!addr.IsMulticast() && !addr.IsLoopback() && addr != netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
		local = addr.String()
	}
	return game.RoomSpec{
		Name: values[2].Text, Product: values[3].Text, GroupType: values[4].Text, ParentID: values[1].Text,
		Flags: values[12].Text, MaxPlayers: values[5].Text, MaxSpectators: values[6].Text,
		Info: values[7].Bytes, AdditionalInfo: values[15].Bytes, GamePort: values[14].Text,
		GameVersion: values[10].Text, SDKVersion: values[11].Text, LocalIP: local,
	}, nil
}

func (p *xiiiProfile) GroupFlags(flags string) (string, error) {
	n, err := strconv.Atoi(flags)
	if err != nil {
		return "", err
	}
	return strconv.Itoa(n | 0x08), nil
}

func (p *xiiiProfile) MemberEvents(room *game.Room, username, ip string, info []byte, isNew bool) ([][]gs.Value, error) {
	var events [][]gs.Value
	if isNew {
		events = append(events, []gs.Value{gs.S("50"), gs.L(gs.S(username), gs.S("0"), gs.S(room.IDString()),
			gs.S(ip), gs.S(""), gs.B(nil), gs.S("0"))})
	}
	return append(events, []gs.Value{gs.S("66"), gs.L(gs.S(username), gs.B(info))}), nil
}

func (p *xiiiProfile) MemberLeft(username string) ([]gs.Value, error) {
	return []gs.Value{gs.S("51"), gs.L(gs.S(username))}, nil
}

func (p *xiiiProfile) HostOperation(room *game.Room, fields []gs.Value) ([]gs.Value, error) {
	if !room.Active || len(fields) != 2 || !fields[0].IsString() || !fields[1].IsList() {
		return nil, nil
	}
	subtype, values := fields[0].Text, fields[1].Items
	if len(values) == 0 || !values[0].Is(room.IDString()) {
		return nil, nil
	}
	switch {
	case subtype == "17" && len(values) == 2 && values[1].IsString():
		if !isDecimal(values[1].Text) {
			return nil, nil
		}
	case subtype == "45" && len(values) == 1:
	case subtype == "31" && len(values) == 3 && values[1].Is("1024") && values[2].IsBinary() &&
		len(values[2].Bytes) <= 16384:
		room.AdditionalInfo = values[2].Bytes
	default:
		return nil, nil
	}
	return []gs.Value{gs.S(subtype), gs.L(gs.S(room.IDString()))}, nil
}
