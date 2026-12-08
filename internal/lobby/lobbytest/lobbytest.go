// Package lobbytest runs a game's router in-process for protocol tests: real
// RSA/Blowfish key exchange and GS framing over in-memory connections with
// chosen source addresses, backed by the memory store.
package lobbytest

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/rooms"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/srp"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

const (
	WaitHost     = "192.0.2.1"
	WaitPort     = 30000
	LauncherPort = 30001
)

var (
	keyOnce sync.Once
	key     *gs.PrivateKey
	keyErr  error
)

// Key is one router key shared by every test in the process.
func Key(t testing.TB) *gs.PrivateKey {
	keyOnce.Do(func() { key, keyErr = gs.GenerateKey(rand.Reader, gs.RouterKeyBits) })
	if keyErr != nil {
		t.Fatal(keyErr)
	}
	return key
}

// Harness is one game runtime's router without network listeners.
type Harness struct {
	T       testing.TB
	Profile game.Profile
	State   *rooms.State
	Store   storage.Store
	Server  *lobby.Server
	Config  lobby.Config
	ctx     context.Context
	clock   *Clock
}

// Clock is a settable time source.
type Clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// New builds a harness. configure may adjust the router configuration (for
// example to add a HostProbe, Relay or proxy hooks) before the server starts.
func New(t testing.TB, profile game.Profile, store storage.Store, configure func(*lobby.Config)) *Harness {
	t.Helper()
	clock := &Clock{now: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)}
	state := rooms.NewState(clock.Now)
	if store == nil {
		store = storage.NewMemory()
	}
	cfg := lobby.Config{
		Profile: profile, State: state, Key: Key(t), Store: store,
		WaitHost: WaitHost, WaitPort: WaitPort, Timeout: 30 * time.Second, Now: clock.Now,
	}
	if configure != nil {
		configure(&cfg)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return &Harness{T: t, Profile: profile, State: state, Store: store, Server: lobby.New(cfg), Config: cfg, ctx: ctx, clock: clock}
}

func (h *Harness) Clock() *Clock { return h.clock }

// Locked runs fn with the game state lock held.
func (h *Harness) Locked(fn func(*rooms.State)) {
	h.State.Mu.Lock()
	defer h.State.Mu.Unlock()
	fn(h.State)
}

type addrConn struct {
	net.Conn
	local, remote net.Addr
}

func (c addrConn) LocalAddr() net.Addr  { return c.local }
func (c addrConn) RemoteAddr() net.Addr { return c.remote }

var nextPort = struct {
	sync.Mutex
	n int
}{n: 40000}

// Connect opens a connection from ip to the router (localPort WaitPort) or
// launcher (LauncherPort) listener.
func (h *Harness) Connect(ip string, localPort int) *Client {
	nextPort.Lock()
	nextPort.n++
	port := nextPort.n
	nextPort.Unlock()
	server, client := net.Pipe()
	conn := addrConn{server,
		&net.TCPAddr{IP: net.ParseIP(WaitHost), Port: localPort},
		&net.TCPAddr{IP: net.ParseIP(ip), Port: port}}
	done := make(chan struct{})
	go func() {
		h.Server.ServeConn(h.ctx, conn)
		close(done)
	}()
	c := &Client{T: h.T, Conn: client, Key: []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}, Sender: 1, Receiver: 2, Done: done}
	h.T.Cleanup(func() { client.Close() })
	return c
}

// Client is a test GS client.
type Client struct {
	T                testing.TB
	Conn             net.Conn
	Key              []byte
	Sender, Receiver int
	Done             chan struct{}
	private          *gs.PrivateKey
}

func (c *Client) frame(kind, property int, body []byte) []byte {
	raw, err := gs.Header{Size: gs.HeaderSize + len(body), Property: property, Priority: 1, MessageType: kind,
		Sender: c.Sender, Receiver: c.Receiver}.Encode()
	if err != nil {
		c.T.Fatal(err)
	}
	return append(raw, body...)
}

// Send writes a plain (XOR) message; nil fields send an empty body.
func (c *Client) Send(kind int, fields ...gs.Value) {
	c.T.Helper()
	var body []byte
	if fields != nil {
		encoded, err := gs.Encode(fields)
		if err != nil {
			c.T.Fatal(err)
		}
		if body, err = gs.XOREncrypt(encoded); err != nil {
			c.T.Fatal(err)
		}
	}
	c.write(c.frame(kind, 0, body))
}

// SendEmpty writes a message with no body.
func (c *Client) SendEmpty(kind int) { c.write(c.frame(kind, 0, nil)) }

