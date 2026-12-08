package results

import (
	"context"
	"encoding/json"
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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/ladder"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/resultstest"
)

// The results API tests that read the handler's internals (its admission
// count and grant secrets). The black-box API tests live in
// tests/service/results.

var fixtureKey = resultstest.FixtureKey

// blockingStore records once release is closed, or fails when ctx ends.
type blockingStore struct{ release chan struct{} }

func (s blockingStore) Record(ctx context.Context, _ ladder.Report) (ladder.Receipt, error) {
	select {
	case <-s.release:
		return ladder.Receipt{Inserted: true, Credited: true}, nil
	case <-ctx.Done():
		return ladder.Receipt{}, ctx.Err()
	}
}

// serve runs h on a loopback listener until the test ends; finished closes
// when Serve returns, and cleanup checks its error.
func serve(t *testing.T, h *Handler) (addr string, cancel context.CancelFunc, finished <-chan struct{}) {
	t.Helper()
	listener, err := Listen(0)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var served error
	go func() {
		served = h.Serve(ctx, listener)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
			assert.NoError(t, served)
		case <-time.After(5 * time.Second):
			t.Error("Serve did not return")
		}
	})
	return listener.Addr().String(), cancel, done
}

func newHandler(t *testing.T, store Recorder) *Handler {
	t.Helper()
	grant, err := NewGrant("fixture-worker", fixtureKey, "GHOSTRECON2PS2")
	require.NoError(t, err)
	h, err := NewHandler(store, []Grant{grant}, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	return h
}

// halfClose sends request, closes the write side and returns the status.
func halfClose(addr string, request []byte) (int, error) {
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write(request); err != nil {
		return 0, err
	}
	conn.(*net.TCPConn).CloseWrite()
	data, err := io.ReadAll(conn)
	if err != nil {
		return 0, err
	}
	fields := strings.Fields(string(data))
	if len(fields) < 2 {
		return 0, fmt.Errorf("response %q", data)
	}
	return strconv.Atoi(fields[1])
}

func TestCapacity(t *testing.T) {
	store := blockingStore{make(chan struct{})}
	h := newHandler(t, store)
	addr, _, _ := serve(t, h)

	body, _ := json.Marshal(resultstest.Report("GHOSTRECON2PS2", 1))
	request := resultstest.PostRequest(body, nil)
	type result struct {
		status int
		err    error
	}
	results := make(chan result, maxActive)
	for range maxActive {
		go func() {
			status, err := halfClose(addr, request)
			results <- result{status, err}
		}()
	}
	// Wait until every slot is taken.
	require.Eventually(t, func() bool { return h.active.Load() >= maxActive }, 5*time.Second, 5*time.Millisecond,
		"slots never filled")
	status, value := resultstest.RawHalfClose(t, addr, request)
	resultstest.Expect(t, status, value, 503, `{"error":"capacity"}`)
	close(store.release)
	for range maxActive {
		select {
		case r := <-results:
			require.NoError(t, r.err, "admitted request")
			require.Equal(t, 201, r.status, "admitted request")
		case <-time.After(5 * time.Second):
			require.FailNow(t, "admitted request not answered")
		}
	}
}

func TestRecordIsBoundedByADeadline(t *testing.T) {
	h := newHandler(t, blockingStore{make(chan struct{})})
	h.recordWait = 50 * time.Millisecond
	addr, _, _ := serve(t, h)
	body, _ := json.Marshal(resultstest.Report("GHOSTRECON2PS2", 1))
	status, value := resultstest.Raw(t, addr, resultstest.PostRequest(body, nil))
	resultstest.Expect(t, status, value, 503, `{"error":"result-store-unavailable"}`)
	require.Zero(t, h.active.Load(), "slot kept after the store timed out")
}

func TestCancelClosesAnIdleConnection(t *testing.T) {
	h := newHandler(t, blockingStore{make(chan struct{})})
	addr, cancel, finished := serve(t, h)
	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer conn.Close()
	require.Eventually(t, func() bool { return h.active.Load() == 1 }, 5*time.Second, 5*time.Millisecond,
		"connection never handled")
	cancel()
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "Serve waited for the idle connection's read deadline")
	}
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, err = conn.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF, "idle connection left open")
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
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
	require.NoError(t, err)
	require.Len(t, grants, 2, "grants %v", grants)
	require.Equal(t, "one", grants[0].Worker())
	require.Equal(t, string(fixtureKey), string(grants[0].secret))
	require.Equal(t, "two", grants[1].Worker())
	require.Len(t, grants[1].Products(), 2)
	// Relative key files resolve next to the keyring, wherever it is opened from.
	link := filepath.Join(t.TempDir(), "keyring.json")
	require.NoError(t, os.Symlink(keyring, link))
	_, err = LoadGrants(link)
	require.NoError(t, err, "symlinked keyring")

	writeFile(t, filepath.Join(dir, "big.key"), strings.Repeat("a", 257))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "dir.key"), 0o700))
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
		"key not a file":    `[{"worker":"one","key_file":"dir.key","products":["P"]}]`,
		"duplicate worker":  `[{"worker":"one","key_file":"one.key","products":["P"]},{"worker":"one","key_file":"two.key","products":["P"]}]`,
		"duplicate secret":  `[{"worker":"one","key_file":"one.key","products":["P"]},{"worker":"two","key_file":"one.key","products":["P"]}]`,
		"malformed":         `[`,
		"oversized keyring": `[` + strings.Repeat(" ", 16384) + `]`,
	} {
		writeFile(t, keyring, content)
		_, err := LoadGrants(keyring)
		require.Error(t, err, "%s accepted", name)
	}
	_, err = LoadGrants(filepath.Join(dir, "absent.json"))
	require.Error(t, err, "missing keyring accepted")
}
