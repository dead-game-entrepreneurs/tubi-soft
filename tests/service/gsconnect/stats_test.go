package gsconnect_test

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubi-soft/internal/service/gsconnect"
)

func startWithStats(t *testing.T, build func() ([]byte, error)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := gsconnect.New(products, slog.New(slog.DiscardHandler))
	server.Stats = build
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		assert.NoError(t, <-done, "Serve")
	})
	return ln.Addr().String()
}

const statsRequest = "GET /api/v1/stats HTTP/1.0\r\n\r\n"

func TestStatsAreServedAsUncachedJSON(t *testing.T) {
	addr := startWithStats(t, func() ([]byte, error) { return []byte(`{"schema":"revival-stats/v1"}`), nil })
	require.Equal(t, "HTTP/1.0 200 OK\r\nContent-Type: application/json\r\nCache-Control: no-store\r\n"+
		"Content-Length: 29\r\nConnection: close\r\n\r\n{\"schema\":\"revival-stats/v1\"}",
		string(exchange(t, addr, []byte(statsRequest))))
}

func TestStatsFailureIsAServerError(t *testing.T) {
	addr := startWithStats(t, func() ([]byte, error) { return nil, errors.New("fixture failure") })
	require.Contains(t, string(exchange(t, addr, []byte(statsRequest))), "HTTP/1.0 500 Internal Server Error\r\n")
}

func TestStatsAreNotFoundWithoutAProvider(t *testing.T) {
	require.Contains(t, string(exchange(t, start(t), []byte(statsRequest))), "HTTP/1.0 404 Not Found\r\n")
}
