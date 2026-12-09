package server

import (
	"bytes"
	"errors"
	"log/slog"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The warning limiter is unexported, so it is tested beside the code.
func TestRefusalWarningsAreBounded(t *testing.T) {
	var out bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&out, nil)).With("game", "test")
	r := &refusals{last: map[string]time.Time{}}
	reason := errors.New("per-address connection limit")
	r.warn(log, "192.0.2.1", "router", reason)
	r.warn(log, "192.0.2.1", "launcher", reason)
	require.Equal(t, 1, strings.Count(out.String(), "\n"), "repeat refusal for one IP logged within the interval")
	require.Contains(t, out.String(), `"level":"WARN","msg":"connection refused","game":"test","ip":"192.0.2.1","listener":"router","reason":"per-address connection limit"`)

	r.last["192.0.2.1"] = time.Now().Add(-refusalInterval)
	r.warn(log, "192.0.2.1", "router", reason)
	require.Equal(t, 2, strings.Count(out.String(), "\n"), "refusal not logged again after the interval")

	for i := len(r.last); i < refusalTable; i++ {
		r.last[netip.AddrFrom4([4]byte{10, 0, byte(i >> 8), byte(i)}).String()] = time.Now()
	}
	r.warn(log, "198.51.100.1", "router", reason)
	require.Equal(t, 2, strings.Count(out.String(), "\n"), "a full table still logged a new address")
	require.Len(t, r.last, refusalTable, "table grew past its bound")
}
