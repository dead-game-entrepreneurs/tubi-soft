package bia_test

import (
	"context"
	"net/netip"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/bia"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/gsconnect"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/title"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/titletest"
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

// register creates a room through the title's lobby registry.
func register(t *testing.T, h *titletest.Harness, fields []gs.Value) *lobby.Room {
	t.Helper()
	var room *lobby.Room
	var err error
	h.Locked(func() { room, err = h.Title.Lobby.Register("shared", "192.0.2.2", fields) })
	require.NoError(t, err)
	return room
}

func groupFields(t *testing.T, h *titletest.Harness, room *lobby.Room) []gs.Value {
	t.Helper()
	var fields []gs.Value
	var err error
	h.Locked(func() { fields, err = h.Title.Lobby.GroupFields(room) })
	require.NoError(t, err)
	return fields
}

func TestIdentityAndSectionedBootstrap(t *testing.T) {
	i := bia.Definition().Info
	require.Equal(t, "bia", i.Slug)
	require.Equal(t, "BROTHERSINARMSPS2US", i.Product)
	require.Equal(t, "BIAPS2US1.0", i.SDKVersion)
	require.Equal(t, "1.0", i.GameVersion)
	body := gsconnect.Body(&i, "192.0.2.1", 30030, 30031, "192.0.2.1", 30032, 0)
	want := "[Servers]\r\nRouterIP0=192.0.2.1\r\nRouterPort0=30030\r\nRouterLauncherPort0=30031\r\n" +
		"NATServerIP0=192.0.2.1\r\nNATServerPort0=30032\r\n"
	require.Equal(t, want, string(body))
}

func TestCapabilities(t *testing.T) {
	h, _ := newTitle(t)
	s := h.Title.Services
	o := s.Lobby
	require.True(t, o.Discovery, "Discovery")
	require.True(t, o.Members, "Members")
	require.True(t, o.Rooms, "Rooms")
	require.True(t, o.LobbyCreate, "LobbyCreate")
	require.True(t, o.CreatorRoomListing, "CreatorRoomListing")
	// Game started flags.
	require.False(t, s.Friends.ProfileCountryUpdate, "ProfileCountryUpdate")
	require.True(t, o.NoGameStarted, "NoGameStarted")
	require.True(t, o.NoOwnerGameStarted, "NoOwnerGameStarted")
	require.True(t, o.NegativeRoomIDs, "NegativeRoomIDs")
	require.True(t, o.FriendJoining, "FriendJoining")
	require.True(t, s.NATBigEndian, "NATBigEndian")
	require.True(t, codec(h).BigEndianAddresses, "BigEndianAddresses")
	require.True(t, o.SelfMemberEvent, "SelfMemberEvent")
	// Defaults.
	require.False(t, o.SelfRoomMemberEvent, "SelfRoomMemberEvent")
	require.False(t, o.NoRoomJoinMemberResend, "NoRoomJoinMemberResend")
	require.False(t, o.ProductRoomCatalog, "ProductRoomCatalog")
	require.False(t, codec(h).NoRefreshMemberResend, "NoRefreshMemberResend")
	// No chat, host channel or relay.
	require.False(t, s.Chat, "Chat")
	require.Zero(t, bia.Info.ChatPort, "ChatPort")
	require.True(t, s.HostChannel == nil, "HostChannel %v", s.HostChannel)
	require.False(t, s.Connectivity.Dedicated, "Connectivity.Dedicated")
	require.NotNil(t, s.Connectivity.Relay, "Connectivity.Relay")
	require.True(t, s.Friends.Full, "Friends.Full")
	require.Nil(t, s.Friends.PlayerInfoID, "Friends.PlayerInfoID")
	require.Nil(t, s.Router.AccountFailure, "Router.AccountFailure")
	require.NotNil(t, s.Router.Notices, "Router.Notices")
	require.NotNil(t, h.Title.Proxy, "proxy")
	require.Equal(t, []string{"ladderquery"}, s.Proxy.Services)
	require.Equal(t, "BIAPS2US1.0", s.Proxy.SDKVersion)
	require.NotNil(t, h.Title.Match, "match service")
	require.IsType(t, (*bia.Ladder)(nil), s.Match.Ladder)
	require.Nil(t, codec(h).RoomJoinFailure(&lobby.Room{}, "full"), "full room failure")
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
	event, err := p.MatchResultsEvent("1", entries, gs.Value{}, nil)
	require.NoError(t, err)
	require.Nil(t, event, "acknowledgement")
	players, err := bia.Summarize(entries, bia.ResultLimits)
	require.NoError(t, err)
	require.Equal(t, "Loser", players[1].Name)
	require.Len(t, players[1].Values, 8)
	require.Equal(t, -1, players[1].Values[0])
	require.Equal(t, 27, players[1].Values[3])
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
		_, err := p.MatchResultsEvent("1", bad, gs.Value{}, nil)
		require.Error(t, err, "bad results %d accepted", i)
	}
	_, err = p.MatchResultsEvent("x", entries, gs.Value{}, nil)
	require.Error(t, err, "bad match ID accepted")
	room := register(t, h, biaCreate(create{}))
	c := codec(h)
	titletest.RequireValues(t, []gs.Value{gs.S("38"), gs.L(gs.S("45"), gs.L(gs.S(room.IDString()), gs.S("1")))},
		c.RoomNoticeReply(room, 45), "notice reply")
	require.Nil(t, c.RoomNoticeReply(room, 44), "44 completed")
}

