package srp

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/rooms"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

const (
	// ActiveIdle: the client may be quiet while a match loads. This is still
	// only a fallback; proper room liveness must be confirmed from
	// update/heartbeat behavior.
	ActiveIdle = 900 * time.Second
	// MaxDatagram bounds accepted host datagrams.
	MaxDatagram = 2048
	// MaxNotification bounds one notification's GS frames; fragmentation is
	// not implemented.
	MaxNotification = 536

	RetryInterval   = time.Second
	MaxAttempts     = 8
	CleanupInterval = 30 * time.Second
)

type notification struct {
	packet   []byte
	attempts int
	sentAt   time.Time
}

type session struct {
	signature, seed uint16
	nextSegment     uint16
	hasLastSegment  bool
	lastSegment     uint16
	lastReply       []byte
	lastSeen        time.Time
	room            *game.Room
	notifications   map[uint16]*notification
}

func newSession(signature, seed uint16, lastSeen time.Time) *session {
	return &session{signature: signature, seed: seed, nextSegment: 1, lastSeen: lastSeen,
		notifications: map[uint16]*notification{}}
}

// Probe is one game runtime's host UDP channel. Its sessions are guarded by
// the runtime's rooms.State.Mu, like the rooms they belong to.
type Probe struct {
	state   *rooms.State
	profile game.Profile
	log     *slog.Logger
	// now is the state registry's clock (rooms.NewState's argument).
	now      func() time.Time
	send     func(packet []byte, peer netip.AddrPort)
	sessions map[netip.AddrPort]*session
}

func New(state *rooms.State, profile game.Profile, log *slog.Logger) *Probe {
	if log == nil {
		log = slog.Default()
	}
	return &Probe{state: state, profile: profile, log: log, now: state.Registry.Now,
		sessions: map[netip.AddrPort]*session{}}
}

// Serve runs the receive loop and the retry and cleanup timers on conn until
// ctx ends or reading fails. It does not close conn. On return every host
// session ends, removing its room.
func (p *Probe) Serve(ctx context.Context, conn *net.UDPConn) error {
	p.state.Mu.Lock()
	if p.send != nil {
		p.state.Mu.Unlock()
		return errors.New("srp: probe is already serving")
	}
	p.send = func(packet []byte, peer netip.AddrPort) { _, _ = conn.WriteToUDPAddrPort(packet, peer) }
	unregister := p.state.Registry.AddRemoveListener(p.roomRemoved)
	p.state.Mu.Unlock()
	p.log.Info("experimental UDP probe listening", "address", conn.LocalAddr().String())

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = conn.SetReadDeadline(time.Unix(1, 0)) })
	defer stop()
	var wg sync.WaitGroup
	wg.Go(func() { p.timers(ctx) })

	err := p.read(ctx, conn)
	cancel()
	wg.Wait()

	p.state.Mu.Lock()
	defer p.state.Mu.Unlock()
	unregister()
	for peer := range p.sessions {
		p.removeSession(peer)
	}
	p.send = nil
	return err
}

func (p *Probe) read(ctx context.Context, conn *net.UDPConn) error {
	buf := make([]byte, 65536)
	for {
		n, peer, err := conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		peer = netip.AddrPortFrom(peer.Addr().Unmap(), peer.Port())
		p.state.Mu.Lock()
		p.receive(buf[:n], peer)
		p.state.Mu.Unlock()
	}
}

func (p *Probe) timers(ctx context.Context) {
	retry := time.NewTicker(RetryInterval)
	defer retry.Stop()
	cleanup := time.NewTicker(CleanupInterval)
	defer cleanup.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-retry.C:
			p.state.Mu.Lock()
			p.retryNotifications()
			p.state.Mu.Unlock()
		case <-cleanup.C:
			p.state.Mu.Lock()
			p.expireSessions()
			p.state.Mu.Unlock()
		}
	}
}

func (p *Probe) sendTo(packet []byte, peer netip.AddrPort) {
	if p.send != nil {
		p.send(packet, peer)
	}
}

// roomRemoved is the registry's room-removal listener. A room can close
// through its owner's TCP membership connection, independently of UDP FIN;
// its transport and retry state go with it.
func (p *Probe) roomRemoved(room *game.Room) {
	for peer, s := range p.sessions {
		if s.room == room {
			delete(p.sessions, peer)
			p.log.Info("UDP host transport cleared for closed room", "peer", peer, "room", room.ID)
		}
	}
}

func (p *Probe) removeSession(peer netip.AddrPort) {
	s := p.sessions[peer]
	if s == nil {
		return
	}
	delete(p.sessions, peer)
	if room := s.room; room != nil {
		p.state.Registry.Remove(room.ID, room.Owner, room.PeerIP)
		p.log.Info("UDP host session ended; room removed", "room", room.ID)
	}
}

func (p *Probe) expireSessions() {
	now := p.now()
	p.state.Registry.ExpirePending(now)
	for peer, s := range p.sessions {
		if now.Sub(s.lastSeen) > ActiveIdle {
			p.removeSession(peer)
		}
	}
}

