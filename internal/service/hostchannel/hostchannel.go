// Package hostchannel is the experimental GS reliable-UDP host channel on the router's UDP
// port; sessions are guarded by Runtime.Mu. See docs/services/hostchannel.md.
package hostchannel

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"github.com/dead-game-entrepreneurs/tubi-soft/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/protocol/srp"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/service"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/storage"
)

const (
	// ActiveIdle ends a quiet session, long because a loading match is quiet; a fallback
	// until room liveness is confirmed from update or heartbeat behavior.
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

// Codec is the title's host-channel codec.
type Codec interface {
	// HostOperation answers a host's 0xd1 operation for its room; nil
	// fields mean the operation is unsupported (no reply).
	HostOperation(room *lobby.Room, fields []gs.Value) ([]gs.Value, error)
	// MemberEvents are the host-channel events for a guest's player data.
	MemberEvents(room *lobby.Room, username, ip string, info []byte, isNew bool) ([][]gs.Value, error)
	// MemberLeft is the host-channel event for a departed guest.
	MemberLeft(username string) ([]gs.Value, error)
	// PlayerPort reads the guest's game port from its player data.
	PlayerPort(info []byte) (int, error)
}

// Handoffs are the router's sign-in handoffs (*router.Handoffs).
type Handoffs interface {
	AnyFor(ip string) bool
	Valid(ip, user string) bool
	Take(ip, user string) bool
}

// Rooms is the lobby's room registry (*lobby.Service).
type Rooms interface {
	Activate(id int, owner, peerIP string) *lobby.Room
	Remove(id int, owner, peerIP string)
	ActiveRoom(id int) *lobby.Room
	ExpirePending()
}

// Relay rewrites the endpoints in host events for the owning host (internal/service/relay).
// Called with Runtime.Mu held; it never modifies the events in place.
type Relay interface {
	HostEvents(room *lobby.Room, events [][]gs.Value) [][]gs.Value
}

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
	room            *lobby.Room
	notifications   map[uint16]*notification
}

func newSession(signature, seed uint16, lastSeen time.Time) *session {
	return &session{signature: signature, seed: seed, nextSegment: 1, lastSeen: lastSeen,
		notifications: map[uint16]*notification{}}
}

// Service is one game runtime's host UDP channel.
type Service struct {
	rt       *service.Runtime
	handoffs Handoffs
	rooms    Rooms
	codec    Codec
	log      *slog.Logger
	// Guarded by rt.Mu.
	relay    Relay
	send     func(packet []byte, peer netip.AddrPort)
	sessions map[netip.AddrPort]*session
}

var _ lobby.HostChannel = (*Service)(nil)

// New creates the host channel for rt. It sends nothing until Serve (or
// Attach) runs.
func New(rt *service.Runtime, handoffs Handoffs, rooms Rooms, codec Codec) *Service {
	log := rt.Log
	if log == nil {
		log = slog.Default()
	}
	return &Service{rt: rt, handoffs: handoffs, rooms: rooms, codec: codec, log: log,
		sessions: map[netip.AddrPort]*session{}}
}

func (p *Service) now() time.Time { return p.rt.Now() }

// AttachRelay routes every host notification through a relay. Call it with
// Runtime.Mu held, before serving.
func (p *Service) AttachRelay(r Relay) { p.relay = r }

// Serve runs the receive loop and timers on conn until ctx ends or a read fails. It does not
// close conn; on return every host session ends, removing its room.
func (p *Service) Serve(ctx context.Context, conn *net.UDPConn) error {
	p.rt.Mu.Lock()
	if p.send != nil {
		p.rt.Mu.Unlock()
		return errors.New("hostchannel: already serving")
	}
	p.send = func(packet []byte, peer netip.AddrPort) { _, _ = conn.WriteToUDPAddrPort(packet, peer) }
	unsubscribe := service.Subscribe(p.rt, lobby.RoomRemoved, p.roomRemoved)
	p.rt.Mu.Unlock()
	p.log.Debug("host channel listening", "address", conn.LocalAddr().String())

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { _ = conn.SetReadDeadline(time.Unix(1, 0)) })
	defer stop()
	var wg sync.WaitGroup
	wg.Go(func() { p.timers(ctx) })

	err := p.read(ctx, conn)
	cancel()
	wg.Wait()

	p.rt.Mu.Lock()
	defer p.rt.Mu.Unlock()
	unsubscribe()
	for peer := range p.sessions {
		p.removeSession(peer, "shutdown")
	}
	p.send = nil
	return err
}

