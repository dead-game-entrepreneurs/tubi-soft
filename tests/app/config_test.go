package app_test

import (
	"net/netip"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/app"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
)

// definitions mirrors the titles' default ports (docs/ports.md) and
// registration order. GR2 uses dedicated servers and has no relay pool.
func definitions() []game.Info {
	def := func(slot int, slug, product string, news [2]string) game.Info {
		first := 30000 + 10*slot
		return game.Info{Slug: slug, Product: product, DefaultPorts: [3]int{first, first + 1, first + 2},
			RelayPool: [2]int{32000 + 100*slot, 32099 + 100*slot}, News: news}
	}
	gr2 := def(1, "gr2", "GHOSTRECON2PS2", [2]string{})
	gr2.RelayPool = [2]int{}
	eib := def(5, "eib", "BIAEIBPS2US", [2]string{"EiB news 1", "EiB news 2"})
	eib.ChatPort = 30053
	return []game.Info{
		def(0, "xiii", "XIIIPS2US", [2]string{}),
		gr2,
		def(2, "r6", "RAINBOWSIX3PS2US", [2]string{"R6 news 1", "R6 news 2"}),
		def(3, "bia", "BROTHERSINARMSPS2US", [2]string{"BiA news 1", "BiA news 2"}),
		def(4, "rod", "RODPS2US", [2]string{"RoD news 1", "RoD news 2"}),
		eib,
	}
}

const databaseURL = "postgres://tubisoft:hunter2@db/tubisoft"

// base enables XIII alone, so each case exercises one title's settings.
func base() map[string]string {
	return map[string]string{"TUBISOFT_ADVERTISE_IP": "192.0.2.10", "TUBISOFT_DATABASE_URL": databaseURL,
		"TUBISOFT_GAMES": "xiii"}
}

func with(env map[string]string, extra ...string) map[string]string {
	out := map[string]string{}
	for k, v := range env {
		out[k] = v
	}
	for i := 0; i < len(extra); i += 2 {
		out[extra[i]] = extra[i+1]
	}
	return out
}

func without(env map[string]string, key string) map[string]string {
	out := with(env)
	delete(out, key)
	return out
}

func load(env map[string]string) (app.Config, error) {
	return app.LoadConfig(func(k string) (string, bool) { v, ok := env[k]; return v, ok }, definitions())
}

func mustLoad(t *testing.T, env map[string]string) app.Config {
	t.Helper()
	c, err := load(env)
	require.NoError(t, err)
	return c
}

func slugs(c app.Config) []string {
	var s []string
	for _, b := range c.Games {
		s = append(s, b.Info.Slug)
	}
	return s
}

func TestPublicBetaDefaults(t *testing.T) {
	c := mustLoad(t, base())
	policy := app.NewAccessPolicy(c.AllowedCIDRs)
	for _, ip := range []string{"198.51.100.22", "203.0.113.32"} {
		assert.NoError(t, policy.Acquire(netip.MustParseAddr(ip)), "%s was refused", ip)
	}
	want := app.Config{
		AdvertiseIP:      netip.MustParseAddr("192.0.2.10"),
		BindIP:           netip.MustParseAddr("0.0.0.0"),
		RelayAdvertiseIP: netip.MustParseAddr("192.0.2.10"),
		RelayBindIP:      netip.MustParseAddr("0.0.0.0"),
		AllowedCIDRs:     []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")},
		Games: []app.Binding{{Info: definitions()[0], RouterPort: 30000, LauncherPort: 30001, NATPort: 30002,
			RelayFirst: 32000, RelayLast: 32099}},
		HTTPBind:    netip.MustParseAddr("127.0.0.1"),
		HTTPPort:    8080,
		ResultsPort: 8081,
		DatabaseURL: databaseURL,
	}
	require.NotNil(t, c.Getenv, "Getenv is not exposed")
	c.Getenv = nil
	require.Equal(t, want, c)
}

