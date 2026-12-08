package router

// Router ports of tests/test_router_handoffs.py (internal/lobby/router_test.go
// and xiii_test.go) and the router steps of MultiGameServiceTests. Sessions
// the old tests signed in through the lobby server (0xd2) sign in through the
// wait module (0x4d) here; lobby and friends assertions live with those
// services.

import (
	"context"
	"encoding/binary"
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/servicetest"
)

const (
	hostIP  = "192.0.2.2"
	guestIP = "192.0.2.3"
)

var (
	xiiiInfo = game.Info{Slug: "xiii", Product: "XIIIPS2US", GameVersion: "1.0", SDKVersion: "XIIIPS21.0"}
	gr2Info  = game.Info{Slug: "gr2", Product: "GHOSTRECON2PS2", GameVersion: "1.0", SDKVersion: "GR2PS21.0"}
)

// gr2Notices copies GR2's login notices: one language string in, a pair of
// (empty) news strings out.
func gr2Notices(fields []gs.Value) ([]gs.Value, error) {
	if len(fields) != 1 || !fields[0].IsString() || !slices.Contains([]string{"en", "de", "fr", "es", "it"}, fields[0].Text) {
		return nil, errors.New("unsupported GR2 notice language")
	}
	return game.Strs("", ""), nil
}

// rodFailure copies 187 Ride or Die's account failure codes.
func rodFailure(messageType int, reason string) []gs.Value {
	var code byte
	switch {
	case messageType == 0x66 && reason == "unknown-account":
		code = 4
	case messageType == 0x66 && reason == "password":
		code = 15
	case messageType == 1 && reason == "duplicate":
		code = 1
	default:
		return nil
	}
	return []gs.Value{gs.B([]byte{byte(messageType)}), gs.L(gs.B([]byte{code, 0, 0, 0}))}
}

func newRouter(t *testing.T, info game.Info, opts Options) (*servicetest.Harness, *Service) {
	t.Helper()
	h := servicetest.New(t, info, nil)
	return h, New(h.RT, servicetest.Key(t), opts)
}

// waitLogin grants a handoff, as a router login's 0x5d would, then signs a
// wait-module connection in with it.
func waitLogin(h *servicetest.Harness, r *Service, ip, user string) *servicetest.Client {
	h.T.Helper()
	h.Locked(func() { r.Handoffs().GrantDefault(ip, user) })
	c := h.Connect(ip, servicetest.WaitPort)
	c.Handshake()
	c.Send(0x4d, gs.S(user))
	c.Expect(0x26, gs.B([]byte{0x4d}))
	return c
}

func waitPort() []byte { return binary.LittleEndian.AppendUint32(nil, servicetest.WaitPort) }

func TestAccountLoginAndWaitModuleHandoff(t *testing.T) {
	h, r := newRouter(t, xiiiInfo, Options{})
	c := h.Connect(hostIP, servicetest.WaitPort)
	c.Handshake()
	c.SendEncrypted(1, game.Strs("1.0", "Fixture", "fixture-only", "", "", "", "")...)
	c.Expect(0x26, gs.B([]byte{1}))
	c.ExpectClosed()

	c = h.Connect(hostIP, servicetest.WaitPort)
	c.Handshake()
	c.SendEncrypted(0x66, gs.S("FIXTURE"), gs.S("wrong"), gs.S("1.0"), gs.B([]byte{0}))
	c.ExpectClosed()

	c = h.Connect(hostIP, servicetest.WaitPort)
	c.Handshake()
	c.SendEncrypted(0x66, gs.S("FIXTURE"), gs.S("fixture-only"), gs.S("1.0"), gs.B([]byte{0}))
	c.Expect(0x26, gs.B([]byte{0x66}))
	c.SendEmpty(0x5d)
	c.Expect(0x26, gs.B([]byte{0x5d}), gs.L(gs.S(servicetest.WaitHost), gs.B(waitPort())))

	// Another IP cannot redeem the handoff.
	other := h.Connect("192.0.2.9", servicetest.WaitPort)
	other.Handshake()
	other.Send(0x4d, gs.S("fixture"))
	other.ExpectClosed()

	wait := h.Connect(hostIP, servicetest.WaitPort)
	wait.Handshake()
	wait.Send(0x4d, gs.S("fixture"))
	wait.Expect(0x26, gs.B([]byte{0x4d}))
	wait.SendEmpty(0x3a)
	hb := wait.Expect(0x3a)
	if hb.Sender != 2 || hb.Receiver != 1 {
		t.Fatalf("heartbeat route %+v", hb)
	}
	// The handoff is single-use.
	again := h.Connect(hostIP, servicetest.WaitPort)
	again.Handshake()
	again.Send(0x4d, gs.S("fixture"))
	again.ExpectClosed()
	h.Locked(func() {
		if _, ok := r.handoffs.authenticated[Key{hostIP, "fixture"}]; !ok {
			t.Fatal("login did not record the authenticated account")
		}
	})
}