func (p *Service) read(ctx context.Context, conn *net.UDPConn) error {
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
		p.rt.Mu.Lock()
		p.receive(buf[:n], peer)
		p.rt.Mu.Unlock()
	}
}

func (p *Service) timers(ctx context.Context) {
	retry := time.NewTicker(RetryInterval)
	defer retry.Stop()
	cleanup := time.NewTicker(CleanupInterval)
	defer cleanup.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-retry.C:
			p.rt.Mu.Lock()
			p.retryNotifications()
			p.rt.Mu.Unlock()
		case <-cleanup.C:
			p.rt.Mu.Lock()
			p.expireSessions()
			p.rt.Mu.Unlock()
		}
	}
}

func (p *Service) sendTo(packet []byte, peer netip.AddrPort) {
	if p.send != nil {
		p.send(packet, peer)
	}
}

// roomRemoved (lobby.RoomRemoved) drops the sessions of a room closed elsewhere, such as
// through its owner's TCP connection.
func (p *Service) roomRemoved(room *lobby.Room) {
	for peer, s := range p.sessions {
		if s.room == room {
			delete(p.sessions, peer)
			p.peerLog(peer).Info("host session ended", "room", room.ID, "user", room.OwnerLabel(),
				"reason", "room-removed")
		}
	}
}

// retireSessions ends the room's other sessions without removing the room: its host logged
// in again from a new port.
func (p *Service) retireSessions(room *lobby.Room, keep netip.AddrPort) {
	for peer, s := range p.sessions {
		if s.room == room && peer != keep {
			delete(p.sessions, peer)
			p.peerLog(peer).Info("host session ended", "room", room.ID, "user", room.OwnerLabel(),
				"reason", "replaced")
		}
	}
}

func (p *Service) removeSession(peer netip.AddrPort, reason string) {
	s := p.sessions[peer]
	if s == nil {
		return
	}
	delete(p.sessions, peer)
	if room := s.room; room != nil {
		p.peerLog(peer).Info("host session ended", "room", room.ID, "user", room.OwnerLabel(), "reason", reason)
		p.rooms.Remove(room.ID, room.Owner, room.PeerIP)
	} else {
		p.peerLog(peer).Debug("host transport ended", "reason", reason)
	}
}

// peerLog is the runtime logger with a UDP peer's address.
func (p *Service) peerLog(peer netip.AddrPort) *slog.Logger {
	return p.log.With("ip", peer.Addr().String(), "port", int(peer.Port()))
}

func (p *Service) expireSessions() {
	now := p.now()
	p.rooms.ExpirePending()
	for peer, s := range p.sessions {
		if now.Sub(s.lastSeen) > ActiveIdle {
			p.removeSession(peer, "idle-timeout")
		}
	}
}

// sendMessage sends a GS reply on the session's data sequence, caching it
// for a retransmitted request.
func (p *Service) sendMessage(peer netip.AddrPort, s *session, ack uint16, frame []byte) {
	if _, busy := s.notifications[s.nextSegment]; busy || len(frame) > 0xffff {
		return // A retried request can resume once the ring slot is ACKed.
	}
	packet := srp.Build(srp.Header{Checksum: s.seed, Signature: s.signature, Size: uint16(len(frame)),
		Flags: srp.IDENT | srp.ACK, Segment: s.nextSegment, Ack: ack}, frame)
	s.nextSegment = (s.nextSegment + 1) % srp.SequenceModulus
	s.hasLastSegment, s.lastSegment, s.lastReply = true, ack, packet
	p.sendTo(packet, peer)
}

