package rod_test

import (
	"encoding/binary"
	"errors"
	"net/netip"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/app"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/gr2"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/rod"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/xiii"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/lobby/lobbytest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/rooms"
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

func newProfile() *rod.Profile { return rod.New(rod.Info) }

func newRegistry() *rooms.Registry {
	return rooms.NewRegistry(func() time.Time { return time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC) })
}

func mustRegister(t *testing.T, reg *rooms.Registry, password string, info []byte) *game.Room {
	t.Helper()
	room, err := reg.Register("host", "192.0.2.2", createFields(password, info), newProfile())
	if err != nil {
		t.Fatal(err)
	}
	return room
}

func equal(t *testing.T, got, want []gs.Value) {
	t.Helper()
	if !gs.EqualValues(got, want) {
		t.Fatalf("got %s, want %s", lobbytest.Show(got), lobbytest.Show(want))
	}
}

// --- tests/test_rod_profile.py RodProfileTests ---

func TestIdentityAndNativeSectionlessBootstrap(t *testing.T) {
	p := newProfile()
	if i := p.Info(); i.Product != "RODPS2US" || i.SDKVersion != "RODPS21.0" || i.GameVersion != "1.0" {
		t.Fatalf("identity %+v", i)
	}
	got := string(p.Bootstrap("192.0.2.1", 30040, 30041, "192.0.2.1", 30042, 0))
	want := "routerip0=192.0.2.1\r\nrouterport0=30040\r\nrouterlauncherport0=30041\r\n" +
		"natserverip0=192.0.2.1\r\nnatserverport0=30042\r\n"
	if got != want {
		t.Fatalf("bootstrap %q", got)
	}
}

func TestProfileFlagsMatchPython(t *testing.T) {
	i := rod.Info
	want := game.Info{
		Slug: "rod", Product: "RODPS2US", DisplayName: "187 Ride or Die", GameVersion: "1.0",
		SDKVersion: "RODPS21.0", DefaultPorts: [3]int{30040, 30041, 30042},
		SupportsRooms: true, SupportsDiscovery: true, LobbyCreate: true, NoOwnerGameStarted: true,
		LobbyMembers: true, SelfMemberEvent: true, SelfRoomMemberEvent: true, NoRoomJoinMemberResend: true,
		NoRefreshMemberResend: true, CreatorRoomListing: true, NATAddressBigEndian: true,
		NegativeRoomIDs: true, ProductRoomCatalog: true, NoGameStarted: true, News: i.News,
		RoomNoticeSubtypes: []int{34, 35, 44, 45, 70},
	}
	if !reflect.DeepEqual(i, want) {
		t.Fatalf("info\n got %+v\nwant %+v", i, want)
	}
	if i.HasProxyServices() || i.FriendJoining || i.ProfileCountryUpdate || i.BootstrapSection != "" || i.ChatPort != 0 {
		t.Fatal("unexpected capability")
	}
	if !strings.Contains(i.News[0], "187 Ride or Die") || i.News[1] == "" {
		t.Fatalf("news %q", i.News)
	}
}

func TestNewsAcceptsNativeLanguagesAndConfiguredText(t *testing.T) {
	env := map[string]string{"TUBISOFT_ADVERTISE_IP": "192.0.2.1", "TUBISOFT_DATABASE_URL": "postgres://fixture",
		"TUBISOFT_GAMES": "rod", "TUBISOFT_ROD_NEWS_1": "First item", "TUBISOFT_ROD_NEWS_2": "Second item"}
	cfg, err := app.LoadConfig(lookup(env), []game.Definition{xiii.Definition(), rod.Definition()})
	if err != nil {
		t.Fatal(err)
	}
	def := cfg.Games[0].Definition
	configured, err := def.New(game.Options{Info: def.Info})
	if err != nil {
		t.Fatal(err)
	}
	for _, language := range []string{"en", "fr", "es", "de", "it"} {
		got, err := configured.LoginNotices([]gs.Value{gs.S(language)})
		if err != nil {
			t.Fatal(err)
		}
		equal(t, got, game.Strs("First item", "Second item"))
	}
	for _, fields := range [][]gs.Value{nil, game.Strs("en", "extra"), {gs.B([]byte("en"))}, {gs.L(gs.S("en"))}, game.Strs("unknown")} {
		if _, err := newProfile().LoginNotices(fields); err == nil {
			t.Fatalf("accepted %s", lobbytest.Show(fields))
		}
	}
}