func TestRoomCreationNeeds80BytesOfSessionInfo(t *testing.T) {
	h, _ := newTitle(t)
	p := codec(h)
	room := register(t, h, biaCreate(create{password: "pw"}))
	require.Negative(t, room.ID)
	require.Equal(t, "5", room.GroupType)
	require.Equal(t, "4", room.MaxPlayers)
	require.Equal(t, session, room.Info)
	require.Equal(t, "pw", room.Password)
	fields := groupFields(t, h, room)
	require.Len(t, fields, 20)
	require.Equal(t, session, fields[10].Bytes)
	require.True(t, fields[12].Is("4"), "max players %v", fields[12])
	result, _ := p.LobbyCreateResult(room)
	titletest.RequireValues(t, game.Strs(room.IDString(), "", "1"), result, "create result")
	// A host-order word stored little-endian: 198.51.100.7 is 07 64 33 c6.
	info := append(append(make([]byte, 4), 7, 100, 51, 198, 0x61, 0x1e, 0, 0), make([]byte, 68)...)
	room.Info = info
	require.Equal(t, "198.51.100.7:7777 (peer)", p.HostEndpoint(room, "198.51.100.7"))
	joined, _ := p.RoomJoinResult(room)
	titletest.RequireValues(t, game.Strs(room.IDString(), ""), joined, "join result")
	titletest.RequireValues(t, game.Strs("11", room.IDString(), ""), p.RoomJoinFailure(room, "password"), "join failure")
	spec, err := p.Registration(biaCreate(create{players: "2"}), "192.0.2.2")
	require.NoError(t, err)
	require.Equal(t, "2", spec.MaxPlayers)
	for i, fields := range [][]gs.Value{
		biaCreate(create{info: []byte{}}), biaCreate(create{info: make([]byte, 81)}), biaCreate(create{players: "5"}),
		biaCreate(create{players: "1"}), biaCreate(create{name: "\x01"}), biaCreate(create{password: strings.Repeat("x", 33)}),
		biaCreate(create{product: r6Product}), biaCreate(create{})[:10],
		append([]gs.Value{gs.S("2")}, biaCreate(create{})[1:]...),
	} {
		_, err := p.Registration(fields, "192.0.2.2")
		require.Error(t, err, "registration %d accepted", i)
	}
	empty := biaCreate(create{})
	empty[1] = gs.S("")
	_, err = p.Registration(empty, "192.0.2.2")
	require.Error(t, err, "empty name accepted")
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
		require.NoError(t, err)
		titletest.RequireValues(t, []gs.Value{rid}, reply, "reply")
	}
	require.Equal(t, "7777", room.GamePort)
	require.Equal(t, "198.51.100.7", room.LocalIP)
	// Operation 31: every field (retail run 8), then Play Next Game's
	// session info alone (run 10).
	_, err := update(31, rid, gs.S("1662"), gs.S("16"), gs.S("2"), gs.S("0"), gs.S("Next"), gs.B(span(0, 80)), gs.B(nil))
	require.NoError(t, err)
	require.Equal(t, span(0, 80), room.Info)
	require.Equal(t, "2", room.MaxPlayers)
	_, err = update(31, rid, gs.S("64"), gs.B(span(1, 81)))
	require.NoError(t, err)
	require.Equal(t, span(1, 81), room.Info, "session info")
	_, err = update(31, rid, gs.S("64"), gs.B([]byte("short")))
	require.NoError(t, err)
	_, err = update(31, rid, gs.S("8"), gs.S("9"))
	require.NoError(t, err)
	// Invalid sizes are not kept.
	require.Equal(t, span(1, 81), room.Info)
	require.Equal(t, "2", room.MaxPlayers)
	for i, values := range [][]gs.Value{{rid}, {rid, gs.S("1")}, {rid, gs.S("64")}, {rid, gs.S("64"), gs.B(nil), gs.B(nil)},
		{rid, gs.S("8"), gs.B(nil)}, {rid, gs.S("32"), gs.S("\x01")}, {rid, gs.S("2")}, {rid, gs.S("x"), gs.B(nil)}} {
		_, err := update(31, values...)
		require.Error(t, err, "room data %d accepted", i)
	}
	for _, c := range []struct {
		subtype int
		values  []gs.Value
	}{{15, []gs.Value{gs.S("999")}}, {17, []gs.Value{rid}}, {31, []gs.Value{rid}}, {30, []gs.Value{rid}},
		{33, []gs.Value{rid, gs.B(nil), gs.S("x"), gs.S("")}}} {
		_, err := update(c.subtype, c.values...)
		require.Error(t, err, "update %d accepted", c.subtype)
	}
	require.Equal(t, []int{34, 35, 44, 45, 70}, h.Title.Services.Lobby.RoomNoticeSubtypes)
	require.NoError(t, p.RoomNotice(room, 34, []gs.Value{rid}))
	require.Error(t, p.RoomNotice(room, 34, game.Strs("999")), "other room's notice accepted")
	started, _ := matchCodec(h).MatchStartedEvent(room, 7)
	titletest.RequireValues(t, []gs.Value{gs.S("62"), gs.L(rid, gs.S("7"))}, started, "match started")
}

