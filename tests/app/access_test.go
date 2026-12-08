package app_test

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/app"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }
func addr(s string) netip.Addr           { return netip.MustParseAddr(s) }
func prefixes(s string) []netip.Prefix   { p, _ := app.ParseNetworks(s); return p }
func newClock() *clock                   { return &clock{t: time.Unix(1000, 0)} }
func policyWith(c *clock, o ...app.AccessOption) *app.AccessPolicy {
	return app.NewAccessPolicy(prefixes("192.0.2.0/24"), append(o, app.WithClock(c.now))...)
}

func TestAccessConnectionAndAuthenticationLimits(t *testing.T) {
	p := app.NewAccessPolicy(prefixes("192.0.2.0/24"), app.WithConnectionLimits(128, 1))
	require.False(t, p.Acquire(addr("198.51.100.2")), "address outside the allowed networks was admitted")
	require.True(t, p.Acquire(addr("192.0.2.2")), "per-address limit")
	require.False(t, p.Acquire(addr("192.0.2.2")), "per-address limit")
	p.Release(addr("192.0.2.2"))
	require.True(t, p.Acquire(addr("192.0.2.2")), "released slot was not reusable")
	for i := 0; i < 10; i++ {
		require.True(t, p.AllowAuthentication(addr("192.0.2.2")), "authentication %d refused", i+1)
	}
	require.False(t, p.AllowAuthentication(addr("192.0.2.2")), "eleventh authentication allowed")
}

func TestAccessDefaultsAndTotalLimit(t *testing.T) {
	c := newClock()
	p := app.NewAccessPolicy(prefixes("0.0.0.0/0"), app.WithClock(c.now))
	for i := 0; i < 16; i++ {
		require.True(t, p.Acquire(addr("192.0.2.1")), "connection %d refused", i+1)
	}
	require.False(t, p.Acquire(addr("192.0.2.1")), "seventeenth connection from one address admitted")
	for i := 0; i < 128-16; i++ {
		require.True(t, p.Acquire(netip.AddrFrom4([4]byte{10, 0, byte(i / 8), byte(i)})), "connection %d refused", i+17)
	}
	require.False(t, p.Acquire(addr("198.51.100.1")), "connection 129 admitted")
	p.Release(addr("192.0.2.1"))
	p.Release(addr("203.0.113.9")) // never admitted: no effect on the total
	require.True(t, p.Acquire(addr("198.51.100.1")), "total limit after release")
	require.False(t, p.Acquire(addr("198.51.100.2")), "total limit after release")
}

func TestAccessAttemptWindow(t *testing.T) {
	c := newClock()
	p := policyWith(c)
	ip := addr("192.0.2.3")
	for i := 0; i < 30; i++ {
		require.True(t, p.Acquire(ip), "attempt %d refused", i+1)
		p.Release(ip)
		c.advance(100 * time.Millisecond)
	}
	require.False(t, p.Acquire(ip), "31st attempt within 10 seconds admitted")
	// The first attempt was at t=0; at t=10s it has expired.
	c.advance(10*time.Second - 3*time.Second)
	require.True(t, p.Acquire(ip), "window did not slide by exactly the expired attempts")
	require.False(t, p.Acquire(ip), "window did not slide by exactly the expired attempts")
}

func TestAuthenticationWindowAndTableBound(t *testing.T) {
	c := newClock()
	p := app.NewAccessPolicy(prefixes("0.0.0.0/0"), app.WithClock(c.now))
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

func TestAccessAddressForms(t *testing.T) {
	p := app.NewAccessPolicy(prefixes("192.0.2.0/24"), app.WithConnectionLimits(128, 1))
	require.True(t, p.Acquire(addr("::ffff:192.0.2.5")), "IPv4-mapped addresses must share the IPv4 address's limits")
	require.False(t, p.Acquire(addr("192.0.2.5")), "IPv4-mapped addresses must share the IPv4 address's limits")
	p.Release(addr("192.0.2.5"))
	require.True(t, p.Acquire(addr("192.0.2.5")), "release through the plain form")
	require.False(t, p.Acquire(addr("2001:db8::1")), "non-IPv4 address admitted")
	require.False(t, p.Acquire(netip.Addr{}), "non-IPv4 address admitted")
}

func TestHashSlots(t *testing.T) {
	p := app.NewAccessPolicy(prefixes("0.0.0.0/0"))
	first, err := p.AcquireHash(context.Background())
	require.NoError(t, err)
	second, err := p.AcquireHash(context.Background())
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err = p.AcquireHash(ctx)
	require.Error(t, err, "third hash slot granted")
	first()
	first() // idempotent
	third, err := p.AcquireHash(context.Background())
	require.NoError(t, err)
	ctx, cancel = context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err = p.AcquireHash(ctx)
	require.Error(t, err, "a double release freed two slots")
	second()
	third()
}
