package app

import (
	"context"
	"net/netip"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestAccessConcurrentUse stays in-package: it checks the policy's internal
// connection bookkeeping directly after concurrent use.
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
	require.Zero(t, p.total, "leaked connections: active %v", p.active)
	require.Empty(t, p.active, "leaked connections: total %d", p.total)
}
