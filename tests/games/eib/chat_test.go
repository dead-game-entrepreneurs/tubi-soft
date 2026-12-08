package eib_test

// Earned in Blood's lobby invitations end to end: the assembled title's
// router and friends service sign players in, and the real chat service
// (internal/service/chat) serves them on a loopback listener, as
// internal/server binds it when Services.Chat is set. Ports
// TestSignedInFriendsExchangeALobbyInvitation of internal/irc; the chat
// service's own tests cover reconnects and the access policy.

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/eib"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/chat"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/servicetest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/titletest"
)

// loopback is the chat clients' address: wait sessions from it may chat.
const loopback = "127.0.0.1"

// serveChat starts the title's chat service on a loopback listener.
func serveChat(t *testing.T, h *titletest.Harness) (*chat.Server, string) {
	t.Helper()
	require.True(t, h.Title.Services.Chat, "Earned in Blood composes no chat service")
	require.NotNil(t, h.Title.Friends, "Earned in Blood composes no chat service")
	srv := chat.New(h.RT, h.Title.Friends, nil)
	listener, err := net.Listen("tcp4", loopback+":0")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ctx, listener) }()
	t.Cleanup(func() {
		cancel()
		assert.ErrorIs(t, <-served, context.Canceled, "serve")
	})
	return srv, listener.Addr().String()
}

// chatPacket is the client's own packet (0x005e03b0): one CRLF line, no NUL.
func chatPacket(t *testing.T, line string) []byte {
	t.Helper()
	payload, err := gs.EncryptPayload(chat.Key, []byte(line+"\r\n"))
	require.NoError(t, err)
	return append(binary.BigEndian.AppendUint16(nil, uint16(len(payload))), payload...)
}

type chatClient struct {
	t    *testing.T
	conn net.Conn
}

func dial(t *testing.T, address string) *chatClient {
	t.Helper()
	conn, err := net.Dial("tcp4", address)
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	return &chatClient{t, conn}
}

func (c *chatClient) send(lines ...string) {
	c.t.Helper()
	var packets []byte
	for _, line := range lines {
		packets = append(packets, chatPacket(c.t, line)...)
	}
	c.conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
	_, err := c.conn.Write(packets)
	require.NoError(c.t, err, "write")
}

// receive reads one server packet; reader 0x005e08a0 copies only the
// trailer's length, so the NUL ends it.
func (c *chatClient) receive() string {
	c.t.Helper()
	c.conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	head := make([]byte, 2)
	_, err := io.ReadFull(c.conn, head)
	require.NoError(c.t, err, "receive")
	payload := make([]byte, binary.BigEndian.Uint16(head))
	_, err = io.ReadFull(c.conn, payload)
	require.NoError(c.t, err, "receive")
	plain, err := gs.DecryptPayload(chat.Key, payload)
	require.NoError(c.t, err, "packet %q", plain)
	require.True(c.t, strings.HasSuffix(string(plain), "\r\n\x00"), "packet %q", plain)
	return string(plain[:len(plain)-3])
}

func (c *chatClient) expect(line string) {
	c.t.Helper()
	require.Equal(c.t, line, c.receive())
}

func (c *chatClient) expectClosed() {
	c.t.Helper()
	c.conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	n, err := c.conn.Read(make([]byte, 1))
	require.Zero(c.t, n, "expected close")
	require.ErrorIs(c.t, err, io.EOF, "expected close")
}

// login is 0x005e0b30: NICK, then USER with the SDK version, "+i", "0" and
// the username.
func (c *chatClient) login(nick, user string) {
	c.send("NICK :"+nick, "USER "+eib.Info.SDKVersion+" +i 0 :"+user)
}

func TestSignedInFriendsExchangeALobbyInvitation(t *testing.T) {
	h, _ := newTitle(t)
	srv, address := serveChat(t, h)
	// signedIn: account, wait-module login through the router's handoff and
	// friends login (0x4e).
	signedIn := func(ip, user string) *servicetest.Client {
		h.CreateAccount(user, "fixture-only")
		wait := h.WaitLogin(ip, user)
		wait.Send(0x4e, gs.B(make([]byte, 4)), gs.B(make([]byte, 4)))
		wait.Expect(0x26, gs.B([]byte{0x4e}))
		return wait
	}
	inviter := signedIn(loopback, "FirstFixture")
	invitee := signedIn(loopback, "SecondFixture")
	signedIn("192.0.2.12", "ThirdFixture")
	// The inviter looks up its friend's IRCID with 0x13.
	inviter.Send(0x13, gs.S("SecondFixture"))
	_, fields := inviter.Receive()
	target := fields[1].Items[0].Text
	require.Equal(t, eib.ChatID("SecondFixture"), target)
	firstNick := eib.ChatID("FirstFixture")
	// Someone else's ID, a player not signed in, a player signed in from
	// another address, or a malformed nick is refused.
	for _, c := range []struct{ nick, user string }{
		{target, "FirstFixture"}, {eib.ChatID("Absent"), "Absent"},
		{eib.ChatID("ThirdFixture"), "ThirdFixture"}, {"1" + firstNick[1:], "FirstFixture"},
	} {
		refused := dial(t, address)
		refused.login(c.nick, c.user)
		line := refused.receive()
		require.True(t, strings.HasPrefix(line, "ERROR :Closing link"), "refusal %q", line)
		refused.expectClosed()
	}
	first := dial(t, address)
	first.login(firstNick, "FirstFixture")
	first.expect(":tubisoft 001 " + firstNick + " :Welcome to Tubisoft chat")
	second := dial(t, address)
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
	// A player who ignores the sender (friends 0x4f on the wait module)
	// gets nothing.
	invitee.Send(0x4f, gs.S("firstfixture"))
	invitee.Expect(0x26, gs.B([]byte{0x4f}), gs.L(gs.S("FirstFixture")))
	first.send("PRIVMSG "+target+" :"+invitation, "PRIVMSG "+target+" :"+invitation, "PING :z")
	first.expect(":tubisoft PONG tubisoft :z")
	second.send("PING :y")
	second.expect(":tubisoft PONG tubisoft :y")
	// Signing out of the friends service closes that player's chat session
	// (friends.SignedOut).
	inviter.Close()
	first.expect("ERROR :Closing link (tubisoft: signed out)")
	first.expectClosed()
	require.Equal(t, 1, srv.Clients())
}