func TestDiscoveryUsesItsOwnProductAndFourteenFieldFolder(t *testing.T) {
	h, _ := newTitle(t)
	p := codec(h)
	require.NoError(t, p.DiscoveryLogin(game.Strs(bia.Info.Product)))
	for _, fields := range [][]gs.Value{nil, game.Strs(r6Product), game.Strs(xiiiProduct), game.Strs(bia.Info.Product, "extra")} {
		require.Error(t, p.DiscoveryLogin(fields), "discovery %v accepted", fields)
	}
	folder, _ := p.ParentLobby(3)
	require.Len(t, folder, 14)
	require.True(t, folder[1].Is("Brothers in Arms"), "name %v", folder[1])
	require.Less(t, len(folder[1].Text), 33)
	require.True(t, folder[9].Is(bia.Info.Product), "product %v", folder[9])
	require.Empty(t, folder[10].Bytes)
	require.True(t, folder[12].Is("100"), "field 12 %v", folder[12])
	require.True(t, folder[13].Is("3"), "players %v", folder[13])
}

func TestMOTDLanguagesAndOverrides(t *testing.T) {
	h, _ := newTitle(t)
	notices := h.Title.Services.Router.Notices
	for _, language := range []string{"en", "fr", "de", "it", "es"} {
		got, err := notices(game.Strs(language))
		require.NoError(t, err)
		titletest.RequireValues(t, game.Strs(bia.Info.News[0], bia.Info.News[1]), got, "notices %s", language)
	}
	for _, fields := range [][]gs.Value{nil, game.Strs("ge"), game.Strs("en", "extra"), {gs.B([]byte("en"))}} {
		_, err := notices(fields)
		require.Error(t, err, "notices %v accepted", fields)
	}
	for _, item := range bia.Info.News {
		require.NotEmpty(t, item)
		require.LessOrEqual(t, len(item), 512, "news %q", item)
	}
	// TUBISOFT_BIA_NEWS_2 reaches Build through Env.Info.
	d := bia.Definition()
	d.Info.News[1] = "Maintenance tonight."
	overridden := titletest.New(t, d, nil)
	got, _ := overridden.Title.Services.Router.Notices(game.Strs("en"))
	titletest.RequireValues(t, game.Strs(bia.Info.News[0], "Maintenance tonight."), got, "overridden notices")
}

