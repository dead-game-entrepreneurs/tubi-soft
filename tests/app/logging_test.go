package app_test

import (
	"bytes"
	"log/slog"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/app"
)

var token = regexp.MustCompile(`^peer-[0-9a-f]{12}$`)

func TestLogIdentifiersHideAddressesAndAreEphemeral(t *testing.T) {
	first := app.NewPrivacyHandler(slog.DiscardHandler)
	got := first.Pseudonymize("peer=192.0.2.2")
	require.NotContains(t, got, "192.0.2.2")
	require.Regexp(t, token, strings.TrimPrefix(got, "peer="))
	require.Equal(t, got, first.Pseudonymize("peer=192.0.2.2"), "not stable")
	require.NotEqual(t, got, app.NewPrivacyHandler(slog.DiscardHandler).Pseudonymize("peer=192.0.2.2"), "identifier is the same in a new handler")
	require.NotEqual(t, first.Pseudonymize("192.0.2.2"), first.Pseudonymize("192.0.2.3"), "different addresses share an identifier")
}

type panicky struct{}

func (*panicky) String() string { panic("boom") }

func TestStringFormSurvivesPanics(t *testing.T) {
	var buf bytes.Buffer
	var p *panicky
	app.NewLogger(&buf, slog.LevelInfo).Info("x", "v", p)
	require.Contains(t, buf.String(), "PANIC")
}
