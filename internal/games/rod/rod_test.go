package rod_test

import (
	"encoding/binary"
	"errors"
	"net/netip"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/rod"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/gsconnect"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/servicetest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/title"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/title/titletest"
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
	if err != nil {
		t.Fatal(err)
	}
	return svcs
}

// register stores a pending room in a fresh 187 lobby.
func register(t *testing.T, password string, info []byte) (*titletest.Harness, *lobby.Room) {
	t.Helper()
	h := newRod(t)
	var room *lobby.Room
	var err error
	h.Locked(func() { room, err = h.Title.Lobby.Register("host", "192.0.2.2", createFields(password, info)) })
	if err != nil {
		t.Fatal(err)
	}
	return h, room
}

func groupFields(t *testing.T, h *titletest.Harness, room *lobby.Room) []gs.Value {
	t.Helper()
	var group []gs.Value
	var err error
	h.Locked(func() { group, err = h.Title.Lobby.GroupFields(room) })
	if err != nil {
		t.Fatal(err)
	}
	return group
}

func equal(t *testing.T, got, want []gs.Value) {
	t.Helper()
	if !gs.EqualValues(got, want) {
		t.Fatalf("got %s, want %s", servicetest.Show(got), servicetest.Show(want))
	}
}

// --- tests/test_rod_profile.py RodProfileTests ---

func TestIdentityAndNativeSectionlessBootstrap(t *testing.T) {
	i := rod.Info
	if i.Product != "RODPS2US" || i.SDKVersion != "RODPS21.0" || i.GameVersion != "1.0" {
		t.Fatalf("identity %+v", i)
	}
	got := string(gsconnect.Body(&i, "192.0.2.1", 30040, 30041, "192.0.2.1", 30042, 0))
	want := "routerip0=192.0.2.1\r\nrouterport0=30040\r\nrouterlauncherport0=30041\r\n" +
		"natserverip0=192.0.2.1\r\nnatserverport0=30042\r\n"
	if got != want {
		t.Fatalf("bootstrap %q", got)
	}
}

// The composition replaces rod.py PROFILE's capability flags.
func TestDefinitionMatchesPythonProfile(t *testing.T) {
	i := rod.Info
	want := game.Info{
		Slug: "rod", Product: "RODPS2US", DisplayName: "187 Ride or Die", GameVersion: "1.0",
		SDKVersion: "RODPS21.0", DefaultPorts: [3]int{30040, 30041, 30042}, News: i.News,
	}
	if !reflect.DeepEqual(i, want) {
		t.Fatalf("info\n got %+v\nwant %+v", i, want)
	}
	if !strings.Contains(i.News[0], "187 Ride or Die") || i.News[1] == "" {
		t.Fatalf("news %q", i.News)
	}
	svcs := build(t, rod.Info)
	if svcs.Router.AccountFailure == nil || svcs.Router.Notices == nil {
		t.Fatal("router hooks")
	}
	if svcs.Proxy != nil || svcs.Chat || svcs.HostChannel != nil || !svcs.NATBigEndian {
		t.Fatalf("services %+v", svcs)
	}
	if svcs.Friends == nil || !svcs.Friends.Full ||
		svcs.Friends.ProfileCountryUpdate || svcs.Friends.PlayerInfoID != nil || svcs.Friends.Presence != nil {
		t.Fatalf("friends %+v", svcs.Friends)
	}
	if svcs.Lobby == nil {
		t.Fatal("no lobby")
	}
	if _, ok := svcs.Lobby.Codec.(*rod.LobbyCodec); !ok {
		t.Fatalf("lobby codec %T", svcs.Lobby.Codec)
	}
	options := *svcs.Lobby
	options.Codec = nil
	wantLobby := lobby.Options{
		Discovery: true, Rooms: true, LobbyCreate: true, Members: true, SelfMemberEvent: true,
		SelfRoomMemberEvent: true, NoRoomJoinMemberResend: true, CreatorRoomListing: true, NegativeRoomIDs: true,
		ProductRoomCatalog: true, NoGameStarted: true, NoOwnerGameStarted: true,
		RoomNoticeSubtypes: []int{34, 35, 44, 45, 70},
	}
	if !reflect.DeepEqual(options, wantLobby) {
		t.Fatalf("lobby\n got %+v\nwant %+v", options, wantLobby)
	}
	codec := svcs.Lobby.Codec.(*rod.LobbyCodec)
	if !codec.BigEndianAddresses || !codec.NoRefreshMemberResend || codec.Slug != "rod" {
		t.Fatalf("lobby base %+v", codec.Base)
	}
	if svcs.Match == nil || svcs.Match.Ladder != nil {
		t.Fatalf("match %+v", svcs.Match)
	}
	if _, ok := svcs.Match.Codec.(rod.MatchCodec); !ok {
		t.Fatalf("match codec %T", svcs.Match.Codec)
	}
	if svcs.Relay == nil || svcs.Relay.Prefix != "TUBISOFT_ROD_RELAY" {
		t.Fatalf("relay %+v", svcs.Relay)
	}
	if _, ok := svcs.Relay.Codec.(rod.RelayCodec); !ok {
		t.Fatalf("relay codec %T", svcs.Relay.Codec)
	}
	// The assembled runtime has exactly these services.
	h := newRod(t)
	if h.Title.Lobby == nil || h.Title.Friends == nil || h.Title.Match == nil || h.Title.Proxy != nil ||
		h.Title.HostChannel == nil {
		t.Fatalf("assembled %+v", h.Title)
	}
}

