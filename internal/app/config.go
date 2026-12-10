// Package app holds the service's process-wide pieces: configuration from
// TUBISOFT_* environment variables, connection access limits and JSON logging.
package app

import (
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/dead-game-entrepreneurs/tubi-soft/internal/game"
)

// Binding is an enabled title and its listener ports (GameBinding in the
// Python service's games/registry.py).
type Binding struct {
	// Info is the title's identity after configuration overrides (news).
	Info                              game.Info
	RouterPort, LauncherPort, NATPort int
	// ChatPort is 0 for titles without a chat server.
	ChatPort int
	// RelayMode is TUBISOFT_<SLUG>_RELAY_MODE: adaptive, relay, direct or
	// "" when unset (the title's default; see title.Connectivity.Mode).
	RelayMode string
	// RelayFirst and RelayLast are the title's relay pool,
	// TUBISOFT_<SLUG>_RELAY_FIRST_PORT and _LAST_PORT (defaults from
	// game.Info.RelayPool); zero for a title without one.
	RelayFirst, RelayLast int
	// Registered is the title's position in registration order (the stats document's order).
	Registered int
}

// RelayPorts lists the binding's relay pool ports (none without a pool).
func (b Binding) RelayPorts() []int {
	var ports []int
	for port := b.RelayFirst; b.RelayFirst != 0 && port <= b.RelayLast; port++ {
		ports = append(ports, port)
	}
	return ports
}

// Ports returns the binding's listener ports, including the chat port when
// the title has one.
func (b Binding) Ports() []int {
	ports := []int{b.RouterPort, b.LauncherPort, b.NATPort}
	if b.ChatPort != 0 {
		ports = append(ports, b.ChatPort)
	}
	return ports
}

// Config is the validated service configuration.
type Config struct {
	AdvertiseIP netip.Addr
	// BindIP is the game listeners' address (TUBISOFT_BIND_IP).
	BindIP netip.Addr
	// RelayAdvertiseIP is the address relayed players are told to use
	// (TUBISOFT_RELAY_ADVERTISE_IP, default AdvertiseIP); RelayBindIP the
	// relay sockets' address (TUBISOFT_RELAY_BIND_IP, default BindIP).
	RelayAdvertiseIP, RelayBindIP netip.Addr
	// AllowedCIDRs limit GS connections and NAT probes.
	AllowedCIDRs []netip.Prefix
	// Games are the enabled titles in TUBISOFT_GAMES order.
	Games []Binding
	// HTTPBind and HTTPPort are the bootstrap listener's address.
	HTTPBind netip.Addr
	HTTPPort int
	// ResultsKeyring is the private worker keyring; "" leaves the results API
	// disabled. ResultsPort keeps its default either way.
	ResultsKeyring string
	ResultsPort    int
	NativeRankings bool
	// GR2WorkerState is the worker directory file; "" for none.
	GR2WorkerState string
	DatabaseURL    string
	LogLevel       slog.Level
	// Getenv is the lookup the configuration was read from, for settings
	// titles read themselves (for example TUBISOFT_GR2_WORKER_STATE).
	Getenv func(string) (string, bool)
}

// ResultsEnabled reports whether the results API is configured.
func (c *Config) ResultsEnabled() bool { return c.ResultsKeyring != "" }

// ReservedPorts lists every configured service port, sorted: each game's
// router, launcher, NAT and chat ports and relay pool, the HTTP port and the
// results port (which is reserved even while the results API is disabled,
// as in the Python service).
func (c *Config) ReservedPorts() []int {
	ports := []int{c.HTTPPort, c.ResultsPort}
	for _, b := range c.Games {
		ports = append(ports, b.Ports()...)
		ports = append(ports, b.RelayPorts()...)
	}
	slices.Sort(ports)
	return slices.Compact(ports)
}

