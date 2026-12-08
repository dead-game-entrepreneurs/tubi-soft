package bia_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/bia"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/xiii"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/lobby/lobbytest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/rooms"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

var session = func() []byte {
	b := make([]byte, 0x50)
	for i := range b {
		b[i] = byte(i)
	}
	return b
}()

func span(from, to int) []byte {
	b := make([]byte, 0, to-from)
	for i := from; i < to; i++ {
		b = append(b, byte(i))
	}
	return b
}

type create struct {
	name, password, players, product string
	info                             []byte
}

// biaCreate is sender 0x004f7b90's shape via CreateRoom 0x0051e960.
func biaCreate(c create) []gs.Value {
	if c.name == "" {
		c.name = "Fixture match"
	}
	if c.players == "" {
		c.players = "4"
	}
	if c.product == "" {
		c.product = bia.Info.Product
	}
	if c.info == nil {
		c.info = session
	}
	return []gs.Value{gs.S("1"), gs.S(c.name), gs.S(c.product), gs.S("5"), gs.S(c.players), gs.S("0"), gs.B(c.info),
		gs.S(c.password), gs.S(bia.Info.SDKVersion), gs.S(bia.Info.GameVersion), gs.B(nil)}
}

// biaQuery is thunks 0x0050b630-0x0050b670: product, a selection, a sort
// column and the column table.
func biaQuery(appID, selection string, values []string, columns ...string) []gs.Value {
	if len(columns) == 0 {
		columns = []string{"GLOBAL_RANK", "ALIAS", "SCORE"}
	}
	if values == nil {
		values = []string{"0", "10"}
		if selection == "1" {
			values = []string{"SharedFixture", "1"}
		}
	}
	return []gs.Value{gs.S("1"), gs.L(gs.S(appID), gs.S(bia.Info.Product), gs.S("0"), gs.S("0"),
		gs.L(gs.S(selection), gs.L(game.Strs(values...)...)),
		gs.L(gs.L(game.Strs(columns...)...), gs.L(gs.S("GLOBAL_RANK")), gs.L()))}
}

func profile(t *testing.T) (*bia.Profile, *storage.Memory) {
	t.Helper()
	store := storage.NewMemory()
	p, err := bia.New(game.Options{Info: bia.Info, Store: store})
	if err != nil {
		t.Fatal(err)
	}
	return p, store
}

func expect(t *testing.T, what string, got, want []gs.Value) {
	t.Helper()
	if !gs.EqualValues(got, want) {
		t.Fatalf("%s = %s, want %s", what, lobbytest.Show(got), lobbytest.Show(want))
	}
}

func register(t *testing.T, p game.Profile, fields []gs.Value) *game.Room {
	t.Helper()
	room, err := rooms.NewRegistry(nil).Register("shared", "192.0.2.2", fields, p)
	if err != nil {
		t.Fatal(err)
	}
	return room
}

func TestIdentityAndSectionedBootstrap(t *testing.T) {
	p, _ := profile(t)
	i := p.Info()
	if i.Slug != "bia" || i.Product != "BROTHERSINARMSPS2US" || i.SDKVersion != "BIAPS2US1.0" || i.GameVersion != "1.0" {
		t.Fatalf("identity %+v", i)
	}
	body := p.Bootstrap("192.0.2.1", 30030, 30031, "192.0.2.1", 30032, 0)
	want := "[Servers]\r\nRouterIP0=192.0.2.1\r\nRouterPort0=30030\r\nRouterLauncherPort0=30031\r\n" +
		"NATServerIP0=192.0.2.1\r\nNATServerPort0=30032\r\n"
	if string(body) != want {
		t.Fatalf("bootstrap %q", body)
	}
}

func TestCapabilities(t *testing.T) {
	p, _ := profile(t)
	i := p.Info()
	if !i.SupportsDiscovery || !i.LobbyMembers || !i.SupportsRooms || !i.LobbyCreate || !i.CreatorRoomListing {
		t.Fatalf("capabilities %+v", i)
	}
	if i.ProfileCountryUpdate || !i.NoGameStarted || !i.NoOwnerGameStarted {
		t.Fatalf("game started flags %+v", i)
	}
	if !i.NegativeRoomIDs || !i.FriendJoining || !i.NATAddressBigEndian || !i.SelfMemberEvent {
		t.Fatalf("flags %+v", i)
	}
	if xiii.Info.FriendJoining || xiii.Info.NATAddressBigEndian || i.ChatPort != 0 {
		t.Fatal("XIII flags or chat port")
	}
	if len(i.ProxyServices) != 1 || i.ProxyServices[0] != "ladderquery" {
		t.Fatalf("proxy services %v", i.ProxyServices)
	}
	if p.RoomJoinFailure(&game.Room{}, "full") != nil {
		t.Fatal("full room failure")
	}
}

