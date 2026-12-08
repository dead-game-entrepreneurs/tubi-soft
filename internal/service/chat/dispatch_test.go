package chat

import (
	"context"
	"encoding/binary"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/friends"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

// fakeFriends is a friends service with settable sign-ins (guarded by the
// runtime's lock).
type fakeFriends struct{ hosts map[string]string }

func (f *fakeFriends) SignedIn(user, address string) bool {
	host, ok := f.hosts[storage.Fold(user)]
	return ok && host == address
}

func (f *fakeFriends) PlayerInfoID(name string) string { return "p" + storage.Fold(name) }

func newServer() (*service.Runtime, *fakeFriends, *Server) {
	rt := service.NewRuntime(&game.Info{Slug: "eib"}, nil, slog.New(slog.DiscardHandler))
	fake := &fakeFriends{hosts: map[string]string{}}
	return rt, fake, New(rt, fake, nil)
}

// sink collects the lines a queue writes.
func sink(t *testing.T) (*queue, <-chan string) {
	t.Helper()
	server, client := net.Pipe()
	q := newQueue(server)
	go q.run()
	lines := make(chan string, 16)
	go func() {
		defer close(lines)
		for {
			head := make([]byte, 2)
			if _, err := io.ReadFull(client, head); err != nil {
				return
			}
			payload := make([]byte, binary.BigEndian.Uint16(head))
			if _, err := io.ReadFull(client, payload); err != nil {
				return
			}
			decoded, err := DecodePayload(payload)
			if err != nil {
				return
			}
			for _, line := range decoded {
				lines <- line
			}
		}
	}()
	t.Cleanup(func() { client.Close(); server.Close() })
	return q, lines
}

func next(t *testing.T, lines <-chan string) string {
	t.Helper()
	select {
	case line := <-lines:
		return line
	case <-time.After(3 * time.Second):
		require.FailNow(t, "no line")
		return ""
	}
}

func TestCommandsAreRecheckedAfterSignOut(t *testing.T) {
	rt, fake, srv := newServer()
	out, lines := sink(t)
	c := &client{out: out, peer: "192.0.2.5", peerAddr: "192.0.2.5:1", nick: "pfixture", user: "Fixture",
		hasNick: true, hasUser: true, registered: true, channels: map[string]bool{}}
	ctx := context.Background()
	rt.Mu.Lock()
	defer rt.Mu.Unlock()
	srv.clients[c.nick] = c
	fake.hosts["fixture"] = "192.0.2.5"
	require.True(t, srv.dispatch(ctx, c, "PING", []string{"x"}), "PING closed the connection")
	require.Equal(t, ":tubisoft PONG tubisoft :x", next(t, lines))
	// The friends session moved to another address: the next command closes
	// the chat connection instead of being handled.
	fake.hosts["fixture"] = "192.0.2.6"
	require.False(t, srv.dispatch(ctx, c, "PRIVMSG", []string{"pabc", "x%1%1%1%1%x%"}),
		"PRIVMSG handled after the address changed")
	require.Equal(t, "ERROR :Closing link (tubisoft: signed out)", next(t, lines))
	delete(fake.hosts, "fixture")
	require.False(t, srv.dispatch(ctx, c, "JOIN", []string{"#LobbyGrp2.1"}), "JOIN handled after sign-out")
	next(t, lines) // ERROR again
	require.Empty(t, srv.channels)
	// friends.SignedOut reaches registered sessions of that player.
	fake.hosts["fixture"] = "192.0.2.5"
	srv.join(c, "#LobbyGrp2.1")
	next(t, lines) // its own JOIN
	service.Publish(rt, friends.SignedOut, "fixture")
	require.True(t, c.closed, "revoked client %+v", c)
	require.False(t, c.registered, "revoked client %+v", c)
	require.Empty(t, srv.clients)
	require.Empty(t, srv.channels)
	require.Equal(t, "ERROR :Closing link (tubisoft: signed out)", next(t, lines))
}

func TestBacklogOverflowDisconnects(t *testing.T) {
	server, client := net.Pipe() // never read: writes block
	defer client.Close()
	q := newQueue(server)
	go q.run()
	packet := EncodePacket("PING :" + string(make([]byte, 400)))
	overflowed := false
	for range WriteBacklogLimit/len(packet) + 2 {
		if _, overflow := q.push(packet); overflow {
			overflowed = true
			break
		}
	}
	require.True(t, overflowed, "backlog not bounded")
	ok, _ := q.push(packet)
	require.False(t, ok, "push after overflow")
}

func TestIdleConnectionsArePingedThenClosed(t *testing.T) {
	saved := PingAfter
	PingAfter = 50 * time.Millisecond
	defer func() { PingAfter = saved }()
	_, _, srv := newServer()
	server, client := net.Pipe()
	done := make(chan struct{})
	go func() {
		srv.ServeConn(context.Background(), server)
		close(done)
	}()
	defer client.Close()
	client.SetReadDeadline(time.Now().Add(3 * time.Second))
	head := make([]byte, 2)
	_, err := io.ReadFull(client, head)
	require.NoError(t, err)
	payload := make([]byte, binary.BigEndian.Uint16(head))
	io.ReadFull(client, payload)
	lines, _ := DecodePayload(payload)
	require.Equal(t, []string{"PING :tubisoft"}, lines)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		require.FailNow(t, "idle connection kept")
	}
}