// TrySend writes a plain message, returning the write error instead of
// failing: for frames a client queues after one the server rejects.
func (c *Client) TrySend(kind int, fields ...gs.Value) error {
	encoded, err := gs.Encode(fields)
	if err != nil {
		return err
	}
	body, err := gs.XOREncrypt(encoded)
	if err != nil {
		return err
	}
	c.Conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
	_, err = c.Conn.Write(c.frame(kind, 0, body))
	return err
}

// SendRaw writes bytes as they are (for example a header alone).
func (c *Client) SendRaw(raw []byte) { c.write(raw) }

// SendEncrypted writes a Blowfish-encrypted message.
func (c *Client) SendEncrypted(kind int, fields ...gs.Value) {
	c.T.Helper()
	encoded, err := gs.Encode(fields)
	if err != nil {
		c.T.Fatal(err)
	}
	body, err := gs.EncryptPayload(c.Key, encoded)
	if err != nil {
		c.T.Fatal(err)
	}
	c.write(c.frame(kind, 2, body))
}

func (c *Client) write(frame []byte) {
	c.T.Helper()
	c.Conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
	if _, err := c.Conn.Write(frame); err != nil {
		c.T.Fatalf("write: %v", err)
	}
}

// Receive reads one frame and decodes its XOR body.
func (c *Client) Receive() (gs.Header, []gs.Value) {
	c.T.Helper()
	h, fields, err := c.TryReceive(3 * time.Second)
	if err != nil {
		c.T.Fatalf("receive: %v", err)
	}
	return h, fields
}

func (c *Client) TryReceive(timeout time.Duration) (gs.Header, []gs.Value, error) {
	c.Conn.SetReadDeadline(time.Now().Add(timeout))
	h, body, err := gs.ReadFrame(c.Conn, gs.MaxFrameSize)
	if err != nil {
		return h, nil, err
	}
	if len(body) == 0 {
		return h, nil, nil
	}
	plain, err := gs.XORDecrypt(body)
	if err != nil {
		return h, nil, err
	}
	fields, err := gs.Decode(plain)
	return h, fields, err
}

// ExpectClosed asserts the server closes the connection without replying.
func (c *Client) ExpectClosed() {
	c.T.Helper()
	c.Conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 1)
	n, err := c.Conn.Read(buf)
	if n != 0 || !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) {
		c.T.Fatalf("expected close, got %d bytes, %v", n, err)
	}
}

// ReceiveAll reads frames until the server closes the connection.
func (c *Client) ReceiveAll() ([]gs.Header, [][]gs.Value) {
	c.T.Helper()
	var headers []gs.Header
	var replies [][]gs.Value
	for {
		h, fields, err := c.TryReceive(3 * time.Second)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				c.T.Fatalf("connection stayed open after %d frames", len(replies))
			}
			return headers, replies
		}
		headers = append(headers, h)
		replies = append(replies, fields)
	}
}

// ExpectSilence asserts nothing arrives within d.
func (c *Client) ExpectSilence(d time.Duration) {
	c.T.Helper()
	if h, fields, err := c.TryReceive(d); err == nil {
		c.T.Fatalf("unexpected frame type 0x%02x %v", h.MessageType, Show(fields))
	}
}

// Close closes the client side and waits for the server to finish.
func (c *Client) Close() {
	c.Conn.Close()
	select {
	case <-c.Done:
	case <-time.After(3 * time.Second):
		c.T.Fatal("server connection did not finish")
	}
}

// Handshake performs the RSA/Blowfish key exchange with a 512-bit client key.
func (c *Client) Handshake() {
	c.T.Helper()
	c.private = Key(c.T)
	public, err := c.private.PublicKey.Encode()
	if err != nil {
		c.T.Fatal(err)
	}
	c.Send(0xdb, gs.S("1"), gs.L(gs.S("1"), gs.S(strconv.Itoa(len(public))), gs.B(public)))
	_, fields := c.Receive()
	server, err := gs.DecodePublicKey(fields[1].Items[2].Bytes)
	if err != nil {
		c.T.Fatal(err)
	}
	encrypted, err := server.EncryptPKCS1v15(rand.Reader, c.Key)
	if err != nil {
		c.T.Fatal(err)
	}
	c.Send(0xdb, gs.S("2"), gs.L(gs.S("1"), gs.S(strconv.Itoa(len(encrypted))), gs.B(encrypted)))
	_, fields = c.Receive()
	serverKey, err := c.private.DecryptPKCS1v15(fields[1].Items[2].Bytes)
	if err != nil || len(serverKey) != 16 {
		c.T.Fatalf("server cipher key: %v", err)
	}
}

// Show renders values compactly for failure messages.
func Show(values []gs.Value) string {
	out := "["
	for i, v := range values {
		if i > 0 {
			out += ", "
		}
		switch v.Kind {
		case gs.String:
			out += strconv.Quote(v.Text)
		case gs.Binary:
			out += "b" + strconv.Quote(string(v.Bytes))
		case gs.List:
			out += Show(v.Items)
		}
	}
	return out + "]"
}

