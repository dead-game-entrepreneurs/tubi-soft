package service

// Ports of NotificationBacklogTests in tests/test_router_handoffs.py
// (internal/lobby/outbox_test.go) to the framework's outbox.

import (
	"io"
	"net"
	"testing"
	"time"
)

func TestARecipientOverTheBoundIsDisconnected(t *testing.T) {
	server, client := net.Pipe()
	defer client.Close()
	o := newOutbox(server) // no writer: every pushed byte stays queued
	if ok, _ := o.push(make([]byte, 100)); !ok {
		t.Fatal("first frame refused")
	}
	o.mu.Lock()
	o.size = BacklogLimit - 100
	o.mu.Unlock()
	if ok, _ := o.push(make([]byte, 100)); !ok {
		t.Fatal("frame reaching the bound refused")
	}
	if len(o.frames) != 2 {
		t.Fatalf("%d frames queued", len(o.frames))
	}
	if ok, overflow := o.push([]byte{0}); ok || !overflow {
		t.Fatalf("frame over the bound: ok=%v overflow=%v", ok, overflow)
	}
	client.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := client.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("connection not closed: %v", err)
	}
	// Nothing more is queued once the connection is closing.
	if ok, overflow := o.push([]byte{0}); ok || overflow {
		t.Fatalf("frame after close: ok=%v overflow=%v", ok, overflow)
	}
}

func TestAStalledLoopbackReaderStaysBounded(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			accepted <- conn
		}
	}()
	client, err := net.Dial("tcp4", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	client.(*net.TCPConn).SetReadBuffer(4096)
	var server net.Conn
	select {
	case server = <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("not accepted")
	}
	defer server.Close()
	server.(*net.TCPConn).SetWriteBuffer(4096)
	o := newOutbox(server)
	go o.run()
	frame := make([]byte, 1024)
	for count := 0; ; count++ {
		if count == BacklogLimit/len(frame)*64 {
			t.Fatal("a stalled reader was never disconnected")
		}
		// The client never reads; the sender keeps publishing.
		ok, _ := o.push(frame)
		if !ok {
			break
		}
		o.mu.Lock()
		size := o.size
		o.mu.Unlock()
		if size > BacklogLimit {
			t.Fatalf("backlog %d over the bound", size)
		}
		if count%64 == 0 {
			time.Sleep(time.Millisecond)
		}
	}
	o.mu.Lock()
	closed := o.closed
	o.mu.Unlock()
	if !closed {
		t.Fatal("outbox still open")
	}
}
