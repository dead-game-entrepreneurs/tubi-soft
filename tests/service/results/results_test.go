package results_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/ladder"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/results"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/resultstest"
)

// Ported from the ResultsAPITests in tests/test_ladder.py, plus the
// request-framing and grant checks of results_api.py. The keyring loading
// and capacity tests read the handler's internals and stay with the
// package.

var fixtureKey = resultstest.FixtureKey

func report(product string, round int) map[string]any { return resultstest.Report(product, round) }

type fixture struct {
	t      *testing.T
	addr   string
	ladder *ladder.Ladder
}

func newFixture(t *testing.T, store results.Recorder) *fixture {
	t.Helper()
	memory := storage.NewMemory()
	for _, name := range []string{"First", "Second"} {
		ok, err := memory.CreateAccount(context.Background(), name, "fixture-password")
		require.NoError(t, err)
		require.True(t, ok)
	}
	l := ladder.New(memory)
	if store == nil {
		store = l
	}
	grant, err := results.NewGrant("fixture-worker", fixtureKey, "GHOSTRECON2PS2")
	require.NoError(t, err)
	h, err := results.NewHandler(store, []results.Grant{grant}, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	listener, err := results.Listen(0)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.Serve(ctx, listener) }()
	t.Cleanup(func() {
		cancel()
		assert.NoError(t, <-done)
	})
	return &fixture{t: t, addr: listener.Addr().String(), ladder: l}
}

// raw sends bytes and returns the status code and decoded JSON body.
func (f *fixture) raw(request []byte) (int, map[string]any) {
	f.t.Helper()
	return resultstest.Raw(f.t, f.addr, request)
}

// rawHalfClose sends a request and closes the write side.
func (f *fixture) rawHalfClose(request []byte) (int, map[string]any) {
	f.t.Helper()
	return resultstest.RawHalfClose(f.t, f.addr, request)
}

func (f *fixture) request(body []byte, key []byte) (int, map[string]any) {
	f.t.Helper()
	return f.raw(resultstest.PostRequest(body, key))
}

func (f *fixture) document(doc map[string]any) (int, map[string]any) {
	f.t.Helper()
	body, err := json.Marshal(doc)
	require.NoError(f.t, err)
	return f.request(body, nil)
}

func (f *fixture) emptyBoard() {
	f.t.Helper()
	rows, err := f.ladder.Leaderboard(context.Background(), "GHOSTRECON2PS2", "", 100, 0)
	require.NoError(f.t, err)
	require.Empty(f.t, rows, "board")
}

func expect(t *testing.T, status int, body map[string]any, wantStatus int, want string) {
	t.Helper()
	resultstest.Expect(t, status, body, wantStatus, want)
}

func TestAuthenticationWorkerAndProductScope(t *testing.T) {
	f := newFixture(t, nil)
	body, _ := json.Marshal(report("GHOSTRECON2PS2", 1))
	status, value := f.request(body, []byte("not-authorized"))
	expect(t, status, value, 401, `{"error":"worker-authentication-required"}`)
	status, value = f.raw([]byte("POST /v1/results HTTP/1.0\r\nContent-Length: 2\r\n\r\n{}"))
	expect(t, status, value, 401, `{"error":"worker-authentication-required"}`)
	doc := report("GHOSTRECON2PS2", 1)
	doc["worker"] = "different-worker"
	status, value = f.document(doc)
	expect(t, status, value, 403, `{"error":"worker-scope"}`)
	status, value = f.document(report("XIIIPS2US", 1))
	expect(t, status, value, 403, `{"error":"worker-scope"}`)
	f.emptyBoard()
}

func TestSuccessDuplicateConflictAndUnknownAccount(t *testing.T) {
	f := newFixture(t, nil)
	status, value := f.document(report("GHOSTRECON2PS2", 1))
	expect(t, status, value, 201, `{"credited":true,"inserted":true}`)
	status, value = f.document(report("GHOSTRECON2PS2", 1))
	expect(t, status, value, 200, `{"credited":true,"inserted":false}`)
	doc := report("GHOSTRECON2PS2", 1)
	doc["winner"] = 3
	status, value = f.document(doc)
	expect(t, status, value, 409, `{"error":"conflicting-result"}`)
	doc = report("GHOSTRECON2PS2", 2)
	doc["players"].([]any)[0].(map[string]any)["account"] = "absent"
	status, value = f.document(doc)
	expect(t, status, value, 422, `{"error":"unknown-account"}`)
}

func TestMalformedAndDuplicateJSONFieldsDoNotPersist(t *testing.T) {
	f := newFixture(t, nil)
	valid, err := json.Marshal(report("GHOSTRECON2PS2", 1))
	require.NoError(t, err)
	// A valid report whose winner also appears earlier: last-wins decoding would accept it.
	duplicate := `{"winner":3,` + string(valid[1:])
	for _, raw := range []string{`{`, duplicate, `[]`, `{"kills":NaN}`} {
		status, value := f.request([]byte(raw), nil)
		expect(t, status, value, 400, `{"error":"invalid-result"}`)
	}
	f.emptyBoard()
}

func TestResponseBodyOrder(t *testing.T) {
	f := newFixture(t, nil)
	conn, err := net.Dial("tcp", f.addr)
	require.NoError(t, err)
	defer conn.Close()
	body, _ := json.Marshal(report("GHOSTRECON2PS2", 1))
	fmt.Fprintf(conn, "POST /v1/results HTTP/1.1\r\nauthorization:  Bearer %s \r\ncontent-length: 000%d\r\n\r\n%s", fixtureKey, len(body), body)
	data, _ := io.ReadAll(conn)
	want := "HTTP/1.0 201 Created\r\nContent-Type: application/json\r\nContent-Length: 33\r\nConnection: close\r\n\r\n" +
		`{"inserted":true,"credited":true}`
	require.Equal(t, want, string(data))
}

