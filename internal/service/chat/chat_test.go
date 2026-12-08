package chat_test

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/chat"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/friends"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/servicetest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

// sdkVersion is Earned in Blood's SDK version, sent in the USER line.
const sdkVersion = "BIAEIBPS2US1.0"

// chatID is Earned in Blood's IRCID (eib.ChatID): "p" and eight base-32
// characters of the folded name's SHA-256.
func chatID(name string) string {
	digest := sha256.Sum256([]byte(storage.Fold(name)))
	return "p" + strings.ToLower(base32.StdEncoding.EncodeToString(digest[:5]))
}

// harness is a runtime with the friends service (Earned in Blood's options)
// and a stand-in for the router's wait-module login: 0x4d [name] sets the
// session's identity.
func harness(t *testing.T, access chat.Access) (*servicetest.Harness, *chat.Server) {
	t.Helper()
	h := servicetest.New(t, game.Info{Slug: "eib", Product: "EIBPS2"}, nil)
	h.RT.Handle(0x4d, func(_ context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
		fields, err := m.Fields()
		if err != nil || len(fields) != 1 || !fields[0].IsString() {
			return service.Close, err
		}
		s.User = fields[0].Text
		return service.Keep, s.Reply(m.Header, service.Success, gs.B([]byte{0x4d}))
	})
	f := friends.New(h.RT, friends.Options{Full: true, PlayerInfoID: chatID}, nil)
	return h, chat.New(h.RT, f, access)
}

// waitLogin signs user in to the wait module from ip.
func waitLogin(h *servicetest.Harness, ip, user string) *servicetest.Client {
	h.T.Helper()
	c := h.Connect(ip, servicetest.WaitPort)
	c.Send(0x4d, gs.S(user))
	c.Expect(0x26, gs.B([]byte{0x4d}))
	return c
}

// chatPacket is the client's own packet (0x005e03b0): one CRLF line, no NUL.
func chatPacket(t *testing.T, line string) []byte {
	t.Helper()
	payload, err := gs.EncryptPayload(chat.Key, []byte(line+"\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	return append(binary.BigEndian.AppendUint16(nil, uint16(len(payload))), payload...)
}

func TestPacketsUseTheFixedBlowfishKeyAndALengthPrefix(t *testing.T) {
	packet := chat.EncodePacket(":tubisoft 001 pabc :Welcome")
	if int(binary.BigEndian.Uint16(packet)) != len(packet)-2 || (len(packet)-4)%8 != 0 {
		t.Fatalf("packet length %d", len(packet))
	}
	if lines, err := chat.DecodePayload(packet[2:]); err != nil || !slices.Equal(lines, []string{":tubisoft 001 pabc :Welcome"}) {
		t.Fatalf("decoded %q %v", lines, err)
	}
	if lines, err := chat.DecodePayload(chatPacket(t, "NICK :pabc")[2:]); err != nil || !slices.Equal(lines, []string{"NICK :pabc"}) {
		t.Fatalf("client packet %q %v", lines, err)
	}
	// IRCSendPrivateMessage's text keeps its colons and percent signs.
	if command, params := chat.Parse("PRIVMSG pabc :A%1%1%0%0%x%y"); command != "PRIVMSG" || !slices.Equal(params, []string{"pabc", "A%1%1%0%0%x%y"}) {
		t.Fatalf("parse %s %q", command, params)
	}
	if command, params := chat.Parse(":n!u@h USER BIAEIBPS2US1.0 +i 0 :Name"); command != "USER" ||
		!slices.Equal(params, []string{"BIAEIBPS2US1.0", "+i", "0", "Name"}) {
		t.Fatalf("parse %s %q", command, params)
	}
	if command, params := chat.Parse("   "); command != "" || params != nil {
		t.Fatalf("empty parse %s %q", command, params)
	}
	// The server line is cut to 510 bytes before CRLF and the NUL.
	long := chat.EncodePacket(strings.Repeat("x", 600))
	if lines, _ := chat.DecodePayload(long[2:]); len(lines) != 1 || len(lines[0]) != chat.MaxLine || len(long)-2 > chat.MaxPacket+8 {
		t.Fatalf("long line %d", len(long))
	}
}

type addrConn struct {
	net.Conn
	remote net.Addr
}

func (c addrConn) RemoteAddr() net.Addr { return c.remote }

type chatClient struct {
	t    *testing.T
	conn net.Conn
}

// dial opens a chat connection from ip to srv.
func dial(t *testing.T, srv *chat.Server, ip string) *chatClient {
	t.Helper()
	server, client := net.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		srv.ServeConn(ctx, addrConn{server, &net.TCPAddr{IP: net.ParseIP(ip), Port: 50000}})
		close(done)
	}()
	t.Cleanup(func() {
		client.Close()
		cancel()
		<-done
	})
	return &chatClient{t, client}
}

func (c *chatClient) send(lines ...string) {
	c.t.Helper()
	var packets []byte
	for _, line := range lines {
		packets = append(packets, chatPacket(c.t, line)...)
	}
	c.conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
	if _, err := c.conn.Write(packets); err != nil {
		c.t.Fatalf("write: %v", err)
	}
}

// receive reads one server packet; reader 0x005e08a0 copies only the
// trailer's length, so the NUL ends it.
func (c *chatClient) receive() string {
	c.t.Helper()
	c.conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	head := make([]byte, 2)
	if _, err := io.ReadFull(c.conn, head); err != nil {
		c.t.Fatalf("receive: %v", err)
	}
	payload := make([]byte, binary.BigEndian.Uint16(head))
	if _, err := io.ReadFull(c.conn, payload); err != nil {
		c.t.Fatalf("receive: %v", err)
	}
	plain, err := gs.DecryptPayload(chat.Key, payload)
	if err != nil || !strings.HasSuffix(string(plain), "\r\n\x00") {
		c.t.Fatalf("packet %q %v", plain, err)
	}
	return string(plain[:len(plain)-3])
}

func (c *chatClient) expect(line string) {
	c.t.Helper()
	if got := c.receive(); got != line {
		c.t.Fatalf("got %q, want %q", got, line)
	}
}

func (c *chatClient) expectClosed() {
	c.t.Helper()
	c.conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	n, err := c.conn.Read(make([]byte, 1))
	if n != 0 || !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrClosedPipe) {
		c.t.Fatalf("expected close, got %d bytes, %v", n, err)
	}
}