func TestAccountFailureRepliesAreTheTitles(t *testing.T) {
	var reasons []string
	h, _ := newRouter(t, xiiiInfo, Options{AccountFailure: func(messageType int, reason string) []gs.Value {
		reasons = append(reasons, strconv.Itoa(messageType)+":"+reason)
		return rodFailure(messageType, reason)
	}})
	h.CreateAccount("Taken", "fixture-password")
	for _, tc := range []struct {
		kind   int
		fields []gs.Value
		want   []gs.Value
	}{
		{1, game.Strs("1.0", "TAKEN", "fixture-only", "", "", "", ""), rodFailure(1, "duplicate")},
		{0x66, []gs.Value{gs.S("nobody"), gs.S("fixture-only"), gs.S("1.0"), gs.B([]byte{0})}, rodFailure(0x66, "unknown-account")},
		{0x66, []gs.Value{gs.S("taken"), gs.S("wrong"), gs.S("1.0"), gs.B([]byte{0})}, rodFailure(0x66, "password")},
		// Reasons the title does not answer close without a reply.
		{1, game.Strs("1.0", "", "fixture-only", "", "", "", ""), nil},
	} {
		c := h.Connect(hostIP, servicetest.WaitPort)
		c.Handshake()
		c.SendEncrypted(tc.kind, tc.fields...)
		if tc.want != nil {
			c.Expect(0x27, tc.want...)
		}
		c.ExpectClosed()
	}
	h.Locked(func() {
		if len(reasons) != 4 || reasons[0] != "1:duplicate" || reasons[1] != "102:unknown-account" || reasons[2] != "102:password" ||
			reasons[3] == "1:duplicate" {
			t.Fatalf("reasons %v", reasons)
		}
	})
}

func TestLauncherLoginVerifiesItsOwnAccount(t *testing.T) {
	h, r := newRouter(t, xiiiInfo, Options{})
	h.CreateAccount("alpha", "alpha-fixture")
	h.CreateAccount("beta", "beta-fixture")
	h.Locked(func() { r.handoffs.Authenticate(hostIP, "alpha") })

	// A rejected launcher login does not borrow another active account.
	c := h.Connect(hostIP, servicetest.LauncherPort)
	c.Handshake()
	c.SendEncrypted(0x66, game.Strs("beta", "wrong-fixture", "1.0")...)
	_ = c.TrySend(0x5d) // queued behind the rejected login; never read
	if _, replies := c.ReceiveAll(); len(replies) != 0 {
		t.Fatalf("replies after the key exchange: %v", replies)
	}
	h.Locked(func() {
		if len(r.handoffs.pending) != 0 {
			t.Fatalf("pending %v", r.handoffs.pending)
		}
	})

	c = h.Connect(hostIP, servicetest.LauncherPort)
	c.Handshake()
	c.SendEncrypted(0x66, game.Strs("BETA", "beta-fixture", "1.0")...)
	c.Expect(0x26, gs.B([]byte{0x66}), gs.L(gs.S("")))
	c.SendEmpty(0x5d)
	c.Expect(0x26, gs.B([]byte{0x5d}), gs.L(gs.S(servicetest.WaitHost), gs.B(waitPort())))
	c.Close()
	h.Locked(func() {
		if !r.handoffs.Valid(hostIP, "beta") || r.handoffs.Valid(hostIP, "alpha") {
			t.Fatalf("pending %v", r.handoffs.pending)
		}
	})

	// The three-field launcher form is not a login on the router listener.
	c = h.Connect(hostIP, servicetest.WaitPort)
	c.Handshake()
	c.SendEncrypted(0x66, game.Strs("beta", "beta-fixture", "1.0")...)
	c.ExpectClosed()
}

type denyAccess struct{}

func (denyAccess) AllowAuthentication(string) bool { return false }
func (denyAccess) HashSlot(context.Context) (func(), error) {
	return func() {}, nil
}

func TestThrottledAuthenticationClosesWithoutReply(t *testing.T) {
	h, _ := newRouter(t, xiiiInfo, Options{AccountFailure: rodFailure})
	h.CreateAccount("host", "fixture-password")
	h.RT.Access = denyAccess{}
	for _, tc := range []struct {
		port, kind int
		fields     []gs.Value
	}{
		{servicetest.WaitPort, 1, game.Strs("1.0", "Fresh", "fixture-only", "", "", "", "")},
		{servicetest.WaitPort, 0x66, []gs.Value{gs.S("host"), gs.S("fixture-password"), gs.S("1.0"), gs.B([]byte{0})}},
		{servicetest.LauncherPort, 0x66, game.Strs("host", "fixture-password", "1.0")},
	} {
		c := h.Connect(hostIP, tc.port)
		c.Handshake()
		c.SendEncrypted(tc.kind, tc.fields...)
		c.ExpectClosed()
	}
	if _, ok, _ := h.Store.FindAccount(context.Background(), "Fresh"); ok {
		t.Fatal("throttled request created an account")
	}
}