func TestRequestFraming(t *testing.T) {
	f := newFixture(t, nil)
	auth := "Authorization: Bearer " + string(fixtureKey) + "\r\n"
	for _, request := range []string{
		"GET /v1/results HTTP/1.0\r\n" + auth + "Content-Length: 2\r\n\r\n{}",
		"POST /v1/results?x HTTP/1.0\r\n" + auth + "Content-Length: 2\r\n\r\n{}",
		"POST /v1/results HTTP/2.0\r\n" + auth + "Content-Length: 2\r\n\r\n{}",
		"POST /v1/results HTTP/1.0\r\n" + auth + auth + "Content-Length: 2\r\n\r\n{}",
		"POST /v1/results HTTP/1.0\r\n" + auth + "Content-Length: 2\r\nnot a header\r\n\r\n{}",
		"POST /v1/results HTTP/1.0\r\n" + auth + "Transfer-Encoding: chunked\r\nContent-Length: 2\r\n\r\n{}",
		"POST /v1/results HTTP/1.0\r\n" + auth + "\r\n{}",
		"POST /v1/results HTTP/1.0\r\n" + auth + "Content-Length: 0\r\n\r\n",
		"POST /v1/results HTTP/1.0\r\n" + auth + "Content-Length: -2\r\n\r\n{}",
		"POST /v1/results HTTP/1.0\r\n" + auth + "Content-Length: 65537\r\n\r\n{}",
		"POST /v1/results HTTP/1.0\r\n" + auth + "Content-Length: 99999999999999999999\r\n\r\n{}",
		"POST /v1/results HTTP/1.0\r\n" + auth + "X-Name: caf\xc3\xa9\r\nContent-Length: 2\r\n\r\n{}",
		"POST /v1/results HTTP/1.0\r\n" + auth + "X-Pad: " + strings.Repeat("a", 8200) + "\r\n\r\n",
		// Incomplete body: answered once the client stops sending.
		"POST /v1/results HTTP/1.0\r\n" + auth + "Content-Length: 10\r\n\r\n{}",
	} {
		status, value := f.rawHalfClose([]byte(request))
		require.Equal(t, 400, status, "%.60q: %v", request, value)
		require.Equal(t, "invalid-result", value["error"], "%.60q: %d", request, status)
	}
	f.emptyBoard()
}

type failingStore struct{ err error }

func (s failingStore) Record(context.Context, ladder.Report) (ladder.Receipt, error) {
	return ladder.Receipt{}, s.err
}

func TestStoreUnavailable(t *testing.T) {
	f := newFixture(t, failingStore{errors.New("connection refused")})
	status, value := f.document(report("GHOSTRECON2PS2", 1))
	expect(t, status, value, 503, `{"error":"result-store-unavailable"}`)
}

func TestServeRefusesNonLoopbackListener(t *testing.T) {
	grant, _ := results.NewGrant("fixture-worker", fixtureKey, "GHOSTRECON2PS2")
	h, err := results.NewHandler(failingStore{}, []results.Grant{grant}, nil)
	require.NoError(t, err)
	listener, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Skip(err)
	}
	err = h.Serve(context.Background(), listener)
	require.ErrorContains(t, err, "loopback")
}

func TestGrantValidation(t *testing.T) {
	for _, c := range []struct {
		worker   string
		secret   []byte
		products []string
	}{
		{"bad worker", fixtureKey, []string{"P"}},
		{"w", []byte("short"), []string{"P"}},
		{"w", bytes.Repeat([]byte("a"), 257), []string{"P"}},
		{"w", append([]byte("space in the key material for tests "), fixtureKey...), []string{"P"}},
		{"w", fixtureKey, nil},
		{"w", fixtureKey, []string{"bad product"}},
	} {
		_, err := results.NewGrant(c.worker, c.secret, c.products...)
		require.Error(t, err, "grant %q accepted", c.worker)
	}
	a, _ := results.NewGrant("a", fixtureKey, "P")
	b, _ := results.NewGrant("b", fixtureKey, "P")
	a2, _ := results.NewGrant("a", append([]byte("x"), fixtureKey...), "P")
	for _, grants := range [][]results.Grant{nil, {a, b}, {a, a2}, {{}}} {
		_, err := results.NewHandler(failingStore{}, grants, nil)
		require.Error(t, err, "handler grants %v accepted", grants)
	}
	s := fmt.Sprintf("%v %+v %#v %s", a, a, a, a)
	require.NotContains(t, s, string(fixtureKey), "secret formatted")
}

// exhaustedListener fails its first Accepts with EMFILE, as when the process
// is out of file descriptors.
type exhaustedListener struct {
	net.Listener
	failures atomic.Int32
}

func (l *exhaustedListener) Accept() (net.Conn, error) {
	if l.failures.Add(-1) >= 0 {
		return nil, &net.OpError{Op: "accept", Net: "tcp", Err: os.NewSyscallError("accept", syscall.EMFILE)}
	}
	return l.Listener.Accept()
}

func TestServeRetriesTemporaryAcceptErrors(t *testing.T) {
	grant, err := results.NewGrant("fixture-worker", fixtureKey, "GHOSTRECON2PS2")
	require.NoError(t, err)
	h, err := results.NewHandler(failingStore{}, []results.Grant{grant}, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	inner, err := results.Listen(0)
	require.NoError(t, err)
	listener := &exhaustedListener{Listener: inner}
	listener.failures.Store(3)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.Serve(ctx, listener) }()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	status, value := resultstest.RawHalfClose(t, inner.Addr().String(), []byte("GET / HTTP/1.0\r\n\r\n"))
	expect(t, status, value, 400, `{"error":"invalid-result"}`)
}