func lookup(env map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		v, ok := env[name]
		return v, ok
	}
}

func TestDiscoveryRejectsOtherTitlesAndHasTheNativeFolderShape(t *testing.T) {
	p := newProfile()
	if err := p.DiscoveryLogin(game.Strs("RODPS2US")); err != nil {
		t.Fatal(err)
	}
	for _, fields := range [][]gs.Value{nil, game.Strs("XIIIPS2US"), game.Strs("GHOSTRECON2PS2"), game.Strs("RAVENSHIELDPS2"),
		game.Strs("BIAPS2"), game.Strs("RODPS2US", "extra"), {gs.B([]byte("RODPS2US"))}} {
		if err := p.DiscoveryLogin(fields); err == nil {
			t.Fatalf("accepted %s", lobbytest.Show(fields))
		}
	}
	parent, err := p.ParentLobby(0)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, parent, []gs.Value{gs.S("0"), gs.S("187 Ride or Die"), gs.S("1"), gs.S("1"), gs.S("0"), gs.S("0"), gs.S("1"),
		gs.S(""), gs.S(""), gs.S("RODPS2US"), gs.B(nil), gs.S("0"), gs.S("100"), gs.S("0")})
}

func TestLobbyRoomsKeepOtherTitleContractsSeparate(t *testing.T) {
	p := newProfile()
	if i := p.Info(); !i.SupportsRooms || !i.LobbyCreate || !i.LobbyMembers || len(i.ProxyServices) != 0 {
		t.Fatal("187 room flags")
	}
	reg := newRegistry()
	xiiiRegistration := []gs.Value{gs.S("12"), gs.S("1"), gs.L(
		gs.S("launcher"), gs.S("1"), gs.S("Example"), gs.S("RODPS2US"), gs.S("6"), gs.S("16"), gs.S("0"),
		gs.B([]byte("info")), gs.B([]byte{0}), gs.S(""), gs.S("1.0"), gs.S("RODPS21.0"), gs.S("8208"),
		gs.S("192.0.2.2"), gs.S("7777"), gs.B(nil))}
	if _, err := reg.Register("Fixture", "192.0.2.2", xiiiRegistration, p); err == nil {
		t.Fatal("XIII registration accepted")
	}
	if _, err := p.LauncherGroups(); !errors.Is(err, game.ErrUnsupported) {
		t.Fatalf("launcher groups: %v", err)
	}
	if _, err := p.ParentPlayerInfo([]gs.Value{gs.B(make([]byte, 24))}); err == nil {
		t.Fatal("24-byte player data accepted")
	}
	children, err := reg.Children(rod.Info.Product, "")
	if err != nil || len(children) != 0 {
		t.Fatalf("children %v %v", children, err)
	}
}

func TestOptInPortsDoNotChangeExistingDefaults(t *testing.T) {
	defs := []game.Definition{xiii.Definition(), gr2.Definition(), rod.Definition()}
	base := map[string]string{"TUBISOFT_ADVERTISE_IP": "192.0.2.1", "TUBISOFT_DATABASE_URL": "postgres://fixture"}
	cfg, err := app.LoadConfig(lookup(base), defs)
	if err != nil || len(cfg.Games) != 1 || cfg.Games[0].Definition.Info.Slug != "xiii" {
		t.Fatalf("defaults %+v %v", cfg.Games, err)
	}
	all := map[string]string{"TUBISOFT_GAMES": "xiii,gr2,rod"}
	for k, v := range base {
		all[k] = v
	}
	if cfg, err = app.LoadConfig(lookup(all), defs); err != nil {
		t.Fatal(err)
	}
	last := cfg.Games[len(cfg.Games)-1]
	if last.Definition.Info.Slug != "rod" || last.RouterPort != 30040 || last.LauncherPort != 30041 || last.NATPort != 30042 {
		t.Fatalf("rod binding %+v", last)
	}
	all["TUBISOFT_GAMES"], all["TUBISOFT_ROD_ROUTER_PORT"] = "xiii,rod", "30000"
	if _, err := app.LoadConfig(lookup(all), defs); err == nil {
		t.Fatal("overlapping port accepted")
	}
}

// --- tests/test_rod_rooms.py RodRoomTests ---