// LoadConfig reads and validates the configuration. titles are the registered
// titles; TUBISOFT_GAMES selects among them by slug. A nil getenv reads the
// process environment.
func LoadConfig(getenv func(string) (string, bool), titles []game.Info) (Config, error) {
	if getenv == nil {
		getenv = os.LookupEnv
	}
	lookup := lookupIn(getenv)
	// truthy is env.get(name) or default: empty counts as unset.
	truthy := func(name string) string {
		v, _ := getenv(name)
		return v
	}
	c := Config{Getenv: getenv}

	advertise, ok := getenv("TUBISOFT_ADVERTISE_IP")
	if !ok {
		return c, errors.New("TUBISOFT_ADVERTISE_IP is required")
	}
	var err error
	if c.AdvertiseIP, err = parseIPv4("TUBISOFT_ADVERTISE_IP", advertise); err != nil {
		return c, err
	}
	if c.AdvertiseIP.IsUnspecified() {
		return c, errors.New("TUBISOFT_ADVERTISE_IP cannot be a wildcard address")
	}
	if c.AllowedCIDRs, err = ParseNetworks(lookup("TUBISOFT_ALLOWED_CIDRS", "0.0.0.0/0")); err != nil {
		return c, fmt.Errorf("TUBISOFT_ALLOWED_CIDRS: %w", err)
	}
	if c.BindIP, err = parseIPv4("TUBISOFT_BIND_IP", lookup("TUBISOFT_BIND_IP", "0.0.0.0")); err != nil {
		return c, err
	}
	if c.RelayBindIP, err = parseIPv4("TUBISOFT_RELAY_BIND_IP", lookup("TUBISOFT_RELAY_BIND_IP", c.BindIP.String())); err != nil {
		return c, err
	}
	if c.RelayAdvertiseIP, err = parseIPv4("TUBISOFT_RELAY_ADVERTISE_IP",
		lookup("TUBISOFT_RELAY_ADVERTISE_IP", c.AdvertiseIP.String())); err != nil {
		return c, err
	}
	if c.HTTPBind, c.HTTPPort, err = HTTPEndpoint(getenv); err != nil {
		return c, err
	}
	if c.ResultsPort, err = parsePort(lookup, "TUBISOFT_RESULTS_PORT", 8081); err != nil {
		return c, err
	}
	c.ResultsKeyring = truthy("TUBISOFT_RESULTS_KEYRING")
	if (c.ResultsKeyring != "") != (truthy("TUBISOFT_RESULTS_PORT") != "") {
		return c, errors.New("TUBISOFT_RESULTS_PORT and TUBISOFT_RESULTS_KEYRING must be configured together")
	}
	if c.ResultsEnabled() && c.ResultsPort == c.HTTPPort {
		return c, fmt.Errorf("TUBISOFT_RESULTS_PORT %d is also TUBISOFT_HTTP_PORT", c.ResultsPort)
	}
	c.NativeRankings = lookup("TUBISOFT_NATIVE_RANKINGS", "0") == "1"
	c.GR2WorkerState = truthy("TUBISOFT_GR2_WORKER_STATE")
	if c.Games, err = bindings(lookup, truthy, titles, c.HTTPPort); err != nil {
		return c, err
	}
	if c.ResultsEnabled() {
		for _, b := range c.Games {
			if slices.Contains(b.Ports(), c.ResultsPort) {
				return c, fmt.Errorf("TUBISOFT_RESULTS_PORT %d is also a %s game port", c.ResultsPort, b.Info.Slug)
			}
		}
	}
	if err := c.checkRelayPools(); err != nil {
		return c, err
	}
	if c.DatabaseURL = truthy("TUBISOFT_DATABASE_URL"); c.DatabaseURL == "" {
		return c, errors.New("TUBISOFT_DATABASE_URL is required")
	}
	switch level := lookup("TUBISOFT_LOG_LEVEL", "info"); strings.ToLower(level) {
	case "debug":
		c.LogLevel = slog.LevelDebug
	case "info":
		c.LogLevel = slog.LevelInfo
	case "warn":
		c.LogLevel = slog.LevelWarn
	case "error":
		c.LogLevel = slog.LevelError
	default:
		return c, fmt.Errorf("TUBISOFT_LOG_LEVEL must be debug, info, warn or error, not %q", level)
	}
	return c, nil
}

// HTTPEndpoint reads the bootstrap listener's TUBISOFT_HTTP_BIND and
// TUBISOFT_HTTP_PORT as LoadConfig does, without the rest of the configuration.
func HTTPEndpoint(getenv func(string) (string, bool)) (netip.Addr, int, error) {
	lookup := lookupIn(getenv)
	bind, err := parseIPv4("TUBISOFT_HTTP_BIND", lookup("TUBISOFT_HTTP_BIND", "127.0.0.1"))
	if err != nil {
		return netip.Addr{}, 0, err
	}
	port, err := parsePort(lookup, "TUBISOFT_HTTP_PORT", 8080)
	if err != nil {
		return netip.Addr{}, 0, err
	}
	return bind, port, nil
}

