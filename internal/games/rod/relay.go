package rod

// Opt-in opaque UDP forwarding for authenticated 187 room members (the Python
// service's rod_relay.py).
//
// Each UDP socket represents one player to the others. Source mappings are
// proved through GS NAT tokens and then confirmed on that player's signed-in
// lobby connection. Native game datagrams are never decoded or rewritten.
//
// Concurrency: all relay state is guarded by the game runtime's rooms.State.Mu.
// The lobby calls MemberEvent, MembershipChanged, Confirm and Room with it
// held; Observe (from the NAT service), the receive loops and the sweep timer
// take it themselves. Datagrams are sent with it held: UDP writes do not wait
// for a peer.

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/nat"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/rooms"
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

// RelayConfig is the validated TUBISOFT_ROD_RELAY_* configuration.
type RelayConfig struct {
	// Bind is the local address of the relay sockets.
	Bind netip.Addr
	// Address is the advertised relay address.
	Address     netip.Addr
	First, Last int
}

// LoadRelayConfig reads TUBISOFT_ROD_RELAY_MODE ("direct", the default, or
// "relay"), _BIND_IP (default TUBISOFT_BIND_IP, then 0.0.0.0), _ADVERTISE_IP
// (default advertiseIP), _FIRST_PORT (30400) and _LAST_PORT (30431). It
// returns nil in direct mode. enabled reports whether rod is in
// TUBISOFT_GAMES; reserved are the other configured service ports.
func LoadRelayConfig(getenv func(string) (string, bool), advertiseIP string, enabled bool, reserved []int) (*RelayConfig, error) {
	lookup := func(name, def string) string {
		if v, ok := getenv(name); ok {
			return v
		}
		return def
	}
	mode := lookup("TUBISOFT_ROD_RELAY_MODE", "direct")
	if mode == "direct" {
		return nil, nil
	}
	if mode != "relay" || !enabled {
		return nil, errors.New("187 relay requires mode relay and enabled rod profile")
	}
	bindText := lookup("TUBISOFT_ROD_RELAY_BIND_IP", lookup("TUBISOFT_BIND_IP", "0.0.0.0"))
	bind, err := parseIPv4(bindText)
	if err != nil {
		return nil, fmt.Errorf("TUBISOFT_ROD_RELAY_BIND_IP: %w", err)
	}
	public, err := parseIPv4(lookup("TUBISOFT_ROD_RELAY_ADVERTISE_IP", advertiseIP))
	if err != nil {
		return nil, fmt.Errorf("TUBISOFT_ROD_RELAY_ADVERTISE_IP: %w", err)
	}
	first, err := strconv.Atoi(strings.TrimSpace(lookup("TUBISOFT_ROD_RELAY_FIRST_PORT", "30400")))
	if err != nil {
		return nil, errors.New("TUBISOFT_ROD_RELAY_FIRST_PORT must be an integer")
	}
	last, err := strconv.Atoi(strings.TrimSpace(lookup("TUBISOFT_ROD_RELAY_LAST_PORT", "30431")))
	if err != nil {
		return nil, errors.New("TUBISOFT_ROD_RELAY_LAST_PORT must be an integer")
	}
	if public.IsUnspecified() || public.IsMulticast() || public.IsLoopback() || public == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
		return nil, errors.New("187 relay requires a reachable unicast address")
	}
	if !(1024 <= first && first < last && last <= 65535) || last-first+1 > maxRelayPorts {
		return nil, errors.New("187 relay pool must contain 2 to 128 unprivileged ports")
	}
	for _, port := range reserved {
		if first <= port && port <= last {
			return nil, errors.New("187 relay pool overlaps a service port")
		}
	}
	return &RelayConfig{Bind: bind, Address: public, First: first, Last: last}, nil
}

