package irc

import (
	"context"
	"encoding/binary"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/eib"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/rooms"
)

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
		t.Fatal("no line")
		return ""
	}
}

func TestCommandsAreRecheckedAfterSignOut(t *testing.T) {
	state := rooms.NewState(nil)
	p := eib.NewProfile(eib.Info, nil)
	srv := New(state, p, nil, nil, slog.New(slog.DiscardHandler))
	out, lines := sink(t)
	c := &client{out: out, peer: "192.0.2.5", peerAddr: "192.0.2.5:1", nick: eib.ChatID("Fixture"), user: "Fixture",
		hasNick: true, hasUser: true, registered: true, channels: map[string]bool{}}
	ctx := context.Background()
	state.Mu.Lock()
	defer state.Mu.Unlock()
	srv.clients[c.nick] = c
	state.Registry.FriendChannels["fixture"] = rooms.FriendChannel{Push: func(int, []gs.Value) {}}
	state.Registry.ChatHosts["fixture"] = "192.0.2.5"
	if !srv.dispatch(ctx, c, "PING", []string{"x"}) {
		t.Fatal("PING closed the connection")
	}
	if line := next(t, lines); line != ":tubisoft PONG tubisoft :x" {
		t.Fatalf("pong %q", line)
	}
	// The friends session moved to another address: the next command closes
	// the chat connection instead of being handled.
	state.Registry.ChatHosts["fixture"] = "192.0.2.6"
	if srv.dispatch(ctx, c, "PRIVMSG", []string{"pabc", "x%1%1%1%1%x%"}) {
		t.Fatal("PRIVMSG handled after the address changed")
	}
	if line := next(t, lines); line != "ERROR :Closing link (tubisoft: signed out)" {
		t.Fatalf("error %q", line)
	}
	delete(state.Registry.FriendChannels, "fixture")
	state.Registry.ChatHosts["fixture"] = "192.0.2.5"
	if srv.dispatch(ctx, c, "JOIN", []string{"#LobbyGrp2.1"}) {
		t.Fatal("JOIN handled after sign-out")
	}
	next(t, lines) // ERROR again
	if len(srv.channels) != 0 {
		t.Fatalf("channels %v", srv.channels)
	}
	// The registry's revoker reaches registered sessions of that player.
	state.Registry.FriendChannels["fixture"] = rooms.FriendChannel{Push: func(int, []gs.Value) {}}
	srv.join(c, "#LobbyGrp2.1")
	next(t, lines) // its own JOIN
	state.Registry.EndChat("fixture")
	if !c.closed || c.registered || len(srv.clients) != 0 || len(srv.channels) != 0 {
		t.Fatalf("revoked client %+v", c)
	}
	if line := next(t, lines); line != "ERROR :Closing link (tubisoft: signed out)" {
		t.Fatalf("revocation %q", line)
	}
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
	if !overflowed {
		t.Fatal("backlog not bounded")
	}
	if ok, _ := q.push(packet); ok {
		t.Fatal("push after overflow")
	}
}

func TestIdleConnectionsArePingedThenClosed(t *testing.T) {
	saved := PingAfter
	PingAfter = 50 * time.Millisecond
	defer func() { PingAfter = saved }()
	state := rooms.NewState(nil)
	srv := New(state, eib.NewProfile(eib.Info, nil), nil, nil, slog.New(slog.DiscardHandler))
	server, client := net.Pipe()
	done := make(chan struct{})
	go func() {
		srv.ServeConn(context.Background(), server)
		close(done)
	}()
	defer client.Close()
	client.SetReadDeadline(time.Now().Add(3 * time.Second))
	head := make([]byte, 2)
	if _, err := io.ReadFull(client, head); err != nil {
		t.Fatal(err)
	}
	payload := make([]byte, binary.BigEndian.Uint16(head))
	io.ReadFull(client, payload)
	if lines, _ := DecodePayload(payload); len(lines) != 1 || lines[0] != "PING :tubisoft" {
		t.Fatalf("ping %q", lines)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("idle connection kept")
	}
}