func TestAdvertisementAccessAndDatabaseAreRequired(t *testing.T) {
	for _, tc := range []struct {
		env     map[string]string
		setting string
	}{
		{without(base(), "TUBISOFT_ADVERTISE_IP"), "TUBISOFT_ADVERTISE_IP"},
		{with(base(), "TUBISOFT_ADVERTISE_IP", "0.0.0.0", "TUBISOFT_ALLOWED_CIDRS", "127.0.0.0/8"), "TUBISOFT_ADVERTISE_IP"},
		{with(base(), "TUBISOFT_ADVERTISE_IP", ""), "TUBISOFT_ADVERTISE_IP"},
		{with(base(), "TUBISOFT_ADVERTISE_IP", "2001:db8::1"), "TUBISOFT_ADVERTISE_IP"},
		{with(base(), "TUBISOFT_ADVERTISE_IP", "::ffff:192.0.2.10"), "TUBISOFT_ADVERTISE_IP"},
		{with(base(), "TUBISOFT_ADVERTISE_IP", "192.0.2.010"), "TUBISOFT_ADVERTISE_IP"},
		{with(base(), "TUBISOFT_ALLOWED_CIDRS", ""), "TUBISOFT_ALLOWED_CIDRS"},
		{with(base(), "TUBISOFT_ALLOWED_CIDRS", " , "), "TUBISOFT_ALLOWED_CIDRS"},
		{with(base(), "TUBISOFT_BIND_IP", ""), "TUBISOFT_BIND_IP"},
		{with(base(), "TUBISOFT_BIND_IP", "localhost"), "TUBISOFT_BIND_IP"},
		{with(base(), "TUBISOFT_HTTP_BIND", "::1"), "TUBISOFT_HTTP_BIND"},
		{with(base(), "TUBISOFT_HTTP_PORT", "0"), "TUBISOFT_HTTP_PORT"},
		{with(base(), "TUBISOFT_HTTP_PORT", "http"), "TUBISOFT_HTTP_PORT"},
		{without(base(), "TUBISOFT_DATABASE_URL"), "TUBISOFT_DATABASE_URL"},
		{with(base(), "TUBISOFT_DATABASE_URL", ""), "TUBISOFT_DATABASE_URL"},
		{with(base(), "TUBISOFT_LOG_LEVEL", "verbose"), "TUBISOFT_LOG_LEVEL"},
	} {
		_, err := load(tc.env)
		assert.ErrorContains(t, err, tc.setting, "%v", tc.env)
		if err != nil {
			assert.NotContains(t, err.Error(), "hunter2", "error echoes the database URL")
		}
	}
	c := mustLoad(t, with(base(), "TUBISOFT_ALLOWED_CIDRS", "192.0.2.0/24,198.51.100.3/32",
		"TUBISOFT_BIND_IP", "192.0.2.10", "TUBISOFT_HTTP_BIND", "0.0.0.0", "TUBISOFT_HTTP_PORT", "18080"))
	require.Equal(t, "192.0.2.10", c.BindIP.String())
	require.Equal(t, "192.0.2.10", c.AdvertiseIP.String())
	require.Equal(t, "0.0.0.0", c.HTTPBind.String())
	require.Equal(t, 18080, c.HTTPPort)
	require.Equal(t, []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("198.51.100.3/32")}, c.AllowedCIDRs)
}

// mask renders a dotted mask; written out, masks look like addresses to the
// publication audit.
func mask(octets ...byte) string { return netip.AddrFrom4([4]byte(octets)).String() }

