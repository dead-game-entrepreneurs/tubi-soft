// Package relay is the per-title peer relay: opaque UDP forwarding for
// authenticated room members of a peer-hosted title (generalized from the
// Python service's rod_relay.py).
//
// Each UDP socket of the title's pool represents one player to the others,
// so a room holds as many relayed players as the title allows. Source
// mappings are proved through GS NAT tokens (Observe is a nat.Mapper) and
// then confirmed on that player's signed-in lobby connection. Native game
// datagrams are never decoded or rewritten; the title's Codec reads and
// rewrites only the GS records that name endpoints. In adaptive mode a
// policy decides per player and room whether the relay is used at all.
//
// Concurrency: all relay state is guarded by the game runtime's Runtime.Mu.
// The lobby and the host channel call MemberEvent, HostEvents,
// MembershipChanged, Confirm and Room with it held; Observe (from the NAT
// service), the receive loops and the sweep timer take it themselves.
// Datagrams are sent with it held: UDP writes do not wait for a peer.
package relay

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/hostchannel"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/nat"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

const (
	MaxPacket       = 2048
	PendingDuration = 30 * time.Second
	// SignInDuration bounds a lease held for a signed-in player that is not
	// yet a relay peer (a NAT proof made at sign-in, before the parent
	// lobby), or whose presence ended while it stayed signed in.
	SignInDuration   = 30 * time.Minute
	ReuseDuration    = 5 * time.Second
	PacketsPerSecond = 600
	StartupDuration  = 5 * time.Second
	StartupPackets   = 8
	SweepInterval    = 5 * time.Second
	// MaxPorts bounds one title's pool.
	MaxPorts = 128
)

// Mode is how a peer-hosted title routes its players.
type Mode string

const (
	// ModeAdaptive keeps direct connections and relays after a detected
	// failure (the title declares an Adaptive signal).
	ModeAdaptive Mode = "adaptive"
	// ModeRelay forces the relay for every player.
	ModeRelay Mode = "relay"
	// ModeDirect disables the relay (an operator override for LAN tests).
	ModeDirect Mode = "direct"
)

// ParseMode reads adaptive, relay or direct.
func ParseMode(text string) (Mode, error) {
	switch m := Mode(text); m {
	case ModeAdaptive, ModeRelay, ModeDirect:
		return m, nil
	}
	return "", fmt.Errorf("relay mode must be adaptive, relay or direct, not %q", text)
}

// Endpoint is the relay endpoint a player's published data names.
type Endpoint struct {
	// NAT reports that the player published a NAT-negotiated endpoint.
	NAT bool
	// Address is invalid when the data names only a port (XIII); the port
	// must then be the player's own lease.
	Address netip.Addr
	Port    int
}

// ErrNoEndpoint is returned by Codec.PlayerEndpoint for valid player data
// that names no endpoint (XIII's empty self-join data); it is published
// unchanged.
var ErrNoEndpoint = errors.New("player data names no endpoint")

// Channel is where a member event is delivered.
type Channel int

const (
	// LobbyChannel: lobby pushes (0xd1) to a signed-in player.
	LobbyChannel Channel = iota
	// HostChannel: reliable-UDP notifications to a room's host.
	HostChannel
)

// View is how one viewer must see the member an event describes.
type View struct {
	// Self: the viewer is that member.
	Self bool
	// Real is the member's own public address; invalid when unknown.
	Real netip.Addr
	// Relay is the member's relay endpoint: the relay address and the
	// member's confirmed lease port (0 when it holds none).
	Relay netip.AddrPort
}

// Codec is the title's endpoint codec: everything the relay reads from or
// writes into GS records. Native game datagrams never pass through it.
type Codec interface {
	// PlayerEndpoint decodes published player data; an error other than
	// ErrNoEndpoint rejects it.
	PlayerEndpoint(info []byte) (Endpoint, error)
	// WithPlayerEndpoint returns a copy of valid player data naming
	// endpoint.
	WithPlayerEndpoint(info []byte, endpoint netip.AddrPort) ([]byte, error)
	// RelayRoom rewrites a room's records so guests dial host, the owner's
	// relay endpoint. The relay has already set GamePort, PublicAddress and
	// LocalIP; the codec rewrites title records such as Info. It is applied
	// again after every update, so it must be idempotent; an error rejects
	// the room.
	RelayRoom(room *lobby.Room, host netip.AddrPort) error
	// MemberEvent reads an event that names a member's endpoint: the
	// member's name and player data (nil if none). ok=false leaves it
	// unchanged.
	MemberEvent(channel Channel, event []gs.Value) (name string, info []byte, ok bool)
	// ViewMemberEvent returns a copy of a recognized event as one viewer
	// must see it. The event is shared and must not be modified.
	ViewMemberEvent(channel Channel, event []gs.Value, view View) []gs.Value
}

// NATView is what a NAT address reply reports to a relayed client.
type NATView int

const (
	// NATRelay reports the relay address and the lease port (the default).
	NATRelay NATView = iota
	// NATOwnAddress reports the client's own public address with its lease
	// port, for a client that compares members' addresses with its own NAT
	// address. Confirm accepts player data naming it.
	NATOwnAddress
)

// NATViewer is implemented by a Codec whose client must not be told the
// relay address as its own; a Codec without it gets NATRelay.
type NATViewer interface {
	NATView() NATView
}

