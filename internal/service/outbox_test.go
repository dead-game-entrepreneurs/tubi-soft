package service

// Ports of NotificationBacklogTests in tests/test_router_handoffs.py
// (internal/lobby/outbox_test.go) to the framework's outbox.

import (
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestARecipientOverTheBoundIsDisconnected(t *testing.T) {
	server, client := net.Pipe()
	defer client.Close()
	o := newOutbox(server) // no writer: every pushed byte stays queued
	ok, _ := o.push(make([]byte, 100))
	require.True(t, ok, "first frame refused")
	o.mu.Lock()
	o.size = BacklogLimit - 100
	o.mu.Unlock()
	ok, _ = o.push(make([]byte, 100))
	require.True(t, ok, "frame reaching the bound refused")
	require.Len(t, o.frames, 2)
	ok, overflow := o.push([]byte{0})
	require.False(t, ok, "frame over the bound accepted")
	require.True(t, overflow, "frame over the bound did not overflow")
	client.SetReadDeadline(time.Now().Add(time.Second))
	_, err := client.Read(make([]byte, 1))
	require.Equal(t, io.EOF, err, "connection not closed")
	// Nothing more is queued once the connection is closing.
	ok, overflow = o.push([]byte{0})
	require.False(t, ok, "frame after close accepted")
	require.False(t, overflow, "frame after close overflowed")
}

func TestAStalledLoopbackReaderStaysBounded(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			accepted <- conn
		}
	}()
	client, err := net.Dial("tcp4", ln.Addr().String())
	require.NoError(t, err)
	defer client.Close()
	client.(*net.TCPConn).SetReadBuffer(4096)
	var server net.Conn
	select {
	case server = <-accepted:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "not accepted")
	}
	defer server.Close()
	server.(*net.TCPConn).SetWriteBuffer(4096)
	o := newOutbox(server)
	go o.run()
	frame := make([]byte, 1024)
	for count := 0; ; count++ {
		require.Less(t, count, BacklogLimit/len(frame)*64, "a stalled reader was never disconnected")
		// The client never reads; the sender keeps publishing.
		ok, _ := o.push(frame)
		if !ok {
			break
		}
		o.mu.Lock()
		size := o.size
		o.mu.Unlock()
		require.LessOrEqual(t, size, BacklogLimit, "backlog over the bound")
		if count%64 == 0 {
			time.Sleep(time.Millisecond)
		}
	}
	o.mu.Lock()
	closed := o.closed
	o.mu.Unlock()
	require.True(t, closed, "outbox still open")
}
