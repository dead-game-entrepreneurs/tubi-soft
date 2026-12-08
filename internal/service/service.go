// Package service is the framework the Game Service services are built on.
//
// The original Ubisoft Game Service was a set of cooperating services: GSConnect
// (bootstrap), the Router, the wait module's friends and presence, the Lobby
// server, the Proxy (ladders), IRC chat and NAT discovery. Tubisoft keeps that
// shape. Each service lives in internal/service/<name>, registers handlers for
// the GS messages it owns, keeps its own state, and exposes a small Go API to
// the services that depend on it. A title (internal/games/<slug>) composes the
// services it uses and supplies their title-specific codecs.
//
// One game is one Runtime: its services, its sessions and one state lock. The
// Python service ran on a single asyncio thread; Go reproduces its ordering by
// holding Runtime.Mu while a message is handled and while timers and UDP
// services touch shared state, releasing it only around storage calls (where
// Python awaited) through Session.Unlocked and Session.Storage.
package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

// Access is the process-wide resource policy (internal/app.AccessPolicy).
type Access interface {
	AllowAuthentication(ip string) bool
	// HashSlot limits concurrent account (password hashing) operations.
	HashSlot(ctx context.Context) (release func(), err error)
}

// Runtime is one game's set of services and its shared state lock.
type Runtime struct {
	// Mu guards every service's state in this runtime.
	Mu    sync.Mutex
	Info  *game.Info
	Store storage.Store
	Log   *slog.Logger
	Now   func() time.Time
	// WaitHost and WaitPort are the advertised router address. Connections
	// accepted on another local port are launcher connections.
	WaitHost string
	WaitPort int
	// Access is optional (nil in many tests).
	Access Access
	// Timeout is a connection's idle limit.
	Timeout time.Duration

	handlers  map[route][]Handler
	closers   []func(*Session)
	openers   []func(*Session)
	listeners map[any][]any
}

// Kind distinguishes a message's transport form.
type Kind uint8

const (
	// Plain is a property-0 message with an XOR-transformed body (possibly
	// empty). Its fields decode lazily through Message.Fields.
	Plain Kind = iota
	// Encrypted is a property-2 message decrypted with the session's
	// Blowfish keys.
	Encrypted
)

type route struct {
	kind Kind
	typ  int
}

// Outcome is a handler's decision.
type Outcome uint8

const (
	// Pass lets the next handler registered for the message try it.
	Pass Outcome = iota
	// Keep marks the message handled; the connection stays open.
	Keep
	// Close marks the message handled and closes the connection.
	Close
)

// Handler handles one message on a session with Runtime.Mu held.
type Handler func(ctx context.Context, s *Session, m *Message) (Outcome, error)

// NewRuntime creates an empty runtime; services register into it.
func NewRuntime(info *game.Info, store storage.Store, log *slog.Logger) *Runtime {
	if log == nil {
		log = slog.Default()
	}
	return &Runtime{
		Info: info, Store: store, Log: log, Now: time.Now, Timeout: 300 * time.Second,
		handlers: map[route][]Handler{}, listeners: map[any][]any{},
	}
}

// Handle registers a handler for plain messages of one type. Handlers for the
// same type run in registration order until one does not Pass; services are
// registered in a fixed order (see internal/title) so overlapping message
// types keep the original precedence.
func (rt *Runtime) Handle(messageType int, h Handler) {
	r := route{Plain, messageType}
	rt.handlers[r] = append(rt.handlers[r], h)
}

// HandleEncrypted registers a handler for decrypted messages of one type.
func (rt *Runtime) HandleEncrypted(messageType int, h Handler) {
	r := route{Encrypted, messageType}
	rt.handlers[r] = append(rt.handlers[r], h)
}

// OnOpen registers a hook run (with Mu held) when a session starts.
func (rt *Runtime) OnOpen(fn func(*Session)) { rt.openers = append(rt.openers, fn) }

// OnClose registers a hook run (with Mu held) when a session ends, in
// registration order: services clean up in the order they were composed.
func (rt *Runtime) OnClose(fn func(*Session)) { rt.closers = append(rt.closers, fn) }

// ErrUnhandled closes a connection that sent a message no service took.
var ErrUnhandled = errors.New("unhandled message")

// dispatch runs a message through its handlers. keep=false closes the session.
func (rt *Runtime) dispatch(ctx context.Context, s *Session, m *Message) (bool, error) {
	for _, h := range rt.handlers[route{m.Kind, m.Header.MessageType}] {
		outcome, err := h(ctx, s, m)
		if err != nil {
			return false, err
		}
		switch outcome {
		case Keep:
			return true, nil
		case Close:
			return false, nil
		}
	}
	s.Log.Info("unhandled message", "peer", s.PeerAddr, "type", fmt.Sprintf("0x%02x", m.Header.MessageType),
		"encrypted", m.Kind == Encrypted)
	return false, nil
}

// Message is one received GS message.
type Message struct {
	Header  gs.Header
	Kind    Kind
	Payload []byte // raw body (XOR-transformed for Plain)

	fields  []gs.Value
	decoded bool
	err     error
}

// Empty reports a body-less message.
func (m *Message) Empty() bool { return len(m.Payload) == 0 }

// Route reports the header's sender and receiver module IDs.
func (m *Message) Route() (sender, receiver int) { return m.Header.Sender, m.Header.Receiver }

// Fields decodes the body once. Encrypted messages arrive decoded.
func (m *Message) Fields() ([]gs.Value, error) {
	if !m.decoded {
		m.decoded = true
		plain, err := gs.XORDecrypt(m.Payload)
		if err == nil {
			m.fields, err = gs.Decode(plain)
		}
		m.err = err
	}
	return m.fields, m.err
}

// Topic is a typed event channel within one runtime. Subscribers run
// synchronously, in subscription order, with Mu held.
type Topic[T any] struct{ name string }

func NewTopic[T any](name string) *Topic[T] { return &Topic[T]{name} }

// Subscribe adds fn and returns its unsubscription.
func Subscribe[T any](rt *Runtime, t *Topic[T], fn func(T)) func() {
	entry := &fn
	rt.listeners[t] = append(rt.listeners[t], entry)
	return func() {
		list := rt.listeners[t]
		for i, v := range list {
			if v == any(entry) {
				rt.listeners[t] = append(list[:i:i], list[i+1:]...)
				return
			}
		}
	}
}

// Publish delivers an event to the topic's current subscribers.
func Publish[T any](rt *Runtime, t *Topic[T], event T) {
	for _, entry := range append([]any(nil), rt.listeners[t]...) {
		(*entry.(*func(T)))(event)
	}
}