type lease struct {
	member    *game.LobbyMember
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

// Relay is the forced 187 relay. It implements lobby.Relay, and Observe is a
// nat.Mapper.
type Relay struct {
	cfg   RelayConfig
	state *rooms.State
	log   *slog.Logger
	// now is the clock; it must be monotonic (time.Now is).
	now func() time.Time

	// Guarded by state.Mu.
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

// NewRelay creates a relay for one rod runtime's state. log may be nil.
func NewRelay(cfg *RelayConfig, state *rooms.State, log *slog.Logger) *Relay {
	if log == nil {
		log = slog.Default()
	}
	return &Relay{
		cfg: *cfg, state: state, log: log, now: time.Now,
		writers: map[int]packetWriter{}, leases: map[int]*lease{}, reuseAfter: map[int]time.Time{},
		opened: map[path]struct{}{}, pending: map[int][]heldPacket{},
	}
}

// Start binds every pool port, then forwards datagrams and sweeps leases in
// the background until ctx ends or Close is called. On a bind failure every
// socket opened so far is closed.
func (r *Relay) Start(ctx context.Context) error {
	r.state.Mu.Lock()
	if r.closed || r.conns != nil {
		r.state.Mu.Unlock()
		return errors.New("rod relay: already started or closed")
	}
	r.state.Mu.Unlock()
	var conns []*net.UDPConn
	for port := r.cfg.First; port <= r.cfg.Last; port++ {
		conn, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(r.cfg.Bind, uint16(port))))
		if err != nil {
			for _, c := range conns {
				c.Close()
			}
			return fmt.Errorf("rod relay: %w", err)
		}
		conns = append(conns, conn)
	}
	ctx, cancel := context.WithCancel(ctx)
	r.state.Mu.Lock()
	if r.closed {
		r.state.Mu.Unlock()
		cancel()
		for _, c := range conns {
			c.Close()
		}
		return errors.New("rod relay: closed")
	}
	r.conns, r.cancel = conns, cancel
	for i, conn := range conns {
		r.writers[r.cfg.First+i] = conn
	}
	r.state.Mu.Unlock()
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
	r.log.Info("187 forced relay listening", "address", r.cfg.Address.String(), "ports",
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
// State.Mu held.
func (r *Relay) Close() {
	r.state.Mu.Lock()
	r.closed = true
	conns, cancel := r.conns, r.cancel
	clear(r.writers)
	clear(r.leases)
	r.order = nil
	clear(r.opened)
	clear(r.pending)
	r.state.Mu.Unlock()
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
			r.state.Mu.Lock()
			closed := r.closed
			r.state.Mu.Unlock()
			if closed {
				return
			}
			// Transient errors (for example ICMP unreachable reports).
			continue
		}
		peer = netip.AddrPortFrom(peer.Addr().Unmap(), peer.Port())
		r.state.Mu.Lock()
		r.forward(port, buf[:n], peer)
		r.state.Mu.Unlock()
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
			r.state.Mu.Lock()
			r.sweep()
			r.state.Mu.Unlock()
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
// moves between groups. Called with State.Mu held.
func (r *Relay) MembershipChanged(member *game.LobbyMember) {
	for _, port := range r.order {
		if r.leases[port].member == member {
			r.forgetPaths(port)
		}
	}
}

func (r *Relay) liveSet() map[*game.LobbyMember]bool {
	live := map[*game.LobbyMember]bool{}
	for _, m := range r.state.Registry.LobbyMembers(Info.Product, nil) {
		live[m] = true
	}
	return live
}

func (r *Relay) live(member *game.LobbyMember) bool {
	for _, m := range r.state.Registry.LobbyMembers(Info.Product, nil) {
		if m == member {
			return true
		}
	}
	return false
}

func (r *Relay) retire(port int) {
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
	r.log.Info("187 relay lease released", "port", port, "packets", l.packets, "bytes", l.bytes)
}

// sweep expires held packets, departed members' leases and unconfirmed
// leases. Called with State.Mu held.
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
		if !r.live(l.member) || (!l.confirmed && now.Sub(l.created) > PendingDuration) {
			r.retire(port)
		}
	}
}

// Observe maps a NAT-token proof to a pending relay lease; the player's
// signed-in lobby publication (Confirm) admits it. It is a nat.Mapper and
// takes State.Mu itself.
func (r *Relay) Observe(request nat.Request, observed netip.AddrPort) (netip.AddrPort, bool) {
	r.state.Mu.Lock()
	defer r.state.Mu.Unlock()
	return r.observe(request, observed)
}

func (r *Relay) observe(request nat.Request, observed netip.AddrPort) (netip.AddrPort, bool) {
	if r.closed || request.Product != Info.Product || request.SDK != Info.SDKVersion {
		return netip.AddrPort{}, false
	}
	observed = netip.AddrPortFrom(observed.Addr().Unmap(), observed.Port())
	address := observed.Addr().String()
	var members []*game.LobbyMember
	for _, m := range r.state.Registry.LobbyMembers(Info.Product, nil) {
		if m.Address == address && storage.Fold(m.Name) == storage.Fold(request.Username) {
			members = append(members, m)
		}
	}
	if len(members) != 1 || observed.Addr() == r.cfg.Address {
		// Equal public addresses trigger the native same-NAT/3658 branch.
		// Local operators need a separate reachable relay IP alias.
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
		r.log.Info("187 relay capacity exhausted; mapping declined")
		return netip.AddrPort{}, false
	}
	r.leases[available] = &lease{member: member, endpoint: observed, port: available, created: now,
		tokens: PacketsPerSecond, budgetAt: now}
	r.order = append(r.order, available)
	return netip.AddrPortFrom(r.cfg.Address, uint16(available)), true
}

// ErrNoProof rejects player data that does not name the member's own
// NAT-proved relay lease.
var ErrNoProof = errors.New("187 relay endpoint has no matching NAT proof")