func TestWaitAddressRequiresASignInAndPrunesExpiredHandoffs(t *testing.T) {
	h, r := newRouter(t, xiiiInfo, Options{})
	c := h.Connect(hostIP, servicetest.WaitPort)
	c.Handshake()
	c.SendEmpty(0x5d)
	c.ExpectClosed()

	h.CreateAccount("host", "fixture-password")
	h.Locked(func() { r.handoffs.GrantDefault(guestIP, "stale") })
	h.Clock.Advance(HandoffDuration)
	c = h.Connect(hostIP, servicetest.WaitPort)
	c.Handshake()
	c.SendEncrypted(0x66, gs.S("host"), gs.S("fixture-password"), gs.S("1.0"), gs.B([]byte{0}))
	c.Expect(0x26, gs.B([]byte{0x66}))
	c.Send(0x5d, gs.S("any body"))
	c.Expect(0x26, gs.B([]byte{0x5d}), gs.L(gs.S(servicetest.WaitHost), gs.B(waitPort())))
	h.Locked(func() {
		if _, ok := r.handoffs.pending[Key{guestIP, "stale"}]; ok || len(r.handoffs.pending) != 1 {
			t.Fatalf("pending %v", r.handoffs.pending)
		}
	})
	h.Clock.Advance(HandoffDuration)
	wait := h.Connect(hostIP, servicetest.WaitPort)
	wait.Handshake()
	wait.Send(0x4d, gs.S("host"))
	wait.ExpectClosed()
}

func TestWaitLoginNeedsAKeyExchangeAndKeepsTheHandoff(t *testing.T) {
	h, r := newRouter(t, xiiiInfo, Options{})
	h.Locked(func() { r.handoffs.GrantDefault(guestIP, "guest") })
	c := h.Connect(guestIP, servicetest.WaitPort)
	c.Send(0x4d, gs.S("guest"))
	c.ExpectClosed()
	h.Locked(func() {
		if !r.handoffs.Valid(guestIP, "guest") {
			t.Fatal("unencrypted login consumed the handoff")
		}
	})
	for _, fields := range [][]gs.Value{nil, {gs.B([]byte("guest"))}, game.Strs("guest", "extra")} {
		c := h.Connect(guestIP, servicetest.WaitPort)
		c.Handshake()
		if fields == nil {
			c.SendEmpty(0x4d)
		} else {
			c.Send(0x4d, fields...)
		}
		c.ExpectClosed()
	}
	waitLogin(h, r, guestIP, "GUEST").Close()
}

func TestHeartbeatRefreshesTheSignIn(t *testing.T) {
	h, r := newRouter(t, xiiiInfo, Options{})
	guest := waitLogin(h, r, guestIP, "Guest")
	guest.SendEmpty(0x3a)
	heartbeat := guest.Expect(0x3a)
	if want := (gs.Header{Size: gs.HeaderSize, Priority: 1, MessageType: 0x3a, Sender: 2, Receiver: 1}); heartbeat != want {
		t.Fatalf("heartbeat %+v", heartbeat)
	}
	h.Locked(func() {
		if _, ok := r.handoffs.authenticated[Key{guestIP, "guest"}]; !ok {
			t.Fatal("heartbeat did not refresh the sign-in")
		}
	})
	// A heartbeat with a body is not a heartbeat.
	guest.Send(0x3a, gs.S("body"))
	guest.ExpectClosed()
}

func TestHeartbeatsReturnOnEachAuthenticatedModuleConnection(t *testing.T) {
	// The wait and room connections have independent receive deadlines.
	// Answering only one must not stand in for answering the other.
	for _, module := range []int{1, 2} {
		t.Run(strconv.Itoa(module), func(t *testing.T) {
			h, r := newRouter(t, xiiiInfo, Options{})
			c := waitLogin(h, r, guestIP, "guest")
			c.Sender, c.Receiver = 4, module
			for range 8 {
				c.SendEmpty(0x3a)
			}
			want := gs.Header{Size: gs.HeaderSize, Priority: 1, MessageType: 0x3a, Sender: module, Receiver: 4}
			for range 8 {
				if got, fields := c.Receive(); got != want || fields != nil {
					t.Fatalf("got %+v %v, want %+v", got, fields, want)
				}
			}
			c.Close()
		})
	}
}

