// Package resultstest holds the results API tests' fixtures: a worker key,
// a valid report document and raw HTTP/1.0 exchanges with a listener. It
// does not import the results package, so the package's own tests can use
// it too.
package resultstest

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/ladder"
)

// FixtureKey is the fixture worker's key material.
var FixtureKey = []byte("fixture-key-material-for-loopback-tests-only")

// Report is a valid ranked report document from fixture-worker: First
// (team 2, 3 kills) and Second (team 3, 1 kill), team 2 wins.
func Report(product string, round int) map[string]any {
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

// PostRequest is an authorized POST of body to the results endpoint; a nil
// key uses FixtureKey.
func PostRequest(body, key []byte) []byte {
	if key == nil {
		key = FixtureKey
	}
	return []byte("POST /v1/results HTTP/1.0\r\nAuthorization: Bearer " + string(key) +
		"\r\nContent-Length: " + strconv.Itoa(len(body)) + "\r\n\r\n" + string(body))
}

// Raw sends request to addr and returns the status code and decoded JSON
// body, checking the response's exact header framing.
func Raw(t testing.TB, addr string, request []byte) (int, map[string]any) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	conn.Write(request)
	data, err := io.ReadAll(conn)
	require.NoError(t, err)
	header, body, ok := bytes.Cut(data, []byte("\r\n\r\n"))
	require.True(t, ok, "response %q", data)
	lines := strings.Split(string(header), "\r\n")
	require.Len(t, lines, 4, "response header %q", header)
	require.True(t, strings.HasPrefix(lines[0], "HTTP/1.0 "), "response header %q", header)
	require.Equal(t, "Content-Type: application/json", lines[1], "response header %q", header)
	require.Equal(t, "Content-Length: "+strconv.Itoa(len(body)), lines[2], "response header %q", header)
	require.Equal(t, "Connection: close", lines[3], "response header %q", header)
	status, _ := strconv.Atoi(strings.Fields(lines[0])[1])
	var value map[string]any
	require.NoError(t, json.Unmarshal(body, &value), "body %q", body)
	return status, value
}

// RawHalfClose sends request to addr, closes the write side and returns
// whatever status and JSON body come back (0 and nil when absent).
func RawHalfClose(t testing.TB, addr string, request []byte) (int, map[string]any) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	conn.Write(request)
	conn.(*net.TCPConn).CloseWrite()
	data, err := io.ReadAll(conn)
	require.NoError(t, err, "read")
	_, body, _ := bytes.Cut(data, []byte("\r\n\r\n"))
	var value map[string]any
	json.Unmarshal(body, &value)
	status := 0
	if fields := strings.Fields(string(data)); len(fields) > 1 {
		status, _ = strconv.Atoi(fields[1])
	}
	return status, value
}

// Expect checks a response's status and its body re-encoded as JSON.
func Expect(t testing.TB, status int, body map[string]any, wantStatus int, want string) {
	t.Helper()
	got, _ := json.Marshal(body)
	require.Equal(t, wantStatus, status, "body %s", got)
	require.Equal(t, want, string(got), "status %d", status)
}