// Confirm admits the member's pending lease named by its published player
// data and returns the canonical record (the relay address at +4). A
// rejection (rod_relay.py raised ValueError) closes the publishing
// connection. Called with State.Mu held.
func (r *Relay) Confirm(member *game.LobbyMember, info []byte) ([]byte, error) {
	parsed, err := DecodePlayerInfo(info)
	if err != nil {
		return nil, err
	}
	l := r.leases[parsed.Port]
	selfView := l != nil && l.confirmed && parsed.Address.String() == member.Address
	if l == nil || l.member != member || !r.live(member) || !parsed.NAT ||
		(parsed.Address != r.cfg.Address && !selfView) ||
		(!l.confirmed && r.now().Sub(l.created) > PendingDuration) {
		return nil, ErrNoProof
	}
	for _, port := range append([]int(nil), r.order...) {
		if previous := r.leases[port]; previous.member == member && previous != l && previous.confirmed {
			r.retire(port)
		}
	}
	if !l.confirmed {
		l.confirmed = true
		r.log.Info("187 relay mapping confirmed", "port", l.port)
	}
	canonical := append([]byte(nil), info...)
	putAddress(canonical, r.cfg.Address)
	return canonical, nil
}

// ErrNoOwnerEndpoint rejects a room whose owner has no confirmed lease.
var ErrNoOwnerEndpoint = errors.New("187 relay room owner has no confirmed endpoint")

// Room advertises the owner's relay endpoint in a created or updated room;
// ownership (PeerIP) stays real. A rejection (rod_relay.py raised
// ValueError) closes the owner's connection, before a created room is
// activated. Called with State.Mu held.
func (r *Relay) Room(room *game.Room) error {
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
	if len(room.Info) < 34 {
		return errors.New("invalid 187 session info")
	}
	info := append([]byte(nil), room.Info...)
	binary.LittleEndian.PutUint16(info[32:], uint16(found.port))
	room.Info, room.GamePort = info, strconv.Itoa(found.port)
	room.PublicAddress, room.LocalIP = r.cfg.Address.String(), r.cfg.Address.String()
	return nil
}

// MemberEvent rewrites a member-joined event (50) for one viewer. Each client
// keeps its real self address for the game's same-NAT comparison. Other
// members appear at the relay, matching UDP sources and the native
// member-to-address callback 0x0041f270. Called with State.Mu held; the
// event is shared between recipients and is never modified.
func (r *Relay) MemberEvent(event []gs.Value, viewer string) []gs.Value {
	if len(event) != 2 || !event[0].Is("50") || !event[1].IsList() || len(event[1].Items) < 6 {
		return event
	}
	fields := append([]gs.Value(nil), event[1].Items...)
	if storage.Fold(fields[0].Text) == storage.Fold(viewer) {
		if len(fields[5].Bytes) == 0 {
			return event
		}
		parsed, err := DecodePlayerInfo(fields[5].Bytes)
		if err != nil {
			return event
		}
		l := r.leases[parsed.Port]
		if l == nil || !l.confirmed || storage.Fold(l.member.Name) != storage.Fold(viewer) {
			return event
		}
		// 0x00463560 compares the SDK's NAT words, including self. Equal
		// relay IPs make it announce a direct local-IP:3658 endpoint after
		// joining. Give self its real address for that comparison; other
		// members keep the canonical relay mapping. Preserve the relay port
		// used by native room creation and later player publication.
		address, err := parseIPv4(l.member.Address)
		if err != nil {
			return event
		}
		info := append([]byte(nil), fields[5].Bytes...)
		putAddress(info, address)
		fields[5] = gs.B(info)
		return []gs.Value{event[0], gs.L(fields...)}
	}
	fields[3], fields[4] = gs.S(r.cfg.Address.String()), gs.S(r.cfg.Address.String())
	return []gs.Value{event[0], gs.L(fields...)}
}

// forward relays one datagram received on port (the destination player's
// socket) from peer. Called with State.Mu held; packet is not retained.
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
		r.log.Info("187 relay peer paths open", "ports", strconv.Itoa(source.port)+","+strconv.Itoa(destination.port),
			"queued", flushed)
	}
}

func (r *Relay) sameRoom(source, destination *lease) bool {
	group := source.member.Group
	if group != destination.member.Group || !strings.HasPrefix(group, "-") {
		return false
	}
	id, err := strconv.Atoi(group)
	if err != nil {
		return false
	}
	room := r.state.Registry.ActiveRoom(id, Info.Product)
	if room == nil {
		return false
	}
	for _, l := range []*lease{source, destination} {
		if _, ok := room.Members[game.Member{IP: l.member.Address, User: storage.Fold(l.member.Name)}]; !ok {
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