// login is 0x005e0b30: NICK, then USER with the SDK version, "+i", "0" and
// the username.
func (c *chatClient) login(nick, user string) {
	c.send("NICK :"+nick, "USER "+sdkVersion+" +i 0 :"+user)
}

func TestSignedInFriendsExchangeALobbyInvitation(t *testing.T) {
	h, srv := harness(t, nil)
	store := h.Store
	const firstIP, secondIP = "192.0.2.10", "192.0.2.11"
	signedIn := func(ip, user string) *servicetest.Client {
		h.CreateAccount(user, "fixture-only")
		wait := waitLogin(h, ip, user)
		wait.Send(0x4e, gs.B(make([]byte, 4)), gs.B(make([]byte, 4)))
		wait.Expect(0x26, gs.B([]byte{0x4e}))
		return wait
	}
	inviter := signedIn(firstIP, "FirstFixture")
	signedIn(secondIP, "SecondFixture")
	// The inviter looks up its friend's IRCID with 0x13.
	inviter.Send(0x13, gs.S("SecondFixture"))
	_, fields := inviter.Receive()
	target := fields[1].Items[0].Text
	if target != chatID("SecondFixture") {
		t.Fatalf("target %q", target)
	}
	firstNick := chatID("FirstFixture")
	// Someone else's ID, a player not signed in, or another address is refused.
	for _, c := range []struct{ ip, nick, user string }{
		{firstIP, target, "FirstFixture"}, {firstIP, chatID("Absent"), "Absent"},
		{secondIP, firstNick, "FirstFixture"}, {firstIP, "1" + firstNick[1:], "FirstFixture"},
	} {
		refused := dial(t, srv, c.ip)
		refused.login(c.nick, c.user)
		if line := refused.receive(); !strings.HasPrefix(line, "ERROR :Closing link") {
			t.Fatalf("refusal %q", line)
		}
		refused.expectClosed()
	}
	first := dial(t, srv, firstIP)
	first.login(firstNick, "FirstFixture")
	first.expect(":tubisoft 001 " + firstNick + " :Welcome to Tubisoft chat")
	second := dial(t, srv, secondIP)
	second.login(target, "SecondFixture")
	second.expect(":tubisoft 001 " + target + " :Welcome to Tubisoft chat")
	// After 001 the client sends MODE <nick> +i, then joins its lobby's
	// channel #LobbyGrp<lobby>.<lobby server>.
	second.send("MODE "+target+" :+i", "JOIN :#LobbyGrp2.1")
	second.expect(":" + target + "!" + target + "@tubisoft JOIN :#LobbyGrp2.1")
	second.send("PING :x")
	second.expect(":tubisoft PONG tubisoft :x")
	// IRCSendPrivateMessage (0x005ddcf0) formats the invitation; the
	// receiver's handler (0x005de460) wants its own nick as the target.
	invitation := "FirstFixture%2%1%0%0%Earned in Blood Skirmish%"
	first.send("PRIVMSG " + target + " :" + invitation)
	second.expect(":" + firstNick + "!" + firstNick + "@tubisoft PRIVMSG " + target + " :" + invitation)
	first.send("PRIVMSG pabsent :x%1%1%1%1%x%")
	first.expect(":tubisoft 401 " + firstNick + " pabsent :No such nick")
	// Channel messages reach the other members only.
	first.send("JOIN :#LobbyGrp2.1")
	first.expect(":" + firstNick + "!" + firstNick + "@tubisoft JOIN :#LobbyGrp2.1")
	second.expect(":" + firstNick + "!" + firstNick + "@tubisoft JOIN :#LobbyGrp2.1")
	second.send("PRIVMSG #lobbygrp2.1 :hello")
	first.expect(":" + target + "!" + target + "@tubisoft PRIVMSG #lobbygrp2.1 :hello")
	first.send("PART #LobbyGrp2.1 :bye")
	first.expect(":" + firstNick + "!" + firstNick + "@tubisoft PART #LobbyGrp2.1 :bye")
	second.expect(":" + firstNick + "!" + firstNick + "@tubisoft PART #LobbyGrp2.1 :bye")
	// A player who ignores the sender gets nothing.
	if _, ok, err := store.AddIgnored(context.Background(), "SecondFixture", "FirstFixture"); err != nil || !ok {
		t.Fatalf("ignore: %v", err)
	}
	first.send("PRIVMSG "+target+" :"+invitation, "PRIVMSG "+target+" :"+invitation, "PING :z")
	first.expect(":tubisoft PONG tubisoft :z")
	second.send("PING :y")
	second.expect(":tubisoft PONG tubisoft :y")
	// Signing out of the friends service closes that player's chat session
	// (friends.SignedOut).
	inviter.Close()
	first.expect("ERROR :Closing link (tubisoft: signed out)")
	first.expectClosed()
	if n := srv.Clients(); n != 1 {
		t.Fatalf("clients %d", n)
	}
}