// Expect asserts the next frame's message type and fields.
func (c *Client) Expect(kind int, want ...gs.Value) gs.Header {
	c.T.Helper()
	h, fields := c.Receive()
	if h.MessageType != kind || !gs.EqualValues(fields, want) {
		c.T.Fatalf("got 0x%02x %s, want 0x%02x %s", h.MessageType, Show(fields), kind, Show(want))
	}
	return h
}

// CreateAccount stores an account directly in the harness store.
func (h *Harness) CreateAccount(name, password string) {
	h.T.Helper()
	ok, err := h.Store.CreateAccount(context.Background(), name, password)
	if err != nil || !ok {
		h.T.Fatalf("create account %q: %v", name, err)
	}
}

// AddHandoff grants a pending sign-in handoff, as a router login would.
func (h *Harness) AddHandoff(ip, user string) {
	h.Locked(func(st *rooms.State) {
		st.Pending[rooms.Key{IP: ip, User: storage.Fold(user)}] = h.clock.Now().Add(rooms.HandoffDuration)
	})
}

// WaitLogin connects a wait-module session for user from ip: handshake,
// handoff and 0x4d login.
func (h *Harness) WaitLogin(ip, user string) *Client {
	h.T.Helper()
	h.AddHandoff(ip, user)
	c := h.Connect(ip, WaitPort)
	c.Handshake()
	c.Send(0x4d, gs.S(user))
	c.Expect(0x26, gs.B([]byte{0x4d}))
	return c
}

// PlainLobbyLogin connects a lobby-server session for user from ip without
// a key exchange (0xd2 is a plain message), logging in to parent lobby "1"
// with the discovery form [user, "1", "", "", ""].
func (h *Harness) PlainLobbyLogin(ip, user string) *Client {
	h.T.Helper()
	h.AddHandoff(ip, user)
	c := h.Connect(ip, WaitPort)
	c.Send(0xd2, gs.S(user), gs.S("1"), gs.S(""), gs.S(""), gs.S(""))
	c.Expect(0x26, gs.S("210"), gs.L(gs.S("1")))
	return c
}

// LobbyLogin connects a lobby-server session (0xd2) for user from ip; a
// non-empty room logs in as that room's host.
func (h *Harness) LobbyLogin(ip, user string, extra ...gs.Value) *Client {
	h.T.Helper()
	h.AddHandoff(ip, user)
	c := h.Connect(ip, WaitPort)
	c.Handshake()
	fields := append([]gs.Value{gs.S(user)}, extra...)
	c.Send(0xd2, fields...)
	c.Expect(0x26, gs.S("210"), gs.L(fields[1]))
	return c
}

// Datagram is a host UDP packet sent by an attached probe.
type Datagram struct {
	Packet []byte
	Peer   netip.AddrPort
}

// HostProbe is a real srp.Probe without a socket; its datagrams are recorded.
type HostProbe struct {
	*srp.Probe
	state *rooms.State
	mu    sync.Mutex
	sent  []Datagram
}

// AttachProbe gives the router configuration a recorded srp.Probe. Call it
// from New's configure function.
func AttachProbe(t testing.TB, cfg *lobby.Config) *HostProbe {
	p := &HostProbe{Probe: srp.New(cfg.State, cfg.Profile, cfg.Log), state: cfg.State}
	cfg.State.Mu.Lock()
	detach := p.Attach(func(packet []byte, peer netip.AddrPort) {
		p.mu.Lock()
		p.sent = append(p.sent, Datagram{append([]byte(nil), packet...), peer})
		p.mu.Unlock()
	})
	cfg.State.Mu.Unlock()
	t.Cleanup(func() {
		cfg.State.Mu.Lock()
		detach()
		cfg.State.Mu.Unlock()
	})
	cfg.Probe = p.Probe
	return p
}

// AddHostSession installs an established host session for room.
func (p *HostProbe) AddHostSession(peer netip.AddrPort, signature, seed, nextSegment uint16, room *game.Room) {
	p.state.Mu.Lock()
	defer p.state.Mu.Unlock()
	p.Probe.AddHostSession(peer, signature, seed, nextSegment, room)
}

// HasSession reports whether peer still has a host session.
func (p *HostProbe) HasSession(peer netip.AddrPort) bool {
	p.state.Mu.Lock()
	defer p.state.Mu.Unlock()
	return p.Probe.HasSession(peer)
}

// Sent returns the recorded datagrams.
func (p *HostProbe) Sent() []Datagram {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]Datagram(nil), p.sent...)
}
