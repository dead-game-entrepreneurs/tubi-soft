package eib_test

import (
	"context"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/bia"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/eib"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/gsconnect"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/title"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/servicetest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/titletest"
)

var session = func() []byte {
	b := make([]byte, 0x50)
	for i := range b {
		b[i] = byte(i)
	}
	return b
}()

// eibCreate is sender 0x004f7b90's shape (Road to Hill 30's).
func eibCreate(parent, password, players, product string) []gs.Value {
	if players == "" {
		players = "4"
	}
	if product == "" {
		product = eib.Info.Product
	}
	return []gs.Value{gs.S(parent), gs.S("Fixture match"), gs.S(product), gs.S("5"), gs.S(players), gs.S("0"),
		gs.B(session), gs.S(password), gs.S(eib.Info.SDKVersion), gs.S(eib.Info.GameVersion), gs.B(nil)}
}

// eibQuery is ladder request 0x004fb3d0: (0, 0) versus, (1, 0) skirmish
// overall, (1, map ID) one mission.
func eibQuery(appID, kind, board, selection string, values []string, columns ...string) []gs.Value {
	if len(columns) == 0 {
		columns = []string{"GLOBAL_RANK", "ALIAS", "SCORE"}
	}
	if values == nil {
		values = []string{"0", "10"}
		if selection == "1" {
			values = []string{"SharedFixture", "1"}
		}
	}
	return []gs.Value{gs.S("1"), gs.L(gs.S(appID), gs.S(eib.Info.Product), gs.S(kind), gs.S(board),
		gs.L(gs.S(selection), gs.L(game.Strs(values...)...)),
		gs.L(gs.L(game.Strs(columns...)...), gs.L(gs.S("GLOBAL_RANK")), gs.L()))}
}

func entry(name, high, count, mask string, values []int) gs.Value {
	cells := make([]string, len(values))
	for i, v := range values {
		cells[i] = strconv.Itoa(v)
	}
	return gs.L(gs.S(name), gs.S(high), gs.S(count), gs.S(mask), gs.L(game.Strs(cells...)...))
}

func versus(name string, values ...int) gs.Value   { return entry(name, "7", "8", "255", values) }
func skirmish(name string, values ...int) gs.Value { return entry(name, "10", "11", "2047", values) }

// newTitle assembles Earned in Blood on a fresh memory store.
func newTitle(t *testing.T) (*titletest.Harness, *storage.Memory) {
	t.Helper()
	store := storage.NewMemory()
	return titletest.New(t, eib.Definition(), store), store
}

// biaTitle assembles Road to Hill 30 for comparisons.
func biaTitle(t *testing.T) *titletest.Harness {
	t.Helper()
	return titletest.New(t, bia.Definition(), nil)
}

func codec(h *titletest.Harness) *eib.LobbyCodec { return h.Title.Lobby.Codec().(*eib.LobbyCodec) }

func matchCodec(h *titletest.Harness) eib.MatchCodec {
	return h.Title.Services.Match.Codec.(eib.MatchCodec)
}

func rankings(h *titletest.Harness) func(context.Context, []gs.Value, string) ([]gs.Value, error) {
	return h.Title.Services.Proxy.Rankings
}

func TestDefinitionNeedsLadderStorage(t *testing.T) {
	d := eib.Definition()
	_, err := d.Build(title.Env{Info: d.Info, Store: accountsOnly{storage.NewMemory()}})
	require.Error(t, err, "store without ladders accepted")
	svcs, err := d.Build(title.Env{Info: d.Info})
	require.NoError(t, err)
	require.Nil(t, svcs.Match.Ladder, "no store")
	require.True(t, svcs.Chat, "no store")
	h, _ := newTitle(t)
	require.IsType(t, &eib.Ladder{}, h.Title.Services.Match.Ladder)
}

type accountsOnly struct{ storage.Store }

func TestIdentityAndSectionedBootstrap(t *testing.T) {
	i := eib.Definition().Info
	require.Equal(t, "eib", i.Slug)
	require.Equal(t, "BIAEIBPS2US", i.Product)
	require.Equal(t, "BIAEIBPS2US1.0", i.SDKVersion)
	require.Equal(t, "1.0", i.GameVersion)
	require.Equal(t, "Earned in Blood", i.DisplayName)
	body := gsconnect.Body(&i, "192.0.2.1", 30050, 30051, "192.0.2.1", 30052, 30053)
	want := "[Servers]\r\nRouterIP0=192.0.2.1\r\nRouterPort0=30050\r\nRouterLauncherPort0=30051\r\n" +
		"NATServerIP0=192.0.2.1\r\nNATServerPort0=30052\r\nIRCIP0=192.0.2.1\r\nIRCPort0=30053\r\n"
	require.Equal(t, want, string(body))
	// Without a chat port the IRC keys are left out.
	body = gsconnect.Body(&i, "192.0.2.1", 30050, 30051, "192.0.2.1", 30052, 0)
	require.NotContains(t, string(body), "IRC")
}

