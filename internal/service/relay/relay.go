// Package relay is the optional forced peer relay: opt-in opaque UDP
// forwarding for authenticated room members (the Python service's
// rod_relay.py, made generic over the title).
//
// Each UDP socket of the pool represents one player to the others. Source
// mappings are proved through GS NAT tokens (Observe is a nat.Mapper) and
// then confirmed on that player's signed-in lobby connection. Native game
// datagrams are never decoded or rewritten; the title's Codec reads and
// rewrites only the GS records that name endpoints.
//
// Concurrency: all relay state is guarded by the game runtime's Runtime.Mu.
// The lobby calls MemberEvent, MembershipChanged, Confirm and Room with it
// held; Observe (from the NAT service), the receive loops and the sweep timer
// take it themselves. Datagrams are sent with it held: UDP writes do not wait
// for a peer.
package relay

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/nat"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

const (
	MaxPacket        = 2048
	PendingDuration  = 30 * time.Second
	ReuseDuration    = 5 * time.Second
	PacketsPerSecond = 600
	StartupDuration  = 5 * time.Second
	StartupPackets   = 8
	SweepInterval    = 5 * time.Second
	maxRelayPorts    = 128
)

// Endpoint is the relay endpoint a player's published data names.
type Endpoint struct {
	// NAT reports that the player published a NAT-negotiated endpoint.
	NAT     bool
	Address netip.Addr
	Port    int
}

// Codec is the title's endpoint codec: everything the relay reads from or
// writes into GS records. Native game datagrams never pass through it.
type Codec interface {
	// PlayerEndpoint decodes published player data; an error rejects it.
	PlayerEndpoint(info []byte) (Endpoint, error)
	// WithPlayerAddress returns a copy of valid player data naming address.
	WithPlayerAddress(info []byte, address netip.Addr) []byte
	// WithRoomPort returns a copy of a room's session data advertising the
	// owner's game port; an error rejects the room.
	WithRoomPort(info []byte, port int) ([]byte, error)
	// MemberEvent reads a member-joined lobby event: the member's name and
	// player data. ok=false leaves the event unchanged.
	MemberEvent(event []gs.Value) (name string, info []byte, ok bool)
	// SelfMemberEvent returns a copy of a member event carrying info.
	SelfMemberEvent(event []gs.Value, info []byte) []gs.Value
	// RelayedMemberEvent returns a copy of a member event whose addresses
	// are the relay address.
	RelayedMemberEvent(event []gs.Value, address string) []gs.Value
}

// Lobby is what the relay reads from the lobby (*lobby.Service).
type Lobby interface {
	// LobbyMembers lists this title's signed-in parent-lobby members.
	LobbyMembers() []*lobby.LobbyMember
	ActiveRoom(id int) *lobby.Room
}

// Config is the validated <prefix>_* configuration.
type Config struct {
	// Bind is the local address of the relay sockets.
	Bind netip.Addr
	// Address is the advertised relay address.
	Address     netip.Addr
	First, Last int
}

