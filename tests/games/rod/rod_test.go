package rod_test

import (
	"encoding/binary"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/rod"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/gsconnect"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/relay"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/title"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/servicetest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/titletest"
)

// Fixtures shared with tests/test_rod_rooms.py.

// playerInfo: two flag bytes, two opaque bytes, host-order address, port,
// padding (struct "<BBHIHH").
func playerInfo(address string, port int, nat bool) []byte {
	info := make([]byte, rod.PlayerInfoBytes)
	if nat {
		info[1] = 1
	}
	octets := netip.MustParseAddr(address).As4()
	binary.LittleEndian.PutUint32(info[4:], binary.BigEndian.Uint32(octets[:]))
	binary.LittleEndian.PutUint16(info[8:], uint16(port))
	return info
}

func defaultPlayerInfo() []byte { return playerInfo("198.51.100.7", 7777, true) }

func sessionInfo(port, players, mapID int) []byte {
	info := make([]byte, rod.SessionInfoBytes)
	binary.LittleEndian.PutUint32(info[0:], uint32(mapID))
	binary.LittleEndian.PutUint16(info[28:], uint16(players))
	binary.LittleEndian.PutUint16(info[32:], uint16(port))
	return info
}

func defaultSessionInfo() []byte { return sessionInfo(7777, 4, 1) }

func createFields(password string, info []byte) []gs.Value {
	if info == nil {
		info = defaultSessionInfo()
	}
	return []gs.Value{gs.S("1"), gs.S("Fixture room"), gs.S(rod.Info.Product), gs.S("5"), gs.S("4"), gs.S("0"),
		gs.B(info), gs.S(password), gs.S("1.0"), gs.S(rod.Info.SDKVersion), gs.B(nil)}
}

func newCodec() *rod.LobbyCodec { return rod.NewLobbyCodec(rod.Info) }

// newRod assembles 187 exactly as the server will.
func newRod(t *testing.T, opts ...titletest.Option) *titletest.Harness {
	return titletest.New(t, rod.Definition(), nil, opts...)
}

func build(t *testing.T, info game.Info) title.Services {
	t.Helper()
	svcs, err := rod.Definition().Build(title.Env{Info: info, Getenv: func(string) (string, bool) { return "", false }})
	require.NoError(t, err)
	return svcs
}

// register stores a pending room in a fresh 187 lobby.
func register(t *testing.T, password string, info []byte) (*titletest.Harness, *lobby.Room) {
	t.Helper()
	h := newRod(t)
	var room *lobby.Room
	var err error
	h.Locked(func() { room, err = h.Title.Lobby.Register("host", "192.0.2.2", createFields(password, info)) })
	require.NoError(t, err)
	return h, room
}

func groupFields(t *testing.T, h *titletest.Harness, room *lobby.Room) []gs.Value {
	t.Helper()
	var group []gs.Value
	var err error
	h.Locked(func() { group, err = h.Title.Lobby.GroupFields(room) })
	require.NoError(t, err)
	return group
}

// --- tests/test_rod_profile.py RodProfileTests ---

func TestIdentityAndNativeSectionlessBootstrap(t *testing.T) {
	i := rod.Info
	require.Equal(t, "RODPS2US", i.Product)
	require.Equal(t, "RODPS21.0", i.SDKVersion)
	require.Equal(t, "1.0", i.GameVersion)
	got := string(gsconnect.Body(&i, "192.0.2.1", 30040, 30041, "192.0.2.1", 30042, 0))
	want := "routerip0=192.0.2.1\r\nrouterport0=30040\r\nrouterlauncherport0=30041\r\n" +
		"natserverip0=192.0.2.1\r\nnatserverport0=30042\r\n"
	require.Equal(t, want, got, "bootstrap")
}

