package relay

import (
	"errors"
	"log/slog"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

// Adaptive declares that a peer-hosted title has a usable failure signal for
// its direct connections, so the relay can keep direct play and route a
// host's later attempts through the relay after a detected failure. A title
// without one leaves Connectivity.Adaptive nil and is relayed for everyone.
type Adaptive struct {
	// ConnectTimeout bounds how long a guest that joined a direct room may
	// go without the game-connected report (lobby operation 34) before the
	// attempt counts as a failure; with StayedInRoom, how long it must stay
	// in the room for the attempt to count as a success.
	ConnectTimeout time.Duration
	// Success is the title's success signal.
	Success Success
}

// Success is what tells the adaptive policy a direct attempt worked.
type Success int

const (
	// GameConnectedReport: the guest's game-connected report (lobby
	// operation 34, or the room notice carrying it) within ConnectTimeout;
	// none in time is a failure.
	GameConnectedReport Success = iota
	// StayedInRoom: the guest is still in the room after ConnectTimeout,
	// for a title whose client reports nothing but leaves the room when its
	// connection fails (a report, if one comes, counts too).
	StayedInRoom
)

func (a Adaptive) validate() error {
	if a.ConnectTimeout <= 0 {
		return errors.New("adaptive relay needs a positive connect timeout")
	}
	if a.Success != GameConnectedReport && a.Success != StayedInRoom {
		return errors.New("adaptive relay needs a known success signal")
	}
	return nil
}

const (
	// failureTTL is how long a recorded direct failure relays its host.
	failureTTL = 24 * time.Hour
	// maxFailedHosts bounds each failure index (accounts, addresses).
	maxFailedHosts = 4096
	// maxAttempts bounds the open attempts and the remembered direct
	// guests.
	maxAttempts = 4096
)

// policy decides what the relay routes. Called with Runtime.Mu held.
type policy interface {
	// RoutePlayer: whether the player's NAT mapping is leased (Observe) and
	// its player data must name a relay lease (Confirm).
	RoutePlayer(peer lobby.Peer) bool
	// RouteRoom: whether the room advertises its owner's relay endpoint.
	RouteRoom(room *lobby.Room) bool
}

// signals receives the lobby's room steps while the relay runs, and the
// relay's sweep. Called with Runtime.Mu held.
type signals interface {
	GuestJoined(lobby.RoomGuest)
	GameConnected(lobby.RoomGuest)
	GuestLeft(lobby.RoomGuest)
	RoomRemoved(*lobby.Room)
	// Expire ends timed-out attempts and forgets expired failures.
	Expire()
}

// subscribe delivers the lobby's room steps to s, then calls after (if not
// nil); the result unsubscribes. Called with Runtime.Mu held.
func subscribe(rt *service.Runtime, s signals, after func()) func() {
	then := func() {
		if after != nil {
			after()
		}
	}
	stops := []func(){
		service.Subscribe(rt, lobby.GuestJoined, func(g lobby.RoomGuest) { s.GuestJoined(g); then() }),
		service.Subscribe(rt, lobby.GameConnected, func(g lobby.RoomGuest) { s.GameConnected(g); then() }),
		service.Subscribe(rt, lobby.GuestLeft, func(g lobby.RoomGuest) { s.GuestLeft(g); then() }),
		service.Subscribe(rt, lobby.RoomRemoved, func(room *lobby.Room) { s.RoomRemoved(room); then() }),
	}
	return func() {
		for _, stop := range stops {
			stop()
		}
	}
}

// forced relays every player and room (ModeRelay).
type forced struct{}

func (forced) RoutePlayer(lobby.Peer) bool { return true }
func (forced) RouteRoom(*lobby.Room) bool  { return true }

// attempt is a guest's join of a hosted room awaiting its game-connected
// report.
type attempt struct {
	room  *lobby.Room
	guest lobby.Member
}

type opened struct {
	started time.Time
	// name is the guest's account as spelled (for logs).
	name string
	// relayed: the room was relayed at the join; the outcome says nothing
	// about the host's direct path.
	relayed bool
}

// directFirst is the adaptive policy (ModeAdaptive): a host is relayed for
// failureTTL after a failed direct attempt (docs/services/relay.md).
type directFirst struct {
	timeout time.Duration
	stay    bool
	now     func() time.Time
	log     *slog.Logger

	ttl              time.Duration
	hostLimit, limit int
	// accounts and addresses map a failed host's case-folded account and
	// public IP to the failure's expiry.
	accounts, addresses map[string]time.Time
	open                map[attempt]opened
	// direct are the guests that joined a room while it was direct; they
	// stay direct after the room is relayed.
	direct map[attempt]struct{}
	// flipped are rooms whose direct attempt just failed, for the relay to
	// advertise again (Relay.flush).
	flipped []*lobby.Room
}

func newDirectFirst(a Adaptive, now func() time.Time, log *slog.Logger) *directFirst {
	return &directFirst{timeout: a.ConnectTimeout, stay: a.Success == StayedInRoom, now: now, log: log,
		ttl: failureTTL, hostLimit: maxFailedHosts, limit: maxAttempts, accounts: map[string]time.Time{},
		addresses: map[string]time.Time{}, open: map[attempt]opened{}, direct: map[attempt]struct{}{}}
}

// failed reports whether the host's account or public address has an
// unexpired failure.
func (d *directFirst) failed(account, address string) bool {
	now := d.now()
	return unexpired(d.accounts, account, now) || unexpired(d.addresses, address, now)
}

func unexpired(index map[string]time.Time, key string, now time.Time) bool {
	until, ok := index[key]
	if ok && !until.After(now) {
		delete(index, key)
		return false
	}
	return ok
}

// RouteRoom relays a room that is already relayed (for its lifetime) or
// whose owner has a recorded failure.
func (d *directFirst) RouteRoom(room *lobby.Room) bool {
	d.timeouts()
	return room.Relayed() || d.failed(room.Owner, room.PeerIP)
}

// RoutePlayer relays players in a relayed room (except guests that joined
// it while it was direct), and a failed host outside a room or in its own; a
// direct room's guests stay direct.
func (d *directFirst) RoutePlayer(peer lobby.Peer) bool {
	d.timeouts()
	account := storage.Fold(peer.Name)
	if room := peer.Room; room != nil {
		if room.Relayed() {
			_, direct := d.direct[attempt{room, lobby.Member{IP: peer.Address, User: account}}]
			return !direct
		}
		if !room.IsOwner(lobby.Member{IP: peer.Address, User: account}) {
			return false
		}
	}
	return d.failed(account, peer.Address)
}

func (d *directFirst) GuestJoined(g lobby.RoomGuest) {
	d.timeouts()
	key := attempt{g.Room, g.Member}
	if _, ok := d.open[key]; ok {
		return
	}
	relayed := g.Room.Relayed()
	if !relayed && len(d.direct) < d.limit {
		d.direct[key] = struct{}{}
	}
	if len(d.open) >= d.limit {
		d.attemptLog(key, g.Name).Warn("join attempt not tracked", "reason", "attempt-capacity")
		return
	}
	d.open[key] = opened{started: d.now(), name: g.Name, relayed: relayed}
}

func (d *directFirst) GameConnected(g lobby.RoomGuest) {
	d.timeouts()
	key := attempt{g.Room, g.Member}
	o, ok := d.open[key]
	if !ok {
		return
	}
	delete(d.open, key)
	d.attemptLog(key, o.name).Debug(o.route()+" attempt connected", "duration_ms", d.now().Sub(o.started).Milliseconds())
}

func (d *directFirst) GuestLeft(g lobby.RoomGuest) {
	d.timeouts()
	key := attempt{g.Room, g.Member}
	delete(d.direct, key)
	o, ok := d.open[key]
	if !ok {
		return
	}
	switch g.Reason {
	case "left", "moved", "disconnected":
		d.fail(key, o, g.Reason)
	default:
		// The host removed the room: no verdict on the attempt.
		delete(d.open, key)
		d.attemptLog(key, o.name).Debug(o.route()+" attempt ended", "reason", g.Reason)
	}
}

func (d *directFirst) RoomRemoved(room *lobby.Room) {
	d.timeouts()
	for key := range d.open {
		if key.room == room {
			delete(d.open, key)
		}
	}
	for key := range d.direct {
		if key.room == room {
			delete(d.direct, key)
		}
	}
}

func (d *directFirst) Expire() {
	d.timeouts()
	now := d.now()
	for _, index := range []map[string]time.Time{d.accounts, d.addresses} {
		for key, until := range index {
			if !until.After(now) {
				delete(index, key)
			}
		}
	}
}

// timeouts ends attempts open for ConnectTimeout: a failure, or with
// StayedInRoom a success.
func (d *directFirst) timeouts() {
	now := d.now()
	for key, o := range d.open {
		if now.Sub(o.started) < d.timeout {
			continue
		}
		if d.stay {
			delete(d.open, key)
			d.attemptLog(key, o.name).Debug(o.route()+" attempt connected", "reason", "stayed",
				"duration_ms", now.Sub(o.started).Milliseconds())
			continue
		}
		d.fail(key, o, "timeout")
	}
}

// fail ends an attempt without a game-connected report and, for a direct
// one, records the failure against the room owner's account and address.
func (d *directFirst) fail(key attempt, o opened, reason string) {
	delete(d.open, key)
	if o.relayed {
		d.attemptLog(key, o.name).Info("relayed attempt failed", "reason", reason)
		return
	}
	until := d.now().Add(d.ttl)
	d.record(d.accounts, key.room.Owner, until)
	d.record(d.addresses, key.room.PeerIP, until)
	d.attemptLog(key, o.name).Info("direct attempt failed", "reason", reason)
	if len(d.flipped) < d.limit {
		d.flipped = append(d.flipped, key.room)
	}
}

// takeFlipped returns and forgets the rooms whose attempt failed since the
// last call.
func (d *directFirst) takeFlipped() []*lobby.Room {
	rooms := d.flipped
	d.flipped = nil
	return rooms
}

// record sets key's expiry, evicting the soonest-expiring entry when the
// index is full.
func (d *directFirst) record(index map[string]time.Time, key string, until time.Time) {
	if _, ok := index[key]; !ok && len(index) >= d.hostLimit {
		now := d.now()
		var victim string
		var soonest time.Time
		for k, t := range index {
			if !t.After(now) {
				delete(index, k)
				continue
			}
			if victim == "" || t.Before(soonest) {
				victim, soonest = k, t
			}
		}
		if len(index) >= d.hostLimit {
			delete(index, victim)
		}
	}
	index[key] = until
}

func (d *directFirst) attemptLog(key attempt, guest string) *slog.Logger {
	return d.log.With("room", key.room.ID, "owner", key.room.OwnerLabel(), "ip", key.room.PeerIP, "guest", guest)
}

func (o opened) route() string {
	if o.relayed {
		return "relayed"
	}
	return "direct"
}