// Unsupported is a temporary codec for a peer-hosted title whose relay codec
// is not written yet: a relay refuses to start with it (Implemented).
func Unsupported(slug string) Codec { return unsupported{slug} }

type unsupported struct{ slug string }

func (u unsupported) err() error { return fmt.Errorf("relay codec not implemented for %s", u.slug) }

func (u unsupported) PlayerEndpoint([]byte) (Endpoint, error) { return Endpoint{}, u.err() }
func (u unsupported) WithPlayerEndpoint([]byte, netip.AddrPort) ([]byte, error) {
	return nil, u.err()
}
func (u unsupported) RelayRoom(*lobby.Room, netip.AddrPort) error { return u.err() }
func (u unsupported) MemberEvent(Channel, []gs.Value) (string, []byte, bool) {
	return "", nil, false
}
func (u unsupported) ViewMemberEvent(_ Channel, event []gs.Value, _ View) []gs.Value { return event }

// Implemented returns an error for the placeholder Unsupported codec.
func Implemented(c Codec) error {
	if u, ok := c.(unsupported); ok {
		return u.err()
	}
	return nil
}

// Lobby is what the relay reads from the lobby (*lobby.Service).
type Lobby interface {
	// RelayPeers lists the signed-in players who may hold a lease.
	RelayPeers() []lobby.Peer
	ActiveRoom(id int) *lobby.Room
	// SignedIn reports whether a connection of the title from address is
	// signed in as account name.
	SignedIn(address, name string) bool
	// RelayedRoom announces a room advertised again after its owner's
	// direct attempt failed (adaptive mode).
	RelayedRoom(room *lobby.Room)
}

// Config is a validated relay configuration.
type Config struct {
	// Bind is the local address of the relay sockets.
	Bind netip.Addr
	// Address is the advertised relay address.
	Address     netip.Addr
	First, Last int
	// Adaptive, when set, selects adaptive mode with the title's signal;
	// nil forces the relay for every player.
	Adaptive *Adaptive
}

// Validate checks the addresses and the pool: an IPv4 bind address, a
// reachable unicast IPv4 relay address, and 2 to MaxPorts unprivileged
// ports.
func (c Config) Validate() error {
	if !c.Bind.Is4() {
		return errors.New("relay bind address must be IPv4")
	}
	a := c.Address
	if !a.Is4() || a.IsUnspecified() || a.IsMulticast() || a.IsLoopback() || a == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
		return errors.New("relay address must be a reachable unicast IPv4 address")
	}
	if !(1024 <= c.First && c.First < c.Last && c.Last <= 65535) || c.Last-c.First+1 > MaxPorts {
		return fmt.Errorf("relay pool must contain 2 to %d unprivileged ports", MaxPorts)
	}
	if c.Adaptive != nil {
		return c.Adaptive.validate()
	}
	return nil
}

// parseIPv4 accepts a strict dotted quad, as Python's IPv4Address does.
func parseIPv4(s string) (netip.Addr, error) {
	address, err := netip.ParseAddr(s)
	if err != nil || !address.Is4() {
		return netip.Addr{}, errors.New("invalid IPv4 address")
	}
	return address, nil
}

type lease struct {
	// peer is the holder as listed when the lease opened or was confirmed;
	// Key is its identity, Room is not kept. A nil Key means the lease is
	// held for the signed-in player Name at Address, which is not a relay
	// peer yet: it is pending (never confirmed) until Confirm or Room binds
	// it to the player's presence.
	peer      lobby.Peer
	endpoint  netip.AddrPort
	port      int
	created   time.Time
	confirmed bool
	tokens    float64
	budgetAt  time.Time
	packets   int
	bytes     int
}

type heldPacket struct {
	target  int
	payload []byte
	expires time.Time
}

type path struct{ from, to int }

// packetWriter is a relay socket's send side (a *net.UDPConn).
type packetWriter interface {
	WriteToUDPAddrPort(b []byte, addr netip.AddrPort) (int, error)
}