func TestUnauthenticatedHeartbeatCannotCreateASession(t *testing.T) {
	h, r := newRouter(t, xiiiInfo, Options{})
	c := h.Connect(guestIP, servicetest.WaitPort)
	c.Sender, c.Receiver = 4, 1
	c.SendEmpty(0x3a)
	if _, replies := c.ReceiveAll(); len(replies) != 0 {
		t.Fatalf("replies %v", replies)
	}
	h.Locked(func() {
		if len(r.handoffs.authenticated) != 0 {
			t.Fatalf("authenticated %v", r.handoffs.authenticated)
		}
	})
}

func TestLoginNoticesRequireAuthenticationAndASupportedTitleAndLanguage(t *testing.T) {
	for _, tc := range []struct {
		info          game.Info
		notices       func([]gs.Value) ([]gs.Value, error)
		authenticated bool
		language      string
	}{
		{gr2Info, gr2Notices, false, "en"},
		{xiiiInfo, nil, true, "en"},
		{gr2Info, gr2Notices, true, "unexpected"},
	} {
		t.Run(tc.info.Slug+"/"+tc.language, func(t *testing.T) {
			h, r := newRouter(t, tc.info, Options{Notices: tc.notices})
			var c *servicetest.Client
			if tc.authenticated {
				c = waitLogin(h, r, guestIP, "guest")
			} else {
				c = h.Connect(guestIP, servicetest.WaitPort)
			}
			c.Send(0xde, gs.S(tc.language))
			if _, replies := c.ReceiveAll(); len(replies) != 0 {
				t.Fatalf("replies %v", replies)
			}
		})
	}
}

func TestLoginNoticesAnswerTheWaitModule(t *testing.T) {
	h, r := newRouter(t, gr2Info, Options{Notices: gr2Notices})
	wait := waitLogin(h, r, guestIP, "guest")
	wait.Send(0xde, gs.S("en"))
	if got := wait.Expect(0x26, gs.B([]byte{0xde}), gs.L(gs.S(""), gs.S(""))); got.Sender != 2 || got.Receiver != 1 {
		t.Fatalf("route %+v", got)
	}
	wait.SendEmpty(0x3a)
	wait.Expect(0x3a)
	// An empty notices request is not one.
	wait.SendEmpty(0xde)
	wait.ExpectClosed()
}

func TestKeyExchangeRejectsMalformedSteps(t *testing.T) {
	h, _ := newRouter(t, xiiiInfo, Options{})
	public, err := servicetest.Key(t).PublicKey.Encode()
	if err != nil {
		t.Fatal(err)
	}
	for name, fields := range map[string][]gs.Value{
		"unknown step":        {gs.S("3"), gs.L(gs.S("1"), gs.S("0"), gs.B(public))},
		"missing list":        {gs.S("1"), gs.B(public)},
		"string blob":         {gs.S("1"), gs.L(gs.S("1"), gs.S("0"), gs.S("key"))},
		"cipher before key":   {gs.S("2"), gs.L(gs.S("1"), gs.S("0"), gs.B(make([]byte, 64)))},
		"undecodable key":     {gs.S("1"), gs.L(gs.S("1"), gs.S("0"), gs.B([]byte("not a key")))},
		"extra top-level arg": {gs.S("1"), gs.L(gs.S("1"), gs.S("0"), gs.B(public)), gs.S("")},
	} {
		t.Run(name, func(t *testing.T) {
			c := h.Connect(hostIP, servicetest.WaitPort)
			c.Send(0xdb, fields...)
			c.ExpectClosed()
		})
	}
	// An undecryptable cipher key after a valid public key also closes.
	c := h.Connect(hostIP, servicetest.WaitPort)
	c.Send(0xdb, gs.S("1"), gs.L(gs.S("1"), gs.S(strconv.Itoa(len(public))), gs.B(public)))
	c.Receive()
	c.Send(0xdb, gs.S("2"), gs.L(gs.S("1"), gs.S("8"), gs.B([]byte("garbage!"))))
	c.ExpectClosed()
}

func TestHandoffsUseTheRuntimeClock(t *testing.T) {
	h, r := newRouter(t, xiiiInfo, Options{})
	h.Locked(func() { r.Handoffs().GrantDefault(guestIP, "Guest") })
	h.Clock.Advance(HandoffDuration - time.Second)
	h.Locked(func() {
		if !r.Handoffs().Valid(guestIP, "guest") {
			t.Fatal("handoff expired early")
		}
	})
	h.Clock.Advance(time.Second)
	h.Locked(func() {
		if r.Handoffs().Take(guestIP, "guest") {
			t.Fatal("expired handoff taken")
		}
	})
}

var _ service.Access = denyAccess{}