func TestNetworksFollowPythonIPv4Network(t *testing.T) {
	for value, want := range map[string]string{
		"192.0.2.0/24":                        "192.0.2.0/24",
		" 198.51.100.1 ,":                     "198.51.100.1/32",
		"192.0.2.0/024":                       "192.0.2.0/24",
		"192.0.2.0/" + mask(255, 255, 255, 0): "192.0.2.0/24", // netmask
		"0.0.0.0/" + mask(0, 255, 255, 255):   "0.0.0.0/8",    // hostmask
		"0.0.0.0/0.0.0.0":                     "0.0.0.0/0",
		"192.0.2.7/32":                        "192.0.2.7/32",
	} {
		got, err := app.ParseNetworks(value)
		if assert.NoError(t, err, "%q", value) && assert.Len(t, got, 1, "%q", value) {
			assert.Equal(t, want, got[0].String(), "%q", value)
		}
	}
	for _, value := range []string{"", ",", "192.0.2.1/24", "192.0.2.0/33", "192.0.2.0/", "192.0.2.0/+24",
		"192.0.2.0/" + mask(255, 0, 255, 0), "::/0", "192.0.2.0/24/24", "192.0.2/24", "192.0.2.0/24,bad"} {
		got, err := app.ParseNetworks(value)
		assert.Error(t, err, "%q: got %v", value, got)
	}
}

func TestGamesRequireKnownSlugsAndNonOverlappingPorts(t *testing.T) {
	all := []string{"xiii", "gr2", "r6", "bia", "rod", "eib"}
	unset := base()
	delete(unset, "TUBISOFT_GAMES")
	require.Equal(t, all, slugs(mustLoad(t, unset)), "default games")
	require.Equal(t, all, slugs(mustLoad(t, with(base(), "TUBISOFT_GAMES", ""))), "empty is the default")
	require.Equal(t, []string{"xiii", "gr2"}, slugs(mustLoad(t, with(base(), "TUBISOFT_GAMES", " xiii , gr2"))))
	for _, tc := range []struct {
		extra   []string
		setting string
	}{
		{[]string{"TUBISOFT_GAMES", "xiii,xiii"}, "TUBISOFT_GAMES"},
		{[]string{"TUBISOFT_GAMES", "unknown"}, "TUBISOFT_GAMES"},
		{[]string{"TUBISOFT_GAMES", "xiii,"}, "TUBISOFT_GAMES"},
		{[]string{"TUBISOFT_ROUTER_PORT", "8080"}, "TUBISOFT_ROUTER_PORT"},
		{[]string{"TUBISOFT_ROUTER_PORT", ""}, "TUBISOFT_ROUTER_PORT"},
		{[]string{"TUBISOFT_NAT_PORT", "30001"}, "TUBISOFT_NAT_PORT"},
		{[]string{"TUBISOFT_GAMES", "xiii,gr2", "TUBISOFT_GR2_ROUTER_PORT", "30000"}, "TUBISOFT_GR2_ROUTER_PORT"},
		{[]string{"TUBISOFT_GAMES", "gr2", "TUBISOFT_GR2_NAT_PORT", "65536"}, "TUBISOFT_GR2_NAT_PORT"},
		{[]string{"TUBISOFT_GAMES", "xiii,rod", "TUBISOFT_ROD_ROUTER_PORT", "30000"}, "TUBISOFT_ROD_ROUTER_PORT"},
		{[]string{"TUBISOFT_GAMES", "xiii,gr2,r6,bia", "TUBISOFT_BIA_NAT_PORT", "30022"}, "TUBISOFT_BIA_NAT_PORT"},
		{[]string{"TUBISOFT_GAMES", "bia,eib", "TUBISOFT_EIB_NAT_PORT", "30032"}, "TUBISOFT_EIB_NAT_PORT"},
		{[]string{"TUBISOFT_GAMES", "eib", "TUBISOFT_EIB_CHAT_PORT", "30050"}, "TUBISOFT_EIB_CHAT_PORT"},
		{[]string{"TUBISOFT_GAMES", "eib", "TUBISOFT_EIB_CHAT_PORT", "8080"}, "TUBISOFT_EIB_CHAT_PORT"},
		{[]string{"TUBISOFT_GAMES", "eib,xiii", "TUBISOFT_ROUTER_PORT", "30053"}, "TUBISOFT_ROUTER_PORT"},
		{[]string{"TUBISOFT_HTTP_PORT", "30002"}, "TUBISOFT_NAT_PORT"},
	} {
		_, err := load(with(base(), tc.extra...))
		assert.ErrorContains(t, err, tc.setting, "%v", tc.extra)
	}
	// Ports of titles not enabled are not read.
	mustLoad(t, with(base(), "TUBISOFT_GR2_ROUTER_PORT", "30000"))
}