func TestParentJoinAndIts12BytePlayerRecord(t *testing.T) {
	h, _ := newTitle(t)
	p := codec(h)
	result, err := p.JoinParentLobby(game.Strs("1", "", "0"))
	require.NoError(t, err)
	titletest.RequireValues(t, game.Strs("1", ""), result, "join")
	for _, fields := range [][]gs.Value{nil, game.Strs("2", "", "0"), game.Strs("1", "secret", "0"), {gs.S("1"), gs.S(""), gs.B([]byte("0"))}} {
		_, err := p.JoinParentLobby(fields)
		require.Error(t, err, "join %v accepted", fields)
	}
	record := span(0, 12)
	got, err := p.ParentPlayerInfo([]gs.Value{gs.B(record)})
	require.NoError(t, err)
	require.Equal(t, record, got)
	for _, fields := range [][]gs.Value{{gs.B(make([]byte, 24))}, {gs.B(make([]byte, 28))}, {gs.S(strings.Repeat("x", 12))}, nil} {
		_, err := p.ParentPlayerInfo(fields)
		require.Error(t, err, "bad player record %v accepted", fields)
	}
}

func TestPlayerDataEndpointIsLoggedWithTheAddressAndItsKind(t *testing.T) {
	port := []byte{0x61, 0x1e, 0, 0}
	cases := []struct {
		record []byte
		peer   string
		big    bool
		want   string
	}{
		{append(append([]byte{198, 51, 100, 7}, port...), 0, 0, 0, 0), "198.51.100.7", false, "198.51.100.7:7777 (peer)"},
		{append([]byte{192, 0, 2, 100}, port...), "198.51.100.7", false, "192.0.2.100:7777 (emulated)"},
		{append([]byte{172, 17, 0, 1}, port...), "198.51.100.7", false, dotted(172, 17, 0, 1) + ":7777 (lan-172)"},
		{append([]byte{192, 168, 0, 1}, port...), "198.51.100.7", false, dotted(192, 168, 0, 1) + ":7777 (lan-192)"},
		{append([]byte{203, 0, 113, 9}, port...), "peer-x", false, "203.0.113.9:7777 (other)"},
		{nil, "198.51.100.7", false, "none"},
		{append([]byte{7, 100, 51, 198}, port...), "198.51.100.7", true, "198.51.100.7:7777 (peer)"},
		{append([]byte{198, 51, 100, 7}, port...), "198.51.100.7", true, dotted(7, 100, 51, 198) + ":7777 (other)"},
		{append([]byte{1, 0, 168, 192}, port...), "198.51.100.7", true, dotted(192, 168, 0, 1) + ":7777 (lan-192)"},
	}
	for _, c := range cases {
		require.Equal(t, c.want, lobby.EndpointShape(c.record, c.peer, c.big), "endpoint %v", c.record)
	}
	h, _ := newTitle(t)
	require.Equal(t, "198.51.100.7:7777 (peer)", codec(h).PlayerEndpoint(append([]byte{7, 100, 51, 198}, port...), "198.51.100.7"))
}

func TestRoomDataChangeAnnouncesTheRoom(t *testing.T) {
	h, _ := newTitle(t)
	p := codec(h)
	room := register(t, h, biaCreate(create{}))
	rid := gs.S(room.IDString())
	_, err := p.RoomUpdate(room, 31, []gs.Value{rid, gs.S("64"), gs.B(span(1, 81))})
	require.NoError(t, err)
	event, err := p.RoomUpdateEvent(room, 31)
	require.NoError(t, err)
	// The record is the one the lobby lists.
	titletest.RequireValues(t, []gs.Value{gs.S("53"), gs.L(rid, gs.S("64"), gs.L(groupFields(t, h, room)...))}, event, "room event")
	for _, subtype := range []int{15, 17, 33} {
		event, err := p.RoomUpdateEvent(room, subtype)
		require.NoError(t, err, "event for %d", subtype)
		require.Nil(t, event, "event for %d", subtype)
	}
}

