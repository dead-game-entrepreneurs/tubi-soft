package r6_test

// Ports the static R6ProfileTests of tests/test_r6_profile.py onto the
// assembled title: the codecs are the ones Definition builds, and rooms are
// registered by the title's lobby. The real-socket sign-in and parent-member
// flows are in lobby_test.go.

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/r6"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/gsconnect"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/title"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/servicetest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/titletest"
)

// Other titles' products, for cross-product checks.
const (
	gr2Product  = "GHOSTRECON2PS2"
	xiiiProduct = "XIIIPS2US"
)

func newTitle(t *testing.T) *titletest.Harness {
	t.Helper()
	return titletest.New(t, r6.Definition(), nil)
}

func codec(h *titletest.Harness) *r6.LobbyCodec { return h.Title.Lobby.Codec().(*r6.LobbyCodec) }

func matchCodec(h *titletest.Harness) r6.MatchCodec {
	return h.Title.Services.Match.Codec.(r6.MatchCodec)
}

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
	require.NoError(t, err)
	return fields
}

// roomCreate is r6_create: 0x00417dd0 via 0x00404080.
func roomCreate(name, password, players, groupType string) []gs.Value {
	return []gs.Value{gs.S("1"), gs.S(name), gs.S(r6.Info.Product), gs.S(groupType), gs.S(players), gs.S("0"),
		gs.B([]byte("game-data")), gs.S(password), gs.S("1.0"), gs.S("RSPS21.0"), gs.B(nil)}
}

func defaultCreate() []gs.Value { return roomCreate("Fixture room", "", "8", "5") }

type unsupportedStore struct{ storage.Store }

func TestDefinitionNeedsLadderStorage(t *testing.T) {
	d := r6.Definition()
	require.Equal(t, "r6", d.Info.Slug)
	env := title.Env{Info: d.Info, Store: unsupportedStore{storage.NewMemory()}}
	_, err := d.Build(env)
	require.Error(t, err, "store without R6 ladders accepted")
	// The composition carries the Python PROFILE's flags; negated defaults
	// are set.
	h := newTitle(t)
	s := h.Title.Services
	require.NotNil(t, h.Title.Proxy)
	require.NotNil(t, s.Proxy)
	require.Equal(t, []string{"ladderquery"}, s.Proxy.Services)
	require.Equal(t, "RSPS21.0", s.Proxy.SDKVersion)
	require.NotNil(t, s.Proxy.Rankings)
	require.NotNil(t, s.Router.Notices)
	require.Nil(t, s.Router.AccountFailure)
	f := s.Friends
	require.NotNil(t, f)
	require.True(t, f.Full)
	require.True(t, f.ProfileCountryUpdate)
	require.Nil(t, f.PlayerInfoID)
	require.Nil(t, f.Presence)
	o := s.Lobby
	require.True(t, o.Discovery)
	require.True(t, o.Rooms)
	require.True(t, o.LobbyCreate)
	require.True(t, o.NoOwnerGameStarted)
	require.True(t, o.Members)
	require.True(t, o.NegativeRoomIDs)
	require.True(t, o.NoGameStarted)
	require.False(t, o.SelfMemberEvent)
	require.False(t, o.SelfRoomMemberEvent)
	require.False(t, o.NoRoomJoinMemberResend)
	require.False(t, o.FriendJoining)
	require.False(t, o.CreatorRoomListing)
	require.False(t, o.ProductRoomCatalog)
	require.Nil(t, o.Dedicated)
	c := codec(h)
	require.False(t, c.BigEndianAddresses)
	require.False(t, c.NoRefreshMemberResend)
	require.Equal(t, []int{34, 35, 44, 45, 70}, o.RoomNoticeSubtypes)
	require.NotNil(t, s.Match)
	require.NotNil(t, h.Title.Match)
	require.IsType(t, (*r6.Ladder)(nil), s.Match.Ladder)
	require.True(t, s.HostChannel == nil, "host channel %v", s.HostChannel)
	require.False(t, s.NATBigEndian)
	require.False(t, s.Chat)
	require.False(t, s.Connectivity.Dedicated)
	require.NotNil(t, s.Connectivity.Relay)
	require.Equal(t, [3]int{30020, 30021, 30022}, d.Info.DefaultPorts)
	require.Equal(t, [2]int{32200, 32299}, d.Info.RelayPool)
	require.Zero(t, d.Info.ChatPort)
}