// Relay is one title's relay. It implements lobby.Relay and
// hostchannel.Relay, and Observe is a nat.Mapper.
type Relay struct {
	cfg     Config
	rt      *service.Runtime
	lobby   Lobby
	codec   Codec
	policy  policy
	product string
	sdk     string
	log     *slog.Logger
	// now is the clock; it must be monotonic (time.Now is).
	now func() time.Time
	// ownAddress: NAT replies name the client's own address (NATOwnAddress).
	ownAddress bool

	// Guarded by rt.Mu.
	writers     map[int]packetWriter
	leases      map[int]*lease
	order       []int // lease ports in allocation order, as Python dicts iterate
	reuseAfter  map[int]time.Time
	opened      map[path]struct{}
	pending     map[int][]heldPacket
	closed      bool
	unsubscribe func()

	conns  []*net.UDPConn
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

var (
	_ lobby.Relay       = (*Relay)(nil)
	_ hostchannel.Relay = (*Relay)(nil)
	_ nat.Mapper        = (*Relay)(nil).Observe
)

// New creates a relay for one runtime. NAT proofs are accepted only for the
// runtime's product and SDK version. cfg must be valid (Config.Validate).
func New(rt *service.Runtime, cfg *Config, members Lobby, codec Codec) *Relay {
	log := rt.Log
	if log == nil {
		log = slog.Default()
	}
	r := &Relay{
		cfg: *cfg, rt: rt, lobby: members, codec: codec, policy: forced{}, product: rt.Info.Product,
		sdk: rt.Info.SDKVersion, log: log, now: time.Now,
		writers: map[int]packetWriter{}, leases: map[int]*lease{}, reuseAfter: map[int]time.Time{},
		opened: map[path]struct{}{}, pending: map[int][]heldPacket{},
	}
	if v, ok := codec.(NATViewer); ok {
		r.ownAddress = v.NATView() == NATOwnAddress
	}
	if cfg.Adaptive != nil {
		r.policy = newDirectFirst(*cfg.Adaptive, func() time.Time { return r.now() }, log)
	}
	return r
}

// Mode is ModeAdaptive or ModeRelay.
func (r *Relay) Mode() Mode {
	if r.cfg.Adaptive != nil {
		return ModeAdaptive
	}
	return ModeRelay
}

// Start binds every pool port, then forwards datagrams and sweeps leases in
// the background until ctx ends or Close is called. On a bind failure every
// socket opened so far is closed. A placeholder codec (Unsupported) refuses
// to start.
func (r *Relay) Start(ctx context.Context) error {
	if err := Implemented(r.codec); err != nil {
		return err
	}
	r.rt.Mu.Lock()
	if r.closed || r.conns != nil {
		r.rt.Mu.Unlock()
		return errors.New("relay: already started or closed")
	}
	r.rt.Mu.Unlock()
	var conns []*net.UDPConn
	for port := r.cfg.First; port <= r.cfg.Last; port++ {
		conn, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(r.cfg.Bind, uint16(port))))
		if err != nil {
			for _, c := range conns {
				c.Close()
			}
			return fmt.Errorf("relay: %w", err)
		}
		conns = append(conns, conn)
	}
	ctx, cancel := context.WithCancel(ctx)
	r.rt.Mu.Lock()
	if r.closed {
		r.rt.Mu.Unlock()
		cancel()
		for _, c := range conns {
			c.Close()
		}
		return errors.New("relay: closed")
	}
	r.conns, r.cancel = conns, cancel
	for i, conn := range conns {
		r.writers[r.cfg.First+i] = conn
	}
	if s, ok := r.policy.(signals); ok {
		r.unsubscribe = subscribe(r.rt, s, r.flush)
	}
	r.rt.Mu.Unlock()
	for i, conn := range conns {
		port := r.cfg.First + i
		r.wg.Add(1)
		go func() {
			defer r.wg.Done()
			r.receive(conn, port)
		}()
	}
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		r.sweeper(ctx)
	}()
	go func() {
		<-ctx.Done()
		r.Close()
	}()
	r.log.Info("relay listening", "mode", string(r.Mode()), "address", r.cfg.Address.String(), "ports",
		strconv.Itoa(r.cfg.First)+"-"+strconv.Itoa(r.cfg.Last))
	return nil
}

// Serve starts the relay and runs it until ctx ends, then closes it.
func (r *Relay) Serve(ctx context.Context) error {
	if err := r.Start(ctx); err != nil {
		return err
	}
	<-ctx.Done()
	r.Close()
	return nil
}

// Close stops forwarding, closes the sockets and forgets every lease. It
// waits for the background goroutines and must not be called with
// Runtime.Mu held.
func (r *Relay) Close() {
	r.rt.Mu.Lock()
	r.closed = true
	conns, cancel := r.conns, r.cancel
	clear(r.writers)
	clear(r.leases)
	r.order = nil
	clear(r.opened)
	clear(r.pending)
	if r.unsubscribe != nil {
		r.unsubscribe()
		r.unsubscribe = nil
	}
	r.rt.Mu.Unlock()
	if cancel != nil {
		cancel()
	}
	for _, c := range conns {
		c.Close()
	}
	r.wg.Wait()
}

func (r *Relay) receive(conn *net.UDPConn, port int) {
	buf := make([]byte, 65536)
	for {
		n, peer, err := conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			r.rt.Mu.Lock()
			closed := r.closed
			r.rt.Mu.Unlock()
			if closed {
				return
			}
			// Transient errors (for example ICMP unreachable reports).
			continue
		}
		peer = netip.AddrPortFrom(peer.Addr().Unmap(), peer.Port())
		r.rt.Mu.Lock()
		r.forward(port, buf[:n], peer)
		r.rt.Mu.Unlock()
	}
}

func (r *Relay) sweeper(ctx context.Context) {
	ticker := time.NewTicker(SweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.rt.Mu.Lock()
			r.sweep()
			r.rt.Mu.Unlock()
		}
	}
}

func (r *Relay) forgetPaths(port int) {
	for p := range r.opened {
		if p.from == port || p.to == port {
			delete(r.opened, p)
		}
	}
	delete(r.pending, port)
	for source, held := range r.pending {
		kept := held[:0:0]
		for _, item := range held {
			if item.target != port {
				kept = append(kept, item)
			}
		}
		r.pending[source] = kept
	}
}

// MembershipChanged drops a player's open paths and held packets when it
// moves between groups or rooms; key is its lobby.Peer Key. Called with
// Runtime.Mu held.
func (r *Relay) MembershipChanged(key any) {
	if key == nil {
		return
	}
	for _, port := range r.order {
		if r.leases[port].peer.Key == key {
			r.forgetPaths(port)
		}
	}
}

