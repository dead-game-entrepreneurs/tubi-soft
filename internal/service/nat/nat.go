// Package nat is the experimental GS NAT discovery service, reached through
// the client's real game socket (the Python service's nat.py). It owns the
// title's NAT UDP port.
//
// XIII requests a token over the reliable control socket, sends that token
// from the game socket, then receives its observed game endpoint on the
// control socket. Only observed source endpoints are reported; this is not a
// relay.
package nat

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/srp"
)

const (
	SessionLifetime = 300 * time.Second
	MaxSessions     = 256
	RetryInterval   = time.Second
	MaxRetries      = 10
	CleanupInterval = 30 * time.Second
	maxDatagram     = 2048
	maxReplies      = 256
)

// Request is a correlated lookup as the client described it on its control
// connection.
type Request struct {
	// Peer is the control connection's endpoint.
	Peer                       netip.AddrPort
	ID, Username, Product, SDK string
}

// Mapper replaces the observed game endpoint reported for a request (a
// forced relay's lease, internal/service/relay). Returning false declines the
// lookup: no address reply is sent. It is called with the Service's lock
// held; it may take the game runtime's Runtime.Mu but must not call back into
// the Service.
type Mapper func(request Request, observed netip.AddrPort) (netip.AddrPort, bool)

type request struct {
	Request
	token   [4]byte
	segment uint16
	header  gs.Header

	portSequence     uint16
	portAcknowledged bool
	portReply        []byte
	portRetryAt      time.Time
	portRetries      int

	addressSequence uint16
	addressReply    []byte
	acknowledged    bool
	addressRetryAt  time.Time
	addressRetries  int
}

type session struct {
	signature, seed uint16
	lastSeen        time.Time
	nextSequence    uint16
	requests        map[string]*request
	replies         map[uint16][][]byte
}

// Options configure one title's NAT discovery.
type Options struct {
	// Allowed are the IPv4 peers served.
	Allowed []netip.Prefix
	// BigEndian reports the address as a host-order word with the first
	// octet in the high byte (Brothers in Arms, 187); otherwise the first
	// octet is in the low byte (XIII's native s_addr).
	BigEndian bool
	// Anonymous: lookups are [id, product, sdk, version] with no username (XIII), so the
	// Mapper sees an empty Request.Username.
	Anonymous bool
	// Mapper is optional.
	Mapper Mapper
}

// Service is one title's NAT discovery listener. Its state has its own
// lock; it never touches the game runtime's state itself.
type Service struct {
	// Now is the clock; set it before Serve.
	Now func() time.Time

	mu        sync.Mutex
	allowed   []netip.Prefix
	bigEndian bool
	anonymous bool
	mapper    Mapper
	log       *slog.Logger
	newToken  func() [4]byte
	send      func(packet []byte, peer netip.AddrPort)
	port      int
	sessions  map[netip.AddrPort]*session
	tokens    map[[4]byte]*request
}

// New creates a discovery service accepting IPv4 peers in opts.Allowed.
func New(opts Options, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{
		Now: time.Now, allowed: opts.Allowed, bigEndian: opts.BigEndian, anonymous: opts.Anonymous, mapper: opts.Mapper, log: log,
		newToken: func() (token [4]byte) {
			rand.Read(token[:])
			return token
		},
		sessions: map[netip.AddrPort]*session{}, tokens: map[[4]byte]*request{},
	}
}

// Serve runs the receive loop and the retry and cleanup timers on conn until
// ctx ends or reading fails. It does not close conn.
func (d *Service) Serve(ctx context.Context, conn *net.UDPConn) error {
	d.mu.Lock()
	if d.send != nil {
		d.mu.Unlock()
		return errors.New("nat: discovery is already serving")
	}
	d.send = func(packet []byte, peer netip.AddrPort) { _, _ = conn.WriteToUDPAddrPort(packet, peer) }
	if address, ok := conn.LocalAddr().(*net.UDPAddr); ok {
		d.port = address.Port
	}
	d.mu.Unlock()
	d.log.Debug("nat discovery listening", "address", conn.LocalAddr().String())

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = conn.SetReadDeadline(time.Unix(1, 0)) })
	defer stop()
	var wg sync.WaitGroup
	wg.Go(func() { d.timers(ctx) })

	err := d.read(ctx, conn)
	cancel()
	wg.Wait()

	d.mu.Lock()
	defer d.mu.Unlock()
	d.send = nil
	clear(d.sessions)
	clear(d.tokens)
	return err
}