// The composition replaces rod.py PROFILE's capability flags.
func TestDefinitionMatchesPythonProfile(t *testing.T) {
	i := rod.Info
	want := game.Info{
		Slug: "rod", Product: "RODPS2US", DisplayName: "187 Ride or Die", GameVersion: "1.0",
		SDKVersion: "RODPS21.0", DefaultPorts: [3]int{30040, 30041, 30042}, RelayPool: [2]int{32400, 32499}, News: i.News,
	}
	require.Equal(t, want, i, "info")
	require.Contains(t, i.News[0], "187 Ride or Die")
	require.NotEmpty(t, i.News[1])
	svcs := build(t, rod.Info)
	require.NotNil(t, svcs.Router.AccountFailure, "router account failure hook")
	require.NotNil(t, svcs.Router.Notices, "router notices hook")
	require.Nil(t, svcs.Proxy)
	require.False(t, svcs.Chat)
	require.Nil(t, svcs.HostChannel)
	require.True(t, svcs.NATBigEndian)
	require.NotNil(t, svcs.Friends)
	require.True(t, svcs.Friends.Full)
	require.False(t, svcs.Friends.ProfileCountryUpdate)
	require.Nil(t, svcs.Friends.PlayerInfoID)
	require.Nil(t, svcs.Friends.Presence)
	require.NotNil(t, svcs.Lobby, "no lobby")
	require.IsType(t, &rod.LobbyCodec{}, svcs.Lobby.Codec)
	options := *svcs.Lobby
	options.Codec = nil
	wantLobby := lobby.Options{
		Discovery: true, Rooms: true, LobbyCreate: true, Members: true, SelfMemberEvent: true,
		SelfRoomMemberEvent: true, NoRoomJoinMemberResend: true, CreatorRoomListing: true, NegativeRoomIDs: true,
		ProductRoomCatalog: true, NoGameStarted: true, NoOwnerGameStarted: true,
		RoomNoticeSubtypes: []int{34, 35, 44, 45, 70},
	}
	require.Equal(t, wantLobby, options, "lobby")
	codec := svcs.Lobby.Codec.(*rod.LobbyCodec)
	require.True(t, codec.BigEndianAddresses)
	require.True(t, codec.NoRefreshMemberResend)
	require.Equal(t, "rod", codec.Slug)
	require.NotNil(t, svcs.Match)
	require.Nil(t, svcs.Match.Ladder)
	require.IsType(t, rod.MatchCodec{}, svcs.Match.Codec)
	// Peer-hosted, adaptive by default: a guest that stays in the room
	// counted as connected.
	require.False(t, svcs.Connectivity.Dedicated)
	require.IsType(t, rod.RelayCodec{}, svcs.Connectivity.Relay)
	require.Equal(t, &relay.Adaptive{ConnectTimeout: 30 * time.Second, Success: relay.StayedInRoom},
		svcs.Connectivity.Adaptive)
	// The assembled runtime has exactly these services.
	h := newRod(t)
	require.NotNil(t, h.Title.Lobby)
	require.NotNil(t, h.Title.Friends)
	require.NotNil(t, h.Title.Match)
	require.Nil(t, h.Title.Proxy)
	require.NotNil(t, h.Title.HostChannel)
}

func TestNewsAcceptsNativeLanguagesAndConfiguredText(t *testing.T) {
	// Configuration (TUBISOFT_ROD_NEWS_1/_2) reaches Build as env.Info.
	configured := rod.Info
	configured.News = [2]string{"First item", "Second item"}
	notices := build(t, configured).Router.Notices
	for _, language := range []string{"en", "fr", "es", "de", "it"} {
		got, err := notices([]gs.Value{gs.S(language)})
		require.NoError(t, err)
		titletest.RequireValues(t, game.Strs("First item", "Second item"), got, language)
	}
	defaults := build(t, rod.Info).Router.Notices
	for _, fields := range [][]gs.Value{nil, game.Strs("en", "extra"), {gs.B([]byte("en"))}, {gs.L(gs.S("en"))}, game.Strs("unknown")} {
		_, err := defaults(fields)
		require.Error(t, err, "accepted %s", servicetest.Show(fields))
	}
}

func TestDiscoveryRejectsOtherTitlesAndHasTheNativeFolderShape(t *testing.T) {
	c := newCodec()
	require.NoError(t, c.DiscoveryLogin(game.Strs("RODPS2US")))
	for _, fields := range [][]gs.Value{nil, game.Strs("XIIIPS2US"), game.Strs("GHOSTRECON2PS2"), game.Strs("RAVENSHIELDPS2"),
		game.Strs("BIAPS2"), game.Strs("RODPS2US", "extra"), {gs.B([]byte("RODPS2US"))}} {
		require.Error(t, c.DiscoveryLogin(fields), "accepted %s", servicetest.Show(fields))
	}
	parent, err := c.ParentLobby(0)
	require.NoError(t, err)
	titletest.RequireValues(t, []gs.Value{gs.S("0"), gs.S("187 Ride or Die"), gs.S("1"), gs.S("1"), gs.S("0"), gs.S("0"), gs.S("1"),
		gs.S(""), gs.S(""), gs.S("RODPS2US"), gs.B(nil), gs.S("0"), gs.S("100"), gs.S("0")}, parent)
	// LobbyRecord (Base) dispatches to the 187 folder.
	record, err := c.LobbyRecord("1", 3)
	require.NoError(t, err)
	parent[13] = gs.S("3")
	titletest.RequireValues(t, parent, record)
}