func TestCapabilitiesMatchRoadToHill30(t *testing.T) {
	h, _ := newTitle(t)
	bh := biaTitle(t)
	e, r := h.Title.Services, bh.Title.Services
	p, b := codec(h), bh.Title.Lobby.Codec().(*bia.LobbyCodec)
	// Every lobby option is Road to Hill 30's; only the codec differs.
	eo, ro := *e.Lobby, *r.Lobby
	eo.Codec, ro.Codec = nil, nil
	require.Equal(t, ro, eo, "lobby options differ")
	require.True(t, e.NATBigEndian && r.NATBigEndian, "NAT byte order")
	require.True(t, p.BigEndianAddresses && b.BigEndianAddresses, "codec address byte order")
	require.Equal(t, b.NoRefreshMemberResend, p.NoRefreshMemberResend)
	require.Equal(t, r.Proxy.Services, e.Proxy.Services)
	require.True(t, e.Friends.Full && r.Friends.Full, "full friends service")
	require.Equal(t, r.Friends.ProfileCountryUpdate, e.Friends.ProfileCountryUpdate)
	require.Equal(t, bia.Info.BootstrapSection, eib.Info.BootstrapSection)
	require.NotNil(t, e.Match.Ladder)
	require.NotNil(t, r.Match.Ladder)
	require.Equal(t, eib.Info.SDKVersion, e.Proxy.SDKVersion)
	require.Equal(t, append(append([]string{}, bia.Info.BootstrapKeys...), "IRCIP0", "IRCPort0"), eib.Info.BootstrapKeys)
	// Account refusals (callback 0x004fc2c0) come from the router options.
	for reason, code := range map[string]byte{"duplicate": 1, "username": 3, "password": 11} {
		titletest.RequireValues(t, []gs.Value{gs.B([]byte{1}), gs.L(gs.B([]byte{code, 0, 0, 0}))}, e.Router.AccountFailure(1, reason), reason)
	}
	require.Nil(t, e.Router.AccountFailure(0x66, "password"), "unexpected account failure")
	require.Nil(t, r.Router.AccountFailure, "unexpected account failure")
	require.Zero(t, bia.Info.ChatPort)
	require.Equal(t, 30053, eib.Info.ChatPort)
	require.True(t, e.Chat)
	require.False(t, r.Chat)
	// Chat IDs: short, stable, case-insensitive; other titles keep the name.
	require.Nil(t, r.Friends.PlayerInfoID, "BiA player info ID")
	require.Equal(t, "SharedFixture", bh.Title.Friends.PlayerInfoID("SharedFixture"), "BiA player info ID")
	chatID := h.Title.Friends.PlayerInfoID("SharedFixture")
	require.Regexp(t, `^p[a-z2-7]{8}$`, chatID)
	require.Equal(t, eib.ChatID("sharedfixture"), chatID)
	require.NotEqual(t, eib.ChatID("OtherFixture"), chatID)
	status, product := e.Friends.Presence(false)
	require.EqualValues(t, 8, status, "lobby presence")
	require.Equal(t, eib.Info.Product, product, "lobby presence")
	status, product = e.Friends.Presence(true)
	require.EqualValues(t, 9, status, "room presence")
	require.Equal(t, eib.Info.Product, product, "room presence")
	folder, _ := p.ParentLobby(2)
	require.Len(t, folder, 14, "folder %s", servicetest.Show(folder))
	require.True(t, folder[1].Is("Earned in Blood") && folder[9].Is(eib.Info.Product) && folder[11].Is("0") &&
		folder[13].Is("2"), "folder %s", servicetest.Show(folder))
	// Two parent lobbies, told apart by the type in field 11: type 0 is
	// listed as Adversarial (retail run 2).
	require.Equal(t, []string{"1", "2"}, p.LobbyIDs())
	require.Equal(t, []string{"1"}, b.LobbyIDs())
	adversarial, _ := p.LobbyRecord("1", 3)
	three, _ := p.ParentLobby(3)
	titletest.RequireValues(t, three, adversarial, "adversarial")
	skirmishLobby, _ := p.LobbyRecord("2", 1)
	require.Len(t, skirmishLobby, 14, "skirmish lobby %s", servicetest.Show(skirmishLobby))
	require.True(t, skirmishLobby[1].Is("Earned in Blood Skirmish") && skirmishLobby[2].Is("2") &&
		skirmishLobby[3].Is("1") && skirmishLobby[11].Is("1") && skirmishLobby[13].Is("1"),
		"skirmish lobby %s", servicetest.Show(skirmishLobby))
	require.Less(t, len(skirmishLobby[1].Text), 33)
	_, err := p.LobbyRecord("3", 0)
	require.Error(t, err, "unknown lobby")
	// The bound codec's lobbies apply to Road to Hill 30's join.
	joined, err := p.JoinParentLobby(game.Strs("2", "", "256"))
	require.NoError(t, err)
	titletest.RequireValues(t, game.Strs("2", ""), joined, "join")
	_, err = b.JoinParentLobby(game.Strs("2", "", "256"))
	require.Error(t, err, "BiA joined lobby 2")
	for flags, want := range map[string]string{"64": "64", "448": "320", "256": "256", "128": "256"} {
		require.Equal(t, want, refreshFlags(p, game.Strs("1", flags)), "refresh flags %s", flags)
	}
	require.Equal(t, "256", refreshFlags(p, game.Strs("1")), "default refresh flags")
	require.Equal(t, "256", refreshFlags(b, game.Strs("1", "64")), "default refresh flags")
	member := &lobby.LobbyMember{Name: "Fixture", Product: eib.Info.Product, Address: "192.0.2.1", Group: "2", Lobby: "2"}
	got, _ := p.FriendLocation(member)
	titletest.RequireValues(t, []gs.Value{gs.L(game.Strs("1", "2")...)}, got, "lobby location")
	member.Group = "-1000"
	got, _ = p.FriendLocation(member)
	titletest.RequireValues(t, []gs.Value{gs.L(game.Strs("1", "2")...), gs.L(game.Strs("1", "-1000")...)}, got, "room location")
	require.NoError(t, p.DiscoveryLogin(game.Strs(eib.Info.Product)))
	require.Error(t, p.DiscoveryLogin(game.Strs(bia.Info.Product)), "BiA product accepted")
	for _, item := range eib.Info.News {
		require.LessOrEqual(t, len(item), 512, "news %q", item)
	}
}

