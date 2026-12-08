package proxy

// Proxy steps of MultiGameServiceTests (tests/test_games.py, ported in
// internal/server/server_test.go), over the wire with the proxy and router
// registered in that order: GR2 looks up ladderquery on its wait connection,
// selects the proxy, signs the proxy route in with the selection's grant,
// redirects, redeems the ticket and queries rankings.

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/router"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/servicetest"
)

const peer = "192.0.2.2"

var gr2Services = []string{"ladderquery"}

var (
	gr2Info  = game.Info{Slug: "gr2", Product: "GHOSTRECON2PS2", GameVersion: "1.0", SDKVersion: "GR2PS21.0"}
	xiiiInfo = game.Info{Slug: "xiii", Product: "XIIIPS2US", GameVersion: "1.0", SDKVersion: "XIIIPS21.0"}
)

func gr2Options() Options {
	return Options{Services: gr2Services, SDKVersion: gr2Info.SDKVersion, Rankings: gr2Rankings}
}

// compose registers the proxy, then the router, as a title does.
func compose(t *testing.T, info game.Info, opts Options) (*servicetest.Harness, *router.Service, *Service) {
	t.Helper()
	h := servicetest.New(t, info, nil)
	p := New(h.RT, opts)
	r := router.New(h.RT, servicetest.Key(t), router.Options{})
	return h, r, p
}

func waitLogin(h *servicetest.Harness, r *router.Service, user string) *servicetest.Client {
	h.T.Helper()
	h.Locked(func() { r.Handoffs().GrantDefault(peer, user) })
	c := h.Connect(peer, servicetest.WaitPort)
	c.Handshake()
	c.Send(0x4d, gs.S(user))
	c.Expect(0x26, gs.B([]byte{0x4d}))
	return c
}

func proxyClient(h *servicetest.Harness) *servicetest.Client {
	c := h.Connect(peer, servicetest.WaitPort)
	c.Sender, c.Receiver = 8, 11
	return c
}

func expectRoute(t *testing.T, h gs.Header, sender, receiver int) {
	t.Helper()
	if h.Sender != sender || h.Receiver != receiver {
		t.Fatalf("route %d->%d, want %d->%d", h.Sender, h.Receiver, sender, receiver)
	}
}

var address = game.Strs(servicetest.WaitHost, strconv.Itoa(servicetest.WaitPort))

// selectProxy looks up ladderquery and selects its server on the wait
// connection, which authorizes one proxy login for the account.
func selectProxy(wait *servicetest.Client) {
	wait.T.Helper()
	wait.Send(0xcc, gs.S("1"), gs.L(game.Strs("ladderquery", "0", "0")...))
	wait.Expect(0xcc, gs.S("38"), gs.L(gs.S("1"), gs.L(gs.S("ladderquery"), gs.S("0"), gs.S("0"),
		gs.L(gs.L(append([]gs.Value{gs.S("1")}, address...)...)))))
	wait.Send(0xcc, gs.S("2"), gs.L(gs.S("1")))
	wait.Expect(0xcc, gs.S("38"), gs.L(gs.S("2"), gs.L(gs.S("1"))))
}

// redirect signs a proxy route in and returns its redirect ticket.
func redirect(t *testing.T, h *servicetest.Harness, user string) string {
	t.Helper()
	login := proxyClient(h)
	login.Send(0x66, game.Strs(user, gr2Info.SDKVersion)...)
	login.Expect(0x26, gs.B([]byte{0x66}), gs.L())
	login.SendEmpty(0x5d)
	header, fields := login.Receive()
	if header.MessageType != 0x26 || len(fields) != 2 || !fields[0].Equal(gs.B([]byte{0x5d})) ||
		!fields[1].IsList() || len(fields[1].Items) != 3 || !gs.EqualValues(fields[1].Items[1:], address) {
		t.Fatalf("redirect 0x%02x %s", header.MessageType, servicetest.Show(fields))
	}
	expectRoute(t, header, 11, 8)
	ticket := fields[1].Items[0].Text
	if len(ticket) > 15 {
		t.Fatalf("ticket of %d bytes", len(ticket))
	}
	login.Close()
	return ticket
}

func rankingQuery(i int) (request, result []gs.Value) {
	query := gs.L(gs.S("1"), gs.L(gs.S(strconv.Itoa(100+i)), gs.S(gr2Info.Product), gs.S("0"), gs.S(strconv.Itoa(i%5)),
		gs.L(gs.S("4"), gs.L(gs.S("SharedFixture"))), gs.L(gs.L(), gs.L(), gs.L())))
	table := gs.L(gs.S(strconv.Itoa(100+i)), gs.S("0"), gs.L(), gs.L())
	return []gs.Value{gs.S("1281"), gs.S(strconv.Itoa(i + 1)), query},
		[]gs.Value{gs.S("1281"), gs.S(strconv.Itoa(i + 1)), gs.L(gs.S("38"), gs.L(gs.S("1"), table))}
}

