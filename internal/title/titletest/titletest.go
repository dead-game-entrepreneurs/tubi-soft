// Package titletest runs a whole title in-process: its Definition is built
// and assembled exactly as internal/server does, on a servicetest runtime.
package titletest

import (
	"testing"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/ladder"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/servicetest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/title"
)

// Harness is an assembled title without network listeners.
type Harness struct {
	*servicetest.Harness
	Title *title.Runtime
}

// Option adjusts the title's build environment.
type Option func(*title.Env)

// WithEnv supplies title-specific settings read through Env.Getenv.
func WithEnv(values map[string]string) Option {
	return func(e *title.Env) {
		e.Getenv = func(name string) (string, bool) { v, ok := values[name]; return v, ok }
	}
}

// WithRankings enables native rankings backed by the shared ladder.
func WithRankings(l *ladder.Ladder) Option { return func(e *title.Env) { e.Rankings = l } }

// New builds and assembles def. A nil store uses a fresh memory store; share
// one store between harnesses to test accounts across titles.
func New(t testing.TB, def title.Definition, store storage.Store, opts ...Option) *Harness {
	t.Helper()
	h := servicetest.New(t, def.Info, store)
	env := title.Env{Info: def.Info, Store: h.Store, Log: h.RT.Log,
		Getenv: func(string) (string, bool) { return "", false }}
	for _, opt := range opts {
		opt(&env)
	}
	svcs, err := def.Build(env)
	if err != nil {
		t.Fatalf("build %s: %v", def.Info.Slug, err)
	}
	rt, err := title.Assemble(h.RT, servicetest.Key(t), svcs)
	if err != nil {
		t.Fatalf("assemble %s: %v", def.Info.Slug, err)
	}
	return &Harness{Harness: h, Title: rt}
}

// Grant records a router sign-in handoff for ip and user.
func (h *Harness) Grant(ip, user string) {
	h.Locked(func() { h.Title.Router.Handoffs().GrantDefault(ip, user) })
}

// WaitLogin opens a wait-module session: handshake, handoff, 0x4d login.
func (h *Harness) WaitLogin(ip, user string) *servicetest.Client {
	h.T.Helper()
	h.Grant(ip, user)
	c := h.Connect(ip, servicetest.WaitPort)
	c.Handshake()
	c.Send(0x4d, gs.S(user))
	c.Expect(0x26, gs.B([]byte{0x4d}))
	return c
}

// LobbyLogin opens a lobby-server session (0xd2) after a handshake; a room
// ID as the second field logs in as that room's host.
func (h *Harness) LobbyLogin(ip, user string, extra ...gs.Value) *servicetest.Client {
	h.T.Helper()
	h.Grant(ip, user)
	c := h.Connect(ip, servicetest.WaitPort)
	c.Handshake()
	fields := append([]gs.Value{gs.S(user)}, extra...)
	c.Send(0xd2, fields...)
	c.Expect(0x26, gs.S("210"), gs.L(fields[1]))
	return c
}

// PlainLobbyLogin is LobbyLogin without the key exchange, as several of the
// original tests did.
func (h *Harness) PlainLobbyLogin(ip, user string, extra ...gs.Value) *servicetest.Client {
	h.T.Helper()
	h.Grant(ip, user)
	c := h.Connect(ip, servicetest.WaitPort)
	fields := append([]gs.Value{gs.S(user)}, extra...)
	c.Send(0xd2, fields...)
	c.Expect(0x26, gs.S("210"), gs.L(fields[1]))
	return c
}