func versus(name string, values ...string) gs.Value {
	return gs.L(gs.S(name), gs.S("7"), gs.S("8"), gs.S("255"), gs.L(game.Strs(values...)...))
}

func TestMatchResultsAreValidatedAndAcknowledged(t *testing.T) {
	p, _ := profile(t)
	// Retail run 8's shape: [match, 0, entries].
	entries := []gs.Value{versus("Winner", "1", "0", "5", "35", "2", "600", "1", "0"),
		versus("Loser", "-1", "1", "5", "27", "3", "600", "0", "0")}
	if event, err := p.MatchResultsEvent("1", entries, gs.Value{}, nil); err != nil || event != nil {
		t.Fatalf("acknowledgement %v %v", event, err)
	}
	players, err := bia.Summarize(entries, bia.ResultLimits)
	if err != nil || players[1].Name != "Loser" || len(players[1].Values) != 8 || players[1].Values[0] != -1 ||
		players[1].Values[3] != 27 {
		t.Fatalf("summary %+v %v", players, err)
	}
	for i, bad := range [][]gs.Value{
		{versus("Winner", "2", "0", "5", "35", "2", "600", "1", "0")},
		{versus("Winner", "1", "-3", "5", "35", "2", "600", "1", "0")},
		{versus("Winner", "1", "0", "5")},
		{gs.L(gs.S("Winner"), gs.S("x"), gs.S("8"), gs.S("255"), gs.L(game.Strs("1", "0", "5", "35", "2", "600", "1", "0")...))},
		append(append([]gs.Value{}, entries...), versus("winner", "1", "0", "0", "0", "0", "0", "0", "0")),
		{versus("Winner", "-", "0", "5", "35", "2", "600", "1", "0")},
		{versus(strings.Repeat("x", 33), "1", "0", "5", "35", "2", "600", "1", "0")},
		{versus("\xff", "1", "0", "5", "35", "2", "600", "1", "0")},
	} {
		if _, err := p.MatchResultsEvent("1", bad, gs.Value{}, nil); err == nil {
			t.Fatalf("bad results %d accepted", i)
		}
	}
	if _, err := p.MatchResultsEvent("x", entries, gs.Value{}, nil); err == nil {
		t.Fatal("bad match ID accepted")
	}
	room := register(t, p, biaCreate(create{}))
	expect(t, "notice reply", p.RoomNoticeReply(room, 45), []gs.Value{gs.S("38"), gs.L(gs.S("45"), gs.L(gs.S(room.IDString()), gs.S("1")))})
	if p.RoomNoticeReply(room, 44) != nil {
		t.Fatal("44 completed")
	}
}