// register creates and activates a room through h's lobby registry.
func register(t *testing.T, h *titletest.Harness, owner, ip string, fields []gs.Value) *lobby.Room {
	t.Helper()
	var room *lobby.Room
	var err error
	h.Locked(func() {
		if room, err = h.Title.Lobby.Register(owner, ip, fields); err == nil {
			h.Title.Lobby.Activate(room.ID, owner, ip)
		}
	})
	require.NoError(t, err)
	return room
}

func children(t *testing.T, h *titletest.Harness, parent string) []gs.Value {
	t.Helper()
	var out []gs.Value
	var err error
	h.Locked(func() { out, err = h.Title.Lobby.Children(parent) })
	require.NoError(t, err)
	return out
}

func TestRoomsCarryTheEarnedInBloodProduct(t *testing.T) {
	h, _ := newTitle(t)
	bh := biaTitle(t)
	p, b := codec(h), bh.Title.Lobby.Codec()
	room := register(t, h, "shared", "192.0.2.2", eibCreate("1", "pw", "", ""))
	require.Negative(t, room.ID)
	require.Equal(t, eib.Info.Product, room.Product)
	require.Equal(t, session, room.Info)
	require.Equal(t, "pw", room.Password)
	_, err := p.Registration(eibCreate("1", "", "", bia.Info.Product), "192.0.2.2")
	require.Error(t, err, "BiA product accepted")
	_, err = b.Registration(eibCreate("1", "", "", ""), "192.0.2.2")
	require.Error(t, err, "BiA accepted an EiB room")
	// Room listings are per title runtime.
	var active, biaActive *lobby.Room
	h.Locked(func() { active = h.Title.Lobby.ActiveRoom(room.ID) })
	bh.Locked(func() { biaActive = bh.Title.Lobby.ActiveRoom(room.ID) })
	require.Same(t, room, active, "title isolation")
	require.Nil(t, biaActive, "title isolation")
	require.Empty(t, children(t, bh, ""), "BiA children")
	other := register(t, h, "other", "192.0.2.3", eibCreate("2", "", "", ""))
	for parent, want := range map[string]*lobby.Room{"2": other, "1": room} {
		c := children(t, h, parent)
		require.Len(t, c, 1, "children of %s: %s", parent, servicetest.Show(c))
		titletest.RequireValue(t, gs.S(want.IDString()), c[0].Items[2], "children of %s", parent)
	}
	_, err = p.Registration(eibCreate("3", "", "", ""), "192.0.2.2")
	require.Error(t, err, "lobby 3 accepted")
	// The creation reply names the lobby server (1), not the parent lobby
	// (retail run 3).
	result, _ := p.LobbyCreateResult(other)
	titletest.RequireValues(t, game.Strs(other.IDString(), "", "1"), result, "create result")
}

