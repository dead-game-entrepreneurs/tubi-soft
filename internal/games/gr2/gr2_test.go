package gr2_test

// Ports of the GR2 cases in ProfileTests (tests/test_games.py), and the
// composition the old profile flags described.

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/gr2"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/gsconnect"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/ladder"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/title"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/title/titletest"
)

const xiiiProduct = "XIIIPS2US"

func strs(texts ...string) []gs.Value { return game.Strs(texts...) }

// show renders values compactly for failure messages.
func show(values []gs.Value) string {
	parts := make([]string, len(values))
	for i, v := range values {
		switch v.Kind {
		case gs.String:
			parts[i] = strconv.Quote(v.Text)
		case gs.Binary:
			parts[i] = "b" + strconv.Quote(string(v.Bytes))
		case gs.List:
			parts[i] = show(v.Items)
		}
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

func build(t *testing.T, env title.Env) title.Services {
	t.Helper()
	if env.Info.Slug == "" {
		env.Info = gr2.Info
	}
	if env.Getenv == nil {
		env.Getenv = func(string) (string, bool) { return "", false }
	}
	svcs, err := gr2.Definition().Build(env)
	if err != nil {
		t.Fatal(err)
	}
	return svcs
}

func codec() *gr2.LobbyCodec { return gr2.NewLobbyCodec(gr2.Info, false) }

func TestGR2UsesItsNativeINIDialect(t *testing.T) {
	body := gsconnect.Body(&gr2.Info, "192.0.2.1", 30010, 30011, "192.0.2.1", 30012, 0)
	want := "[Servers]\r\nRouterIP0=192.0.2.1\r\nRouterPort0=30010\r\n" +
		"RouterLauncherPort0=30011\r\nNATServerIP0=192.0.2.1\r\nNATServerPort0=30012\r\n"
	if string(body) != want || len(body) >= 1460 {
		t.Fatalf("bootstrap %q", body)
	}
}

func TestDefinitionIsDiscoveryOnlyByDefault(t *testing.T) {
	svcs := build(t, title.Env{})
	l := svcs.Lobby
	if l == nil || !l.Discovery || l.Rooms || l.LobbyCreate || l.Members || l.Dedicated != nil || l.IgnoreLateGameReports {
		t.Fatalf("lobby options %+v", l)
	}
	if c, ok := l.Codec.(*gr2.LobbyCodec); !ok || c.Rooms {
		t.Fatalf("codec %T %+v", l.Codec, l.Codec)
	}
	p := svcs.Proxy
	if p == nil || len(p.Services) != 1 || p.Services[0] != "ladderquery" || p.SDKVersion != "GR2PS21.0" || p.Rankings == nil {
		t.Fatalf("proxy %+v", p)
	}
	if svcs.Router.Notices == nil || svcs.Router.AccountFailure != nil {
		t.Fatal("router hooks")
	}
	if svcs.Friends == nil || svcs.Friends.Full {
		t.Fatalf("friends %+v", svcs.Friends)
	}
	if svcs.HostChannel != nil || svcs.Match != nil || svcs.NATBigEndian || svcs.Chat || svcs.Relay != nil {
		t.Fatalf("unexpected services %+v", svcs)
	}
	// An empty setting is not a worker directory.
	svcs = build(t, title.Env{Getenv: func(name string) (string, bool) { return "", name == gr2.WorkerStateSetting }})
	if svcs.Lobby.Rooms || svcs.Lobby.Dedicated != nil {
		t.Fatalf("empty worker path enabled rooms: %+v", svcs.Lobby)
	}
}

func TestWorkerDirectoryEnablesDedicatedRooms(t *testing.T) {
	svcs := build(t, title.Env{Getenv: func(name string) (string, bool) {
		if name == gr2.WorkerStateSetting {
			return "/nonexistent/worker.json", true
		}
		return "", false
	}})
	l := svcs.Lobby
	if !l.Discovery || !l.Rooms || l.LobbyCreate || l.Dedicated == nil || !l.IgnoreLateGameReports {
		t.Fatalf("lobby options %+v", l)
	}
	if c := l.Codec.(*gr2.LobbyCodec); !c.Rooms {
		t.Fatal("codec without rooms")
	}
	if l.Dedicated() != nil {
		t.Fatal("missing worker advertised")
	}
}

func TestLoginNoticesUseTheConfiguredNews(t *testing.T) {
	info := gr2.Info
	info.News = [2]string{"Headline", "Body"}
	svcs := build(t, title.Env{Info: info})
	notices, err := svcs.Router.Notices(strs("de"))
	if err != nil || !game.StringsEqual(notices, "Headline", "Body") {
		t.Fatalf("notices %v %v", notices, err)
	}
}

func TestRankingsUseTheNativeStoreOnlyWhenEnabled(t *testing.T) {
	memory := storage.NewMemory()
	query := []gs.Value{gs.S("1"), gs.L(gs.S("900"), gs.S(gr2.Info.Product), gs.S("0"), gs.S("0"),
		gs.L(gs.S("4"), gs.L(gs.S("First"))), gs.L(gs.L(), gs.L(), gs.L()))}
	empty := []gs.Value{gs.S("1"), gs.L(gs.S("900"), gs.S("0"), gs.L(), gs.L())}
	for _, l := range []*ladder.Ladder{nil, ladder.New(memory)} {
		svcs := build(t, title.Env{Rankings: l})
		got, err := svcs.Proxy.Rankings(t.Context(), query, "First")
		if err != nil || !gs.EqualValues(got, empty) {
			t.Fatalf("rankings %v: %s %v", l != nil, show(got), err)
		}
		if _, err := svcs.Proxy.Rankings(t.Context(), strs("2"), "First"); err == nil {
			t.Fatal("invalid query accepted")
		}
	}
}

func TestGR2DoesNotInheritXIIIRoomSchemas(t *testing.T) {
	h := titletest.New(t, gr2.Definition(), nil)
	fields := []gs.Value{gs.S("12"), gs.S("1"), gs.L(
		gs.S("launcher"), gs.S("1"), gs.S("Same name"), gs.S(gr2.Info.Product), gs.S("6"), gs.S("16"), gs.S("0"),
		gs.B([]byte("opaque")), gs.B([]byte{0}), gs.S(""), gs.S("1.0"), gs.S("fixture-sdk"), gs.S("8208"),
		gs.S("192.0.2.2"), gs.S("7777"), gs.B(nil))}
	h.Locked(func() {
		if _, err := h.Title.Lobby.Register("shared", "192.0.2.2", fields); !errors.Is(err, game.ErrUnsupported) {
			t.Fatalf("register: %v", err)
		}
		if children, err := h.Title.Lobby.Children(""); err != nil || len(children) != 0 {
			t.Fatalf("children %v %v", children, err)
		}
	})
	// Even with rooms enabled, GR2 has no launcher registration schema.
	rooms := gr2.NewLobbyCodec(gr2.Info, true)
	if _, err := rooms.Registration(fields, "192.0.2.2"); !errors.Is(err, game.ErrUnsupported) {
		t.Fatalf("registration: %v", err)
	}
	if _, err := rooms.LauncherGroups(); !errors.Is(err, game.ErrUnsupported) {
		t.Fatalf("launcher groups: %v", err)
	}
}

func TestRoomHooksRequireRooms(t *testing.T) {
	c := codec()
	if _, err := c.GroupFlags("8"); !errors.Is(err, game.ErrUnsupported) {
		t.Fatalf("group flags: %v", err)
	}
	rooms := gr2.NewLobbyCodec(gr2.Info, true)
	if flags, err := rooms.GroupFlags("8"); err != nil || flags != "8" {
		t.Fatalf("group flags %q %v", flags, err)
	}
}

func TestGR2DiscoveryUsesItsOwnProductAndFourteenFieldFolder(t *testing.T) {
	c := codec()
	if err := c.DiscoveryLogin(strs("GHOSTRECON2PS2")); err != nil {
		t.Fatal(err)
	}
	for _, fields := range [][]gs.Value{nil, strs(xiiiProduct), strs(gr2.Info.Product, "extra")} {
		if err := c.DiscoveryLogin(fields); err == nil {
			t.Fatalf("discovery accepted %v", fields)
		}
	}
	parent, err := c.ParentLobby(0)
	if err != nil {
		t.Fatal(err)
	}
	want := append(strs("0", "Ghost Recon 2", "1", "1", "0", "0", "1", "", "", "GHOSTRECON2PS2"),
		gs.B(nil), gs.S("0"), gs.S("8"), gs.S("0"))
	if !gs.EqualValues(parent, want) {
		t.Fatalf("parent %v", parent)
	}
}

func TestGR2LoginNoticesUseTheNativeLanguageAndTwoStringRecord(t *testing.T) {
	for _, language := range []string{"en", "de", "fr", "es", "it"} {
		notices, err := gr2.LoginNotices(gr2.Info, strs(language))
		if err != nil || !game.StringsEqual(notices, "", "") {
			t.Fatalf("%s: %v %v", language, notices, err)
		}
	}
	for _, fields := range [][]gs.Value{nil, strs("en", "extra"), {gs.B([]byte("en"))},
		{gs.L(gs.S("en"))}, strs("unknown")} {
		if _, err := gr2.LoginNotices(gr2.Info, fields); err == nil {
			t.Fatalf("notices for %v", fields)
		}
	}
}

func TestGR2ParentJoinIsIndependentOfGameRoomsAndValidatesItsFields(t *testing.T) {
	c := codec()
	for _, option := range []string{"0", "1", "256", "4294967295"} {
		result, err := c.JoinParentLobby(strs("1", "", option))
		if err != nil || !game.StringsEqual(result, "1", "") {
			t.Fatalf("option %s: %v %v", option, result, err)
		}
	}
	for _, fields := range [][]gs.Value{nil, strs("1", ""), strs("1000", "", "0"),
		strs("1", "password", "0"), {gs.S("1"), gs.S(""), gs.B([]byte("0"))}, strs("1", "", "-1")} {
		if _, err := c.JoinParentLobby(fields); err == nil {
			t.Fatalf("join accepted %v", fields)
		}
	}
}

func TestGR2ParentPlayerDataMatchesItsFixedNativeRecordSize(t *testing.T) {
	c := codec()
	record := make([]byte, 28)
	for i := range record {
		record[i] = byte(i)
	}
	if got, err := c.ParentPlayerInfo([]gs.Value{gs.B(record)}); err != nil || string(got) != string(record) {
		t.Fatalf("record %v %v", got, err)
	}
	for _, fields := range [][]gs.Value{nil, {gs.B(record), gs.B(record)}, strs("text"),
		{gs.B(make([]byte, 27))}, {gs.B(make([]byte, 29))}} {
		if _, err := c.ParentPlayerInfo(fields); err == nil {
			t.Fatalf("record accepted %v", fields)
		}
	}
}