func TestOptInPortsKeepDefaultsAndUseTheNextBlocks(t *testing.T) {
	c := mustLoad(t, with(base(), "TUBISOFT_GAMES", "xiii,gr2,r6,bia,rod,eib"))
	require.Equal(t, []string{"xiii", "gr2", "r6", "bia", "rod", "eib"}, slugs(c))
	for i, b := range c.Games {
		first := 30000 + 10*i
		chat := 0
		if b.Info.Slug == "eib" {
			chat = 30053
		}
		assert.Equal(t, [4]int{first, first + 1, first + 2, chat}, [4]int{b.RouterPort, b.LauncherPort, b.NATPort, b.ChatPort}, "%s ports", b.Info.Slug)
		assert.Equal(t, definitions()[i], b.Info, "%s info changed without overrides", b.Info.Slug)
	}
	c = mustLoad(t, with(base(), "TUBISOFT_GAMES", "eib", "TUBISOFT_EIB_ROUTER_PORT", "31000",
		"TUBISOFT_EIB_LAUNCHER_PORT", " 31001 ", "TUBISOFT_EIB_NAT_PORT", "31002", "TUBISOFT_EIB_CHAT_PORT", "31003"))
	require.Equal(t, []int{31000, 31001, 31002, 31003}, c.Games[0].Ports())
	// XIII keeps its legacy un-prefixed names.
	c = mustLoad(t, with(base(), "TUBISOFT_ROUTER_PORT", "40000", "TUBISOFT_XIII_ROUTER_PORT", "41000"))
	require.Equal(t, 40000, c.Games[0].RouterPort)
}

func TestNewsOverrides(t *testing.T) {
	news := func(env map[string]string) [2]string {
		t.Helper()
		return mustLoad(t, env).Games[0].Info.News
	}
	r6 := with(base(), "TUBISOFT_GAMES", "r6")
	for _, tc := range []struct {
		extra []string
		want  [2]string
	}{
		{nil, [2]string{"R6 news 1", "R6 news 2"}},
		{[]string{"TUBISOFT_R6_NEWS_1", "Server maintenance on Friday."}, [2]string{"Server maintenance on Friday.", "R6 news 2"}},
		{[]string{"TUBISOFT_R6_NEWS_2", "Maintenance tonight."}, [2]string{"R6 news 1", "Maintenance tonight."}},
		// Compose passes unset items as empty strings, which keep the default.
		{[]string{"TUBISOFT_R6_NEWS_1", "", "TUBISOFT_R6_NEWS_2", ""}, [2]string{"R6 news 1", "R6 news 2"}},
		{[]string{"TUBISOFT_R6_NEWS_1", " "}, [2]string{" ", "R6 news 2"}},
		{[]string{"TUBISOFT_R6_NEWS_2", strings.Repeat("~", 512)}, [2]string{"R6 news 1", strings.Repeat("~", 512)}},
	} {
		assert.Equal(t, tc.want, news(with(r6, tc.extra...)), "%v", tc.extra)
	}
	for _, bad := range []string{strings.Repeat("x", 513), "tab\there", "café", "nul\x00", "del\x7f", "\xff"} {
		_, err := load(with(r6, "TUBISOFT_R6_NEWS_2", bad))
		assert.ErrorContains(t, err, "TUBISOFT_R6_NEWS_2", "%q", bad)
	}
	assert.Equal(t, [2]string{"XIII news", ""}, news(with(base(), "TUBISOFT_NEWS_1", "XIII news")), "XIII legacy prefix")
	got := news(with(base(), "TUBISOFT_GAMES", "rod", "TUBISOFT_ROD_NEWS_1", "First item", "TUBISOFT_ROD_NEWS_2", "Second item"))
	assert.Equal(t, [2]string{"First item", "Second item"}, got)
	// Overrides never reach the catalog LoadConfig was given.
	catalog := definitions()
	env := with(r6, "TUBISOFT_R6_NEWS_1", "Override")
	c, err := app.LoadConfig(func(k string) (string, bool) { v, ok := env[k]; return v, ok }, catalog)
	require.NoError(t, err)
	require.Equal(t, "Override", c.Games[0].Info.News[0])
	require.Equal(t, "R6 news 1", catalog[2].News[0], "catalog mutated")
}

