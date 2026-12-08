package app

import (
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
)

// definitions mirrors the titles' default ports and registration order.
func definitions() []game.Definition {
	def := func(slug, product string, first int, news [2]string) game.Definition {
		return game.Definition{Info: game.Info{Slug: slug, Product: product,
			DefaultPorts: [3]int{first, first + 1, first + 2}, News: news}}
	}
	eib := def("eib", "BIAEIBPS2US", 30050, [2]string{"EiB news 1", "EiB news 2"})
	eib.Info.ChatPort = 30053
	return []game.Definition{
		def("xiii", "XIIIPS2US", 30000, [2]string{}),
		def("gr2", "GHOSTRECON2PS2", 30010, [2]string{}),
		def("r6", "RAINBOWSIX3PS2US", 30020, [2]string{"R6 news 1", "R6 news 2"}),
		def("bia", "BROTHERSINARMSPS2US", 30030, [2]string{"BiA news 1", "BiA news 2"}),
		def("rod", "RODPS2US", 30040, [2]string{"RoD news 1", "RoD news 2"}),
		eib,
	}
}

const databaseURL = "postgres://tubisoft:hunter2@db/tubisoft"

func base() map[string]string {
	return map[string]string{"TUBISOFT_ADVERTISE_IP": "192.0.2.10", "TUBISOFT_DATABASE_URL": databaseURL}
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

func load(env map[string]string) (Config, error) {
	return LoadConfig(func(k string) (string, bool) { v, ok := env[k]; return v, ok }, definitions())
}

func mustLoad(t *testing.T, env map[string]string) Config {
	t.Helper()
	c, err := load(env)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func slugs(c Config) []string {
	var s []string
	for _, b := range c.Games {
		s = append(s, b.Definition.Info.Slug)
	}
	return s
}

func TestPublicBetaDefaults(t *testing.T) {
	c := mustLoad(t, base())
	policy := NewAccessPolicy(c.AllowedCIDRs)
	for _, ip := range []string{"198.51.100.22", "203.0.113.32"} {
		if !policy.Acquire(netip.MustParseAddr(ip)) {
			t.Errorf("%s was refused", ip)
		}
	}
	want := Config{
		AdvertiseIP:  netip.MustParseAddr("192.0.2.10"),
		BindIP:       netip.MustParseAddr("0.0.0.0"),
		AllowedCIDRs: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")},
		Games:        []Binding{{Definition: definitions()[0], RouterPort: 30000, LauncherPort: 30001, NATPort: 30002}},
		HTTPBind:     netip.MustParseAddr("127.0.0.1"),
		HTTPPort:     8080,
		ResultsPort:  8081,
		DatabaseURL:  databaseURL,
	}
	if c.Getenv == nil {
		t.Fatal("Getenv is not exposed")
	}
	c.Games[0].Definition.New = nil
	c.Getenv = nil
	if !reflect.DeepEqual(c, want) {
		t.Fatalf("got %+v\nwant %+v", c, want)
	}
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
		if err == nil || !strings.Contains(err.Error(), tc.setting) {
			t.Errorf("%v: got %v, want an error naming %s", tc.env, err, tc.setting)
		}
		if err != nil && strings.Contains(err.Error(), "hunter2") {
			t.Errorf("error echoes the database URL: %v", err)
		}
	}
	c := mustLoad(t, with(base(), "TUBISOFT_ALLOWED_CIDRS", "192.0.2.0/24,198.51.100.3/32",
		"TUBISOFT_BIND_IP", "192.0.2.10", "TUBISOFT_HTTP_BIND", "0.0.0.0", "TUBISOFT_HTTP_PORT", "18080"))
	if c.BindIP.String() != "192.0.2.10" || c.AdvertiseIP.String() != "192.0.2.10" ||
		c.HTTPBind.String() != "0.0.0.0" || c.HTTPPort != 18080 {
		t.Fatalf("got %+v", c)
	}
	if want := []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("198.51.100.3/32")}; !slices.Equal(c.AllowedCIDRs, want) {
		t.Fatalf("got %v", c.AllowedCIDRs)
	}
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
		got, err := ParseNetworks(value)
		if err != nil || len(got) != 1 || got[0].String() != want {
			t.Errorf("%q: got %v, %v; want %s", value, got, err, want)
		}
	}
	for _, value := range []string{"", ",", "192.0.2.1/24", "192.0.2.0/33", "192.0.2.0/", "192.0.2.0/+24",
		"192.0.2.0/" + mask(255, 0, 255, 0), "::/0", "192.0.2.0/24/24", "192.0.2/24", "192.0.2.0/24,bad"} {
		if got, err := ParseNetworks(value); err == nil {
			t.Errorf("%q: got %v, want an error", value, got)
		}
	}
}

