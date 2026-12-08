package gr2_test

// Ports of the GR2 cases in ProfileTests (tests/test_games.py), and the
// composition the old profile flags described.

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/gr2"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/gsconnect"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/ladder"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/title"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/titletest"
)

const xiiiProduct = "XIIIPS2US"

func strs(texts ...string) []gs.Value { return game.Strs(texts...) }

func build(t *testing.T, env title.Env) title.Services {
	t.Helper()
	if env.Info.Slug == "" {
		env.Info = gr2.Info
	}
	if env.Getenv == nil {
		env.Getenv = func(string) (string, bool) { return "", false }
	}
	svcs, err := gr2.Definition().Build(env)
	require.NoError(t, err)
	return svcs
}

func codec() *gr2.LobbyCodec { return gr2.NewLobbyCodec(gr2.Info, false) }

func TestGR2UsesItsNativeINIDialect(t *testing.T) {
	body := gsconnect.Body(&gr2.Info, "192.0.2.1", 30010, 30011, "192.0.2.1", 30012, 0)
	want := "[Servers]\r\nRouterIP0=192.0.2.1\r\nRouterPort0=30010\r\n" +
		"RouterLauncherPort0=30011\r\nNATServerIP0=192.0.2.1\r\nNATServerPort0=30012\r\n"
	require.Equal(t, want, string(body))
	require.Less(t, len(body), 1460)
}

func TestDefinitionIsDiscoveryOnlyByDefault(t *testing.T) {
	svcs := build(t, title.Env{})
	l := svcs.Lobby
	require.NotNil(t, l)
	require.True(t, l.Discovery, "discovery")
	require.False(t, l.Rooms, "rooms")
	require.False(t, l.LobbyCreate, "lobby create")
	require.False(t, l.Members, "members")
	require.Nil(t, l.Dedicated, "dedicated")
	require.False(t, l.IgnoreLateGameReports, "ignore late game reports")
	c, ok := l.Codec.(*gr2.LobbyCodec)
	require.True(t, ok, "codec %T", l.Codec)
	require.False(t, c.Rooms, "codec rooms")
	p := svcs.Proxy
	require.NotNil(t, p)
	require.Equal(t, []string{"ladderquery"}, p.Services)
	require.Equal(t, "GR2PS21.0", p.SDKVersion)
	require.NotNil(t, p.Rankings, "proxy rankings")
	require.NotNil(t, svcs.Router.Notices, "router notices")
	require.Nil(t, svcs.Router.AccountFailure, "router account failure")
	require.NotNil(t, svcs.Friends)
	require.False(t, svcs.Friends.Full, "full friends")
	require.Nil(t, svcs.HostChannel, "host channel")
	require.Nil(t, svcs.Match, "match")
	require.False(t, svcs.NATBigEndian, "NAT big-endian")
	require.False(t, svcs.Chat, "chat")
	require.Equal(t, title.Connectivity{Dedicated: true}, svcs.Connectivity, "connectivity")
	// An empty setting is not a worker directory.
	svcs = build(t, title.Env{Getenv: func(name string) (string, bool) { return "", name == gr2.WorkerStateSetting }})
	require.False(t, svcs.Lobby.Rooms, "empty worker path enabled rooms")
	require.Nil(t, svcs.Lobby.Dedicated, "empty worker path enabled dedicated rooms")
}

func TestWorkerDirectoryEnablesDedicatedRooms(t *testing.T) {
	svcs := build(t, title.Env{Getenv: func(name string) (string, bool) {
		if name == gr2.WorkerStateSetting {
			return "/nonexistent/worker.json", true
		}
		return "", false
	}})
	l := svcs.Lobby
	require.True(t, l.Discovery, "discovery")
	require.True(t, l.Rooms, "rooms")
	require.False(t, l.LobbyCreate, "lobby create")
	require.NotNil(t, l.Dedicated, "dedicated")
	require.True(t, l.IgnoreLateGameReports, "ignore late game reports")
	require.True(t, l.Codec.(*gr2.LobbyCodec).Rooms, "codec without rooms")
	require.Nil(t, l.Dedicated(), "missing worker advertised")
}

func TestLoginNoticesUseTheConfiguredNews(t *testing.T) {
	info := gr2.Info
	info.News = [2]string{"Headline", "Body"}
	svcs := build(t, title.Env{Info: info})
	notices, err := svcs.Router.Notices(strs("de"))
	require.NoError(t, err)
	titletest.RequireValues(t, strs("Headline", "Body"), notices)
}

func TestRankingsUseTheNativeStoreOnlyWhenEnabled(t *testing.T) {
	memory := storage.NewMemory()
	query := []gs.Value{gs.S("1"), gs.L(gs.S("900"), gs.S(gr2.Info.Product), gs.S("0"), gs.S("0"),
		gs.L(gs.S("4"), gs.L(gs.S("First"))), gs.L(gs.L(), gs.L(), gs.L()))}
	empty := []gs.Value{gs.S("1"), gs.L(gs.S("900"), gs.S("0"), gs.L(), gs.L())}
	for _, l := range []*ladder.Ladder{nil, ladder.New(memory)} {
		svcs := build(t, title.Env{Rankings: l})
		got, err := svcs.Proxy.Rankings(t.Context(), query, "First")
		require.NoError(t, err, "rankings %v", l != nil)
		titletest.RequireValues(t, empty, got, "rankings %v", l != nil)
		_, err = svcs.Proxy.Rankings(t.Context(), strs("2"), "First")
		require.Error(t, err, "invalid query accepted")
	}
}

