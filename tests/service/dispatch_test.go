package service_test

// Dispatch precedence and outcomes, encrypted routing and session hooks of
// service.Runtime (the named tests state each rule).

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/servicetest"
)

const peer = "192.0.2.3"

type trace struct {
	mu    sync.Mutex
	calls []string
}

func (tr *trace) add(name string) {
	tr.mu.Lock()
	tr.calls = append(tr.calls, name)
	tr.mu.Unlock()
}

func (tr *trace) get() []string {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return append([]string(nil), tr.calls...)
}

// handler records its name, replies with it unless it passes, and returns
// outcome.
func handler(tr *trace, name string, outcome service.Outcome) service.Handler {
	return func(_ context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
		tr.add(name)
		if outcome != service.Pass {
			if err := s.Reply(m.Header, service.Success, gs.S(name)); err != nil {
				return service.Close, err
			}
		}
		return outcome, nil
	}
}

// receive reads one notification or fails naming what did not arrive.
func receive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(3 * time.Second):
		require.FailNow(t, what+" did not arrive")
		var zero T
		return zero
	}
}

func newHarness(t *testing.T) *servicetest.Harness {
	return servicetest.New(t, game.Info{Slug: "dispatch", Product: "DISPATCH"}, nil)
}

func TestHandlersRunInRegistrationOrderUntilOneHandles(t *testing.T) {
	h := newHarness(t)
	tr := &trace{}
	h.RT.Handle(0x10, handler(tr, "first", service.Pass))
	h.RT.Handle(0x10, handler(tr, "second", service.Keep))
	h.RT.Handle(0x10, handler(tr, "third", service.Keep))
	c := h.Connect(peer, servicetest.WaitPort)
	for range 2 {
		c.SendEmpty(0x10)
		c.Expect(service.Success, gs.S("second"))
	}
	c.Close()
	require.Equal(t, []string{"first", "second", "first", "second"}, tr.get())
}

func TestCloseOutcomeSendsQueuedRepliesThenCloses(t *testing.T) {
	h := newHarness(t)
	tr := &trace{}
	h.RT.Handle(0x10, handler(tr, "closing", service.Close))
	h.RT.Handle(0x10, handler(tr, "later", service.Keep))
	closed := make(chan string, 2)
	h.RT.OnClose(func(*service.Session) { closed <- "first" })
	h.RT.OnClose(func(*service.Session) { closed <- "second" })
	c := h.Connect(peer, servicetest.WaitPort)
	c.SendEmpty(0x10)
	c.Expect(service.Success, gs.S("closing"))
	c.ExpectClosed()
	receive(t, c.Done, "session end")
	// The hooks ran before the session ended: both are already buffered.
	close(closed)
	var hooks []string
	for name := range closed {
		hooks = append(hooks, name)
	}
	require.Equal(t, []string{"first", "second"}, hooks, "close hooks")
	require.Equal(t, []string{"closing"}, tr.get())
}

func TestUnhandledMessagesClose(t *testing.T) {
	for name, register := range map[string]func(*service.Runtime, *trace){
		"no handler":  func(*service.Runtime, *trace) {},
		"all pass":    func(rt *service.Runtime, tr *trace) { rt.Handle(0x10, handler(tr, "pass", service.Pass)) },
		"other types": func(rt *service.Runtime, tr *trace) { rt.Handle(0x11, handler(tr, "other", service.Keep)) },
		"encrypted only": func(rt *service.Runtime, tr *trace) {
			rt.HandleEncrypted(0x10, handler(tr, "encrypted", service.Keep))
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			tr := &trace{}
			register(h.RT, tr)
			c := h.Connect(peer, servicetest.WaitPort)
			c.Send(0x10, gs.S("body"))
			c.ExpectClosed()
			for _, call := range tr.get() {
				require.Equal(t, "pass", call, "calls %v", tr.get())
			}
		})
	}
}

func TestHandlerErrorCloses(t *testing.T) {
	h := newHarness(t)
	tr := &trace{}
	h.RT.Handle(0x10, func(_ context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
		return service.Keep, errors.New("rejected")
	})
	h.RT.Handle(0x10, handler(tr, "later", service.Keep))
	c := h.Connect(peer, servicetest.WaitPort)
	c.SendEmpty(0x10)
	c.ExpectClosed()
	require.Empty(t, tr.get())
}

