package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests stay in-package: they build expected output from the handler's
// unexported token function.

func TestPseudonymizeCandidates(t *testing.T) {
	h := NewPrivacyHandler(slog.DiscardHandler)
	p := func(s string) string { return h.token(s) }
	for in, want := range map[string]string{
		"":                                "",
		"no addresses 1.2.3":              "no addresses 1.2.3",
		"192.0.2.2:3658":                  p("192.0.2.2") + ":3658",
		"('192.0.2.2', 3658)":             "('" + p("192.0.2.2") + "', 3658)",
		"a 198.51.100.1 b 198.51.100.2 a": "a " + p("198.51.100.1") + " b " + p("198.51.100.2") + " a",
		"999.1.1.1 and 256.0.0.1":         "999.1.1.1 and 256.0.0.1",
		"01.2.3.4":                        "01.2.3.4",
		"203.0.113.4.5":                   p("203.0.113.4") + ".5",
		"1234.5.6.7":                      "1234.5.6.7",
		"1.2.3.4567":                      "1.2.3.4567",
		"1234.203.0.113.8":                "1234." + p("203.0.113.8"),
		"999.203.0.113.4":                 "999." + p("203.0.113.4"),
		"v192.0.2.9 x_192.0.2.9":          "v" + p("192.0.2.9") + " x_" + p("192.0.2.9"),
		"0.0.0.0 255.255.255.255":         p("0.0.0.0") + " " + p("255.255.255.255"),
		"[::ffff:192.0.2.2]:1":            "[::ffff:" + p("192.0.2.2") + "]:1",
		"version 1.10 at 12.30.45.999":    "version 1.10 at 12.30.45.999",
	} {
		assert.Equal(t, want, h.Pseudonymize(in), "%q", in)
	}
}

func TestLoggerRewritesMessagesAndAttributes(t *testing.T) {
	var buf bytes.Buffer
	log := NewLogger(&buf, slog.LevelInfo)
	h := log.Handler().(*PrivacyHandler)
	tcp := &net.TCPAddr{IP: net.ParseIP("192.0.2.20"), Port: 3658}
	log.With("listener", "192.0.2.21:30000").WithGroup("conn").Info("accepted 192.0.2.22",
		"peer", tcp,
		"addrport", netip.MustParseAddrPort("192.0.2.23:1"),
		"err", errors.New("read tcp 192.0.2.24:1->192.0.2.25:2: reset"),
		slog.Group("nat", "public", "192.0.2.26"),
		"list", []string{"192.0.2.27"},
		"port", 3658, "ok", true)
	log.Debug("hidden 192.0.2.28")
	out := buf.String()
	for i := 20; i <= 28; i++ {
		require.NotContains(t, out, "192.0.2."+string(rune('0'+i/10))+string(rune('0'+i%10)), "address leaked")
	}
	require.Equal(t, 1, strings.Count(out, "\n"), "debug record written at info level: %s", out)
	var record map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &record))
	conn := record["conn"].(map[string]any)
	want := map[string]any{
		"msg":      "accepted " + h.token("192.0.2.22"),
		"listener": h.token("192.0.2.21") + ":30000",
	}
	wantConn := map[string]any{
		"peer":     h.token("192.0.2.20") + ":3658",
		"addrport": h.token("192.0.2.23") + ":1",
		"err":      "read tcp " + h.token("192.0.2.24") + ":1->" + h.token("192.0.2.25") + ":2: reset",
		"nat":      map[string]any{"public": h.token("192.0.2.26")},
		"list":     "[" + h.token("192.0.2.27") + "]",
		"port":     float64(3658),
		"ok":       true,
	}
	for k, v := range want {
		assert.Equal(t, v, record[k], k)
	}
	for k, v := range wantConn {
		got, _ := json.Marshal(conn[k])
		assert.Equal(t, mustJSON(v), string(got), "conn.%s", k)
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