func (d *Service) read(ctx context.Context, conn *net.UDPConn) error {
	buf := make([]byte, 65536)
	for {
		n, peer, err := conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		d.mu.Lock()
		d.receive(buf[:n], netip.AddrPortFrom(peer.Addr().Unmap(), peer.Port()))
		d.mu.Unlock()
	}
}

func (d *Service) timers(ctx context.Context) {
	retry := time.NewTicker(RetryInterval)
	defer retry.Stop()
	cleanup := time.NewTicker(CleanupInterval)
	defer cleanup.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-retry.C:
			d.mu.Lock()
			d.retryPending()
			d.mu.Unlock()
		case <-cleanup.C:
			d.mu.Lock()
			d.expire()
			d.mu.Unlock()
		}
	}
}

func (d *Service) sendTo(packet []byte, peer netip.AddrPort) {
	if d.send != nil {
		d.send(packet, peer)
	}
}

func (d *Service) remove(peer netip.AddrPort, reason string) {
	s := d.sessions[peer]
	if s == nil {
		return
	}
	delete(d.sessions, peer)
	var portAcks, endpoints, addressAcks int
	for _, r := range s.requests {
		if r.portAcknowledged {
			portAcks++
		}
		if r.addressReply != nil {
			endpoints++
		}
		if r.acknowledged {
			addressAcks++
		}
		delete(d.tokens, r.token)
	}
	d.peerLog(peer).Debug("nat session ended", "reason", reason, "requests", len(s.requests),
		"port_acks", portAcks, "game_endpoints", endpoints, "address_acks", addressAcks)
}

// peerLog is the service logger with a client's address.
func (d *Service) peerLog(peer netip.AddrPort) *slog.Logger {
	return d.log.With("ip", peer.Addr().String(), "port", int(peer.Port()))
}

func (d *Service) expire() {
	now := d.Now()
	for peer, s := range d.sessions {
		if now.Sub(s.lastSeen) > SessionLifetime {
			d.remove(peer, "idle-timeout")
		}
	}
}

// retryPending replays identical unacknowledged replies without extending
// session life.
func (d *Service) retryPending() {
	now := d.Now()
	for peer, s := range d.sessions {
		if now.Sub(s.lastSeen) > SessionLifetime {
			continue
		}
		for _, r := range s.requests {
			// A correlated game probe proves the client consumed the port
			// reply, even when its separate transport ACK was lost.
			d.retry(peer, r, "2", r.portReply, r.portAcknowledged || r.addressReply != nil,
				r.portSequence, &r.portRetries, &r.portRetryAt, now)
			d.retry(peer, r, "3", r.addressReply, r.acknowledged,
				r.addressSequence, &r.addressRetries, &r.addressRetryAt, now)
		}
	}
}

func (d *Service) retry(peer netip.AddrPort, r *request, subtype string, packet []byte, acknowledged bool,
	sequence uint16, attempts *int, deadline *time.Time, now time.Time) {
	if packet == nil || acknowledged || *attempts >= MaxRetries || now.Before(*deadline) {
		return
	}
	d.sendTo(packet, peer)
	*attempts++
	*deadline = now.Add(RetryInterval)
	d.peerLog(peer).Debug("nat reply retried", "user", r.Username, "subtype", subtype, "request", r.ID,
		"sequence", sequence, "retry", *attempts)
}