func TestIdentityAndSectionedBootstrap(t *testing.T) {
	require.Equal(t, "RAINBOWSIX3PS2US", r6.Info.Product)
	require.Equal(t, "RSPS21.0", r6.Info.SDKVersion)
	require.Equal(t, "1.0", r6.Info.GameVersion)
	body := gsconnect.Body(&r6.Info, "192.0.2.1", 30020, 30021, "192.0.2.1", 30022, 0)
	want := "[Servers]\r\nRouterIP0=192.0.2.1\r\nRouterPort0=30020\r\n" +
		"RouterLauncherPort0=30021\r\nNATServerIP0=192.0.2.1\r\nNATServerPort0=30022\r\n"
	require.Equal(t, want, string(body))
	require.Less(t, len(body), 1460)
}

func TestDiscoveryUsesItsOwnProductAndFourteenFieldFolder(t *testing.T) {
	c := codec(newTitle(t))
	require.NoError(t, c.DiscoveryLogin(game.Strs(r6.Info.Product)))
	for _, fields := range [][]gs.Value{nil, game.Strs(gr2Product), game.Strs(xiiiProduct), game.Strs(r6.Info.Product, "extra")} {
		require.Error(t, c.DiscoveryLogin(fields), "discovery %s accepted", servicetest.Show(fields))
	}
	folder, err := c.ParentLobby(0)
	require.NoError(t, err)
	require.Len(t, folder, 14)
	titletest.RequireValue(t, gs.S("Rainbow Six 3"), folder[1])
	require.LessOrEqual(t, len(folder[1].Text), 32)
	titletest.RequireValue(t, gs.S(r6.Info.Product), folder[9])
	titletest.RequireValue(t, gs.B(nil), folder[10])
	titletest.RequireValue(t, gs.S("0"), folder[13])
}

func TestNewsDefaultsAndOverrides(t *testing.T) {
	// "Latest News" shows the two notices; both have default text.
	for _, item := range r6.Info.News {
		require.NotEmpty(t, item)
		require.LessOrEqual(t, len(item), 512, "news %q", item)
		for _, r := range item {
			require.LessOrEqual(t, r, rune(0x7f), "news %q is not ASCII", item)
		}
	}
	// TUBISOFT_R6_NEWS_1 reaches Build through Env.Info.
	d := r6.Definition()
	d.Info.News[0] = "Server maintenance on Friday."
	h := titletest.New(t, d, nil)
	notices, err := h.Title.Services.Router.Notices(game.Strs("en"))
	require.NoError(t, err)
	titletest.RequireValues(t, game.Strs("Server maintenance on Friday.", r6.Info.News[1]), notices)
}

func TestLoginNoticesAcceptBothGermanCodesUsedByTheDisc(t *testing.T) {
	notices := newTitle(t).Title.Services.Router.Notices
	for _, language := range []string{"en", "ge", "de", "fr", "es", "it"} {
		got, err := notices(game.Strs(language))
		require.NoError(t, err, language)
		titletest.RequireValues(t, game.Strs(r6.Info.News[0], r6.Info.News[1]), got, language)
	}
	for _, fields := range [][]gs.Value{nil, game.Strs("en", "extra"), {gs.B([]byte("en"))}, {gs.L(gs.S("en"))}, game.Strs("jp")} {
		_, err := notices(fields)
		require.Error(t, err, "notices %s accepted", servicetest.Show(fields))
	}
}