func TestDirectorySelectionGrantsOneProxyLoginAndTicket(t *testing.T) {
	h, _, _ := compose(t, gr2Info, gr2Options())
	// XIII has no proxy services, so its runtime has no proxy route.
	xh, _, _ := compose(t, xiiiInfo, Options{Services: nil, SDKVersion: xiiiInfo.SDKVersion})

	g := h.Connect(peer, servicetest.WaitPort)
	g.Handshake()
	g.SendEncrypted(1, game.Strs("1.0", "SharedFixture", "fixture-only", "", "", "", "")...)
	g.Expect(0x26, gs.B([]byte{1}))
	g = h.Connect(peer, servicetest.WaitPort)
	g.Handshake()
	g.SendEncrypted(0x66, gs.S("SHAREDFIXTURE"), gs.S("fixture-only"), gs.S(gr2Info.SDKVersion), gs.B([]byte{0}))
	g.Expect(0x26, gs.B([]byte{0x66}))
	g.SendEmpty(0x5d)
	g.Expect(0x26, gs.B([]byte{0x5d}), gs.L(gs.S(servicetest.WaitHost), gs.B([]byte{0x30, 0x75, 0, 0})))
	wait := h.Connect(peer, servicetest.WaitPort)
	wait.Handshake()
	wait.Send(0x4d, gs.S("SharedFixture"))
	wait.Expect(0x26, gs.B([]byte{0x4d}))
	wait.SendEmpty(0x3a)
	wait.Expect(0x3a)

	selectProxy(wait)
	bad := proxyClient(h)
	bad.Send(0x66, game.Strs("SharedFixture", "wrong-fixture")...)
	bad.ExpectClosed()
	otherAccount := proxyClient(h)
	otherAccount.Send(0x66, game.Strs("OtherFixture", gr2Info.SDKVersion)...)
	otherAccount.ExpectClosed()
	ticket := redirect(t, h, "SharedFixture")
	reusedGrant := proxyClient(h)
	reusedGrant.Send(0x66, game.Strs("SharedFixture", gr2Info.SDKVersion)...)
	reusedGrant.ExpectClosed()

	wrongTitle := proxyClient(xh)
	wrongTitle.Send(0x4d, gs.S(ticket))
	wrongTitle.ExpectClosed()
	ranking := proxyClient(h)
	ranking.Send(0x4d, gs.S(ticket))
	ranking.Expect(0x26, gs.B([]byte{0x4d}), gs.L())
	replay := proxyClient(h)
	replay.Send(0x4d, gs.S(ticket))
	replay.ExpectClosed()
	// The socket-result notification gets no reply.
	wait.Send(0xcc, gs.L(gs.S("3"), gs.S("1")))
	wait.SendEmpty(0x3a)
	wait.Expect(0x3a)
	// Distinct application and transport IDs; the result must preserve the
	// transport ID used by the native result map.
	for i := range 10 {
		request, result := rankingQuery(i)
		ranking.Send(0xcc, request...)
		expectRoute(t, ranking.Expect(0xcc, result...), 11, 8)
	}
	ranking.SendEmpty(0x3a)
	expectRoute(t, ranking.Expect(0x3a), 11, 8)
	// A redeemed proxy route asks for no second redirect.
	ranking.SendEmpty(0x5d)
	ranking.ExpectClosed()
}

func TestProxyRouteRequiresEachStep(t *testing.T) {
	for name, scenario := range map[string]func(t *testing.T, h *servicetest.Harness, r *router.Service){
		"login without selection": func(t *testing.T, h *servicetest.Harness, r *router.Service) {
			c := proxyClient(h)
			c.Send(0x66, game.Strs("Fixture", gr2Info.SDKVersion)...)
			c.ExpectClosed()
		},
		"lookup only": func(t *testing.T, h *servicetest.Harness, r *router.Service) {
			wait := waitLogin(h, r, "Fixture")
			wait.Send(0xcc, gs.S("1"), gs.L(game.Strs("ladderquery", "0", "0")...))
			wait.Receive()
			c := proxyClient(h)
			c.Send(0x66, game.Strs("Fixture", gr2Info.SDKVersion)...)
			c.ExpectClosed()
		},
		"redirect before login": func(t *testing.T, h *servicetest.Harness, r *router.Service) {
			c := proxyClient(h)
			c.SendEmpty(0x5d)
			c.ExpectClosed()
		},
		"query before ticket": func(t *testing.T, h *servicetest.Harness, r *router.Service) {
			selectProxy(waitLogin(h, r, "Fixture"))
			c := proxyClient(h)
			c.Send(0x66, game.Strs("Fixture", gr2Info.SDKVersion)...)
			c.Expect(0x26, gs.B([]byte{0x66}), gs.L())
			request, _ := rankingQuery(0)
			c.Send(0xcc, request...)
			c.ExpectClosed()
		},
		"heartbeat before ticket": func(t *testing.T, h *servicetest.Harness, r *router.Service) {
			c := proxyClient(h)
			c.SendEmpty(0x3a)
			c.ExpectClosed()
		},
		"ticket from another peer": func(t *testing.T, h *servicetest.Harness, r *router.Service) {
			selectProxy(waitLogin(h, r, "Fixture"))
			ticket := redirect(t, h, "Fixture")
			c := h.Connect("192.0.2.9", servicetest.WaitPort)
			c.Sender, c.Receiver = 8, 11
			c.Send(0x4d, gs.S(ticket))
			c.ExpectClosed()
		},
		"directory before wait login": func(t *testing.T, h *servicetest.Harness, r *router.Service) {
			c := h.Connect(peer, servicetest.WaitPort)
			c.Handshake()
			c.Send(0xcc, gs.S("1"), gs.L(game.Strs("ladderquery", "0", "0")...))
			c.ExpectClosed()
		},
		"directory on the proxy route": func(t *testing.T, h *servicetest.Harness, r *router.Service) {
			wait := waitLogin(h, r, "Fixture")
			wait.Sender, wait.Receiver = 8, 11
			wait.Send(0xcc, gs.S("1"), gs.L(game.Strs("ladderquery", "0", "0")...))
			wait.ExpectClosed()
		},
		"unknown service": func(t *testing.T, h *servicetest.Harness, r *router.Service) {
			wait := waitLogin(h, r, "Fixture")
			wait.Send(0xcc, gs.S("1"), gs.L(game.Strs("other", "0", "0")...))
			wait.ExpectClosed()
		},
		"empty directory request": func(t *testing.T, h *servicetest.Harness, r *router.Service) {
			wait := waitLogin(h, r, "Fixture")
			wait.SendEmpty(0xcc)
			wait.ExpectClosed()
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, r, _ := compose(t, gr2Info, gr2Options())
			scenario(t, h, r)
		})
	}
}