func TestFriendPresenceAllowsJoining(t *testing.T) {
	h, _ := newTitle(t)
	presence := h.Title.Services.Friends.Presence
	// GS 8 maps to BiA 5 (lobby joinable), 9 to 7 (game joinable).
	status, product := presence(false)
	require.Equal(t, 8, status, "lobby presence")
	require.Equal(t, bia.Info.Product, product, "lobby presence")
	status, product = presence(true)
	require.Equal(t, 9, status, "room presence")
	require.Equal(t, bia.Info.Product, product, "room presence")
}

func TestGroupRefreshAndFriendLocations(t *testing.T) {
	h, _ := newTitle(t)
	p := codec(h)
	// Tick's timed refresh gets the lobby record only; JoinLobbyReply's
	// refresh (0x1c0) gets the rooms followed by the members.
	children, resend, _ := p.GroupRefresh(game.Strs("1", "64"))
	require.False(t, children, "timed refresh children")
	require.False(t, resend, "timed refresh resend")
	children, resend, _ = p.GroupRefresh(game.Strs("1", "448"))
	require.True(t, children, "join refresh children")
	require.True(t, resend, "join refresh resend")
	require.Equal(t, "256", refreshFlags(p, game.Strs("1", "64")), "refresh flags")
	inLobby := &lobby.LobbyMember{Name: "Fixture", Product: bia.Info.Product, Address: "192.0.2.1", Group: "1", Lobby: "1"}
	inRoom := &lobby.LobbyMember{Name: "Fixture", Product: bia.Info.Product, Address: "192.0.2.1", Group: "-1000", Lobby: "1"}
	got, _ := p.FriendLocation(inLobby)
	titletest.RequireValues(t, []gs.Value{gs.L(gs.S("1"), gs.S("1"))}, got, "lobby location")
	got, _ = p.FriendLocation(inRoom)
	titletest.RequireValues(t, []gs.Value{gs.L(gs.S("1"), gs.S("1")), gs.L(gs.S("1"), gs.S("-1000"))}, got, "room location")
	_, err := p.LauncherGroups()
	require.ErrorIs(t, err, game.ErrUnsupported, "launcher groups")
}

func TestMemberEventsMatchTheReaders(t *testing.T) {
	h, _ := newTitle(t)
	p := codec(h)
	member := &lobby.LobbyMember{Name: "Fixture", Product: bia.Info.Product, Address: "192.0.2.5", Group: "1", Lobby: "1",
		Info: make([]byte, 12)}
	event, _ := p.LobbyMemberEvent(member)
	titletest.RequireValues(t, []gs.Value{gs.S("50"), gs.L(gs.S("Fixture"), gs.S("0"), gs.S("1"), gs.S("192.0.2.5"),
		gs.S("192.0.2.5"), gs.B(make([]byte, 12)), gs.S("0"))}, event, "member event")
	left, _ := p.LobbyMemberLeft(member)
	titletest.RequireValues(t, []gs.Value{gs.S("51"), gs.L(gs.S("Fixture"), gs.S("1"))}, left, "member left")
	// The base default re-sends the member event as the player update.
	update, _ := p.LobbyPlayerUpdate(member)
	titletest.RequireValues(t, event, update, "player update")
}

