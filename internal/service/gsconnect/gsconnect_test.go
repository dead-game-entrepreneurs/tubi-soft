package gsconnect

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"syscall"
	"testing"
	"time"
)

var products = map[string][]byte{
	"XIIIPS2US":   []byte("fixture-xiii\r\n"),
	"BIAEIBPS2US": []byte("[Servers]\r\neib\r\n"),
}

func start(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- New(products, slog.New(slog.DiscardHandler)).Serve(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})
	return ln.Addr().String()
}

func exchange(t *testing.T, addr string, request []byte) []byte {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write(request); err != nil {
		t.Fatal(err)
	}
	// Closing with unread request bytes resets the connection; that still
	// means no response.
	response, err := io.ReadAll(conn)
	if err != nil && !errors.Is(err, syscall.ECONNRESET) {
		t.Fatal(err)
	}
	return response
}

// Responses recorded from the Python service's bootstrap.handle (Python 3.14).
// An empty status means it closed the connection without responding.
var recorded = []struct{ request, status, body string }{
	{"GET /gsinit.php?dp=XIIIPS2US HTTP/1.0\x0d\x0a\x0d\x0a", "HTTP/1.0 200 OK", "fixture-xiii\x0d\x0a"},
	{"GET /gsinit.php?dp=BIAEIBPS2US HTTP/1.1\x0d\x0aHost: x\x0d\x0a\x0d\x0a", "HTTP/1.0 200 OK", "[Servers]\x0d\x0aeib\x0d\x0a"},
	{"GET /gsinit.php?dp=OTHER HTTP/1.0\x0d\x0a\x0d\x0a", "HTTP/1.0 404 Not Found", "Not found\x0d\x0a"},
	{"GET /healthz HTTP/1.0\x0d\x0a\x0d\x0a", "HTTP/1.0 200 OK", "ok\x0a"},
	{"GET /healthz?dp=x HTTP/1.0\x0d\x0a\x0d\x0a", "HTTP/1.0 200 OK", "ok\x0a"},
	{"GET /gsinit.php HTTP/1.0\x0d\x0a\x0d\x0a", "HTTP/1.0 404 Not Found", "Not found\x0d\x0a"},
	{"GET /gsinit.php?dp=XIIIPS2US&dp=XIIIPS2US HTTP/1.0\x0d\x0a\x0d\x0a", "HTTP/1.0 404 Not Found", "Not found\x0d\x0a"},
	{"GET /gsinit.php?dp=&dp=XIIIPS2US HTTP/1.0\x0d\x0a\x0d\x0a", "HTTP/1.0 200 OK", "fixture-xiii\x0d\x0a"},
	{"GET /gsinit.php?dp&&dp=XIIIPS2US HTTP/1.0\x0d\x0a\x0d\x0a", "HTTP/1.0 200 OK", "fixture-xiii\x0d\x0a"},
	{"GET /gsinit.php?d%70=XIII%50S2US HTTP/1.0\x0d\x0a\x0d\x0a", "HTTP/1.0 200 OK", "fixture-xiii\x0d\x0a"},
	{"GET /gsinit.php?dp=XIII+PS2US HTTP/1.0\x0d\x0a\x0d\x0a", "HTTP/1.0 404 Not Found", "Not found\x0d\x0a"},
	{"GET /gsinit.php?dp=XIIIPS2US;x=1 HTTP/1.0\x0d\x0a\x0d\x0a", "HTTP/1.0 404 Not Found", "Not found\x0d\x0a"},
	{"GET /gsinit.php?dp=%zz HTTP/1.0\x0d\x0a\x0d\x0a", "HTTP/1.0 404 Not Found", "Not found\x0d\x0a"},
	{"GET /GSINIT.PHP?dp=XIIIPS2US HTTP/1.0\x0d\x0a\x0d\x0a", "HTTP/1.0 404 Not Found", "Not found\x0d\x0a"},
	{"GET http://example/gsinit.php?dp=XIIIPS2US HTTP/1.0\x0d\x0a\x0d\x0a", "HTTP/1.0 200 OK", "fixture-xiii\x0d\x0a"},
	{"GET //h/healthz HTTP/1.0\x0d\x0a\x0d\x0a", "HTTP/1.0 200 OK", "ok\x0a"},
	{"GET /gsinit.php#?dp=XIIIPS2US HTTP/1.0\x0d\x0a\x0d\x0a", "HTTP/1.0 404 Not Found", "Not found\x0d\x0a"},
	{"GET /gsinit.php?dp=XIIIPS2US#x HTTP/1.0\x0d\x0a\x0d\x0a", "HTTP/1.0 200 OK", "fixture-xiii\x0d\x0a"},
	{"POST /healthz HTTP/1.0\x0d\x0a\x0d\x0a", "HTTP/1.0 400 Bad Request", "Bad request\x0d\x0a"},
	{"get /healthz HTTP/1.0\x0d\x0a\x0d\x0a", "HTTP/1.0 400 Bad Request", "Bad request\x0d\x0a"},
	{"GET /healthz\x0d\x0a\x0d\x0a", "HTTP/1.0 400 Bad Request", "Bad request\x0d\x0a"},
	{"GET  /healthz HTTP/1.0\x0d\x0a\x0d\x0a", "HTTP/1.0 400 Bad Request", "Bad request\x0d\x0a"},
	{"GET /healthz HTTP/1.0 \x0d\x0a\x0d\x0a", "HTTP/1.0 400 Bad Request", "Bad request\x0d\x0a"},
	{"GET /healthz HTTP/1.0\x0a\x0d\x0a\x0d\x0a", "HTTP/1.0 200 OK", "ok\x0a"},
	{"GET /caf\xc3\xa9 HTTP/1.0\x0d\x0a\x0d\x0a", "", ""},
	{"GET //[::1/x HTTP/1.0\x0d\x0a\x0d\x0a", "", ""},
	{"GET //[192.0.2.4]/healthz HTTP/1.0\x0d\x0a\x0d\x0a", "", ""},
	{"GET //[::1]/healthz HTTP/1.0\x0d\x0a\x0d\x0a", "HTTP/1.0 200 OK", "ok\x0a"},
	{"GET //[v1.x]/healthz HTTP/1.0\x0d\x0a\x0d\x0a", "HTTP/1.0 200 OK", "ok\x0a"},
	{"GET //[vz]/healthz HTTP/1.0\x0d\x0a\x0d\x0a", "", ""},
	{"GET \x01/healthz HTTP/1.0\x0d\x0a\x0d\x0a", "HTTP/1.0 200 OK", "ok\x0a"},
	{"GET /heal\x09thz HTTP/1.0\x0d\x0a\x0d\x0a", "HTTP/1.0 200 OK", "ok\x0a"},
	{"GET /heal\x0dthz HTTP/1.0\x0d\x0a\x0d\x0a", "HTTP/1.0 200 OK", "ok\x0a"},
	{"GET 1a:/healthz HTTP/1.0\x0d\x0a\x0d\x0a", "HTTP/1.0 404 Not Found", "Not found\x0d\x0a"},
	{"GET a:/healthz HTTP/1.0\x0d\x0a\x0d\x0a", "HTTP/1.0 200 OK", "ok\x0a"},
	{"\x0d\x0a\x0d\x0a", "HTTP/1.0 400 Bad Request", "Bad request\x0d\x0a"},
}

