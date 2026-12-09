package title_test

import (
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/bia"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/eib"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/gr2"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/r6"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/rod"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/xiii"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/relay"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/title"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/lobbytest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/servicetest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/titletest"
)

func assemble(t *testing.T, svcs title.Services) error {
	t.Helper()
	h := servicetest.New(t, lobbytest.XIIIInfo, nil)
	_, err := title.Assemble(h.RT, servicetest.Key(t), svcs)
	return err
}

func withLobby(conn title.Connectivity) title.Services {
	opts := lobbytest.XIIIOptions()
	return title.Services{Lobby: &opts, Connectivity: conn}
}

func TestAssembleRequiresAConnectivityDeclaration(t *testing.T) {
	err := assemble(t, withLobby(title.Connectivity{}))
	require.ErrorContains(t, err, "xiii")
	require.ErrorContains(t, err, "relay codec")
	for name, conn := range map[string]title.Connectivity{
		"dedicated with a codec":   {Dedicated: true, Relay: rod.RelayCodec{}},
		"dedicated with adaptive":  {Dedicated: true, Adaptive: &relay.Adaptive{}},
		"adaptive without a codec": {Adaptive: &relay.Adaptive{}},
	} {
		assert.Error(t, assemble(t, withLobby(conn)), name)
	}
	require.ErrorContains(t, assemble(t, title.Services{Connectivity: title.Connectivity{Relay: rod.RelayCodec{}}}),
		"lobby", "a relay without the lobby")
	require.NoError(t, assemble(t, title.Services{Connectivity: title.Connectivity{Dedicated: true}}))
	require.NoError(t, assemble(t, withLobby(title.Connectivity{Relay: rod.RelayCodec{}})))
	require.NoError(t, assemble(t, withLobby(title.Connectivity{Relay: rod.RelayCodec{},
		Adaptive: &relay.Adaptive{ConnectTimeout: time.Minute}})))
}

func TestEveryRegisteredTitleDeclaresItsConnectivity(t *testing.T) {
	for _, def := range []title.Definition{xiii.Definition(), gr2.Definition(), r6.Definition(), bia.Definition(),
		rod.Definition(), eib.Definition()} {
		h := titletest.New(t, def, nil)
		conn := h.Title.Services.Connectivity
		require.NoError(t, conn.Validate(), def.Info.Slug)
		if conn.Dedicated {
			assert.Zero(t, def.Info.RelayPool, "%s: a dedicated title has a relay pool", def.Info.Slug)
		} else {
			assert.NotZero(t, def.Info.RelayPool, "%s: a peer-hosted title has no relay pool", def.Info.Slug)
			assert.NoError(t, relay.Implemented(conn.Relay), "%s: placeholder relay codec", def.Info.Slug)
		}
	}
}

func TestModeDefaultsAndOverrides(t *testing.T) {
	forced := title.Connectivity{Relay: rod.RelayCodec{}}
	adaptive := title.Connectivity{Relay: rod.RelayCodec{}, Adaptive: &relay.Adaptive{ConnectTimeout: time.Minute}}
	placeholder := title.Connectivity{Relay: relay.Unsupported("xiii")}
	dedicated := title.Connectivity{Dedicated: true}
	for _, tc := range []struct {
		name        string
		conn        title.Connectivity
		requested   string
		want        relay.Mode
		placeholder bool
	}{
		{"no failure signal defaults to relay", forced, "", relay.ModeRelay, false},
		{"a failure signal still defaults to relay", adaptive, "", relay.ModeRelay, false},
		{"adaptive is opt-in", adaptive, "adaptive", relay.ModeAdaptive, false},
		{"direct is an override", forced, "direct", relay.ModeDirect, false},
		{"adaptive direct override", adaptive, "direct", relay.ModeDirect, false},
		{"placeholder codec needs an explicit direct", placeholder, "direct", relay.ModeDirect, true},
		{"dedicated", dedicated, "", "", false},
	} {
		mode, got, err := tc.conn.Mode("rod", tc.requested)
		require.NoError(t, err, tc.name)
		assert.Equal(t, tc.want, mode, tc.name)
		assert.Equal(t, tc.placeholder, got, tc.name)
	}
	for _, tc := range []struct {
		name      string
		conn      title.Connectivity
		requested string
		message   string
	}{
		{"adaptive without a signal", forced, "adaptive", "TUBISOFT_ROD_RELAY_MODE"},
		{"unknown mode", forced, "forced", "TUBISOFT_ROD_RELAY_MODE"},
		{"placeholder unset", placeholder, "", "TUBISOFT_ROD_RELAY_MODE: relay codec not implemented for xiii; set direct"},
		{"placeholder relay", placeholder, "relay", "relay codec not implemented for xiii"},
		{"placeholder adaptive", placeholder, "adaptive", "TUBISOFT_ROD_RELAY_MODE"},
		{"dedicated with a mode", dedicated, "direct", "dedicated"},
	} {
		_, _, err := tc.conn.Mode("rod", tc.requested)
		assert.ErrorContains(t, err, tc.message, tc.name)
	}
}

func TestPlaceholderCodecRefusesToStart(t *testing.T) {
	codec := relay.Unsupported("xiii")
	require.EqualError(t, relay.Implemented(codec), "relay codec not implemented for xiii")
	require.NoError(t, relay.Implemented(rod.RelayCodec{}))
	h := titletest.New(t, xiii.Definition(), nil)
	cfg := &relay.Config{Bind: netip.MustParseAddr("127.0.0.1"), Address: netip.MustParseAddr("192.0.2.1"), First: 40000, Last: 40001}
	r := relay.New(h.RT, cfg, h.Title.Lobby, codec)
	require.EqualError(t, r.Start(t.Context()), "relay codec not implemented for xiii")
}