func TestGR2DoesNotInheritXIIIRoomSchemas(t *testing.T) {
	h := titletest.New(t, gr2.Definition(), nil)
	fields := []gs.Value{gs.S("12"), gs.S("1"), gs.L(
		gs.S("launcher"), gs.S("1"), gs.S("Same name"), gs.S(gr2.Info.Product), gs.S("6"), gs.S("16"), gs.S("0"),
		gs.B([]byte("opaque")), gs.B([]byte{0}), gs.S(""), gs.S("1.0"), gs.S("fixture-sdk"), gs.S("8208"),
		gs.S("192.0.2.2"), gs.S("7777"), gs.B(nil))}
	h.Locked(func() {
		_, err := h.Title.Lobby.Register("shared", "192.0.2.2", fields)
		require.ErrorIs(t, err, game.ErrUnsupported, "register")
		children, err := h.Title.Lobby.Children("")
		require.NoError(t, err)
		require.Empty(t, children)
	})
	// Even with rooms enabled, GR2 has no launcher registration schema.
	rooms := gr2.NewLobbyCodec(gr2.Info, true)
	_, err := rooms.Registration(fields, "192.0.2.2")
	require.ErrorIs(t, err, game.ErrUnsupported, "registration")
	_, err = rooms.LauncherGroups()
	require.ErrorIs(t, err, game.ErrUnsupported, "launcher groups")
}

func TestRoomHooksRequireRooms(t *testing.T) {
	c := codec()
	_, err := c.GroupFlags("8")
	require.ErrorIs(t, err, game.ErrUnsupported, "group flags")
	rooms := gr2.NewLobbyCodec(gr2.Info, true)
	flags, err := rooms.GroupFlags("8")
	require.NoError(t, err)
	require.Equal(t, "8", flags)
}

func TestGR2DiscoveryUsesItsOwnProductAndFourteenFieldFolder(t *testing.T) {
	c := codec()
	require.NoError(t, c.DiscoveryLogin(strs("GHOSTRECON2PS2")))
	for _, fields := range [][]gs.Value{nil, strs(xiiiProduct), strs(gr2.Info.Product, "extra")} {
		require.Error(t, c.DiscoveryLogin(fields), "discovery accepted %v", fields)
	}
	parent, err := c.ParentLobby(0)
	require.NoError(t, err)
	want := append(strs("0", "Ghost Recon 2", "1", "1", "0", "0", "1", "", "", "GHOSTRECON2PS2"),
		gs.B(nil), gs.S("0"), gs.S("8"), gs.S("0"))
	titletest.RequireValues(t, want, parent)
}

func TestGR2LoginNoticesUseTheNativeLanguageAndTwoStringRecord(t *testing.T) {
	for _, language := range []string{"en", "de", "fr", "es", "it"} {
		notices, err := gr2.LoginNotices(gr2.Info, strs(language))
		require.NoError(t, err, language)
		titletest.RequireValues(t, strs("", ""), notices, language)
	}
	for _, fields := range [][]gs.Value{nil, strs("en", "extra"), {gs.B([]byte("en"))},
		{gs.L(gs.S("en"))}, strs("unknown")} {
		_, err := gr2.LoginNotices(gr2.Info, fields)
		require.Error(t, err, "notices for %v", fields)
	}
}

func TestGR2ParentJoinIsIndependentOfGameRoomsAndValidatesItsFields(t *testing.T) {
	c := codec()
	for _, option := range []string{"0", "1", "256", "4294967295"} {
		result, err := c.JoinParentLobby(strs("1", "", option))
		require.NoError(t, err, "option %s", option)
		titletest.RequireValues(t, strs("1", ""), result, "option %s", option)
	}
	for _, fields := range [][]gs.Value{nil, strs("1", ""), strs("1000", "", "0"),
		strs("1", "password", "0"), {gs.S("1"), gs.S(""), gs.B([]byte("0"))}, strs("1", "", "-1")} {
		_, err := c.JoinParentLobby(fields)
		require.Error(t, err, "join accepted %v", fields)
	}
}

func TestGR2ParentPlayerDataMatchesItsFixedNativeRecordSize(t *testing.T) {
	c := codec()
	record := make([]byte, 28)
	for i := range record {
		record[i] = byte(i)
	}
	got, err := c.ParentPlayerInfo([]gs.Value{gs.B(record)})
	require.NoError(t, err)
	require.Equal(t, record, got)
	for _, fields := range [][]gs.Value{nil, {gs.B(record), gs.B(record)}, strs("text"),
		{gs.B(make([]byte, 27))}, {gs.B(make([]byte, 29))}} {
		_, err := c.ParentPlayerInfo(fields)
		require.Error(t, err, "record accepted %v", fields)
	}
}