// peers indexes the lobby's relay peers by key.
func (r *Relay) peers() map[any]lobby.Peer {
	listed := r.lobby.RelayPeers()
	out := make(map[any]lobby.Peer, len(listed))
	for _, p := range listed {
		out[p.Key] = p
	}
	return out
}

func (r *Relay) live(key any) bool {
	if key == nil {
		return false
	}
	for _, p := range r.lobby.RelayPeers() {
		if p.Key == key {
			return true
		}
	}
	return false
}

// leaseLog is the relay logger with a lease's holder: account, real
// address, and the relay port it was given.
func (r *Relay) leaseLog(l *lease) *slog.Logger {
	return r.log.With("user", l.peer.Name, "ip", l.endpoint.Addr().String(), "port", int(l.endpoint.Port()),
		"relay_port", l.port)
}

func (r *Relay) retire(port int, reason string) {
	l := r.leases[port]
	delete(r.leases, port)
	for i, p := range r.order {
		if p == port {
			r.order = append(r.order[:i:i], r.order[i+1:]...)
			break
		}
	}
	r.forgetPaths(port)
	r.reuseAfter[port] = r.now().Add(ReuseDuration)
	r.leaseLog(l).Info("relay lease released", "reason", reason, "confirmed", l.confirmed,
		"packets", l.packets, "bytes", l.bytes)
}

// sweep expires held packets, departed players' leases and unconfirmed
// leases. Called with Runtime.Mu held.
func (r *Relay) sweep() {
	if s, ok := r.policy.(signals); ok {
		s.Expire()
	}
	now := r.now()
	for port, held := range r.pending {
		kept := held[:0:0]
		for _, item := range held {
			if item.expires.After(now) {
				kept = append(kept, item)
			}
		}
		if len(kept) > 0 {
			r.pending[port] = kept
		} else {
			delete(r.pending, port)
		}
	}
	r.settle()
	r.flush()
}

// flush advertises again, through the relay, the open rooms whose direct
// attempt just failed (adaptive mode), so the next guest's join reads the
// owner's relay endpoint: the owner's lease, held since its NAT proof, needs
// no new probe. Called with Runtime.Mu held.
func (r *Relay) flush() {
	d, ok := r.policy.(*directFirst)
	if !ok || r.closed {
		return
	}
	for rooms := d.takeFlipped(); len(rooms) > 0; rooms = d.takeFlipped() {
		for _, room := range rooms {
			if room.Relayed() || r.lobby.ActiveRoom(room.ID) != room {
				continue
			}
			if err := r.Room(room); err != nil {
				r.log.Warn("room not relayed", "room", room.ID, "owner", room.OwnerLabel(), "err", err)
				continue
			}
			if room.Relayed() {
				r.log.Info("room relayed", "room", room.ID, "owner", room.OwnerLabel(), "ip", room.PeerIP,
					"game_port", room.GamePort, "reason", "direct-failure")
				r.lobby.RelayedRoom(room)
			}
		}
	}
}

// held reports whether l is held for a signed-in player that is not bound
// to a relay peer.
func held(l *lease) bool { return l.peer.Key == nil }

// heldFor reports whether l is held for account name at address.
func heldFor(l *lease, name, address string) bool {
	return held(l) && l.peer.Address == address && storage.Fold(l.peer.Name) == storage.Fold(name)
}

// holder reports whether l belongs to peer: bound to its presence, or held
// for its account and address.
func holder(l *lease, peer lobby.Peer) bool {
	if held(l) {
		return peer.Key != nil && heldFor(l, peer.Name, peer.Address)
	}
	return l.peer.Key == peer.Key
}

// expired reports whether pending lease l outlived its confirmation window.
func (r *Relay) expired(l *lease) bool {
	limit := PendingDuration
	if held(l) {
		limit = SignInDuration
	}
	return !l.confirmed && r.now().Sub(l.created) > limit
}

// settle retires leases of players that are gone and leases left
// unconfirmed too long. A bound lease whose presence ended while its player
// stays signed in is held for it again (pending), so a player that leaves
// and rejoins the parent lobby keeps the mapping it proved at sign-in.
// Called with Runtime.Mu held.
func (r *Relay) settle() {
	if len(r.order) == 0 {
		return
	}
	peers := r.peers()
	for _, port := range append([]int(nil), r.order...) {
		l := r.leases[port]
		if !held(l) {
			if _, live := peers[l.peer.Key]; !live {
				if !r.lobby.SignedIn(l.peer.Address, l.peer.Name) {
					r.retire(port, "member-left")
					continue
				}
				l.peer.Key, l.confirmed, l.created = nil, false, r.now()
				r.forgetPaths(port)
				r.leaseLog(l).Info("relay lease pending", "reason", "member-left")
				continue
			}
		}
		switch {
		case held(l) && !r.lobby.SignedIn(l.peer.Address, l.peer.Name):
			r.retire(port, "signed-out")
		case r.expired(l):
			r.retire(port, "unconfirmed")
		}
	}
}

