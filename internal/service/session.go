package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
)

// GS reply message types.
const (
	Success = 0x26
	Failure = 0x27
)

// MaxFrame is a GS connection's per-frame resource limit.
const MaxFrame = 65535

// Session is one router, launcher or wait-module TCP connection. Its fields
// and every service's per-session state are guarded by Runtime.Mu.
type Session struct {
	RT *Runtime
	// ID is a short connection identifier, logged as conn on every line.
	ID string
	// Log carries conn, ip and port, and user once the client identifies
	// itself (Identify, SetUser). See docs/logging.md.
	Log      *slog.Logger
	Peer     string // source IPv4 address
	PeerAddr string // ip:port
	// LocalPort is the accepting port; it differs from RT.WaitPort on the
	// launcher listener.
	LocalPort int

	// Account is the case-folded account a router or launcher login
	// verified on this connection ("" before login).
	Account string
	// User is the wait-module or lobby identity exactly as the game sent it
	// ("" before that login).
	User string

	clientKey, serverKey []byte
	values               map[any]any
	out                  *outbox
	closed               bool
	baseLog              *slog.Logger
	opened               time.Time
}

var connections atomic.Uint64

// NextConnID allocates a process-wide connection ID for logs (conn). Services
// with their own TCP listeners (chat) use it so IDs never collide.
func NextConnID() string { return strconv.FormatUint(connections.Add(1), 36) }

// Identify attaches the account name the client sent to every later log line
// of this session.
func (s *Session) Identify(name string) {
	if name != "" {
		s.Log = s.baseLog.With("user", name)
	}
}

// SetUser records the wait-module or lobby identity and logs it.
func (s *Session) SetUser(name string) {
	s.User = name
	s.Identify(name)
}

// OnLauncher reports a connection accepted on the launcher listener.
func (s *Session) OnLauncher() bool { return s.LocalPort != s.RT.WaitPort }

// SetCiphers installs the Blowfish keys negotiated by the router's key
// exchange; encrypted messages are decoded with either from then on.
func (s *Session) SetCiphers(client, server []byte) { s.clientKey, s.serverKey = client, server }

// HasCiphers reports a completed key exchange.
func (s *Session) HasCiphers() bool { return s.clientKey != nil && s.serverKey != nil }

// Key identifies one service's per-session state of type T.
type Key[T any] struct{ name string }

func NewKey[T any](name string) *Key[T] { return &Key[T]{name} }

// State returns the session's value for key, creating a zero value first.
func State[T any](s *Session, key *Key[T]) *T {
	if v, ok := s.values[key]; ok {
		return v.(*T)
	}
	v := new(T)
	s.values[key] = v
	return v
}

func frame(h gs.Header, fields []gs.Value) ([]byte, error) {
	encoded, err := gs.Encode(fields)
	if err != nil {
		return nil, err
	}
	payload, err := gs.XOREncrypt(encoded)
	if err != nil {
		return nil, err
	}
	h.Size = gs.HeaderSize + len(payload)
	raw, err := h.Encode()
	if err != nil {
		return nil, err
	}
	return append(raw, payload...), nil
}

func (s *Session) queue(raw []byte, kind string) bool {
	ok, overflow := s.out.push(raw)
	if overflow {
		s.Log.Warn("send backlog exceeded; disconnecting", "kind", kind, "limit", BacklogLimit)
	} else if !ok {
		s.Log.Debug("send skipped: connection already closed", "kind", kind)
	}
	return ok
}

// Reply sends fields addressed back to request with messageType (<0 keeps
// the request's type).
func (s *Session) Reply(request gs.Header, messageType int, fields ...gs.Value) error {
	raw, err := frame(gs.ResponseHeader(request, 0, messageType), fields)
	if err != nil {
		return err
	}
	s.queue(raw, "reply")
	return nil
}

// ReplyEmpty sends a body-less reply of the request's type.
func (s *Session) ReplyEmpty(request gs.Header) {
	raw, _ := gs.ResponseHeader(request, 0, -1).Encode()
	s.queue(raw, "reply")
}

// ReplyFrame encodes a reply without sending it (for replies a service
// must order around other output).
func (s *Session) ReplyFrame(request gs.Header, messageType int, fields ...gs.Value) ([]byte, error) {
	return frame(gs.ResponseHeader(request, 0, messageType), fields)
}

// Send queues an encoded frame.
func (s *Session) Send(raw []byte) { s.queue(raw, "reply") }

// Push sends an unsolicited message from module sender to module receiver.
func (s *Session) Push(messageType, sender, receiver int, fields []gs.Value, kind string) bool {
	raw, err := frame(gs.Header{Priority: 1, MessageType: messageType, Sender: sender, Receiver: receiver}, fields)
	if err != nil {
		s.Log.Warn("push not encoded", "kind", kind, "err", err)
		return false
	}
	return s.queue(raw, kind)
}

// Unlocked runs op with Runtime.Mu released, as Python awaited a thread.
// State read before the call may change while it runs.
func (s *Session) Unlocked(ctx context.Context, op func(context.Context) error) error {
	s.RT.Mu.Unlock()
	defer s.RT.Mu.Lock()
	return op(ctx)
}

// Storage runs an account operation unlocked and within the access
// policy's hashing slots.
func (s *Session) Storage(ctx context.Context, op func(context.Context) error) error {
	return s.Unlocked(ctx, func(ctx context.Context) error {
		if s.RT.Access != nil {
			release, err := s.RT.Access.HashSlot(ctx)
			if err != nil {
				return err
			}
			defer release()
		}
		return op(ctx)
	})
}

