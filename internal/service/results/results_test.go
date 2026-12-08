package results

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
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

type blockingStore struct{ release chan struct{} }

func (s blockingStore) Record(context.Context, ladder.Report) (ladder.Receipt, error) {
	<-s.release
	return ladder.Receipt{Inserted: true, Credited: true}, nil
}

func TestCapacity(t *testing.T) {
	store := blockingStore{make(chan struct{})}
	grant, err := NewGrant("fixture-worker", fixtureKey, "GHOSTRECON2PS2")
	require.NoError(t, err)
	h, err := NewHandler(store, []Grant{grant}, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	listener, err := Listen(0)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.Serve(ctx, listener) }()
	t.Cleanup(func() {
		cancel()
		assert.NoError(t, <-done)
	})
	addr := listener.Addr().String()

	body, _ := json.Marshal(resultstest.Report("GHOSTRECON2PS2", 1))
	request := resultstest.PostRequest(body, nil)
	results := make(chan int, maxActive)
	for range maxActive {
		go func() {
			status, _ := resultstest.RawHalfClose(t, addr, request)
			results <- status
		}()
	}
	// Wait until every slot is taken.
	require.Eventually(t, func() bool { return h.active.Load() >= maxActive }, 5*time.Second, 5*time.Millisecond,
		"slots never filled")
	status, value := resultstest.RawHalfClose(t, addr, request)
	resultstest.Expect(t, status, value, 503, `{"error":"capacity"}`)
	close(store.release)
	for range maxActive {
		require.Equal(t, 201, <-results, "admitted request")
	}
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
		_, err := LoadGrants(keyring)
		require.Error(t, err, "%s accepted", name)
	}
	_, err = LoadGrants(filepath.Join(dir, "absent.json"))
	require.Error(t, err, "missing keyring accepted")
}