// Observe maps a NAT-token proof to a pending relay lease; the player's
// signed-in lobby publication (Confirm) admits it. A proof from a signed-in
// player that is not a relay peer yet (NAT discovery at sign-in) is held
// for that account and address until Confirm or Room binds it, the player
// signs out, or SignInDuration passes. It is a nat.Mapper and takes
// Runtime.Mu itself. In forced mode NAT reports the lease (Codec NATView)
// and a request the relay cannot lease is declined. In adaptive mode NAT
// always reports the observed endpoint, as without a relay, and a known
// player's lease is kept in reserve: if its host later fails, the relay
// routes it through that lease without a new probe.
func (r *Relay) Observe(request nat.Request, observed netip.AddrPort) (netip.AddrPort, bool) {
	r.rt.Mu.Lock()
	defer r.rt.Mu.Unlock()
	return r.observe(request, observed)
}

func (r *Relay) observe(request nat.Request, observed netip.AddrPort) (netip.AddrPort, bool) {
	observed = netip.AddrPortFrom(observed.Addr().Unmap(), observed.Port())
	unrouted := func() (netip.AddrPort, bool) {
		if r.cfg.Adaptive != nil && !r.closed {
			return observed, true
		}
		return netip.AddrPort{}, false
	}
	if r.closed || request.Product != r.product || request.SDK != r.sdk {
		return unrouted()
	}
	declined := func(reason string) (netip.AddrPort, bool) {
		if r.cfg.Adaptive == nil {
			r.log.Info("relay proof declined", "user", request.Username, "ip", observed.Addr().String(),
				"port", int(observed.Port()), "reason", reason)
		}
		return unrouted()
	}
	if observed.Addr() == r.cfg.Address {
		// Equal public addresses trigger the native same-NAT branch (187's
		// 3658). Local operators need a separate reachable relay IP alias.
		return declined("relay-address")
	}
	address := observed.Addr().String()
	var matches []lobby.Peer
	for _, p := range r.lobby.RelayPeers() {
		if p.Address == address && storage.Fold(p.Name) == storage.Fold(request.Username) {
			matches = append(matches, p)
		}
	}
	var peer lobby.Peer
	switch {
	case len(matches) == 1:
		peer = matches[0]
	case len(matches) > 1:
		return declined("ambiguous-player")
	case request.Username != "" && r.lobby.SignedIn(address, request.Username):
		// NAT discovery at sign-in, before the parent lobby (BiA, EiB, R6).
		peer = lobby.Peer{Name: request.Username, Address: address}
	default:
		return declined("not-signed-in")
	}
	if r.cfg.Adaptive == nil && !r.policy.RoutePlayer(peer) {
		return unrouted()
	}
	r.sweep()
	owns := func(l *lease) bool {
		return heldFor(l, peer.Name, address) || (peer.Key != nil && l.peer.Key == peer.Key)
	}
	for _, port := range r.order {
		if l := r.leases[port]; owns(l) && l.endpoint == observed {
			return r.natReply(observed, port), true
		}
	}
	reply := "relay"
	if r.cfg.Adaptive != nil {
		reply = "direct"
	}
	now := r.now()
	available := 0
	for port := r.cfg.First; port <= r.cfg.Last; port++ {
		if _, bound := r.writers[port]; !bound {
			continue
		}
		if _, leased := r.leases[port]; leased || r.reuseAfter[port].After(now) {
			continue
		}
		available = port
		break
	}
	if available == 0 {
		r.log.Warn("relay capacity exhausted", "user", peer.Name, "ip", observed.Addr().String(),
			"port", int(observed.Port()), "leases", len(r.leases))
		// Adaptive: direct, and not relayable until a later proof.
		return unrouted()
	}
	for _, port := range append([]int(nil), r.order...) {
		// At most one lease is held per signed-in account and address.
		if l := r.leases[port]; heldFor(l, peer.Name, address) {
			r.retire(port, "replaced")
		}
	}
	l := &lease{peer: lobby.Peer{Key: peer.Key, Name: peer.Name, Address: peer.Address}, endpoint: observed,
		port: available, created: now, tokens: PacketsPerSecond, budgetAt: now}
	r.leases[available] = l
	r.order = append(r.order, available)
	if held(l) {
		r.leaseLog(l).Info("relay lease opened", "reply", reply, "pending", "sign-in")
	} else {
		r.leaseLog(l).Info("relay lease opened", "reply", reply)
	}
	return r.natReply(observed, available), true
}

// natReply is the endpoint NAT reports for a lease on port: in adaptive mode
// the observed one; else the relay's, or with NATOwnAddress the client's own
// address.
func (r *Relay) natReply(observed netip.AddrPort, port int) netip.AddrPort {
	if r.cfg.Adaptive != nil {
		return observed
	}
	if r.ownAddress {
		return netip.AddrPortFrom(observed.Addr(), uint16(port))
	}
	return netip.AddrPortFrom(r.cfg.Address, uint16(port))
}

// ErrNoProof rejects player data that does not name the player's own
// NAT-proved relay lease.
var ErrNoProof = errors.New("relay endpoint has no matching NAT proof")

// Confirm admits the player's pending lease named by its published player
// data, binding a lease held for its sign-in to peer. In forced mode it
// returns the canonical record (naming the relay address); the data may
// name the relay address or, for a confirmed lease or with NATOwnAddress,
// the player's own address, and a rejection (rod_relay.py raised
// ValueError) closes the publishing connection. In adaptive mode the data is
// published unchanged (confirmDirect). Called with Runtime.Mu held.
func (r *Relay) Confirm(peer lobby.Peer, info []byte) ([]byte, error) {
	r.settle()
	if r.cfg.Adaptive != nil {
		return r.confirmDirect(peer, info)
	}
	parsed, err := r.codec.PlayerEndpoint(info)
	if errors.Is(err, ErrNoEndpoint) {
		return info, nil
	}
	if err != nil {
		return nil, err
	}
	return r.confirmRelayed(peer, info, parsed)
}

