package hostchannel

import (
	"net/netip"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
)

// Attach makes the channel send through send instead of a UDP socket and
// subscribes to room removals, as Serve does; it returns the detach. It is
// for in-process harnesses (lobby and title tests). Call it with Runtime.Mu
// held.
func (p *Service) Attach(send func(packet []byte, peer netip.AddrPort)) (detach func()) {
	p.send = send
	unsubscribe := service.Subscribe(p.rt, lobby.RoomRemoved, p.roomRemoved)
	return func() {
		unsubscribe()
		p.send = nil
	}
}

// Receive handles one datagram from peer as the receive loop would. It is
// for in-process harnesses. Call it with Runtime.Mu held.
func (p *Service) Receive(packet []byte, peer netip.AddrPort) {
	p.receive(packet, netip.AddrPortFrom(peer.Addr().Unmap(), peer.Port()))
}

// AddHostSession installs an established host session for room on peer, as
// a completed SYN and host login would. Call it with Runtime.Mu held.
func (p *Service) AddHostSession(peer netip.AddrPort, signature, seed, nextSegment uint16, room *lobby.Room) {
	s := newSession(signature, seed, p.now())
	s.nextSegment, s.room = nextSegment, room
	p.sessions[peer] = s
}

// HasSession reports whether peer has a host session. Call it with
// Runtime.Mu held.
func (p *Service) HasSession(peer netip.AddrPort) bool { return p.sessions[peer] != nil }