func TestRoomCreationNeeds80BytesOfSessionInfo(t *testing.T) {
	p, _ := profile(t)
	room := register(t, p, biaCreate(create{password: "pw"}))
	if room.ID >= 0 {
		t.Fatalf("room ID %d", room.ID)
	}
	if room.GroupType != "5" || room.MaxPlayers != "4" || string(room.Info) != string(session) || room.Password != "pw" {
		t.Fatalf("room %+v", room.RoomSpec)
	}
	fields, err := room.GroupFields()
	if err != nil || len(fields) != 20 || string(fields[10].Bytes) != string(session) || !fields[12].Is("4") {
		t.Fatalf("group fields %s %v", lobbytest.Show(fields), err)
	}
	result, _ := p.LobbyCreateResult(room)
	expect(t, "create result", result, game.Strs(room.IDString(), "", "1"))
	// A host-order word stored little-endian: 198.51.100.7 is 07 64 33 c6.
	info := append(append(make([]byte, 4), 7, 100, 51, 198, 0x61, 0x1e, 0, 0), make([]byte, 68)...)
	room.Info = info
	if got := p.HostEndpoint(room, "198.51.100.7"); got != "peer:7777" {
		t.Fatalf("host endpoint %q", got)
	}
	if got := xiii.New(xiii.Info).HostEndpoint(room, "198.51.100.7"); got != "unknown" {
		t.Fatalf("XIII host endpoint %q", got)
	}
	joined, _ := p.RoomJoinResult(room)
	expect(t, "join result", joined, game.Strs(room.IDString(), ""))
	expect(t, "join failure", p.RoomJoinFailure(room, "password"), game.Strs("11", room.IDString(), ""))
	if spec, err := p.Registration(biaCreate(create{players: "2"}), "192.0.2.2"); err != nil || spec.MaxPlayers != "2" {
		t.Fatalf("two players %+v %v", spec, err)
	}
	for i, fields := range [][]gs.Value{
		biaCreate(create{info: []byte{}}), biaCreate(create{info: make([]byte, 81)}), biaCreate(create{players: "5"}),
		biaCreate(create{players: "1"}), biaCreate(create{name: "\x01"}), biaCreate(create{password: strings.Repeat("x", 33)}),
		biaCreate(create{product: "RAINBOWSIX3PS2US"}), biaCreate(create{})[:10],
		append([]gs.Value{gs.S("2")}, biaCreate(create{})[1:]...),
	} {
		if _, err := p.Registration(fields, "192.0.2.2"); err == nil {
			t.Fatalf("registration %d accepted", i)
		}
	}
	empty := biaCreate(create{})
	empty[1] = gs.S("")
	if _, err := p.Registration(empty, "192.0.2.2"); err == nil {
		t.Fatal("empty name accepted")
	}
}

func TestOwnerRoomUpdatesAndReports(t *testing.T) {
	p, _ := profile(t)
	room := register(t, p, biaCreate(create{}))
	rid := gs.S(room.IDString())
	update := func(subtype int, values ...gs.Value) ([]gs.Value, error) { return p.RoomUpdate(room, subtype, values) }
	for _, c := range []struct {
		subtype int
		values  []gs.Value
	}{{15, []gs.Value{rid}}, {17, []gs.Value{rid, gs.S("1")}}, {33, []gs.Value{rid, gs.B(nil), gs.S("7777"), gs.S("198.51.100.7")}}} {
		reply, err := update(c.subtype, c.values...)
		if err != nil {
			t.Fatal(err)
		}
		expect(t, "reply", reply, []gs.Value{rid})
	}
	if room.GamePort != "7777" || room.LocalIP != "198.51.100.7" {
		t.Fatalf("address %s %s", room.GamePort, room.LocalIP)
	}
	// Operation 31: every field (retail run 8), then Play Next Game's
	// session info alone (run 10).
	if _, err := update(31, rid, gs.S("1662"), gs.S("16"), gs.S("2"), gs.S("0"), gs.S("Next"), gs.B(span(0, 80)), gs.B(nil)); err != nil {
		t.Fatal(err)
	}
	if string(room.Info) != string(span(0, 80)) || room.MaxPlayers != "2" {
		t.Fatalf("room data %v %s", room.Info, room.MaxPlayers)
	}
	if _, err := update(31, rid, gs.S("64"), gs.B(span(1, 81))); err != nil || string(room.Info) != string(span(1, 81)) {
		t.Fatalf("session info %v", err)
	}
	if _, err := update(31, rid, gs.S("64"), gs.B([]byte("short"))); err != nil {
		t.Fatal(err)
	}
	if _, err := update(31, rid, gs.S("8"), gs.S("9")); err != nil {
		t.Fatal(err)
	}
	if string(room.Info) != string(span(1, 81)) || room.MaxPlayers != "2" {
		t.Fatal("invalid sizes were kept")
	}
	for i, values := range [][]gs.Value{{rid}, {rid, gs.S("1")}, {rid, gs.S("64")}, {rid, gs.S("64"), gs.B(nil), gs.B(nil)},
		{rid, gs.S("8"), gs.B(nil)}, {rid, gs.S("32"), gs.S("\x01")}, {rid, gs.S("2")}, {rid, gs.S("x"), gs.B(nil)}} {
		if _, err := update(31, values...); err == nil {
			t.Fatalf("room data %d accepted", i)
		}
	}
	for _, c := range []struct {
		subtype int
		values  []gs.Value
	}{{15, []gs.Value{gs.S("999")}}, {17, []gs.Value{rid}}, {31, []gs.Value{rid}}, {30, []gs.Value{rid}},
		{33, []gs.Value{rid, gs.B(nil), gs.S("x"), gs.S("")}}} {
		if _, err := update(c.subtype, c.values...); err == nil {
			t.Fatalf("update %d accepted", c.subtype)
		}
	}
	if len(p.Info().RoomNoticeSubtypes) != 5 {
		t.Fatalf("notice subtypes %v", p.Info().RoomNoticeSubtypes)
	}
	for i, s := range []int{34, 35, 44, 45, 70} {
		if p.Info().RoomNoticeSubtypes[i] != s {
			t.Fatalf("notice subtypes %v", p.Info().RoomNoticeSubtypes)
		}
	}
	if err := p.RoomNotice(room, 34, []gs.Value{rid}); err != nil {
		t.Fatal(err)
	}
	if err := p.RoomNotice(room, 34, game.Strs("999")); err == nil {
		t.Fatal("other room's notice accepted")
	}
	started, _ := p.MatchStartedEvent(room, 7)
	expect(t, "match started", started, []gs.Value{gs.S("62"), gs.L(rid, gs.S("7"))})
}

