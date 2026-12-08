// Package servicetest runs one game runtime's services in-process for
// protocol tests: real RSA/Blowfish key exchange and GS framing over
// in-memory connections with chosen source addresses, backed by the memory
// store. Tests compose the services they need into Harness.RT.
package servicetest

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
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

// Key is one 512-bit key shared by every test in the process (router key and
// client key alike).
func Key(t testing.TB) *gs.PrivateKey {
	keyOnce.Do(func() { key, keyErr = gs.GenerateKey(rand.Reader, gs.RouterKeyBits) })
	if keyErr != nil {
		t.Fatal(keyErr)
	}
	return key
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

// Harness is one game runtime without network listeners.
type Harness struct {
	T      testing.TB
	RT     *service.Runtime
	Store  storage.Store
	Clock  *Clock
	ctx    context.Context
	cancel context.CancelFunc
}

// New builds an empty runtime for info; register services into h.RT before
// connecting clients. A nil store uses a fresh memory store.
func New(t testing.TB, info game.Info, store storage.Store) *Harness {
	t.Helper()
	clock := &Clock{now: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)}
	if store == nil {
		store = storage.NewMemory()
	}
	rt := service.NewRuntime(&info, store, nil)
	rt.Now = clock.Now
	rt.WaitHost, rt.WaitPort = WaitHost, WaitPort
	rt.Timeout = 30 * time.Second
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return &Harness{T: t, RT: rt, Store: store, Clock: clock, ctx: ctx, cancel: cancel}
}

// Locked runs fn with the runtime's state lock held.
func (h *Harness) Locked(fn func()) {
	h.RT.Mu.Lock()
	defer h.RT.Mu.Unlock()
	fn()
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

// pipe returns the server end (from ip to localPort) and the client end of
// an in-memory connection.
func pipe(ip string, localPort int) (server, client net.Conn) {
	nextPort.Lock()
	nextPort.n++
	port := nextPort.n
	nextPort.Unlock()
	server, client = net.Pipe()
	return addrConn{server,
		&net.TCPAddr{IP: net.ParseIP(WaitHost), Port: localPort},
		&net.TCPAddr{IP: net.ParseIP(ip), Port: port}}, client
}

// Connect opens a connection from ip to the router (localPort WaitPort) or
// launcher (LauncherPort) listener. Cleanup stops it and waits for its close hooks.
func (h *Harness) Connect(ip string, localPort int) *Client {
	conn, client := pipe(ip, localPort)
	done := make(chan struct{})
	go func() {
		h.RT.ServeConn(h.ctx, conn)
		close(done)
	}()
	c := &Client{T: h.T, Conn: client, Key: []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}, Sender: 1, Receiver: 2, Done: done}
	h.T.Cleanup(func() {
		h.cancel()
		client.Close()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			h.T.Errorf("session from %s did not finish", ip)
		}
	})
	return c
}

// Listener is an in-memory net.Listener: Dial queues a connection for
// Accept, and Fail makes the next Accept return an error.
type Listener struct {
	conns  chan net.Conn
	fail   chan error
	closed chan struct{}
	once   sync.Once
}

func NewListener() *Listener {
	return &Listener{conns: make(chan net.Conn, 16), fail: make(chan error, 1), closed: make(chan struct{})}
}

// Dial queues a connection from ip to localPort and returns its client end.
func (l *Listener) Dial(ip string, localPort int) net.Conn {
	server, client := pipe(ip, localPort)
	l.conns <- server
	return client
}

// Fail makes a pending or the next Accept return err.
func (l *Listener) Fail(err error) { l.fail <- err }

func (l *Listener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case err := <-l.fail:
		return nil, err
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *Listener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

// Closed is closed once Close has been called.
func (l *Listener) Closed() <-chan struct{} { return l.closed }

func (l *Listener) Addr() net.Addr { return &net.TCPAddr{IP: net.ParseIP(WaitHost), Port: WaitPort} }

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

// ReceiveAll reads frames until the server closes the connection cleanly
// between frames; a timeout, truncated or malformed frame fails the test.
func (c *Client) ReceiveAll() ([]gs.Header, [][]gs.Value) {
	c.T.Helper()
	var headers []gs.Header
	var replies [][]gs.Value
	for {
		h, fields, err := c.TryReceive(3 * time.Second)
		if errors.Is(err, io.EOF) {
			return headers, replies
		}
		if err != nil {
			c.T.Fatalf("after %d frames: %v", len(replies), err)
		}
		headers = append(headers, h)
		replies = append(replies, fields)
	}
}

// ExpectSilence asserts the connection stays open with nothing arriving
// within d.
func (c *Client) ExpectSilence(d time.Duration) {
	c.T.Helper()
	c.Conn.SetReadDeadline(time.Now().Add(d))
	buf := make([]byte, 1)
	n, err := c.Conn.Read(buf)
	var ne net.Error
	switch {
	case n > 0:
		c.Conn.SetReadDeadline(time.Now().Add(time.Second))
		h, body, err := gs.ReadFrame(io.MultiReader(bytes.NewReader(buf), c.Conn), gs.MaxFrameSize)
		c.T.Fatalf("unexpected frame type 0x%02x (%d body bytes, %v)", h.MessageType, len(body), err)
	case errors.As(err, &ne) && ne.Timeout():
	default:
		c.T.Fatalf("expected silence, got %v", err)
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
