package eib_test

import (
	"context"
	"errors"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"testing"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/bia"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/eib"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/gsconnect"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/servicetest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/title"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/title/titletest"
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

func expect(t *testing.T, what string, got, want []gs.Value) {
	t.Helper()
	if !gs.EqualValues(got, want) {
		t.Fatalf("%s = %s, want %s", what, servicetest.Show(got), servicetest.Show(want))
	}
}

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
	if _, err := d.Build(title.Env{Info: d.Info, Store: accountsOnly{storage.NewMemory()}}); err == nil {
		t.Fatal("store without ladders accepted")
	}
	svcs, err := d.Build(title.Env{Info: d.Info})
	if err != nil || svcs.Match.Ladder != nil || !svcs.Chat {
		t.Fatalf("no store: %+v %v", svcs.Match, err)
	}
	h, _ := newTitle(t)
	if _, ok := h.Title.Services.Match.Ladder.(*eib.Ladder); !ok {
		t.Fatalf("ladder %T", h.Title.Services.Match.Ladder)
	}
}

type accountsOnly struct{ storage.Store }

func TestIdentityAndSectionedBootstrap(t *testing.T) {
	i := eib.Definition().Info
	if i.Slug != "eib" || i.Product != "BIAEIBPS2US" || i.SDKVersion != "BIAEIBPS2US1.0" || i.GameVersion != "1.0" ||
		i.DisplayName != "Earned in Blood" {
		t.Fatalf("identity %+v", i)
	}
	body := gsconnect.Body(&i, "192.0.2.1", 30050, 30051, "192.0.2.1", 30052, 30053)
	want := "[Servers]\r\nRouterIP0=192.0.2.1\r\nRouterPort0=30050\r\nRouterLauncherPort0=30051\r\n" +
		"NATServerIP0=192.0.2.1\r\nNATServerPort0=30052\r\nIRCIP0=192.0.2.1\r\nIRCPort0=30053\r\n"
	if string(body) != want {
		t.Fatalf("bootstrap %q", body)
	}
	// Without a chat port the IRC keys are left out.
	if body := gsconnect.Body(&i, "192.0.2.1", 30050, 30051, "192.0.2.1", 30052, 0); regexp.MustCompile("IRC").Match(body) {
		t.Fatalf("bootstrap %q", body)
	}
}

