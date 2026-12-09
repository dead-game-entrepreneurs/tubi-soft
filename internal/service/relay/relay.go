// Package relay forwards UDP for authenticated room members of peer-hosted titles (docs/services/relay.md).
// All state is guarded by Runtime.Mu, held even while sending: UDP writes do not wait for a peer.
package relay

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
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
	// SignInDuration bounds a lease held for a signed-in player that is not (or no longer) a relay
	// peer, such as a NAT proof made at sign-in.
	SignInDuration   = 30 * time.Minute
	ReuseDuration    = 5 * time.Second
	PacketsPerSecond = 600
	StartupDuration  = 5 * time.Second
	StartupPackets   = 8
	SweepInterval    = 5 * time.Second
	// TrafficInterval is how often debug logging summarizes each relay port's traffic.
	TrafficInterval = time.Minute
	// MaxPorts bounds one title's pool.
	MaxPorts = 128
	// MaxAddressHeld bounds the held leases of lookups without a username from one address.
	MaxAddressHeld = 8
	// controlPacket is the largest datagram whose content debug logging shows.
	controlPacket = 16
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

// ErrNoEndpoint is Codec.PlayerEndpoint's error for valid player data naming no endpoint (XIII's
// empty self-join data), which is published unchanged.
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
	// Owner: the viewer owns the room the member is in (187's host introduces its players).
	Owner bool
	// Real is the member's own public address; invalid when unknown.
	Real netip.Addr
	// Relay is the member's relay endpoint: the relay address and the
	// member's confirmed lease port (0 when it holds none).
	Relay netip.AddrPort
}

// Codec is the title's endpoint codec: everything the relay reads from or
// writes into GS records. Native game datagrams pass through it only as a PacketRewriter.
type Codec interface {
	// PlayerEndpoint decodes published player data; an error other than
	// ErrNoEndpoint rejects it.
	PlayerEndpoint(info []byte) (Endpoint, error)
	// WithPlayerEndpoint returns a copy of valid player data naming
	// endpoint.
	WithPlayerEndpoint(info []byte, endpoint netip.AddrPort) ([]byte, error)
	// RelayRoom rewrites title records (GamePort and the addresses are set already) so guests dial
	// host; it is reapplied after every update, so it must be idempotent. An error rejects the room.
	RelayRoom(room *lobby.Room, host netip.AddrPort) error
	// MemberEvent reads the member name and player data (nil if none) of an event naming a member's
	// endpoint; ok=false leaves the event unchanged.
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
	// NATOwnAddress reports the client's own public address with its lease port; Confirm accepts it
	// (docs/services/relay.md#nat-reply-form).
	NATOwnAddress
)

// PacketRewriter is implemented by a Codec whose game names peer endpoints inside its own
// datagrams (187's 0x87 introduction). RewritePacket returns a rewritten copy of packet, or nil to
// forward it unchanged; member reports whether a relay port belongs to a player in the sender's
// room. See docs/services/relay.md#packet-rewriting.
type PacketRewriter interface {
	RewritePacket(packet []byte, relay netip.Addr, member func(port int) bool) []byte
}

// OwnerViewer is implemented by a Codec whose room owner must see its own room at its real
// address (docs/services/relay.md#title-codec).
type OwnerViewer interface {
	OwnerSeesRealAddress() bool
}

// LobbyPinger is implemented by a Codec whose players ping each other in the parent lobby
// (docs/services/relay.md#title-codec): the relay then forwards between members of one lobby.
type LobbyPinger interface {
	LobbyPings() bool
}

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

// freePort is the first bound pool port that is neither leased nor in its reuse delay, or 0.
func (r *Relay) freePort(now time.Time) int {
	for port := r.cfg.First; port <= r.cfg.Last; port++ {
		if _, bound := r.writers[port]; !bound {
			continue
		}
		if _, leased := r.leases[port]; leased || r.reuseAfter[port].After(now) {
			continue
		}
		return port
	}
	return 0
}

