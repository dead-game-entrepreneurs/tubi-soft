package server_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubi-soft/internal/app"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/games/gr2"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/games/xiii"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/server"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/service/stats"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/storage"
	"github.com/dead-game-entrepreneurs/tubi-soft/tests/support/servicetest"
	"github.com/dead-game-entrepreneurs/tubi-soft/tests/support/statstest"
)

// getStats fetches /api/v1/stats from the bootstrap listener and checks its headers and schema.
func getStats(t *testing.T, port int) (stats.Document, []byte) {
	t.Helper()
	resp, err := (&http.Client{Timeout: 2 * time.Second}).Get("http://127.0.0.1:" + strconv.Itoa(port) + "/api/v1/stats")
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, "%s", body)
	require.Equal(t, "application/json", resp.Header.Get("Content-Type"))
	require.Equal(t, "no-store", resp.Header.Get("Cache-Control"))
	return statstest.Validate(t, body), body
}

// The server serves the stats document on the bootstrap listener: every enabled title in
// registration order, an idle one included, with counts and no account names.
func TestStatsListEveryEnabledTitleEvenWithNobodyOnline(t *testing.T) {
	ports := freePorts(t, 7)
	env := map[string]string{
		"TUBISOFT_ADVERTISE_IP": "127.0.0.1", "TUBISOFT_BIND_IP": "127.0.0.1",
		// Listed out of registration order on purpose.
		"TUBISOFT_GAMES": "gr2,xiii", "TUBISOFT_HTTP_PORT": strconv.Itoa(ports[6]),
		"TUBISOFT_XIII_RELAY_MODE": "direct", "TUBISOFT_DATABASE_URL": "postgres://unused.invalid/tubisoft",
	}
	for i, role := range []string{"ROUTER", "LAUNCHER", "NAT"} {
		env["TUBISOFT_"+role+"_PORT"] = strconv.Itoa(ports[i])
		env["TUBISOFT_GR2_"+role+"_PORT"] = strconv.Itoa(ports[3+i])
	}
	titles, infos := server.Titles(xiii.Definition(), gr2.Definition())
	cfg, err := app.LoadConfig(func(name string) (string, bool) { v, ok := env[name]; return v, ok }, infos)
	require.NoError(t, err)
	store := storage.NewMemory()
	_, err = store.CreateAccount(context.Background(), "StatsFixture", "fixture-only")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	ready, done := make(chan struct{}), make(chan error, 1)
	go func() {
		done <- server.Run(ctx, server.Options{Config: cfg, Titles: titles, Store: store, Key: servicetest.Key(t),
			Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Ready: func() { close(ready) }})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				assert.NoError(t, err, "Run")
			}
		case <-time.After(5 * time.Second):
			assert.Fail(t, "Run did not stop")
		}
	})
	select {
	case <-ready:
	case err := <-done:
		require.FailNow(t, "Run returned before listeners were ready", "%v", err)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "listeners not ready")
	}

	doc, _ := getStats(t, ports[6])
	require.Equal(t, "tubisoft", doc.Service)
	require.Len(t, doc.Games, 2)
	for i, slug := range []string{"xiii", "gr2"} {
		game := doc.Games[i]
		require.Equal(t, slug, game.Slug)
		require.Equal(t, "PS2", game.Platform)
		require.Zero(t, game.PlayersOnline, slug)
		require.Empty(t, game.Lobbies, slug)
	}

	conn, err := net.DialTimeout("tcp4", "127.0.0.1:"+strconv.Itoa(ports[3]), 2*time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	c := &servicetest.Client{T: t, Conn: conn, Key: []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15},
		Sender: 1, Receiver: 2}
	c.Handshake()
	c.SendEncrypted(0x66, gs.S("StatsFixture"), gs.S("fixture-only"), gs.S(gr2.Info.SDKVersion), gs.B([]byte{0}))
	c.Expect(0x26, gs.B([]byte{0x66}))

	doc, body := getStats(t, ports[6])
	require.Zero(t, doc.Games[0].PlayersOnline, "xiii")
	require.Equal(t, 1, doc.Games[1].PlayersOnline, "gr2")
	require.Zero(t, doc.Games[1].PlayersInLobbies, "gr2")
	statstest.RequireAbsent(t, body, "StatsFixture", "127.0.0.1")
}
