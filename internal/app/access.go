package app

import (
	"context"
	"net/netip"
	"sync"
	"time"
)

const (
	maxConnections  = 128
	connectionsPer  = 16
	rateTableSize   = 2048
	attemptLimit    = 30
	attemptWindow   = 10 * time.Second
	authLimit       = 10
	authWindow      = 60 * time.Second
	hashConcurrency = 2
)

// AccessPolicy bounds GS connections (AccessPolicy in the Python service's
// access.py): only allowed networks, at most 128 open connections and 16 per
// address, 30 connection attempts per 10 seconds and 10 authentications per
// 60 seconds per address, rate tables of at most 2048 addresses, and two
// concurrent password hashes. It is safe for concurrent use.
type AccessPolicy struct {
	allowed       []netip.Prefix
	maxConns      int
	perIP         int
	now           func() time.Time
	hashSlots     chan struct{}
	mu            sync.Mutex
	total         int
	active        map[netip.Addr]int
	attempts      map[netip.Addr][]time.Time
	authenticated map[netip.Addr][]time.Time
}

// AccessOption adjusts an AccessPolicy for tests.
type AccessOption func(*AccessPolicy)

// WithConnectionLimits replaces the total and per-address connection limits.
func WithConnectionLimits(total, perIP int) AccessOption {
	return func(p *AccessPolicy) { p.maxConns, p.perIP = total, perIP }
}

// WithClock replaces the monotonic clock used for rate windows.
func WithClock(now func() time.Time) AccessOption {
	return func(p *AccessPolicy) { p.now = now }
}

func NewAccessPolicy(allowed []netip.Prefix, options ...AccessOption) *AccessPolicy {
	p := &AccessPolicy{
		allowed:       allowed,
		maxConns:      maxConnections,
		perIP:         connectionsPer,
		now:           time.Now,
		hashSlots:     make(chan struct{}, hashConcurrency),
		active:        map[netip.Addr]int{},
		attempts:      map[netip.Addr][]time.Time{},
		authenticated: map[netip.Addr][]time.Time{},
	}
	for _, option := range options {
		option(p)
	}
	return p
}

// Allowed reports whether ip is an IPv4 address inside an allowed network.
func (p *AccessPolicy) Allowed(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.Is4() {
		return false
	}
	for _, network := range p.allowed {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

// Acquire admits a new connection from ip. Every true result must be paired
// with one Release.
func (p *AccessPolicy) Acquire(ip netip.Addr) bool {
	if !p.Allowed(ip) {
		return false
	}
	ip = ip.Unmap()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.total >= p.maxConns || p.active[ip] >= p.perIP {
		return false
	}
	if !p.take(p.attempts, ip, attemptLimit, attemptWindow) {
		return false
	}
	p.active[ip]++
	p.total++
	return true
}

// Release ends a connection admitted by Acquire.
func (p *AccessPolicy) Release(ip netip.Addr) {
	ip = ip.Unmap()
	p.mu.Lock()
	defer p.mu.Unlock()
	n, ok := p.active[ip]
	if !ok {
		return
	}
	p.total--
	if n > 1 {
		p.active[ip] = n - 1
	} else {
		delete(p.active, ip)
	}
}

// AllowAuthentication records an authentication attempt from ip and reports
// whether it is within the limit.
func (p *AccessPolicy) AllowAuthentication(ip netip.Addr) bool {
	ip = ip.Unmap()
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.take(p.authenticated, ip, authLimit, authWindow)
}

// AcquireHash waits for one of the two password-hashing slots. The returned
// release must be called exactly once.
func (p *AccessPolicy) AcquireHash(ctx context.Context) (release func(), err error) {
	select {
	case p.hashSlots <- struct{}{}:
		var once sync.Once
		return func() { once.Do(func() { <-p.hashSlots }) }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// take is a sliding-window limit; p.mu must be held.
func (p *AccessPolicy) take(table map[netip.Addr][]time.Time, ip netip.Addr, limit int, window time.Duration) bool {
	now := p.now()
	cutoff := now.Add(-window)
	expired := func(t time.Time) bool { return !t.After(cutoff) }
	for key, entries := range table {
		if len(entries) == 0 || expired(entries[len(entries)-1]) {
			delete(table, key)
		}
	}
	entries, ok := table[ip]
	if !ok && len(table) >= rateTableSize {
		return false
	}
	i := 0
	for i < len(entries) && expired(entries[i]) {
		i++
	}
	entries = entries[i:]
	if len(entries) >= limit {
		table[ip] = entries
		return false
	}
	table[ip] = append(entries, now)
	return true
}
