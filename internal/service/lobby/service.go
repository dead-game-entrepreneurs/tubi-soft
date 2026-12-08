package lobby

import (
	"errors"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/router"
)

// Service is one runtime's lobby server. Its state and every method are
// guarded by Runtime.Mu (handlers, hooks and topic subscribers already hold
// it).
type Service struct {
	rt       *service.Runtime
	opts     Options
	handoffs *router.Handoffs

	match   Match
	host    HostChannel
	relay   Relay
	friends Friends

	// Rooms by ID, iterated in insertion order as Python dicts were.
	rooms  map[int]*Room
	order  []int
	nextID int
	// Parent-lobby members in join order.
	lobby []lobbyEntry
	// Open sessions in connection order: each drops a removed room.
	sessions []*service.Session

	dedicatedID  int
	hasDedicated bool
	syncing      bool
}

// New registers the lobby's handlers (0xd2, 0xd1, launcher 0xd5 and 0xd9)
// and close hook in rt. Lobby-server logins redeem the router's handoffs.
func New(rt *service.Runtime, opts Options, handoffs *router.Handoffs) (*Service, error) {
	if opts.Codec == nil {
		return nil, errors.New("lobby: Options.Codec is required")
	}
	if handoffs == nil {
		return nil, errors.New("lobby: router handoffs are required")
	}
	l := &Service{rt: rt, opts: opts, handoffs: handoffs, rooms: map[int]*Room{}, nextID: firstRoomID}
	rt.OnOpen(l.open)
	rt.Handle(0xd2, l.handleLogin)
	rt.Handle(0xd1, l.handleRequest)
	rt.Handle(0xd5, l.handleRegistration)
	rt.Handle(0xd9, l.handleGroups)
	rt.OnClose(l.close)
	return l, nil
}

// Attach* wire optional collaborators after construction (they depend on
// the lobby themselves).
func (l *Service) AttachMatch(m Match)             { l.match = m }
func (l *Service) AttachHostChannel(h HostChannel) { l.host = h }
func (l *Service) AttachRelay(r Relay)             { l.relay = r }
func (l *Service) AttachFriends(f Friends)         { l.friends = f }

// Options returns the title's lobby options.
func (l *Service) Options() *Options { return &l.opts }

// Codec returns the title's lobby codec.
func (l *Service) Codec() Codec { return l.opts.Codec }

func (l *Service) requireRooms() error {
	if !l.opts.Rooms {
		return game.Unsupported(l.rt.Info.Slug, "room operations")
	}
	return nil
}

func (l *Service) requireDiscovery() error {
	if !l.opts.Discovery && !l.opts.Rooms {
		return game.Unsupported(l.rt.Info.Slug, "discovery")
	}
	return nil
}

func (l *Service) isRoomNotice(subtype int) bool {
	for _, s := range l.opts.RoomNoticeSubtypes {
		if s == subtype {
			return true
		}
	}
	return false
}