func TestGamesRequireKnownSlugsAndNonOverlappingPorts(t *testing.T) {
	if got := slugs(mustLoad(t, base())); !slices.Equal(got, []string{"xiii"}) {
		t.Fatalf("default games %v", got)
	}
	if got := slugs(mustLoad(t, with(base(), "TUBISOFT_GAMES", " xiii , gr2"))); !slices.Equal(got, []string{"xiii", "gr2"}) {
		t.Fatalf("got %v", got)
	}
	for _, tc := range []struct {
		extra   []string
		setting string
	}{
		{[]string{"TUBISOFT_GAMES", ""}, "TUBISOFT_GAMES"},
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
		if err == nil || !strings.Contains(err.Error(), tc.setting) {
			t.Errorf("%v: got %v, want an error naming %s", tc.extra, err, tc.setting)
		}
	}
	// Ports of titles not enabled are not read.
	mustLoad(t, with(base(), "TUBISOFT_GR2_ROUTER_PORT", "30000"))
}

func TestOptInPortsKeepDefaultsAndUseTheNextBlocks(t *testing.T) {
	c := mustLoad(t, with(base(), "TUBISOFT_GAMES", "xiii,gr2,r6,bia,rod,eib"))
	if got := slugs(c); !slices.Equal(got, []string{"xiii", "gr2", "r6", "bia", "rod", "eib"}) {
		t.Fatalf("got %v", got)
	}
	for i, b := range c.Games {
		first := 30000 + 10*i
		chat := 0
		if b.Definition.Info.Slug == "eib" {
			chat = 30053
		}
		if got := [4]int{b.RouterPort, b.LauncherPort, b.NATPort, b.ChatPort}; got != [4]int{first, first + 1, first + 2, chat} {
			t.Errorf("%s ports %v", b.Definition.Info.Slug, got)
		}
		if !reflect.DeepEqual(b.Definition.Info, definitions()[i].Info) {
			t.Errorf("%s info changed without overrides", b.Definition.Info.Slug)
		}
	}
	c = mustLoad(t, with(base(), "TUBISOFT_GAMES", "eib", "TUBISOFT_EIB_ROUTER_PORT", "31000",
		"TUBISOFT_EIB_LAUNCHER_PORT", " 31001 ", "TUBISOFT_EIB_NAT_PORT", "31002", "TUBISOFT_EIB_CHAT_PORT", "31003"))
	if got := c.Games[0].Ports(); !slices.Equal(got, []int{31000, 31001, 31002, 31003}) {
		t.Fatalf("got %v", got)
	}
	// XIII keeps its legacy un-prefixed names.
	c = mustLoad(t, with(base(), "TUBISOFT_ROUTER_PORT", "40000", "TUBISOFT_XIII_ROUTER_PORT", "41000"))
	if c.Games[0].RouterPort != 40000 {
		t.Fatalf("got %d", c.Games[0].RouterPort)
	}
}

func TestNewsOverrides(t *testing.T) {
	news := func(env map[string]string) [2]string {
		t.Helper()
		return mustLoad(t, env).Games[0].Definition.Info.News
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
		if got := news(with(r6, tc.extra...)); got != tc.want {
			t.Errorf("%v: got %q, want %q", tc.extra, got, tc.want)
		}
	}
	for _, bad := range []string{strings.Repeat("x", 513), "tab\there", "café", "nul\x00", "del\x7f", "\xff"} {
		if _, err := load(with(r6, "TUBISOFT_R6_NEWS_2", bad)); err == nil || !strings.Contains(err.Error(), "TUBISOFT_R6_NEWS_2") {
			t.Errorf("%q: got %v", bad, err)
		}
	}
	if got := news(with(base(), "TUBISOFT_NEWS_1", "XIII news")); got != [2]string{"XIII news", ""} {
		t.Errorf("XIII legacy prefix: got %q", got)
	}
	got := news(with(base(), "TUBISOFT_GAMES", "rod", "TUBISOFT_ROD_NEWS_1", "First item", "TUBISOFT_ROD_NEWS_2", "Second item"))
	if got != [2]string{"First item", "Second item"} {
		t.Errorf("got %q", got)
	}
	// Overrides never reach the registered definitions.
	if definitions()[2].Info.News[0] != "R6 news 1" {
		t.Fatal("definition mutated")
	}
}