func TestLobbyRoomsKeepOtherTitleContractsSeparate(t *testing.T) {
	h := newRod(t)
	xiiiRegistration := []gs.Value{gs.S("12"), gs.S("1"), gs.L(
		gs.S("launcher"), gs.S("1"), gs.S("Example"), gs.S("RODPS2US"), gs.S("6"), gs.S("16"), gs.S("0"),
		gs.B([]byte("info")), gs.B([]byte{0}), gs.S(""), gs.S("1.0"), gs.S("RODPS21.0"), gs.S("8208"),
		gs.S("192.0.2.2"), gs.S("7777"), gs.B(nil))}
	var err error
	h.Locked(func() { _, err = h.Title.Lobby.Register("fixture", "192.0.2.2", xiiiRegistration) })
	require.Error(t, err, "XIII registration accepted")
	c := newCodec()
	_, err = c.LauncherGroups()
	require.ErrorIs(t, err, game.ErrUnsupported, "launcher groups")
	_, err = c.FriendLocation(&lobby.LobbyMember{})
	require.ErrorIs(t, err, game.ErrUnsupported, "friend location")
	_, err = c.ParentPlayerInfo([]gs.Value{gs.B(make([]byte, 24))})
	require.Error(t, err, "24-byte player data accepted")
	var children []gs.Value
	h.Locked(func() { children, err = h.Title.Lobby.Children("") })
	require.NoError(t, err)
	require.Empty(t, children)
}

// --- tests/test_rod_rooms.py RodRoomTests ---

func TestPlayerRecordDecodes187OffsetsAndByteOrder(t *testing.T) {
	c := newCodec()
	info := defaultPlayerInfo()
	parsed, err := rod.DecodePlayerInfo(info)
	require.NoError(t, err)
	require.True(t, parsed.NAT)
	require.Equal(t, "198.51.100.7", parsed.Address.String())
	require.Equal(t, 7777, parsed.Port)
	for _, f := range []func([]gs.Value) ([]byte, error){c.ParentPlayerInfo, c.RoomPlayerInfo} {
		got, err := f([]gs.Value{gs.B(info)})
		require.NoError(t, err)
		require.Equal(t, info, got)
	}
	require.Equal(t, "198.51.100.7:7777 (peer)", c.PlayerEndpoint(info, "198.51.100.7"))
	require.Equal(t, "198.51.100.7:7777 (other)", c.PlayerEndpoint(info, "192.0.2.9"))
	require.Equal(t, "none", c.PlayerEndpoint(make([]byte, 24), "192.0.2.9"))
	parsed, _ = rod.DecodePlayerInfo(playerInfo("198.51.100.7", 7777, false))
	require.False(t, parsed.NAT, "NAT flag")
	for _, invalid := range []gs.Value{gs.B(nil), gs.B(make([]byte, 11)), gs.B(make([]byte, 13)), gs.B(make([]byte, 24)), gs.S("text")} {
		_, err := c.RoomPlayerInfo([]gs.Value{invalid})
		require.Error(t, err, "accepted %s", servicetest.Show([]gs.Value{invalid}))
	}
}