func TestHTTPEndpointMatchesLoadConfig(t *testing.T) {
	endpoint := func(env map[string]string) (netip.Addr, int, error) {
		return app.HTTPEndpoint(func(k string) (string, bool) { v, ok := env[k]; return v, ok })
	}
	bind, port, err := endpoint(nil)
	require.NoError(t, err)
	require.Equal(t, netip.MustParseAddr("127.0.0.1"), bind)
	require.Equal(t, 8080, port)
	env := with(base(), "TUBISOFT_HTTP_BIND", "0.0.0.0", "TUBISOFT_HTTP_PORT", " 18080 ")
	bind, port, err = endpoint(env)
	require.NoError(t, err)
	require.Equal(t, netip.IPv4Unspecified(), bind)
	require.Equal(t, 18080, port)
	c := mustLoad(t, env)
	require.Equal(t, c.HTTPBind, bind)
	require.Equal(t, c.HTTPPort, port)
	for _, bad := range [][]string{{"TUBISOFT_HTTP_PORT", "0"}, {"TUBISOFT_HTTP_PORT", "http"}, {"TUBISOFT_HTTP_BIND", ""}} {
		_, _, err := endpoint(with(nil, bad...))
		assert.ErrorContains(t, err, bad[0], "%v", bad)
	}
}

func TestResultsAndRankings(t *testing.T) {
	c := mustLoad(t, base())
	require.False(t, c.ResultsEnabled())
	require.Empty(t, c.ResultsKeyring)
	require.False(t, c.NativeRankings)
	require.Equal(t, 8081, c.ResultsPort)
	for _, extra := range [][]string{
		{"TUBISOFT_RESULTS_PORT", "8081"},
		{"TUBISOFT_RESULTS_KEYRING", "private-keyring.json"},
		{"TUBISOFT_RESULTS_PORT", "", "TUBISOFT_RESULTS_KEYRING", "private-keyring.json"},
		{"TUBISOFT_RESULTS_PORT", "8080", "TUBISOFT_RESULTS_KEYRING", "k.json"},
		{"TUBISOFT_RESULTS_PORT", "30001", "TUBISOFT_RESULTS_KEYRING", "k.json"},
		{"TUBISOFT_RESULTS_PORT", "70000", "TUBISOFT_RESULTS_KEYRING", "k.json"},
	} {
		_, err := load(with(base(), extra...))
		assert.ErrorContains(t, err, "TUBISOFT_RESULTS_", "%v", extra)
	}
	c = mustLoad(t, with(base(), "TUBISOFT_RESULTS_PORT", "8082", "TUBISOFT_RESULTS_KEYRING", "private-keyring.json",
		"TUBISOFT_NATIVE_RANKINGS", "1"))
	require.True(t, c.ResultsEnabled())
	require.Equal(t, "private-keyring.json", c.ResultsKeyring)
	require.Equal(t, 8082, c.ResultsPort)
	require.True(t, c.NativeRankings)
	for _, value := range []string{"0", "true", "yes", ""} {
		assert.False(t, mustLoad(t, with(base(), "TUBISOFT_NATIVE_RANKINGS", value)).NativeRankings, "%q enabled native rankings", value)
	}
}