// sendMessage sends a GS reply on the session's data sequence, caching it
// for a retransmitted request.
func (p *Probe) sendMessage(peer netip.AddrPort, s *session, ack uint16, frame []byte) {
	if _, busy := s.notifications[s.nextSegment]; busy || len(frame) > 0xffff {
		return // A retried request can resume once the ring slot is ACKed.
	}
	packet := Build(Header{Checksum: s.seed, Signature: s.signature, Size: uint16(len(frame)),
		Flags: IDENT | ACK, Segment: s.nextSegment, Ack: ack}, frame)
	s.nextSegment = (s.nextSegment + 1) % SequenceModulus
	s.hasLastSegment, s.lastSegment, s.lastReply = true, ack, packet
	p.sendTo(packet, peer)
}

func (p *Probe) retryNotifications() {
	now := p.now()
	for peer, s := range p.sessions {
		for sequence, n := range s.notifications {
			if now.Sub(n.sentAt) < RetryInterval {
				continue
			}
			if n.attempts >= MaxAttempts {
				delete(s.notifications, sequence)
				p.log.Info("UDP host notification expired", "peer", peer, "sequence", sequence)
				continue
			}
			p.sendTo(n.packet, peer)
			n.attempts++
			n.sentAt = now
		}
	}
}

func gsFrame(fields []gs.Value, priority, messageType, sender, receiver int) ([]byte, error) {
	encoded, err := gs.Encode(fields)
	if err != nil {
		return nil, err
	}
	payload, err := gs.XOREncrypt(encoded)
	if err != nil {
		return nil, err
	}
	header, err := gs.Header{Size: gs.HeaderSize + len(payload), Priority: priority,
		MessageType: messageType, Sender: sender, Receiver: receiver}.Encode()
	if err != nil {
		return nil, err
	}
	return append(header, payload...), nil
}

// NotifyHost sends ordered GS events (0xd1 pushes) on the owning host's
// reliable UDP channel. It reports whether they were sent. Call it with
// State.Mu held.
func (p *Probe) NotifyHost(room *game.Room, events [][]gs.Value) bool {
	if room.Product != p.profile.Info().Product {
		return false
	}
	for peer, s := range p.sessions {
		if s.room != room || p.state.Registry.ActiveRoom(room.ID, "") != room {
			continue
		}
		var frames []byte
		subtypes := make([]string, 0, len(events))
		for _, event := range events {
			frame, err := gsFrame(event, 1, 0xd1, 2, 4)
			if err != nil {
				p.log.Warn("UDP host notification not encoded", "room", room.ID, "error", err)
				return false
			}
			frames = append(frames, frame...)
			if len(event) > 0 {
				subtypes = append(subtypes, event[0].Text)
			}
		}
		// Fragmentation is not implemented; never send oversized GS data.
		if _, busy := s.notifications[s.nextSegment]; busy || len(frames) > MaxNotification {
			return false
		}
		sequence := s.nextSegment
		packet := Build(Header{Checksum: s.seed, Signature: s.signature, Size: uint16(len(frames)),
			Flags: IDENT, Segment: sequence, Ack: 0xffff}, frames)
		s.nextSegment = (sequence + 1) % SequenceModulus
		s.notifications[sequence] = &notification{packet: packet, attempts: 1, sentAt: p.now()}
		p.sendTo(packet, peer)
		p.log.Info("UDP host notifications sent", "peer", peer, "room", room.ID,
			"subtypes", subtypes, "sequence", sequence)
		return true
	}
	return false
}

// MemberInfo notifies a room's host of a guest's player data through the
// title's MemberEvents. It reports whether a notification was sent; the
// owner's own data is never forwarded. A MemberEvents error is returned (it
// closes the guest's connection, as the raised ValueError did). Call it with
// State.Mu held.
func (p *Probe) MemberInfo(room *game.Room, username, ip string, info []byte, isNew bool) (bool, error) {
	if ip == room.PeerIP && storage.Fold(username) == room.Owner {
		return false, nil
	}
	events, err := room.Profile.MemberEvents(room, username, ip, info, isNew)
	if err != nil {
		return false, err
	}
	return p.NotifyHost(room, events), nil
}

// sendAck sends XIII's pure-ACK form (0x01d52140): empty body, flags 0x3044,
// sequence 0xffff, acknowledged peer sequence at +10. Control ACKs do not
// consume a server data sequence or replace the cached GS reply needed when a
// data segment is retransmitted.
func (p *Probe) sendAck(peer netip.AddrPort, s *session, segment uint16) {
	p.sendTo(Build(Header{Checksum: s.seed, Signature: s.signature, Flags: IDENT | ACK,
		Segment: 0xffff, Ack: segment}, nil), peer)
}

func (p *Probe) hostOperation(s *session, fields []gs.Value) ([]gs.Value, error) {
	if s.room == nil || s.room.Product != p.profile.Info().Product {
		return nil, nil
	}
	return s.room.Profile.HostOperation(s.room, fields)
}

