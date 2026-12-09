package router

// Router tests that inspect the handoff table's internal state (the pending
// and authenticated maps), which the router records but does not expose.
// The black-box router suite lives in tests/service/router.

import (
	"encoding/binary"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/servicetest"
)

const (
	hostIP  = "192.0.2.2"
	guestIP = "192.0.2.3"
)

var xiiiInfo = game.Info{Slug: "xiii", Product: "XIIIPS2US", GameVersion: "1.0", SDKVersion: "XIIIPS21.0"}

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
	// The connection stays open after the reply; the game closes it (R6 drops a reply whose
	// connection closed before its next tick).
	c.ExpectSilence(100 * time.Millisecond)
	c.Close()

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
	require.Equal(t, 2, hb.Sender, "heartbeat route %+v", hb)
	require.Equal(t, 1, hb.Receiver, "heartbeat route %+v", hb)
	// The handoff is single-use.
	again := h.Connect(hostIP, servicetest.WaitPort)
	again.Handshake()
	again.Send(0x4d, gs.S("fixture"))
	again.ExpectClosed()
	h.Locked(func() {
		require.Contains(t, r.handoffs.authenticated, Key{hostIP, "fixture"},
			"login did not record the authenticated account")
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
	_, replies := c.ReceiveAll()
	require.Empty(t, replies, "replies after the key exchange")
	h.Locked(func() { require.Empty(t, r.handoffs.pending) })

	c = h.Connect(hostIP, servicetest.LauncherPort)
	c.Handshake()
	c.SendEncrypted(0x66, game.Strs("BETA", "beta-fixture", "1.0")...)
	c.Expect(0x26, gs.B([]byte{0x66}), gs.L(gs.S("")))
	c.SendEmpty(0x5d)
	c.Expect(0x26, gs.B([]byte{0x5d}), gs.L(gs.S(servicetest.WaitHost), gs.B(waitPort())))
	c.Close()
	h.Locked(func() {
		require.True(t, r.handoffs.Valid(hostIP, "beta"), "pending %v", r.handoffs.pending)
		require.False(t, r.handoffs.Valid(hostIP, "alpha"), "pending %v", r.handoffs.pending)
	})

	// The three-field launcher form is not a login on the router listener.
	c = h.Connect(hostIP, servicetest.WaitPort)
	c.Handshake()
	c.SendEncrypted(0x66, game.Strs("beta", "beta-fixture", "1.0")...)
	c.ExpectClosed()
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
		require.NotContains(t, r.handoffs.pending, Key{guestIP, "stale"})
		require.Len(t, r.handoffs.pending, 1)
	})
	h.Clock.Advance(HandoffDuration)
	wait := h.Connect(hostIP, servicetest.WaitPort)
	wait.Handshake()
	wait.Send(0x4d, gs.S("host"))
	wait.ExpectClosed()
}

func TestHeartbeatRefreshesTheSignIn(t *testing.T) {
	h, r := newRouter(t, xiiiInfo, Options{})
	guest := waitLogin(h, r, guestIP, "Guest")
	guest.SendEmpty(0x3a)
	heartbeat := guest.Expect(0x3a)
	require.Equal(t, gs.Header{Size: gs.HeaderSize, Priority: 1, MessageType: 0x3a, Sender: 2, Receiver: 1}, heartbeat)
	h.Locked(func() {
		require.Contains(t, r.handoffs.authenticated, Key{guestIP, "guest"},
			"heartbeat did not refresh the sign-in")
	})
	// A heartbeat with a body is not a heartbeat.
	guest.Send(0x3a, gs.S("body"))
	guest.ExpectClosed()
}

func TestUnauthenticatedHeartbeatCannotCreateASession(t *testing.T) {
	h, r := newRouter(t, xiiiInfo, Options{})
	c := h.Connect(guestIP, servicetest.WaitPort)
	c.Sender, c.Receiver = 4, 1
	c.SendEmpty(0x3a)
	_, replies := c.ReceiveAll()
	require.Empty(t, replies)
	h.Locked(func() { require.Empty(t, r.handoffs.authenticated) })
}