func TestPlayerRecordDecodes187OffsetsAndByteOrder(t *testing.T) {
	p := newProfile()
	info := defaultPlayerInfo()
	parsed, err := rod.DecodePlayerInfo(info)
	if err != nil || !parsed.NAT || parsed.Address.String() != "198.51.100.7" || parsed.Port != 7777 {
		t.Fatalf("decoded %+v %v", parsed, err)
	}
	for _, f := range []func([]gs.Value) ([]byte, error){p.ParentPlayerInfo, p.RoomPlayerInfo} {
		if got, err := f([]gs.Value{gs.B(info)}); err != nil || string(got) != string(info) {
			t.Fatalf("player info %v %v", got, err)
		}
	}
	if port, err := p.PlayerPort(info); err != nil || port != 7777 {
		t.Fatalf("port %d %v", port, err)
	}
	if got := p.PlayerEndpoint(info, "198.51.100.7"); got != "peer:7777" {
		t.Fatal(got)
	}
	if got := p.PlayerEndpoint(info, "192.0.2.9"); got != "other:7777" {
		t.Fatal(got)
	}
	if parsed, _ := rod.DecodePlayerInfo(playerInfo("198.51.100.7", 7777, false)); parsed.NAT {
		t.Fatal("NAT flag")
	}
	for _, invalid := range []gs.Value{gs.B(nil), gs.B(make([]byte, 11)), gs.B(make([]byte, 13)), gs.B(make([]byte, 24)), gs.S("text")} {
		if _, err := p.RoomPlayerInfo([]gs.Value{invalid}); err == nil {
			t.Fatalf("accepted %s", lobbytest.Show([]gs.Value{invalid}))
		}
	}
}

func TestParentMembershipAndCatalogAreTitleScoped(t *testing.T) {
	p := newProfile()
	got, err := p.JoinParentLobby(game.Strs("1", "", "448"))
	if err != nil {
		t.Fatal(err)
	}
	equal(t, got, game.Strs("1", ""))
	if !p.Info().SelfMemberEvent || !p.Info().ProductRoomCatalog {
		t.Fatal("flags")
	}
	if err := p.RoomCatalog(game.Strs("RODPS2US")); err != nil {
		t.Fatal(err)
	}
	for _, other := range []game.Info{xiii.Info, gr2.Info} {
		if other.ProductRoomCatalog {
			t.Fatal(other.Slug)
		}
	}
	for _, fields := range [][]gs.Value{game.Strs("XIIIPS2US"), game.Strs("GHOSTRECON2PS2"), nil,
		game.Strs("RODPS2US", "extra"), {gs.B([]byte("RODPS2US"))}} {
		if err := p.RoomCatalog(fields); err == nil {
			t.Fatalf("catalog accepted %s", lobbytest.Show(fields))
		}
	}
	for _, fields := range [][]gs.Value{game.Strs("2", "", "0"), game.Strs("1", "secret", "0"), game.Strs("1", "", "-1"), game.Strs("1", "")} {
		if _, err := p.JoinParentLobby(fields); err == nil {
			t.Fatalf("join accepted %s", lobbytest.Show(fields))
		}
	}
	if children, resend, _ := p.GroupRefresh(game.Strs("1", "64")); children || resend {
		t.Fatal("refresh 64")
	}
	if children, resend, _ := p.GroupRefresh(game.Strs("1", "448")); !children || resend {
		t.Fatal("refresh 448")
	}
	if children, _, _ := p.GroupRefresh(game.Strs("1")); !children {
		t.Fatal("refresh default mask 0x1c0")
	}
	if !p.Info().NoRoomJoinMemberResend {
		t.Fatal("room join resends members")
	}
}

