package relay_test

// Ports internal/games/rod/relay_test.go's RelayConfigTests
// (tests/test_rod_relay.py) to the generic relay configuration.

import (
	"maps"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/rod"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/relay"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/relaytest"
)

func TestRelayConfigDefaultOffAndExplicitBoundedNonoverlappingPool(t *testing.T) {
	reserved := []int{8080, 8081, 30000, 30001, 30002, 30040, 30041, 30042}
	load := func(values map[string]string, enabled bool) (*relay.Config, error) {
		return relay.LoadConfig(relaytest.Env(values), rod.RelayEnvPrefix, "192.0.2.1", enabled, reserved)
	}
	cfg, err := load(nil, true)
	require.NoError(t, err, "default")
	require.Nil(t, cfg, "default")
	enabled := map[string]string{"TUBISOFT_ROD_RELAY_MODE": "relay"}
	cfg, err = load(enabled, true)
	require.NoError(t, err)
	want := relay.Config{Bind: netip.MustParseAddr("0.0.0.0"), Address: netip.MustParseAddr("192.0.2.1"), First: 30400, Last: 30431}
	require.Equal(t, want, *cfg)
	// The bind address falls back to TUBISOFT_BIND_IP.
	cfg, err = load(map[string]string{"TUBISOFT_ROD_RELAY_MODE": "relay", "TUBISOFT_BIND_IP": "192.0.2.5"}, true)
	require.NoError(t, err, "bind fallback")
	require.Equal(t, netip.MustParseAddr("192.0.2.5"), cfg.Bind, "bind fallback")
	for _, extra := range []map[string]string{
		{"TUBISOFT_ROD_RELAY_MODE": "adaptive"},
		{"TUBISOFT_ROD_RELAY_FIRST_PORT": "30040"},
		{"TUBISOFT_ROD_RELAY_LAST_PORT": "65536"},
		{"TUBISOFT_ROD_RELAY_LAST_PORT": "30528"},
		{"TUBISOFT_ROD_RELAY_ADVERTISE_IP": "0.0.0.0"},
		{"TUBISOFT_ROD_RELAY_ADVERTISE_IP": "127.0.0.1"},
		{"TUBISOFT_ROD_RELAY_ADVERTISE_IP": "224.0.0.1"},
		{"TUBISOFT_ROD_RELAY_ADVERTISE_IP": "255.255.255.255"},
		{"TUBISOFT_ROD_RELAY_ADVERTISE_IP": "::1"},
		{"TUBISOFT_ROD_RELAY_BIND_IP": ""},
		{"TUBISOFT_ROD_RELAY_FIRST_PORT": "1023"},
		{"TUBISOFT_ROD_RELAY_FIRST_PORT": "30431"},
		{"TUBISOFT_ROD_RELAY_FIRST_PORT": "x"},
	} {
		values := map[string]string{"TUBISOFT_ROD_RELAY_MODE": "relay"}
		maps.Copy(values, extra)
		_, err := load(values, true)
		require.Error(t, err, "accepted %v", extra)
	}
	// TUBISOFT_GAMES without the title.
	_, err = load(enabled, false)
	require.Error(t, err, "relay without its title accepted")
	// Another title's prefix reads only its own variables.
	other, err := relay.LoadConfig(relaytest.Env(enabled), "TUBISOFT_OTHER_RELAY", "192.0.2.1", true, reserved)
	require.NoError(t, err, "other prefix")
	require.Nil(t, other, "other prefix")
}