func TestRouterMessagesPassThroughTheProxy(t *testing.T) {
	h, r, _ := compose(t, gr2Info, gr2Options())
	// A wait module sending on the proxy route still gets the router's
	// heartbeat; a wait login on the proxy route is a (rejected) ticket that
	// never reaches the router.
	h.Locked(func() { r.Handoffs().GrantDefault(peer, "Fixture") })
	wait := h.Connect(peer, servicetest.WaitPort)
	wait.Handshake()
	wait.Sender, wait.Receiver = 8, 11
	wait.Send(0x4d, gs.S("Fixture"))
	wait.ExpectClosed()
	h.Locked(func() {
		if !r.Handoffs().Valid(peer, "Fixture") {
			t.Fatal("the proxy route consumed the wait handoff")
		}
	})
	wait = waitLogin(h, r, "Fixture")
	wait.Sender, wait.Receiver = 8, 11
	wait.SendEmpty(0x3a)
	expectRoute(t, wait.Expect(0x3a), 11, 8)
}

func TestTitlesWithoutServicesHaveNoProxyRoute(t *testing.T) {
	h, r, _ := compose(t, xiiiInfo, Options{})
	c := proxyClient(h)
	c.Send(0x66, game.Strs("Fixture", xiiiInfo.SDKVersion)...)
	c.ExpectClosed()
	// The directory has nothing to advertise.
	wait := waitLogin(h, r, "Fixture")
	wait.Send(0xcc, gs.S("1"), gs.L(game.Strs("ladderquery", "0", "0")...))
	wait.ExpectClosed()
}

func TestRankingErrorsAndMissingRankingsClose(t *testing.T) {
	for name, opts := range map[string]Options{
		"no rankings": {Services: gr2Services, SDKVersion: gr2Info.SDKVersion},
		"rankings error": {Services: gr2Services, SDKVersion: gr2Info.SDKVersion,
			Rankings: func(context.Context, []gs.Value, string) ([]gs.Value, error) { return nil, errors.New("no table") }},
	} {
		t.Run(name, func(t *testing.T) {
			h, r, _ := compose(t, gr2Info, opts)
			selectProxy(waitLogin(h, r, "Fixture"))
			ticket := redirect(t, h, "Fixture")
			ranking := proxyClient(h)
			ranking.Send(0x4d, gs.S(ticket))
			ranking.Expect(0x26, gs.B([]byte{0x4d}), gs.L())
			request, _ := rankingQuery(0)
			ranking.Send(0xcc, request...)
			ranking.ExpectClosed()
		})
	}
}

func TestRankingsRunWithTheStateLockReleasedForTheProxyAccount(t *testing.T) {
	var h *servicetest.Harness
	var gotUser string
	opts := gr2Options()
	opts.Rankings = func(ctx context.Context, fields []gs.Value, username string) ([]gs.Value, error) {
		gotUser = username
		// Python ran proxy queries inline, outside the state: taking the
		// lock here would deadlock if the handler still held it.
		h.Locked(func() {})
		return gr2Rankings(ctx, fields, username)
	}
	var r *router.Service
	h, r, _ = compose(t, gr2Info, opts)
	selectProxy(waitLogin(h, r, "Fixture"))
	ticket := redirect(t, h, "FIXTURE")
	ranking := proxyClient(h)
	ranking.Send(0x4d, gs.S(ticket))
	ranking.Expect(0x26, gs.B([]byte{0x4d}), gs.L())
	request, result := rankingQuery(3)
	ranking.Send(0xcc, request...)
	ranking.Expect(0xcc, result...)
	if gotUser != "fixture" {
		t.Fatalf("rankings for %q", gotUser)
	}
}