func TestNativeRegistrationAndEndpointsPreserveTheSessionBlob(t *testing.T) {
	p := newProfile()
	reg := newRegistry()
	original := defaultSessionInfo()
	room := mustRegister(t, reg, "fixture", original)
	if room.ID >= 0 {
		t.Fatalf("room ID %d", room.ID)
	}
	if string(room.Info) != string(original) || room.Password != "fixture" || room.GamePort != "7777" || room.Flags != "1" {
		t.Fatalf("room %+v", room.RoomSpec)
	}
	if spec, err := p.Registration(createFields("", nil), "192.0.2.2"); err != nil || spec.Flags != "0" {
		t.Fatalf("flags %q %v", spec.Flags, err)
	}
	if got := p.HostEndpoint(room, room.PeerIP); got != "peer:7777" {
		t.Fatal(got)
	}
	if port, _ := rod.SessionPort(sessionInfo(0, 4, 1)); port != rod.GamePort {
		t.Fatal(port)
	}
	group, err := room.GroupFields()
	if err != nil {
		t.Fatal(err)
	}
	equal(t, group[9:13], []gs.Value{gs.S("RODPS2US"), gs.B(original), gs.S("0"), gs.S("4")})
	if len(group) != 20 {
		t.Fatal(len(group))
	}
	rid := room.IDString()
	created, _ := p.LobbyCreateResult(room)
	equal(t, created, game.Strs(rid, "", "1"))
	joined, _ := p.RoomJoinResult(room)
	equal(t, joined, game.Strs(rid, ""))
	equal(t, p.RoomJoinFailure(room, "password"), game.Strs("11", rid, ""))
	equal(t, p.RoomJoinFailure(room, "full"), game.Strs("7", rid, ""))
	cases := []struct {
		index   int
		invalid gs.Value
	}{{0, gs.S("2")}, {1, gs.S("")}, {2, gs.S("BIAPS2")}, {3, gs.S("6")}, {4, gs.S("0")},
		{4, gs.S("65")}, {5, gs.S("1")}, {6, gs.B(make([]byte, 35))}, {6, gs.B(make([]byte, 37))},
		{7, gs.S(strings.Repeat("x", 33))}, {8, gs.S("other")}, {9, gs.S("BIAPS21.0")}, {10, gs.B(make([]byte, 16385))}}
	for _, c := range cases {
		values := createFields("", nil)
		values[c.index] = c.invalid
		if _, err := p.Registration(values, "192.0.2.2"); err == nil {
			t.Fatalf("registration accepted index %d", c.index)
		}
	}
}

func TestMemberNotificationsDoNotUseBiaOrR6RecordSizes(t *testing.T) {
	p := newProfile()
	member := &game.LobbyMember{Name: "Fixture", Product: "RODPS2US", Address: "192.0.2.2", Info: defaultPlayerInfo(), Group: "-1000"}
	event, err := p.LobbyMemberEvent(member)
	if err != nil {
		t.Fatal(err)
	}
	equal(t, event, []gs.Value{gs.S("50"), gs.L(gs.S("Fixture"), gs.S("0"), gs.S("-1000"), gs.S("192.0.2.2"),
		gs.S("192.0.2.2"), gs.B(defaultPlayerInfo()), gs.S("0"))})
	left, _ := p.LobbyMemberLeft(member)
	equal(t, left, []gs.Value{gs.S("51"), gs.L(gs.S("Fixture"), gs.S("-1000"))})
	update, _ := p.LobbyPlayerUpdate(member)
	equal(t, update, []gs.Value{gs.S("66"), gs.L(gs.S("Fixture"), gs.B(defaultPlayerInfo()))})
	member.Info = make([]byte, 24)
	if _, err := p.LobbyMemberEvent(member); err == nil {
		t.Fatal("24-byte record accepted")
	}
}

func snapshot(room *game.Room) game.Room {
	copied := *room
	copied.Info = append([]byte(nil), room.Info...)
	copied.AdditionalInfo = append([]byte(nil), room.AdditionalInfo...)
	return copied
}

func TestMaskedUpdatesValidateBeforeMutatingAndPushNewSettings(t *testing.T) {
	p := newProfile()
	room := mustRegister(t, newRegistry(), "", nil)
	rid := room.IDString()
	info := sessionInfo(8888, 4, 7)
	if _, err := p.RoomUpdate(room, 31, []gs.Value{gs.S(rid), gs.S("64"), gs.B(info)}); err != nil {
		t.Fatal(err)
	}
	if string(room.Info) != string(info) || room.GamePort != "8888" {
		t.Fatal("info update")
	}
	event, err := p.RoomUpdateEvent(room, 31)
	if err != nil {
		t.Fatal(err)
	}
	group, _ := room.GroupFields()
	equal(t, event, []gs.Value{gs.S("53"), gs.L(gs.S(rid), gs.S("64"), gs.L(group...))})
	// Full mask: flag values then limits, name, session info and extra.
	mask := 0x206 | 0x8 | 0x10 | 0x20 | 0x40 | 0x400
	if _, err := p.RoomUpdate(room, 31, []gs.Value{gs.S(rid), gs.S(strconv.Itoa(mask)), gs.S(strconv.Itoa(0x4810)),
		gs.S("8"), gs.S("0"), gs.S("Renamed"), gs.B(info), gs.B([]byte("extra"))}); err != nil {
		t.Fatal(err)
	}
	if room.Flags != strconv.Itoa(0x4810) || room.MaxPlayers != "8" || room.Name != "Renamed" || string(room.AdditionalInfo) != "extra" {
		t.Fatalf("full update %+v", room.RoomSpec)
	}
	protected := mustRegister(t, newRegistry(), "fixture", nil)
	if _, err := p.RoomUpdate(protected, 31, game.Strs(protected.IDString(), "2", "0")); err != nil {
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
		if _, err := p.RoomUpdate(room, 31, values); err == nil {
			t.Fatalf("accepted %s", lobbytest.Show(values))
		}
		if !reflect.DeepEqual(snapshot(room), saved) {
			t.Fatalf("rejected update %s changed the room", lobbytest.Show(values))
		}
	}
}