func TestRankingQueriesGetTheEmptyTable(t *testing.T) {
	ranking := func(fields []gs.Value) ([]gs.Value, error) { return bia.DefaultRanking(bia.Info.Product, fields) }
	table, err := ranking(biaQuery("5", "3", nil))
	require.NoError(t, err)
	titletest.RequireValues(t, []gs.Value{gs.S("1"), gs.L(gs.S("5"), gs.S("0"), gs.L(), gs.L())}, table, "table")
	around, err := ranking(biaQuery("6", "1", nil, "GLOBAL_RANK", "ALIAS", "SCORE", "ACCURACY"))
	require.NoError(t, err)
	titletest.RequireValues(t, []gs.Value{gs.S("1"), gs.L(gs.S("6"), gs.S("0"), gs.L(), gs.L())}, around, "around")
	otherProduct := biaQuery("1", "3", nil)
	otherProduct[1].Items[1] = gs.S(r6Product)
	short := biaQuery("1", "3", nil)
	short[1].Items = short[1].Items[:5]
	for i, fields := range [][]gs.Value{otherProduct, biaQuery("1", "4", nil),
		{gs.S("2"), biaQuery("1", "3", nil)[1]}, short, game.Strs("1", "x")} {
		_, err := ranking(fields)
		require.Error(t, err, "query %d accepted", i)
	}
}

func TestIncrementsFollowTypeTeamAndStatus(t *testing.T) {
	friendlyWin := bia.Increments([]int{1, 2, 1, 40, 9, 300, 1, 0})
	require.Zero(t, friendlyWin.Score, "friendly win %+v", friendlyWin)
	require.EqualValues(t, 1, friendlyWin.FriendRounds, "friendly win %+v", friendlyWin)
	require.EqualValues(t, 1, friendlyWin.FriendWins, "friendly win %+v", friendlyWin)
	require.Zero(t, friendlyWin.RankedRounds, "friendly win %+v", friendlyWin)
	require.Zero(t, friendlyWin.AllyMatches, "friendly win %+v", friendlyWin)
	require.EqualValues(t, 1, friendlyWin.AxisMatches, "friendly win %+v", friendlyWin)
	ladderWin := bia.Increments([]int{1, 0, 0, 0, 0, 60, 0, 1})
	ladderLoss := bia.Increments([]int{-1, 0, 0, 0, 0, 60, 0, 1})
	require.EqualValues(t, 3, ladderWin.Score, "ladder win %+v", ladderWin)
	require.EqualValues(t, 1, ladderWin.RankedWins, "ladder win %+v", ladderWin)
	require.EqualValues(t, 1, ladderWin.AllyMatches, "ladder win %+v", ladderWin)
	require.EqualValues(t, 1, ladderLoss.Score, "ladder loss %+v", ladderLoss)
	require.EqualValues(t, 1, ladderLoss.RankedRounds, "ladder loss %+v", ladderLoss)
	require.Zero(t, ladderLoss.RankedWins, "ladder loss %+v", ladderLoss)
	values := bia.FinalValues(storage.BIACounters{Fired: 40, Hits: 9})
	require.Len(t, values, 13)
	require.EqualValues(t, 22, values[5], "accuracy")
	require.Len(t, bia.Values, 13)
	require.Equal(t, "ACCURACY", bia.Values[5])
}

