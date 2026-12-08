// Package rod is the 187 Ride or Die USA (RODPS2US) title: opt-in
// experimental GS matchmaking, lobby-created rooms and the UDP peer relay
// (internal/service/relay with RelayCodec).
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
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/friends"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/match"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/router"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/title"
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

// Info is the title's identity (rod.py PROFILE).
var Info = game.Info{
	Slug: "rod", Product: "RODPS2US", DisplayName: "187 Ride or Die",
	GameVersion: "1.0", SDKVersion: "RODPS21.0", DefaultPorts: [3]int{30040, 30041, 30042},
	RelayPool: [2]int{32400, 32499},
	News: [2]string{"Welcome to Tubisoft's 187 Ride or Die online service.",
		"This service is being tested. Thanks for helping bring the game back online."},
}

// RoomNoticeSubtypes are 187's one-way in-room reports (RoomNotice).
var RoomNoticeSubtypes = []int{34, 35, 44, 45, 70}

// Definition composes 187's services: the router with its account failures
// and news, full friends, the lobby with lobby-created rooms and member
// announcements, match-start events, host-order NAT addresses and the
// adaptive peer relay.
func Definition() title.Definition {
	return title.Definition{Info: Info, Build: func(env title.Env) (title.Services, error) {
		return title.Services{
			Router:  router.Options{AccountFailure: AccountFailure, Notices: Notices(env.Info.News)},
			Friends: &friends.Options{Full: true},
			Lobby:   LobbyOptions(env.Info),
			Match:   &match.Options{Codec: MatchCodec{}},
			// 0x0041ea10 uses the NAT word directly, or ntohl(parsed GS
			// address).
			NATBigEndian: true,
			// Adaptive: a guest still in the room after the timeout counts
			// as connected (network.md#forced-udp-relay).
			Connectivity: title.Connectivity{Relay: RelayCodec{}, Adaptive: &Adaptive},
		}, nil
	}}
}

// LobbyOptions are 187's lobby behaviors with its codec.
func LobbyOptions(info game.Info) *lobby.Options {
	return &lobby.Options{
		Codec: NewLobbyCodec(info), Discovery: true, Rooms: true, LobbyCreate: true, Members: true,
		// NAT completion 0x0043eda0 -> 0x003b6580 needs the client's own
		// member entry before it can publish player data. Seed it after the
		// parent join.
		SelfMemberEvent: true, SelfRoomMemberEvent: true, ProductRoomCatalog: true,
		NoRoomJoinMemberResend: true, CreatorRoomListing: true, NegativeRoomIDs: true,
		NoGameStarted: true, NoOwnerGameStarted: true,
		RoomNoticeSubtypes: append([]int(nil), RoomNoticeSubtypes...),
	}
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

// Notices answers login notices with news: 0x00367820 sends one language
// string. Reader 0x0036a800 requires two nested strings, each in a
// 0x201-byte buffer.
func Notices(news [2]string) func([]gs.Value) ([]gs.Value, error) {
	return func(fields []gs.Value) ([]gs.Value, error) {
		if len(fields) != 1 || !fields[0].IsString() {
			return nil, errors.New("unsupported 187 news language")
		}
		switch fields[0].Text {
		case "en", "fr", "es", "de", "it":
			return game.Strs(news[0], news[1]), nil
		}
		return nil, errors.New("unsupported 187 news language")
	}
}

// AccountFailure (0x00368a20): original operation byte, then a nested
// four-byte little-endian error. 0x003b4010 / menu 0x0033f580 map 4 to
// InvalidName and 15 to InvalidPassword. Create callback 0x003b3f00 maps 1
// to AccountExist.
func AccountFailure(messageType int, reason string) []gs.Value {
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

// MatchCodec is 187's match events (internal/service/match). Results
// (operation 30) have no verified event, so they are acknowledged and
// dropped, as rod.py inherited.
type MatchCodec struct{}

var _ match.Codec = MatchCodec{}

// MatchStartedEvent: SDK 0x00377f40 reads room ID and match ID (62).
func (MatchCodec) MatchStartedEvent(room *lobby.Room, matchID int) ([]gs.Value, error) {
	return []gs.Value{gs.S("62"), gs.L(gs.S(room.IDString()), gs.S(strconv.Itoa(matchID)))}, nil
}

func (MatchCodec) MatchResultsEvent(string, []gs.Value, gs.Value, any) ([]gs.Value, error) {
	return nil, game.Unsupported(Info.Slug, "match result notifications")
}