func TestNewsAcceptsNativeLanguagesAndConfiguredText(t *testing.T) {
	// Configuration (TUBISOFT_ROD_NEWS_1/_2) reaches Build as env.Info.
	configured := rod.Info
	configured.News = [2]string{"First item", "Second item"}
	notices := build(t, configured).Router.Notices
	for _, language := range []string{"en", "fr", "es", "de", "it"} {
		got, err := notices([]gs.Value{gs.S(language)})
		if err != nil {
			t.Fatal(err)
		}
		equal(t, got, game.Strs("First item", "Second item"))
	}
	defaults := build(t, rod.Info).Router.Notices
	for _, fields := range [][]gs.Value{nil, game.Strs("en", "extra"), {gs.B([]byte("en"))}, {gs.L(gs.S("en"))}, game.Strs("unknown")} {
		if _, err := defaults(fields); err == nil {
			t.Fatalf("accepted %s", servicetest.Show(fields))
		}
	}
}

func TestDiscoveryRejectsOtherTitlesAndHasTheNativeFolderShape(t *testing.T) {
	c := newCodec()
	if err := c.DiscoveryLogin(game.Strs("RODPS2US")); err != nil {
		t.Fatal(err)
	}
	for _, fields := range [][]gs.Value{nil, game.Strs("XIIIPS2US"), game.Strs("GHOSTRECON2PS2"), game.Strs("RAVENSHIELDPS2"),
		game.Strs("BIAPS2"), game.Strs("RODPS2US", "extra"), {gs.B([]byte("RODPS2US"))}} {
		if err := c.DiscoveryLogin(fields); err == nil {
			t.Fatalf("accepted %s", servicetest.Show(fields))
		}
	}
	parent, err := c.ParentLobby(0)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, parent, []gs.Value{gs.S("0"), gs.S("187 Ride or Die"), gs.S("1"), gs.S("1"), gs.S("0"), gs.S("0"), gs.S("1"),
		gs.S(""), gs.S(""), gs.S("RODPS2US"), gs.B(nil), gs.S("0"), gs.S("100"), gs.S("0")})
	// LobbyRecord (Base) dispatches to the 187 folder.
	record, err := c.LobbyRecord("1", 3)
	if err != nil {
		t.Fatal(err)
	}
	parent[13] = gs.S("3")
	equal(t, record, parent)
}

