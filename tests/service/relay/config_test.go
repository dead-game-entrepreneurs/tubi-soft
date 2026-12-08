package relay_test

// Ports internal/games/rod/relay_test.go's RelayConfigTests
// (tests/test_rod_relay.py) to the generic relay configuration. Settings are
// read by internal/app; the relay validates the values it is given.

import (
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/relay"
)

func TestRelayConfigRequiresAReachableAddressAndABoundedPool(t *testing.T) {
	valid := relay.Config{Bind: netip.MustParseAddr("0.0.0.0"), Address: netip.MustParseAddr("192.0.2.1"),
		First: 32400, Last: 32499}
	require.NoError(t, valid.Validate())
	for name, change := range map[string]func(*relay.Config){
		"wildcard address":   func(c *relay.Config) { c.Address = netip.MustParseAddr("0.0.0.0") },
		"loopback address":   func(c *relay.Config) { c.Address = netip.MustParseAddr("127.0.0.1") },
		"multicast address":  func(c *relay.Config) { c.Address = netip.MustParseAddr("224.0.0.1") },
		"broadcast address":  func(c *relay.Config) { c.Address = netip.MustParseAddr("255.255.255.255") },
		"IPv6 address":       func(c *relay.Config) { c.Address = netip.MustParseAddr("::1") },
		"no bind address":    func(c *relay.Config) { c.Bind = netip.Addr{} },
		"privileged port":    func(c *relay.Config) { c.First = 1023 },
		"one port":           func(c *relay.Config) { c.First = c.Last },
		"reversed pool":      func(c *relay.Config) { c.First, c.Last = c.Last, c.First },
		"past 65535":         func(c *relay.Config) { c.Last = 65536 },
		"oversized pool":     func(c *relay.Config) { c.Last = c.First + relay.MaxPorts },
		"no connect timeout": func(c *relay.Config) { c.Adaptive = &relay.Adaptive{} },
		"negative timeout":   func(c *relay.Config) { c.Adaptive = &relay.Adaptive{ConnectTimeout: -time.Second} },
	} {
		cfg := valid
		change(&cfg)
		assert.Error(t, cfg.Validate(), name)
	}
	largest := valid
	largest.Last = largest.First + relay.MaxPorts - 1
	require.NoError(t, largest.Validate(), "largest pool")
	adaptive := valid
	adaptive.Adaptive = &relay.Adaptive{ConnectTimeout: 10 * time.Second}
	require.NoError(t, adaptive.Validate(), "adaptive")
}

func TestRelayModes(t *testing.T) {
	for _, text := range []string{"adaptive", "relay", "direct"} {
		mode, err := relay.ParseMode(text)
		require.NoError(t, err, text)
		require.Equal(t, relay.Mode(text), mode)
	}
	for _, text := range []string{"", "Relay", "forced", "off"} {
		_, err := relay.ParseMode(text)
		assert.Error(t, err, "%q", text)
	}
}