// confirmRelayed checks player data naming a relay lease and returns the
// canonical record.
func (r *Relay) confirmRelayed(peer lobby.Peer, info []byte, parsed Endpoint) ([]byte, error) {
	l := r.leases[parsed.Port]
	ownAddress := l != nil && (l.confirmed || r.ownAddress) && parsed.Address.String() == peer.Address
	if l == nil || !holder(l, peer) || !r.live(peer.Key) || !parsed.NAT ||
		(parsed.Address.IsValid() && parsed.Address != r.cfg.Address && !ownAddress) || r.expired(l) {
		r.log.Info("relay proof rejected", "user", peer.Name, "ip", peer.Address, "relay_port", parsed.Port,
			"nat", parsed.NAT, "advertised", parsed.Address.String())
		return nil, ErrNoProof
	}
	r.admit(l, peer)
	return r.codec.WithPlayerEndpoint(info, netip.AddrPortFrom(r.cfg.Address, uint16(l.port)))
}

// confirmDirect is Confirm in adaptive mode: the data is published
// unchanged, and data naming the player's own NAT-observed endpoint (the
// one its lease forwards to) confirms that lease, so the relay can route the
// player later without a new probe. Data that names another endpoint leaves
// the player direct-only; data naming the relay address is checked as in
// forced mode.
func (r *Relay) confirmDirect(peer lobby.Peer, info []byte) ([]byte, error) {
	parsed, err := r.codec.PlayerEndpoint(info)
	if err != nil || !parsed.NAT {
		return info, nil
	}
	if parsed.Address == r.cfg.Address {
		return r.confirmRelayed(peer, info, parsed)
	}
	if !r.live(peer.Key) {
		return info, nil
	}
	for _, port := range r.order {
		if l := r.leases[port]; holder(l, peer) && observedAt(l, parsed) && !r.expired(l) {
			r.admit(l, peer)
			return info, nil
		}
	}
	return info, nil
}

// observedAt reports whether published endpoint e is l's NAT-observed
// endpoint (only its port, for data without an address).
func observedAt(l *lease, e Endpoint) bool {
	if !e.Address.IsValid() {
		return e.Port == int(l.endpoint.Port())
	}
	return netip.AddrPortFrom(e.Address, uint16(e.Port)) == l.endpoint
}

// admit confirms l for peer, binding a held lease, and retires the player's
// older confirmed or held leases.
func (r *Relay) admit(l *lease, peer lobby.Peer) {
	var replaced []string
	for _, port := range append([]int(nil), r.order...) {
		if previous := r.leases[port]; previous != l && holder(previous, peer) && (previous.confirmed || held(previous)) {
			r.retire(port, "replaced")
			replaced = append(replaced, strconv.Itoa(port))
		}
	}
	if held(l) {
		l.peer = lobby.Peer{Key: peer.Key, Name: peer.Name, Address: peer.Address}
	}
	if !l.confirmed {
		l.confirmed = true
		r.leaseLog(l).Info("relay lease confirmed")
	}
	if len(replaced) > 0 {
		r.readvertise(peer, replaced)
	}
}

// readvertise moves the player's relayed rooms off its replaced lease ports
// onto its confirmed lease, so the next join reads a live endpoint.
func (r *Relay) readvertise(peer lobby.Peer, replaced []string) {
	owner := storage.Fold(peer.Name)
	seen := map[*lobby.Room]bool{}
	for _, p := range r.lobby.RelayPeers() {
		room := p.Room
		if room == nil || seen[room] || !room.Relayed() || room.Owner != owner || room.PeerIP != peer.Address ||
			!slices.Contains(replaced, room.GamePort) || r.lobby.ActiveRoom(room.ID) != room {
			continue
		}
		seen[room] = true
		if err := r.Room(room); err != nil {
			r.log.Warn("room not relayed", "room", room.ID, "owner", room.OwnerLabel(), "err", err)
			continue
		}
		r.log.Info("room relayed", "room", room.ID, "owner", room.OwnerLabel(), "ip", room.PeerIP,
			"game_port", room.GamePort, "reason", "lease-replaced")
		r.lobby.RelayedRoom(room)
	}
}

// ErrNoOwnerEndpoint rejects a room whose owner has no confirmed lease.
var ErrNoOwnerEndpoint = errors.New("relay room owner has no confirmed endpoint")