// Lobby is what the relay reads from the lobby (*lobby.Service).
type Lobby interface {
	// RelayPeers lists the signed-in players who may hold a lease.
	RelayPeers() []lobby.Peer
	ActiveRoom(id int) *lobby.Room
	// SignedIn reports whether a connection of the title from address is
	// signed in as account name.
	SignedIn(address, name string) bool
	// SignedInAccounts lists the accounts signed in from address (lookups without a username).
	SignedInAccounts(address string) []string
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

// Validate requires an IPv4 bind address, a reachable unicast IPv4 relay address and 2 to MaxPorts
// unprivileged pool ports.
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
	// peer is the holder (Room is not kept). A nil Key is a lease held for the signed-in player Name
	// at Address, pending until Confirm or Room binds it to the player's presence.
	peer      lobby.Peer
	endpoint  netip.AddrPort
	port      int
	created   time.Time
	confirmed bool
	tokens    float64
	budgetAt  time.Time
	packets   int
	bytes     int
	// early holds datagrams sent from this lease's endpoint before it was confirmed.
	early []earlyPacket
	// dropped counts datagrams refused on this relay port; logged* are the totals at the last summary.
	dropped                                int
	loggedPackets, loggedBytes, loggedDrop int
}

type heldPacket struct {
	target  int
	payload []byte
	expires time.Time
}