func TestOwnerUpdateAndMatchReplyShapes(t *testing.T) {
	p := newProfile()
	room := mustRegister(t, newRegistry(), "", nil)
	rid := room.IDString()
	for _, c := range []struct {
		subtype int
		values  []gs.Value
	}{{15, game.Strs(rid)}, {17, game.Strs(rid, "0", "0")}} {
		got, err := p.RoomUpdate(room, c.subtype, c.values)
		if err != nil {
			t.Fatal(err)
		}
		equal(t, got, game.Strs(rid))
	}
	started, _ := p.MatchStartedEvent(room, 12)
	equal(t, started, []gs.Value{gs.S("62"), gs.L(gs.S(rid), gs.S("12"))})
	got, err := p.RoomUpdate(room, 33, []gs.Value{gs.S(rid), gs.B(nil), gs.S("8888"), gs.S("198.51.100.8")})
	if err != nil {
		t.Fatal(err)
	}
	equal(t, got, game.Strs(rid))
	if room.GamePort != "8888" || room.LocalIP != "198.51.100.8" {
		t.Fatalf("endpoint %s %s", room.GamePort, room.LocalIP)
	}
	if _, err := p.RoomUpdate(room, 33, []gs.Value{gs.S(rid), gs.B(nil), gs.S("0"), gs.S("192.0.2.100")}); err != nil {
		t.Fatal(err)
	}
	if room.GamePort != "8888" || room.LocalIP != "198.51.100.8" {
		t.Fatalf("endpoint changed to %s %s", room.GamePort, room.LocalIP)
	}
	for _, c := range []struct {
		subtype int
		values  []gs.Value
	}{{17, game.Strs(rid, "0")}, {17, game.Strs(rid, "0", "256")},
		{33, []gs.Value{gs.S(rid), gs.B(nil), gs.S("70000"), gs.S("")}}, {15, game.Strs("-999")}} {
		if _, err := p.RoomUpdate(room, c.subtype, c.values); err == nil {
			t.Fatalf("accepted %d %s", c.subtype, lobbytest.Show(c.values))
		}
	}
	for _, subtype := range p.Info().RoomNoticeSubtypes {
		if err := p.RoomNotice(room, subtype, game.Strs(rid)); err != nil {
			t.Fatal(err)
		}
		reply := p.RoomNoticeReply(room, subtype)
		if subtype == 45 {
			equal(t, reply, []gs.Value{gs.S("38"), gs.L(gs.S("45"), gs.L(gs.S(rid)))})
		} else if reply != nil {
			t.Fatalf("reply for %d", subtype)
		}
	}
	if !p.Info().NoGameStarted || !p.Info().NoOwnerGameStarted {
		t.Fatal("game started flags")
	}
}

func TestAccountFailureCodes(t *testing.T) {
	p := newProfile()
	equal(t, p.AccountFailure(0x66, "unknown-account"), []gs.Value{gs.B([]byte{0x66}), gs.L(gs.B([]byte{4, 0, 0, 0}))})
	equal(t, p.AccountFailure(0x66, "password"), []gs.Value{gs.B([]byte{0x66}), gs.L(gs.B([]byte{15, 0, 0, 0}))})
	equal(t, p.AccountFailure(1, "duplicate"), []gs.Value{gs.B([]byte{1}), gs.L(gs.B([]byte{1, 0, 0, 0}))})
	if p.AccountFailure(1, "password") != nil || xiii.New(xiii.Info).AccountFailure(0x66, "unknown-account") != nil ||
		gr2.New(gr2.Info).AccountFailure(0x66, "unknown-account") != nil {
		t.Fatal("unexpected failure body")
	}
}