// keyExchange installs the test client's fixed key in both directions'
// first slot without RSA: enough to exercise encrypted routing.
func keyExchange(_ context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
	s.SetCiphers([]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}, make([]byte, 16))
	s.ReplyEmpty(m.Header)
	return service.Keep, nil
}

func TestEncryptedMessagesRouteSeparatelyAfterKeyExchange(t *testing.T) {
	h := newHarness(t)
	tr := &trace{}
	var got []gs.Value
	h.RT.Handle(0xdb, keyExchange)
	h.RT.Handle(0x20, handler(tr, "plain", service.Keep))
	h.RT.HandleEncrypted(0x20, func(_ context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
		tr.add("encrypted")
		assert.Equal(t, service.Encrypted, m.Kind, "encrypted handler got a plain message")
		got, _ = m.Fields()
		s.ReplyEmpty(m.Header)
		return service.Keep, nil
	})

	// Before a key exchange an encrypted message is not dispatched at all.
	early := h.Connect(peer, servicetest.WaitPort)
	early.SendEncrypted(0x20, gs.S("early"))
	early.ExpectClosed()
	require.Empty(t, tr.get())

	c := h.Connect(peer, servicetest.WaitPort)
	c.SendEmpty(0xdb)
	c.Expect(0xdb)
	c.SendEncrypted(0x20, gs.S("secret"), gs.B([]byte{1}))
	c.Expect(0x20)
	require.True(t, gs.EqualValues(got, []gs.Value{gs.S("secret"), gs.B([]byte{1})}), "decoded %s", servicetest.Show(got))
	c.Send(0x20, gs.S("plain"))
	c.Expect(service.Success, gs.S("plain"))
	// A payload neither key decrypts closes the connection.
	other := c.Key
	c.Key = []byte("0123456789abcdef")
	c.SendEncrypted(0x20, gs.S("garbled"))
	c.ExpectClosed()
	c.Key = other
	require.Equal(t, []string{"encrypted", "plain"}, tr.get())
}

func TestOtherPropertiesAreUnhandled(t *testing.T) {
	h := newHarness(t)
	tr := &trace{}
	h.RT.Handle(0x10, handler(tr, "plain", service.Keep))
	c := h.Connect(peer, servicetest.WaitPort)
	raw, err := gs.Header{Size: gs.HeaderSize, Property: 1, Priority: 1, MessageType: 0x10, Sender: 1, Receiver: 2}.Encode()
	require.NoError(t, err)
	c.SendRaw(raw)
	c.ExpectClosed()
	require.Empty(t, tr.get())
}

func TestSessionStateIsPerSessionAndHooksSeeIt(t *testing.T) {
	h := newHarness(t)
	key := service.NewKey[int]("counter")
	opened := make(chan *service.Session, 2)
	h.RT.OnOpen(func(s *service.Session) { *service.State(s, key) = 10; opened <- s })
	h.RT.Handle(0x10, func(_ context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
		n := service.State(s, key)
		*n++
		return service.Keep, s.Reply(m.Header, service.Success, gs.S(strings.Repeat("x", *n-10)))
	})
	a := h.Connect(peer, servicetest.WaitPort)
	b := h.Connect(peer, servicetest.WaitPort)
	receive(t, opened, "first open hook")
	receive(t, opened, "second open hook")
	a.SendEmpty(0x10)
	a.Expect(service.Success, gs.S("x"))
	a.SendEmpty(0x10)
	a.Expect(service.Success, gs.S("xx"))
	b.SendEmpty(0x10)
	b.Expect(service.Success, gs.S("x"))
}

// From tests/test_service.py: the router rejects an oversized frame from its
// header, before waiting for the body.
func TestFrameLimitRejectsLengthBeforeReadingBody(t *testing.T) {
	raw, err := gs.Header{Size: 70000, Priority: 1, MessageType: 0xdb, Sender: 8, Receiver: 2}.Encode()
	require.NoError(t, err)
	_, _, err = gs.ReadFrame(strings.NewReader(string(raw)), service.MaxFrame)
	require.ErrorContains(t, err, "limit")
	h := newHarness(t)
	h.RT.Handle(0xdb, keyExchange)
	c := h.Connect(peer, servicetest.WaitPort)
	c.SendRaw(raw)
	c.ExpectClosed()
}