func TestDiscoveryUsesItsOwnProductAndFourteenFieldFolder(t *testing.T) {
	p, _ := profile(t)
	if err := p.DiscoveryLogin(game.Strs(bia.Info.Product)); err != nil {
		t.Fatal(err)
	}
	for _, fields := range [][]gs.Value{nil, game.Strs("RAINBOWSIX3PS2US"), game.Strs(xiii.Info.Product), game.Strs(bia.Info.Product, "extra")} {
		if err := p.DiscoveryLogin(fields); err == nil {
			t.Fatalf("discovery %s accepted", lobbytest.Show(fields))
		}
	}
	folder, _ := p.ParentLobby(3)
	if len(folder) != 14 || !folder[1].Is("Brothers in Arms") || !folder[9].Is(bia.Info.Product) ||
		len(folder[10].Bytes) != 0 || !folder[12].Is("100") || !folder[13].Is("3") || len(folder[1].Text) >= 33 {
		t.Fatalf("folder %s", lobbytest.Show(folder))
	}
}

func TestMOTDLanguagesAndOverrides(t *testing.T) {
	p, _ := profile(t)
	for _, language := range []string{"en", "fr", "de", "it", "es"} {
		notices, err := p.LoginNotices(game.Strs(language))
		if err != nil {
			t.Fatal(err)
		}
		expect(t, "notices", notices, game.Strs(bia.Info.News[0], bia.Info.News[1]))
	}
	for _, fields := range [][]gs.Value{nil, game.Strs("ge"), game.Strs("en", "extra"), {gs.B([]byte("en"))}} {
		if _, err := p.LoginNotices(fields); err == nil {
			t.Fatalf("notices %s accepted", lobbytest.Show(fields))
		}
	}
	for _, item := range bia.Info.News {
		if item == "" || len(item) > 512 {
			t.Fatalf("news %q", item)
		}
	}
	// TUBISOFT_BIA_NEWS_2 reaches the factory through Options.Info.
	info := bia.Info
	info.News[1] = "Maintenance tonight."
	overridden, err := bia.New(game.Options{Info: info})
	if err != nil {
		t.Fatal(err)
	}
	notices, _ := overridden.LoginNotices(game.Strs("en"))
	expect(t, "overridden notices", notices, game.Strs(bia.Info.News[0], "Maintenance tonight."))
}

func TestParentJoinAndIts12BytePlayerRecord(t *testing.T) {
	p, _ := profile(t)
	result, err := p.JoinParentLobby(game.Strs("1", "", "0"))
	if err != nil {
		t.Fatal(err)
	}
	expect(t, "join", result, game.Strs("1", ""))
	for _, fields := range [][]gs.Value{nil, game.Strs("2", "", "0"), game.Strs("1", "secret", "0"), {gs.S("1"), gs.S(""), gs.B([]byte("0"))}} {
		if _, err := p.JoinParentLobby(fields); err == nil {
			t.Fatalf("join %s accepted", lobbytest.Show(fields))
		}
	}
	record := span(0, 12)
	if got, err := p.ParentPlayerInfo([]gs.Value{gs.B(record)}); err != nil || string(got) != string(record) {
		t.Fatalf("record %v %v", got, err)
	}
	for _, fields := range [][]gs.Value{{gs.B(make([]byte, 24))}, {gs.B(make([]byte, 28))}, {gs.S(strings.Repeat("x", 12))}, nil} {
		if _, err := p.ParentPlayerInfo(fields); err == nil {
			t.Fatal("bad player record accepted")
		}
	}
}