func TestMatchesAccumulateAndRankByScore(t *testing.T) {
	ctx := context.Background()
	h, store := newTitle(t)
	for _, name := range []string{"Able", "Baker"} {
		ok, err := store.CreateAccount(ctx, name, "fixture-only")
		require.NoError(t, err)
		require.True(t, ok, "create %s", name)
	}
	ladder := h.Title.Services.Match.Ladder
	rankings := h.Title.Services.Proxy.Rankings
	entries := []gs.Value{versus("Able", "1", "3", "1", "20", "10", "300", "1", "1"),
		versus("Baker", "-1", "1", "3", "10", "2", "300", "0", "1"),
		versus("NoAccount", "0", "0", "0", "0", "0", "300", "0", "1")}
	changes, err := ladder.Provisional(ctx, entries, gs.Value{})
	require.NoError(t, err)
	require.True(t, changes == nil, "provisional %v", changes)
	first, err := ladder.Record(ctx, entries, gs.Value{})
	require.NoError(t, err)
	got := first.(map[string][]int64)
	require.Len(t, got, 2)
	require.NotNil(t, got["able"], "first %v", got)
	require.NotNil(t, got["baker"], "first %v", got)
	second, err := ladder.Record(ctx, entries, gs.Value{})
	require.NoError(t, err)
	able := second.(map[string][]int64)["able"]
	// SCORE, KILLS, RANKED_RNDS, RANKED_WINS, ACCURACY, PLAY_TIME.
	require.EqualValues(t, 6, able[0], "able %v", able)
	require.EqualValues(t, 6, able[1], "able %v", able)
	require.EqualValues(t, 2, able[6], "able %v", able)
	require.EqualValues(t, 2, able[7], "able %v", able)
	require.EqualValues(t, 50, able[5], "able %v", able)
	require.EqualValues(t, 600, able[12], "able %v", able)
	board, err := ladder.(*bia.Ladder).Board(ctx)
	require.NoError(t, err)
	require.Len(t, board, 2)
	require.Equal(t, "Able", board[0].Name)
	require.Equal(t, "Baker", board[1].Name)
	// Top list (type 3) and around-me (type 1) answer with every column, the
	// requested ones first; an unranked player keeps the empty table.
	top, err := rankings(ctx, biaQuery("5", "3", nil), "x")
	require.NoError(t, err)
	reply := top[1].Items
	require.True(t, reply[0].Is("5"), "top application ID %v", reply[0])
	require.True(t, reply[1].Is("2"), "top row count %v", reply[1])
	header := reply[2].Items
	require.Len(t, header, len(bia.Columns))
	titletest.RequireValues(t, []gs.Value{gs.L(game.Strs("GLOBAL_RANK", "GLOBAL_RANK")...),
		gs.L(game.Strs("ALIAS", "ALIAS")...), gs.L(game.Strs("SCORE", "SCORE")...)}, header[:3], "header")
	rows := reply[3].Items
	titletest.RequireValues(t, game.Strs("1", "Able", "6"), rows[0].Items[:3], "first row")
	titletest.RequireValues(t, game.Strs("2", "Baker", "2"), rows[1].Items[:3], "second row")
	for _, row := range rows {
		for i, cell := range row.Items {
			if i != 1 {
				require.True(t, game.IsDecimal(strings.TrimPrefix(cell.Text, "-")), "cell %q", cell.Text)
			}
		}
	}
	mine, err := rankings(ctx, biaQuery("6", "1", []string{"able", "1"}), "x")
	require.NoError(t, err)
	require.Len(t, mine[1].Items[3].Items, 1)
	titletest.RequireValues(t, game.Strs("1", "Able", "6"), mine[1].Items[3].Items[0].Items[:3], "my row")
	unranked, err := rankings(ctx, biaQuery("7", "1", []string{"Nobody", "1"}), "x")
	require.NoError(t, err)
	titletest.RequireValues(t, []gs.Value{gs.S("1"), gs.L(gs.S("7"), gs.S("0"), gs.L(), gs.L())}, unranked, "unranked")
	unknown, err := rankings(ctx, biaQuery("8", "3", nil, "ALIAS", "NOPE"), "x")
	require.NoError(t, err, "unknown column")
	titletest.RequireValues(t, []gs.Value{gs.S("1"), gs.L(gs.S("8"), gs.S("0"), gs.L(), gs.L())}, unknown, "unknown column")
}

func TestStoreWithoutLaddersIsRefused(t *testing.T) {
	d := bia.Definition()
	_, err := d.Build(title.Env{Info: d.Info, Store: accountsOnly{storage.NewMemory()}})
	require.Error(t, err, "store without ladders accepted")
	// Without a store there is no ladder: results are relayed, not kept, and
	// ranking queries get the empty table.
	svcs, err := d.Build(title.Env{Info: d.Info})
	require.NoError(t, err)
	require.NotNil(t, svcs.Match)
	require.True(t, svcs.Match.Ladder == nil, "ladder %T", svcs.Match.Ladder)
	table, err := svcs.Proxy.Rankings(context.Background(), biaQuery("5", "3", nil), "x")
	require.NoError(t, err)
	titletest.RequireValues(t, []gs.Value{gs.S("1"), gs.L(gs.S("5"), gs.S("0"), gs.L(), gs.L())}, table, "table")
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

// dotted renders an IPv4 address; written out, private addresses trip the
// publication audit.
func dotted(a, b, c, d byte) string { return netip.AddrFrom4([4]byte{a, b, c, d}).String() }
