package results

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
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/ladder"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

// Ported from the ResultsAPITests in tests/test_ladder.py, plus keyring and
// request-framing checks of results_api.py.

var fixtureKey = []byte("fixture-key-material-for-loopback-tests-only")

func report(product string, round int) map[string]any {
	players := []any{}
	for _, p := range []struct {
		slot  int
		name  string
		team  int
		kills int
	}{{0, "First", 2, 3}, {1, "Second", 3, 1}} {
		players = append(players, map[string]any{"slot": p.slot, "account": p.name, "team": p.team, "stats": map[string]any{
			"kills": p.kills, "deaths": 1, "team_kills": 0, "suicides": 0, "shots": 4, "hits": 5, "play_ms": 1000, "rounds_won": 0}})
	}
	return map[string]any{"schema": ladder.Schema, "product": product, "mode": "assault", "worker": "fixture-worker",
		"match": "fixture-match", "round": round, "winner": 2, "ranked": true, "players": players}
}

type fixture struct {
	t       *testing.T
	addr    string
	ladder  *ladder.Ladder
	handler *Handler
}

func newFixture(t *testing.T, store Recorder) *fixture {
	t.Helper()
	memory := storage.NewMemory()
	for _, name := range []string{"First", "Second"} {
		if ok, err := memory.CreateAccount(context.Background(), name, "fixture-password"); !ok || err != nil {
			t.Fatal(err)
		}
	}
	l := ladder.New(memory)
	if store == nil {
		store = l
	}
	grant, err := NewGrant("fixture-worker", fixtureKey, "GHOSTRECON2PS2")
	if err != nil {
		t.Fatal(err)
	}
	h, err := NewHandler(store, []Grant{grant}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	listener, err := Listen(0)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.Serve(ctx, listener) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	return &fixture{t: t, addr: listener.Addr().String(), ladder: l, handler: h}
}

// raw sends bytes and returns the status code and decoded JSON body.
func (f *fixture) raw(request []byte) (int, map[string]any) {
	f.t.Helper()
	conn, err := net.Dial("tcp", f.addr)
	if err != nil {
		f.t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	conn.Write(request)
	data, err := io.ReadAll(conn)
	if err != nil {
		f.t.Fatal(err)
	}
	header, body, ok := bytes.Cut(data, []byte("\r\n\r\n"))
	if !ok {
		f.t.Fatalf("response %q", data)
	}
	lines := strings.Split(string(header), "\r\n")
	if !strings.HasPrefix(lines[0], "HTTP/1.0 ") || len(lines) != 4 || lines[1] != "Content-Type: application/json" ||
		lines[2] != "Content-Length: "+strconv.Itoa(len(body)) || lines[3] != "Connection: close" {
		f.t.Fatalf("response header %q", header)
	}
	status, _ := strconv.Atoi(strings.Fields(lines[0])[1])
	var value map[string]any
	if err := json.Unmarshal(body, &value); err != nil {
		f.t.Fatalf("body %q: %v", body, err)
	}
	return status, value
}

func (f *fixture) request(body []byte, key []byte) (int, map[string]any) {
	f.t.Helper()
	if key == nil {
		key = fixtureKey
	}
	return f.raw([]byte("POST /v1/results HTTP/1.0\r\nAuthorization: Bearer " + string(key) +
		"\r\nContent-Length: " + strconv.Itoa(len(body)) + "\r\n\r\n" + string(body)))
}

func (f *fixture) document(doc map[string]any) (int, map[string]any) {
	f.t.Helper()
	body, err := json.Marshal(doc)
	if err != nil {
		f.t.Fatal(err)
	}
	return f.request(body, nil)
}

func (f *fixture) emptyBoard() {
	f.t.Helper()
	rows, err := f.ladder.Leaderboard(context.Background(), "GHOSTRECON2PS2", "", 100, 0)
	if err != nil || len(rows) != 0 {
		f.t.Fatalf("board %+v %v", rows, err)
	}
}

func expect(t *testing.T, status int, body map[string]any, wantStatus int, want string) {
	t.Helper()
	got, _ := json.Marshal(body)
	if status != wantStatus || string(got) != want {
		t.Fatalf("got %d %s, want %d %s", status, got, wantStatus, want)
	}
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
	for _, raw := range []string{`{`, `{"schema":"one","schema":"two"}`, `[]`, `{"kills":NaN}`} {
		status, value := f.request([]byte(raw), nil)
		expect(t, status, value, 400, `{"error":"invalid-result"}`)
	}
	f.emptyBoard()
}

func TestResponseBodyOrder(t *testing.T) {
	f := newFixture(t, nil)
	conn, err := net.Dial("tcp", f.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	body, _ := json.Marshal(report("GHOSTRECON2PS2", 1))
	fmt.Fprintf(conn, "POST /v1/results HTTP/1.1\r\nauthorization:  Bearer %s \r\ncontent-length: 000%d\r\n\r\n%s", fixtureKey, len(body), body)
	data, _ := io.ReadAll(conn)
	want := "HTTP/1.0 201 Created\r\nContent-Type: application/json\r\nContent-Length: 33\r\nConnection: close\r\n\r\n" +
		`{"inserted":true,"credited":true}`
	if string(data) != want {
		t.Fatalf("response %q", data)
	}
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
		if status != 400 || value["error"] != "invalid-result" {
			t.Fatalf("%.60q: %d %v", request, status, value)
		}
	}
	f.emptyBoard()
}

// rawHalfClose sends a request and closes the write side.
func (f *fixture) rawHalfClose(request []byte) (int, map[string]any) {
	f.t.Helper()
	conn, err := net.Dial("tcp", f.addr)
	if err != nil {
		f.t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	conn.Write(request)
	conn.(*net.TCPConn).CloseWrite()
	data, err := io.ReadAll(conn)
	if err != nil {
		f.t.Fatalf("read: %v", err)
	}
	_, body, _ := bytes.Cut(data, []byte("\r\n\r\n"))
	var value map[string]any
	json.Unmarshal(body, &value)
	status := 0
	if fields := strings.Fields(string(data)); len(fields) > 1 {
		status, _ = strconv.Atoi(fields[1])
	}
	return status, value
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

type blockingStore struct{ release chan struct{} }

func (s blockingStore) Record(context.Context, ladder.Report) (ladder.Receipt, error) {
	<-s.release
	return ladder.Receipt{Inserted: true, Credited: true}, nil
}

func TestCapacity(t *testing.T) {
	store := blockingStore{make(chan struct{})}
	f := newFixture(t, store)
	body, _ := json.Marshal(report("GHOSTRECON2PS2", 1))
	request := "POST /v1/results HTTP/1.0\r\nAuthorization: Bearer " + string(fixtureKey) +
		"\r\nContent-Length: " + strconv.Itoa(len(body)) + "\r\n\r\n" + string(body)
	results := make(chan int, maxActive)
	for range maxActive {
		go func() {
			status, _ := f.rawHalfClose([]byte(request))
			results <- status
		}()
	}
	// Wait until every slot is taken.
	for deadline := time.Now().Add(5 * time.Second); f.handler.active.Load() < maxActive; {
		if time.Now().After(deadline) {
			t.Fatalf("%d active", f.handler.active.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
	status, value := f.rawHalfClose([]byte(request))
	expect(t, status, value, 503, `{"error":"capacity"}`)
	close(store.release)
	for range maxActive {
		if status := <-results; status != 201 {
			t.Fatalf("admitted request: %d", status)
		}
	}
}

func TestServeRefusesNonLoopbackListener(t *testing.T) {
	grant, _ := NewGrant("fixture-worker", fixtureKey, "GHOSTRECON2PS2")
	h, err := NewHandler(failingStore{}, []Grant{grant}, nil)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Skip(err)
	}
	if err := h.Serve(context.Background(), listener); err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatalf("serve: %v", err)
	}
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
		if _, err := NewGrant(c.worker, c.secret, c.products...); err == nil {
			t.Fatalf("grant %q accepted", c.worker)
		}
	}
	a, _ := NewGrant("a", fixtureKey, "P")
	b, _ := NewGrant("b", fixtureKey, "P")
	a2, _ := NewGrant("a", append([]byte("x"), fixtureKey...), "P")
	for _, grants := range [][]Grant{nil, {a, b}, {a, a2}, {{}}} {
		if _, err := NewHandler(failingStore{}, grants, nil); err == nil {
			t.Fatalf("handler grants %v accepted", grants)
		}
	}
	if s := fmt.Sprintf("%v %+v %#v %s", a, a, a, a); strings.Contains(s, string(fixtureKey)) {
		t.Fatalf("secret formatted: %s", s)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLoadGrants(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "one.key"), "\n "+string(fixtureKey)+"\n")
	writeFile(t, filepath.Join(dir, "two.key"), "x"+string(fixtureKey))
	keyring := filepath.Join(dir, "keyring.json")
	abs := filepath.Join(dir, "two.key")
	writeFile(t, keyring, `[{"worker":"one","key_file":"one.key","products":["GHOSTRECON2PS2"]},
		{"worker":"two","key_file":"`+abs+`","products":["XIIIPS2US","GHOSTRECON2PS2"]}]`)
	grants, err := LoadGrants(keyring)
	if err != nil {
		t.Fatal(err)
	}
	if len(grants) != 2 || grants[0].Worker() != "one" || string(grants[0].secret) != string(fixtureKey) ||
		grants[1].Worker() != "two" || len(grants[1].Products()) != 2 {
		t.Fatalf("grants %v", grants)
	}
	// Relative key files resolve next to the keyring, wherever it is opened from.
	link := filepath.Join(t.TempDir(), "keyring.json")
	if err := os.Symlink(keyring, link); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadGrants(link); err != nil {
		t.Fatalf("symlinked keyring: %v", err)
	}

	writeFile(t, filepath.Join(dir, "big.key"), strings.Repeat("a", 257))
	for name, content := range map[string]string{
		"not a list":        `{"worker":"one","key_file":"one.key","products":["P"]}`,
		"empty":             `[]`,
		"too many":          "[" + strings.Repeat(`{"worker":"one","key_file":"one.key","products":["P"]},`, 32) + `{"worker":"one","key_file":"one.key","products":["P"]}]`,
		"extra field":       `[{"worker":"one","key_file":"one.key","products":["P"],"x":1}]`,
		"missing field":     `[{"worker":"one","key_file":"one.key"}]`,
		"products string":   `[{"worker":"one","key_file":"one.key","products":"P"}]`,
		"no products":       `[{"worker":"one","key_file":"one.key","products":[]}]`,
		"worker number":     `[{"worker":1,"key_file":"one.key","products":["P"]}]`,
		"missing key":       `[{"worker":"one","key_file":"absent.key","products":["P"]}]`,
		"key too large":     `[{"worker":"one","key_file":"big.key","products":["P"]}]`,
		"duplicate worker":  `[{"worker":"one","key_file":"one.key","products":["P"]},{"worker":"one","key_file":"two.key","products":["P"]}]`,
		"duplicate secret":  `[{"worker":"one","key_file":"one.key","products":["P"]},{"worker":"two","key_file":"one.key","products":["P"]}]`,
		"malformed":         `[`,
		"oversized keyring": `[` + strings.Repeat(" ", 16384) + `]`,
	} {
		writeFile(t, keyring, content)
		if _, err := LoadGrants(keyring); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
	if _, err := LoadGrants(filepath.Join(dir, "absent.json")); err == nil {
		t.Fatal("missing keyring accepted")
	}
}