func TestVersusAndSkirmishResultsAreValidated(t *testing.T) {
	h, _ := newTitle(t)
	p := matchCodec(h)
	fight := []gs.Value{versus("Winner", 1, 0, 5, 35, 2, 600, 1, 1), versus("Loser", -1, 1, 5, 27, 3, 600, 0, 1)}
	kind, _, err := eib.Summarize(fight)
	require.NoError(t, err, "versus")
	require.Equal(t, eib.Versus, kind)
	timed := []gs.Value{skirmish("Able", 1, 12, 0, 0, 0, 0, 431, 0, 0, 0, 0), skirmish("Baker", 1, 12, 0, 0, 0, 0, 431, 0, 0, 0, 0)}
	kind, players, err := eib.Summarize(timed)
	require.NoError(t, err, "skirmish")
	require.Equal(t, eib.Skirmish, kind)
	require.Equal(t, "Baker", players[1].Name)
	require.Len(t, players[1].Values, 11)
	require.EqualValues(t, 431, players[1].Values[6])
	event, err := p.MatchResultsEvent("1", timed, gs.Value{}, nil)
	require.NoError(t, err, "acknowledgement")
	require.Nil(t, event, "acknowledgement")
	for i, mode := range []int{1, 10, 11, 20, 21, 30, 31, 40} {
		require.Equal(t, []int{0, 0, 1, 1, 2, 2, 3, 3}[i], eib.MissionType(mode), "mission type %d", mode)
	}
	// MAP_ID is the scripts' own number (0 allowed) and WIN_STATUS is
	// bounded loosely (retail runs 5 and 6 were refused).
	kind, _, err = eib.Summarize([]gs.Value{skirmish("Able", 2, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0)})
	require.NoError(t, err, "loose skirmish")
	require.Equal(t, eib.Skirmish, kind, "loose skirmish")
	for i, bad := range [][]gs.Value{
		{skirmish("Able", 1, 256, 0, 0, 0, 0, 0, 0, 0, 0, 0)},
		{skirmish("Able", 10, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0)},
		{skirmish("Able", -2, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0)},
		{skirmish("Able", 1, 1, 0, 0, 0, 100, 0, 0, 0, 0, 0)},
		{skirmish("Able", 1, 1, 0, -1, 0, 0, 0, 0, 0, 0, 0)},
		{timed[0], skirmish("Baker", 1, 13, 0, 0, 0, 0, 431, 0, 0, 0, 0)},
		append(append([]gs.Value{}, timed...), skirmish("able", 1, 12, 0, 0, 0, 0, 1, 0, 0, 0, 0)),
	} {
		_, err := p.MatchResultsEvent("1", bad, gs.Value{}, nil)
		require.Error(t, err, "bad results %d", i)
		require.NotErrorIs(t, err, game.ErrUnsupported, "bad results %d", i)
	}
	// A shape neither branch sends is unsupported, so the match service logs it.
	twelve := gs.L(timed[0].Items[0], timed[0].Items[1], timed[0].Items[2], timed[0].Items[3],
		gs.L(game.Strs("1", "1", "1", "1", "1", "1", "1", "1", "1", "1", "1", "1")...))
	for i, odd := range [][]gs.Value{{fight[0], timed[0]}, {twelve}} {
		_, err := p.MatchResultsEvent("1", odd, gs.Value{}, nil)
		require.ErrorIs(t, err, game.ErrUnsupported, "odd results %d", i)
	}
}

func TestFinalStatisticsFollowTheMode(t *testing.T) {
	h, _ := newTitle(t)
	p := matchCodec(h)
	fight := []gs.Value{versus("Winner", 1, 0, 5, 35, 2, 600, 1, 1)}
	zeros := func(n int) []gs.Value {
		out := make([]gs.Value, n)
		for i := range out {
			out[i] = gs.S("0")
		}
		return out
	}
	event, err := p.MatchResultsEvent("9", fight, gs.Value{}, map[string][]int64{})
	require.NoError(t, err)
	titletest.RequireValues(t, []gs.Value{gs.S("71"), gs.L(gs.S("9"), gs.S("38"), gs.L(gs.L(gs.S("Winner"), gs.L(zeros(13)...))))}, event, "versus")
	timed := []gs.Value{skirmish("Able", 1, 12, 0, 0, 0, 0, 431, 0, 0, 0, 0)}
	values := []int64{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}
	event, _ = p.MatchResultsEvent("9", timed, gs.Value{}, map[string][]int64{"able": values})
	titletest.RequireValues(t, []gs.Value{gs.S("71"), gs.L(gs.S("9"), gs.S("38"), gs.L(gs.L(gs.S("Able"),
		gs.L(game.Strs("0", "1", "2", "3", "4", "5", "6", "7", "8", "9", "10", "11")...))))}, event, "skirmish")
	event, _ = p.MatchResultsEvent("9", timed, gs.Value{}, map[string][]int64{})
	titletest.RequireValues(t, zeros(12), event[1].Items[2].Items[0].Items[1].Items, "empty skirmish")
}

