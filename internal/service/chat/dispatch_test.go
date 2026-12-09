package chat

import (
	"context"
	"encoding/binary"
	"io"
	"log/slog"
	"net"
	"sync"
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

// sink collects the lines a queue writes; cleanup stops and joins both workers.
func sink(t *testing.T) (*queue, <-chan string) {
	t.Helper()
	server, client := net.Pipe()
	q := newQueue(server)
	lines := make(chan string, 16)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(q.run)
	wg.Go(func() {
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
				select {
				case lines <- line:
				case <-stop:
					return
				}
			}
		}
	})
	t.Cleanup(func() {
		close(stop)
		q.close()
		client.Close()
		server.Close()
		wg.Wait()
	})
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
	c := &client{out: out, log: rt.Log, peer: "192.0.2.5", nick: "pfixture", user: "Fixture",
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
	_, _, srv := newServer()
	srv.pingIdle = 50 * time.Millisecond
	server, client := net.Pipe()
	done := make(chan struct{})
	go func() {
		srv.ServeConn(context.Background(), server)
		close(done)
	}()
	t.Cleanup(func() {
		client.Close()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("ServeConn did not return")
		}
	})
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

// blockingIgnores holds the ignore lookup until release is closed.
type blockingIgnores struct {
	*storage.Memory
	entered, release chan struct{}
}

func (b blockingIgnores) Ignoring(context.Context, string, []string) (map[string]bool, error) {
	close(b.entered)
	<-b.release
	return map[string]bool{}, nil
}

func TestPrivateMessageRechecksTheSenderAfterTheIgnoreLookup(t *testing.T) {
	for name, signOut := range map[string]bool{"signed in": false, "signed out during lookup": true} {
		t.Run(name, func(t *testing.T) {
			rt, fake, srv := newServer()
			store := blockingIgnores{storage.NewMemory(), make(chan struct{}), make(chan struct{})}
			srv.store = store
			senderOut, senderLines := sink(t)
			recipientOut, recipientLines := sink(t)
			sender := &client{out: senderOut, log: rt.Log, peer: "192.0.2.5", nick: "psender", user: "Sender",
				hasNick: true, hasUser: true, registered: true, channels: map[string]bool{}}
			recipient := &client{out: recipientOut, log: rt.Log, peer: "192.0.2.6", nick: "precipient", user: "Recipient",
				hasNick: true, hasUser: true, registered: true, channels: map[string]bool{}}
			rt.Mu.Lock()
			srv.clients["psender"], srv.clients["precipient"] = sender, recipient
			fake.hosts["sender"], fake.hosts["recipient"] = sender.peer, recipient.peer
			rt.Mu.Unlock()
			result := make(chan bool, 1)
			go func() {
				rt.Mu.Lock()
				defer rt.Mu.Unlock()
				result <- srv.dispatch(context.Background(), sender, "PRIVMSG", []string{"precipient", "invite"})
			}()
			select {
			case <-store.entered:
			case <-time.After(3 * time.Second):
				require.FailNow(t, "ignore lookup not reached")
			}
			if signOut {
				rt.Mu.Lock()
				delete(fake.hosts, "sender")
				service.Publish(rt, friends.SignedOut, "sender")
				rt.Mu.Unlock()
				require.Equal(t, "ERROR :Closing link (tubisoft: signed out)", next(t, senderLines))
			}
			close(store.release)
			select {
			case keep := <-result:
				require.Equal(t, !signOut, keep, "dispatch result")
			case <-time.After(3 * time.Second):
				require.FailNow(t, "PRIVMSG not handled")
			}
			rt.Mu.Lock()
			srv.send(recipient, "MARKER")
			rt.Mu.Unlock()
			if !signOut {
				require.Equal(t, ":psender!psender@tubisoft PRIVMSG precipient :invite", next(t, recipientLines))
			}
			require.Equal(t, "MARKER", next(t, recipientLines), "message delivered after the sender signed out")
		})
	}
}