// Room advertises the owner's relay endpoint in a created, activated or
// updated room; ownership (PeerIP) stays real. A rejection (rod_relay.py
// raised ValueError) closes the owner's connection, before a created room
// is activated. An owner's pending lease on the room's registered game port
// is confirmed by it (a lease held for the owner's sign-in is bound to the
// owner's listed presence): the relay port in forced mode, the NAT-observed
// port in adaptive mode. In adaptive mode a room the policy keeps direct, or
// a direct room whose owner has no confirmed lease, is left alone. Called
// with Runtime.Mu held.
func (r *Relay) Room(room *lobby.Room) error {
	adaptive := r.cfg.Adaptive != nil
	if !adaptive && !r.policy.RouteRoom(room) {
		return nil
	}
	r.settle()
	var found, registered *lease
	for _, port := range r.order {
		// settle left only live bound leases and signed-in held ones.
		l := r.leases[port]
		if l.peer.Address != room.PeerIP || storage.Fold(l.peer.Name) != room.Owner {
			continue
		}
		if l.confirmed {
			found = l
			break
		}
		registeredPort := l.port
		if adaptive {
			registeredPort = int(l.endpoint.Port())
		}
		if registered == nil && room.GamePort == strconv.Itoa(registeredPort) && !r.expired(l) {
			registered = l
		}
	}
	if found == nil && registered != nil && held(registered) {
		if owner, ok := r.roomOwner(room); ok {
			registered.peer = owner
		} else {
			registered = nil
		}
	}
	if found == nil && registered != nil {
		// The registered game port names the owner's own pending lease (XIII
		// registers its NAT-reported port), as published player data does.
		found = registered
		if adaptive {
			found.confirmed = true
			r.leaseLog(found).Info("relay lease confirmed", "room", room.ID)
		}
	}
	if adaptive && !r.policy.RouteRoom(room) {
		return nil
	}
	if found == nil {
		if adaptive && !room.Relayed() {
			// The owner's data never named its NAT-observed endpoint.
			r.log.Debug("room not relayed", "room", room.ID, "owner", room.OwnerLabel(), "reason", "no-owner-lease")
			return nil
		}
		return ErrNoOwnerEndpoint
	}
	next := *room
	next.GamePort = strconv.Itoa(found.port)
	next.PublicAddress, next.LocalIP = r.cfg.Address.String(), r.cfg.Address.String()
	if err := r.codec.RelayRoom(&next, netip.AddrPortFrom(r.cfg.Address, uint16(found.port))); err != nil {
		return err
	}
	if !found.confirmed {
		found.confirmed = true
		r.leaseLog(found).Info("relay lease confirmed", "room", room.ID)
	}
	*room = next
	return nil
}

// roomOwner is the one relay peer with the room owner's account and
// address, without its room.
func (r *Relay) roomOwner(room *lobby.Room) (lobby.Peer, bool) {
	var owner lobby.Peer
	count := 0
	for _, p := range r.lobby.RelayPeers() {
		if p.Address == room.PeerIP && storage.Fold(p.Name) == room.Owner {
			owner = lobby.Peer{Key: p.Key, Name: p.Name, Address: p.Address}
			count++
		}
	}
	return owner, count == 1
}

// MemberEvent rewrites a lobby push for one viewer (lobby.Relay). Called
// with Runtime.Mu held; the event is shared between recipients and is never
// modified.
func (r *Relay) MemberEvent(event []gs.Value, viewer string) []gs.Value {
	return r.view(LobbyChannel, event, viewer)
}

// HostEvents rewrites host-channel notifications for the room's owner
// (hostchannel.Relay). Called with Runtime.Mu held.
func (r *Relay) HostEvents(room *lobby.Room, events [][]gs.Value) [][]gs.Value {
	out := make([][]gs.Value, 0, len(events))
	for _, event := range events {
		out = append(out, r.view(HostChannel, event, room.OwnerLabel()))
	}
	return out
}

// infoLease is the confirmed lease named by player data, or nil.
func (r *Relay) infoLease(info []byte) *lease {
	if len(info) == 0 {
		return nil
	}
	parsed, err := r.codec.PlayerEndpoint(info)
	if err != nil {
		return nil
	}
	if l := r.leases[parsed.Port]; l != nil && l.confirmed {
		return l
	}
	return nil
}

// view rewrites one member event for viewer. Each client keeps its real
// self address for the game's same-NAT comparison (187); other members
// appear at the relay, matching UDP sources. Adaptive mode: adaptiveView.
func (r *Relay) view(channel Channel, event []gs.Value, viewer string) []gs.Value {
	name, info, ok := r.codec.MemberEvent(channel, event)
	if !ok {
		return event
	}
	if r.cfg.Adaptive != nil {
		return r.adaptiveView(channel, event, name, info, viewer)
	}
	l := r.infoLease(info)
	if storage.Fold(name) == storage.Fold(viewer) {
		if l == nil || storage.Fold(l.peer.Name) != storage.Fold(viewer) {
			return event
		}
		real, err := parseIPv4(l.peer.Address)
		if err != nil {
			return event
		}
		return r.codec.ViewMemberEvent(channel, event,
			View{Self: true, Real: real, Relay: netip.AddrPortFrom(r.cfg.Address, uint16(l.port))})
	}
	v := View{Relay: netip.AddrPortFrom(r.cfg.Address, 0)}
	if l != nil && storage.Fold(l.peer.Name) == storage.Fold(name) {
		v.Relay = netip.AddrPortFrom(r.cfg.Address, uint16(l.port))
		v.Real, _ = parseIPv4(l.peer.Address)
	}
	return r.codec.ViewMemberEvent(channel, event, v)
}

