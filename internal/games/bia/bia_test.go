package bia_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/bia"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/gsconnect"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/servicetest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/title"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/title/titletest"
)

// Other titles' products, for cross-product checks.
const (
	r6Product   = "RAINBOWSIX3PS2US"
	xiiiProduct = "XIIIPS2US"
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

// newTitle assembles Road to Hill 30 on a fresh memory store.
func newTitle(t *testing.T) (*titletest.Harness, *storage.Memory) {
	t.Helper()
	store := storage.NewMemory()
	return titletest.New(t, bia.Definition(), store), store
}

func codec(h *titletest.Harness) *bia.LobbyCodec { return h.Title.Lobby.Codec().(*bia.LobbyCodec) }

func matchCodec(h *titletest.Harness) bia.MatchCodec {
	return h.Title.Services.Match.Codec.(bia.MatchCodec)
}

func expect(t *testing.T, what string, got, want []gs.Value) {
	t.Helper()
	if !gs.EqualValues(got, want) {
		t.Fatalf("%s = %s, want %s", what, servicetest.Show(got), servicetest.Show(want))
	}
}

// register creates a room through the title's lobby registry.
func register(t *testing.T, h *titletest.Harness, fields []gs.Value) *lobby.Room {
	t.Helper()
	var room *lobby.Room
	var err error
	h.Locked(func() { room, err = h.Title.Lobby.Register("shared", "192.0.2.2", fields) })
	if err != nil {
		t.Fatal(err)
	}
	return room
}

func groupFields(t *testing.T, h *titletest.Harness, room *lobby.Room) []gs.Value {
	t.Helper()
	var fields []gs.Value
	var err error
	h.Locked(func() { fields, err = h.Title.Lobby.GroupFields(room) })
	if err != nil {
		t.Fatal(err)
	}
	return fields
}

func TestIdentityAndSectionedBootstrap(t *testing.T) {
	i := bia.Definition().Info
	if i.Slug != "bia" || i.Product != "BROTHERSINARMSPS2US" || i.SDKVersion != "BIAPS2US1.0" || i.GameVersion != "1.0" {
		t.Fatalf("identity %+v", i)
	}
	body := gsconnect.Body(&i, "192.0.2.1", 30030, 30031, "192.0.2.1", 30032, 0)
	want := "[Servers]\r\nRouterIP0=192.0.2.1\r\nRouterPort0=30030\r\nRouterLauncherPort0=30031\r\n" +
		"NATServerIP0=192.0.2.1\r\nNATServerPort0=30032\r\n"
	if string(body) != want {
		t.Fatalf("bootstrap %q", body)
	}
}

func TestCapabilities(t *testing.T) {
	h, _ := newTitle(t)
	s := h.Title.Services
	o := s.Lobby
	if !o.Discovery || !o.Members || !o.Rooms || !o.LobbyCreate || !o.CreatorRoomListing {
		t.Fatalf("capabilities %+v", o)
	}
	if s.Friends.ProfileCountryUpdate || !o.NoGameStarted || !o.NoOwnerGameStarted {
		t.Fatalf("game started flags %+v %+v", o, s.Friends)
	}
	if !o.NegativeRoomIDs || !o.FriendJoining || !s.NATBigEndian || !codec(h).BigEndianAddresses || !o.SelfMemberEvent {
		t.Fatalf("flags %+v", o)
	}
	if o.SelfRoomMemberEvent || o.NoRoomJoinMemberResend || o.ProductRoomCatalog || codec(h).NoRefreshMemberResend {
		t.Fatalf("defaults %+v", o)
	}
	if s.Chat || bia.Info.ChatPort != 0 || s.HostChannel != nil || s.Relay != nil {
		t.Fatal("chat, host channel or relay")
	}
	if !s.Friends.Full || s.Friends.PlayerInfoID != nil || s.Router.AccountFailure != nil || s.Router.Notices == nil {
		t.Fatalf("friends %+v", s.Friends)
	}
	if h.Title.Proxy == nil || !slices.Equal(s.Proxy.Services, []string{"ladderquery"}) || s.Proxy.SDKVersion != "BIAPS2US1.0" {
		t.Fatalf("proxy %+v", s.Proxy)
	}
	if h.Title.Match == nil {
		t.Fatal("match service")
	}
	if _, ok := s.Match.Ladder.(*bia.Ladder); !ok {
		t.Fatalf("ladder %T", s.Match.Ladder)
	}
	if codec(h).RoomJoinFailure(&lobby.Room{}, "full") != nil {
		t.Fatal("full room failure")
	}
}

func versus(name string, values ...string) gs.Value {
	return gs.L(gs.S(name), gs.S("7"), gs.S("8"), gs.S("255"), gs.L(game.Strs(values...)...))
}

func TestMatchResultsAreValidatedAndAcknowledged(t *testing.T) {
	h, _ := newTitle(t)
	p := matchCodec(h)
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
	room := register(t, h, biaCreate(create{}))
	c := codec(h)
	expect(t, "notice reply", c.RoomNoticeReply(room, 45), []gs.Value{gs.S("38"), gs.L(gs.S("45"), gs.L(gs.S(room.IDString()), gs.S("1")))})
	if c.RoomNoticeReply(room, 44) != nil {
		t.Fatal("44 completed")
	}
}

func TestRoomCreationNeeds80BytesOfSessionInfo(t *testing.T) {
	h, _ := newTitle(t)
	p := codec(h)
	room := register(t, h, biaCreate(create{password: "pw"}))
	if room.ID >= 0 {
		t.Fatalf("room ID %d", room.ID)
	}
	if room.GroupType != "5" || room.MaxPlayers != "4" || string(room.Info) != string(session) || room.Password != "pw" {
		t.Fatalf("room %+v", room.RoomSpec)
	}
	fields := groupFields(t, h, room)
	if len(fields) != 20 || string(fields[10].Bytes) != string(session) || !fields[12].Is("4") {
		t.Fatalf("group fields %s", servicetest.Show(fields))
	}
	result, _ := p.LobbyCreateResult(room)
	expect(t, "create result", result, game.Strs(room.IDString(), "", "1"))
	// A host-order word stored little-endian: 198.51.100.7 is 07 64 33 c6.
	info := append(append(make([]byte, 4), 7, 100, 51, 198, 0x61, 0x1e, 0, 0), make([]byte, 68)...)
	room.Info = info
	if got := p.HostEndpoint(room, "198.51.100.7"); got != "peer:7777" {
		t.Fatalf("host endpoint %q", got)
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
		biaCreate(create{product: r6Product}), biaCreate(create{})[:10],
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
	h, _ := newTitle(t)
	p := codec(h)
	room := register(t, h, biaCreate(create{}))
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
	if notices := h.Title.Services.Lobby.RoomNoticeSubtypes; !slices.Equal(notices, []int{34, 35, 44, 45, 70}) {
		t.Fatalf("notice subtypes %v", notices)
	}
	if err := p.RoomNotice(room, 34, []gs.Value{rid}); err != nil {
		t.Fatal(err)
	}
	if err := p.RoomNotice(room, 34, game.Strs("999")); err == nil {
		t.Fatal("other room's notice accepted")
	}
	started, _ := matchCodec(h).MatchStartedEvent(room, 7)
	expect(t, "match started", started, []gs.Value{gs.S("62"), gs.L(rid, gs.S("7"))})
}

func TestDiscoveryUsesItsOwnProductAndFourteenFieldFolder(t *testing.T) {
	h, _ := newTitle(t)
	p := codec(h)
	if err := p.DiscoveryLogin(game.Strs(bia.Info.Product)); err != nil {
		t.Fatal(err)
	}
	for _, fields := range [][]gs.Value{nil, game.Strs(r6Product), game.Strs(xiiiProduct), game.Strs(bia.Info.Product, "extra")} {
		if err := p.DiscoveryLogin(fields); err == nil {
			t.Fatalf("discovery %s accepted", servicetest.Show(fields))
		}
	}
	folder, _ := p.ParentLobby(3)
	if len(folder) != 14 || !folder[1].Is("Brothers in Arms") || !folder[9].Is(bia.Info.Product) ||
		len(folder[10].Bytes) != 0 || !folder[12].Is("100") || !folder[13].Is("3") || len(folder[1].Text) >= 33 {
		t.Fatalf("folder %s", servicetest.Show(folder))
	}
}

func TestMOTDLanguagesAndOverrides(t *testing.T) {
	h, _ := newTitle(t)
	notices := h.Title.Services.Router.Notices
	for _, language := range []string{"en", "fr", "de", "it", "es"} {
		got, err := notices(game.Strs(language))
		if err != nil {
			t.Fatal(err)
		}
		expect(t, "notices", got, game.Strs(bia.Info.News[0], bia.Info.News[1]))
	}
	for _, fields := range [][]gs.Value{nil, game.Strs("ge"), game.Strs("en", "extra"), {gs.B([]byte("en"))}} {
		if _, err := notices(fields); err == nil {
			t.Fatalf("notices %s accepted", servicetest.Show(fields))
		}
	}
	for _, item := range bia.Info.News {
		if item == "" || len(item) > 512 {
			t.Fatalf("news %q", item)
		}
	}
	// TUBISOFT_BIA_NEWS_2 reaches Build through Env.Info.
	d := bia.Definition()
	d.Info.News[1] = "Maintenance tonight."
	overridden := titletest.New(t, d, nil)
	got, _ := overridden.Title.Services.Router.Notices(game.Strs("en"))
	expect(t, "overridden notices", got, game.Strs(bia.Info.News[0], "Maintenance tonight."))
}

func TestParentJoinAndIts12BytePlayerRecord(t *testing.T) {
	h, _ := newTitle(t)
	p := codec(h)
	result, err := p.JoinParentLobby(game.Strs("1", "", "0"))
	if err != nil {
		t.Fatal(err)
	}
	expect(t, "join", result, game.Strs("1", ""))
	for _, fields := range [][]gs.Value{nil, game.Strs("2", "", "0"), game.Strs("1", "secret", "0"), {gs.S("1"), gs.S(""), gs.B([]byte("0"))}} {
		if _, err := p.JoinParentLobby(fields); err == nil {
			t.Fatalf("join %s accepted", servicetest.Show(fields))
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
		if got := lobby.EndpointShape(c.record, c.peer, c.big); got != c.want {
			t.Fatalf("endpoint %v = %q, want %q", c.record, got, c.want)
		}
	}
	h, _ := newTitle(t)
	if got := codec(h).PlayerEndpoint(append([]byte{7, 100, 51, 198}, port...), "198.51.100.7"); got != "peer:7777" {
		t.Fatalf("player endpoint %q", got)
	}
}

func TestRoomDataChangeAnnouncesTheRoom(t *testing.T) {
	h, _ := newTitle(t)
	p := codec(h)
	room := register(t, h, biaCreate(create{}))
	rid := gs.S(room.IDString())
	if _, err := p.RoomUpdate(room, 31, []gs.Value{rid, gs.S("64"), gs.B(span(1, 81))}); err != nil {
		t.Fatal(err)
	}
	event, err := p.RoomUpdateEvent(room, 31)
	if err != nil {
		t.Fatal(err)
	}
	// The record is the one the lobby lists.
	expect(t, "room event", event, []gs.Value{gs.S("53"), gs.L(rid, gs.S("64"), gs.L(groupFields(t, h, room)...))})
	for _, subtype := range []int{15, 17, 33} {
		if event, _ := p.RoomUpdateEvent(room, subtype); event != nil {
			t.Fatalf("event for %d", subtype)
		}
	}
}

func TestFriendPresenceAllowsJoining(t *testing.T) {
	h, _ := newTitle(t)
	presence := h.Title.Services.Friends.Presence
	// GS 8 maps to BiA 5 (lobby joinable), 9 to 7 (game joinable).
	if status, product := presence(false); status != 8 || product != bia.Info.Product {
		t.Fatal("lobby presence")
	}
	if status, product := presence(true); status != 9 || product != bia.Info.Product {
		t.Fatal("room presence")
	}
}

func TestGroupRefreshAndFriendLocations(t *testing.T) {
	h, _ := newTitle(t)
	p := codec(h)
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
	inLobby := &lobby.LobbyMember{Name: "Fixture", Product: bia.Info.Product, Address: "192.0.2.1", Group: "1", Lobby: "1"}
	inRoom := &lobby.LobbyMember{Name: "Fixture", Product: bia.Info.Product, Address: "192.0.2.1", Group: "-1000", Lobby: "1"}
	got, _ := p.FriendLocation(inLobby)
	expect(t, "lobby location", got, []gs.Value{gs.L(gs.S("1"), gs.S("1"))})
	got, _ = p.FriendLocation(inRoom)
	expect(t, "room location", got, []gs.Value{gs.L(gs.S("1"), gs.S("1")), gs.L(gs.S("1"), gs.S("-1000"))})
	if _, err := p.LauncherGroups(); !errors.Is(err, game.ErrUnsupported) {
		t.Fatal("launcher groups")
	}
}

func TestMemberEventsMatchTheReaders(t *testing.T) {
	h, _ := newTitle(t)
	p := codec(h)
	member := &lobby.LobbyMember{Name: "Fixture", Product: bia.Info.Product, Address: "192.0.2.5", Group: "1", Lobby: "1",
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
	ranking := func(fields []gs.Value) ([]gs.Value, error) { return bia.DefaultRanking(bia.Info.Product, fields) }
	table, err := ranking(biaQuery("5", "3", nil))
	if err != nil {
		t.Fatal(err)
	}
	expect(t, "table", table, []gs.Value{gs.S("1"), gs.L(gs.S("5"), gs.S("0"), gs.L(), gs.L())})
	around, err := ranking(biaQuery("6", "1", nil, "GLOBAL_RANK", "ALIAS", "SCORE", "ACCURACY"))
	if err != nil {
		t.Fatal(err)
	}
	expect(t, "around", around, []gs.Value{gs.S("1"), gs.L(gs.S("6"), gs.S("0"), gs.L(), gs.L())})
	otherProduct := biaQuery("1", "3", nil)
	otherProduct[1].Items[1] = gs.S(r6Product)
	short := biaQuery("1", "3", nil)
	short[1].Items = short[1].Items[:5]
	for i, fields := range [][]gs.Value{otherProduct, biaQuery("1", "4", nil),
		{gs.S("2"), biaQuery("1", "3", nil)[1]}, short, game.Strs("1", "x")} {
		if _, err := ranking(fields); err == nil {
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
	h, store := newTitle(t)
	for _, name := range []string{"Able", "Baker"} {
		if ok, err := store.CreateAccount(ctx, name, "fixture-only"); err != nil || !ok {
			t.Fatal(err)
		}
	}
	ladder := h.Title.Services.Match.Ladder
	rankings := h.Title.Services.Proxy.Rankings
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
	board, err := ladder.(*bia.Ladder).Board(ctx)
	if err != nil || len(board) != 2 || board[0].Name != "Able" || board[1].Name != "Baker" {
		t.Fatalf("board %+v %v", board, err)
	}
	// Top list (type 3) and around-me (type 1) answer with every column, the
	// requested ones first; an unranked player keeps the empty table.
	top, err := rankings(ctx, biaQuery("5", "3", nil), "x")
	if err != nil {
		t.Fatal(err)
	}
	reply := top[1].Items
	if !reply[0].Is("5") || !reply[1].Is("2") {
		t.Fatalf("top %s", servicetest.Show(top))
	}
	header := reply[2].Items
	if len(header) != len(bia.Columns) {
		t.Fatalf("header %s", servicetest.Show(header))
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
	mine, err := rankings(ctx, biaQuery("6", "1", []string{"able", "1"}), "x")
	if err != nil || len(mine[1].Items[3].Items) != 1 {
		t.Fatalf("mine %s %v", servicetest.Show(mine), err)
	}
	expect(t, "my row", mine[1].Items[3].Items[0].Items[:3], game.Strs("1", "Able", "6"))
	unranked, err := rankings(ctx, biaQuery("7", "1", []string{"Nobody", "1"}), "x")
	if err != nil {
		t.Fatal(err)
	}
	expect(t, "unranked", unranked, []gs.Value{gs.S("1"), gs.L(gs.S("7"), gs.S("0"), gs.L(), gs.L())})
	unknown, _ := rankings(ctx, biaQuery("8", "3", nil, "ALIAS", "NOPE"), "x")
	expect(t, "unknown column", unknown, []gs.Value{gs.S("1"), gs.L(gs.S("8"), gs.S("0"), gs.L(), gs.L())})
}

func TestStoreWithoutLaddersIsRefused(t *testing.T) {
	d := bia.Definition()
	if _, err := d.Build(title.Env{Info: d.Info, Store: accountsOnly{storage.NewMemory()}}); err == nil {
		t.Fatal("store without ladders accepted")
	}
	// Without a store there is no ladder: results are relayed, not kept, and
	// ranking queries get the empty table.
	svcs, err := d.Build(title.Env{Info: d.Info})
	if err != nil || svcs.Match == nil || svcs.Match.Ladder != nil {
		t.Fatalf("no store: %+v %v", svcs.Match, err)
	}
	table, err := svcs.Proxy.Rankings(context.Background(), biaQuery("5", "3", nil), "x")
	if err != nil {
		t.Fatal(err)
	}
	expect(t, "table", table, []gs.Value{gs.S("1"), gs.L(gs.S("5"), gs.S("0"), gs.L(), gs.L())})
}

type accountsOnly struct{ storage.Store }

func refreshFlags(p interface {
	GroupRefreshFlags([]gs.Value) (string, error)
}, values []gs.Value) string {
	flags, err := p.GroupRefreshFlags(values)
	if err != nil {
		return "error"
	}
	return flags
}