func TestRankingTableKeepsTheApplicationIDAndChecksTheProduct(t *testing.T) {
	ranking := func(fields []gs.Value) ([]gs.Value, error) { return r6.DefaultRanking(r6.Info.Product, fields) }
	// Type-2 self queries need a parsable ALIAS/LEVEL row to pass sign-in.
	got, err := ranking(rankingQuery(77, "2", "ALIAS", "LEVEL"))
	require.NoError(t, err)
	titletest.RequireValues(t, []gs.Value{gs.S("1"), gs.L(gs.S("77"), gs.S("1"),
		gs.L(gs.L(gs.S("ALIAS"), gs.S("ALIAS")), gs.L(gs.S("LEVEL"), gs.S("LEVEL"))), gs.L(gs.L(gs.S("SharedFixture"), gs.S("0"))))}, got, "self")
	// Around-player and top-list queries stay empty (native status -10).
	got, err = ranking(rankingQuery(78, "3", "ALIAS", "GLOBAL_RANK", "RATING"))
	require.NoError(t, err)
	titletest.RequireValues(t, []gs.Value{gs.S("1"), gs.L(gs.S("78"), gs.S("0"), gs.L(), gs.L())}, got, "top")
	got, err = ranking(rankingQuery(79, "1"))
	require.NoError(t, err)
	titletest.RequireValues(t, []gs.Value{gs.S("1"), gs.L(gs.S("79"), gs.S("0"), gs.L(), gs.L())}, got, "around")
	got, err = ranking(rankingQuery(80, "2"))
	require.NoError(t, err)
	titletest.RequireValues(t, []gs.Value{gs.S("1"), gs.L(gs.S("80"), gs.S("0"), gs.L(), gs.L())}, got, "no columns")
	for _, bad := range [][]gs.Value{rankingQuery(1, "2", "ALIAS", "ALIAS"), rankingQuery(1, "2", strings.Repeat("A", 40))} {
		_, err := ranking(bad)
		require.Error(t, err, "query %s accepted", servicetest.Show(bad))
	}
	short := rankingQuery(1, "2", "ALIAS", "LEVEL")
	short[1].Items = short[1].Items[:5]
	for _, fields := range [][]gs.Value{query(1, gr2Product, "2", "ALIAS", "LEVEL"), rankingQuery(1, "4", "ALIAS", "LEVEL"),
		{gs.S("2"), rankingQuery(1, "2", "ALIAS", "LEVEL")[1]}, short, game.Strs("1", "x")} {
		_, err := ranking(fields)
		require.Error(t, err, "query %s accepted", servicetest.Show(fields))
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
	_, err := register(t, h, xiiiRegistration(r6.Info.Product))
	require.Error(t, err, "XIII registration accepted")
	_, err = c.LauncherGroups()
	require.ErrorIs(t, err, game.ErrUnsupported)
	room, err := register(t, h, defaultCreate())
	require.NoError(t, err)
	require.Equal(t, "5", room.GroupType)
	require.Equal(t, "1", room.ParentID)
	require.Equal(t, "8", room.MaxPlayers)
	require.Equal(t, "0", room.MaxSpectators)
	require.Equal(t, "0", room.Flags)
	require.Equal(t, []byte("game-data"), room.Info)
	require.Equal(t, "0", room.GamePort)
	// Game rooms have non-positive IDs; the list shows +0xcc/+0xc8.
	require.Negative(t, room.ID)
	fields := groupFields(t, h, room)
	require.Len(t, fields, 20)
	titletest.RequireValue(t, gs.S("5"), fields[0])
	titletest.RequireValue(t, gs.S(room.IDString()), fields[2])
	titletest.RequireValue(t, gs.S("8"), fields[12])
	titletest.RequireValue(t, gs.S("0"), fields[14])
	result, err := c.LobbyCreateResult(room)
	require.NoError(t, err)
	titletest.RequireValues(t, game.Strs(room.IDString(), "", "1"), result, "create result")
	result, err = c.RoomJoinResult(room)
	require.NoError(t, err)
	titletest.RequireValues(t, game.Strs(room.IDString(), ""), result, "join result")
	short := defaultCreate()[:10]
	for _, fields := range [][]gs.Value{roomCreate("Fixture room", "secret", "8", "5"), roomCreate("", "", "8", "5"),
		roomCreate("Fixture room", "", "0", "5"), roomCreate("Fixture room", "", "8", "0"), short,
		append(game.Strs("2"), defaultCreate()[1:]...),
		append(append(append([]gs.Value{}, defaultCreate()[:2]...), gs.S(gr2Product)), defaultCreate()[3:]...),
		roomCreate(strings.Repeat("n", 33), "", "8", "5"), roomCreate("Fixture room", "", "65", "5"),
		roomCreate("bad\xff", "", "8", "5")} {
		_, err := c.Registration(fields, "192.0.2.2")
		require.Error(t, err, "registration %s accepted", servicetest.Show(fields))
	}
}

func TestOwnerRoomUpdatesReplyWithTheRoomID(t *testing.T) {
	h := newTitle(t)
	c := codec(h)
	room, err := register(t, h, defaultCreate())
	require.NoError(t, err)
	rid := room.IDString()
	update := func(subtype int, values ...gs.Value) {
		t.Helper()
		got, err := c.RoomUpdate(room, subtype, values)
		require.NoError(t, err)
		titletest.RequireValues(t, []gs.Value{gs.S(rid)}, got, "update")
	}
	address := func(port, ip string) {
		t.Helper()
		require.Equal(t, port, room.GamePort)
		require.Equal(t, ip, room.LocalIP)
	}
	update(15, gs.S(rid))
	update(17, gs.S(rid), gs.S("3"))
	update(33, gs.S(rid), gs.B(nil), gs.S("3658"), gs.S("198.51.100.7"))
	address("3658", "198.51.100.7")
	// PCSX2's emulated 192.0.2.100 is not kept as a reachable address.
	update(33, gs.S(rid), gs.B(nil), gs.S("7777"), gs.S("192.0.2.100"))
	address("7777", "198.51.100.7")
	// A zero port keeps the known one; unusable addresses are ignored.
	update(33, gs.S(rid), gs.B(nil), gs.S("0"), gs.S("not-an-address"))
	update(33, gs.S(rid), gs.B(nil), gs.S("0"), gs.S("127.0.0.1"))
	address("7777", "198.51.100.7")
	update(31, gs.S(rid), gs.S("64"), gs.B([]byte("new-data")))
	require.Equal(t, "new-data", string(room.Info))
	for _, u := range []struct {
		subtype int
		values  []gs.Value
	}{{15, game.Strs("999")}, {15, nil}, {33, []gs.Value{gs.S(rid), gs.B(nil), gs.S("70000"), gs.S("")}}, {17, game.Strs(rid)},
		{31, []gs.Value{gs.S(rid), gs.B(make([]byte, 16385))}}, {15, game.Strs(rid, "x")}} {
		_, err := c.RoomUpdate(room, u.subtype, u.values)
		require.Error(t, err, "update %d %s accepted", u.subtype, servicetest.Show(u.values))
	}
	require.NoError(t, c.RoomNotice(room, 34, game.Strs(rid)))
	for _, values := range [][]gs.Value{nil, game.Strs("999"), game.Strs(rid, "x")} {
		require.Error(t, c.RoomNotice(room, 34, values), "notice %s accepted", servicetest.Show(values))
	}
}

func TestParentJoinAndIts24ByteRecord(t *testing.T) {
	c := codec(newTitle(t))
	for _, option := range []string{"0", "256", "4294967295"} {
		got, err := c.JoinParentLobby(game.Strs("1", "", option))
		require.NoError(t, err, option)
		titletest.RequireValues(t, game.Strs("1", ""), got, "join %s", option)
	}
	for _, fields := range [][]gs.Value{nil, game.Strs("1", ""), game.Strs("2", "", "0"), game.Strs("1", "password", "0"),
		{gs.S("1"), gs.S(""), gs.B([]byte("0"))}} {
		_, err := c.JoinParentLobby(fields)
		require.Error(t, err, "join %s accepted", servicetest.Show(fields))
	}
	record := make([]byte, 24)
	for i := range record {
		record[i] = byte(i)
	}
	got, err := c.ParentPlayerInfo([]gs.Value{gs.B(record)})
	require.NoError(t, err)
	require.Equal(t, record, got)
	for _, fields := range [][]gs.Value{nil, {gs.B(make([]byte, 28))}, {gs.B(make([]byte, 23))}, game.Strs("text"), {gs.B(record), gs.B(record)}} {
		_, err := c.ParentPlayerInfo(fields)
		require.Error(t, err, "record %s accepted", servicetest.Show(fields))
	}
}

func TestParentMemberNotifications(t *testing.T) {
	h := newTitle(t)
	c := codec(h)
	member := &lobby.LobbyMember{Name: "HostFixture", Product: r6.Info.Product, Address: "192.0.2.7", Info: make([]byte, 24), Group: "1000"}
	require.True(t, h.Title.Services.Lobby.Members, "lobby member announcements")
	got, err := c.LobbyMemberEvent(member)
	require.NoError(t, err)
	titletest.RequireValues(t, []gs.Value{gs.S("50"), gs.L(gs.S("HostFixture"), gs.S("0"), gs.S("1000"), gs.S("192.0.2.7"),
		gs.S("192.0.2.7"), gs.B(make([]byte, 24)), gs.S("0"))}, got, "member")
	got, err = c.LobbyMemberLeft(member)
	require.NoError(t, err)
	titletest.RequireValues(t, []gs.Value{gs.S("51"), gs.L(gs.S("HostFixture"), gs.S("1000"))}, got, "left")
	// The player update is the member event again (lobby.Base's default
	// dispatches to the override).
	got, err = c.LobbyPlayerUpdate(member)
	require.NoError(t, err)
	titletest.RequireValues(t, []gs.Value{gs.S("50"), gs.L(gs.S("HostFixture"), gs.S("0"), gs.S("1000"), gs.S("192.0.2.7"),
		gs.S("192.0.2.7"), gs.B(make([]byte, 24)), gs.S("0"))}, got, "update")
}

func TestMatchStartNamesTheRoomAndMatch(t *testing.T) {
	h := newTitle(t)
	p := matchCodec(h)
	room := &lobby.Room{ID: -1000}
	got, err := p.MatchStartedEvent(room, 7)
	require.NoError(t, err)
	titletest.RequireValues(t, []gs.Value{gs.S("62"), gs.L(gs.S("-1000"), gs.S("7"))}, got, "start")
	e := gs.L(gs.S("HostFixture"), gs.S("19"), gs.S("20"), gs.S("1048575"), gs.L(gs.S("6"), gs.S("1")))
	got, err = p.MatchResultsEvent("7", []gs.Value{e}, gs.Value{}, nil)
	require.NoError(t, err)
	titletest.RequireValues(t, []gs.Value{gs.S("71"), gs.L(gs.S("7"), gs.S("38"), gs.L(gs.L(gs.S("HostFixture"),
		gs.L(game.Strs("0", "0", "1", "1", "0", "0", "0", "1", "0", "0", "0", "0")...))))}, got, "results")
	// Fields: 0 team, 1-16 kills by victim level, 17 deaths, 18 team kills
	// (suicides included), 19 seconds. In Team Survival the only team with a
	// player still standing wins.
	winner := gs.L(gs.S("HostFixture"), gs.S("19"), gs.S("20"), gs.S("1048575"),
		gs.L(append(append(game.Strs("2", "1", "0", "1"), game.Strs(strings.Split(strings.Repeat("0", 13), "")...)...), game.Strs("0", "0", "25")...)...))
	loser := gs.L(gs.S("GuestFixture"), gs.S("19"), gs.S("20"), gs.S("1048575"),
		gs.L(append(append(game.Strs("3"), game.Strs(strings.Split(strings.Repeat("0", 16), "")...)...), game.Strs("1", "1", "25")...)...))
	got, err = p.MatchResultsEvent("8", []gs.Value{winner, loser}, gs.S("2"), nil)
	require.NoError(t, err)
	want := gs.L(gs.L(gs.S("HostFixture"), gs.L(game.Strs("0", "0", "2", "2", "0", "0", "0", "0", "1", "1", "0", "25")...)),
		gs.L(gs.S("GuestFixture"), gs.L(game.Strs("0", "0", "-1", "0", "1", "0", "1", "0", "1", "0", "0", "25")...)))
	titletest.RequireValue(t, want, got[1].Items[2], "team survival records")
	got, err = p.MatchResultsEvent("9", []gs.Value{winner, loser}, gs.S("1"), nil)
	require.NoError(t, err)
	for _, record := range got[1].Items[2].Items {
		titletest.RequireValues(t, game.Strs("1", "0", "0"), record.Items[1].Items[7:10], "survival record %s", servicetest.Show([]gs.Value{record}))
	}
	// Ladder changes fill LEVEL and RATING by case-folded name.
	got, err = p.MatchResultsEvent("9", []gs.Value{winner}, gs.S("1"), r6.Changes{"hostfixture": {Rating: 12, Level: 1}})
	require.NoError(t, err)
	titletest.RequireValues(t, game.Strs("1", "12"), got[1].Items[2].Items[0].Items[1].Items[:2], "changes")
	_, err = p.MatchResultsEvent("9", []gs.Value{winner}, gs.S("1"), map[string][]int64{})
	require.Error(t, err, "foreign ladder changes accepted")
	for _, bad := range []gs.Value{gs.L(gs.S("HostFixture")), gs.L(gs.S(""), gs.S("19"), gs.S("20"), gs.S("1"), gs.L()),
		gs.L(gs.S(strings.Repeat("x", 33)), gs.S("1"), gs.S("1"), gs.S("1"), gs.L()),
		gs.L(gs.S("HostFixture"), gs.S("19"), gs.S("20"), gs.S("1"), gs.L(gs.S("one")))} {
		_, err := p.MatchResultsEvent("7", []gs.Value{bad}, gs.Value{}, nil)
		require.Error(t, err, "result %s accepted", servicetest.Show([]gs.Value{bad}))
	}
	for _, id := range []string{"", "x", "4294967296", "-1"} {
		_, err := p.MatchResultsEvent(id, []gs.Value{e}, gs.Value{}, nil)
		require.Error(t, err, "match ID %q accepted", id)
	}
	c := codec(h)
	titletest.RequireValues(t, []gs.Value{gs.S("38"), gs.L(gs.S("45"), gs.L(gs.S("-1000")))}, c.RoomNoticeReply(room, 45), "45 reply")
	require.Nil(t, c.RoomNoticeReply(room, 70), "70 has a reply")
}
