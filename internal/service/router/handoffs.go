package router

import (
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

// HandoffDuration is how long a sign-in handoff stays redeemable.
const HandoffDuration = 120 * time.Second

// Key identifies a handoff by source IP and case-folded account.
type Key struct{ IP, User string }

// Handoffs are the router's pending sign-in handoffs: a verified login on one
// connection lets the same IP and account open the wait module, the lobby
// server or a host channel. Handoffs never cross titles: each runtime has its
// own. Guarded by Runtime.Mu.
type Handoffs struct {
	now     func() time.Time
	pending map[Key]time.Time
	// authenticated is refreshed by wait-module heartbeats. Like the Python
	// service it is recorded but not yet consulted.
	authenticated map[Key]time.Time
}

func NewHandoffs(now func() time.Time) *Handoffs {
	if now == nil {
		now = time.Now
	}
	return &Handoffs{now: now, pending: map[Key]time.Time{}, authenticated: map[Key]time.Time{}}
}

func key(ip, user string) Key { return Key{ip, storage.Fold(user)} }

// Grant records a handoff for ip and user until the given time.
func (h *Handoffs) Grant(ip, user string, until time.Time) { h.pending[key(ip, user)] = until }

// GrantDefault records a handoff for HandoffDuration from now.
func (h *Handoffs) GrantDefault(ip, user string) { h.Grant(ip, user, h.now().Add(HandoffDuration)) }

// Take consumes a handoff and reports whether it was still valid.
func (h *Handoffs) Take(ip, user string) bool {
	k := key(ip, user)
	expiry, ok := h.pending[k]
	delete(h.pending, k)
	return ok && expiry.After(h.now())
}

// Valid reports an unexpired handoff without consuming it.
func (h *Handoffs) Valid(ip, user string) bool {
	expiry, ok := h.pending[key(ip, user)]
	return ok && expiry.After(h.now())
}

// AnyFor reports whether any unexpired handoff exists for ip.
func (h *Handoffs) AnyFor(ip string) bool {
	now := h.now()
	for k, expiry := range h.pending {
		if k.IP == ip && expiry.After(now) {
			return true
		}
	}
	return false
}

// Prune drops expired handoffs.
func (h *Handoffs) Prune() {
	now := h.now()
	for k, expiry := range h.pending {
		if !expiry.After(now) {
			delete(h.pending, k)
		}
	}
}

// Authenticate refreshes an authenticated (IP, account) pair.
func (h *Handoffs) Authenticate(ip, user string) {
	h.authenticated[key(ip, user)] = h.now().Add(HandoffDuration)
}