func TestRankingQueriesAreValidated(t *testing.T) {
	h, _ := newTitle(t)
	ctx := context.Background()
	empty := []gs.Value{gs.S("1"), gs.L(gs.S("5"), gs.S("0"), gs.L(), gs.L())}
	for _, query := range [][]gs.Value{eibQuery("5", "0", "0", "3", nil), eibQuery("5", "1", "12", "3", nil)} {
		table, err := rankings(h)(ctx, query, "x")
		require.NoError(t, err)
		titletest.RequireValues(t, empty, table, "table")
		// Without stored results the default answers the same.
		table, err = bia.DefaultRanking(eib.Info.Product, query)
		require.NoError(t, err)
		titletest.RequireValues(t, empty, table, "default table")
	}
	_, err := rankings(biaTitle(t))(ctx, eibQuery("5", "0", "0", "3", nil), "x")
	require.Error(t, err, "BiA accepted an EiB query")
}

// ladder fixtures: three accounts, the assembled title and its ladder.
func ladder(t *testing.T) (*titletest.Harness, *eib.Ladder) {
	t.Helper()
	h, store := newTitle(t)
	for _, name := range []string{"Able", "Baker", "Charlie"} {
		ok, err := store.CreateAccount(context.Background(), name, "fixture-only")
		require.NoError(t, err)
		require.True(t, ok, "create %s", name)
	}
	return h, h.Title.Services.Match.Ladder.(*eib.Ladder)
}

func record(t *testing.T, l *eib.Ladder, mode string, entries ...gs.Value) map[string][]int64 {
	t.Helper()
	m := gs.Value{}
	if mode != "" {
		m = gs.S(mode)
	}
	changes, err := l.Record(context.Background(), entries, m)
	require.NoError(t, err)
	return changes.(map[string][]int64)
}

func named(columns []string, values []int64) map[string]int64 {
	out := map[string]int64{}
	for i, c := range columns {
		out[c] = values[i]
	}
	return out
}

func names(rows []eib.Row) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = strconv.Itoa(r.Rank) + ":" + r.Name
	}
	return out
}

func rankingRows(t *testing.T, h *titletest.Harness, query []gs.Value) ([]string, []map[string]string) {
	t.Helper()
	table, err := rankings(h)(context.Background(), query, "x")
	require.NoError(t, err)
	var header []string
	for _, h := range table[1].Items[2].Items {
		header = append(header, h.Items[0].Text)
	}
	var rows []map[string]string
	for _, row := range table[1].Items[3].Items {
		m := map[string]string{}
		for i, cell := range row.Items {
			m[header[i]] = cell.Text
		}
		rows = append(rows, m)
	}
	return header, rows
}

func TestSkirmishIncrementsByMissionType(t *testing.T) {
	objective := eib.SkirmishIncrements([]int{1, 3, 0, 12, 4, 2, 0, 0, 0, 0, 0})
	require.EqualValues(t, 1, objective.Wins, "objective %+v", objective)
	require.EqualValues(t, 1, objective.Allies, "objective %+v", objective)
	require.EqualValues(t, 4, objective.CompletionBest, "objective %+v", objective)
	require.Zero(t, objective.BestTime, "objective %+v", objective)
	timed := eib.SkirmishIncrements([]int{1, 15, 1, 0, 0, 0, 431, 0, 0, 0, 0})
	require.EqualValues(t, 1, timed.Axis, "timed %+v", timed)
	require.Zero(t, timed.CompletionBest, "timed %+v", timed)
	require.EqualValues(t, 431, timed.BestTime, "timed %+v", timed)
	// TIME is the seconds survived, kept whatever the status.
	other := eib.SkirmishIncrements([]int{-1, 15, 1, 0, 0, 0, 600, 0, 0, 0, 0})
	require.Zero(t, other.Wins, "other %+v", other)
	require.EqualValues(t, 600, other.BestTime, "other %+v", other)
	tour := eib.SkirmishIncrements([]int{0, 35, 0, 20, 6, 1, 0, 0, 0, 0, 3})
	require.EqualValues(t, 3, tour.CompletionBest, "tour %+v", tour)
	require.EqualValues(t, 3, tour.MapsReached, "tour %+v", tour)
	// WINS and W_RATIO stay 0: WIN_STATUS 1 marks any completed round.
	values := named(eib.SkirmishValues, eib.SkirmishFinalValues(storage.EIBSkirmishCounters{Played: 3, Wins: 2,
		CompletionTotal: 7, Hits: 9, Fired: 40}))
	want := map[string]int64{"WINS": 0, "PLAYED": 3, "W_RATIO": 0, "P_ALLIES": 0, "P_AXIS": 0, "COMPLETION": 0,
		"AVG_COMPLETION": 2, "TIME": 0, "HITS": 9, "FIRED": 40, "ACCURACY": 22, "DEF_KILLS": 0}
	for c, v := range want {
		require.Equal(t, v, values[c], c)
	}
}

