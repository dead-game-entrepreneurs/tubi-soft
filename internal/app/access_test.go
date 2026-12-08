package app

import (
	"context"
	"net/netip"
	"sync"
	"testing"
	"time"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }
func addr(s string) netip.Addr           { return netip.MustParseAddr(s) }
func prefixes(s string) []netip.Prefix   { p, _ := ParseNetworks(s); return p }
func newClock() *clock                   { return &clock{t: time.Unix(1000, 0)} }
func policyWith(c *clock, o ...AccessOption) *AccessPolicy {
	return NewAccessPolicy(prefixes("192.0.2.0/24"), append(o, WithClock(c.now))...)
}

func TestAccessConnectionAndAuthenticationLimits(t *testing.T) {
	p := NewAccessPolicy(prefixes("192.0.2.0/24"), WithConnectionLimits(128, 1))
	if p.Acquire(addr("198.51.100.2")) {
		t.Fatal("address outside the allowed networks was admitted")
	}
	if !p.Acquire(addr("192.0.2.2")) || p.Acquire(addr("192.0.2.2")) {
		t.Fatal("per-address limit")
	}
	p.Release(addr("192.0.2.2"))
	if !p.Acquire(addr("192.0.2.2")) {
		t.Fatal("released slot was not reusable")
	}
	for i := 0; i < 10; i++ {
		if !p.AllowAuthentication(addr("192.0.2.2")) {
			t.Fatalf("authentication %d refused", i+1)
		}
	}
	if p.AllowAuthentication(addr("192.0.2.2")) {
		t.Fatal("eleventh authentication allowed")
	}
}

func TestAccessDefaultsAndTotalLimit(t *testing.T) {
	c := newClock()
	p := NewAccessPolicy(prefixes("0.0.0.0/0"), WithClock(c.now))
	for i := 0; i < 16; i++ {
		if !p.Acquire(addr("192.0.2.1")) {
			t.Fatalf("connection %d refused", i+1)
		}
	}
	if p.Acquire(addr("192.0.2.1")) {
		t.Fatal("seventeenth connection from one address admitted")
	}
	for i := 0; i < 128-16; i++ {
		if !p.Acquire(netip.AddrFrom4([4]byte{10, 0, byte(i / 8), byte(i)})) {
			t.Fatalf("connection %d refused", i+17)
		}
	}
	if p.Acquire(addr("198.51.100.1")) {
		t.Fatal("connection 129 admitted")
	}
	p.Release(addr("192.0.2.1"))
	p.Release(addr("203.0.113.9")) // never admitted: no effect on the total
	if !p.Acquire(addr("198.51.100.1")) || p.Acquire(addr("198.51.100.2")) {
		t.Fatal("total limit after release")
	}
}

func TestAccessAttemptWindow(t *testing.T) {
	c := newClock()
	p := policyWith(c)
	ip := addr("192.0.2.3")
	for i := 0; i < 30; i++ {
		if !p.Acquire(ip) {
			t.Fatalf("attempt %d refused", i+1)
		}
		p.Release(ip)
		c.advance(100 * time.Millisecond)
	}
	if p.Acquire(ip) {
		t.Fatal("31st attempt within 10 seconds admitted")
	}
	// The first attempt was at t=0; at t=10s it has expired.
	c.advance(10*time.Second - 3*time.Second)
	if !p.Acquire(ip) || p.Acquire(ip) {
		t.Fatal("window did not slide by exactly the expired attempts")
	}
}

func TestAuthenticationWindowAndTableBound(t *testing.T) {
	c := newClock()
	p := NewAccessPolicy(prefixes("0.0.0.0/0"), WithClock(c.now))
	ip := addr("192.0.2.4")
	for i := 0; i < 10; i++ {
		p.AllowAuthentication(ip)
	}
	if p.AllowAuthentication(ip) {
		t.Fatal("limit")
	}
	c.advance(59 * time.Second)
	if p.AllowAuthentication(ip) {
		t.Fatal("expired early")
	}
	c.advance(time.Second)
	if !p.AllowAuthentication(ip) {
		t.Fatal("did not expire after 60 seconds")
	}

	c.advance(time.Hour)
	for i := 0; i < 2048; i++ {
		if !p.AllowAuthentication(netip.AddrFrom4([4]byte{10, 1, byte(i >> 8), byte(i)})) {
			t.Fatalf("address %d refused", i)
		}
	}
	if p.AllowAuthentication(addr("198.51.100.1")) {
		t.Fatal("rate table grew past 2048 addresses")
	}
	if !p.AllowAuthentication(netip.AddrFrom4([4]byte{10, 1, 0, 0})) {
		t.Fatal("known address refused while the table is full")
	}
	c.advance(time.Minute)
	if !p.AllowAuthentication(addr("198.51.100.1")) {
		t.Fatal("expired entries were not swept")
	}
}

func TestAccessAddressForms(t *testing.T) {
	p := NewAccessPolicy(prefixes("192.0.2.0/24"), WithConnectionLimits(128, 1))
	if !p.Acquire(addr("::ffff:192.0.2.5")) || p.Acquire(addr("192.0.2.5")) {
		t.Fatal("IPv4-mapped addresses must share the IPv4 address's limits")
	}
	p.Release(addr("192.0.2.5"))
	if !p.Acquire(addr("192.0.2.5")) {
		t.Fatal("release through the plain form")
	}
	if p.Acquire(addr("2001:db8::1")) || p.Acquire(netip.Addr{}) {
		t.Fatal("non-IPv4 address admitted")
	}
}

func TestHashSlots(t *testing.T) {
	p := NewAccessPolicy(prefixes("0.0.0.0/0"))
	first, err := p.AcquireHash(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	second, err := p.AcquireHash(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := p.AcquireHash(ctx); err == nil {
		t.Fatal("third hash slot granted")
	}
	first()
	first() // idempotent
	third, err := p.AcquireHash(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel = context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := p.AcquireHash(ctx); err == nil {
		t.Fatal("a double release freed two slots")
	}
	second()
	third()
}

func TestAccessConcurrentUse(t *testing.T) {
	p := NewAccessPolicy(prefixes("0.0.0.0/0"))
	var wg sync.WaitGroup
	for g := 0; g < 32; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ip := netip.AddrFrom4([4]byte{10, 2, 0, byte(g)})
			for i := 0; i < 20; i++ {
				if p.Acquire(ip) {
					p.AllowAuthentication(ip)
					p.Release(ip)
				}
				if release, err := p.AcquireHash(context.Background()); err == nil {
					release()
				}
			}
		}()
	}
	wg.Wait()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.total != 0 || len(p.active) != 0 {
		t.Fatalf("leaked connections: total %d, active %v", p.total, p.active)
	}
}