// LoadConfig reads <prefix>_MODE ("direct", the default, or "relay"),
// <prefix>_BIND_IP (default TUBISOFT_BIND_IP, then 0.0.0.0),
// <prefix>_ADVERTISE_IP (default advertiseIP), <prefix>_FIRST_PORT (30400)
// and <prefix>_LAST_PORT (30431); prefix is for example TUBISOFT_ROD_RELAY.
// It returns nil in direct mode. enabled reports whether the title is in
// TUBISOFT_GAMES; reserved are the other configured service ports.
func LoadConfig(getenv func(string) (string, bool), prefix, advertiseIP string, enabled bool, reserved []int) (*Config, error) {
	lookup := func(name, def string) string {
		if v, ok := getenv(name); ok {
			return v
		}
		return def
	}
	mode := lookup(prefix+"_MODE", "direct")
	if mode == "direct" {
		return nil, nil
	}
	if mode != "relay" || !enabled {
		return nil, fmt.Errorf("%s requires mode relay and an enabled title", prefix)
	}
	bindText := lookup(prefix+"_BIND_IP", lookup("TUBISOFT_BIND_IP", "0.0.0.0"))
	bind, err := parseIPv4(bindText)
	if err != nil {
		return nil, fmt.Errorf("%s_BIND_IP: %w", prefix, err)
	}
	public, err := parseIPv4(lookup(prefix+"_ADVERTISE_IP", advertiseIP))
	if err != nil {
		return nil, fmt.Errorf("%s_ADVERTISE_IP: %w", prefix, err)
	}
	first, err := strconv.Atoi(strings.TrimSpace(lookup(prefix+"_FIRST_PORT", "30400")))
	if err != nil {
		return nil, fmt.Errorf("%s_FIRST_PORT must be an integer", prefix)
	}
	last, err := strconv.Atoi(strings.TrimSpace(lookup(prefix+"_LAST_PORT", "30431")))
	if err != nil {
		return nil, fmt.Errorf("%s_LAST_PORT must be an integer", prefix)
	}
	if public.IsUnspecified() || public.IsMulticast() || public.IsLoopback() || public == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
		return nil, fmt.Errorf("%s requires a reachable unicast address", prefix)
	}
	if !(1024 <= first && first < last && last <= 65535) || last-first+1 > maxRelayPorts {
		return nil, fmt.Errorf("%s pool must contain 2 to 128 unprivileged ports", prefix)
	}
	for _, port := range reserved {
		if first <= port && port <= last {
			return nil, fmt.Errorf("%s pool overlaps a service port", prefix)
		}
	}
	return &Config{Bind: bind, Address: public, First: first, Last: last}, nil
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
	member    *lobby.LobbyMember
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

