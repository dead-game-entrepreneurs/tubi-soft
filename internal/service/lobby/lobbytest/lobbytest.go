// Package lobbytest runs the lobby service over servicetest for protocol
// tests: sign-in handoffs without the router, a test launcher login, a
// recording host channel and two small codecs (XIII-style launcher rooms and
// a members title with lobby-created rooms).
package lobbytest

import (
	"context"
	"sync"
	"testing"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/router"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/servicetest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

// Harness is a servicetest harness with the lobby registered.
type Harness struct {
	*servicetest.Harness
	Lobby    *lobby.Service
	Handoffs *router.Handoffs
}

// New registers a test launcher login (plain 0x66 [user, password] on the
// launcher port, which sets Session.Account) and then the lobby with opts.
// Collaborators can be attached to h.Lobby before clients connect.
func New(t testing.TB, info game.Info, opts lobby.Options) *Harness {
	t.Helper()
	sh := servicetest.New(t, info, nil)
	h := &Harness{Harness: sh, Handoffs: router.NewHandoffs(sh.Clock.Now)}
	sh.RT.Handle(0x66, launcherLogin)
	l, err := lobby.New(sh.RT, opts, h.Handoffs)
	if err != nil {
		t.Fatal(err)
	}
	h.Lobby = l
	return h
}

// launcherLogin stands in for the router's launcher login.
func launcherLogin(ctx context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
	if !s.OnLauncher() {
		return service.Pass, nil
	}
	fields, err := m.Fields()
	if err != nil || len(fields) != 2 || !fields[0].IsString() || !fields[1].IsString() {
		return service.Close, err
	}
	var ok bool
	if err := s.Storage(ctx, func(ctx context.Context) error {
		var err error
		ok, err = s.RT.Store.VerifyAccount(ctx, fields[0].Text, fields[1].Text)
		return err
	}); err != nil || !ok {
		return service.Close, err
	}
	s.Account = storage.Fold(fields[0].Text)
	if err := s.Reply(m.Header, service.Success, gs.B([]byte{0x66}), gs.L(gs.S(""))); err != nil {
		return service.Close, err
	}
	return service.Keep, nil
}

// Grant records a sign-in handoff, as a router login would.
func (h *Harness) Grant(ip, user string) {
	h.Locked(func() { h.Handoffs.GrantDefault(ip, user) })
}

// LobbyLogin grants a handoff and logs in to the lobby server (0xd2) for
// user from ip: [user, room] as a room's host, [user, lobby, ...] otherwise.
func (h *Harness) LobbyLogin(ip, user string, extra ...gs.Value) *servicetest.Client {
	h.T.Helper()
	h.Grant(ip, user)
	c := h.Connect(ip, servicetest.WaitPort)
	fields := append([]gs.Value{gs.S(user)}, extra...)
	c.Send(0xd2, fields...)
	c.Expect(0x26, gs.S("210"), gs.L(fields[1]))
	return c
}

// PlainLobbyLogin logs in with the discovery form [user, "1", "", "", ""].
func (h *Harness) PlainLobbyLogin(ip, user string) *servicetest.Client {
	h.T.Helper()
	return h.LobbyLogin(ip, user, gs.S("1"), gs.S(""), gs.S(""), gs.S(""))
}

// Launcher connects to the launcher port and signs in with the test login.
func (h *Harness) Launcher(ip, user, password string) *servicetest.Client {
	h.T.Helper()
	c := h.Connect(ip, servicetest.LauncherPort)
	c.Send(0x66, gs.S(user), gs.S(password))
	return c
}

// Op is a lobby operation's fields ["subtype", [values...]].
func Op(subtype string, values ...gs.Value) []gs.Value {
	return []gs.Value{gs.S(subtype), gs.L(values...)}
}

// HostCall is one recorded host-channel call.
type HostCall struct {
	Left     bool
	Room     *lobby.Room
	Username string
	IP       string
	Info     []byte
	IsNew    bool
}

// HostChannel records the lobby's host-channel calls; MemberInfo reports
// the host notified.
type HostChannel struct {
	mu    sync.Mutex
	calls []HostCall
}

func (c *HostChannel) MemberInfo(room *lobby.Room, username, ip string, info []byte, isNew bool) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, HostCall{Room: room, Username: username, IP: ip, Info: append([]byte(nil), info...), IsNew: isNew})
	return true, nil
}

func (c *HostChannel) MemberLeft(room *lobby.Room, username string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, HostCall{Left: true, Room: room, Username: username})
}

// Calls returns the recorded calls.
func (c *HostChannel) Calls() []HostCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]HostCall(nil), c.calls...)
}