// adaptiveView shows a routed member at the relay address and its lease
// port, with its endpoint in its player data rewritten by the codec (the
// stored data names its NAT-observed endpoint). A member the policy keeps
// direct (in a direct room, or a guest that joined its room before the room
// was relayed) is shown unchanged, and so is anyone to such a guest of the
// same room, which keeps its direct connections; a member's own event is
// never rewritten.
func (r *Relay) adaptiveView(channel Channel, event []gs.Value, name string, info []byte, viewer string) []gs.Value {
	if storage.Fold(name) == storage.Fold(viewer) {
		return event
	}
	l := r.memberLease(name, info)
	if l == nil {
		return event
	}
	peers := r.peers()
	member, ok := peers[l.peer.Key]
	if !ok || !r.policy.RoutePlayer(member) {
		return event
	}
	var seer lobby.Peer
	count := 0
	for _, p := range peers {
		if storage.Fold(p.Name) == storage.Fold(viewer) {
			seer = p
			count++
		}
	}
	if count == 1 && seer.Room != nil && seer.Room == member.Room && !r.policy.RoutePlayer(seer) {
		return event
	}
	real, _ := parseIPv4(l.peer.Address)
	return r.codec.ViewMemberEvent(channel, event, View{Real: real, Relay: netip.AddrPortFrom(r.cfg.Address, uint16(l.port))})
}

// memberLease is the confirmed lease of the member an event names: the one
// its player data names (its NAT-observed endpoint, or its relay port), or
// for an event without player data the member's only confirmed lease.
func (r *Relay) memberLease(name string, info []byte) *lease {
	parsed, err := r.codec.PlayerEndpoint(info)
	withEndpoint := len(info) > 0 && err == nil
	var only *lease
	count := 0
	for _, port := range r.order {
		l := r.leases[port]
		if !l.confirmed || storage.Fold(l.peer.Name) != storage.Fold(name) {
			continue
		}
		if !withEndpoint {
			only = l
			count++
			continue
		}
		if observedAt(l, parsed) || (l.port == parsed.Port && (parsed.Address == r.cfg.Address || !parsed.Address.IsValid())) {
			return l
		}
	}
	if !withEndpoint && count == 1 {
		return only
	}
	return nil
}

// forward relays one datagram received on port (the destination player's
// socket) from peer. Called with Runtime.Mu held; packet is not retained.
func (r *Relay) forward(port int, packet []byte, peer netip.AddrPort) {
	destination := r.leases[port]
	if r.closed || destination == nil || !destination.confirmed || len(packet) > MaxPacket {
		return
	}
	peers := r.peers()
	to, live := peers[destination.peer.Key]
	if !live {
		return
	}
	var source *lease
	count := 0
	for _, p := range r.order {
		l := r.leases[p]
		if _, live := peers[l.peer.Key]; l.confirmed && l.endpoint == peer && l != destination && live {
			source = l
			count++
		}
	}
	if count != 1 {
		return
	}
	from := peers[source.peer.Key]
	if !r.sameRoom(from, to) {
		return
	}
	now := r.now()
	elapsed := max(0, now.Sub(source.budgetAt).Seconds())
	source.tokens = min(PacketsPerSecond, source.tokens+elapsed*PacketsPerSecond)
	source.budgetAt = now
	if source.tokens < 1 {
		return
	}
	source.tokens--
	// The NAT probe opened a path to the discovery server, not to this
	// peer's relay socket. PCSX2's sockets backend (and filtering NATs)
	// admit that relay source only after a native outbound peer packet.
	// Hold a bounded initial burst until the reverse path is open.
	forward := path{source.port, destination.port}
	_, known := r.opened[forward]
	newlyOpened := !known
	r.opened[forward] = struct{}{}
	_, reverseOpen := r.opened[path{destination.port, source.port}]
	if reverseOpen {
		r.send(source, destination, packet)
	} else {
		var held []heldPacket
		for _, item := range r.pending[source.port] {
			if item.expires.After(now) {
				held = append(held, item)
			}
		}
		if len(held) < StartupPackets {
			held = append(held, heldPacket{destination.port, append([]byte(nil), packet...), now.Add(StartupDuration)})
		}
		r.pending[source.port] = held
	}
	held := r.pending[destination.port]
	delete(r.pending, destination.port)
	var remaining []heldPacket
	flushed := 0
	for _, item := range held {
		if !item.expires.After(now) {
			continue
		}
		if item.target == source.port {
			r.send(destination, source, item.payload)
			flushed++
		} else {
			remaining = append(remaining, item)
		}
	}
	if len(remaining) > 0 {
		r.pending[destination.port] = remaining
	}
	if newlyOpened && reverseOpen {
		r.log.Debug("relay path open", "room", from.Room.ID, "from", source.peer.Name,
			"to", destination.peer.Name, "from_port", source.port, "to_port", destination.port, "queued", flushed)
	}
}

// sameRoom requires both players in the same active room of this title, as
// the lobby records its members.
func (r *Relay) sameRoom(from, to lobby.Peer) bool {
	room := from.Room
	return room != nil && room == to.Room && room.Product == r.product && r.lobby.ActiveRoom(room.ID) == room
}

// send transmits from the source player's socket, preserving the endpoint
// the receiver opened through the GS member data.
func (r *Relay) send(source, destination *lease, packet []byte) {
	w := r.writers[source.port]
	if w == nil {
		return
	}
	_, _ = w.WriteToUDPAddrPort(packet, destination.endpoint)
	source.packets++
	source.bytes += len(packet)
}