func (d *Service) reply(s *session, r *request, subtype string, address uint32, port uint16) (uint16, []byte) {
	encoded, _ := gs.Encode([]gs.Value{gs.S(subtype), gs.L(gs.S(r.ID),
		gs.S(strconv.FormatUint(uint64(address), 10)), gs.S(strconv.Itoa(int(port))))})
	payload, _ := gs.XOREncrypt(encoded)
	header, _ := gs.Header{Size: gs.HeaderSize + len(payload), Priority: r.header.Priority, MessageType: 0xdd,
		Sender: r.header.Receiver, Receiver: r.header.Sender}.Encode()
	frame := append(header, payload...)
	sequence := s.nextSequence
	s.nextSequence = (sequence + 1) % srp.SequenceModulus
	packet := srp.Build(srp.Header{Checksum: s.seed, Signature: s.signature, Size: uint16(len(frame)),
		Flags: srp.IDENT | srp.ACK, Segment: sequence, Ack: r.segment}, frame)
	s.replies[r.segment] = append(s.replies[r.segment], packet)
	d.peerLog(r.Peer).Debug("nat reply sent", "user", r.Username, "subtype", subtype, "request", r.ID,
		"bytes", len(packet), "sequence", sequence, "ack", r.segment)
	return sequence, packet
}

func (d *Service) probe(packet []byte, peer netip.AddrPort) {
	r := d.tokens[[4]byte(packet)]
	if r == nil || r.Peer.Addr() != peer.Addr() {
		d.peerLog(peer).Debug("nat probe unmatched")
		return
	}
	s := d.sessions[r.Peer]
	now := d.Now()
	if s == nil || now.Sub(s.lastSeen) > SessionLifetime {
		return
	}
	s.lastSeen = now
	// Preserve the game's periodic probe/echo exchange, keeping its UDP
	// source port mapped even after the address lookup has completed.
	d.sendTo(packet, peer)
	if r.addressReply == nil {
		observed := peer
		if d.mapper != nil {
			mapped, ok := d.mapper(r.Request, peer)
			if !ok {
				d.peerLog(r.Peer).Debug("nat lookup declined", "user", r.Username, "request", r.ID,
					"game_port", int(peer.Port()))
				return
			}
			observed = mapped
		}
		address := observed.Addr().Unmap()
		if !address.Is4() {
			d.peerLog(r.Peer).Warn("nat mapped endpoint is not ipv4", "user", r.Username, "request", r.ID,
				"mapped", observed.String())
			return
		}
		// XIII's callback compares the native s_addr (first octet in the low
		// byte) with inet_aton output; Brothers in Arms reads a host-order
		// word.
		octets := address.As4()
		value := binary.LittleEndian.Uint32(octets[:])
		if d.bigEndian {
			value = binary.BigEndian.Uint32(octets[:])
		}
		r.addressSequence, r.addressReply = d.reply(s, r, "3", value, observed.Port())
		r.addressRetryAt = now.Add(RetryInterval)
		d.peerLog(r.Peer).Info("nat lookup completed", "user", r.Username, "request", r.ID,
			"game_port", int(peer.Port()), "mapped", observed.String())
	}
	if !r.acknowledged {
		d.sendTo(r.addressReply, r.Peer)
	}
}

func (d *Service) isAllowed(address netip.Addr) bool {
	if !address.Is4() {
		return false
	}
	for _, prefix := range d.allowed {
		if prefix.Contains(address) {
			return true
		}
	}
	return false
}

func isDecimal(text string) bool {
	if text == "" {
		return false
	}
	for i := 0; i < len(text); i++ {
		if text[i] < '0' || text[i] > '9' {
			return false
		}
	}
	return true
}