func TestParentMembershipAndCatalogAreTitleScoped(t *testing.T) {
	c := newCodec()
	got, err := c.JoinParentLobby(game.Strs("1", "", "448"))
	require.NoError(t, err)
	titletest.RequireValues(t, game.Strs("1", ""), got)
	opts := rod.LobbyOptions(rod.Info)
	require.True(t, opts.SelfMemberEvent)
	require.True(t, opts.ProductRoomCatalog)
	require.True(t, opts.NoRoomJoinMemberResend)
	require.NoError(t, c.RoomCatalog(game.Strs("RODPS2US")))
	for _, fields := range [][]gs.Value{game.Strs("XIIIPS2US"), game.Strs("GHOSTRECON2PS2"), nil,
		game.Strs("RODPS2US", "extra"), {gs.B([]byte("RODPS2US"))}} {
		require.Error(t, c.RoomCatalog(fields), "catalog accepted %s", servicetest.Show(fields))
	}
	for _, fields := range [][]gs.Value{game.Strs("2", "", "0"), game.Strs("1", "secret", "0"), game.Strs("1", "", "-1"), game.Strs("1", "")} {
		_, err := c.JoinParentLobby(fields)
		require.Error(t, err, "join accepted %s", servicetest.Show(fields))
	}
	children, resend, err := c.GroupRefresh(game.Strs("1", "64"))
	require.NoError(t, err, "refresh 64")
	require.False(t, children, "refresh 64 children")
	require.False(t, resend, "refresh 64 resend")
	children, resend, err = c.GroupRefresh(game.Strs("1", "448"))
	require.NoError(t, err, "refresh 448")
	require.True(t, children, "refresh 448 children")
	require.False(t, resend, "refresh 448 resend")
	children, _, err = c.GroupRefresh(game.Strs("1"))
	require.NoError(t, err, "refresh default mask")
	require.True(t, children, "refresh default mask 0x1c0")
	for _, fields := range [][]gs.Value{nil, game.Strs("2"), game.Strs("1", "448", "extra"), game.Strs("1", "x")} {
		_, _, err := c.GroupRefresh(fields)
		require.Error(t, err, "refresh accepted %s", servicetest.Show(fields))
	}
}

func TestNativeRegistrationAndEndpointsPreserveTheSessionBlob(t *testing.T) {
	c := newCodec()
	original := defaultSessionInfo()
	h, room := register(t, "fixture", original)
	require.Negative(t, room.ID, "room ID")
	require.Equal(t, original, room.Info)
	require.Equal(t, "fixture", room.Password)
	require.Equal(t, "7777", room.GamePort)
	require.Equal(t, "1", room.Flags)
	spec, err := c.Registration(createFields("", nil), "192.0.2.2")
	require.NoError(t, err)
	require.Equal(t, "0", spec.Flags)
	require.Equal(t, room.PeerIP+":7777 (peer)", c.HostEndpoint(room, room.PeerIP))
	sessionPort, _ := rod.SessionPort(sessionInfo(0, 4, 1))
	require.Equal(t, rod.GamePort, sessionPort)
	group := groupFields(t, h, room)
	titletest.RequireValues(t, []gs.Value{gs.S("RODPS2US"), gs.B(original), gs.S("0"), gs.S("4")}, group[9:13])
	require.Len(t, group, 20)
	rid := room.IDString()
	created, _ := c.LobbyCreateResult(room)
	titletest.RequireValues(t, game.Strs(rid, "", "1"), created)
	joined, _ := c.RoomJoinResult(room)
	titletest.RequireValues(t, game.Strs(rid, ""), joined)
	titletest.RequireValues(t, game.Strs("11", rid, ""), c.RoomJoinFailure(room, "password"))
	titletest.RequireValues(t, game.Strs("7", rid, ""), c.RoomJoinFailure(room, "full"))
	cases := []struct {
		index   int
		invalid gs.Value
	}{{0, gs.S("2")}, {1, gs.S("")}, {2, gs.S("BIAPS2")}, {3, gs.S("6")}, {4, gs.S("0")},
		{4, gs.S("65")}, {5, gs.S("1")}, {6, gs.B(make([]byte, 35))}, {6, gs.B(make([]byte, 37))},
		{7, gs.S(strings.Repeat("x", 33))}, {8, gs.S("other")}, {9, gs.S("BIAPS21.0")}, {10, gs.B(make([]byte, 16385))}}
	for _, tc := range cases {
		values := createFields("", nil)
		values[tc.index] = tc.invalid
		_, err := c.Registration(values, "192.0.2.2")
		require.Error(t, err, "registration accepted index %d", tc.index)
	}
}