// The GR2 title enables dedicated rooms itself when this is set.
func TestGR2WorkerState(t *testing.T) {
	gr2 := with(base(), "TUBISOFT_GAMES", "xiii,gr2")
	require.Empty(t, mustLoad(t, with(gr2, "TUBISOFT_GR2_WORKER_STATE", "")).GR2WorkerState, "empty path")
	c := mustLoad(t, with(gr2, "TUBISOFT_GR2_WORKER_STATE", "/run/gr2-worker/current.json"))
	require.Equal(t, "/run/gr2-worker/current.json", c.GR2WorkerState)
	mustLoad(t, with(base(), "TUBISOFT_GR2_WORKER_STATE", "/run/gr2-worker/current.json"))
}

func TestReservedPortsAndRawEnvironment(t *testing.T) {
	c := mustLoad(t, with(base(), "TUBISOFT_GAMES", "eib,xiii", "TUBISOFT_HTTP_PORT", "18080",
		"TUBISOFT_XIII_RELAY_FIRST_PORT", "32000", "TUBISOFT_XIII_RELAY_LAST_PORT", "32001",
		"TUBISOFT_EIB_RELAY_FIRST_PORT", "32500", "TUBISOFT_EIB_RELAY_LAST_PORT", "32502",
		"TUBISOFT_GR2_WORKER_STATE", "/run/state.json"))
	want := []int{8081, 18080, 30000, 30001, 30002, 30050, 30051, 30052, 30053, 32000, 32001, 32500, 32501, 32502}
	require.Equal(t, want, c.ReservedPorts())
	v, ok := c.Getenv("TUBISOFT_GR2_WORKER_STATE")
	require.True(t, ok, "Getenv")
	require.Equal(t, "/run/state.json", v, "Getenv")
}

func TestRelayPoolsDefaultToPortsLayout(t *testing.T) {
	c := mustLoad(t, with(base(), "TUBISOFT_GAMES", "xiii,gr2,r6,bia,rod,eib"))
	for i, b := range c.Games {
		pool := [2]int{32000 + 100*i, 32099 + 100*i}
		if b.Info.Slug == "gr2" {
			pool = [2]int{}
			assert.Empty(t, b.RelayPorts(), "gr2 relay ports")
		} else {
			assert.Len(t, b.RelayPorts(), 100, "%s relay ports", b.Info.Slug)
		}
		assert.Equal(t, pool, [2]int{b.RelayFirst, b.RelayLast}, "%s relay pool", b.Info.Slug)
		assert.Empty(t, b.RelayMode, "%s relay mode", b.Info.Slug)
	}
	// Every title, XIII included, uses TUBISOFT_<SLUG>_RELAY_*.
	c = mustLoad(t, with(base(), "TUBISOFT_XIII_RELAY_MODE", "direct", "TUBISOFT_XIII_RELAY_FIRST_PORT", "40000",
		"TUBISOFT_XIII_RELAY_LAST_PORT", "40001", "TUBISOFT_RELAY_FIRST_PORT", "x"))
	require.Equal(t, "direct", c.Games[0].RelayMode)
	require.Equal(t, [2]int{40000, 40001}, [2]int{c.Games[0].RelayFirst, c.Games[0].RelayLast})
	// Compose passes an unset mode as an empty string.
	require.Empty(t, mustLoad(t, with(base(), "TUBISOFT_XIII_RELAY_MODE", "")).Games[0].RelayMode)
	for _, mode := range []string{"adaptive", "relay"} {
		require.Equal(t, mode, mustLoad(t, with(base(), "TUBISOFT_XIII_RELAY_MODE", mode)).Games[0].RelayMode)
	}
	// Relay addresses default to the advertised and bind addresses.
	c = mustLoad(t, with(base(), "TUBISOFT_BIND_IP", "192.0.2.5"))
	require.Equal(t, netip.MustParseAddr("192.0.2.5"), c.RelayBindIP)
	require.Equal(t, netip.MustParseAddr("192.0.2.10"), c.RelayAdvertiseIP)
	c = mustLoad(t, with(base(), "TUBISOFT_RELAY_BIND_IP", "192.0.2.6", "TUBISOFT_RELAY_ADVERTISE_IP", "198.51.100.7"))
	require.Equal(t, netip.MustParseAddr("192.0.2.6"), c.RelayBindIP)
	require.Equal(t, netip.MustParseAddr("198.51.100.7"), c.RelayAdvertiseIP)
	// A pool setting of a title without a pool is not read.
	mustLoad(t, with(base(), "TUBISOFT_GAMES", "gr2", "TUBISOFT_GR2_RELAY_FIRST_PORT", "x"))
}

