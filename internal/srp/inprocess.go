package srp

import (
	"net/netip"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
)

// Attach makes the probe send through send instead of a UDP socket and
// registers its room-removal listener, as Serve does; it returns the detach.
// It is for in-process harnesses (internal/lobby/lobbytest). Call it with
// State.Mu held.
func (p *Probe) Attach(send func(packet []byte, peer netip.AddrPort)) (detach func()) {
	p.send = send
	unregister := p.state.Registry.AddRemoveListener(p.roomRemoved)
	return func() {
		unregister()
		p.send = nil
	}
}

// AddHostSession installs an established host session for room on peer, as
// a completed SYN and host login would. Call it with State.Mu held.
func (p *Probe) AddHostSession(peer netip.AddrPort, signature, seed, nextSegment uint16, room *game.Room) {
	s := newSession(signature, seed, p.now())
	s.nextSegment, s.room = nextSegment, room
	p.sessions[peer] = s
}

// HasSession reports whether peer has a host session. Call it with State.Mu
// held.
func (p *Probe) HasSession(peer netip.AddrPort) bool { return p.sessions[peer] != nil }