// Relay is one title's forced relay. It implements lobby.Relay, and Observe
// is a nat.Mapper.
type Relay struct {
	cfg     Config
	rt      *service.Runtime
	lobby   Lobby
	codec   Codec
	product string
	sdk     string
	log     *slog.Logger
	// now is the clock; it must be monotonic (time.Now is).
	now func() time.Time

	// Guarded by rt.Mu.
	writers    map[int]packetWriter
	leases     map[int]*lease
	order      []int // lease ports in allocation order, as Python dicts iterate
	reuseAfter map[int]time.Time
	opened     map[path]struct{}
	pending    map[int][]heldPacket
	closed     bool

	conns  []*net.UDPConn
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

var (
	_ lobby.Relay = (*Relay)(nil)
	_ nat.Mapper  = (*Relay)(nil).Observe
)

// New creates a relay for one runtime. NAT proofs are accepted only for the
// runtime's product and SDK version.
func New(rt *service.Runtime, cfg *Config, members Lobby, codec Codec) *Relay {
	log := rt.Log
	if log == nil {
		log = slog.Default()
	}
	return &Relay{
		cfg: *cfg, rt: rt, lobby: members, codec: codec, product: rt.Info.Product, sdk: rt.Info.SDKVersion,
		log: log, now: time.Now,
		writers: map[int]packetWriter{}, leases: map[int]*lease{}, reuseAfter: map[int]time.Time{},
		opened: map[path]struct{}{}, pending: map[int][]heldPacket{},
	}
}

// Start binds every pool port, then forwards datagrams and sweeps leases in
// the background until ctx ends or Close is called. On a bind failure every
// socket opened so far is closed.
func (r *Relay) Start(ctx context.Context) error {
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
	r.log.Info("relay listening", "address", r.cfg.Address.String(), "ports",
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

// MembershipChanged drops a member's open paths and held packets when it
// moves between groups. Called with Runtime.Mu held.
func (r *Relay) MembershipChanged(member *lobby.LobbyMember) {
	for _, port := range r.order {
		if r.leases[port].member == member {
			r.forgetPaths(port)
		}
	}
}

func (r *Relay) liveSet() map[*lobby.LobbyMember]bool {
	live := map[*lobby.LobbyMember]bool{}
	for _, m := range r.lobby.LobbyMembers() {
		live[m] = true
	}
	return live
}

func (r *Relay) live(member *lobby.LobbyMember) bool {
	for _, m := range r.lobby.LobbyMembers() {
		if m == member {
			return true
		}
	}
	return false
}

// leaseLog is the relay logger with a lease's holder: account, real
// address, and the relay port it was given.
func (r *Relay) leaseLog(l *lease) *slog.Logger {
	return r.log.With("user", l.member.Name, "ip", l.endpoint.Addr().String(), "port", int(l.endpoint.Port()),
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

// sweep expires held packets, departed members' leases and unconfirmed
// leases. Called with Runtime.Mu held.
func (r *Relay) sweep() {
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
	for _, port := range append([]int(nil), r.order...) {
		l := r.leases[port]
		switch {
		case !r.live(l.member):
			r.retire(port, "member-left")
		case !l.confirmed && now.Sub(l.created) > PendingDuration:
			r.retire(port, "unconfirmed")
		}
	}
}

// Observe maps a NAT-token proof to a pending relay lease; the player's
// signed-in lobby publication (Confirm) admits it. It is a nat.Mapper and
// takes Runtime.Mu itself.
func (r *Relay) Observe(request nat.Request, observed netip.AddrPort) (netip.AddrPort, bool) {
	r.rt.Mu.Lock()
	defer r.rt.Mu.Unlock()
	return r.observe(request, observed)
}

func (r *Relay) observe(request nat.Request, observed netip.AddrPort) (netip.AddrPort, bool) {
	if r.closed || request.Product != r.product || request.SDK != r.sdk {
		return netip.AddrPort{}, false
	}
	observed = netip.AddrPortFrom(observed.Addr().Unmap(), observed.Port())
	address := observed.Addr().String()
	var members []*lobby.LobbyMember
	for _, m := range r.lobby.LobbyMembers() {
		if m.Address == address && storage.Fold(m.Name) == storage.Fold(request.Username) {
			members = append(members, m)
		}
	}
	if len(members) != 1 || observed.Addr() == r.cfg.Address {
		// Equal public addresses trigger the native same-NAT branch (187's
		// 3658). Local operators need a separate reachable relay IP alias.
		return netip.AddrPort{}, false
	}
	member := members[0]
	r.sweep()
	for _, port := range r.order {
		if l := r.leases[port]; l.member == member && l.endpoint == observed {
			return netip.AddrPortFrom(r.cfg.Address, uint16(port)), true
		}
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
		r.log.Warn("relay capacity exhausted", "user", member.Name, "ip", observed.Addr().String(),
			"port", int(observed.Port()), "leases", len(r.leases))
		return netip.AddrPort{}, false
	}
	l := &lease{member: member, endpoint: observed, port: available, created: now,
		tokens: PacketsPerSecond, budgetAt: now}
	r.leases[available] = l
	r.order = append(r.order, available)
	r.leaseLog(l).Info("relay lease opened")
	return netip.AddrPortFrom(r.cfg.Address, uint16(available)), true
}

// ErrNoProof rejects player data that does not name the member's own
// NAT-proved relay lease.
var ErrNoProof = errors.New("relay endpoint has no matching NAT proof")

// Confirm admits the member's pending lease named by its published player
// data and returns the canonical record (naming the relay address). A
// rejection (rod_relay.py raised ValueError) closes the publishing
// connection. Called with Runtime.Mu held.
func (r *Relay) Confirm(member *lobby.LobbyMember, info []byte) ([]byte, error) {
	parsed, err := r.codec.PlayerEndpoint(info)
	if err != nil {
		return nil, err
	}
	l := r.leases[parsed.Port]
	selfView := l != nil && l.confirmed && parsed.Address.String() == member.Address
	if l == nil || l.member != member || !r.live(member) || !parsed.NAT ||
		(parsed.Address != r.cfg.Address && !selfView) ||
		(!l.confirmed && r.now().Sub(l.created) > PendingDuration) {
		r.log.Info("relay proof rejected", "user", member.Name, "ip", member.Address, "relay_port", parsed.Port,
			"nat", parsed.NAT, "advertised", parsed.Address.String())
		return nil, ErrNoProof
	}
	for _, port := range append([]int(nil), r.order...) {
		if previous := r.leases[port]; previous.member == member && previous != l && previous.confirmed {
			r.retire(port, "replaced")
		}
	}
	if !l.confirmed {
		l.confirmed = true
		r.leaseLog(l).Info("relay lease confirmed")
	}
	return r.codec.WithPlayerAddress(info, r.cfg.Address), nil
}

// ErrNoOwnerEndpoint rejects a room whose owner has no confirmed lease.
var ErrNoOwnerEndpoint = errors.New("relay room owner has no confirmed endpoint")

// Room advertises the owner's relay endpoint in a created or updated room;
// ownership (PeerIP) stays real. A rejection (rod_relay.py raised
// ValueError) closes the owner's connection, before a created room is
// activated. Called with Runtime.Mu held.
func (r *Relay) Room(room *lobby.Room) error {
	var found *lease
	for _, port := range r.order {
		l := r.leases[port]
		if l.confirmed && r.live(l.member) && l.member.Address == room.PeerIP && storage.Fold(l.member.Name) == room.Owner {
			found = l
			break
		}
	}
	if found == nil {
		return ErrNoOwnerEndpoint
	}
	info, err := r.codec.WithRoomPort(room.Info, found.port)
	if err != nil {
		return err
	}
	room.Info, room.GamePort = info, strconv.Itoa(found.port)
	room.PublicAddress, room.LocalIP = r.cfg.Address.String(), r.cfg.Address.String()
	return nil
}

// MemberEvent rewrites a member-joined event for one viewer. Each client
// keeps its real self address for the game's same-NAT comparison. Other
// members appear at the relay, matching UDP sources. Called with Runtime.Mu
// held; the event is shared between recipients and is never modified.
func (r *Relay) MemberEvent(event []gs.Value, viewer string) []gs.Value {
	name, info, ok := r.codec.MemberEvent(event)
	if !ok {
		return event
	}
	if storage.Fold(name) == storage.Fold(viewer) {
		if len(info) == 0 {
			return event
		}
		parsed, err := r.codec.PlayerEndpoint(info)
		if err != nil {
			return event
		}
		l := r.leases[parsed.Port]
		if l == nil || !l.confirmed || storage.Fold(l.member.Name) != storage.Fold(viewer) {
			return event
		}
		// 187's 0x00463560 compares the SDK's NAT words, including self.
		// Equal relay IPs make it announce a direct local endpoint after
		// joining. Give self its real address for that comparison; other
		// members keep the canonical relay mapping. Preserve the relay port
		// used by native room creation and later player publication.
		address, err := parseIPv4(l.member.Address)
		if err != nil {
			return event
		}
		return r.codec.SelfMemberEvent(event, r.codec.WithPlayerAddress(info, address))
	}
	return r.codec.RelayedMemberEvent(event, r.cfg.Address.String())
}

// forward relays one datagram received on port (the destination player's
// socket) from peer. Called with Runtime.Mu held; packet is not retained.
func (r *Relay) forward(port int, packet []byte, peer netip.AddrPort) {
	destination := r.leases[port]
	if r.closed || destination == nil || !destination.confirmed || len(packet) > MaxPacket {
		return
	}
	live := r.liveSet()
	if !live[destination.member] {
		return
	}
	var source *lease
	count := 0
	for _, p := range r.order {
		l := r.leases[p]
		if l.confirmed && l.endpoint == peer && l != destination && live[l.member] {
			source = l
			count++
		}
	}
	if count != 1 || !r.sameRoom(source, destination) {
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
		room, _ := strconv.Atoi(source.member.Group)
		r.log.Debug("relay path open", "room", room, "from", source.member.Name,
			"to", destination.member.Name, "from_port", source.port, "to_port", destination.port, "queued", flushed)
	}
}

// sameRoom requires both members in the same active room (not a parent
// lobby) and recorded as its members.
func (r *Relay) sameRoom(source, destination *lease) bool {
	group := source.member.Group
	if group != destination.member.Group || !source.member.InRoom() || !destination.member.InRoom() {
		return false
	}
	id, err := strconv.Atoi(group)
	if err != nil {
		return false
	}
	room := r.lobby.ActiveRoom(id)
	if room == nil || room.Product != r.product {
		return false
	}
	for _, l := range []*lease{source, destination} {
		if _, ok := room.Members[lobby.Member{IP: l.member.Address, User: storage.Fold(l.member.Name)}]; !ok {
			return false
		}
	}
	return true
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
