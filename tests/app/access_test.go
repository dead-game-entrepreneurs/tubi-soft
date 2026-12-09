package app_test

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/app"
)

func addr(s string) netip.Addr         { return netip.MustParseAddr(s) }
func prefixes(s string) []netip.Prefix { p, _ := app.ParseNetworks(s); return p }

// Custom limits and the fake clock are tested beside the implementation.

func TestAccessDefaultsAndTotalLimit(t *testing.T) {
	p := app.NewAccessPolicy(prefixes("0.0.0.0/0"))
	for i := 0; i < 16; i++ {
		require.NoError(t, p.Acquire(addr("192.0.2.1")), "connection %d refused", i+1)
	}
	require.Error(t, p.Acquire(addr("192.0.2.1")), "seventeenth connection from one address admitted")
	for i := 0; i < 128-16; i++ {
		require.NoError(t, p.Acquire(netip.AddrFrom4([4]byte{10, 0, byte(i / 8), byte(i)})), "connection %d refused", i+17)
	}
	require.Error(t, p.Acquire(addr("198.51.100.1")), "connection 129 admitted")
	p.Release(addr("192.0.2.1"))
	p.Release(addr("203.0.113.9")) // never admitted: no effect on the total
	require.NoError(t, p.Acquire(addr("198.51.100.1")), "total limit after release")
	require.Error(t, p.Acquire(addr("198.51.100.2")), "total limit after release")
}

func TestAccessAddressForms(t *testing.T) {
	p := app.NewAccessPolicy(prefixes("192.0.2.0/24"))
	for i := 0; i < 16; i++ {
		require.NoError(t, p.Acquire(addr("::ffff:192.0.2.5")), "connection %d refused", i+1)
	}
	require.Error(t, p.Acquire(addr("192.0.2.5")), "IPv4-mapped addresses must share the IPv4 address's limits")
	p.Release(addr("192.0.2.5"))
	require.NoError(t, p.Acquire(addr("192.0.2.5")), "release through the plain form")
	require.Error(t, p.Acquire(addr("2001:db8::1")), "non-IPv4 address admitted")
	require.Error(t, p.Acquire(netip.Addr{}), "non-IPv4 address admitted")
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