func TestVersusUsesItsOwnTable(t *testing.T) {
	ctx := context.Background()
	h, l := ladder(t)
	entries := []gs.Value{versus("Able", 1, 3, 1, 20, 10, 300, 1, 1), versus("Baker", -1, 1, 3, 10, 2, 300, 0, 1),
		versus("NoAccount", 0, 0, 0, 0, 0, 300, 0, 1)}
	changes, err := l.Provisional(ctx, entries, gs.Value{})
	require.NoError(t, err, "provisional")
	require.Nil(t, changes, "provisional")
	result := record(t, l, "", entries...)
	require.Len(t, result, 2, "result %v", result)
	require.EqualValues(t, 3, named(bia.Values, result["able"])["SCORE"], "result %v", result)
	require.NotNil(t, result["baker"], "result %v", result)
	board, err := l.VersusBoard(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"1:Able", "2:Baker"}, names(board))
	// Road to Hill 30's ladder is untouched.
	rows, err := l.Store.BIAVersusBoard(ctx, storage.BIALadder)
	require.NoError(t, err, "bia board")
	require.Empty(t, rows, "bia board")
	table, err := rankings(h)(ctx, eibQuery("5", "0", "0", "3", nil), "x")
	require.NoError(t, err)
	titletest.RequireValues(t, game.Strs("5", "2"), table[1].Items[:2], "top %s", servicetest.Show(table))
	// Every column, versus and skirmish, the requested ones first.
	header, rankRows := rankingRows(t, h, eibQuery("5", "0", "0", "3", nil))
	var want []string
	want = append(want, "GLOBAL_RANK", "ALIAS", "SCORE")
	for _, c := range eib.AllColumns {
		if c != "GLOBAL_RANK" && c != "ALIAS" && c != "SCORE" {
			want = append(want, c)
		}
	}
	require.Equal(t, want, header)
	require.Len(t, rankRows, 2, "rows %v", rankRows)
	require.Equal(t, "Able", rankRows[0]["ALIAS"])
	require.Equal(t, "3", rankRows[0]["SCORE"])
	require.Equal(t, "Baker", rankRows[1]["ALIAS"])
	require.Equal(t, "1", rankRows[1]["SCORE"])
	require.Equal(t, "2", rankRows[1]["GLOBAL_RANK"])
	for _, row := range table[1].Items[3].Items {
		for i, cell := range row.Items {
			if i != 1 {
				require.True(t, game.IsDecimal(cell.Text), "cell %q", cell.Text)
			}
		}
	}
	// Skirmish columns are on the versus board too (zeros here); an unknown
	// column gets the empty table.
	_, rankRows = rankingRows(t, h, eibQuery("6", "0", "0", "3", nil, "ALIAS", "WINS"))
	require.Len(t, rankRows, 2, "wins %v", rankRows)
	require.Equal(t, "0", rankRows[0]["WINS"])
	require.Equal(t, "Baker", rankRows[1]["ALIAS"])
	unknown, _ := rankings(h)(ctx, eibQuery("6", "0", "0", "3", nil, "ALIAS", "NOPE"), "x")
	titletest.RequireValues(t, []gs.Value{gs.S("1"), gs.L(gs.S("6"), gs.S("0"), gs.L(), gs.L())}, unknown, "unknown column")
}

func TestAdversarialMyRankAsksForTheOverallSkirmishBoard(t *testing.T) {
	h, l := ladder(t)
	// Retail run 11: the Adversarial My Rank asks for (1, 0) around the
	// player and reads SCORE and the ranked columns by name.
	record(t, l, "", versus("Baker", 1, 3, 1, 20, 10, 300, 1, 1), versus("Able", -1, 1, 3, 10, 2, 300, 0, 1))
	record(t, l, "11", skirmish("Able", 1, 1, 0, 0, 0, 0, 100, 0, 0, 0, 0))
	record(t, l, "11", skirmish("Charlie", 1, 1, 0, 0, 0, 0, 50, 0, 0, 0, 0), skirmish("Able", 1, 1, 0, 0, 0, 0, 60, 0, 0, 0, 0))
	columns := []string{"QUERY_RANK", "GLOBAL_RANK", "ALIAS", "COUNTRY", "COUNTRY_ID", "WINS", "PLAYED", "W_RATIO", "P_ALLIES", "P_AXIS"}
	_, rows := rankingRows(t, h, eibQuery("4", "1", "0", "1", []string{"able", "20"}, columns...))
	var got [][]string
	for _, r := range rows {
		got = append(got, []string{r["GLOBAL_RANK"], r["ALIAS"], r["SCORE"], r["RANKED_WINS"], r["RANKED_RNDS"], r["PLAYED"], r["WINS"]})
	}
	want := [][]string{{"1", "Baker", "3", "1", "1", "0", "0"}, {"2", "Able", "1", "0", "1", "2", "0"}, {"3", "Charlie", "0", "0", "0", "1", "0"}}
	require.Equal(t, want, got, "around me")
	_, rows = rankingRows(t, h, eibQuery("5", "1", "0", "3", nil, columns...))
	require.Len(t, rows, 2, "top %v", rows)
	require.Equal(t, "Able", rows[0]["ALIAS"])
	require.Equal(t, "Charlie", rows[1]["ALIAS"])
}

