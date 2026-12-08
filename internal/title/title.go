// Package title composes Game Service services into one title's runtime.
//
// A title (internal/games/<slug>) is a Definition: its identity (game.Info)
// and a Build function returning the services it uses and their codecs.
// Assemble builds those services into a service.Runtime in the fixed order
// that sets message precedence and close-hook order: proxy, router, friends,
// lobby, match, host channel. Every title declares its Connectivity; the
// relay is attached by internal/server once its mode is known.
package title

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"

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
	// Connectivity is mandatory: how players reach each other's games.
	Connectivity Connectivity
}

// Connectivity declares how a title's players connect for gameplay: out to
// a public dedicated server, or to a peer host through NAT, which every
// peer-hosted title supports with a relay codec (docs/ports.md,
// docs/services/relay.md).
type Connectivity struct {
	// Dedicated: players connect out to dedicated servers; no relay.
	Dedicated bool
	// Relay is a peer-hosted title's endpoint codec.
	Relay relay.Codec
	// Adaptive is the title's direct-attempt signal (adaptive by default);
	// nil when it has none, which forces the relay for everyone by default.
	Adaptive *relay.Adaptive
}

// Validate requires exactly one of Dedicated or a relay codec, and an
// adaptive signal only with a codec.
func (c Connectivity) Validate() error {
	switch {
	case c.Dedicated && (c.Relay != nil || c.Adaptive != nil):
		return errors.New("a dedicated-server title has no relay")
	case !c.Dedicated && c.Relay == nil:
		return errors.New("a peer-hosted title needs a relay codec (or declares Dedicated)")
	}
	return nil
}

// Mode resolves the operator's TUBISOFT_<SLUG>_RELAY_MODE ("" when unset)
// for a validated declaration. Unset is adaptive when the title declares
// it, else relay. Adaptive without a declared signal is an error, as is any
// mode for a dedicated title. A title still on the placeholder
// relay.Unsupported codec defaults to direct and refuses relay and adaptive.
// fallback reports that direct was chosen for that placeholder rather than
// by the operator. Dedicated titles resolve to ("", false, nil).
func (c Connectivity) Mode(slug, requested string) (mode relay.Mode, fallback bool, err error) {
	name := "TUBISOFT_" + strings.ToUpper(slug) + "_RELAY_MODE"
	if c.Dedicated {
		if requested != "" {
			return "", false, fmt.Errorf("%s: %s uses dedicated servers and has no relay", name, slug)
		}
		return "", false, nil
	}
	if requested == "" {
		switch {
		case relay.Implemented(c.Relay) != nil:
			return relay.ModeDirect, true, nil
		case c.Adaptive != nil:
			return relay.ModeAdaptive, false, nil
		}
		return relay.ModeRelay, false, nil
	}
	if mode, err = relay.ParseMode(requested); err != nil {
		return "", false, fmt.Errorf("%s: %w", name, err)
	}
	if mode == relay.ModeAdaptive && c.Adaptive == nil {
		return "", false, fmt.Errorf("%s: %s has no direct-connection failure signal; use relay or direct", name, slug)
	}
	if mode != relay.ModeDirect {
		if err := relay.Implemented(c.Relay); err != nil {
			return "", false, fmt.Errorf("%s: %w", name, err)
		}
	}
	return mode, false, nil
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

// Assemble builds services into rt in precedence order. It refuses a title
// without a valid Connectivity declaration. The relay is attached
// separately by the caller once its configuration is known (AttachRelay),
// since its mode is an operator setting.
func Assemble(rt *service.Runtime, key *gs.PrivateKey, svcs Services) (*Runtime, error) {
	if err := svcs.Connectivity.Validate(); err != nil {
		return nil, fmt.Errorf("title %s: %w", rt.Info.Slug, err)
	}
	if svcs.Connectivity.Relay != nil && svcs.Lobby == nil {
		return nil, fmt.Errorf("title %s: a relay requires the lobby service", rt.Info.Slug)
	}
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

// AttachRelay routes the lobby's and the host channel's endpoint records
// through r. Call it with Runtime.Mu held, before serving.
func (t *Runtime) AttachRelay(r *relay.Relay) {
	t.Lobby.AttachRelay(r)
	t.HostChannel.AttachRelay(r)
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
