package server_test

// Port of MultiGameServiceTests in tests/test_games.py: one process serving
// XIII and GR2 from one account store, with real TCP clients and key
// exchanges, where sign-in handoffs and proxy tickets do not cross titles.

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/app"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/gr2"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/xiii"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/server"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/servicetest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/titletest"
)

// freePorts reserves n loopback ports outside exclude, free for TCP and UDP
// (router and NAT listeners also use UDP), releasing them when it returns.
func freePorts(t *testing.T, n int, exclude ...int) []int {
	t.Helper()
	var ports []int
	var closers []io.Closer
	defer func() {
		for _, c := range closers {
			c.Close()
		}
	}()
	for len(ports) < n {
		for attempt := 0; ; attempt++ {
			ln, err := net.Listen("tcp4", "127.0.0.1:0")
			require.NoError(t, err)
			port := ln.Addr().(*net.TCPAddr).Port
			if slices.Contains(exclude, port) {
				closers = append(closers, ln) // held, so the next probe gets another port
				continue
			}
			udp, err := net.ListenPacket("udp4", "127.0.0.1:"+strconv.Itoa(port))
			if err != nil {
				ln.Close()
				require.Less(t, attempt, 99, "no port free for TCP and UDP: %v", err)
				continue
			}
			closers = append(closers, ln, udp)
			ports = append(ports, port)
			break
		}
	}
	return ports
}

