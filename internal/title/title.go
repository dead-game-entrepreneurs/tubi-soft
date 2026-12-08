// Package title composes Game Service services into one title's runtime.
//
// A title (internal/games/<slug>) is a Definition: its identity (game.Info)
// and a Build function returning the services it uses and their codecs.
// Assemble builds those services into a service.Runtime in the fixed order
// that sets message precedence and close-hook order: proxy, router, friends,
// lobby, match, host channel, relay.
package title

import (
	"errors"
	"log/slog"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/friends"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/hostchannel"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/ladder"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/match"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/proxy"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/relay"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/router"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

// Env is what a title's Build receives.
type Env struct {
	// Info is the title's identity after configuration overrides (news).
	Info  game.Info
	Store storage.Store
	Log   *slog.Logger
	// Getenv reads title-specific settings (for example a dedicated-server
	// state path).
	Getenv func(string) (string, bool)
	// Rankings is the shared match-result ladder when native rankings are
	// enabled (TUBISOFT_NATIVE_RANKINGS=1), else nil.
	Rankings *ladder.Ladder
}

// Services is a title's composition. A nil pointer leaves the service out:
// its messages are unhandled and close the connection.
type Services struct {
	Router  router.Options
	Proxy   *proxy.Options
	Friends *friends.Options
	Lobby   *lobby.Options
	// Match requires Lobby.
	Match *match.Options
	// HostChannel serves the reliable UDP host channel on the router port.
	// Nil still answers the transport with a codec that supports no host
	// operations, as every Python runtime bound that socket.
	HostChannel hostchannel.Codec
	// NATBigEndian: the NAT service reports addresses as host-order integers.
	NATBigEndian bool
	// Chat enables the IRC chat service on the title's chat port.
	Chat bool
	// Relay, when the title supports one, is enabled by <Prefix>_MODE=relay.
	Relay *RelaySpec
}

// RelaySpec describes a title's optional forced peer relay.
type RelaySpec struct {
	// Prefix of its settings, for example TUBISOFT_ROD_RELAY.
	Prefix string
	Codec  relay.Codec
}

// Definition registers a title in cmd/tubisoft.
type Definition struct {
	Info  game.Info
	Build func(Env) (Services, error)
}

// Runtime is an assembled title: the runtime and the services that need
// listeners or wiring by internal/server. Absent services are nil.
type Runtime struct {
	RT          *service.Runtime
	Services    Services
	Router      *router.Service
	Proxy       *proxy.Service
	Friends     *friends.Service
	Lobby       *lobby.Service
	Match       *match.Service
	HostChannel *hostchannel.Service
}

// Assemble builds services into rt in precedence order. The relay is
// attached separately by the caller once its configuration is known
// (AttachRelay), since enabling it is an operator setting.
func Assemble(rt *service.Runtime, key *gs.PrivateKey, svcs Services) (*Runtime, error) {
	out := &Runtime{RT: rt, Services: svcs}
	if svcs.Proxy != nil {
		out.Proxy = proxy.New(rt, *svcs.Proxy)
	}
	out.Router = router.New(rt, key, svcs.Router)
	members := &lazyMembers{}
	if svcs.Friends != nil {
		out.Friends = friends.New(rt, *svcs.Friends, members)
	}
	if svcs.Lobby != nil {
		l, err := lobby.New(rt, *svcs.Lobby, out.Router.Handoffs())
		if err != nil {
			return nil, err
		}
		out.Lobby, members.lobby = l, l
		if out.Friends != nil {
			l.AttachFriends(out.Friends)
		}
		if svcs.Match != nil {
			out.Match = match.New(rt, l, *svcs.Match)
			l.AttachMatch(out.Match)
		}
	} else if svcs.Match != nil {
		return nil, errors.New("title: the match service requires the lobby")
	}
	codec := svcs.HostChannel
	if codec == nil {
		codec = unsupportedHost{slug: rt.Info.Slug}
	}
	var rooms hostchannel.Rooms = noRooms{}
	if out.Lobby != nil {
		rooms = out.Lobby
	}
	out.HostChannel = hostchannel.New(rt, out.Router.Handoffs(), rooms, codec)
	if out.Lobby != nil && svcs.HostChannel != nil {
		out.Lobby.AttachHostChannel(out.HostChannel)
	}
	return out, nil
}

// lazyMembers lets friends (registered before the lobby, so its close hook
// runs first) read lobby members once the lobby exists.
type lazyMembers struct{ lobby *lobby.Service }

func (m *lazyMembers) LobbyMembers() []*lobby.LobbyMember {
	if m.lobby == nil {
		return nil
	}
	return m.lobby.LobbyMembers()
}

type unsupportedHost struct{ slug string }

func (u unsupportedHost) HostOperation(*lobby.Room, []gs.Value) ([]gs.Value, error) {
	return nil, game.Unsupported(u.slug, "host operations")
}
func (u unsupportedHost) MemberEvents(*lobby.Room, string, string, []byte, bool) ([][]gs.Value, error) {
	return nil, game.Unsupported(u.slug, "member notifications")
}
func (u unsupportedHost) MemberLeft(string) ([]gs.Value, error) {
	return nil, game.Unsupported(u.slug, "member leave")
}
func (u unsupportedHost) PlayerPort([]byte) (int, error) {
	return 0, game.Unsupported(u.slug, "player info")
}

// noRooms backs the host channel of a title without a lobby: no room can be
// activated, so host logins are refused.
type noRooms struct{}

func (noRooms) Activate(int, string, string) *lobby.Room { return nil }
func (noRooms) Remove(int, string, string)               {}
func (noRooms) ActiveRoom(int) *lobby.Room               { return nil }
func (noRooms) ExpirePending()                           {}