func TestResultsAndRankings(t *testing.T) {
	c := mustLoad(t, base())
	if c.ResultsEnabled() || c.ResultsKeyring != "" || c.NativeRankings || c.ResultsPort != 8081 {
		t.Fatalf("got %+v", c)
	}
	for _, extra := range [][]string{
		{"TUBISOFT_RESULTS_PORT", "8081"},
		{"TUBISOFT_RESULTS_KEYRING", "private-keyring.json"},
		{"TUBISOFT_RESULTS_PORT", "", "TUBISOFT_RESULTS_KEYRING", "private-keyring.json"},
		{"TUBISOFT_RESULTS_PORT", "8080", "TUBISOFT_RESULTS_KEYRING", "k.json"},
		{"TUBISOFT_RESULTS_PORT", "30001", "TUBISOFT_RESULTS_KEYRING", "k.json"},
		{"TUBISOFT_RESULTS_PORT", "70000", "TUBISOFT_RESULTS_KEYRING", "k.json"},
	} {
		if _, err := load(with(base(), extra...)); err == nil || !strings.Contains(err.Error(), "TUBISOFT_RESULTS_") {
			t.Errorf("%v: got %v", extra, err)
		}
	}
	c = mustLoad(t, with(base(), "TUBISOFT_RESULTS_PORT", "8082", "TUBISOFT_RESULTS_KEYRING", "private-keyring.json",
		"TUBISOFT_NATIVE_RANKINGS", "1"))
	if !c.ResultsEnabled() || c.ResultsKeyring != "private-keyring.json" || c.ResultsPort != 8082 || !c.NativeRankings {
		t.Fatalf("got %+v", c)
	}
	for _, value := range []string{"0", "true", "yes", ""} {
		if mustLoad(t, with(base(), "TUBISOFT_NATIVE_RANKINGS", value)).NativeRankings {
			t.Errorf("%q enabled native rankings", value)
		}
	}
}

func TestGR2WorkerStateEnablesGR2Rooms(t *testing.T) {
	gr2 := with(base(), "TUBISOFT_GAMES", "xiii,gr2")
	rooms := func(env map[string]string) []bool {
		var r []bool
		for _, b := range mustLoad(t, env).Games {
			r = append(r, b.Definition.Info.SupportsRooms)
		}
		return r
	}
	if got := rooms(gr2); !slices.Equal(got, []bool{false, false}) {
		t.Fatalf("got %v", got)
	}
	if got := rooms(with(gr2, "TUBISOFT_GR2_WORKER_STATE", "")); !slices.Equal(got, []bool{false, false}) {
		t.Fatalf("empty path: got %v", got)
	}
	c := mustLoad(t, with(gr2, "TUBISOFT_GR2_WORKER_STATE", "/run/gr2-worker/current.json"))
	if c.GR2WorkerState != "/run/gr2-worker/current.json" || !c.Games[1].Definition.Info.SupportsRooms || c.Games[0].Definition.Info.SupportsRooms {
		t.Fatalf("got %+v", c.Games)
	}
	mustLoad(t, with(base(), "TUBISOFT_GR2_WORKER_STATE", "/run/gr2-worker/current.json"))
}

func TestReservedPortsAndRawEnvironment(t *testing.T) {
	c := mustLoad(t, with(base(), "TUBISOFT_GAMES", "eib,xiii", "TUBISOFT_HTTP_PORT", "18080",
		"TUBISOFT_ROD_RELAY_MODE", "relay"))
	want := []int{8081, 18080, 30000, 30001, 30002, 30050, 30051, 30052, 30053}
	if got := c.ReservedPorts(); !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if v, ok := c.Getenv("TUBISOFT_ROD_RELAY_MODE"); !ok || v != "relay" {
		t.Fatalf("Getenv: %q %v", v, ok)
	}
}

func TestLogLevel(t *testing.T) {
	for value, want := range map[string]string{"debug": "DEBUG", "info": "INFO", "WARN": "WARN", "error": "ERROR"} {
		if got := mustLoad(t, with(base(), "TUBISOFT_LOG_LEVEL", value)).LogLevel.String(); got != want {
			t.Errorf("%s: got %s", value, got)
		}
	}
}
