package relay

import (
	"net/netip"
	"time"
)

// Test hooks for the external relay tests (which use the 187 codec from
// internal/games/rod, itself an importer of this package).

type PacketWriter = packetWriter

func (r *Relay) SetClock(now func() time.Time) { r.now = now }

func (r *Relay) SetWriter(port int, w PacketWriter) { r.writers[port] = w }

func (r *Relay) Forward(port int, packet []byte, peer netip.AddrPort) { r.forward(port, packet, peer) }

func (r *Relay) Sweep() { r.sweep() }

// Lease reports whether port is leased and whether that lease is confirmed.
func (r *Relay) Lease(port int) (leased, confirmed bool) {
	l := r.leases[port]
	return l != nil, l != nil && l.confirmed
}

func (r *Relay) Leases() int { return len(r.leases) }

func (r *Relay) ReuseAfter(port int) time.Time { return r.reuseAfter[port] }
