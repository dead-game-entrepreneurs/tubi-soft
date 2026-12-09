//go:build unix

package results_test

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/results"
)

func TestLoadGrantsRefusesAFIFOWithoutBlocking(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, syscall.Mkfifo(filepath.Join(dir, "fifo.key"), 0o600))
	keyring := filepath.Join(dir, "keyring.json")
	require.NoError(t, os.WriteFile(keyring,
		[]byte(`[{"worker":"one","key_file":"fifo.key","products":["P"]}]`), 0o600))
	done := make(chan error, 1)
	go func() { _, err := results.LoadGrants(keyring); done <- err }()
	select {
	case err := <-done:
		require.ErrorContains(t, err, "not a regular file")
	case <-time.After(5 * time.Second):
		require.FailNow(t, "LoadGrants blocked opening a FIFO with no writer")
	}
}