func TestOneStoreAuthenticatesBothGamesButHandoffsDoNotCrossTitles(t *testing.T) {
	ports := freePorts(t, 7)
	env := map[string]string{
		"TUBISOFT_ADVERTISE_IP": "127.0.0.1", "TUBISOFT_BIND_IP": "127.0.0.1",
		"TUBISOFT_GAMES": "xiii,gr2", "TUBISOFT_HTTP_PORT": strconv.Itoa(ports[6]),
		// XIII's relay is covered by connectivity_test.go.
		"TUBISOFT_XIII_RELAY_MODE": "direct",
		// server.Run does not open the database.
		"TUBISOFT_DATABASE_URL": "postgres://unused.invalid/tubisoft",
	}
	for i, role := range []string{"ROUTER", "LAUNCHER", "NAT"} {
		env["TUBISOFT_"+role+"_PORT"] = strconv.Itoa(ports[i])
		env["TUBISOFT_GR2_"+role+"_PORT"] = strconv.Itoa(ports[3+i])
	}
	titles, infos := server.Titles(xiii.Definition(), gr2.Definition())
	cfg, err := app.LoadConfig(func(name string) (string, bool) {
		v, ok := env[name]
		return v, ok
	}, infos)
	require.NoError(t, err)
	store := storage.NewMemory()
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	done := make(chan error, 1)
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
	health, err := (&http.Client{Timeout: 2 * time.Second}).Get("http://127.0.0.1:" + strconv.Itoa(ports[6]) + "/healthz")
	require.NoError(t, err)
	health.Body.Close()
	require.Equal(t, http.StatusOK, health.StatusCode, "healthz")

	dial := func(port int) *servicetest.Client {
		t.Helper()
		conn, err := net.DialTimeout("tcp4", "127.0.0.1:"+strconv.Itoa(port), 2*time.Second)
		require.NoError(t, err)
		t.Cleanup(func() { conn.Close() })
		return &servicetest.Client{T: t, Conn: conn, Key: []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15},
			Sender: 1, Receiver: 2}
	}
	connect := func(port int) *servicetest.Client {
		t.Helper()
		c := dial(port)
		c.Handshake()
		return c
	}
	proxyClient := func(port int) *servicetest.Client {
		t.Helper()
		c := dial(port)
		c.Sender, c.Receiver = 8, 11
		return c
	}
	expectRoute := func(h gs.Header, sender, receiver int) {
		t.Helper()
		require.Equal(t, [2]int{sender, receiver}, [2]int{h.Sender, h.Receiver}, "route sender->receiver")
	}
	xiiiPort, gr2Port := ports[0], ports[3]
	gr2Address := game.Strs("127.0.0.1", strconv.Itoa(gr2Port))
	parent, err := gr2.NewLobbyCodec(gr2.Info, false).ParentLobby(0)
	require.NoError(t, err)

	x := connect(xiiiPort)
	x.SendEncrypted(1, game.Strs("1.0", "SharedFixture", "fixture-only", "", "", "", "")...)
	x.Expect(0x26, gs.B([]byte{1}))
	g := connect(gr2Port)
	g.SendEncrypted(0x66, gs.S("SHAREDFIXTURE"), gs.S("fixture-only"), gs.S(gr2.Info.SDKVersion), gs.B([]byte{0}))
	g.Expect(0x26, gs.B([]byte{0x66}))
	g.SendEmpty(0x5d)
	g.Expect(0x26, gs.B([]byte{0x5d}), gs.L(gs.S("127.0.0.1"), gs.B(binary.LittleEndian.AppendUint32(nil, uint32(gr2Port)))))
	// Same account/IP cannot redeem GR2's handoff at XIII's listener.
	wrong := connect(xiiiPort)
	wrong.Send(0x4d, gs.S("SharedFixture"))
	wrong.ExpectClosed()
	wait := connect(gr2Port)
	wait.Send(0x4d, gs.S("SharedFixture"))
	wait.Expect(0x26, gs.B([]byte{0x4d}))
	wait.SendEmpty(0x3a)
	wait.Expect(0x3a)
	// Discovery works independently from still-unimplemented rooms.
	wait.Send(0xd1, gs.S("21"), gs.L(gs.S(gr2.Info.Product)))
	wait.Expect(0xd1, gs.S("38"), gs.L(gs.S("21")))
	wait.Expect(0xd1, gs.S("53"), gs.L(gs.S("1"), gs.S("256"), gs.L(gs.S("0")), gs.L(gs.L(parent...))))
	// GR2's observed startup continues through friends login and an empty
	// ignore-list request before requesting player info.
	wait.Send(0x4e, gs.B(make([]byte, 4)), gs.B(binary.LittleEndian.AppendUint32(nil, 1)))
	wait.Expect(0x26, gs.B([]byte{0x4e}))
	wait.SendEmpty(0x54)
	expectRoute(wait.Expect(0x26, gs.B([]byte{0x54})), 2, 1)
	wait.Send(0x13, gs.S("SharedFixture"))
	wait.Expect(0x26, gs.B([]byte{0x13}), gs.L(game.Strs("SharedFixture", "SharedFixture", "", "", "", "", "")...))
	wait.Send(0xde, gs.S("en"))
	expectRoute(wait.Expect(0x26, gs.B([]byte{0xde}), gs.L(gs.S(""), gs.S(""))), 2, 1)
	wait.SendEmpty(0x3a)
	wait.Expect(0x3a)
	// GR2 looks up ladderquery, selects a proxy, verifies the account grant,
	// redirects, then redeems a ticket.
	wait.Send(0xcc, gs.S("1"), gs.L(game.Strs("ladderquery", "0", "0")...))
	wait.Expect(0xcc, gs.S("38"), gs.L(gs.S("1"), gs.L(gs.S("ladderquery"), gs.S("0"), gs.S("0"),
		gs.L(gs.L(append([]gs.Value{gs.S("1")}, gr2Address...)...)))))
	wait.Send(0xcc, gs.S("2"), gs.L(gs.S("1")))
	wait.Expect(0xcc, gs.S("38"), gs.L(gs.S("2"), gs.L(gs.S("1"))))

	bad := proxyClient(gr2Port)
	bad.Send(0x66, game.Strs("SharedFixture", "wrong-fixture")...)
	bad.ExpectClosed()
	otherAccount := proxyClient(gr2Port)
	otherAccount.Send(0x66, game.Strs("OtherFixture", gr2.Info.SDKVersion)...)
	otherAccount.ExpectClosed()
	login := proxyClient(gr2Port)
	login.Send(0x66, game.Strs("SharedFixture", gr2.Info.SDKVersion)...)
	login.Expect(0x26, gs.B([]byte{0x66}), gs.L())
	reusedGrant := proxyClient(gr2Port)
	reusedGrant.Send(0x66, game.Strs("SharedFixture", gr2.Info.SDKVersion)...)
	reusedGrant.ExpectClosed()
	login.SendEmpty(0x5d)
	header, fields := login.Receive()
	require.Equal(t, 0x26, header.MessageType, "redirect %s", servicetest.Show(fields))
	require.Len(t, fields, 2, "redirect %s", servicetest.Show(fields))
	titletest.RequireValue(t, gs.B([]byte{0x5d}), fields[0], "redirect")
	require.True(t, fields[1].IsList(), "redirect %s", servicetest.Show(fields))
	require.Len(t, fields[1].Items, 3, "redirect %s", servicetest.Show(fields))
	titletest.RequireValues(t, gr2Address, fields[1].Items[1:], "redirect address")
	ticket := fields[1].Items[0].Text
	require.LessOrEqual(t, len(ticket), 15, "ticket length")
	login.Conn.Close()
	wrongTitle := proxyClient(xiiiPort)
	wrongTitle.Send(0x4d, gs.S(ticket))
	wrongTitle.ExpectClosed()
	ranking := proxyClient(gr2Port)
	ranking.Send(0x4d, gs.S(ticket))
	ranking.Expect(0x26, gs.B([]byte{0x4d}), gs.L())
	replay := proxyClient(gr2Port)
	replay.Send(0x4d, gs.S(ticket))
	replay.ExpectClosed()
	wait.Send(0xcc, gs.L(gs.S("3"), gs.S("1")))
	wait.SendEmpty(0x3a)
	wait.Expect(0x3a)
	// Distinct application and transport IDs; the result must preserve the
	// transport ID used by the native result map.
	for i := range 10 {
		query := gs.L(gs.S("1"), gs.L(gs.S(strconv.Itoa(100+i)), gs.S(gr2.Info.Product), gs.S("0"), gs.S(strconv.Itoa(i%5)),
			gs.L(gs.S("4"), gs.L(gs.S("SharedFixture"))), gs.L(gs.L(), gs.L(), gs.L())))
		ranking.Send(0xcc, gs.S("1281"), gs.S(strconv.Itoa(i+1)), query)
		table := gs.L(gs.S(strconv.Itoa(100+i)), gs.S("0"), gs.L(), gs.L())
		result := gs.L(gs.S("38"), gs.L(gs.S("1"), table))
		expectRoute(ranking.Expect(0xcc, gs.S("1281"), gs.S(strconv.Itoa(i+1)), result), 11, 8)
	}
	ranking.SendEmpty(0x3a)
	ranking.Expect(0x3a)

	wait.Send(0xd1, gs.S("3"), gs.L(gs.S("1")))
	wait.Expect(0xd1, gs.S("38"), gs.L(gs.S("3"), gs.L(append([]gs.Value{gs.S("1")}, gr2Address...)...)))
	lobby := connect(gr2Port)
	lobby.Send(0xd2, game.Strs("SharedFixture", "1", "1.0", "", "0")...)
	lobby.Expect(0x26, gs.S("210"), gs.L(gs.S("1")))
	lobby.Send(0xd1, gs.S("23"), gs.L(game.Strs("1", "", "0")...))
	lobby.Expect(0xd1, gs.S("38"), gs.L(gs.S("23"), gs.L(gs.S("1"), gs.S(""))))
	lobby.Expect(0xd1, gs.S("53"), gs.L(gs.S("1"), gs.S("256"), gs.L(parent...), gs.L()))
	// GR2's parent-join callback immediately publishes its 28-byte player
	// record, then waits for operation 42.
	forward, reversed := make([]byte, 28), make([]byte, 28)
	for i := range forward {
		forward[i], reversed[i] = byte(i), byte(27-i)
	}
	for _, record := range [][]byte{forward, reversed} {
		lobby.Send(0xd1, gs.S("42"), gs.L(gs.B(record)))
		lobby.Expect(0xd1, gs.S("38"), gs.L(gs.S("42")))
	}
	lobby.Send(0xd1, gs.S("9"), gs.L(gs.S("1")))
	lobby.Expect(0xd1, gs.S("53"), gs.L(gs.S("1"), gs.S("256"), gs.L(parent...), gs.L()))
	lobby.SendEmpty(0x3a)
	lobby.Expect(0x3a)
	lobby.Send(0xd1, gs.S("24"), gs.L(game.Strs("1000", "", "0", "0", gr2.Info.Product)...))
	lobby.ExpectClosed()

	names, err := store.SearchAccounts(context.Background(), "fixture", 20)
	require.NoError(t, err)
	require.Equal(t, []string{"SharedFixture"}, names)
	ok, err := store.VerifyAccount(context.Background(), "SharedFixture", "fixture-only")
	require.NoError(t, err)
	require.True(t, ok, "verify")
	// Router authentication does not substitute for the separate lobby-server
	// handoff and login required by operation 23.
	wait.Send(0xd1, gs.S("23"), gs.L(game.Strs("1", "", "0")...))
	wait.ExpectClosed()
}