func (p *Probe) pendingFrom(ip string, now time.Time) bool {
	for key, expiry := range p.state.Pending {
		if key.IP == ip && expiry.After(now) {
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

// receive handles one datagram with State.Mu held.
func (p *Probe) receive(packet []byte, peer netip.AddrPort) {
	now := p.now()
	s := p.sessions[peer]
	sourceIP := peer.Addr().Unmap().String()
	if s == nil && !p.pendingFrom(sourceIP, now) {
		return
	}
	if len(packet) < HeaderSize || len(packet) > MaxDatagram {
		p.log.Info("UDP ignored", "peer", peer, "size", len(packet))
		return
	}
	h, _ := ParseHeader(packet)
	p.log.Debug("UDP datagram", "peer", peer, "size", len(packet), "declared", h.Size,
		"flags", h.Flags, "segment", h.Segment, "ack", h.Ack)
	if int(h.Size) > len(packet)-HeaderSize {
		p.log.Info("UDP rejected: unexpected length", "peer", peer)
		return
	}
	if h.Flags&SYN != 0 {
		reply, err := SynReply(packet)
		if err != nil {
			p.log.Info("UDP SYN did not match candidate layout", "peer", peer)
			return
		}
		p.sendTo(reply, peer)
		w, _ := ParseWindow(packet)
		p.sessions[peer] = newSession(w[1], w[2], now)
		p.log.Info("candidate UDP SYN-ACK sent", "peer", peer)
		return
	}
	if s == nil {
		return
	}
	s.lastSeen = now
	if h.Flags&ACK != 0 {
		if _, ok := s.notifications[h.Ack]; ok {
			delete(s.notifications, h.Ack)
			p.log.Info("UDP host notification acknowledged", "peer", peer, "sequence", h.Ack)
		}
	}
	if h.Flags&FIN != 0 {
		p.sendAck(peer, s, h.Segment)
		p.removeSession(peer)
		return
	}
	if h.Size == 0 {
		if h.Flags&IDENT == IDENT && h.Flags&ACK == 0 {
			p.sendAck(peer, s, h.Segment)
			p.log.Debug("UDP empty segment acknowledged", "peer", peer, "segment", h.Segment)
		}
		return
	}
	if int(h.Size) < gs.HeaderSize {
		return
	}
	if err := p.message(peer, s, h, packet[HeaderSize:HeaderSize+int(h.Size)], sourceIP, now); err != nil {
		p.log.Info("UDP payload not decoded", "peer", peer, "error", err)
	}
}

func (p *Probe) message(peer netip.AddrPort, s *session, h Header, frame []byte, sourceIP string, now time.Time) error {
	header, err := gs.DecodeHeader(frame[:gs.HeaderSize])
	if err != nil {
		return err
	}
	p.log.Debug("UDP GS", "peer", peer, "type", header.MessageType, "property", header.Property, "size", header.Size)
	if header.Property != 0 || header.Size != len(frame) {
		return nil
	}
	plain, err := gs.XORDecrypt(frame[gs.HeaderSize:])
	if err != nil {
		return err
	}
	fields, err := gs.Decode(plain)
	if err != nil {
		return err
	}
	if s.hasLastSegment && s.lastSegment == h.Segment && s.lastReply != nil {
		p.sendTo(s.lastReply, peer)
		return nil
	}
	switch {
	case header.MessageType == 0xd2 && len(fields) == 2 && fields[0].IsString() && fields[1].IsString() &&
		isDecimal(fields[1].Text):
		owner := storage.Fold(fields[0].Text)
		key := rooms.Key{IP: sourceIP, User: owner}
		if expiry, ok := p.state.Pending[key]; !ok || !expiry.After(now) {
			p.log.Info("UDP host login rejected: no pending handoff", "peer", peer)
			return nil
		}
		var room *game.Room
		if id, err := strconv.Atoi(fields[1].Text); err == nil {
			room = p.state.Registry.Activate(id, owner, sourceIP, p.profile.Info().Product)
		}
		if room == nil {
			p.log.Info("UDP host login rejected: room ownership mismatch", "peer", peer)
			return nil
		}
		delete(p.state.Pending, key)
		s.room = room
		response, err := gsFrame([]gs.Value{gs.S("210"), gs.L(gs.S("1"), gs.S(room.IDString()))},
			header.Priority, 0x26, header.Receiver, header.Sender)
		if err != nil {
			return err
		}
		p.sendMessage(peer, s, h.Segment, response)
		p.log.Info("experimental UDP host login accepted", "peer", peer, "room", room.ID)
	case header.MessageType == 0xd1 && s.room != nil:
		subtype := "invalid"
		if len(fields) > 0 && fields[0].IsString() {
			subtype = fields[0].Text
		}
		responseFields, err := p.hostOperation(s, fields)
		if err != nil {
			return err
		}
		if responseFields == nil {
			if len(subtype) > 16 {
				subtype = subtype[:16]
			}
			p.log.Info("unsupported UDP host operation", "peer", peer, "subtype", subtype)
			return nil
		}
		response, err := gsFrame(responseFields, header.Priority, 0x26, header.Receiver, header.Sender)
		if err != nil {
			return err
		}
		p.sendMessage(peer, s, h.Segment, response)
		p.log.Info("experimental UDP host operation accepted", "peer", peer, "room", s.room.ID, "subtype", subtype)
	}
	return nil
}
