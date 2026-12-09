//go:build unix

package gr2

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWorkerFileRejectsAFIFOWithoutBlocking(t *testing.T) {
	path := filepath.Join(t.TempDir(), "worker.json")
	require.NoError(t, syscall.Mkfifo(path, 0o600))
	done := make(chan bool, 1)
	go func() { _, ok := readWorkerFile(path); done <- ok }()
	select {
	case ok := <-done:
		require.False(t, ok, "FIFO accepted")
	case <-time.After(3 * time.Second):
		// Unblock the reader before failing.
		if f, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			f.Close()
		}
		require.FailNow(t, "reading a FIFO without a writer blocked")
	}
}