// lookupIn is env.get(name, default): a set but empty value is used as is.
func lookupIn(getenv func(string) (string, bool)) func(name, def string) string {
	return func(name, def string) string {
		if v, ok := getenv(name); ok {
			return v
		}
		return def
	}
}

// bindings ports games/registry.py: legacy un-prefixed port variables for
// XIII, TUBISOFT_<SLUG>_* for every other title. Relay settings are
// TUBISOFT_<SLUG>_RELAY_* for every title, XIII included.
func bindings(lookup func(name, def string) string, truthy func(string) string, titles []game.Info, httpPort int) ([]Binding, error) {
	known := make(map[string]game.Info, len(titles))
	for _, info := range titles {
		known[info.Slug] = info
	}
	// Unset or empty enables every registered title.
	selected := truthy("TUBISOFT_GAMES")
	if selected == "" {
		all := make([]string, len(titles))
		for i, info := range titles {
			all[i] = info.Slug
		}
		selected = strings.Join(all, ",")
	}
	var slugs []string
	for _, s := range strings.Split(selected, ",") {
		s = strings.TrimSpace(s)
		if _, ok := known[s]; !ok {
			return nil, fmt.Errorf("TUBISOFT_GAMES: unknown game slug %q", s)
		}
		if slices.Contains(slugs, s) {
			return nil, fmt.Errorf("TUBISOFT_GAMES: %q is listed twice", s)
		}
		slugs = append(slugs, s)
	}
	used := map[int]string{}
	var result []Binding
	for _, slug := range slugs {
		info := known[slug]
		prefix := "TUBISOFT_"
		if slug != "xiii" {
			prefix += strings.ToUpper(slug) + "_"
		}
		// Reject even cross-protocol overlap to keep configuration unambiguous.
		claim := func(role string, def int) (int, error) {
			name := prefix + role + "_PORT"
			port, err := parsePort(lookup, name, def)
			if err != nil {
				return 0, err
			}
			if port == httpPort {
				return 0, fmt.Errorf("%s %d is also TUBISOFT_HTTP_PORT", name, port)
			}
			if other, ok := used[port]; ok {
				return 0, fmt.Errorf("%s %d is also %s", name, port, other)
			}
			used[port] = name
			return port, nil
		}
		b := Binding{Info: info, Registered: slices.IndexFunc(titles, func(t game.Info) bool { return t.Slug == slug })}
		var err error
		if b.RouterPort, err = claim("ROUTER", info.DefaultPorts[0]); err != nil {
			return nil, err
		}
		if b.LauncherPort, err = claim("LAUNCHER", info.DefaultPorts[1]); err != nil {
			return nil, err
		}
		if b.NATPort, err = claim("NAT", info.DefaultPorts[2]); err != nil {
			return nil, err
		}
		if info.ChatPort != 0 {
			if b.ChatPort, err = claim("CHAT", info.ChatPort); err != nil {
				return nil, err
			}
		}
		relayPrefix := "TUBISOFT_" + strings.ToUpper(slug) + "_RELAY_"
		if mode := truthy(relayPrefix + "MODE"); mode != "" {
			if mode != "adaptive" && mode != "relay" && mode != "direct" {
				return nil, fmt.Errorf("%sMODE must be adaptive, relay or direct, not %q", relayPrefix, mode)
			}
			b.RelayMode = mode
		}
		if info.RelayPool != [2]int{} {
			if b.RelayFirst, err = parsePort(lookup, relayPrefix+"FIRST_PORT", info.RelayPool[0]); err != nil {
				return nil, err
			}
			if b.RelayLast, err = parsePort(lookup, relayPrefix+"LAST_PORT", info.RelayPool[1]); err != nil {
				return nil, err
			}
			if b.RelayFirst < 1024 || b.RelayFirst >= b.RelayLast || b.RelayLast-b.RelayFirst+1 > maxRelayPorts {
				return nil, fmt.Errorf("%sFIRST_PORT and %sLAST_PORT must name 2 to %d unprivileged ports, not %d-%d",
					relayPrefix, relayPrefix, maxRelayPorts, b.RelayFirst, b.RelayLast)
			}
		}
		// An unset or empty item keeps the title's text; a single space blanks it.
		for i := range b.Info.News {
			name := prefix + "NEWS_" + strconv.Itoa(i+1)
			item := truthy(name)
			if item == "" {
				continue
			}
			// Notice readers copy each item into a 0x201-byte buffer; keep to
			// printable ASCII for the console font.
			if len(item) > 512 || strings.ContainsFunc(item, func(r rune) bool { return r < ' ' || r > '~' }) {
				return nil, fmt.Errorf("%s must be printable ASCII of at most 512 characters", name)
			}
			b.Info.News[i] = item
		}
		result = append(result, b)
	}
	return result, nil
}

