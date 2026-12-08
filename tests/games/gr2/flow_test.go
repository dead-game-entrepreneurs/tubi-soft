package gr2_test

// Port of MultiGameServiceTests in tests/test_games.py (formerly
// internal/server's TestOneStoreAuthenticatesBothGamesButHandoffsDoNotCrossTitles):
// XIII and GR2 composed from their definitions on one account store, where
// sign-in handoffs and proxy tickets do not cross titles, and GR2's startup
// continues through discovery, friends, notices, the ladderquery proxy and
// its lobby server. Listener binding stays internal/server's.

import (
	"context"
	"encoding/binary"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/gr2"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/xiii"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/ladder"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/servicetest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/titletest"
)

const clientIP = "192.0.2.20"

func expectRoute(t *testing.T, h gs.Header, sender, receiver int) {
	t.Helper()
	require.Equal(t, sender, h.Sender, "route sender")
	require.Equal(t, receiver, h.Receiver, "route receiver")
}

// proxyClient opens the proxy route (sender 8, receiver 11) without a key
// exchange, as the game does.
func proxyClient(h *titletest.Harness) *servicetest.Client {
	c := h.Connect(clientIP, servicetest.WaitPort)
	c.Sender, c.Receiver = 8, 11
	return c
}

// redeemTicket runs GR2's proxy selection, login, redirect and ticket on a signed-in
// wait connection; other, if set, is a second proxy runtime that must reject the ticket.
func redeemTicket(t *testing.T, h *titletest.Harness, wait *servicetest.Client, account string, other *titletest.Harness) *servicetest.Client {
	t.Helper()
	address := strs(servicetest.WaitHost, strconv.Itoa(servicetest.WaitPort))
	wait.Send(0xcc, gs.S("1"), gs.L(strs("ladderquery", "0", "0")...))
	wait.Expect(0xcc, gs.S("38"), gs.L(gs.S("1"), gs.L(gs.S("ladderquery"), gs.S("0"), gs.S("0"),
		gs.L(gs.L(append([]gs.Value{gs.S("1")}, address...)...)))))
	wait.Send(0xcc, gs.S("2"), gs.L(gs.S("1")))
	wait.Expect(0xcc, gs.S("38"), gs.L(gs.S("2"), gs.L(gs.S("1"))))

	bad := proxyClient(h)
	bad.Send(0x66, strs(account, "wrong-fixture")...)
	bad.ExpectClosed()
	otherAccount := proxyClient(h)
	otherAccount.Send(0x66, strs("OtherFixture", gr2.Info.SDKVersion)...)
	otherAccount.ExpectClosed()
	login := proxyClient(h)
	login.Send(0x66, strs(account, gr2.Info.SDKVersion)...)
	login.Expect(0x26, gs.B([]byte{0x66}), gs.L())
	reusedGrant := proxyClient(h)
	reusedGrant.Send(0x66, strs(account, gr2.Info.SDKVersion)...)
	reusedGrant.ExpectClosed()
	login.SendEmpty(0x5d)
	header, fields := login.Receive()
	require.Equal(t, 0x26, header.MessageType, "redirect message type")
	require.Len(t, fields, 2, "redirect %s", servicetest.Show(fields))
	titletest.RequireValue(t, gs.B([]byte{0x5d}), fields[0], "redirect")
	require.True(t, fields[1].IsList(), "redirect %s", servicetest.Show(fields))
	require.Len(t, fields[1].Items, 3, "redirect %s", servicetest.Show(fields))
	titletest.RequireValues(t, address, fields[1].Items[1:], "redirect address")
	ticket := fields[1].Items[0].Text
	require.LessOrEqual(t, len(ticket), 15, "ticket length")
	login.Close()
	if other != nil {
		wrongTitle := proxyClient(other)
		wrongTitle.Send(0x4d, gs.S(ticket))
		wrongTitle.ExpectClosed()
	}
	ranking := proxyClient(h)
	ranking.Send(0x4d, gs.S(ticket))
	ranking.Expect(0x26, gs.B([]byte{0x4d}), gs.L())
	replay := proxyClient(h)
	replay.Send(0x4d, gs.S(ticket))
	replay.ExpectClosed()
	return ranking
}