// AllowAuthentication applies the per-IP authentication rate limit.
func (s *Session) AllowAuthentication() bool {
	return s.RT.Access == nil || s.RT.Access.AllowAuthentication(s.Peer)
}

// Admit gates a new connection by source IP and returns its release.
type Admit func(ip string) (release func(), ok bool)

// Serve accepts connections until ctx ends or Accept fails, then closes the
// listener and its sessions and waits for them.
func (rt *Runtime) Serve(ctx context.Context, listener net.Listener, admit Admit) error {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(ctx, func() { listener.Close() })
	var wg sync.WaitGroup
	defer func() {
		stop()
		cancel()
		listener.Close()
		wg.Wait()
	}()
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return err
		}
		release := func() {}
		if admit != nil {
			r, ok := admit(hostOf(conn.RemoteAddr()))
			if !ok {
				conn.Close()
				continue
			}
			release = r
		}
		wg.Go(func() {
			defer release()
			rt.ServeConn(ctx, conn)
		})
	}
}

func hostOf(addr net.Addr) string {
	if tcp, ok := addr.(*net.TCPAddr); ok {
		if v4 := tcp.IP.To4(); v4 != nil {
			return v4.String()
		}
		return tcp.IP.String()
	}
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		return addr.String()
	}
	return host
}

func portOf(addr net.Addr) int {
	if tcp, ok := addr.(*net.TCPAddr); ok {
		return tcp.Port
	}
	_, port, _ := net.SplitHostPort(addr.String())
	n, _ := strconv.Atoi(port)
	return n
}

// ServeConn handles one connection until it closes.
func (rt *Runtime) ServeConn(ctx context.Context, conn net.Conn) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	out := newOutbox(conn)
	go out.run()
	s := &Session{
		RT: rt, ID: NextConnID(), Peer: hostOf(conn.RemoteAddr()),
		PeerAddr: conn.RemoteAddr().String(), LocalPort: portOf(conn.LocalAddr()), values: map[any]any{}, out: out,
		opened: time.Now(),
	}
	s.baseLog = rt.Log.With("conn", s.ID, "ip", s.Peer, "port", portOf(conn.RemoteAddr()))
	s.Log = s.baseLog
	listener := "router"
	if s.OnLauncher() {
		listener = "launcher"
	}
	rt.Mu.Lock()
	s.Log.Info("connection opened", "listener", listener, "local_port", s.LocalPort)
	for _, open := range rt.openers {
		open(s)
	}
	rt.Mu.Unlock()
	reason := "closed"
	for {
		conn.SetReadDeadline(time.Now().Add(rt.Timeout))
		header, payload, err := gs.ReadFrame(conn, MaxFrame)
		if err != nil {
			reason = errorKind(err)
			break
		}
		s.Log.Debug("frame", "type", fmt.Sprintf("0x%02x", header.MessageType),
			"property", header.Property, "size", header.Size, "sender", header.Sender, "receiver", header.Receiver)
		rt.Mu.Lock()
		keep, err := rt.receive(ctx, s, header, payload)
		rt.Mu.Unlock()
		if err != nil {
			reason = errorKind(err)
			s.Log.Info("message rejected", "type", fmt.Sprintf("0x%02x", header.MessageType), "reason", err.Error())
		}
		if !keep {
			break
		}
	}
	s.Log.Info("connection closed", "reason", reason, "duration_ms", time.Since(s.opened).Milliseconds())
	rt.Mu.Lock()
	s.closed = true
	for _, closer := range rt.closers {
		closer(s)
	}
	rt.Mu.Unlock()
	out.close()
	conn.Close()
}

// Closed reports a session whose connection has ended.
func (s *Session) Closed() bool { return s.closed }

func (rt *Runtime) receive(ctx context.Context, s *Session, h gs.Header, payload []byte) (bool, error) {
	if h.Property == 2 && s.HasCiphers() {
		for _, candidate := range []struct {
			name string
			key  []byte
		}{{"client", s.clientKey}, {"server", s.serverKey}} {
			plain, err := gs.DecryptPayload(candidate.key, payload)
			if err != nil {
				continue
			}
			fields, err := gs.Decode(plain)
			if err != nil {
				continue
			}
			s.Log.Debug("encrypted message", "type", fmt.Sprintf("0x%02x", h.MessageType),
				"key", candidate.name, "decoded_fields", len(fields))
			m := &Message{Header: h, Kind: Encrypted, Payload: payload, fields: fields, decoded: true}
			return rt.dispatch(ctx, s, m)
		}
		s.Log.Info("encrypted payload rejected with both key directions", "type", fmt.Sprintf("0x%02x", h.MessageType))
		return false, nil
	}
	if h.Property != 0 {
		s.Log.Info("unhandled message", "type", fmt.Sprintf("0x%02x", h.MessageType), "property", h.Property)
		return false, nil
	}
	return rt.dispatch(ctx, s, &Message{Header: h, Kind: Plain, Payload: payload})
}

func errorKind(err error) string {
	var ne net.Error
	switch {
	case errors.As(err, &ne) && ne.Timeout():
		return "Timeout"
	case errors.Is(err, game.ErrUnsupported):
		return "UnsupportedOperation"
	default:
		return err.Error()
	}
}