// maxRelayPorts is relay.MaxPorts.
const maxRelayPorts = 128

// checkRelayPools rejects a relay pool that overlaps another pool, a game
// port, the HTTP port or the results port.
func (c *Config) checkRelayPools() error {
	owner := map[int]string{c.HTTPPort: "TUBISOFT_HTTP_PORT", c.ResultsPort: "TUBISOFT_RESULTS_PORT"}
	for _, b := range c.Games {
		for _, port := range b.Ports() {
			owner[port] = b.Info.Slug + " game port"
		}
	}
	for _, b := range c.Games {
		name := "TUBISOFT_" + strings.ToUpper(b.Info.Slug) + "_RELAY_FIRST_PORT"
		for _, port := range b.RelayPorts() {
			if other, ok := owner[port]; ok {
				return fmt.Errorf("%s: relay pool %d-%d overlaps %s (%d)", name, b.RelayFirst, b.RelayLast, other, port)
			}
		}
		for _, port := range b.RelayPorts() {
			owner[port] = b.Info.Slug + " relay pool"
		}
	}
	return nil
}

func parseIPv4(name, value string) (netip.Addr, error) {
	addr, err := netip.ParseAddr(value)
	if err != nil || !addr.Is4() {
		return netip.Addr{}, fmt.Errorf("%s must be an IPv4 address, not %q", name, value)
	}
	return addr, nil
}

func parsePort(lookup func(name, def string) string, name string, def int) (int, error) {
	value := lookup(name, strconv.Itoa(def))
	port, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("%s must be a port number from 1 to 65535, not %q", name, value)
	}
	return port, nil
}

// ParseNetworks parses comma-separated IPv4 networks as Python's
// ipaddress.IPv4Network does in strict mode: an address alone is a /32, the
// mask may be a prefix length, netmask or hostmask, and host bits must be
// clear. Empty items are skipped; at least one network is required.
func ParseNetworks(value string) ([]netip.Prefix, error) {
	var result []netip.Prefix
	for _, item := range strings.Split(value, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		prefix, err := parseNetwork(item)
		if err != nil {
			return nil, err
		}
		result = append(result, prefix)
	}
	if len(result) == 0 {
		return nil, errors.New("at least one allowed IPv4 CIDR is required")
	}
	return result, nil
}

func parseNetwork(item string) (netip.Prefix, error) {
	host, mask, hasMask := strings.Cut(item, "/")
	addr, err := netip.ParseAddr(host)
	if err != nil || !addr.Is4() {
		return netip.Prefix{}, fmt.Errorf("%q is not an IPv4 network", item)
	}
	bits := 32
	if hasMask {
		if bits, err = maskBits(mask); err != nil {
			return netip.Prefix{}, fmt.Errorf("%q has an invalid mask", item)
		}
	}
	prefix := netip.PrefixFrom(addr, bits)
	if prefix.Masked().Addr() != addr {
		return netip.Prefix{}, fmt.Errorf("%q has host bits set", item)
	}
	return prefix, nil
}

func maskBits(mask string) (int, error) {
	if mask != "" && strings.Trim(mask, "0123456789") == "" {
		bits, err := strconv.Atoi(mask)
		if err != nil || bits > 32 {
			return 0, errors.New("prefix length out of range")
		}
		return bits, nil
	}
	addr, err := netip.ParseAddr(mask)
	if err != nil || !addr.Is4() {
		return 0, errors.New("invalid mask")
	}
	b := addr.As4()
	n := uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
	for _, m := range []uint32{n, ^n} { // netmask, then hostmask
		ones := 0
		for ones < 32 && m&(1<<(31-ones)) != 0 {
			ones++
		}
		if ones == 32 || m<<ones == 0 {
			return ones, nil
		}
	}
	return 0, errors.New("mask is not contiguous")
}