// receive handles one datagram with d.mu held.
func (d *Service) receive(packet []byte, peer netip.AddrPort) {
	if !d.isAllowed(peer.Addr().Unmap()) {
		return
	}
	if len(packet) == 4 {
		d.probe(packet, peer)
		return
	}
	if len(packet) < srp.HeaderSize || len(packet) > maxDatagram {
		return
	}
	h, _ := srp.ParseHeader(packet)
	if h.Flags&srp.IDENT != srp.IDENT || int(h.Size) > len(packet)-srp.HeaderSize {
		return
	}
	if h.Flags&srp.FIN != 0 {
		d.remove(peer, "peer-fin")
		return
	}
	now := d.Now()
	if h.Flags&srp.SYN != 0 {
		if _, ok := d.sessions[peer]; !ok && len(d.sessions) >= MaxSessions {
			return
		}
		response, err := srp.SynReply(packet)
		if err != nil {
			return
		}
		d.remove(peer, "new-handshake")
		w, _ := srp.ParseWindow(packet)
		d.sessions[peer] = &session{signature: w[1], seed: w[2], lastSeen: now, nextSequence: 1,
			requests: map[string]*request{}, replies: map[uint16][][]byte{}}
		d.sendTo(response, peer)
		d.peerLog(peer).Debug("nat handshake")
		return
	}
	s := d.sessions[peer]
	if s == nil {
		return
	}
	log := d.peerLog(peer)
	log.Debug("nat datagram", "bytes", len(packet), "payload", h.Size,
		"flags", h.Flags, "sequence", h.Segment, "ack", h.Ack)
	s.lastSeen = now
	if h.Flags&srp.ACK != 0 {
		for _, r := range s.requests {
			if r.portReply != nil && r.portSequence == h.Ack && !r.portAcknowledged {
				r.portAcknowledged = true
				log.Debug("nat port reply acknowledged", "request", r.ID, "sequence", h.Ack)
			}
			if r.addressReply != nil && r.addressSequence == h.Ack && !r.acknowledged {
				r.acknowledged = true
				log.Debug("nat address reply acknowledged", "request", r.ID, "sequence", h.Ack)
			}
		}
	}
	if h.Size == 0 {
		if h.Flags&srp.ACK == 0 {
			d.sendTo(srp.Build(srp.Header{Checksum: s.seed, Signature: s.signature, Flags: srp.IDENT | srp.ACK,
				Segment: 0xffff, Ack: h.Segment}, nil), peer)
		}
		return
	}
	if replies, ok := s.replies[h.Segment]; ok {
		for _, response := range replies {
			d.sendTo(response, peer)
		}
		return
	}
	if len(s.replies) >= maxReplies {
		return
	}
	header, fields, ok := decodeRequest(packet[srp.HeaderSize : srp.HeaderSize+int(h.Size)])
	if !ok {
		return
	}
	values := fields[1].Items
	id := values[0].Text
	if previous := s.requests[id]; previous != nil {
		delete(d.tokens, previous.token)
	}
	token := d.newToken()
	for d.tokens[token] != nil {
		token = d.newToken()
	}
	req := Request{Peer: peer, ID: id, Username: values[1].Text, Product: values[2].Text, SDK: values[3].Text}
	if d.anonymous {
		req = Request{Peer: peer, ID: id, Product: values[1].Text, SDK: values[2].Text}
	}
	r := &request{Request: req, token: token, segment: h.Segment, header: header}
	s.requests[id] = r
	d.tokens[token] = r
	// 0x01d8ef90 converts this value to network bytes and asks the game
	// socket to send those four bytes to the advertised NAT service port.
	r.portSequence, r.portReply = d.reply(s, r, "2", binary.BigEndian.Uint32(token[:]), uint16(d.port))
	r.portRetryAt = now.Add(RetryInterval)
	d.sendTo(r.portReply, peer)
	log.Debug("nat probe requested", "user", r.Username, "request", id, "product", r.Product, "sdk", r.SDK)
}

// decodeRequest validates a lookup request: ["1", [id, username, product, sdk]] (anonymous:
// [id, product, sdk, version]) with a decimal ID up to 255 and strings of at most 132 bytes.
func decodeRequest(frame []byte) (gs.Header, []gs.Value, bool) {
	if len(frame) < gs.HeaderSize {
		return gs.Header{}, nil, false
	}
	header, err := gs.DecodeHeader(frame[:gs.HeaderSize])
	if err != nil || header.MessageType != 0xdd || header.Property != 0 || header.Size != len(frame) {
		return gs.Header{}, nil, false
	}
	plain, err := gs.XORDecrypt(frame[gs.HeaderSize:])
	if err != nil {
		return gs.Header{}, nil, false
	}
	fields, err := gs.Decode(plain)
	if err != nil || len(fields) != 2 || !fields[0].Is("1") || !fields[1].IsList() || len(fields[1].Items) != 4 {
		return gs.Header{}, nil, false
	}
	for _, item := range fields[1].Items {
		if !item.IsString() || len(item.Text) > 132 {
			return gs.Header{}, nil, false
		}
	}
	id := fields[1].Items[0].Text
	if n, err := strconv.Atoi(id); !isDecimal(id) || err != nil || n > 255 {
		return gs.Header{}, nil, false
	}
	return header, fields, true
}
