package app

import (
	"context"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// These tests stay in-package: they replace the policy's limits and clock, or
// check its internal connection bookkeeping directly.

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }
func addr(s string) netip.Addr           { return netip.MustParseAddr(s) }

func policy(t *testing.T, networks string) (*AccessPolicy, *clock) {
	t.Helper()
	allowed, err := ParseNetworks(networks)
	require.NoError(t, err)
	p, c := NewAccessPolicy(allowed), &clock{t: time.Unix(1000, 0)}
	p.now = c.now
	return p, c
}

func TestAccessConnectionAndAuthenticationLimits(t *testing.T) {
	p, _ := policy(t, "192.0.2.0/24")
	p.perIP = 1
	require.ErrorIs(t, p.Acquire(addr("198.51.100.2")), errNotAllowed, "address outside the allowed networks was admitted")
	require.NoError(t, p.Acquire(addr("192.0.2.2")), "per-address limit")
	require.ErrorIs(t, p.Acquire(addr("192.0.2.2")), errAddressLimit, "per-address limit")
	p.Release(addr("192.0.2.2"))
	require.NoError(t, p.Acquire(addr("192.0.2.2")), "released slot was not reusable")
	for i := 0; i < 10; i++ {
		require.True(t, p.AllowAuthentication(addr("192.0.2.2")), "authentication %d refused", i+1)
	}
	require.False(t, p.AllowAuthentication(addr("192.0.2.2")), "eleventh authentication allowed")
}

func TestAccessAttemptWindow(t *testing.T) {
	p, c := policy(t, "192.0.2.0/24")
	ip := addr("192.0.2.3")
	for i := 0; i < 30; i++ {
		require.NoError(t, p.Acquire(ip), "attempt %d refused", i+1)
		p.Release(ip)
		c.advance(100 * time.Millisecond)
	}
	require.ErrorIs(t, p.Acquire(ip), errAttemptRate, "31st attempt within 10 seconds admitted")
	// The first attempt was at t=0; at t=10s it has expired.
	c.advance(10*time.Second - 3*time.Second)
	require.NoError(t, p.Acquire(ip), "window did not slide by exactly the expired attempts")
	require.Error(t, p.Acquire(ip), "window did not slide by exactly the expired attempts")
}

func TestAuthenticationWindowAndTableBound(t *testing.T) {
	p, c := policy(t, "0.0.0.0/0")
	ip := addr("192.0.2.4")
	for i := 0; i < 10; i++ {
		p.AllowAuthentication(ip)
	}
	require.False(t, p.AllowAuthentication(ip), "limit")
	c.advance(59 * time.Second)
	require.False(t, p.AllowAuthentication(ip), "expired early")
	c.advance(time.Second)
	require.True(t, p.AllowAuthentication(ip), "did not expire after 60 seconds")

	c.advance(time.Hour)
	for i := 0; i < 2048; i++ {
		require.True(t, p.AllowAuthentication(netip.AddrFrom4([4]byte{10, 1, byte(i >> 8), byte(i)})), "address %d refused", i)
	}
	require.False(t, p.AllowAuthentication(addr("198.51.100.1")), "rate table grew past 2048 addresses")
	require.True(t, p.AllowAuthentication(netip.AddrFrom4([4]byte{10, 1, 0, 0})), "known address refused while the table is full")
	c.advance(time.Minute)
	require.True(t, p.AllowAuthentication(addr("198.51.100.1")), "expired entries were not swept")
}

func TestAccessConcurrentUse(t *testing.T) {
	all, err := ParseNetworks("0.0.0.0/0")
	require.NoError(t, err)
	p := NewAccessPolicy(all)
	var wg sync.WaitGroup
	for g := 0; g < 32; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ip := netip.AddrFrom4([4]byte{10, 2, 0, byte(g)})
			for i := 0; i < 20; i++ {
				if p.Acquire(ip) == nil {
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
	require.Zero(t, p.total, "leaked connections: active %v", p.active)
	require.Empty(t, p.active, "leaked connections: total %d", p.total)
}