func TestCapabilitiesMatchRoadToHill30(t *testing.T) {
	h, _ := newTitle(t)
	bh := biaTitle(t)
	e, r := h.Title.Services, bh.Title.Services
	p, b := codec(h), bh.Title.Lobby.Codec().(*bia.LobbyCodec)
	// Every lobby option is Road to Hill 30's; only the codec differs.
	eo, ro := *e.Lobby, *r.Lobby
	eo.Codec, ro.Codec = nil, nil
	if !reflect.DeepEqual(eo, ro) {
		t.Fatalf("lobby options differ:\n%+v\n%+v", eo, ro)
	}
	same := e.NATBigEndian && r.NATBigEndian && p.BigEndianAddresses && b.BigEndianAddresses &&
		p.NoRefreshMemberResend == b.NoRefreshMemberResend && slices.Equal(e.Proxy.Services, r.Proxy.Services) &&
		e.Friends.Full && r.Friends.Full && e.Friends.ProfileCountryUpdate == r.Friends.ProfileCountryUpdate &&
		eib.Info.BootstrapSection == bia.Info.BootstrapSection && e.Match.Ladder != nil && r.Match.Ladder != nil
	if !same {
		t.Fatalf("capabilities differ:\n%+v\n%+v", e, r)
	}
	if e.Proxy.SDKVersion != eib.Info.SDKVersion {
		t.Fatalf("proxy SDK version %q", e.Proxy.SDKVersion)
	}
	if !slices.Equal(eib.Info.BootstrapKeys, append(append([]string{}, bia.Info.BootstrapKeys...), "IRCIP0", "IRCPort0")) {
		t.Fatalf("bootstrap keys %v", eib.Info.BootstrapKeys)
	}
	// Account refusals (callback 0x004fc2c0) come from the router options.
	for reason, code := range map[string]byte{"duplicate": 1, "username": 3, "password": 11} {
		expect(t, reason, e.Router.AccountFailure(1, reason), []gs.Value{gs.B([]byte{1}), gs.L(gs.B([]byte{code, 0, 0, 0}))})
	}
	if e.Router.AccountFailure(0x66, "password") != nil || r.Router.AccountFailure != nil {
		t.Fatal("unexpected account failure")
	}
	if bia.Info.ChatPort != 0 || eib.Info.ChatPort != 30053 || !e.Chat || r.Chat {
		t.Fatalf("chat ports %d %d", bia.Info.ChatPort, eib.Info.ChatPort)
	}
	// Chat IDs: short, stable, case-insensitive; other titles keep the name.
	if r.Friends.PlayerInfoID != nil || bh.Title.Friends.PlayerInfoID("SharedFixture") != "SharedFixture" {
		t.Fatal("BiA player info ID")
	}
	chatID := h.Title.Friends.PlayerInfoID("SharedFixture")
	if !regexp.MustCompile(`^p[a-z2-7]{8}$`).MatchString(chatID) || chatID != eib.ChatID("sharedfixture") ||
		chatID == eib.ChatID("OtherFixture") {
		t.Fatalf("chat ID %q", chatID)
	}
	if status, product := e.Friends.Presence(false); status != 8 || product != eib.Info.Product {
		t.Fatal("lobby presence")
	}
	if status, product := e.Friends.Presence(true); status != 9 || product != eib.Info.Product {
		t.Fatal("room presence")
	}
	folder, _ := p.ParentLobby(2)
	if len(folder) != 14 || !folder[1].Is("Earned in Blood") || !folder[9].Is(eib.Info.Product) || !folder[11].Is("0") ||
		!folder[13].Is("2") {
		t.Fatalf("folder %s", servicetest.Show(folder))
	}
	// Two parent lobbies, told apart by the type in field 11: type 0 is
	// listed as Adversarial (retail run 2).
	if !slices.Equal(p.LobbyIDs(), []string{"1", "2"}) || !slices.Equal(b.LobbyIDs(), []string{"1"}) {
		t.Fatal("lobby IDs")
	}
	adversarial, _ := p.LobbyRecord("1", 3)
	three, _ := p.ParentLobby(3)
	expect(t, "adversarial", adversarial, three)
	skirmishLobby, _ := p.LobbyRecord("2", 1)
	if len(skirmishLobby) != 14 || !skirmishLobby[1].Is("Earned in Blood Skirmish") || !skirmishLobby[2].Is("2") ||
		!skirmishLobby[3].Is("1") || !skirmishLobby[11].Is("1") || !skirmishLobby[13].Is("1") || len(skirmishLobby[1].Text) >= 33 {
		t.Fatalf("skirmish lobby %s", servicetest.Show(skirmishLobby))
	}
	if _, err := p.LobbyRecord("3", 0); err == nil {
		t.Fatal("unknown lobby")
	}
	// The bound codec's lobbies apply to Road to Hill 30's join.
	joined, err := p.JoinParentLobby(game.Strs("2", "", "256"))
	if err != nil {
		t.Fatal(err)
	}
	expect(t, "join", joined, game.Strs("2", ""))
	if _, err := b.JoinParentLobby(game.Strs("2", "", "256")); err == nil {
		t.Fatal("BiA joined lobby 2")
	}
	for flags, want := range map[string]string{"64": "64", "448": "320", "256": "256", "128": "256"} {
		if got := refreshFlags(p, game.Strs("1", flags)); got != want {
			t.Fatalf("refresh flags %s = %s, want %s", flags, got, want)
		}
	}
	if refreshFlags(p, game.Strs("1")) != "256" || refreshFlags(b, game.Strs("1", "64")) != "256" {
		t.Fatal("default refresh flags")
	}
	member := &lobby.LobbyMember{Name: "Fixture", Product: eib.Info.Product, Address: "192.0.2.1", Group: "2", Lobby: "2"}
	got, _ := p.FriendLocation(member)
	expect(t, "lobby location", got, []gs.Value{gs.L(game.Strs("1", "2")...)})
	member.Group = "-1000"
	got, _ = p.FriendLocation(member)
	expect(t, "room location", got, []gs.Value{gs.L(game.Strs("1", "2")...), gs.L(game.Strs("1", "-1000")...)})
	if err := p.DiscoveryLogin(game.Strs(eib.Info.Product)); err != nil {
		t.Fatal(err)
	}
	if err := p.DiscoveryLogin(game.Strs(bia.Info.Product)); err == nil {
		t.Fatal("BiA product accepted")
	}
	for _, item := range eib.Info.News {
		if len(item) > 512 {
			t.Fatalf("news %q", item)
		}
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
	if err != nil {
		t.Fatal(err)
	}
	return room
}

func children(t *testing.T, h *titletest.Harness, parent string) []gs.Value {
	t.Helper()
	var out []gs.Value
	var err error
	h.Locked(func() { out, err = h.Title.Lobby.Children(parent) })
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestRoomsCarryTheEarnedInBloodProduct(t *testing.T) {
	h, _ := newTitle(t)
	bh := biaTitle(t)
	p, b := codec(h), bh.Title.Lobby.Codec()
	room := register(t, h, "shared", "192.0.2.2", eibCreate("1", "pw", "", ""))
	if room.ID >= 0 || room.Product != eib.Info.Product || string(room.Info) != string(session) || room.Password != "pw" {
		t.Fatalf("room %+v", room.RoomSpec)
	}
	if _, err := p.Registration(eibCreate("1", "", "", bia.Info.Product), "192.0.2.2"); err == nil {
		t.Fatal("BiA product accepted")
	}
	if _, err := b.Registration(eibCreate("1", "", "", ""), "192.0.2.2"); err == nil {
		t.Fatal("BiA accepted an EiB room")
	}
	// Room listings are per title runtime.
	var active, biaActive *lobby.Room
	h.Locked(func() { active = h.Title.Lobby.ActiveRoom(room.ID) })
	bh.Locked(func() { biaActive = bh.Title.Lobby.ActiveRoom(room.ID) })
	if active != room || biaActive != nil {
		t.Fatal("title isolation")
	}
	if len(children(t, bh, "")) != 0 {
		t.Fatal("BiA children")
	}
	other := register(t, h, "other", "192.0.2.3", eibCreate("2", "", "", ""))
	for parent, want := range map[string]*lobby.Room{"2": other, "1": room} {
		c := children(t, h, parent)
		if len(c) != 1 || !c[0].Items[2].Is(want.IDString()) {
			t.Fatalf("children of %s: %s", parent, servicetest.Show(c))
		}
	}
	if _, err := p.Registration(eibCreate("3", "", "", ""), "192.0.2.2"); err == nil {
		t.Fatal("lobby 3 accepted")
	}
	// The creation reply names the lobby server (1), not the parent lobby
	// (retail run 3).
	result, _ := p.LobbyCreateResult(other)
	expect(t, "create result", result, game.Strs(other.IDString(), "", "1"))
}

func TestVersusAndSkirmishResultsAreValidated(t *testing.T) {
	h, _ := newTitle(t)
	p := matchCodec(h)
	fight := []gs.Value{versus("Winner", 1, 0, 5, 35, 2, 600, 1, 1), versus("Loser", -1, 1, 5, 27, 3, 600, 0, 1)}
	if kind, _, err := eib.Summarize(fight); err != nil || kind != eib.Versus {
		t.Fatalf("versus %s %v", kind, err)
	}
	timed := []gs.Value{skirmish("Able", 1, 12, 0, 0, 0, 0, 431, 0, 0, 0, 0), skirmish("Baker", 1, 12, 0, 0, 0, 0, 431, 0, 0, 0, 0)}
	kind, players, err := eib.Summarize(timed)
	if err != nil || kind != eib.Skirmish || players[1].Name != "Baker" || len(players[1].Values) != 11 || players[1].Values[6] != 431 {
		t.Fatalf("skirmish %s %+v %v", kind, players, err)
	}
	if event, err := p.MatchResultsEvent("1", timed, gs.Value{}, nil); err != nil || event != nil {
		t.Fatalf("acknowledgement %v %v", event, err)
	}
	for i, mode := range []int{1, 10, 11, 20, 21, 30, 31, 40} {
		if got := eib.MissionType(mode); got != []int{0, 0, 1, 1, 2, 2, 3, 3}[i] {
			t.Fatalf("mission type %d = %d", mode, got)
		}
	}
	// MAP_ID is the scripts' own number (0 allowed) and WIN_STATUS is
	// bounded loosely (retail runs 5 and 6 were refused).
	if kind, _, err := eib.Summarize([]gs.Value{skirmish("Able", 2, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0)}); err != nil || kind != eib.Skirmish {
		t.Fatalf("loose skirmish %v", err)
	}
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
		if err == nil || errors.Is(err, game.ErrUnsupported) {
			t.Fatalf("bad results %d: %v", i, err)
		}
	}
	// A shape neither branch sends is unsupported, so the match service logs it.
	twelve := gs.L(timed[0].Items[0], timed[0].Items[1], timed[0].Items[2], timed[0].Items[3],
		gs.L(game.Strs("1", "1", "1", "1", "1", "1", "1", "1", "1", "1", "1", "1")...))
	for i, odd := range [][]gs.Value{{fight[0], timed[0]}, {twelve}} {
		if _, err := p.MatchResultsEvent("1", odd, gs.Value{}, nil); !errors.Is(err, game.ErrUnsupported) {
			t.Fatalf("odd results %d: %v", i, err)
		}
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
	if err != nil {
		t.Fatal(err)
	}
	expect(t, "versus", event, []gs.Value{gs.S("71"), gs.L(gs.S("9"), gs.S("38"), gs.L(gs.L(gs.S("Winner"), gs.L(zeros(13)...))))})
	timed := []gs.Value{skirmish("Able", 1, 12, 0, 0, 0, 0, 431, 0, 0, 0, 0)}
	values := []int64{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}
	event, _ = p.MatchResultsEvent("9", timed, gs.Value{}, map[string][]int64{"able": values})
	expect(t, "skirmish", event, []gs.Value{gs.S("71"), gs.L(gs.S("9"), gs.S("38"), gs.L(gs.L(gs.S("Able"),
		gs.L(game.Strs("0", "1", "2", "3", "4", "5", "6", "7", "8", "9", "10", "11")...))))})
	event, _ = p.MatchResultsEvent("9", timed, gs.Value{}, map[string][]int64{})
	expect(t, "empty skirmish", event[1].Items[2].Items[0].Items[1].Items, zeros(12))
}

func TestRankingQueriesAreValidated(t *testing.T) {
	h, _ := newTitle(t)
	ctx := context.Background()
	empty := []gs.Value{gs.S("1"), gs.L(gs.S("5"), gs.S("0"), gs.L(), gs.L())}
	for _, query := range [][]gs.Value{eibQuery("5", "0", "0", "3", nil), eibQuery("5", "1", "12", "3", nil)} {
		table, err := rankings(h)(ctx, query, "x")
		if err != nil {
			t.Fatal(err)
		}
		expect(t, "table", table, empty)
		// Without stored results the default answers the same.
		table, err = bia.DefaultRanking(eib.Info.Product, query)
		if err != nil {
			t.Fatal(err)
		}
		expect(t, "default table", table, empty)
	}
	if _, err := rankings(biaTitle(t))(ctx, eibQuery("5", "0", "0", "3", nil), "x"); err == nil {
		t.Fatal("BiA accepted an EiB query")
	}
}

// ladder fixtures: three accounts, the assembled title and its ladder.
func ladder(t *testing.T) (*titletest.Harness, *eib.Ladder) {
	t.Helper()
	h, store := newTitle(t)
	for _, name := range []string{"Able", "Baker", "Charlie"} {
		if ok, err := store.CreateAccount(context.Background(), name, "fixture-only"); err != nil || !ok {
			t.Fatal(err)
		}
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
	if err != nil {
		t.Fatal(err)
	}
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
	if err != nil {
		t.Fatal(err)
	}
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
	if objective.Wins != 1 || objective.Allies != 1 || objective.CompletionBest != 4 || objective.BestTime != 0 {
		t.Fatalf("objective %+v", objective)
	}
	timed := eib.SkirmishIncrements([]int{1, 15, 1, 0, 0, 0, 431, 0, 0, 0, 0})
	if timed.Axis != 1 || timed.CompletionBest != 0 || timed.BestTime != 431 {
		t.Fatalf("timed %+v", timed)
	}
	// TIME is the seconds survived, kept whatever the status.
	other := eib.SkirmishIncrements([]int{-1, 15, 1, 0, 0, 0, 600, 0, 0, 0, 0})
	if other.Wins != 0 || other.BestTime != 600 {
		t.Fatalf("other %+v", other)
	}
	tour := eib.SkirmishIncrements([]int{0, 35, 0, 20, 6, 1, 0, 0, 0, 0, 3})
	if tour.CompletionBest != 3 || tour.MapsReached != 3 {
		t.Fatalf("tour %+v", tour)
	}
	// WINS and W_RATIO stay 0: WIN_STATUS 1 marks any completed round.
	values := named(eib.SkirmishValues, eib.SkirmishFinalValues(storage.EIBSkirmishCounters{Played: 3, Wins: 2,
		CompletionTotal: 7, Hits: 9, Fired: 40}))
	want := map[string]int64{"WINS": 0, "PLAYED": 3, "W_RATIO": 0, "P_ALLIES": 0, "P_AXIS": 0, "COMPLETION": 0,
		"AVG_COMPLETION": 2, "TIME": 0, "HITS": 9, "FIRED": 40, "ACCURACY": 22, "DEF_KILLS": 0}
	for c, v := range want {
		if values[c] != v {
			t.Fatalf("%s = %d, want %d", c, values[c], v)
		}
	}
}

func TestVersusUsesItsOwnTable(t *testing.T) {
	ctx := context.Background()
	h, l := ladder(t)
	entries := []gs.Value{versus("Able", 1, 3, 1, 20, 10, 300, 1, 1), versus("Baker", -1, 1, 3, 10, 2, 300, 0, 1),
		versus("NoAccount", 0, 0, 0, 0, 0, 300, 0, 1)}
	if changes, err := l.Provisional(ctx, entries, gs.Value{}); err != nil || changes != nil {
		t.Fatalf("provisional %v %v", changes, err)
	}
	result := record(t, l, "", entries...)
	if len(result) != 2 || named(bia.Values, result["able"])["SCORE"] != 3 || result["baker"] == nil {
		t.Fatalf("result %v", result)
	}
	board, err := l.VersusBoard(ctx)
	if err != nil || !slices.Equal(names(board), []string{"1:Able", "2:Baker"}) {
		t.Fatalf("board %v %v", names(board), err)
	}
	// Road to Hill 30's ladder is untouched.
	if rows, err := l.Store.BIAVersusBoard(ctx, storage.BIALadder); err != nil || len(rows) != 0 {
		t.Fatalf("bia board %v %v", rows, err)
	}
	table, err := rankings(h)(ctx, eibQuery("5", "0", "0", "3", nil), "x")
	if err != nil {
		t.Fatal(err)
	}
	if !table[1].Items[0].Is("5") || !table[1].Items[1].Is("2") {
		t.Fatalf("top %s", servicetest.Show(table))
	}
	// Every column, versus and skirmish, the requested ones first.
	header, rows := rankingRows(t, h, eibQuery("5", "0", "0", "3", nil))
	var want []string
	want = append(want, "GLOBAL_RANK", "ALIAS", "SCORE")
	for _, c := range eib.AllColumns {
		if c != "GLOBAL_RANK" && c != "ALIAS" && c != "SCORE" {
			want = append(want, c)
		}
	}
	if !slices.Equal(header, want) {
		t.Fatalf("header %v", header)
	}
	if len(rows) != 2 || rows[0]["ALIAS"] != "Able" || rows[0]["SCORE"] != "3" || rows[1]["ALIAS"] != "Baker" ||
		rows[1]["SCORE"] != "1" || rows[1]["GLOBAL_RANK"] != "2" {
		t.Fatalf("rows %v", rows)
	}
	for _, row := range table[1].Items[3].Items {
		for i, cell := range row.Items {
			if i != 1 && !game.IsDecimal(cell.Text) {
				t.Fatalf("cell %q", cell.Text)
			}
		}
	}
	// Skirmish columns are on the versus board too (zeros here); an unknown
	// column gets the empty table.
	_, rows = rankingRows(t, h, eibQuery("6", "0", "0", "3", nil, "ALIAS", "WINS"))
	if len(rows) != 2 || rows[0]["WINS"] != "0" || rows[1]["ALIAS"] != "Baker" {
		t.Fatalf("wins %v", rows)
	}
	unknown, _ := rankings(h)(ctx, eibQuery("6", "0", "0", "3", nil, "ALIAS", "NOPE"), "x")
	expect(t, "unknown column", unknown, []gs.Value{gs.S("1"), gs.L(gs.S("6"), gs.S("0"), gs.L(), gs.L())})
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
	if !slices.EqualFunc(got, want, slices.Equal) {
		t.Fatalf("around me %v", got)
	}
	_, rows = rankingRows(t, h, eibQuery("5", "1", "0", "3", nil, columns...))
	if len(rows) != 2 || rows[0]["ALIAS"] != "Able" || rows[1]["ALIAS"] != "Charlie" {
		t.Fatalf("top %v", rows)
	}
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
		if c, err := l.Provisional(ctx, entries, gs.Value{}); err != nil || c != nil {
			t.Fatalf("provisional %v %v", c, err)
		}
		changes = record(t, l, "", entries...)
		event, err := matchCodec(h).MatchResultsEvent("5", entries, gs.Value{}, changes)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range event[1].Items[2].Items {
			if len(r.Items[1].Items) != 12 {
				t.Fatalf("event %s", servicetest.Show(event))
			}
		}
	}
	able := named(eib.SkirmishValues, changes["able"])
	if able["WINS"] != 0 || able["PLAYED"] != 2 || able["W_RATIO"] != 0 || able["P_ALLIES"] != 2 || able["COMPLETION"] != 0 {
		t.Fatalf("able %v", able)
	}
	board, err := l.SkirmishBoard(ctx, 0)
	if err != nil || !slices.Equal(names(board), []string{"1:Able", "2:Baker"}) {
		t.Fatalf("board %v %v", names(board), err)
	}
	_, rows := rankingRows(t, h, eibQuery("3", "1", "0", "3", nil, "QUERY_RANK", "GLOBAL_RANK", "ALIAS", "COUNTRY",
		"COUNTRY_ID", "WINS", "PLAYED", "W_RATIO", "P_ALLIES", "P_AXIS"))
	if len(rows) != 2 {
		t.Fatalf("rows %v", rows)
	}
	if _, _, err := eib.Summarize([]gs.Value{skirmish("Able", 1, 1, 0, 0, -2, 0, 0, 0, 0, 0, 0)}); err == nil {
		t.Fatal("OBJECTIVES -2 accepted")
	}
	// An unsupported shape is left to MatchResultsEvent.
	odd := []gs.Value{versus("Able", 1, 0, 0, 0, 0, 0, 0, 1), skirmish("Baker", 1, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0)}
	if c, err := l.Provisional(ctx, odd, gs.Value{}); err != nil || c != nil {
		t.Fatalf("odd provisional %v %v", c, err)
	}
}

func TestSkirmishResultsGoToTheGameModeBoard(t *testing.T) {
	ctx := context.Background()
	_, l := ladder(t)
	// Retail run 8: a Timed Assault match in game mode 11 reported MAP_ID 1.
	entries := []gs.Value{skirmish("Able", 1, 1, 0, 0, 0, 0, 334, 0, 0, 0, 0), skirmish("Baker", 1, 1, 0, 0, 0, 0, 562, 0, 0, 0, 0)}
	changes := record(t, l, "11", entries...)
	if named(eib.SkirmishValues, changes["baker"])["TIME"] != 562 {
		t.Fatalf("baker %v", changes["baker"])
	}
	// Timed Assault boards rank by the longest survival.
	board, _ := l.SkirmishBoard(ctx, 11)
	if !slices.Equal(names(board), []string{"1:Baker", "2:Able"}) {
		t.Fatalf("board %v", names(board))
	}
	// Retail run 9: the longest time is kept.
	record(t, l, "11", skirmish("Able", 1, 1, 0, 0, 0, 0, 183, 0, 0, 0, 0), skirmish("Baker", 1, 1, 0, 0, 0, 0, 71, 0, 0, 0, 0))
	board, _ = l.SkirmishBoard(ctx, 11)
	times := map[string]int64{}
	for _, r := range board {
		times[r.Name] = r.Values["TIME"]
	}
	if times["Able"] != 334 || times["Baker"] != 562 {
		t.Fatalf("times %v", times)
	}
	for i, b := range []int{0, 1, 11, 22, 35, 41} {
		if got := eib.BoardStatistic(b); got != []string{"", "COMPLETION", "TIME", "DEF_KILLS", "COMPLETION", ""}[i] {
			t.Fatalf("statistic %d = %q", b, got)
		}
	}
	if board, _ := l.SkirmishBoard(ctx, 1); len(board) != 0 {
		t.Fatal("map 1 board")
	}
	// Without a usable mode the results' MAP_ID names the board.
	record(t, l, "99", entries...)
	if board, _ := l.SkirmishBoard(ctx, 1); len(board) != 2 {
		t.Fatalf("map 1 board %v", names(board))
	}
}

func TestSkirmishBoardsPerMapAndOverall(t *testing.T) {
	ctx := context.Background()
	h, l := ladder(t)
	record(t, l, "15", skirmish("Able", 1, 1, 0, 0, 0, 0, 500, 0, 0, 0, 0), skirmish("Baker", 1, 1, 1, 0, 0, 0, 500, 0, 0, 0, 0))
	shorter := record(t, l, "15", skirmish("Able", 1, 1, 0, 0, 0, 0, 431, 0, 0, 0, 0))
	if named(eib.SkirmishValues, shorter["able"])["TIME"] != 500 {
		t.Fatalf("shorter %v", shorter)
	}
	longer := named(eib.SkirmishValues, record(t, l, "15", skirmish("Able", 1, 1, 0, 0, 0, 0, 900, 0, 0, 0, 0))["able"])
	if longer["WINS"] != 0 || longer["PLAYED"] != 3 || longer["W_RATIO"] != 0 || longer["P_ALLIES"] != 3 || longer["TIME"] != 900 {
		t.Fatalf("longer %v", longer)
	}
	defense := record(t, l, "22", skirmish("Baker", -1, 1, 1, 0, 0, 0, 0, 30, 120, 7, 0), skirmish("Charlie", 1, 1, 0, 0, 0, 0, 0, 10, 20, 2, 0))
	baker := named(eib.SkirmishValues, defense["baker"])
	if baker["PLAYED"] != 1 || baker["ACCURACY"] != 25 || baker["DEF_KILLS"] != 7 {
		t.Fatalf("baker %v", baker)
	}
	// Timed Assault ranks by TIME, Defense by DEF_KILLS, the overall board by
	// rounds played.
	for board, want := range map[int][]string{15: {"1:Able", "2:Baker"}, 22: {"1:Baker", "2:Charlie"}, 0: {"1:Able", "2:Baker", "3:Charlie"}} {
		rows, err := l.SkirmishBoard(ctx, board)
		if err != nil || !slices.Equal(names(rows), want) {
			t.Fatalf("board %d: %v %v", board, names(rows), err)
		}
	}
	overall, _ := l.SkirmishBoard(ctx, 0)
	if v := overall[1].Values; v["WINS"] != 0 || v["PLAYED"] != 2 || v["W_RATIO"] != 0 {
		t.Fatalf("baker overall %v", v)
	}
	if overall[0].Values["TIME"] != 900 {
		t.Fatalf("able overall %v", overall[0].Values)
	}
	columns := []string{"QUERY_RANK", "GLOBAL_RANK", "ALIAS", "COUNTRY", "COUNTRY_ID", "WINS", "PLAYED", "W_RATIO", "P_ALLIES", "P_AXIS", "TIME"}
	mission, err := rankings(h)(ctx, eibQuery("7", "1", "15", "3", nil, columns...), "x")
	if err != nil {
		t.Fatal(err)
	}
	first := mission[1].Items[3].Items[0].Items
	expect(t, "mission row", first[:11], game.Strs("1", "1", "Able", "0", "0", "0", "3", "0", "3", "0", "900"))
	_, rows := rankingRows(t, h, eibQuery("7", "1", "15", "3", nil, columns...))
	if len(rows[0]) != len(eib.AllColumns) || rows[0]["SCORE"] != "0" || rows[0]["DEF_KILLS"] != "0" {
		t.Fatalf("able row %v", rows[0])
	}
	_, rows = rankingRows(t, h, eibQuery("8", "1", "0", "1", []string{"baker", "1"}, "ALIAS", "WINS"))
	if len(rows) != 1 || rows[0]["ALIAS"] != "Baker" || rows[0]["WINS"] != "0" {
		t.Fatalf("around baker %v", rows)
	}
	empty := []gs.Value{gs.S("1"), gs.L(gs.S("9"), gs.S("0"), gs.L(), gs.L())}
	for _, query := range [][]gs.Value{eibQuery("9", "1", "41", "3", nil), eibQuery("9", "2", "0", "3", nil)} {
		table, err := rankings(h)(ctx, query, "x")
		if err != nil {
			t.Fatal(err)
		}
		expect(t, "out of range", table, empty)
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
