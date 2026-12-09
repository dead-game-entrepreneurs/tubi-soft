package server_test

// Each enabled title's connectivity mode at startup: the relay is started on
// the title's pool by default, direct is an override with a warning, and
// modes a title cannot serve refuse to start.

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/app"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/rod"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/xiii"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/server"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/relay"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/title"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/servicetest"
)

type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// udpPair finds two consecutive free loopback UDP ports.
func udpPair(t *testing.T) int {
	t.Helper()
	for range 50 {
		first, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		require.NoError(t, err)
		p := first.LocalAddr().(*net.UDPAddr).Port
		first.Close()
		if p < 1024 || p >= 65535 {
			continue
		}
		second, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: p + 1})
		if err != nil {
			continue
		}
		second.Close()
		return p
	}
	require.FailNow(t, "no consecutive free UDP ports")
	return 0
}

// relayPorts lists the relay pool extra configures, which the caller's probes
// have already released, so control ports must avoid it.
func relayPorts(t *testing.T, extra map[string]string) []int {
	t.Helper()
	var first, last int
	for k, v := range extra {
		n, err := strconv.Atoi(v)
		switch {
		case strings.HasSuffix(k, "_RELAY_FIRST_PORT"):
			require.NoError(t, err, k)
			first = n
		case strings.HasSuffix(k, "_RELAY_LAST_PORT"):
			require.NoError(t, err, k)
			last = n
		}
	}
	var ports []int
	for p := first; first > 0 && p <= last; p++ {
		ports = append(ports, p)
	}
	return ports
}

// placeholderXIII is XIII declaring the placeholder relay.Unsupported codec,
// as a title whose relay codec is not written yet does.
func placeholderXIII() title.Definition {
	def := xiii.Definition()
	build := def.Build
	def.Build = func(env title.Env) (title.Services, error) {
		svcs, err := build(env)
		svcs.Connectivity = title.Connectivity{Relay: relay.Unsupported(env.Info.Slug)}
		return svcs, err
	}
	return def
}

// startTitle runs one title with extra settings until the test ends. It
// returns the logs and Run's error when Run fails before it is ready. defs
// replace the registered XIII and 187 definitions.
func startTitle(t *testing.T, slug string, extra map[string]string, defs ...title.Definition) (*logBuffer, error) {
	t.Helper()
	ports := freePorts(t, 4, relayPorts(t, extra)...)
	prefix := "TUBISOFT_ROD_"
	if slug == "xiii" {
		prefix = "TUBISOFT_"
	}
	env := map[string]string{
		"TUBISOFT_ADVERTISE_IP": "127.0.0.1", "TUBISOFT_BIND_IP": "127.0.0.1", "TUBISOFT_GAMES": slug,
		"TUBISOFT_HTTP_PORT": strconv.Itoa(ports[3]), "TUBISOFT_DATABASE_URL": "postgres://unused.invalid/tubisoft",
		prefix + "ROUTER_PORT": strconv.Itoa(ports[0]), prefix + "LAUNCHER_PORT": strconv.Itoa(ports[1]),
		prefix + "NAT_PORT": strconv.Itoa(ports[2]),
	}
	for k, v := range extra {
		env[k] = v
	}
	if len(defs) == 0 {
		defs = []title.Definition{xiii.Definition(), rod.Definition()}
	}
	titles, infos := server.Titles(defs...)
	cfg, err := app.LoadConfig(func(name string) (string, bool) { v, ok := env[name]; return v, ok }, infos)
	require.NoError(t, err)
	logs := &logBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- server.Run(ctx, server.Options{Config: cfg, Titles: titles, Store: storage.NewMemory(),
			Key: servicetest.Key(t), Log: slog.New(slog.NewTextHandler(logs, nil)), Ready: func() { close(ready) }})
	}()
	select {
	case <-ready:
	case err := <-done:
		cancel()
		return logs, err
	case <-time.After(5 * time.Second):
		cancel()
		require.FailNow(t, "listeners not ready")
	}
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			require.True(t, err == nil || errors.Is(err, context.Canceled), "Run: %v", err)
		case <-time.After(5 * time.Second):
			require.Fail(t, "Run did not stop")
		}
	})
	return logs, nil
}