func TestRetailRun7ReportsAreRecorded(t *testing.T) {
	ctx := context.Background()
	h, l := ladder(t)
	// Two Ladder Objective matches on map 1: the host reports OBJECTIVES -1.
	var changes map[string][]int64
	for _, round := range [][2][]int{
		{{1, 1, 0, 2, -1, 4, 0, 0, 0, 0, 0}, {1, 1, 0, 0, 0, 2, 0, 0, 0, 0, 0}},
		{{1, 1, 0, 0, -1, 4, 0, 0, 0, 0, 0}, {1, 1, 0, 0, 0, 4, 0, 0, 0, 0, 0}},
	} {
		entries := []gs.Value{skirmish("Able", round[0]...), skirmish("Baker", round[1]...)}
		c, err := l.Provisional(ctx, entries, gs.Value{})
		require.NoError(t, err, "provisional")
		require.Nil(t, c, "provisional")
		changes = record(t, l, "", entries...)
		event, err := matchCodec(h).MatchResultsEvent("5", entries, gs.Value{}, changes)
		require.NoError(t, err)
		for _, r := range event[1].Items[2].Items {
			require.Len(t, r.Items[1].Items, 12, "event %s", servicetest.Show(event))
		}
	}
	able := named(eib.SkirmishValues, changes["able"])
	require.Equal(t, map[string]int64{"WINS": 0, "PLAYED": 2, "W_RATIO": 0, "P_ALLIES": 2, "COMPLETION": 0},
		map[string]int64{"WINS": able["WINS"], "PLAYED": able["PLAYED"], "W_RATIO": able["W_RATIO"],
			"P_ALLIES": able["P_ALLIES"], "COMPLETION": able["COMPLETION"]}, "able %v", able)
	board, err := l.SkirmishBoard(ctx, 0)
	require.NoError(t, err)
	require.Equal(t, []string{"1:Able", "2:Baker"}, names(board))
	_, rows := rankingRows(t, h, eibQuery("3", "1", "0", "3", nil, "QUERY_RANK", "GLOBAL_RANK", "ALIAS", "COUNTRY",
		"COUNTRY_ID", "WINS", "PLAYED", "W_RATIO", "P_ALLIES", "P_AXIS"))
	require.Len(t, rows, 2, "rows %v", rows)
	_, _, err = eib.Summarize([]gs.Value{skirmish("Able", 1, 1, 0, 0, -2, 0, 0, 0, 0, 0, 0)})
	require.Error(t, err, "OBJECTIVES -2 accepted")
	// An unsupported shape is left to MatchResultsEvent.
	odd := []gs.Value{versus("Able", 1, 0, 0, 0, 0, 0, 0, 1), skirmish("Baker", 1, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0)}
	c, err := l.Provisional(ctx, odd, gs.Value{})
	require.NoError(t, err, "odd provisional")
	require.Nil(t, c, "odd provisional")
}

func TestSkirmishResultsGoToTheGameModeBoard(t *testing.T) {
	ctx := context.Background()
	_, l := ladder(t)
	// Retail run 8: a Timed Assault match in game mode 11 reported MAP_ID 1.
	entries := []gs.Value{skirmish("Able", 1, 1, 0, 0, 0, 0, 334, 0, 0, 0, 0), skirmish("Baker", 1, 1, 0, 0, 0, 0, 562, 0, 0, 0, 0)}
	changes := record(t, l, "11", entries...)
	require.EqualValues(t, 562, named(eib.SkirmishValues, changes["baker"])["TIME"], "baker %v", changes["baker"])
	// Timed Assault boards rank by the longest survival.
	board, _ := l.SkirmishBoard(ctx, 11)
	require.Equal(t, []string{"1:Baker", "2:Able"}, names(board))
	// Retail run 9: the longest time is kept.
	record(t, l, "11", skirmish("Able", 1, 1, 0, 0, 0, 0, 183, 0, 0, 0, 0), skirmish("Baker", 1, 1, 0, 0, 0, 0, 71, 0, 0, 0, 0))
	board, _ = l.SkirmishBoard(ctx, 11)
	times := map[string]int64{}
	for _, r := range board {
		times[r.Name] = r.Values["TIME"]
	}
	require.Equal(t, map[string]int64{"Able": 334, "Baker": 562}, times)
	for i, b := range []int{0, 1, 11, 22, 35, 41} {
		require.Equal(t, []string{"", "COMPLETION", "TIME", "DEF_KILLS", "COMPLETION", ""}[i], eib.BoardStatistic(b), "statistic %d", b)
	}
	board, err := l.SkirmishBoard(ctx, 1)
	require.NoError(t, err, "map 1 board")
	require.Empty(t, board, "map 1 board")
	// Without a usable mode the results' MAP_ID names the board.
	record(t, l, "99", entries...)
	board, _ = l.SkirmishBoard(ctx, 1)
	require.Len(t, board, 2, "map 1 board %v", names(board))
}

