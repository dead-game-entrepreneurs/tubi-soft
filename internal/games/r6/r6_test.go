package r6

// Ports the static R6ProfileTests of tests/test_r6_profile.py onto the
// assembled title: the codecs are the ones Definition builds, and rooms are
// registered by the title's lobby. The real-socket sign-in and parent-member
// flows are in lobby_test.go.

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/gsconnect"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/title"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/title/titletest"
)

// Other titles' products, for cross-product checks.
const (
	gr2Product  = "GHOSTRECON2PS2"
	xiiiProduct = "XIIIPS2US"
)

func newTitle(t *testing.T) *titletest.Harness {
	t.Helper()
	return titletest.New(t, Definition(), nil)
}

func codec(h *titletest.Harness) *LobbyCodec { return h.Title.Lobby.Codec().(*LobbyCodec) }

func matchCodec(h *titletest.Harness) MatchCodec { return h.Title.Services.Match.Codec.(MatchCodec) }

// register creates a room through the title's lobby registry.
func register(t *testing.T, h *titletest.Harness, fields []gs.Value) (*lobby.Room, error) {
	t.Helper()
	var room *lobby.Room
	var err error
	h.Locked(func() { room, err = h.Title.Lobby.Register("shared", "192.0.2.2", fields) })
	return room, err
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

// create is r6_create: 0x00417dd0 via 0x00404080.
func create(name, password, players, groupType string) []gs.Value {
	return []gs.Value{gs.S("1"), gs.S(name), gs.S(Info.Product), gs.S(groupType), gs.S(players), gs.S("0"),
		gs.B([]byte("game-data")), gs.S(password), gs.S("1.0"), gs.S("RSPS21.0"), gs.B(nil)}
}

func defaultCreate() []gs.Value { return create("Fixture room", "", "8", "5") }

func equal(t *testing.T, what string, got []gs.Value, err error, want ...gs.Value) {
	t.Helper()
	if err != nil || !gs.EqualValues(got, want) {
		t.Fatalf("%s = %v (%v), want %v", what, got, err, want)
	}
}

type unsupportedStore struct{ storage.Store }

func TestDefinitionNeedsLadderStorage(t *testing.T) {
	d := Definition()
	if d.Info.Slug != "r6" {
		t.Fatalf("slug %q", d.Info.Slug)
	}
	env := title.Env{Info: d.Info, Store: unsupportedStore{storage.NewMemory()}}
	if _, err := d.Build(env); err == nil {
		t.Fatal("store without R6 ladders accepted")
	}
	// The composition carries the Python PROFILE's flags; negated defaults
	// are set.
	h := newTitle(t)
	s := h.Title.Services
	if h.Title.Proxy == nil || !slices.Equal(s.Proxy.Services, []string{"ladderquery"}) ||
		s.Proxy.SDKVersion != "RSPS21.0" || s.Proxy.Rankings == nil {
		t.Fatalf("proxy %+v", s.Proxy)
	}
	if s.Router.Notices == nil || s.Router.AccountFailure != nil {
		t.Fatal("router options")
	}
	if f := s.Friends; f == nil || !f.Full || !f.ProfileCountryUpdate || f.PlayerInfoID != nil || f.Presence != nil {
		t.Fatalf("friends %+v", s.Friends)
	}
	o := s.Lobby
	if !o.Discovery || !o.Rooms || !o.LobbyCreate || !o.NoOwnerGameStarted || !o.Members || !o.NegativeRoomIDs ||
		!o.NoGameStarted || o.SelfMemberEvent || o.SelfRoomMemberEvent || o.NoRoomJoinMemberResend || o.FriendJoining ||
		o.CreatorRoomListing || o.ProductRoomCatalog || o.Dedicated != nil {
		t.Fatalf("lobby %+v", o)
	}
	if c := codec(h); c.BigEndianAddresses || c.NoRefreshMemberResend {
		t.Fatalf("codec %+v", c.Base)
	}
	if !slices.Equal(o.RoomNoticeSubtypes, []int{34, 35, 44, 45, 70}) {
		t.Fatalf("room notices %v", o.RoomNoticeSubtypes)
	}
	if s.Match == nil || h.Title.Match == nil {
		t.Fatal("match service")
	}
	if _, ok := s.Match.Ladder.(*Ladder); !ok {
		t.Fatalf("ladder %T", s.Match.Ladder)
	}
	if s.HostChannel != nil || s.NATBigEndian || s.Chat || s.Relay != nil {
		t.Fatalf("services %+v", s)
	}
	if d.Info.DefaultPorts != [3]int{30020, 30021, 30022} || d.Info.ChatPort != 0 {
		t.Fatalf("ports %v", d.Info.DefaultPorts)
	}
}

func TestIdentityAndSectionedBootstrap(t *testing.T) {
	if Info.Product != "RAINBOWSIX3PS2US" || Info.SDKVersion != "RSPS21.0" || Info.GameVersion != "1.0" {
		t.Fatalf("identity %+v", Info)
	}
	body := gsconnect.Body(&Info, "192.0.2.1", 30020, 30021, "192.0.2.1", 30022, 0)
	want := "[Servers]\r\nRouterIP0=192.0.2.1\r\nRouterPort0=30020\r\n" +
		"RouterLauncherPort0=30021\r\nNATServerIP0=192.0.2.1\r\nNATServerPort0=30022\r\n"
	if string(body) != want || len(body) >= 1460 {
		t.Fatalf("bootstrap %q", body)
	}
}

func TestDiscoveryUsesItsOwnProductAndFourteenFieldFolder(t *testing.T) {
	c := codec(newTitle(t))
	if err := c.DiscoveryLogin(game.Strs(Info.Product)); err != nil {
		t.Fatal(err)
	}
	for _, fields := range [][]gs.Value{nil, game.Strs(gr2Product), game.Strs(xiiiProduct), game.Strs(Info.Product, "extra")} {
		if err := c.DiscoveryLogin(fields); err == nil {
			t.Fatalf("discovery %v accepted", fields)
		}
	}
	folder, err := c.ParentLobby(0)
	if err != nil || len(folder) != 14 || !folder[1].Is("Rainbow Six 3") || !folder[9].Is(Info.Product) ||
		!folder[10].IsBinary() || len(folder[10].Bytes) != 0 || len(folder[1].Text) > 32 || !folder[13].Is("0") {
		t.Fatalf("folder %v %v", folder, err)
	}
}

func TestNewsDefaultsAndOverrides(t *testing.T) {
	// "Latest News" shows the two notices; both have default text.
	for _, item := range Info.News {
		if item == "" || len(item) > 512 {
			t.Fatalf("news %q", item)
		}
		for _, r := range item {
			if r > 0x7f {
				t.Fatalf("news %q is not ASCII", item)
			}
		}
	}
	// TUBISOFT_R6_NEWS_1 reaches Build through Env.Info.
	d := Definition()
	d.Info.News[0] = "Server maintenance on Friday."
	h := titletest.New(t, d, nil)
	notices, err := h.Title.Services.Router.Notices(game.Strs("en"))
	equal(t, "notices", notices, err, game.Strs("Server maintenance on Friday.", Info.News[1])...)
}

func TestLoginNoticesAcceptBothGermanCodesUsedByTheDisc(t *testing.T) {
	notices := newTitle(t).Title.Services.Router.Notices
	for _, language := range []string{"en", "ge", "de", "fr", "es", "it"} {
		got, err := notices(game.Strs(language))
		equal(t, language, got, err, game.Strs(Info.News[0], Info.News[1])...)
	}
	for _, fields := range [][]gs.Value{nil, game.Strs("en", "extra"), {gs.B([]byte("en"))}, {gs.L(gs.S("en"))}, game.Strs("jp")} {
		if _, err := notices(fields); err == nil {
			t.Fatalf("notices %v accepted", fields)
		}
	}
}

func TestRankingTableKeepsTheApplicationIDAndChecksTheProduct(t *testing.T) {
	ranking := func(fields []gs.Value) ([]gs.Value, error) { return DefaultRanking(Info.Product, fields) }
	// Type-2 self queries need a parsable ALIAS/LEVEL row to pass sign-in.
	got, err := ranking(r6Query(77, "2", "ALIAS", "LEVEL"))
	equal(t, "self", got, err, gs.S("1"), gs.L(gs.S("77"), gs.S("1"),
		gs.L(gs.L(gs.S("ALIAS"), gs.S("ALIAS")), gs.L(gs.S("LEVEL"), gs.S("LEVEL"))), gs.L(gs.L(gs.S("SharedFixture"), gs.S("0")))))
	// Around-player and top-list queries stay empty (native status -10).
	got, err = ranking(r6Query(78, "3", "ALIAS", "GLOBAL_RANK", "RATING"))
	equal(t, "top", got, err, gs.S("1"), gs.L(gs.S("78"), gs.S("0"), gs.L(), gs.L()))
	got, err = ranking(r6Query(79, "1"))
	equal(t, "around", got, err, gs.S("1"), gs.L(gs.S("79"), gs.S("0"), gs.L(), gs.L()))
	got, err = ranking(r6Query(80, "2"))
	equal(t, "no columns", got, err, gs.S("1"), gs.L(gs.S("80"), gs.S("0"), gs.L(), gs.L()))
	for _, bad := range [][]gs.Value{r6Query(1, "2", "ALIAS", "ALIAS"), r6Query(1, "2", strings.Repeat("A", 40))} {
		if _, err := ranking(bad); err == nil {
			t.Fatalf("query %v accepted", bad)
		}
	}
	short := r6Query(1, "2", "ALIAS", "LEVEL")
	short[1].Items = short[1].Items[:5]
	for _, fields := range [][]gs.Value{query(1, gr2Product, "2", "ALIAS", "LEVEL"), r6Query(1, "4", "ALIAS", "LEVEL"),
		{gs.S("2"), r6Query(1, "2", "ALIAS", "LEVEL")[1]}, short, game.Strs("1", "x")} {
		if _, err := ranking(fields); err == nil {
			t.Fatalf("query %v accepted", fields)
		}
	}
}

// xiiiRegistration is test_games.registration(product): the XIII launcher form.
func xiiiRegistration(product string) []gs.Value {
	return []gs.Value{gs.S("12"), gs.S("1"), gs.L(
		gs.S("launcher"), gs.S("1"), gs.S("Example"), gs.S(product), gs.S("6"), gs.S("16"), gs.S("0"),
		gs.B([]byte("info")), gs.B([]byte{0}), gs.S(""), gs.S("1.0"), gs.S("1.0"), gs.S("8208"),
		gs.S("192.0.2.2"), gs.S("7777"), gs.B(nil))}
}

func TestLobbyRoomCreationUsesOperation12NotTheXIIILauncher(t *testing.T) {
	h := newTitle(t)
	c := codec(h)
	if _, err := register(t, h, xiiiRegistration(Info.Product)); err == nil {
		t.Fatal("XIII registration accepted")
	}
	if _, err := c.LauncherGroups(); !errors.Is(err, game.ErrUnsupported) {
		t.Fatalf("launcher groups: %v", err)
	}
	room, err := register(t, h, defaultCreate())
	if err != nil {
		t.Fatal(err)
	}
	if room.GroupType != "5" || room.ParentID != "1" || room.MaxPlayers != "8" || room.MaxSpectators != "0" ||
		room.Flags != "0" || !bytes.Equal(room.Info, []byte("game-data")) || room.GamePort != "0" {
		t.Fatalf("room %+v", room.RoomSpec)
	}
	// Game rooms have non-positive IDs; the list shows +0xcc/+0xc8.
	if room.ID >= 0 {
		t.Fatalf("room ID %d", room.ID)
	}
	fields := groupFields(t, h, room)
	if len(fields) != 20 || !fields[0].Is("5") || !fields[2].Is(room.IDString()) || !fields[12].Is("8") || !fields[14].Is("0") {
		t.Fatalf("group fields %v", fields)
	}
	result, err := c.LobbyCreateResult(room)
	equal(t, "create result", result, err, game.Strs(room.IDString(), "", "1")...)
	result, err = c.RoomJoinResult(room)
	equal(t, "join result", result, err, game.Strs(room.IDString(), "")...)
	short := defaultCreate()[:10]
	for _, fields := range [][]gs.Value{create("Fixture room", "secret", "8", "5"), create("", "", "8", "5"),
		create("Fixture room", "", "0", "5"), create("Fixture room", "", "8", "0"), short,
		append(game.Strs("2"), defaultCreate()[1:]...),
		append(append(append([]gs.Value{}, defaultCreate()[:2]...), gs.S(gr2Product)), defaultCreate()[3:]...),
		create(strings.Repeat("n", 33), "", "8", "5"), create("Fixture room", "", "65", "5"),
		create("bad\xff", "", "8", "5")} {
		if _, err := c.Registration(fields, "192.0.2.2"); err == nil {
			t.Fatalf("registration %v accepted", fields)
		}
	}
}

func TestOwnerRoomUpdatesReplyWithTheRoomID(t *testing.T) {
	h := newTitle(t)
	c := codec(h)
	room, err := register(t, h, defaultCreate())
	if err != nil {
		t.Fatal(err)
	}
	rid := room.IDString()
	update := func(subtype int, values ...gs.Value) {
		t.Helper()
		got, err := c.RoomUpdate(room, subtype, values)
		equal(t, "update", got, err, gs.S(rid))
	}
	update(15, gs.S(rid))
	update(17, gs.S(rid), gs.S("3"))
	update(33, gs.S(rid), gs.B(nil), gs.S("3658"), gs.S("198.51.100.7"))
	if room.GamePort != "3658" || room.LocalIP != "198.51.100.7" {
		t.Fatalf("address %s %s", room.GamePort, room.LocalIP)
	}
	// PCSX2's emulated 192.0.2.100 is not kept as a reachable address.
	update(33, gs.S(rid), gs.B(nil), gs.S("7777"), gs.S("192.0.2.100"))
	if room.GamePort != "7777" || room.LocalIP != "198.51.100.7" {
		t.Fatalf("address %s %s", room.GamePort, room.LocalIP)
	}
	// A zero port keeps the known one; unusable addresses are ignored.
	update(33, gs.S(rid), gs.B(nil), gs.S("0"), gs.S("not-an-address"))
	update(33, gs.S(rid), gs.B(nil), gs.S("0"), gs.S("127.0.0.1"))
	if room.GamePort != "7777" || room.LocalIP != "198.51.100.7" {
		t.Fatalf("address %s %s", room.GamePort, room.LocalIP)
	}
	update(31, gs.S(rid), gs.S("64"), gs.B([]byte("new-data")))
	if string(room.Info) != "new-data" {
		t.Fatalf("info %q", room.Info)
	}
	for _, u := range []struct {
		subtype int
		values  []gs.Value
	}{{15, game.Strs("999")}, {15, nil}, {33, []gs.Value{gs.S(rid), gs.B(nil), gs.S("70000"), gs.S("")}}, {17, game.Strs(rid)},
		{31, []gs.Value{gs.S(rid), gs.B(make([]byte, 16385))}}, {15, game.Strs(rid, "x")}} {
		if _, err := c.RoomUpdate(room, u.subtype, u.values); err == nil {
			t.Fatalf("update %d %v accepted", u.subtype, u.values)
		}
	}
	if err := c.RoomNotice(room, 34, game.Strs(rid)); err != nil {
		t.Fatal(err)
	}
	for _, values := range [][]gs.Value{nil, game.Strs("999"), game.Strs(rid, "x")} {
		if err := c.RoomNotice(room, 34, values); err == nil {
			t.Fatalf("notice %v accepted", values)
		}
	}
}

func TestParentJoinAndIts24ByteRecord(t *testing.T) {
	c := codec(newTitle(t))
	for _, option := range []string{"0", "256", "4294967295"} {
		got, err := c.JoinParentLobby(game.Strs("1", "", option))
		equal(t, "join", got, err, game.Strs("1", "")...)
	}
	for _, fields := range [][]gs.Value{nil, game.Strs("1", ""), game.Strs("2", "", "0"), game.Strs("1", "password", "0"),
		{gs.S("1"), gs.S(""), gs.B([]byte("0"))}} {
		if _, err := c.JoinParentLobby(fields); err == nil {
			t.Fatalf("join %v accepted", fields)
		}
	}
	record := make([]byte, 24)
	for i := range record {
		record[i] = byte(i)
	}
	if got, err := c.ParentPlayerInfo([]gs.Value{gs.B(record)}); err != nil || !bytes.Equal(got, record) {
		t.Fatalf("record %v %v", got, err)
	}
	for _, fields := range [][]gs.Value{nil, {gs.B(make([]byte, 28))}, {gs.B(make([]byte, 23))}, game.Strs("text"), {gs.B(record), gs.B(record)}} {
		if _, err := c.ParentPlayerInfo(fields); err == nil {
			t.Fatalf("record %v accepted", fields)
		}
	}
}

func TestParentMemberNotifications(t *testing.T) {
	h := newTitle(t)
	c := codec(h)
	member := &lobby.LobbyMember{Name: "HostFixture", Product: Info.Product, Address: "192.0.2.7", Info: make([]byte, 24), Group: "1000"}
	if !h.Title.Services.Lobby.Members {
		t.Fatal("lobby member announcements")
	}
	got, err := c.LobbyMemberEvent(member)
	equal(t, "member", got, err, gs.S("50"), gs.L(gs.S("HostFixture"), gs.S("0"), gs.S("1000"), gs.S("192.0.2.7"),
		gs.S("192.0.2.7"), gs.B(make([]byte, 24)), gs.S("0")))
	got, err = c.LobbyMemberLeft(member)
	equal(t, "left", got, err, gs.S("51"), gs.L(gs.S("HostFixture"), gs.S("1000")))
	// The player update is the member event again (lobby.Base's default
	// dispatches to the override).
	got, err = c.LobbyPlayerUpdate(member)
	equal(t, "update", got, err, gs.S("50"), gs.L(gs.S("HostFixture"), gs.S("0"), gs.S("1000"), gs.S("192.0.2.7"),
		gs.S("192.0.2.7"), gs.B(make([]byte, 24)), gs.S("0")))
}

func TestMatchStartNamesTheRoomAndMatch(t *testing.T) {
	h := newTitle(t)
	p := matchCodec(h)
	room := &lobby.Room{ID: -1000}
	got, err := p.MatchStartedEvent(room, 7)
	equal(t, "start", got, err, gs.S("62"), gs.L(gs.S("-1000"), gs.S("7")))
	e := gs.L(gs.S("HostFixture"), gs.S("19"), gs.S("20"), gs.S("1048575"), gs.L(gs.S("6"), gs.S("1")))
	got, err = p.MatchResultsEvent("7", []gs.Value{e}, gs.Value{}, nil)
	equal(t, "results", got, err, gs.S("71"), gs.L(gs.S("7"), gs.S("38"), gs.L(gs.L(gs.S("HostFixture"),
		gs.L(game.Strs("0", "0", "1", "1", "0", "0", "0", "1", "0", "0", "0", "0")...)))))
	// Fields: 0 team, 1-16 kills by victim level, 17 deaths, 18 team kills
	// (suicides included), 19 seconds. In Team Survival the only team with a
	// player still standing wins.
	winner := gs.L(gs.S("HostFixture"), gs.S("19"), gs.S("20"), gs.S("1048575"),
		gs.L(append(append(game.Strs("2", "1", "0", "1"), game.Strs(strings.Split(strings.Repeat("0", 13), "")...)...), game.Strs("0", "0", "25")...)...))
	loser := gs.L(gs.S("GuestFixture"), gs.S("19"), gs.S("20"), gs.S("1048575"),
		gs.L(append(append(game.Strs("3"), game.Strs(strings.Split(strings.Repeat("0", 16), "")...)...), game.Strs("1", "1", "25")...)...))
	got, err = p.MatchResultsEvent("8", []gs.Value{winner, loser}, gs.S("2"), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := gs.L(gs.L(gs.S("HostFixture"), gs.L(game.Strs("0", "0", "2", "2", "0", "0", "0", "0", "1", "1", "0", "25")...)),
		gs.L(gs.S("GuestFixture"), gs.L(game.Strs("0", "0", "-1", "0", "1", "0", "1", "0", "1", "0", "0", "25")...)))
	if !got[1].Items[2].Equal(want) {
		t.Fatalf("team survival records %v", got)
	}
	got, err = p.MatchResultsEvent("9", []gs.Value{winner, loser}, gs.S("1"), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range got[1].Items[2].Items {
		if !gs.EqualValues(record.Items[1].Items[7:10], game.Strs("1", "0", "0")) {
			t.Fatalf("survival record %v", record)
		}
	}
	// Ladder changes fill LEVEL and RATING by case-folded name.
	got, err = p.MatchResultsEvent("9", []gs.Value{winner}, gs.S("1"), Changes{"hostfixture": {Rating: 12, Level: 1}})
	if err != nil || !gs.EqualValues(got[1].Items[2].Items[0].Items[1].Items[:2], game.Strs("1", "12")) {
		t.Fatalf("changes %v %v", got, err)
	}
	if _, err := p.MatchResultsEvent("9", []gs.Value{winner}, gs.S("1"), map[string][]int64{}); err == nil {
		t.Fatal("foreign ladder changes accepted")
	}
	for _, bad := range []gs.Value{gs.L(gs.S("HostFixture")), gs.L(gs.S(""), gs.S("19"), gs.S("20"), gs.S("1"), gs.L()),
		gs.L(gs.S(strings.Repeat("x", 33)), gs.S("1"), gs.S("1"), gs.S("1"), gs.L()),
		gs.L(gs.S("HostFixture"), gs.S("19"), gs.S("20"), gs.S("1"), gs.L(gs.S("one")))} {
		if _, err := p.MatchResultsEvent("7", []gs.Value{bad}, gs.Value{}, nil); err == nil {
			t.Fatalf("result %v accepted", bad)
		}
	}
	for _, id := range []string{"", "x", "4294967296", "-1"} {
		if _, err := p.MatchResultsEvent(id, []gs.Value{e}, gs.Value{}, nil); err == nil {
			t.Fatalf("match ID %q accepted", id)
		}
	}
	c := codec(h)
	equal(t, "45 reply", c.RoomNoticeReply(room, 45), nil, gs.S("38"), gs.L(gs.S("45"), gs.L(gs.S("-1000"))))
	if c.RoomNoticeReply(room, 70) != nil {
		t.Fatal("70 has a reply")
	}
}