func TestLobbyRoomsKeepOtherTitleContractsSeparate(t *testing.T) {
	h := newRod(t)
	xiiiRegistration := []gs.Value{gs.S("12"), gs.S("1"), gs.L(
		gs.S("launcher"), gs.S("1"), gs.S("Example"), gs.S("RODPS2US"), gs.S("6"), gs.S("16"), gs.S("0"),
		gs.B([]byte("info")), gs.B([]byte{0}), gs.S(""), gs.S("1.0"), gs.S("RODPS21.0"), gs.S("8208"),
		gs.S("192.0.2.2"), gs.S("7777"), gs.B(nil))}
	var err error
	h.Locked(func() { _, err = h.Title.Lobby.Register("fixture", "192.0.2.2", xiiiRegistration) })
	if err == nil {
		t.Fatal("XIII registration accepted")
	}
	c := newCodec()
	if _, err := c.LauncherGroups(); !errors.Is(err, game.ErrUnsupported) {
		t.Fatalf("launcher groups: %v", err)
	}
	if _, err := c.FriendLocation(&lobby.LobbyMember{}); !errors.Is(err, game.ErrUnsupported) {
		t.Fatalf("friend location: %v", err)
	}
	if _, err := c.ParentPlayerInfo([]gs.Value{gs.B(make([]byte, 24))}); err == nil {
		t.Fatal("24-byte player data accepted")
	}
	var children []gs.Value
	h.Locked(func() { children, err = h.Title.Lobby.Children("") })
	if err != nil || len(children) != 0 {
		t.Fatalf("children %v %v", children, err)
	}
}

// --- tests/test_rod_rooms.py RodRoomTests ---

func TestPlayerRecordDecodes187OffsetsAndByteOrder(t *testing.T) {
	c := newCodec()
	info := defaultPlayerInfo()
	parsed, err := rod.DecodePlayerInfo(info)
	if err != nil || !parsed.NAT || parsed.Address.String() != "198.51.100.7" || parsed.Port != 7777 {
		t.Fatalf("decoded %+v %v", parsed, err)
	}
	for _, f := range []func([]gs.Value) ([]byte, error){c.ParentPlayerInfo, c.RoomPlayerInfo} {
		if got, err := f([]gs.Value{gs.B(info)}); err != nil || string(got) != string(info) {
			t.Fatalf("player info %v %v", got, err)
		}
	}
	if got := c.PlayerEndpoint(info, "198.51.100.7"); got != "peer:7777" {
		t.Fatal(got)
	}
	if got := c.PlayerEndpoint(info, "192.0.2.9"); got != "other:7777" {
		t.Fatal(got)
	}
	if got := c.PlayerEndpoint(make([]byte, 24), "192.0.2.9"); got != "none" {
		t.Fatal(got)
	}
	if parsed, _ := rod.DecodePlayerInfo(playerInfo("198.51.100.7", 7777, false)); parsed.NAT {
		t.Fatal("NAT flag")
	}
	for _, invalid := range []gs.Value{gs.B(nil), gs.B(make([]byte, 11)), gs.B(make([]byte, 13)), gs.B(make([]byte, 24)), gs.S("text")} {
		if _, err := c.RoomPlayerInfo([]gs.Value{invalid}); err == nil {
			t.Fatalf("accepted %s", servicetest.Show([]gs.Value{invalid}))
		}
	}
}