func TestSkirmishBoardsPerMapAndOverall(t *testing.T) {
	ctx := context.Background()
	h, l := ladder(t)
	record(t, l, "15", skirmish("Able", 1, 1, 0, 0, 0, 0, 500, 0, 0, 0, 0), skirmish("Baker", 1, 1, 1, 0, 0, 0, 500, 0, 0, 0, 0))
	shorter := record(t, l, "15", skirmish("Able", 1, 1, 0, 0, 0, 0, 431, 0, 0, 0, 0))
	require.EqualValues(t, 500, named(eib.SkirmishValues, shorter["able"])["TIME"], "shorter %v", shorter)
	longer := named(eib.SkirmishValues, record(t, l, "15", skirmish("Able", 1, 1, 0, 0, 0, 0, 900, 0, 0, 0, 0))["able"])
	require.Equal(t, map[string]int64{"WINS": 0, "PLAYED": 3, "W_RATIO": 0, "P_ALLIES": 3, "TIME": 900},
		map[string]int64{"WINS": longer["WINS"], "PLAYED": longer["PLAYED"], "W_RATIO": longer["W_RATIO"],
			"P_ALLIES": longer["P_ALLIES"], "TIME": longer["TIME"]}, "longer %v", longer)
	defense := record(t, l, "22", skirmish("Baker", -1, 1, 1, 0, 0, 0, 0, 30, 120, 7, 0), skirmish("Charlie", 1, 1, 0, 0, 0, 0, 0, 10, 20, 2, 0))
	baker := named(eib.SkirmishValues, defense["baker"])
	require.Equal(t, map[string]int64{"PLAYED": 1, "ACCURACY": 25, "DEF_KILLS": 7},
		map[string]int64{"PLAYED": baker["PLAYED"], "ACCURACY": baker["ACCURACY"], "DEF_KILLS": baker["DEF_KILLS"]}, "baker %v", baker)
	// Timed Assault ranks by TIME, Defense by DEF_KILLS, the overall board by
	// rounds played.
	for board, want := range map[int][]string{15: {"1:Able", "2:Baker"}, 22: {"1:Baker", "2:Charlie"}, 0: {"1:Able", "2:Baker", "3:Charlie"}} {
		rows, err := l.SkirmishBoard(ctx, board)
		require.NoError(t, err, "board %d", board)
		require.Equal(t, want, names(rows), "board %d", board)
	}
	overall, _ := l.SkirmishBoard(ctx, 0)
	v := overall[1].Values
	require.Equal(t, map[string]int64{"WINS": 0, "PLAYED": 2, "W_RATIO": 0},
		map[string]int64{"WINS": v["WINS"], "PLAYED": v["PLAYED"], "W_RATIO": v["W_RATIO"]}, "baker overall %v", v)
	require.EqualValues(t, 900, overall[0].Values["TIME"], "able overall %v", overall[0].Values)
	columns := []string{"QUERY_RANK", "GLOBAL_RANK", "ALIAS", "COUNTRY", "COUNTRY_ID", "WINS", "PLAYED", "W_RATIO", "P_ALLIES", "P_AXIS", "TIME"}
	mission, err := rankings(h)(ctx, eibQuery("7", "1", "15", "3", nil, columns...), "x")
	require.NoError(t, err)
	first := mission[1].Items[3].Items[0].Items
	titletest.RequireValues(t, game.Strs("1", "1", "Able", "0", "0", "0", "3", "0", "3", "0", "900"), first[:11], "mission row")
	_, rows := rankingRows(t, h, eibQuery("7", "1", "15", "3", nil, columns...))
	require.Len(t, rows[0], len(eib.AllColumns), "able row %v", rows[0])
	require.Equal(t, "0", rows[0]["SCORE"], "able row %v", rows[0])
	require.Equal(t, "0", rows[0]["DEF_KILLS"], "able row %v", rows[0])
	_, rows = rankingRows(t, h, eibQuery("8", "1", "0", "1", []string{"baker", "1"}, "ALIAS", "WINS"))
	require.Len(t, rows, 1, "around baker %v", rows)
	require.Equal(t, "Baker", rows[0]["ALIAS"])
	require.Equal(t, "0", rows[0]["WINS"])
	empty := []gs.Value{gs.S("1"), gs.L(gs.S("9"), gs.S("0"), gs.L(), gs.L())}
	for _, query := range [][]gs.Value{eibQuery("9", "1", "41", "3", nil), eibQuery("9", "2", "0", "3", nil)} {
		table, err := rankings(h)(ctx, query, "x")
		require.NoError(t, err)
		titletest.RequireValues(t, empty, table, "out of range")
	}
}

func refreshFlags(p interface {
	GroupRefreshFlags([]gs.Value) (string, error)
}, values []gs.Value) string {
	flags, err := p.GroupRefreshFlags(values)
	if err != nil {
		return "error"
	}
	return flags
}
