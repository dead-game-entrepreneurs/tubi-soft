// Package statstest checks /api/v1/stats documents against the shared revival-stats/v1 schema
// (testdata/stats-v1.schema.json, a verbatim copy of the contract in docs/stats-api.md).
package statstest

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubi-soft/internal/service/stats"
	"github.com/dead-game-entrepreneurs/tubi-soft/tests/support/titletest"
)

//go:embed testdata/stats-v1.schema.json
var schemaJSON []byte

// Schema compiles the shared schema with format assertions (date-time) enabled.
func Schema(t testing.TB) *jsonschema.Schema {
	t.Helper()
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(schemaJSON))
	require.NoError(t, err)
	c := jsonschema.NewCompiler()
	c.AssertFormat()
	require.NoError(t, c.AddResource("stats-v1.schema.json", doc))
	schema, err := c.Compile("stats-v1.schema.json")
	require.NoError(t, err)
	return schema
}

// Validate checks body against the schema and decodes it.
func Validate(t testing.TB, body []byte) stats.Document {
	t.Helper()
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(body))
	require.NoError(t, err, "stats body %s", body)
	require.NoError(t, Schema(t).Validate(value), "stats body %s", body)
	var doc stats.Document
	require.NoError(t, json.Unmarshal(body, &doc))
	return doc
}

// RequireAbsent fails if any of the given names or addresses appears in body, in any case.
func RequireAbsent(t testing.TB, body []byte, private ...string) {
	t.Helper()
	lower := strings.ToLower(string(body))
	for _, text := range private {
		require.NotContains(t, lower, strings.ToLower(text), "the stats document must not carry %q", text)
	}
}

// Title builds and validates the document for one titletest harness.
func Title(t testing.TB, h *titletest.Harness) (stats.Game, []byte) {
	t.Helper()
	body, err := stats.Build([]stats.Title{{Info: *h.RT.Info, RT: h.RT, Lobby: h.Title.Lobby}}, time.Now())
	require.NoError(t, err)
	doc := Validate(t, body)
	require.Len(t, doc.Games, 1)
	return doc.Games[0], body
}