func TestPlayerDataEndpointIsLoggedWithoutTheAddress(t *testing.T) {
	port := []byte{0x61, 0x1e, 0, 0}
	cases := []struct {
		record []byte
		peer   string
		big    bool
		want   string
	}{
		{append(append([]byte{198, 51, 100, 7}, port...), 0, 0, 0, 0), "198.51.100.7", false, "peer:7777"},
		{append([]byte{192, 0, 2, 100}, port...), "198.51.100.7", false, "emulated:7777"},
		{append([]byte{172, 17, 0, 1}, port...), "198.51.100.7", false, "lan-172:7777"},
		{append([]byte{192, 168, 0, 1}, port...), "198.51.100.7", false, "lan-192:7777"},
		{append([]byte{203, 0, 113, 9}, port...), "peer-x", false, "other:7777"},
		{nil, "198.51.100.7", false, "none"},
		{append([]byte{7, 100, 51, 198}, port...), "198.51.100.7", true, "peer:7777"},
		{append([]byte{198, 51, 100, 7}, port...), "198.51.100.7", true, "other:7777"},
	}
	for _, c := range cases {
		if got := game.EndpointShape(c.record, c.peer, c.big); got != c.want {
			t.Fatalf("endpoint %v = %q, want %q", c.record, got, c.want)
		}
	}
	p, _ := profile(t)
	if got := p.PlayerEndpoint(append([]byte{7, 100, 51, 198}, port...), "198.51.100.7"); got != "peer:7777" {
		t.Fatalf("player endpoint %q", got)
	}
}

func TestRoomDataChangeAnnouncesTheRoom(t *testing.T) {
	p, _ := profile(t)
	room := register(t, p, biaCreate(create{}))
	rid := gs.S(room.IDString())
	if _, err := p.RoomUpdate(room, 31, []gs.Value{rid, gs.S("64"), gs.B(span(1, 81))}); err != nil {
		t.Fatal(err)
	}
	event, err := p.RoomUpdateEvent(room, 31)
	if err != nil {
		t.Fatal(err)
	}
	fields, _ := room.GroupFields()
	expect(t, "room event", event, []gs.Value{gs.S("53"), gs.L(rid, gs.S("64"), gs.L(fields...))})
	for _, subtype := range []int{15, 17, 33} {
		if event, _ := p.RoomUpdateEvent(room, subtype); event != nil {
			t.Fatalf("event for %d", subtype)
		}
	}
}

func TestFriendPresenceAllowsJoining(t *testing.T) {
	p, _ := profile(t)
	// GS 8 maps to BiA 5 (lobby joinable), 9 to 7 (game joinable).
	if status, product := p.FriendPresence(false); status != 8 || product != bia.Info.Product {
		t.Fatal("lobby presence")
	}
	if status, product := p.FriendPresence(true); status != 9 || product != bia.Info.Product {
		t.Fatal("room presence")
	}
}

func TestGroupRefreshAndFriendLocations(t *testing.T) {
	p, _ := profile(t)
	// Tick's timed refresh gets the lobby record only; JoinLobbyReply's
	// refresh (0x1c0) gets the rooms followed by the members.
	if children, resend, _ := p.GroupRefresh(game.Strs("1", "64")); children || resend {
		t.Fatal("timed refresh")
	}
	if children, resend, _ := p.GroupRefresh(game.Strs("1", "448")); !children || !resend {
		t.Fatal("join refresh")
	}
	if refreshFlags(p, game.Strs("1", "64")) != "256" {
		t.Fatal("refresh flags")
	}
	inLobby := &game.LobbyMember{Name: "Fixture", Product: bia.Info.Product, Address: "192.0.2.1", Group: "1", Lobby: "1"}
	inRoom := &game.LobbyMember{Name: "Fixture", Product: bia.Info.Product, Address: "192.0.2.1", Group: "-1000", Lobby: "1"}
	got, _ := p.FriendLocation(inLobby)
	expect(t, "lobby location", got, []gs.Value{gs.L(gs.S("1"), gs.S("1"))})
	got, _ = p.FriendLocation(inRoom)
	expect(t, "room location", got, []gs.Value{gs.L(gs.S("1"), gs.S("1")), gs.L(gs.S("1"), gs.S("-1000"))})
	if _, err := xiii.New(xiii.Info).FriendLocation(inLobby); !errors.Is(err, game.ErrUnsupported) {
		t.Fatal("XIII friend location")
	}
}

