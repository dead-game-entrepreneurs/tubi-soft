// Package lobby is the GS router, launcher and wait-module service of one game
// runtime (the Python service's router.py): key exchange, accounts, sign-in
// handoffs, friends, the parent lobby, rooms and proxy queries.
package lobby

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/rooms"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

// NotificationBacklogLimit bounds a connection's unsent bytes. A recipient
// that stops reading is disconnected instead of growing the process.
const NotificationBacklogLimit = 256 * 1024

// MaxFrame is the router's per-frame resource limit.
const MaxFrame = 65535

// Access is the shared resource policy (internal/app.AccessPolicy).
type Access interface {
	AllowAuthentication(ip string) bool
	// HashSlot limits concurrent account operations.
	HashSlot(ctx context.Context) (release func(), err error)
}

// HostProbe is the XIII-style reliable UDP host channel (internal/srp).
// Both methods are called with the state lock held.
type HostProbe interface {
	MemberInfo(room *game.Room, username, ip string, info []byte, isNew bool) (bool, error)
	NotifyHost(room *game.Room, events [][]gs.Value) bool
}

// Relay is the optional 187 UDP relay. Methods are called with the state lock
// held. A Confirm or Room error closes the requesting connection, as the
// relay's ValueError did in router.py.
type Relay interface {
	MemberEvent(event []gs.Value, viewer string) []gs.Value
	MembershipChanged(member *game.LobbyMember)
	Confirm(member *game.LobbyMember, info []byte) ([]byte, error)
	Room(room *game.Room) error
}

// ProxyDirectory answers service lookup/selection on one connection.
type ProxyDirectory interface {
	Reply(fields []gs.Value) ([]gs.Value, error)
}

// ProxyHandoffs are the per-title proxy tickets (internal/proxy.Handoffs),
// used with the state lock held.
type ProxyHandoffs interface {
	AuthorizeLogin(peer, username, version string) error
	ConsumeLogin(peer, username, version string) bool
	Issue(peer, username string) (string, error)
	Redeem(peer, ticket string) (string, bool)
}

// Config wires one game runtime's router.
type Config struct {
	Profile game.Profile
	State   *rooms.State
	Key     *gs.PrivateKey
	Store   storage.Accounts
	// WaitHost and WaitPort are the advertised router address; connections
	// accepted on another local port are launcher connections.
	WaitHost string
	WaitPort int
	Timeout  time.Duration
	Access   Access
	Probe    HostProbe
	Relay    Relay
	Handoffs ProxyHandoffs
	// NewDirectory creates a connection's proxy directory.
	NewDirectory func() ProxyDirectory
	// QueryReply answers a proxy query on the proxy route.
	QueryReply func(ctx context.Context, fields []gs.Value, username string) ([]gs.Value, error)
	Log        *slog.Logger
	Now        func() time.Time
}

type Server struct{ cfg Config }

func New(cfg Config) *Server {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 300 * time.Second
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	return &Server{cfg: cfg}
}

// Serve accepts connections until ctx ends. admit, when non-nil, gates each
// connection by source IP and returns its release.
func (s *Server) Serve(ctx context.Context, listener net.Listener, admit func(ip string) (func(), bool)) error {
	go func() {
		<-ctx.Done()
		listener.Close()
	}()
	var wg sync.WaitGroup
	defer wg.Wait()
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
		ip := hostOf(conn.RemoteAddr())
		release := func() {}
		if admit != nil {
			r, ok := admit(ip)
			if !ok {
				conn.Close()
				continue
			}
			release = r
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer release()
			s.ServeConn(ctx, conn)
		}()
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

// ServeConn handles one router, launcher or wait-module connection.
func (s *Server) ServeConn(ctx context.Context, conn net.Conn) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		<-ctx.Done()
		conn.Close()
	}()
	out := newOutbox(conn)
	go out.run()
	sess := newSession(s, conn, out)
	st := s.cfg.State
	st.Mu.Lock()
	sess.start()
	st.Mu.Unlock()
	reason := "closed"
	for {
		conn.SetReadDeadline(time.Now().Add(s.cfg.Timeout))
		header, payload, err := gs.ReadFrame(conn, MaxFrame)
		if err != nil {
			reason = errorKind(err)
			break
		}
		sess.logFrame(header)
		st.Mu.Lock()
		keep, err := sess.handle(ctx, header, payload)
		st.Mu.Unlock()
		if err != nil {
			reason = errorKind(err)
			sess.log.Info("plain message rejected", "game", sess.info.Slug, "peer", sess.peerAddr, "reason", err.Error())
		}
		if !keep {
			break
		}
	}
	sess.log.Info("closed", "peer", sess.peerAddr, "reason", reason)
	st.Mu.Lock()
	sess.finish()
	st.Mu.Unlock()
	out.close()
	conn.Close()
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

// outbox is a connection's ordered, bounded send queue. Pushes never block,
// so they are safe with the state lock held.
type outbox struct {
	conn   net.Conn
	mu     sync.Mutex
	cond   *sync.Cond
	frames [][]byte
	size   int
	closed bool
}

func newOutbox(conn net.Conn) *outbox {
	o := &outbox{conn: conn}
	o.cond = sync.NewCond(&o.mu)
	return o
}

// push queues a frame. It reports false when the connection is closed; a
// recipient whose backlog would exceed the limit is disconnected.
func (o *outbox) push(frame []byte) (ok, overflow bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return false, false
	}
	if o.size+len(frame) > NotificationBacklogLimit {
		o.closed = true
		o.frames = nil
		o.cond.Broadcast()
		o.conn.Close()
		return false, true
	}
	o.frames = append(o.frames, frame)
	o.size += len(frame)
	o.cond.Signal()
	return true, false
}

func (o *outbox) run() {
	for {
		o.mu.Lock()
		for len(o.frames) == 0 && !o.closed {
			o.cond.Wait()
		}
		if len(o.frames) == 0 {
			o.mu.Unlock()
			return
		}
		batch := o.frames
		o.frames = nil
		o.mu.Unlock()
		for _, frame := range batch {
			o.conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
			if _, err := o.conn.Write(frame); err != nil {
				o.mu.Lock()
				o.closed = true
				o.frames = nil
				o.size = 0
				o.mu.Unlock()
				o.conn.Close()
				return
			}
			o.mu.Lock()
			o.size -= len(frame)
			o.mu.Unlock()
		}
	}
}

// close flushes queued frames, then stops the writer.
func (o *outbox) close() {
	o.mu.Lock()
	o.closed = true
	o.cond.Broadcast()
	o.mu.Unlock()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		o.mu.Lock()
		empty := len(o.frames) == 0 && o.size == 0
		o.mu.Unlock()
		if empty {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}