// earlyPacket is a datagram from a lease's NAT-proved endpoint before the lease is confirmed (a
// Brothers in Arms member pings the lobby before publishing its data); replayed on confirmation.
type earlyPacket struct {
	port    int
	payload []byte
	from    netip.AddrPort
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
	// version is the title's game version, which Brothers in Arms and Earned in Blood send where
	// the other titles send the SDK version.
	version string
	log     *slog.Logger
	// now is the clock; it must be monotonic (time.Now is).
	now func() time.Time
	// ownAddress: NAT replies name the client's own address (NATOwnAddress).
	ownAddress bool
	// rewriter edits forwarded datagrams (nil for most titles).
	rewriter PacketRewriter
	// lobbyPings forwards between members of one parent lobby (LobbyPinger).
	lobbyPings bool

	// Guarded by rt.Mu.
	writers    map[int]packetWriter
	leases     map[int]*lease
	order      []int // lease ports in allocation order, as Python dicts iterate
	reuseAfter map[int]time.Time
	// opened maps each path that has carried a packet to the room it was opened in.
	opened    map[path]*lobby.Room
	pending   map[int][]heldPacket
	trafficAt time.Time
	// packetLog enables the per-packet debug lines (the logger's level is fixed at startup).
	packetLog   bool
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
		sdk: rt.Info.SDKVersion, version: rt.Info.GameVersion, log: log, now: time.Now,
		writers: map[int]packetWriter{}, leases: map[int]*lease{}, reuseAfter: map[int]time.Time{},
		opened: map[path]*lobby.Room{}, pending: map[int][]heldPacket{},
		packetLog: log.Enabled(context.Background(), slog.LevelDebug),
	}
	if v, ok := codec.(NATViewer); ok {
		r.ownAddress = v.NATView() == NATOwnAddress
	}
	if rw, ok := codec.(PacketRewriter); ok {
		r.rewriter = rw
	}
	if lp, ok := codec.(LobbyPinger); ok {
		r.lobbyPings = lp.LobbyPings()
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

// Start binds the pool (closing it again on failure), then forwards and sweeps in the background
// until ctx ends or Close. A placeholder codec (Unsupported) refuses to start.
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

// Close stops forwarding, closes the sockets and forgets every lease. It waits for the goroutines,
// so it must not be called with Runtime.Mu held.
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

// MembershipChanged drops the open paths and held packets of the player whose lobby.Peer Key is
// key when its room changed; a membership event in the same room (XIII's host joining its own room)
// keeps them. Datagrams held before confirmation, from the player or addressed to it, are always
// dropped: they were sent under the old membership. Called with Runtime.Mu held.
func (r *Relay) MembershipChanged(key any) {
	if key == nil {
		return
	}
	moved, live := r.peers()[key]
	current := moved.Room
	for _, port := range r.order {
		if l := r.leases[port]; held(l) && live && heldFor(l, moved.Name, moved.Address) {
			l.early = nil // a sign-in lease held for the player: no paths yet
			continue
		}
		if r.leases[port].peer.Key != key {
			continue
		}
		r.leases[port].early = nil
		for _, other := range r.leases {
			other.early = slices.DeleteFunc(other.early, func(e earlyPacket) bool { return e.port == port })
		}
		for p, room := range r.opened {
			if (p.from == port || p.to == port) && (current == nil || room != current) {
				r.log.Debug("relay paths reset", "relay_port", port, "reason", "room-changed")
				r.forgetPaths(port)
				break
			}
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
		"packets", l.packets, "bytes", l.bytes, "dropped", l.dropped)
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
		if expired := len(held) - len(kept); expired > 0 {
			r.log.Debug("relay held packets expired", "from_port", port, "packets", expired)
		}
		if len(kept) > 0 {
			r.pending[port] = kept
		} else {
			delete(r.pending, port)
		}
	}
	for _, l := range r.leases {
		pruneEarly(l, now)
	}
	r.settle()
	r.flush()
	r.traffic(now)
}

// traffic logs, at debug and once per TrafficInterval, each relay port's packets, bytes and drops
// since its last summary. Called with Runtime.Mu held.
func (r *Relay) traffic(now time.Time) {
	if now.Sub(r.trafficAt) < TrafficInterval || !r.packetLog {
		return
	}
	r.trafficAt = now
	for _, port := range r.order {
		l := r.leases[port]
		packets, bytes, dropped := l.packets-l.loggedPackets, l.bytes-l.loggedBytes, l.dropped-l.loggedDrop
		if packets == 0 && dropped == 0 {
			continue
		}
		l.loggedPackets, l.loggedBytes, l.loggedDrop = l.packets, l.bytes, l.dropped
		r.leaseLog(l).Debug("relay traffic", "confirmed", l.confirmed, "packets", packets, "bytes", bytes,
			"dropped", dropped, "total_packets", l.packets)
	}
}

// flush advertises again the open rooms whose direct attempt just failed
// (docs/services/relay.md#advertising-a-failed-room). Called with Runtime.Mu held.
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

// heldFor reports whether l is held for account name at address; a lease from a lookup without a
// username (no name) is held for any account at its address, which claims it by publishing its port.
func heldFor(l *lease, name, address string) bool {
	return held(l) && l.peer.Address == address && (l.peer.Name == "" || storage.Fold(l.peer.Name) == storage.Fold(name))
}

// signedIn reports a connection signed in from address as name, or anyone known there (signed in
// or a relay peer) for no name.
func (r *Relay) signedIn(address, name string) bool {
	if name != "" {
		return r.lobby.SignedIn(address, name)
	}
	if len(r.lobby.SignedInAccounts(address)) > 0 {
		return true
	}
	for _, p := range r.lobby.RelayPeers() {
		if p.Address == address {
			return true
		}
	}
	return false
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

// settle retires departed and long-unconfirmed leases; a departed player still signed in keeps its
// lease pending (docs/services/relay.md#flow, step 7). Called with Runtime.Mu held.
func (r *Relay) settle() {
	if len(r.order) == 0 {
		return
	}
	peers := r.peers()
	for _, port := range append([]int(nil), r.order...) {
		l := r.leases[port]
		if !held(l) {
			if _, live := peers[l.peer.Key]; !live {
				if !r.signedIn(l.peer.Address, l.peer.Name) {
					r.retire(port, "member-left")
					continue
				}
				l.peer.Key, l.confirmed, l.created, l.early = nil, false, r.now(), nil
				r.forgetPaths(port)
				r.leaseLog(l).Info("relay lease pending", "reason", "member-left")
				continue
			}
		}
		switch {
		case held(l) && !r.signedIn(l.peer.Address, l.peer.Name):
			r.retire(port, "signed-out")
		case r.expired(l):
			r.retire(port, "unconfirmed")
		}
	}
}

// Observe is the nat.Mapper: a known player's NAT proof leases a pool port (docs/services/relay.md#flow,
// step 1). It takes Runtime.Mu itself.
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
	if r.closed {
		return unrouted()
	}
	declined := func(reason string) (netip.AddrPort, bool) {
		if r.cfg.Adaptive == nil {
			r.log.Info("relay proof declined", "user", request.Username, "ip", observed.Addr().String(),
				"port", int(observed.Port()), "reason", reason)
		}
		return unrouted()
	}
	// The lookup's last field is the SDK version (XIII, R6, 187) or the game version ("1.0":
	// Brothers in Arms and Earned in Blood, [id, user, product, "1.0"]).
	if request.Product != r.product || (request.SDK != r.sdk && (r.version == "" || request.SDK != r.version)) {
		return declined("other-title")
	}
	if observed.Addr() == r.cfg.Address {
		// Equal public addresses trigger the native same-NAT branch (187's
		// 3658). Local operators need a separate reachable relay IP alias.
		return declined("relay-address")
	}
	address := observed.Addr().String()
	var peer lobby.Peer
	if request.Username == "" {
		// No username (XIII): the proof is held for its address and the account there that publishes
		// its port claims it, so consoles sharing a public IP each get their own lease.
		if !r.signedIn(address, "") {
			return declined("not-signed-in")
		}
		peer = lobby.Peer{Address: address}
	} else {
		var matches []lobby.Peer
		for _, p := range r.lobby.RelayPeers() {
			if p.Address == address && storage.Fold(p.Name) == storage.Fold(request.Username) {
				matches = append(matches, p)
			}
		}
		switch {
		case len(matches) == 1:
			peer = matches[0]
		case len(matches) > 1:
			return declined("ambiguous-player")
		case r.lobby.SignedIn(address, request.Username):
			// NAT discovery at sign-in, before the parent lobby (BiA, EiB, R6).
			peer = lobby.Peer{Name: request.Username, Address: address}
		default:
			return declined("not-signed-in")
		}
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
	available := r.freePort(now)
	if available == 0 {
		r.log.Warn("relay capacity exhausted", "user", peer.Name, "ip", observed.Addr().String(),
			"port", int(observed.Port()), "leases", len(r.leases))
		// Adaptive: direct, and not relayable until a later proof.
		return unrouted()
	}
	// A NAT claim proves no account: keep the oldest held proof and replace only a later candidate.
	// Address-held proofs (no username) are one per console, bounded per address instead.
	var candidates []int
	for _, port := range r.order {
		if heldFor(r.leases[port], peer.Name, address) {
			candidates = append(candidates, port)
		}
	}
	switch {
	case peer.Key == nil && peer.Name == "":
		for len(candidates) >= MaxAddressHeld {
			r.retire(candidates[0], "replaced")
			candidates = candidates[1:]
		}
	case len(candidates) > 1:
		for _, port := range candidates[1:] {
			r.retire(port, "replaced")
		}
	}
	// A live player keeps one pending lease: a proof from a new endpoint replaces it.
	if peer.Key != nil {
		for _, port := range append([]int(nil), r.order...) {
			if l := r.leases[port]; l != nil && l.peer.Key == peer.Key && !l.confirmed {
				r.retire(port, "replaced")
			}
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

// natReply is what NAT reports for a lease on port: the observed endpoint in adaptive mode, else
// the relay address (or with NATOwnAddress the client's own) and port.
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

// Confirm admits the lease the player's published data names (docs/services/relay.md#flow, step 2) and
// returns the data to store; an error closes the connection. Called with Runtime.Mu held.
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

// confirmDirect is Confirm in adaptive mode: data is published unchanged and confirms the lease
// observed at the endpoint it names; data naming the relay address is checked as in forced mode.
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
		// Address-held leases (no name) belong to other consoles at the address until claimed.
		if previous := r.leases[port]; previous != l && holder(previous, peer) &&
			(previous.confirmed || held(previous) && previous.peer.Name != "") {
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
	r.readvertise(peer, replaced)
	r.replayEarly(l)
}

// readvertise moves the player's relayed rooms off replaced lease ports and, in adaptive mode,
// relays its failed rooms still direct for want of a lease.
func (r *Relay) readvertise(peer lobby.Peer, replaced []string) {
	owner := storage.Fold(peer.Name)
	seen := map[*lobby.Room]bool{}
	for _, p := range r.lobby.RelayPeers() {
		room := p.Room
		if room == nil || seen[room] || room.Owner != owner || room.PeerIP != peer.Address ||
			r.lobby.ActiveRoom(room.ID) != room {
			continue
		}
		reason := "lease-replaced"
		switch {
		case room.Relayed() && slices.Contains(replaced, room.GamePort):
		case !room.Relayed() && r.cfg.Adaptive != nil && r.policy.RouteRoom(room):
			reason = "direct-failure"
		default:
			continue
		}
		seen[room] = true
		if err := r.Room(room); err != nil {
			r.log.Warn("room not relayed", "room", room.ID, "owner", room.OwnerLabel(), "err", err)
			continue
		}
		if room.Relayed() {
			r.log.Info("room relayed", "room", room.ID, "owner", room.OwnerLabel(), "ip", room.PeerIP,
				"game_port", room.GamePort, "reason", reason)
			r.lobby.RelayedRoom(room)
		}
	}
}

// ErrNoOwnerEndpoint rejects a room whose owner has no confirmed lease.
var ErrNoOwnerEndpoint = errors.New("relay room owner has no confirmed endpoint")

// Room advertises the owner's relay endpoint in a routed room, keeping PeerIP real
// (docs/services/relay.md#flow, step 3). Called with Runtime.Mu held.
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
		// An address-held lease (no name) is claimed only by its port, below.
		if l.peer.Address != room.PeerIP || storage.Fold(l.peer.Name) != room.Owner && !(held(l) && l.peer.Name == "") {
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
	r.replayEarly(found)
	if r.packetLog {
		info := string(next.Info)
		if i := strings.IndexByte(info, 0); i >= 0 {
			info = info[:i]
		}
		r.log.Debug("relay room rewritten", "room", room.ID, "game_port", next.GamePort, "address", next.PublicAddress,
			"info", strconv.Quote(info))
	}
	return nil
}

// OwnerRoom is a relayed room as its OwnerViewer owner sees it (real address, relay port), else
// room. Called with Runtime.Mu held.
func (r *Relay) OwnerRoom(room *lobby.Room) *lobby.Room {
	v, ok := r.codec.(OwnerViewer)
	if !ok || !v.OwnerSeesRealAddress() || !room.Relayed() {
		return room
	}
	real, err := parseIPv4(room.PeerIP)
	port, perr := strconv.Atoi(room.GamePort)
	if err != nil || perr != nil || port < 1 || port > 65535 {
		return room
	}
	view := *room
	view.PublicAddress, view.LocalIP = "", room.PeerIP
	if err := r.codec.RelayRoom(&view, netip.AddrPortFrom(real, uint16(port))); err != nil {
		return room
	}
	return &view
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

// MemberEvent rewrites a lobby push for one viewer (lobby.Relay); the shared event is never
// modified. Called with Runtime.Mu held.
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

// view rewrites one member event for viewer (docs/services/relay.md#flow, step 4); a client keeps
// its real self address for 187's same-NAT comparison.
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
		if p, live := r.peers()[l.peer.Key]; live && p.Room != nil && p.Room.Owner == storage.Fold(viewer) {
			v.Owner = true
		}
	}
	return r.codec.ViewMemberEvent(channel, event, v)
}

// adaptiveView shows a routed member at its relay lease; a member kept direct, anyone to a direct
// guest of the same room, and a member's own event are unchanged (docs/services/relay.md#decisions).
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
	owner := member.Room != nil && member.Room.Owner == storage.Fold(viewer)
	return r.codec.ViewMemberEvent(channel, event, View{Real: real, Relay: netip.AddrPortFrom(r.cfg.Address, uint16(l.port)),
		Owner: owner})
}

// memberLease is the confirmed lease of the member an event names: the one its player data names,
// or without data the member's only confirmed lease.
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
	drop := func(reason string) {
		if destination != nil {
			destination.dropped++
		}
		if !r.packetLog {
			return
		}
		r.log.Debug("relay packet dropped", "relay_port", port, "ip", peer.Addr().String(), "port", int(peer.Port()),
			"bytes", len(packet), "reason", reason)
	}
	switch {
	case r.closed:
		return
	case destination == nil:
		drop("no-lease")
		return
	case !destination.confirmed:
		drop("unconfirmed-destination")
		return
	case len(packet) > MaxPacket:
		drop("too-large")
		return
	}
	peers := r.peers()
	to, live := peers[destination.peer.Key]
	if !live {
		drop("destination-gone")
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
	if count == 0 {
		pending := r.pendingSource(peer)
		if pending != nil {
			pruneEarly(pending, r.now())
		}
		if pending != nil && len(pending.early) < StartupPackets {
			pending.early = append(pending.early, earlyPacket{port, append([]byte(nil), packet...), peer,
				r.now().Add(StartupDuration)})
			r.log.Debug("relay packet early", "from", pending.peer.Name, "from_port", pending.port, "relay_port", port,
				"bytes", len(packet), "held", len(pending.early))
			return
		}
		drop("unknown-source")
		return
	}
	if count > 1 {
		drop("ambiguous-source")
		return
	}
	from := peers[source.peer.Key]
	if !r.sameRoom(from, to) {
		drop("not-same-room")
		return
	}
	now := r.now()
	elapsed := max(0, now.Sub(source.budgetAt).Seconds())
	source.tokens = min(PacketsPerSecond, source.tokens+elapsed*PacketsPerSecond)
	source.budgetAt = now
	if source.tokens < 1 {
		drop("rate-limit")
		return
	}
	source.tokens--
	if r.rewriter != nil {
		member := func(port int) bool {
			l := r.leases[port]
			if l == nil || !l.confirmed {
				return false
			}
			p, live := peers[l.peer.Key]
			return live && r.sameRoom(from, p)
		}
		if out := r.rewriter.RewritePacket(packet, r.cfg.Address, member); out != nil {
			r.log.Debug("relay packet rewritten", "from", source.peer.Name, "from_port", source.port,
				"to", destination.peer.Name, "to_port", destination.port, "bytes", len(out))
			packet = out
		}
	}
	// Filtering NATs (and PCSX2's sockets backend) admit this relay source only after an outbound
	// peer packet; the NAT probe went to the discovery server. Hold a burst until the reverse path opens.
	forward := path{source.port, destination.port}
	_, known := r.opened[forward]
	newlyOpened := !known
	r.opened[forward] = from.Room
	reverseRoom, reverseOpen := r.opened[path{destination.port, source.port}]
	reverseOpen = reverseOpen && reverseRoom == from.Room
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
			args := []any{"from", source.peer.Name, "from_port", source.port, "to", destination.peer.Name,
				"to_port", destination.port, "bytes", len(packet), "held", len(held)}
			if len(packet) <= controlPacket {
				args = append(args, "payload", hex.EncodeToString(packet))
			}
			r.log.Debug("relay packet held", args...)
		} else {
			drop("startup-queue-full")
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
	if flushed > 0 {
		r.log.Debug("relay held packets flushed", "from", destination.peer.Name, "from_port", destination.port,
			"to", source.peer.Name, "to_port", source.port, "packets", flushed)
	}
	if newlyOpened && reverseOpen {
		room := 0
		if from.Room != nil {
			room = from.Room.ID
		}
		r.log.Debug("relay path open", "room", room, "from", source.peer.Name,
			"to", destination.peer.Name, "from_port", source.port, "to_port", destination.port, "queued", flushed)
	}
}

// pendingSource is the unconfirmed, unexpired lease whose NAT-proved endpoint is from, or nil.
func (r *Relay) pendingSource(from netip.AddrPort) *lease {
	for _, p := range r.order {
		if l := r.leases[p]; !l.confirmed && l.endpoint == from && !r.expired(l) {
			return l
		}
	}
	return nil
}

// pruneEarly drops l's early datagrams that have expired.
func pruneEarly(l *lease, now time.Time) {
	kept := l.early[:0]
	for _, e := range l.early {
		if e.expires.After(now) {
			kept = append(kept, e)
		}
	}
	clear(l.early[len(kept):])
	l.early = kept
}

// replayEarly forwards the datagrams l's endpoint sent before l was confirmed. Called with
// Runtime.Mu held, after confirmation.
func (r *Relay) replayEarly(l *lease) {
	early := l.early
	l.early = nil
	now := r.now()
	for _, e := range early {
		if e.expires.After(now) {
			r.forward(e.port, e.payload, e.from)
		}
	}
}

// sameRoom requires both players in the same active room of this title, as
// the lobby records its members.
func (r *Relay) sameRoom(from, to lobby.Peer) bool {
	room := from.Room
	if room == nil && to.Room == nil && r.lobbyPings {
		return sameLobby(from, to)
	}
	return room != nil && room == to.Room && room.Product == r.product && r.lobby.ActiveRoom(room.ID) == room
}

// sameLobby reports two members of one parent lobby, outside any room.
func sameLobby(from, to lobby.Peer) bool {
	a, ok := from.Key.(*lobby.LobbyMember)
	b, ok2 := to.Key.(*lobby.LobbyMember)
	return ok && ok2 && a.Lobby != "" && a.Lobby == b.Lobby && a.Product == b.Product
}

// send transmits from the source player's socket, preserving the endpoint
// the receiver opened through the GS member data.
func (r *Relay) send(source, destination *lease, packet []byte) {
	w := r.writers[source.port]
	if w == nil {
		return
	}
	if _, err := w.WriteToUDPAddrPort(packet, destination.endpoint); err != nil {
		r.log.Debug("relay send failed", "from", source.peer.Name, "from_port", source.port, "to", destination.peer.Name,
			"to_port", destination.port, "ip", destination.endpoint.Addr().String(),
			"port", int(destination.endpoint.Port()), "err", err)
		return
	}
	source.packets++
	source.bytes += len(packet)
	if !r.packetLog {
		return
	}
	args := []any{"from", source.peer.Name, "from_port", source.port, "to", destination.peer.Name,
		"to_port", destination.port, "ip", destination.endpoint.Addr().String(),
		"port", int(destination.endpoint.Port()), "bytes", len(packet)}
	if len(packet) <= controlPacket {
		// Peer-opening and connect packets are tiny; larger gameplay packets are never logged.
		args = append(args, "payload", hex.EncodeToString(packet))
	}
	r.log.Debug("relay packet forwarded", args...)
}