func TestMemberEventsMatchTheReaders(t *testing.T) {
	p, _ := profile(t)
	member := &game.LobbyMember{Name: "Fixture", Product: bia.Info.Product, Address: "192.0.2.5", Group: "1", Lobby: "1",
		Info: make([]byte, 12)}
	event, _ := p.LobbyMemberEvent(member)
	expect(t, "member event", event, []gs.Value{gs.S("50"), gs.L(gs.S("Fixture"), gs.S("0"), gs.S("1"), gs.S("192.0.2.5"),
		gs.S("192.0.2.5"), gs.B(make([]byte, 12)), gs.S("0"))})
	left, _ := p.LobbyMemberLeft(member)
	expect(t, "member left", left, []gs.Value{gs.S("51"), gs.L(gs.S("Fixture"), gs.S("1"))})
	// The base default re-sends the member event as the player update.
	update, _ := p.LobbyPlayerUpdate(member)
	expect(t, "player update", update, event)
}

func TestRankingQueriesGetTheEmptyTable(t *testing.T) {
	p, _ := profile(t)
	table, err := p.RankingTable(biaQuery("5", "3", nil), "x")
	if err != nil {
		t.Fatal(err)
	}
	expect(t, "table", table, []gs.Value{gs.S("1"), gs.L(gs.S("5"), gs.S("0"), gs.L(), gs.L())})
	around, err := p.RankingTable(biaQuery("6", "1", nil, "GLOBAL_RANK", "ALIAS", "SCORE", "ACCURACY"), "x")
	if err != nil {
		t.Fatal(err)
	}
	expect(t, "around", around, []gs.Value{gs.S("1"), gs.L(gs.S("6"), gs.S("0"), gs.L(), gs.L())})
	otherProduct := biaQuery("1", "3", nil)
	otherProduct[1].Items[1] = gs.S("RAINBOWSIX3PS2US")
	short := biaQuery("1", "3", nil)
	short[1].Items = short[1].Items[:5]
	for i, fields := range [][]gs.Value{otherProduct, biaQuery("1", "4", nil),
		{gs.S("2"), biaQuery("1", "3", nil)[1]}, short, game.Strs("1", "x")} {
		if _, err := p.RankingTable(fields, "x"); err == nil {
			t.Fatalf("query %d accepted", i)
		}
	}
}

func TestIncrementsFollowTypeTeamAndStatus(t *testing.T) {
	friendlyWin := bia.Increments([]int{1, 2, 1, 40, 9, 300, 1, 0})
	if friendlyWin.Score != 0 || friendlyWin.FriendRounds != 1 || friendlyWin.FriendWins != 1 ||
		friendlyWin.RankedRounds != 0 || friendlyWin.AllyMatches != 0 || friendlyWin.AxisMatches != 1 {
		t.Fatalf("friendly win %+v", friendlyWin)
	}
	ladderWin := bia.Increments([]int{1, 0, 0, 0, 0, 60, 0, 1})
	ladderLoss := bia.Increments([]int{-1, 0, 0, 0, 0, 60, 0, 1})
	if ladderWin.Score != 3 || ladderWin.RankedWins != 1 || ladderWin.AllyMatches != 1 {
		t.Fatalf("ladder win %+v", ladderWin)
	}
	if ladderLoss.Score != 1 || ladderLoss.RankedRounds != 1 || ladderLoss.RankedWins != 0 {
		t.Fatalf("ladder loss %+v", ladderLoss)
	}
	values := bia.FinalValues(storage.BIACounters{Fired: 40, Hits: 9})
	if len(values) != 13 || values[5] != 22 || len(bia.Values) != 13 || bia.Values[5] != "ACCURACY" {
		t.Fatalf("final values %v", values)
	}
}