func TestPeerHostedTitleStartsItsRelayByDefault(t *testing.T) {
	first := udpPair(t)
	logs, err := startTitle(t, "rod", map[string]string{
		"TUBISOFT_RELAY_ADVERTISE_IP":   "192.0.2.1",
		"TUBISOFT_ROD_RELAY_FIRST_PORT": strconv.Itoa(first), "TUBISOFT_ROD_RELAY_LAST_PORT": strconv.Itoa(first + 1),
	})
	require.NoError(t, err)
	pool := strconv.Itoa(first) + "-" + strconv.Itoa(first+1)
	require.Contains(t, logs.String(), "msg=connectivity game=rod mode=relay relay_address=192.0.2.1 relay_bind=127.0.0.1 relay_ports="+pool)
	// The pool is bound.
	_, err = net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: first})
	require.Error(t, err, "relay pool not bound")
}

func TestXIIIDefaultsToForcedRelayAndCanBeAdaptive(t *testing.T) {
	for requested, want := range map[string]string{"": "relay", "adaptive": "adaptive"} {
		first := udpPair(t)
		logs, err := startTitle(t, "xiii", map[string]string{
			"TUBISOFT_RELAY_ADVERTISE_IP": "192.0.2.1", "TUBISOFT_XIII_RELAY_MODE": requested,
			"TUBISOFT_XIII_RELAY_FIRST_PORT": strconv.Itoa(first), "TUBISOFT_XIII_RELAY_LAST_PORT": strconv.Itoa(first + 1),
		})
		require.NoError(t, err, requested)
		pool := strconv.Itoa(first) + "-" + strconv.Itoa(first+1)
		require.Contains(t, logs.String(), "msg=connectivity game=xiii mode="+want+
			" relay_address=192.0.2.1 relay_bind=127.0.0.1 relay_ports="+pool, requested)
	}
}

func TestDirectModeWarnsAndBindsNoPool(t *testing.T) {
	first := udpPair(t)
	logs, err := startTitle(t, "rod", map[string]string{"TUBISOFT_ROD_RELAY_MODE": "direct",
		"TUBISOFT_ROD_RELAY_FIRST_PORT": strconv.Itoa(first), "TUBISOFT_ROD_RELAY_LAST_PORT": strconv.Itoa(first + 1)})
	require.NoError(t, err)
	require.Contains(t, logs.String(), `level=WARN msg="relay disabled; players behind NAT may be unable to host" game=rod mode=direct`)
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: first})
	require.NoError(t, err, "direct mode bound the pool")
	conn.Close()
}

func TestPlaceholderCodecTitleNeedsAnExplicitDirectMode(t *testing.T) {
	_, err := startTitle(t, "xiii", nil, placeholderXIII())
	require.ErrorContains(t, err, "TUBISOFT_XIII_RELAY_MODE: relay codec not implemented for xiii")
	logs, err := startTitle(t, "xiii", map[string]string{"TUBISOFT_XIII_RELAY_MODE": "direct"}, placeholderXIII())
	require.NoError(t, err)
	require.Contains(t, logs.String(), `msg="relay disabled; players behind NAT may be unable to host" game=xiii mode=direct relay_ports=32000-32099 reason="relay codec not implemented for xiii"`)
}

func TestUnservableModesRefuseToStart(t *testing.T) {
	// (An unknown mode is a configuration error, tests/app; adaptive without
	// a declared signal is refused by title.Connectivity.Mode, tests/title.)
	_, err := startTitle(t, "xiii", map[string]string{"TUBISOFT_XIII_RELAY_MODE": "relay"}, placeholderXIII())
	require.ErrorContains(t, err, "relay codec not implemented for xiii")
	// A loopback relay address cannot reach players.
	_, err = startTitle(t, "rod", nil)
	require.ErrorContains(t, err, "TUBISOFT_RELAY_ADVERTISE_IP")
}