func TestMemberNotificationsDoNotUseBiaOrR6RecordSizes(t *testing.T) {
	c := newCodec()
	member := &lobby.LobbyMember{Name: "Fixture", Product: "RODPS2US", Address: "192.0.2.2", Info: defaultPlayerInfo(), Group: "-1000"}
	event, err := c.LobbyMemberEvent(member)
	require.NoError(t, err)
	titletest.RequireValues(t, []gs.Value{gs.S("50"), gs.L(gs.S("Fixture"), gs.S("0"), gs.S("-1000"), gs.S("192.0.2.2"),
		gs.S("192.0.2.2"), gs.B(defaultPlayerInfo()), gs.S("0"))}, event)
	left, _ := c.LobbyMemberLeft(member)
	titletest.RequireValues(t, []gs.Value{gs.S("51"), gs.L(gs.S("Fixture"), gs.S("-1000"))}, left)
	update, _ := c.LobbyPlayerUpdate(member)
	titletest.RequireValues(t, []gs.Value{gs.S("66"), gs.L(gs.S("Fixture"), gs.B(defaultPlayerInfo()))}, update)
	// The relay codec reads the same event 50 layout.
	name, info, ok := rod.RelayCodec{}.MemberEvent(relay.LobbyChannel, event)
	require.True(t, ok, "relay view")
	_, _, ok = rod.RelayCodec{}.MemberEvent(relay.HostChannel, event)
	require.False(t, ok, "187 has no host channel")
	require.Equal(t, "Fixture", name)
	require.Equal(t, defaultPlayerInfo(), info)
	member.Info = make([]byte, 24)
	_, err = c.LobbyMemberEvent(member)
	require.Error(t, err, "24-byte record accepted")
	// The initial self event has no player data yet.
	member.Info = nil
	_, err = c.LobbyMemberEvent(member)
	require.NoError(t, err)
}

func snapshot(room *lobby.Room) lobby.Room {
	copied := *room
	copied.Info = append([]byte(nil), room.Info...)
	copied.AdditionalInfo = append([]byte(nil), room.AdditionalInfo...)
	return copied
}

func TestMaskedUpdatesValidateBeforeMutatingAndPushNewSettings(t *testing.T) {
	c := newCodec()
	h, room := register(t, "", nil)
	rid := room.IDString()
	info := sessionInfo(8888, 4, 7)
	_, err := c.RoomUpdate(room, 31, []gs.Value{gs.S(rid), gs.S("64"), gs.B(info)})
	require.NoError(t, err)
	require.Equal(t, info, room.Info, "info update")
	require.Equal(t, "8888", room.GamePort, "info update")
	event, err := c.RoomUpdateEvent(room, 31)
	require.NoError(t, err)
	// The codec's record matches the lobby's own group layout.
	titletest.RequireValues(t, []gs.Value{gs.S("53"), gs.L(gs.S(rid), gs.S("64"), gs.L(groupFields(t, h, room)...))}, event)
	room.OwnerName, room.PublicAddress, room.LocalIP = "Host", "203.0.113.9", "198.51.100.8"
	event, _ = c.RoomUpdateEvent(room, 33)
	titletest.RequireValues(t, []gs.Value{gs.S("53"), gs.L(gs.S(rid), gs.S("64"), gs.L(groupFields(t, h, room)...))}, event)
	event, err = c.RoomUpdateEvent(room, 15)
	require.NoError(t, err, "event for 15")
	require.Nil(t, event, "event for 15")
	// Full mask: flag values then limits, name, session info and extra.
	mask := 0x206 | 0x8 | 0x10 | 0x20 | 0x40 | 0x400
	_, err = c.RoomUpdate(room, 31, []gs.Value{gs.S(rid), gs.S(strconv.Itoa(mask)), gs.S(strconv.Itoa(0x4810)),
		gs.S("8"), gs.S("0"), gs.S("Renamed"), gs.B(info), gs.B([]byte("extra"))})
	require.NoError(t, err)
	require.Equal(t, strconv.Itoa(0x4810), room.Flags)
	require.Equal(t, "8", room.MaxPlayers)
	require.Equal(t, "Renamed", room.Name)
	require.Equal(t, []byte("extra"), room.AdditionalInfo)
	_, protected := register(t, "fixture", nil)
	_, err = c.RoomUpdate(protected, 31, game.Strs(protected.IDString(), "2", "0"))
	require.NoError(t, err)
	require.Equal(t, "1", protected.Flags, "password prompt flag lost")
	saved := snapshot(room)
	for _, values := range [][]gs.Value{
		{gs.S(rid), gs.S("64"), gs.B(make([]byte, 80))},
		{gs.S(rid), gs.S("72"), gs.S("4"), gs.B(make([]byte, 35))},
		game.Strs(rid, "32", ""), game.Strs(rid, "1"),
		{gs.S(rid), gs.S("64"), gs.B(info), gs.S("extra")},
		{gs.S(rid), gs.S("1040"), gs.S("1"), gs.B([]byte("extra"))},
		game.Strs(rid, "2"), game.Strs(rid, "8", "0"),
	} {
		_, err := c.RoomUpdate(room, 31, values)
		require.Error(t, err, "accepted %s", servicetest.Show(values))
		require.Equal(t, saved, snapshot(room), "rejected update %s changed the room", servicetest.Show(values))
	}
}