func TestMatchesAccumulateAndRankByScore(t *testing.T) {
	ctx := context.Background()
	p, store := profile(t)
	for _, name := range []string{"Able", "Baker"} {
		if ok, err := store.CreateAccount(ctx, name, "fixture-only"); err != nil || !ok {
			t.Fatal(err)
		}
	}
	ladder := p.MatchLadder()
	entries := []gs.Value{versus("Able", "1", "3", "1", "20", "10", "300", "1", "1"),
		versus("Baker", "-1", "1", "3", "10", "2", "300", "0", "1"),
		versus("NoAccount", "0", "0", "0", "0", "0", "300", "0", "1")}
	if changes, err := ladder.Provisional(ctx, entries, gs.Value{}); err != nil || changes != nil {
		t.Fatalf("provisional %v %v", changes, err)
	}
	first, err := ladder.Record(ctx, entries, gs.Value{})
	if err != nil {
		t.Fatal(err)
	}
	if got := first.(map[string][]int64); len(got) != 2 || got["able"] == nil || got["baker"] == nil {
		t.Fatalf("first %v", got)
	}
	second, err := ladder.Record(ctx, entries, gs.Value{})
	if err != nil {
		t.Fatal(err)
	}
	able := second.(map[string][]int64)["able"]
	// SCORE, KILLS, RANKED_RNDS, RANKED_WINS, ACCURACY, PLAY_TIME.
	if able[0] != 6 || able[1] != 6 || able[6] != 2 || able[7] != 2 || able[5] != 50 || able[12] != 600 {
		t.Fatalf("able %v", able)
	}
	board, err := p.Ladder().Board(ctx)
	if err != nil || len(board) != 2 || board[0].Name != "Able" || board[1].Name != "Baker" {
		t.Fatalf("board %+v %v", board, err)
	}
	// Top list (type 3) and around-me (type 1) answer with every column, the
	// requested ones first; an unranked player keeps the empty table.
	top, err := p.LadderRankingTable(ctx, biaQuery("5", "3", nil), "x")
	if err != nil {
		t.Fatal(err)
	}
	reply := top[1].Items
	if !reply[0].Is("5") || !reply[1].Is("2") {
		t.Fatalf("top %s", lobbytest.Show(top))
	}
	header := reply[2].Items
	if len(header) != len(bia.Columns) {
		t.Fatalf("header %s", lobbytest.Show(header))
	}
	expect(t, "header", header[:3], []gs.Value{gs.L(game.Strs("GLOBAL_RANK", "GLOBAL_RANK")...),
		gs.L(game.Strs("ALIAS", "ALIAS")...), gs.L(game.Strs("SCORE", "SCORE")...)})
	rows := reply[3].Items
	expect(t, "first row", rows[0].Items[:3], game.Strs("1", "Able", "6"))
	expect(t, "second row", rows[1].Items[:3], game.Strs("2", "Baker", "2"))
	for _, row := range rows {
		for i, cell := range row.Items {
			if i != 1 && !game.IsDecimal(strings.TrimPrefix(cell.Text, "-")) {
				t.Fatalf("cell %q", cell.Text)
			}
		}
	}
	mine, err := p.LadderRankingTable(ctx, biaQuery("6", "1", []string{"able", "1"}), "x")
	if err != nil || len(mine[1].Items[3].Items) != 1 {
		t.Fatalf("mine %s %v", lobbytest.Show(mine), err)
	}
	expect(t, "my row", mine[1].Items[3].Items[0].Items[:3], game.Strs("1", "Able", "6"))
	unranked, err := p.LadderRankingTable(ctx, biaQuery("7", "1", []string{"Nobody", "1"}), "x")
	if err != nil {
		t.Fatal(err)
	}
	expect(t, "unranked", unranked, []gs.Value{gs.S("1"), gs.L(gs.S("7"), gs.S("0"), gs.L(), gs.L())})
	unknown, _ := p.LadderRankingTable(ctx, biaQuery("8", "3", nil, "ALIAS", "NOPE"), "x")
	expect(t, "unknown column", unknown, []gs.Value{gs.S("1"), gs.L(gs.S("8"), gs.S("0"), gs.L(), gs.L())})
}

func TestStoreWithoutLaddersIsRefused(t *testing.T) {
	if _, err := bia.New(game.Options{Info: bia.Info, Store: accountsOnly{storage.NewMemory()}}); err == nil {
		t.Fatal("store without ladders accepted")
	}
	p, err := bia.New(game.Options{Info: bia.Info})
	if err != nil || p.MatchLadder() != nil {
		t.Fatalf("no store: %v", err)
	}
}

type accountsOnly struct{ storage.Accounts }

func refreshFlags(p interface {
	GroupRefreshFlags([]gs.Value) (string, error)
}, values []gs.Value) string {
	flags, err := p.GroupRefreshFlags(values)
	if err != nil {
		return "error"
	}
	return flags
}