func TestAReconnectReplacesTheOlderSession(t *testing.T) {
	h, srv := harness(t, nil)
	h.CreateAccount("Fixture", "fixture-only")
	wait := waitLogin(h, "192.0.2.5", "Fixture")
	wait.Send(0x4e, gs.B(make([]byte, 4)), gs.B(make([]byte, 4)))
	wait.Expect(0x26, gs.B([]byte{0x4e}))
	nick := chatID("Fixture")
	older := dial(t, srv, "192.0.2.5")
	older.login(nick, "Fixture")
	older.expect(":tubisoft 001 " + nick + " :Welcome to Tubisoft chat")
	// Commands before login are ignored; QUIT ends the connection.
	newer := dial(t, srv, "192.0.2.5")
	newer.send("JOIN :#x", "PING :a")
	newer.expect(":tubisoft PONG tubisoft :a")
	newer.login(nick, "Fixture")
	newer.expect(":tubisoft 001 " + nick + " :Welcome to Tubisoft chat")
	older.expectClosed()
	// Five channels: the fifth is refused.
	newer.send("JOIN #a1,#a2,#a3,#a4", "JOIN #a5")
	for i := 1; i <= 4; i++ {
		newer.receive()
	}
	newer.expect(":tubisoft 405 " + nick + " #a5 :You have joined too many channels")
	newer.send("QUIT :bye")
	newer.expectClosed()
	if n := srv.Clients(); n != 0 {
		t.Fatalf("clients %d", n)
	}
}

type countingAccess struct {
	acquired, released chan string
	allow              atomic.Bool
}

func (a *countingAccess) Acquire(ip string) bool { a.acquired <- ip; return a.allow.Load() }
func (a *countingAccess) Release(ip string)      { a.released <- ip }
func (a *countingAccess) HashSlot(context.Context) (func(), error) {
	return func() {}, nil
}

func TestServeAppliesTheAccessPolicy(t *testing.T) {
	access := &countingAccess{acquired: make(chan string, 4), released: make(chan string, 4)}
	_, srv := harness(t, access)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ctx, listener) }()
	// A refused address is closed without a release.
	conn, err := net.Dial("tcp4", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if ip := <-access.acquired; ip != "127.0.0.1" {
		t.Fatalf("acquired %q", ip)
	}
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("refused connection: %v", err)
	}
	conn.Close()
	access.allow.Store(true)
	conn, err = net.Dial("tcp4", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	<-access.acquired
	conn.Write(chatPacket(t, "QUIT"))
	if ip := <-access.released; ip != "127.0.0.1" {
		t.Fatalf("released %q", ip)
	}
	conn.Close()
	cancel()
	if err := <-served; !errors.Is(err, context.Canceled) {
		t.Fatalf("serve: %v", err)
	}
}
