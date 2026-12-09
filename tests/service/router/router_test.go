package router_test

// Router ports of tests/test_router_handoffs.py (internal/lobby/router_test.go
// and xiii_test.go) and the router steps of MultiGameServiceTests. Sessions
// the old tests signed in through the lobby server (0xd2) sign in through the
// wait module (0x4d) here; lobby and friends assertions live with those
// services. Tests that inspect the handoff table's internal maps stay in
// internal/service/router.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/router"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/servicetest"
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

func newRouter(t *testing.T, info game.Info, opts router.Options) (*servicetest.Harness, *router.Service) {
	t.Helper()
	h := servicetest.New(t, info, nil)
	return h, router.New(h.RT, servicetest.Key(t), opts)
}

// waitLogin grants a handoff, as a router login's 0x5d would, then signs a
// wait-module connection in with it.
func waitLogin(h *servicetest.Harness, r *router.Service, ip, user string) *servicetest.Client {
	h.T.Helper()
	h.Locked(func() { r.Handoffs().GrantDefault(ip, user) })
	c := h.Connect(ip, servicetest.WaitPort)
	c.Handshake()
	c.Send(0x4d, gs.S(user))
	c.Expect(0x26, gs.B([]byte{0x4d}))
	return c
}

func TestAccountFailureRepliesAreTheTitles(t *testing.T) {
	var reasons []string
	h, _ := newRouter(t, xiiiInfo, router.Options{AccountFailure: func(messageType int, reason string) []gs.Value {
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
		if tc.kind == 1 && tc.want != nil {
			// An answered account request keeps the connection (R6 reads its reply on a later tick
			// only while connected); the game closes it.
			c.ExpectSilence(100 * time.Millisecond)
			c.Close()
			continue
		}
		c.ExpectClosed()
	}
	h.Locked(func() {
		require.Len(t, reasons, 4)
		require.Equal(t, []string{"1:duplicate", "102:unknown-account", "102:password"}, reasons[:3])
		require.NotEqual(t, "1:duplicate", reasons[3], "reasons %v", reasons)
	})
}

type denyAccess struct{}

func (denyAccess) AllowAuthentication(string) bool { return false }
func (denyAccess) HashSlot(context.Context) (func(), error) {
	return func() {}, nil
}

func TestThrottledAuthenticationClosesWithoutReply(t *testing.T) {
	h, _ := newRouter(t, xiiiInfo, router.Options{AccountFailure: rodFailure})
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
	_, ok, err := h.Store.FindAccount(context.Background(), "Fresh")
	require.NoError(t, err)
	require.False(t, ok, "throttled request created an account")
}

func TestWaitLoginNeedsAKeyExchangeAndKeepsTheHandoff(t *testing.T) {
	h, r := newRouter(t, xiiiInfo, router.Options{})
	h.Locked(func() { r.Handoffs().GrantDefault(guestIP, "guest") })
	c := h.Connect(guestIP, servicetest.WaitPort)
	c.Send(0x4d, gs.S("guest"))
	c.ExpectClosed()
	h.Locked(func() {
		require.True(t, r.Handoffs().Valid(guestIP, "guest"), "unencrypted login consumed the handoff")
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

func TestHeartbeatsReturnOnEachAuthenticatedModuleConnection(t *testing.T) {
	// The wait and room connections have independent receive deadlines.
	// Answering only one must not stand in for answering the other.
	for _, module := range []int{1, 2} {
		t.Run(strconv.Itoa(module), func(t *testing.T) {
			h, r := newRouter(t, xiiiInfo, router.Options{})
			c := waitLogin(h, r, guestIP, "guest")
			c.Sender, c.Receiver = 4, module
			for range 8 {
				c.SendEmpty(0x3a)
			}
			want := gs.Header{Size: gs.HeaderSize, Priority: 1, MessageType: 0x3a, Sender: module, Receiver: 4}
			for range 8 {
				got, fields := c.Receive()
				require.Equal(t, want, got)
				require.Nil(t, fields)
			}
			c.Close()
		})
	}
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
			h, r := newRouter(t, tc.info, router.Options{Notices: tc.notices})
			var c *servicetest.Client
			if tc.authenticated {
				c = waitLogin(h, r, guestIP, "guest")
			} else {
				c = h.Connect(guestIP, servicetest.WaitPort)
			}
			c.Send(0xde, gs.S(tc.language))
			_, replies := c.ReceiveAll()
			require.Empty(t, replies)
		})
	}
}

func TestLoginNoticesAnswerTheWaitModule(t *testing.T) {
	h, r := newRouter(t, gr2Info, router.Options{Notices: gr2Notices})
	wait := waitLogin(h, r, guestIP, "guest")
	wait.Send(0xde, gs.S("en"))
	got := wait.Expect(0x26, gs.B([]byte{0xde}), gs.L(gs.S(""), gs.S("")))
	require.Equal(t, 2, got.Sender, "route %+v", got)
	require.Equal(t, 1, got.Receiver, "route %+v", got)
	wait.SendEmpty(0x3a)
	wait.Expect(0x3a)
	// An empty notices request is not one.
	wait.SendEmpty(0xde)
	wait.ExpectClosed()
}

func TestKeyExchangeRejectsMalformedSteps(t *testing.T) {
	h, _ := newRouter(t, xiiiInfo, router.Options{})
	public, err := servicetest.Key(t).PublicKey.Encode()
	require.NoError(t, err)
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
	h, r := newRouter(t, xiiiInfo, router.Options{})
	h.Locked(func() { r.Handoffs().GrantDefault(guestIP, "Guest") })
	h.Clock.Advance(router.HandoffDuration - time.Second)
	h.Locked(func() { require.True(t, r.Handoffs().Valid(guestIP, "guest"), "handoff expired early") })
	h.Clock.Advance(time.Second)
	h.Locked(func() { require.False(t, r.Handoffs().Take(guestIP, "guest"), "expired handoff taken") })
}

var _ service.Access = denyAccess{}

// logBuffer collects JSON log lines written from session goroutines.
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

// line returns the first logged line with msg whose fields include want.
func (b *logBuffer) line(msg string, want map[string]any) map[string]any {
	for _, raw := range strings.Split(b.String(), "\n") {
		var entry map[string]any
		if json.Unmarshal([]byte(raw), &entry) != nil || entry["msg"] != msg {
			continue
		}
		match := true
		for k, v := range want {
			match = match && entry[k] == v
		}
		if match {
			return entry
		}
	}
	return nil
}

func TestSignInEventsNameTheAccountButNeverThePassword(t *testing.T) {
	logs := &logBuffer{}
	h, _ := newRouter(t, xiiiInfo, router.Options{AccountFailure: rodFailure})
	h.RT.Log = slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})).With("game", "xiii")
	expect := func(msg string, want map[string]any) {
		t.Helper()
		require.Eventually(t, func() bool { return logs.line(msg, want) != nil }, 2*time.Second, 5*time.Millisecond,
			"no %q line with %v in:\n%s", msg, want, logs.String())
	}

	c := h.Connect(hostIP, servicetest.WaitPort)
	c.Handshake()
	c.SendEncrypted(1, game.Strs("1.0", "Fixture", "created-secret", "", "", "", "")...)
	c.Expect(0x26, gs.B([]byte{1}))
	c.ExpectSilence(100 * time.Millisecond)
	c.Close()
	expect("account created", map[string]any{"user": "Fixture", "ip": hostIP, "game": "xiii"})

	c = h.Connect(hostIP, servicetest.WaitPort)
	c.Handshake()
	c.SendEncrypted(0x66, gs.S("FIXTURE"), gs.S("wrong-secret"), gs.S("1.0"), gs.B([]byte{0}))
	c.Expect(0x27, rodFailure(0x66, "password")...)
	c.ExpectClosed()
	expect("login rejected", map[string]any{"user": "FIXTURE", "reason": "password", "via": "router"})

	c = h.Connect(hostIP, servicetest.WaitPort)
	c.Handshake()
	c.SendEncrypted(0x66, gs.S("FiXtUrE"), gs.S("created-secret"), gs.S("1.0"), gs.B([]byte{0}))
	c.Expect(0x26, gs.B([]byte{0x66}))
	c.SendEmpty(0x5d)
	c.Receive()
	expect("login accepted", map[string]any{"user": "FiXtUrE", "via": "router"})
	expect("handoff granted", map[string]any{"user": "FiXtUrE", "service": "wait-module"})

	wait := h.Connect(hostIP, servicetest.WaitPort)
	wait.Handshake()
	wait.Send(0x4d, gs.S("fixture"))
	wait.Expect(0x26, gs.B([]byte{0x4d}))
	wait.SendEmpty(0x3a)
	wait.Expect(0x3a)
	expect("handoff redeemed", map[string]any{"user": "fixture", "service": "wait-module"})
	expect("wait module heartbeat", map[string]any{"user": "fixture", "level": "DEBUG"})
	wait.Close()
	expect("connection closed", map[string]any{"user": "fixture"})

	out := logs.String()
	require.NotContains(t, out, "created-secret", "password logged")
	require.NotContains(t, out, "wrong-secret", "password logged")
}