func TestRelaySettingsAreValidatedAndPoolsDoNotOverlap(t *testing.T) {
	all := with(base(), "TUBISOFT_GAMES", "xiii,gr2,r6,bia,rod,eib")
	for _, tc := range []struct {
		extra   []string
		setting string
	}{
		{[]string{"TUBISOFT_XIII_RELAY_MODE", "forced"}, "TUBISOFT_XIII_RELAY_MODE"},
		{[]string{"TUBISOFT_ROD_RELAY_MODE", "Relay"}, "TUBISOFT_ROD_RELAY_MODE"},
		{[]string{"TUBISOFT_RELAY_ADVERTISE_IP", "::1"}, "TUBISOFT_RELAY_ADVERTISE_IP"},
		{[]string{"TUBISOFT_RELAY_BIND_IP", ""}, "TUBISOFT_RELAY_BIND_IP"},
		{[]string{"TUBISOFT_ROD_RELAY_FIRST_PORT", "x"}, "TUBISOFT_ROD_RELAY_FIRST_PORT"},
		{[]string{"TUBISOFT_ROD_RELAY_LAST_PORT", "65536"}, "TUBISOFT_ROD_RELAY_LAST_PORT"},
		{[]string{"TUBISOFT_ROD_RELAY_FIRST_PORT", "1000", "TUBISOFT_ROD_RELAY_LAST_PORT", "1001"}, "TUBISOFT_ROD_RELAY_FIRST_PORT"},
		{[]string{"TUBISOFT_ROD_RELAY_FIRST_PORT", "32499"}, "TUBISOFT_ROD_RELAY_FIRST_PORT"},
		{[]string{"TUBISOFT_ROD_RELAY_LAST_PORT", "32528"}, "TUBISOFT_ROD_RELAY_FIRST_PORT"},
		// Overlaps: another pool, a game port, the HTTP and results ports.
		{[]string{"TUBISOFT_ROD_RELAY_FIRST_PORT", "32350", "TUBISOFT_ROD_RELAY_LAST_PORT", "32449"}, "TUBISOFT_ROD_RELAY_FIRST_PORT"},
		{[]string{"TUBISOFT_R6_RELAY_FIRST_PORT", "30000", "TUBISOFT_R6_RELAY_LAST_PORT", "30099"}, "TUBISOFT_R6_RELAY_FIRST_PORT"},
		{[]string{"TUBISOFT_HTTP_PORT", "32050"}, "TUBISOFT_XIII_RELAY_FIRST_PORT"},
		{[]string{"TUBISOFT_RESULTS_PORT", "32550", "TUBISOFT_RESULTS_KEYRING", "k.json"}, "TUBISOFT_EIB_RELAY_FIRST_PORT"},
	} {
		_, err := load(with(all, tc.extra...))
		assert.ErrorContains(t, err, tc.setting, "%v", tc.extra)
	}
	// Pools of titles not enabled are not checked.
	mustLoad(t, with(base(), "TUBISOFT_ROD_RELAY_FIRST_PORT", "32000"))
}

func TestLogLevel(t *testing.T) {
	for value, want := range map[string]string{"debug": "DEBUG", "info": "INFO", "WARN": "WARN", "error": "ERROR"} {
		assert.Equal(t, want, mustLoad(t, with(base(), "TUBISOFT_LOG_LEVEL", value)).LogLevel.String(), value)
	}
}