func TestDispatchMatchesPythonByteForByte(t *testing.T) {
	addr := start(t)
	for _, c := range recorded {
		got := exchange(t, addr, []byte(c.request))
		var want []byte
		if c.status != "" {
			want = Response([]byte(c.body), strings.TrimPrefix(c.status, "HTTP/1.0 "))
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%q:\n got %q\nwant %q", c.request, got, want)
		}
	}
}

func TestResponseFormat(t *testing.T) {
	got := string(Response([]byte("ok\n"), "200 OK"))
	want := "HTTP/1.0 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 3\r\nConnection: close\r\n\r\nok\n"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestRequestSizeLimit(t *testing.T) {
	addr := start(t)
	head := "GET /healthz HTTP/1.0\r\nX: "
	fits := head + strings.Repeat("a", MaxRequest-len(head)-4) + "\r\n\r\n"
	if got := exchange(t, addr, []byte(fits)); !bytes.HasSuffix(got, []byte("\r\n\r\nok\n")) {
		t.Fatalf("%d-byte request: got %q", len(fits), got)
	}
	tooLarge := head + strings.Repeat("a", MaxRequest-len(head)-3) + "\r\n\r\n"
	if got := exchange(t, addr, []byte(tooLarge)); len(got) != 0 {
		t.Fatalf("%d-byte request: got %q", len(tooLarge), got)
	}
}

func TestIncompleteRequestIsClosedSilently(t *testing.T) {
	addr := start(t)
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	conn.Write([]byte("GET /healthz HTTP/1.0\r\n"))
	conn.(*net.TCPConn).CloseWrite()
	if got, err := io.ReadAll(conn); err != nil || len(got) != 0 {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestHealthcheck(t *testing.T) {
	addr := start(t)
	if err := Healthcheck(addr, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		readRequest(conn)
		conn.Write(Response([]byte("Not found\r\n"), "404 Not Found"))
	}()
	if err := Healthcheck(ln.Addr().String(), 5*time.Second); err == nil {
		t.Fatal("a 404 passed the healthcheck")
	}
}

func TestServeStopsWithContext(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- New(products, nil).Serve(ctx, ln) }()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return")
	}
}