func TestOwnerUpdateAndMatchReplyShapes(t *testing.T) {
	c := newCodec()
	_, room := register(t, "", nil)
	rid := room.IDString()
	for _, tc := range []struct {
		subtype int
		values  []gs.Value
	}{{15, game.Strs(rid)}, {17, game.Strs(rid, "0", "0")}} {
		got, err := c.RoomUpdate(room, tc.subtype, tc.values)
		require.NoError(t, err)
		titletest.RequireValues(t, game.Strs(rid), got)
	}
	started, _ := rod.MatchCodec{}.MatchStartedEvent(room, 12)
	titletest.RequireValues(t, []gs.Value{gs.S("62"), gs.L(gs.S(rid), gs.S("12"))}, started)
	_, err := (rod.MatchCodec{}).MatchResultsEvent("12", nil, gs.Value{}, nil)
	require.ErrorIs(t, err, game.ErrUnsupported, "results event")
	got, err := c.RoomUpdate(room, 33, []gs.Value{gs.S(rid), gs.B(nil), gs.S("8888"), gs.S("198.51.100.8")})
	require.NoError(t, err)
	titletest.RequireValues(t, game.Strs(rid), got)
	require.Equal(t, "8888", room.GamePort)
	require.Equal(t, "198.51.100.8", room.LocalIP)
	// Guests dial the session record's port, so operation 33 writes it there too.
	port, err := rod.SessionPort(room.Info)
	require.NoError(t, err)
	require.Equal(t, 8888, port, "session port")
	_, err = c.RoomUpdate(room, 33, []gs.Value{gs.S(rid), gs.B(nil), gs.S("0"), gs.S("192.0.2.100")})
	require.NoError(t, err)
	require.Equal(t, "8888", room.GamePort, "endpoint changed")
	require.Equal(t, "198.51.100.8", room.LocalIP, "endpoint changed")
	for _, tc := range []struct {
		subtype int
		values  []gs.Value
	}{{17, game.Strs(rid, "0")}, {17, game.Strs(rid, "0", "256")},
		{33, []gs.Value{gs.S(rid), gs.B(nil), gs.S("70000"), gs.S("")}}, {15, game.Strs("-999")}} {
		_, err := c.RoomUpdate(room, tc.subtype, tc.values)
		require.Error(t, err, "accepted %d %s", tc.subtype, servicetest.Show(tc.values))
	}
	for _, subtype := range rod.RoomNoticeSubtypes {
		require.NoError(t, c.RoomNotice(room, subtype, game.Strs(rid)))
		reply := c.RoomNoticeReply(room, subtype)
		if subtype == 45 {
			titletest.RequireValues(t, []gs.Value{gs.S("38"), gs.L(gs.S("45"), gs.L(gs.S(rid)))}, reply)
		} else {
			require.Nil(t, reply, "reply for %d", subtype)
		}
	}
	opts := rod.LobbyOptions(rod.Info)
	require.True(t, opts.NoGameStarted)
	require.True(t, opts.NoOwnerGameStarted)
}

func TestAccountFailureCodes(t *testing.T) {
	failure := build(t, rod.Info).Router.AccountFailure
	titletest.RequireValues(t, []gs.Value{gs.B([]byte{0x66}), gs.L(gs.B([]byte{4, 0, 0, 0}))}, failure(0x66, "unknown-account"))
	titletest.RequireValues(t, []gs.Value{gs.B([]byte{0x66}), gs.L(gs.B([]byte{15, 0, 0, 0}))}, failure(0x66, "password"))
	titletest.RequireValues(t, []gs.Value{gs.B([]byte{1}), gs.L(gs.B([]byte{1, 0, 0, 0}))}, failure(1, "duplicate"))
	require.Nil(t, failure(1, "password"), "unexpected failure body")
	require.Nil(t, failure(0x66, "duplicate"), "unexpected failure body")
}