func TestParentMembershipAndCatalogAreTitleScoped(t *testing.T) {
	c := newCodec()
	got, err := c.JoinParentLobby(game.Strs("1", "", "448"))
	if err != nil {
		t.Fatal(err)
	}
	equal(t, got, game.Strs("1", ""))
	if opts := rod.LobbyOptions(rod.Info); !opts.SelfMemberEvent || !opts.ProductRoomCatalog || !opts.NoRoomJoinMemberResend {
		t.Fatal("flags")
	}
	if err := c.RoomCatalog(game.Strs("RODPS2US")); err != nil {
		t.Fatal(err)
	}
	for _, fields := range [][]gs.Value{game.Strs("XIIIPS2US"), game.Strs("GHOSTRECON2PS2"), nil,
		game.Strs("RODPS2US", "extra"), {gs.B([]byte("RODPS2US"))}} {
		if err := c.RoomCatalog(fields); err == nil {
			t.Fatalf("catalog accepted %s", servicetest.Show(fields))
		}
	}
	for _, fields := range [][]gs.Value{game.Strs("2", "", "0"), game.Strs("1", "secret", "0"), game.Strs("1", "", "-1"), game.Strs("1", "")} {
		if _, err := c.JoinParentLobby(fields); err == nil {
			t.Fatalf("join accepted %s", servicetest.Show(fields))
		}
	}
	if children, resend, _ := c.GroupRefresh(game.Strs("1", "64")); children || resend {
		t.Fatal("refresh 64")
	}
	if children, resend, _ := c.GroupRefresh(game.Strs("1", "448")); !children || resend {
		t.Fatal("refresh 448")
	}
	if children, _, _ := c.GroupRefresh(game.Strs("1")); !children {
		t.Fatal("refresh default mask 0x1c0")
	}
	for _, fields := range [][]gs.Value{nil, game.Strs("2"), game.Strs("1", "448", "extra"), game.Strs("1", "x")} {
		if _, _, err := c.GroupRefresh(fields); err == nil {
			t.Fatalf("refresh accepted %s", servicetest.Show(fields))
		}
	}
}

func TestNativeRegistrationAndEndpointsPreserveTheSessionBlob(t *testing.T) {
	c := newCodec()
	original := defaultSessionInfo()
	h, room := register(t, "fixture", original)
	if room.ID >= 0 {
		t.Fatalf("room ID %d", room.ID)
	}
	if string(room.Info) != string(original) || room.Password != "fixture" || room.GamePort != "7777" || room.Flags != "1" {
		t.Fatalf("room %+v", room.RoomSpec)
	}
	if spec, err := c.Registration(createFields("", nil), "192.0.2.2"); err != nil || spec.Flags != "0" {
		t.Fatalf("flags %q %v", spec.Flags, err)
	}
	if got := c.HostEndpoint(room, room.PeerIP); got != "peer:7777" {
		t.Fatal(got)
	}
	if port, _ := rod.SessionPort(sessionInfo(0, 4, 1)); port != rod.GamePort {
		t.Fatal(port)
	}
	group := groupFields(t, h, room)
	equal(t, group[9:13], []gs.Value{gs.S("RODPS2US"), gs.B(original), gs.S("0"), gs.S("4")})
	if len(group) != 20 {
		t.Fatal(len(group))
	}
	rid := room.IDString()
	created, _ := c.LobbyCreateResult(room)
	equal(t, created, game.Strs(rid, "", "1"))
	joined, _ := c.RoomJoinResult(room)
	equal(t, joined, game.Strs(rid, ""))
	equal(t, c.RoomJoinFailure(room, "password"), game.Strs("11", rid, ""))
	equal(t, c.RoomJoinFailure(room, "full"), game.Strs("7", rid, ""))
	cases := []struct {
		index   int
		invalid gs.Value
	}{{0, gs.S("2")}, {1, gs.S("")}, {2, gs.S("BIAPS2")}, {3, gs.S("6")}, {4, gs.S("0")},
		{4, gs.S("65")}, {5, gs.S("1")}, {6, gs.B(make([]byte, 35))}, {6, gs.B(make([]byte, 37))},
		{7, gs.S(strings.Repeat("x", 33))}, {8, gs.S("other")}, {9, gs.S("BIAPS21.0")}, {10, gs.B(make([]byte, 16385))}}
	for _, tc := range cases {
		values := createFields("", nil)
		values[tc.index] = tc.invalid
		if _, err := c.Registration(values, "192.0.2.2"); err == nil {
			t.Fatalf("registration accepted index %d", tc.index)
		}
	}
}