func TestOneStoreAuthenticatesBothGamesButHandoffsDoNotCrossTitles(t *testing.T) {
	store := storage.NewMemory()
	x := titletest.New(t, xiii.Definition(), store)
	g := titletest.New(t, gr2.Definition(), store)
	parent, err := gr2.NewLobbyCodec(gr2.Info, false).ParentLobby(0)
	require.NoError(t, err)
	address := strs(servicetest.WaitHost, strconv.Itoa(servicetest.WaitPort))

	create := x.Connect(clientIP, servicetest.WaitPort)
	create.Handshake()
	create.SendEncrypted(1, strs("1.0", "SharedFixture", "fixture-only", "", "", "", "")...)
	create.Expect(0x26, gs.B([]byte{1}))
	signIn := g.Connect(clientIP, servicetest.WaitPort)
	signIn.Handshake()
	signIn.SendEncrypted(0x66, gs.S("SHAREDFIXTURE"), gs.S("fixture-only"), gs.S(gr2.Info.SDKVersion), gs.B([]byte{0}))
	signIn.Expect(0x26, gs.B([]byte{0x66}))
	signIn.SendEmpty(0x5d)
	signIn.Expect(0x26, gs.B([]byte{0x5d}), gs.L(gs.S(servicetest.WaitHost), gs.B(binary.LittleEndian.AppendUint32(nil, servicetest.WaitPort))))
	// Same account/IP cannot redeem GR2's handoff at XIII.
	wrong := x.Connect(clientIP, servicetest.WaitPort)
	wrong.Handshake()
	wrong.Send(0x4d, gs.S("SharedFixture"))
	wrong.ExpectClosed()
	wait := g.Connect(clientIP, servicetest.WaitPort)
	wait.Handshake()
	wait.Send(0x4d, gs.S("SharedFixture"))
	wait.Expect(0x26, gs.B([]byte{0x4d}))
	wait.SendEmpty(0x3a)
	wait.Expect(0x3a)
	// Discovery works without rooms.
	wait.Send(0xd1, gs.S("21"), gs.L(gs.S(gr2.Info.Product)))
	wait.Expect(0xd1, gs.S("38"), gs.L(gs.S("21")))
	wait.Expect(0xd1, gs.S("53"), gs.L(gs.S("1"), gs.S("256"), gs.L(gs.S("0")), gs.L(gs.L(parent...))))
	// GR2's observed startup continues through friends login and an empty
	// ignore-list request before requesting player info.
	wait.Send(0x4e, gs.B(make([]byte, 4)), gs.B(binary.LittleEndian.AppendUint32(nil, 1)))
	wait.Expect(0x26, gs.B([]byte{0x4e}))
	wait.SendEmpty(0x54)
	expectRoute(t, wait.Expect(0x26, gs.B([]byte{0x54})), 2, 1)
	wait.Send(0x13, gs.S("SharedFixture"))
	wait.Expect(0x26, gs.B([]byte{0x13}), gs.L(strs("SharedFixture", "SharedFixture", "", "", "", "", "")...))
	wait.Send(0xde, gs.S("en"))
	expectRoute(t, wait.Expect(0x26, gs.B([]byte{0xde}), gs.L(gs.S(""), gs.S(""))), 2, 1)
	wait.SendEmpty(0x3a)
	wait.Expect(0x3a)
	// GR2 looks up ladderquery, selects a proxy, verifies the account grant,
	// redirects, then redeems a ticket.
	// A second GR2 runtime on the same store runs the proxy but has its own tickets.
	ranking := redeemTicket(t, g, wait, "SharedFixture", titletest.New(t, gr2.Definition(), store))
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
		expectRoute(t, ranking.Expect(0xcc, gs.S("1281"), gs.S(strconv.Itoa(i+1)), result), 11, 8)
	}
	ranking.SendEmpty(0x3a)
	ranking.Expect(0x3a)

	wait.Send(0xd1, gs.S("3"), gs.L(gs.S("1")))
	wait.Expect(0xd1, gs.S("38"), gs.L(gs.S("3"), gs.L(append([]gs.Value{gs.S("1")}, address...)...)))
	lobby := g.Connect(clientIP, servicetest.WaitPort)
	lobby.Handshake()
	lobby.Send(0xd2, strs("SharedFixture", "1", "1.0", "", "0")...)
	lobby.Expect(0x26, gs.S("210"), gs.L(gs.S("1")))
	lobby.Send(0xd1, gs.S("23"), gs.L(strs("1", "", "0")...))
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
	// Without a worker directory GR2 has no rooms to join.
	lobby.Send(0xd1, gs.S("24"), gs.L(strs("1000", "", "0", "0", gr2.Info.Product)...))
	lobby.ExpectClosed()

	names, err := store.SearchAccounts(context.Background(), "fixture", 20)
	require.NoError(t, err)
	require.Equal(t, []string{"SharedFixture"}, names)
	// Router authentication does not substitute for the separate lobby-server
	// handoff and login required by operation 23.
	wait.Send(0xd1, gs.S("23"), gs.L(strs("1", "", "0")...))
	wait.ExpectClosed()
}

