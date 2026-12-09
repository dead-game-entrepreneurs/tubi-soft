package service_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/servicetest"
)

func TestServeReturnsAnAcceptFailureWhileASessionIsLive(t *testing.T) {
	h := newHarness(t)
	tr := &trace{}
	h.RT.Handle(0x10, handler(tr, "kept", service.Keep))
	closed := make(chan struct{}, 1)
	h.RT.OnClose(func(*service.Session) { closed <- struct{}{} })
	listener := servicetest.NewListener()
	c := &servicetest.Client{T: t, Conn: listener.Dial(peer, servicetest.WaitPort), Sender: 1, Receiver: 2}
	t.Cleanup(func() { c.Conn.Close() })
	served := make(chan error, 1)
	go func() { served <- h.RT.Serve(context.Background(), listener, nil) }()
	c.SendEmpty(0x10)
	c.Expect(service.Success, gs.S("kept"))

	failure := errors.New("accept failed")
	listener.Fail(failure)
	select {
	case err := <-served:
		require.ErrorIs(t, err, failure)
	case <-time.After(3 * time.Second):
		require.FailNow(t, "Serve kept waiting for the live session")
	}
	require.Len(t, closed, 1, "close hook before Serve returned")
	select {
	case <-listener.Closed():
	default:
		require.FailNow(t, "listener left open")
	}
	c.ExpectClosed()
}