func TestMemberNotificationsDoNotUseBiaOrR6RecordSizes(t *testing.T) {
	c := newCodec()
	member := &lobby.LobbyMember{Name: "Fixture", Product: "RODPS2US", Address: "192.0.2.2", Info: defaultPlayerInfo(), Group: "-1000"}
	event, err := c.LobbyMemberEvent(member)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, event, []gs.Value{gs.S("50"), gs.L(gs.S("Fixture"), gs.S("0"), gs.S("-1000"), gs.S("192.0.2.2"),
		gs.S("192.0.2.2"), gs.B(defaultPlayerInfo()), gs.S("0"))})
	left, _ := c.LobbyMemberLeft(member)
	equal(t, left, []gs.Value{gs.S("51"), gs.L(gs.S("Fixture"), gs.S("-1000"))})
	update, _ := c.LobbyPlayerUpdate(member)
	equal(t, update, []gs.Value{gs.S("66"), gs.L(gs.S("Fixture"), gs.B(defaultPlayerInfo()))})
	// The relay codec reads the same event 50 layout.
	name, info, ok := rod.RelayCodec{}.MemberEvent(event)
	if !ok || name != "Fixture" || string(info) != string(defaultPlayerInfo()) {
		t.Fatalf("relay view %q %v %v", name, info, ok)
	}
	member.Info = make([]byte, 24)
	if _, err := c.LobbyMemberEvent(member); err == nil {
		t.Fatal("24-byte record accepted")
	}
	// The initial self event has no player data yet.
	member.Info = nil
	if _, err := c.LobbyMemberEvent(member); err != nil {
		t.Fatal(err)
	}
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
	if _, err := c.RoomUpdate(room, 31, []gs.Value{gs.S(rid), gs.S("64"), gs.B(info)}); err != nil {
		t.Fatal(err)
	}
	if string(room.Info) != string(info) || room.GamePort != "8888" {
		t.Fatal("info update")
	}
	event, err := c.RoomUpdateEvent(room, 31)
	if err != nil {
		t.Fatal(err)
	}
	// The codec's record matches the lobby's own group layout.
	equal(t, event, []gs.Value{gs.S("53"), gs.L(gs.S(rid), gs.S("64"), gs.L(groupFields(t, h, room)...))})
	room.OwnerName, room.PublicAddress, room.LocalIP = "Host", "203.0.113.9", "198.51.100.8"
	event, _ = c.RoomUpdateEvent(room, 33)
	equal(t, event, []gs.Value{gs.S("53"), gs.L(gs.S(rid), gs.S("64"), gs.L(groupFields(t, h, room)...))})
	if event, err := c.RoomUpdateEvent(room, 15); event != nil || err != nil {
		t.Fatalf("event for 15: %v %v", event, err)
	}
	// Full mask: flag values then limits, name, session info and extra.
	mask := 0x206 | 0x8 | 0x10 | 0x20 | 0x40 | 0x400
	if _, err := c.RoomUpdate(room, 31, []gs.Value{gs.S(rid), gs.S(strconv.Itoa(mask)), gs.S(strconv.Itoa(0x4810)),
		gs.S("8"), gs.S("0"), gs.S("Renamed"), gs.B(info), gs.B([]byte("extra"))}); err != nil {
		t.Fatal(err)
	}
	if room.Flags != strconv.Itoa(0x4810) || room.MaxPlayers != "8" || room.Name != "Renamed" || string(room.AdditionalInfo) != "extra" {
		t.Fatalf("full update %+v", room.RoomSpec)
	}
	_, protected := register(t, "fixture", nil)
	if _, err := c.RoomUpdate(protected, 31, game.Strs(protected.IDString(), "2", "0")); err != nil {
		t.Fatal(err)
	}
	if protected.Flags != "1" {
		t.Fatal("password prompt flag lost")
	}
	saved := snapshot(room)
	for _, values := range [][]gs.Value{
		{gs.S(rid), gs.S("64"), gs.B(make([]byte, 80))},
		{gs.S(rid), gs.S("72"), gs.S("4"), gs.B(make([]byte, 35))},
		game.Strs(rid, "32", ""), game.Strs(rid, "1"),
		{gs.S(rid), gs.S("64"), gs.B(info), gs.S("extra")},
		{gs.S(rid), gs.S("1040"), gs.S("1"), gs.B([]byte("extra"))},
		game.Strs(rid, "2"), game.Strs(rid, "8", "0"),
	} {
		if _, err := c.RoomUpdate(room, 31, values); err == nil {
			t.Fatalf("accepted %s", servicetest.Show(values))
		}
		if !reflect.DeepEqual(snapshot(room), saved) {
			t.Fatalf("rejected update %s changed the room", servicetest.Show(values))
		}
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
		if err != nil {
			t.Fatal(err)
		}
		equal(t, got, game.Strs(rid))
	}
	started, _ := rod.MatchCodec{}.MatchStartedEvent(room, 12)
	equal(t, started, []gs.Value{gs.S("62"), gs.L(gs.S(rid), gs.S("12"))})
	if _, err := (rod.MatchCodec{}).MatchResultsEvent("12", nil, gs.Value{}, nil); !errors.Is(err, game.ErrUnsupported) {
		t.Fatalf("results event: %v", err)
	}
	got, err := c.RoomUpdate(room, 33, []gs.Value{gs.S(rid), gs.B(nil), gs.S("8888"), gs.S("198.51.100.8")})
	if err != nil {
		t.Fatal(err)
	}
	equal(t, got, game.Strs(rid))
	if room.GamePort != "8888" || room.LocalIP != "198.51.100.8" {
		t.Fatalf("endpoint %s %s", room.GamePort, room.LocalIP)
	}
	if _, err := c.RoomUpdate(room, 33, []gs.Value{gs.S(rid), gs.B(nil), gs.S("0"), gs.S("192.0.2.100")}); err != nil {
		t.Fatal(err)
	}
	if room.GamePort != "8888" || room.LocalIP != "198.51.100.8" {
		t.Fatalf("endpoint changed to %s %s", room.GamePort, room.LocalIP)
	}
	for _, tc := range []struct {
		subtype int
		values  []gs.Value
	}{{17, game.Strs(rid, "0")}, {17, game.Strs(rid, "0", "256")},
		{33, []gs.Value{gs.S(rid), gs.B(nil), gs.S("70000"), gs.S("")}}, {15, game.Strs("-999")}} {
		if _, err := c.RoomUpdate(room, tc.subtype, tc.values); err == nil {
			t.Fatalf("accepted %d %s", tc.subtype, servicetest.Show(tc.values))
		}
	}
	for _, subtype := range rod.RoomNoticeSubtypes {
		if err := c.RoomNotice(room, subtype, game.Strs(rid)); err != nil {
			t.Fatal(err)
		}
		reply := c.RoomNoticeReply(room, subtype)
		if subtype == 45 {
			equal(t, reply, []gs.Value{gs.S("38"), gs.L(gs.S("45"), gs.L(gs.S(rid)))})
		} else if reply != nil {
			t.Fatalf("reply for %d", subtype)
		}
	}
	if opts := rod.LobbyOptions(rod.Info); !opts.NoGameStarted || !opts.NoOwnerGameStarted {
		t.Fatal("game started flags")
	}
}

func TestAccountFailureCodes(t *testing.T) {
	failure := build(t, rod.Info).Router.AccountFailure
	equal(t, failure(0x66, "unknown-account"), []gs.Value{gs.B([]byte{0x66}), gs.L(gs.B([]byte{4, 0, 0, 0}))})
	equal(t, failure(0x66, "password"), []gs.Value{gs.B([]byte{0x66}), gs.L(gs.B([]byte{15, 0, 0, 0}))})
	equal(t, failure(1, "duplicate"), []gs.Value{gs.B([]byte{1}), gs.L(gs.B([]byte{1, 0, 0, 0}))})
	if failure(1, "password") != nil || failure(0x66, "duplicate") != nil {
		t.Fatal("unexpected failure body")
	}
}