func TestNativeRankingsAnswerTheProxyRouteFromTheSharedLadder(t *testing.T) {
	store := storage.NewMemory()
	shared := ladder.New(store)
	g := titletest.New(t, gr2.Definition(), store, titletest.WithRankings(shared))
	for _, name := range []string{"First", "Second"} {
		g.CreateAccount(name, "fixture-password")
	}
	_, err := shared.Record(context.Background(), matchReport("assault", 1, gr2.Info.Product))
	require.NoError(t, err)
	wait := g.WaitLogin(clientIP, "First")
	ranking := redeemTicket(t, g, wait, "First", nil)
	ranking.Send(0xcc, request("1")...)
	_, reply := ranking.Receive()
	tbl := table(reply)
	titletest.RequireValues(t, strs("1281", "17"), reply[:2], "reply envelope")
	titletest.RequireValue(t, gs.S("1"), tbl[0], "reply %s", servicetest.Show(reply))
	rows := tbl[1].Items[3].Items
	titletest.RequireValue(t, gs.S("2"), tbl[1].Items[1], "table total")
	require.Len(t, rows, 2, "table %s", servicetest.Show(tbl))
	titletest.RequireValues(t, strs("1", "First", "", "0", "0", "1", "3", "0", "1"), rows[0].Items, "first row")
	// Another ladder answers the unranked table.
	ranking.Send(0xcc, request("3")...)
	_, reply = ranking.Receive()
	titletest.RequireValues(t, emptyTable, table(reply), "ladder 3")
}

// From internal/lobby's login-notices test: notices need a signed-in wait
// connection and a supported language; otherwise the connection closes
// without a reply.
func TestLoginNoticesRequireAuthenticationAndASupportedLanguage(t *testing.T) {
	for _, tc := range []struct {
		authenticated bool
		language      string
	}{{false, "en"}, {true, "unexpected"}} {
		t.Run(tc.language, func(t *testing.T) {
			g := titletest.New(t, gr2.Definition(), nil)
			var c *servicetest.Client
			if tc.authenticated {
				c = g.WaitLogin(clientIP, "guest")
			} else {
				c = g.Connect(clientIP, servicetest.WaitPort)
			}
			c.Send(0xde, gs.S(tc.language))
			_, replies := c.ReceiveAll()
			require.Empty(t, replies)
		})
	}
}