func (p *Service) retryNotifications() {
	now := p.now()
	for peer, s := range p.sessions {
		for sequence, n := range s.notifications {
			if now.Sub(n.sentAt) < RetryInterval {
				continue
			}
			if n.attempts >= MaxAttempts {
				delete(s.notifications, sequence)
				p.peerLog(peer).Debug("host notification expired", "sequence", sequence)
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

// NotifyHost sends ordered GS events (0xd1 pushes) on the owning host's channel and reports
// whether they were sent. Call it with Runtime.Mu held.
func (p *Service) NotifyHost(room *lobby.Room, events [][]gs.Value) bool {
	if room.Product != p.rt.Info.Product {
		return false
	}
	if p.relay != nil {
		events = p.relay.HostEvents(room, events)
	}
	for peer, s := range p.sessions {
		if s.room != room || p.rooms.ActiveRoom(room.ID) != room {
			continue
		}
		var frames []byte
		subtypes := make([]string, 0, len(events))
		for _, event := range events {
			frame, err := gsFrame(event, 1, 0xd1, 2, 4)
			if err != nil {
				p.log.Warn("host notification not encoded", "room", room.ID, "err", err)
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
		packet := srp.Build(srp.Header{Checksum: s.seed, Signature: s.signature, Size: uint16(len(frames)),
			Flags: srp.IDENT, Segment: sequence, Ack: 0xffff}, frames)
		s.nextSegment = (sequence + 1) % srp.SequenceModulus
		s.notifications[sequence] = &notification{packet: packet, attempts: 1, sentAt: p.now()}
		p.sendTo(packet, peer)
		p.peerLog(peer).Debug("host notifications sent", "room", room.ID, "subtypes", subtypes, "sequence", sequence)
		return true
	}
	return false
}

// MemberInfo sends the host a guest's player data (never the owner's) and reports whether it
// was sent; a codec error closes the guest's connection. Call it with Runtime.Mu held.
func (p *Service) MemberInfo(room *lobby.Room, username, ip string, info []byte, isNew bool) (bool, error) {
	if ip == room.PeerIP && storage.Fold(username) == room.Owner {
		return false, nil
	}
	port, err := p.codec.PlayerPort(info)
	if err != nil {
		return false, err
	}
	events, err := p.codec.MemberEvents(room, username, ip, info, isNew)
	if err != nil {
		return false, err
	}
	notified := p.NotifyHost(room, events)
	p.log.Debug("member endpoint", "room", room.ID, "user", username, "ip", ip, "game_port", port,
		"host_notified", notified)
	return notified, nil
}

// MemberLeft notifies a room's host that a guest it was told about left
// (lobby.HostChannel). Call it with Runtime.Mu held.
func (p *Service) MemberLeft(room *lobby.Room, username string) {
	event, err := p.codec.MemberLeft(username)
	if err != nil {
		p.log.Debug("member leave not notified", "room", room.ID, "user", username, "err", err)
		return
	}
	p.NotifyHost(room, [][]gs.Value{event})
}

// sendAck sends XIII's pure ACK without using a data sequence or the cached reply. See
// docs/games/xiii/network-protocol.md#reliable-udp-empty-segments.
func (p *Service) sendAck(peer netip.AddrPort, s *session, segment uint16) {
	p.sendTo(srp.Build(srp.Header{Checksum: s.seed, Signature: s.signature, Flags: srp.IDENT | srp.ACK,
		Segment: 0xffff, Ack: segment}, nil), peer)
}

func (p *Service) hostOperation(s *session, fields []gs.Value) ([]gs.Value, error) {
	if s.room == nil || s.room.Product != p.rt.Info.Product {
		return nil, nil
	}
	reply, err := p.codec.HostOperation(s.room, fields)
	if reply != nil && err == nil && len(fields) == 2 && fields[0].IsString() && fields[1].IsList() {
		if subtype, err := strconv.Atoi(fields[0].Text); err == nil {
			lobby.MarkRound(s.room, subtype, fields[1].Items, p.now())
		}
	}
	return reply, err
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

// receive handles one datagram with Runtime.Mu held.
func (p *Service) receive(packet []byte, peer netip.AddrPort) {
	now := p.now()
	s := p.sessions[peer]
	sourceIP := peer.Addr().Unmap().String()
	if s == nil && !p.handoffs.AnyFor(sourceIP) {
		return
	}
	if len(packet) < srp.HeaderSize || len(packet) > MaxDatagram {
		p.peerLog(peer).Debug("host datagram ignored", "size", len(packet))
		return
	}
	h, _ := srp.ParseHeader(packet)
	log := p.peerLog(peer)
	log.Debug("host datagram", "size", len(packet), "declared", h.Size,
		"flags", h.Flags, "segment", h.Segment, "ack", h.Ack)
	if int(h.Size) > len(packet)-srp.HeaderSize {
		log.Debug("host datagram ignored", "reason", "length-mismatch")
		return
	}
	if h.Flags&srp.SYN != 0 {
		reply, err := srp.SynReply(packet)
		if err != nil {
			log.Debug("host datagram ignored", "reason", "unexpected-syn")
			return
		}
		w, _ := srp.ParseWindow(packet)
		if s != nil && s.room != nil {
			if s.signature == w[1] && s.seed == w[2] {
				// A retransmitted SYN keeps the logged-in session.
				p.sendTo(reply, peer)
				log.Debug("host handshake repeated", "room", s.room.ID)
				return
			}
			p.removeSession(peer, "new-handshake")
		}
		p.sendTo(reply, peer)
		p.sessions[peer] = newSession(w[1], w[2], now)
		log.Debug("host handshake")
		return
	}
	if s == nil {
		return
	}
	s.lastSeen = now
	if h.Flags&srp.ACK != 0 {
		if _, ok := s.notifications[h.Ack]; ok {
			delete(s.notifications, h.Ack)
			log.Debug("host notification acknowledged", "sequence", h.Ack)
		}
	}
	if h.Flags&srp.FIN != 0 {
		p.sendAck(peer, s, h.Segment)
		p.removeSession(peer, "fin")
		return
	}
	if h.Size == 0 {
		if h.Flags&srp.IDENT == srp.IDENT && h.Flags&srp.ACK == 0 {
			p.sendAck(peer, s, h.Segment)
			log.Debug("host empty segment acknowledged", "segment", h.Segment)
		}
		return
	}
	if int(h.Size) < gs.HeaderSize {
		return
	}
	if err := p.message(log, peer, s, h, packet[srp.HeaderSize:srp.HeaderSize+int(h.Size)], sourceIP); err != nil {
		log.Debug("host message rejected", "room", roomID(s), "reason", err.Error())
	}
}

func roomID(s *session) int {
	if s.room == nil {
		return 0
	}
	return s.room.ID
}

func (p *Service) message(log *slog.Logger, peer netip.AddrPort, s *session, h srp.Header, frame []byte, sourceIP string) error {
	header, err := gs.DecodeHeader(frame[:gs.HeaderSize])
	if err != nil {
		return err
	}
	log.Debug("host message", "type", fmt.Sprintf("0x%02x", header.MessageType), "property", header.Property,
		"size", header.Size)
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
		id, idErr := strconv.Atoi(fields[1].Text)
		if !p.handoffs.Valid(sourceIP, owner) {
			log.Info("host login rejected", "user", fields[0].Text, "room", id, "reason", "no-handoff")
			return nil
		}
		if s.room != nil && s.room.ID != id {
			// FIN, expiry and shutdown release only the bound room.
			log.Info("host login rejected", "user", fields[0].Text, "room", id, "reason", "room-change")
			return nil
		}
		var room *lobby.Room
		if idErr == nil {
			room = p.rooms.Activate(id, owner, sourceIP)
		}
		if room == nil {
			log.Info("host login rejected", "user", fields[0].Text, "room", id, "reason", "not-room-owner")
			return nil
		}
		p.handoffs.Take(sourceIP, owner)
		p.retireSessions(room, peer)
		s.room = room
		response, err := gsFrame([]gs.Value{gs.S("210"), gs.L(gs.S("1"), gs.S(strconv.Itoa(room.ID)))},
			header.Priority, 0x26, header.Receiver, header.Sender)
		if err != nil {
			return err
		}
		p.sendMessage(peer, s, h.Segment, response)
		log.Info("host login accepted", "user", fields[0].Text, "room", room.ID)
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
			log.Debug("host operation unsupported", "room", s.room.ID, "subtype", subtype)
			return nil
		}
		response, err := gsFrame(responseFields, header.Priority, 0x26, header.Receiver, header.Sender)
		if err != nil {
			return err
		}
		p.sendMessage(peer, s, h.Segment, response)
		log.Debug("host operation", "room", s.room.ID, "subtype", subtype)
	}
	return nil
}
