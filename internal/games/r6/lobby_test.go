package r6_test

// Ports R6SignInTests and R6ParentMemberTests of tests/test_r6_profile.py,
// which drive the Python router over real sockets, onto the in-process
// router harness with a memory store.

import (
	"context"
	"encoding/binary"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/r6"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/xiii"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/lobby/lobbytest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/proxy"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

// clientIP is every test client's address, as 127.0.0.1 was in Python.
const clientIP = "198.51.100.10"

const password = "fixture-only"

func harness(t *testing.T) (*lobbytest.Harness, *r6.Profile) {
	t.Helper()
	store := storage.NewMemory()
	p, err := r6.New(game.Options{Info: r6.Info, Store: store})
	if err != nil {
		t.Fatal(err)
	}
	h := lobbytest.New(t, p, store, func(cfg *lobby.Config) {
		cfg.Handoffs = proxy.NewHandoffs()
		cfg.NewDirectory = func() lobby.ProxyDirectory {
			return proxy.NewDirectory(p, lobbytest.WaitHost, lobbytest.WaitPort)
		}
		cfg.QueryReply = func(ctx context.Context, fields []gs.Value, username string) ([]gs.Value, error) {
			return proxy.QueryReply(ctx, p, fields, username, nil)
		}
	})
	return h, p
}

func b(data ...byte) gs.Value { return gs.B(data) }

func zero4() gs.Value { return gs.B(make([]byte, 4)) }

func le32(n int) gs.Value {
	raw := make([]byte, 4)
	binary.LittleEndian.PutUint32(raw, uint32(n))
	return gs.B(raw)
}

func strs(texts ...string) gs.Value { return gs.L(game.Strs(texts...)...) }

// recv returns the next frame's fields.
func recv(c *lobbytest.Client) []gs.Value {
	c.T.Helper()
	_, fields := c.Receive()
	return fields
}

// expect checks the next frame's fields, whatever its type.
func expect(c *lobbytest.Client, want ...gs.Value) {
	c.T.Helper()
	if got := recv(c); !gs.EqualValues(got, want) {
		c.T.Fatalf("got %s, want %s", lobbytest.Show(got), lobbytest.Show(want))
	}
}

// expectPrefix checks fields[0] and the first n items of fields[1].
func expectPrefix(c *lobbytest.Client, want ...string) []gs.Value {
	c.T.Helper()
	got := recv(c)
	ok := len(got) == 2 && got[0].Is(want[0]) && got[1].IsList() && len(got[1].Items) >= len(want)-1 &&
		gs.EqualValues(got[1].Items[:len(want)-1], game.Strs(want[1:]...))
	if !ok {
		c.T.Fatalf("got %s, want prefix %q", lobbytest.Show(got), want)
	}
	return got
}

func send(c *lobbytest.Client, subtype string, values ...gs.Value) {
	c.Send(0xd1, gs.S(subtype), gs.L(values...))
}

func create(players string) []gs.Value {
	return []gs.Value{gs.S("1"), gs.S("Fixture room"), gs.S(r6.Info.Product), gs.S("5"), gs.S(players), gs.S("0"),
		gs.B([]byte("game-data")), gs.S(""), gs.S("1.0"), gs.S("RSPS21.0"), gs.B(nil)}
}

func joinRoom(room string) []gs.Value { return game.Strs(room, "", "0", "0", "1.0") }

func r6Query(appID int) gs.Value {
	return gs.L(gs.S("1"), gs.L(gs.S(strconv.Itoa(appID)), gs.S(r6.Info.Product), gs.S("0"), gs.S("1"),
		gs.L(gs.S("2"), strs("SharedFixture")), gs.L(strs("ALIAS", "LEVEL"), gs.L(), gs.L())))
}

func parent(t *testing.T, p *r6.Profile, players int) gs.Value {
	t.Helper()
	record, err := p.ParentLobby(players)
	if err != nil {
		t.Fatal(err)
	}
	return gs.L(record...)
}

func waitPort() gs.Value { return le32(lobbytest.WaitPort) }

// routerLogin signs in on the router (0x66 with 0x00410220's three strings
// plus a one-byte binary) and asks for the wait module.
func routerLogin(h *lobbytest.Harness, user string) *lobbytest.Client {
	h.T.Helper()
	c := h.Connect(clientIP, lobbytest.WaitPort)
	c.Handshake()
	c.SendEncrypted(0x66, gs.S(user), gs.S(password), gs.S(r6.Info.SDKVersion), b(1))
	c.Expect(0x26, b(0x66))
	c.SendEmpty(0x5d)
	c.Expect(0x26, b(0x5d), gs.L(gs.S(lobbytest.WaitHost), waitPort()))
	return c
}

func waitLogin(h *lobbytest.Harness, user string) *lobbytest.Client {
	h.T.Helper()
	c := h.Connect(clientIP, lobbytest.WaitPort)
	c.Handshake()
	c.Send(0x4d, gs.S(user))
	c.Expect(0x26, b(0x4d))
	return c
}

func lobbyAddress() gs.Value {
	return gs.L(gs.S("38"), gs.L(gs.S("3"), strs("1", lobbytest.WaitHost, strconv.Itoa(lobbytest.WaitPort))))
}

// lobbyLogin is 0x00428f30's five lobby-login fields (str, num, str, str, num).
func lobbyLogin(h *lobbytest.Harness, user string) *lobbytest.Client {
	h.T.Helper()
	c := h.Connect(clientIP, lobbytest.WaitPort)
	c.Handshake()
	c.Send(0xd2, game.Strs(user, "1", "192.0.2.5", "0.0.0.0", "0")...)
	expect(c, gs.S("210"), strs("1"))
	return c
}

func TestStaticSignInSequenceReachesTheLobbyServer(t *testing.T) {
	h, p := harness(t)
	h.CreateAccount("SharedFixture", password)
	routerLogin(h, "SharedFixture")
	wait := waitLogin(h, "SharedFixture")
	// State machine 0x00541c70: lobby discovery, friends, player info,
	// language notices, ladder, then the lobby address.
	send(wait, "21", gs.S(r6.Info.Product))
	expect(wait, gs.S("38"), strs("21"))
	expect(wait, gs.S("53"), gs.L(gs.S("1"), gs.S("256"), strs("0"), gs.L(parent(t, p, 0))))
	wait.Send(0x4e, zero4(), zero4())
	expect(wait, b(0x4e))
	wait.SendEmpty(0x54)
	expect(wait, b(0x54))
	wait.Send(0x13, gs.S("SharedFixture"))
	if got := recv(wait); len(got) == 0 || !got[0].Equal(b(0x13)) {
		t.Fatalf("player info %s", lobbytest.Show(got))
	}
	wait.Send(0xde, gs.S("ge"))
	wait.Expect(0x26, b(0xde), strs(r6.Info.News[0], r6.Info.News[1]))
	wait.Send(0xcc, gs.S("1"), strs("ladderquery", "0", "0"))
	expect(wait, gs.S("38"), gs.L(gs.S("1"), gs.L(gs.S("ladderquery"), gs.S("0"), gs.S("0"),
		gs.L(strs("1", lobbytest.WaitHost, strconv.Itoa(lobbytest.WaitPort))))))
	wait.Send(0xcc, gs.S("2"), strs("1"))
	expect(wait, gs.S("38"), gs.L(gs.S("2"), strs("1")))

	login := h.Connect(clientIP, lobbytest.WaitPort)
	login.Sender, login.Receiver = 8, 11
	login.Send(0x66, gs.S("SharedFixture"), gs.S(r6.Info.SDKVersion))
	login.Expect(0x26, b(0x66), gs.L())
	login.SendEmpty(0x5d)
	ticket := recv(login)[1].Items[0]
	ranking := h.Connect(clientIP, lobbytest.WaitPort)
	ranking.Sender, ranking.Receiver = 8, 11
	ranking.Send(0x4d, ticket)
	expect(ranking, b(0x4d), gs.L())
	wait.Send(0xcc, strs("3", "1"))
	ranking.Send(0xcc, gs.S("1281"), gs.S("7"), r6Query(41))
	header, fields := ranking.Receive()
	// The stored ladder answers with every column, the requested ones first;
	// an unplayed account has zeros.
	if header.MessageType != 0xcc || !gs.EqualValues(fields[:2], game.Strs("1281", "7")) || !fields[2].Items[0].Is("38") {
		t.Fatalf("ranking 0x%02x %s", header.MessageType, lobbytest.Show(fields))
	}
	table := fields[2].Items[1].Items[1].Items
	if !gs.EqualValues(table[:2], game.Strs("41", "1")) ||
		!gs.EqualValues(table[2].Items[:2], []gs.Value{strs("ALIAS", "ALIAS"), strs("LEVEL", "LEVEL")}) ||
		len(table[2].Items) != 15 {
		t.Fatalf("table %s", lobbytest.Show(table))
	}
	row := append(game.Strs("SharedFixture"), game.Strs(strings.Split(strings.Repeat("0", 14), "")...)...)
	if !table[3].Equal(gs.L(gs.L(row...))) {
		t.Fatalf("rows %s", lobbytest.Show(table[3].Items))
	}
	// A ticket issued for R6 cannot be redeemed on XIII.
	login.SendEmpty(0x5d)
	other := lobbytest.New(t, xiii.New(xiii.Info), h.Store, func(cfg *lobby.Config) { cfg.Handoffs = proxy.NewHandoffs() })
	wrong := other.Connect(clientIP, lobbytest.WaitPort)
	wrong.Sender, wrong.Receiver = 8, 11
	wrong.Send(0x4d, recv(login)[1].Items[0])
	wrong.ExpectClosed()

	send(wait, "3", gs.S("1"))
	expect(wait, lobbyAddress().Items...)
	lob := lobbyLogin(h, "SharedFixture")
	lob.SendEmpty(0x3a)
	lob.Expect(0x3a)
	// Selecting "Rainbow Six 3" joins the parent (0x004177e0), then publishes
	// the 24-byte player record (operation 42).
	send(lob, "23", game.Strs("1", "", "256")...)
	lob.Expect(0xd1, gs.S("38"), gs.L(gs.S("23"), strs("1", "")))
	// The parent record counts the players in the lobby (field 13), the
	// joining player included.
	expect(lob, gs.S("53"), gs.L(gs.S("1"), gs.S("256"), parent(t, p, 1), gs.L()))
	record := make([]byte, 24)
	for i := range record {
		record[i] = byte(i)
	}
	send(lob, "42", gs.B(record))
	lob.Expect(0xd1, gs.S("38"), strs("42"))
	send(lob, "9", gs.S("1"))
	expect(lob, gs.S("53"), gs.L(gs.S("1"), gs.S("256"), parent(t, p, 1), gs.L()))
	// Create Game (0x00417dd0) through the lobby server.
	send(lob, "12", create("8")...)
	header, fields = lob.Receive()
	if header.MessageType != 0xd1 || !fields[0].Is("38") || !fields[1].Items[0].Is("12") ||
		len(fields[1].Items[1].Items) != 3 || !fields[1].Items[1].Items[2].Is("1") {
		t.Fatalf("create 0x%02x %s", header.MessageType, lobbytest.Show(fields))
	}
	roomID := fields[1].Items[1].Items[0].Text
	send(lob, "9", game.Strs("1", "256")...)
	children := recv(lob)[1].Items[3].Items
	if len(children) != 1 || !children[0].Items[2].Is(roomID) || !children[0].Items[1].Is("Fixture room") {
		t.Fatalf("children %s", lobbytest.Show(children))
	}
	// The owner joins its room, publishes player data (no GAME_STARTED for the
	// owner) and updates its address.
	send(lob, "24", joinRoom(roomID)...)
	expect(lob, gs.S("38"), gs.L(gs.S("24"), strs(roomID, "")))
	expectPrefix(lob, "53", roomID, "64")
	send(lob, "42", gs.B(make([]byte, 24)))
	expect(lob, gs.S("38"), strs("42"))
	send(lob, "33", gs.S(roomID), gs.B(nil), gs.S("3658"), gs.S("192.0.2.5"))
	expect(lob, gs.S("38"), gs.L(gs.S("33"), strs(roomID)))
	send(lob, "15", gs.S(roomID))
	expect(lob, gs.S("38"), gs.L(gs.S("15"), strs(roomID)))
	// Room reports must not close the owner's lobby connection; only the
	// owner's end-of-round report (45) is completed.
	for _, subtype := range []string{"34", "70", "45"} {
		send(lob, subtype, gs.S(roomID))
	}
	expect(lob, gs.S("38"), gs.L(gs.S("45"), strs(roomID)))
	lob.SendEmpty(0x3a)
	lob.Expect(0x3a)
	send(lob, "9", game.Strs("1", "256")...)
	if children := recv(lob)[1].Items[3].Items; len(children) != 1 || !children[0].Items[2].Is(roomID) {
		t.Fatalf("children %s", lobbytest.Show(children))
	}
	// Leaving removes the owner's room.
	send(lob, "8", gs.S(roomID))
	expect(lob, gs.S("38"), gs.L(gs.S("8"), strs(roomID)))
	send(lob, "9", game.Strs("1", "256")...)
	if children := recv(lob)[1].Items[3].Items; len(children) != 0 {
		t.Fatalf("children %s", lobbytest.Show(children))
	}
	send(lob, "24", joinRoom(roomID)...)
	lob.ExpectClosed()
}

type member struct {
	lobby, wait *lobbytest.Client
	players     int
	children    []gs.Value
}

func lobbyMember(h *lobbytest.Harness, user string) member {
	h.T.Helper()
	h.CreateAccount(user, password)
	routerLogin(h, user)
	wait := waitLogin(h, user)
	send(wait, "3", gs.S("1"))
	expect(wait, lobbyAddress().Items...)
	lob := lobbyLogin(h, user)
	send(lob, "23", game.Strs("1", "", "256")...)
	expect(lob, gs.S("38"), gs.L(gs.S("23"), strs("1", "")))
	fields := recv(lob)
	if !fields[0].Is("53") {
		h.T.Fatalf("parent %s", lobbytest.Show(fields))
	}
	players, _ := strconv.Atoi(fields[1].Items[2].Items[13].Text)
	return member{lob, wait, players, fields[1].Items[3].Items}
}

func memberEvent(name, group string, info []byte) []gs.Value {
	return []gs.Value{gs.S("50"), gs.L(gs.S(name), gs.S("0"), gs.S(group), gs.S(clientIP), gs.S(clientIP), gs.B(info), gs.S("0"))}
}

func TestGuestsLearnTheRoomOwnerAndTheOwnerLearnsGuests(t *testing.T) {
	h, _ := harness(t)
	hostInfo, guestInfo := make([]byte, 24), make([]byte, 24)
	for i := range hostInfo {
		hostInfo[i], guestInfo[i] = byte(i), byte(24+i)
	}
	host := lobbyMember(h, "HostFixture")
	if len(host.children) != 0 {
		t.Fatalf("children %s", lobbytest.Show(host.children))
	}
	send(host.lobby, "42", gs.B(hostInfo))
	expect(host.lobby, gs.S("38"), strs("42"))
	send(host.lobby, "12", create("8")...)
	roomID := recv(host.lobby)[1].Items[1].Items[0].Text
	if !strings.HasPrefix(roomID, "-") {
		t.Fatalf("room ID %q", roomID)
	}
	send(host.lobby, "24", joinRoom(roomID)...)
	expect(host.lobby, gs.S("38"), gs.L(gs.S("24"), strs(roomID, "")))
	if got := recv(host.lobby); !got[1].Items[2].Items[7].Is("HostFixture") {
		t.Fatalf("room record %s", lobbytest.Show(got))
	}

	// The child record carries the owner's exact sign-in name, and the
	// joining guest receives the owner as a room member.
	if host.players != 1 {
		t.Fatalf("host saw %d players", host.players)
	}
	guest := lobbyMember(h, "GuestFixture")
	if guest.players != 2 || len(guest.children) != 1 || !guest.children[0].Items[2].Is(roomID) ||
		!guest.children[0].Items[7].Is("HostFixture") {
		t.Fatalf("guest saw %d players, children %s", guest.players, lobbytest.Show(guest.children))
	}
	expect(guest.lobby, memberEvent("HostFixture", roomID, hostInfo)...)
	// The guest's player data reaches the owner (PERMIT PING).
	send(guest.lobby, "42", gs.B(guestInfo))
	expect(guest.lobby, gs.S("38"), strs("42"))
	expect(host.lobby, memberEvent("GuestFixture", "1", guestInfo)...)
	// The lobby player list asks for other members' player info; an empty or
	// unknown name is a GS failure, not a disconnect.
	host.wait.Send(0x13, gs.S("guestfixture"))
	host.wait.Expect(0x26, b(0x13), strs("GuestFixture", "GuestFixture", "", "", "", "", ""))
	for _, name := range []string{"", "NobodyFixture"} {
		host.wait.Send(0x13, gs.S(name))
		host.wait.Expect(0x27, b(0x13), gs.L(zero4()))
	}
	// Player search: one 0x26 per match (not the searcher), then 0x27 with
	// code 0x30 to end the results.
	host.wait.Send(0x08, game.Strs("fixture", "", "", "", "", "0", "")...)
	host.wait.Expect(0x26, b(0x08), gs.L(gs.S("GuestFixture"), zero4(), gs.S("")))
	host.wait.Expect(0x27, b(0x08), gs.L(b(0x30, 0, 0, 0)))
	host.wait.Send(0x08, game.Strs("nobody", "", "", "", "", "0", "")...)
	host.wait.Expect(0x27, b(0x08), gs.L(b(0x30, 0, 0, 0)))
	// Friends: login lists none; adding replies with the name and pushes a
	// 0x4a record (online in the parent lobby).
	host.wait.Send(0x4e, zero4(), zero4())
	host.wait.Expect(0x26, b(0x4e))
	host.wait.Send(0x4b, gs.S("guestfixture"), gs.S("group"), zero4())
	host.wait.Expect(0x26, b(0x4b), gs.S("GuestFixture"))
	host.wait.Expect(0x4a, gs.S("GuestFixture"), zero4(), gs.S("group"), zero4(), zero4(), gs.S(""))
	for _, name := range []string{"NobodyFixture", "hostfixture"} {
		host.wait.Send(0x4b, gs.S(name), gs.S("group"), zero4())
		host.wait.Expect(0x27, b(0x4b), gs.L(zero4()))
	}
	// A second friends login on the same account lists the friend.
	host.wait.Send(0x4e, zero4(), zero4())
	host.wait.Expect(0x26, b(0x4e))
	if header, fields := host.wait.Receive(); header.MessageType != 0x4a || !fields[0].Is("GuestFixture") || !fields[2].Is("group") {
		t.Fatalf("friend 0x%02x %s", header.MessageType, lobbytest.Show(fields))
	}
	// Messages reach a recipient with a friends channel as 0x65.
	guest.wait.Send(0x4e, zero4(), zero4())
	guest.wait.Expect(0x26, b(0x4e))
	// Watchers get a fresh 0x4a when a friend's presence changes.
	if header, fields := host.wait.Receive(); header.MessageType != 0x4a || !gs.EqualValues(fields[:2], []gs.Value{gs.S("GuestFixture"), zero4()}) {
		t.Fatalf("presence 0x%02x %s", header.MessageType, lobbytest.Show(fields))
	}
	host.wait.Send(0x58, strs("guestfixture"), gs.S("fixture text"))
	host.wait.Expect(0x26, b(0x58), gs.S("guestfixture"))
	header, fields := guest.wait.Receive()
	if header.MessageType != 0x65 || !gs.EqualValues(fields[:2], game.Strs("HostFixture", "fixture text")) {
		t.Fatalf("message 0x%02x %s", header.MessageType, lobbytest.Show(fields))
	}
	// Time as parsed by 0x003fef10: YYY (year-1900) MM (month-1) DD hh mm ss.
	if !regexp.MustCompile(`^1[0-9]{2}(0[0-9]|1[01])[0-3][0-9][0-2][0-9][0-5][0-9][0-5][0-9]$`).MatchString(fields[2].Text) {
		t.Fatalf("message time %q", fields[2].Text)
	}
	host.wait.Send(0x58, strs("NobodyFixture"), gs.S("fixture text"))
	host.wait.Expect(0x27, b(0x58), gs.L(zero4(), gs.S("NobodyFixture")))
	// Ignore list: add (0x4f) replies [op, [name]]; a message from an ignored
	// player is dropped without telling the sender; the list (0x54) is
	// followed by one pushed 0x55 [name] per entry; remove (0x50) replies the
	// same way; failures are 0x27.
	host.wait.Send(0x4f, gs.S("guestfixture"))
	host.wait.Expect(0x26, b(0x4f), strs("GuestFixture"))
	guest.wait.Send(0x58, strs("hostfixture"), gs.S("ignored text"))
	guest.wait.Expect(0x26, b(0x58), gs.S("hostfixture"))
	host.wait.SendEmpty(0x54)
	host.wait.Expect(0x26, b(0x54))
	host.wait.Expect(0x55, gs.S("GuestFixture"))
	for _, name := range []string{"NobodyFixture", "hostfixture"} {
		host.wait.Send(0x4f, gs.S(name))
		host.wait.Expect(0x27, b(0x4f), gs.L(zero4(), strs(name)))
	}
	host.wait.Send(0x50, gs.S("guestfixture"))
	host.wait.Expect(0x26, b(0x50), strs("guestfixture"))
	host.wait.Send(0x50, gs.S("guestfixture"))
	host.wait.Expect(0x27, b(0x50), gs.L(zero4(), strs("guestfixture")))
	guest.wait.Send(0x58, strs("hostfixture"), gs.S("after unignore"))
	if header, _ := guest.wait.Receive(); header.MessageType != 0x26 {
		t.Fatalf("message reply 0x%02x", header.MessageType)
	}
	if header, fields := host.wait.Receive(); header.MessageType != 0x65 || !gs.EqualValues(fields[:2], game.Strs("GuestFixture", "after unignore")) {
		t.Fatalf("message 0x%02x %s", header.MessageType, lobbytest.Show(fields))
	}
	// Personal-info updates store only the country (field 5); it comes back as
	// field 4 of player info (0x13), own or other.
	host.wait.SendEncrypted(0x62, game.Strs("", "a", "b", "c", "d", "CA")...)
	host.wait.Expect(0x26, b(0x62))
	for _, c := range []struct {
		client *lobbytest.Client
		name   string
	}{{host.wait, "HostFixture"}, {guest.wait, "hostfixture"}} {
		c.client.Send(0x13, gs.S(c.name))
		c.client.Expect(0x26, b(0x13), strs("HostFixture", "HostFixture", "", "", "CA", "", ""))
	}
	// Joining files the guest under the room (counted by the others) and
	// gives the guest the room's members.
	send(guest.lobby, "24", joinRoom(roomID)...)
	expect(guest.lobby, gs.S("38"), gs.L(gs.S("24"), strs(roomID, "")))
	if got := expectPrefix(guest.lobby, "53", roomID, "64"); !got[1].Items[2].Items[12].Is("8") {
		t.Fatalf("room record %s", lobbytest.Show(got))
	}
	expect(guest.lobby, memberEvent("HostFixture", roomID, hostInfo)...)
	expect(host.lobby, memberEvent("GuestFixture", roomID, guestInfo)...)
	host.wait.Expect(0x4a, gs.S("GuestFixture"), le32(9), gs.S("group"), zero4(), zero4(), gs.S(r6.Info.Product))
	host.wait.Send(0x4c, gs.S("guestfixture"))
	host.wait.Expect(0x26, b(0x4c), gs.S("guestfixture"))
	host.wait.Send(0x4c, gs.S("guestfixture"))
	host.wait.Expect(0x27, b(0x4c), gs.L(zero4()))
	// In-room player data (0x00404300 -> 0x004013a0) is accepted; R6 has no
	// GAME_STARTED.
	send(guest.lobby, "42", gs.B(guestInfo))
	expect(guest.lobby, gs.S("38"), strs("42"))
	guest.lobby.SendEmpty(0x3a)
	guest.lobby.Expect(0x3a)
	// The owner's operation 17 starts a match: every member gets operation 62
	// with a match ID, which enables results (30).
	send(host.lobby, "17", gs.S(roomID), gs.S("2"))
	expect(host.lobby, gs.S("38"), gs.L(gs.S("17"), strs(roomID)))
	matchIDs := map[string]bool{}
	for _, m := range []member{host, guest} {
		got := recv(m.lobby)
		if !got[0].Is("62") || !got[1].Items[0].Is(roomID) || !game.IsDecimal(got[1].Items[1].Text) {
			t.Fatalf("match start %s", lobbytest.Show(got))
		}
		matchIDs[got[1].Items[1].Text] = true
	}
	if len(matchIDs) != 1 {
		t.Fatalf("match IDs %v", matchIDs)
	}
	var matchID string
	for id := range matchIDs {
		matchID = id
	}
	// Results name the match: [match ID, 0, entries], each entry [name,
	// highest field ID, count, mask, values by field ID]. Every room member
	// gets the match statistics as operation 71, in ladder-column order.
	values := append(append(game.Strs("6", "1"), game.Strs(strings.Split(strings.Repeat("0", 15), "")...)...), game.Strs("2", "0", "272")...)
	entry := gs.L(gs.S("HostFixture"), gs.S("19"), gs.S("20"), gs.S("1048575"), gs.L(values...))
	// An entry for an account that is not in the room is dropped: it is
	// neither rated nor broadcast.
	outsider := gs.L(gs.S("OutsiderFixture"), gs.S("19"), gs.S("20"), gs.S("1048575"),
		gs.L(append(game.Strs("7", "9"), game.Strs(strings.Split(strings.Repeat("0", 18), "")...)...)...))
	send(host.lobby, "30", gs.S(matchID), gs.S("0"), entry, outsider)
	expect(host.lobby, gs.S("38"), gs.L(gs.S("30"), strs(matchID)))
	// Ladder order: LEVEL change, RATING, FRAGSCORE, KILLS, DEATHS, RATIO,
	// TEAMKILLS, ROUND, TEAMROUND, TEAMWIN, TEAMRATIO, TIMEPLAYED (state 2 is
	// Team Survival).
	results := []gs.Value{gs.S("71"), gs.L(gs.S(matchID), gs.S("38"), gs.L(gs.L(gs.S("HostFixture"),
		strs("0", "0", "1", "1", "2", "0", "0", "0", "1", "0", "0", "272"))))}
	for _, m := range []member{host, guest} {
		expect(m.lobby, results...)
	}
	// Only the owner reports results, and only for the room's active match: a
	// guest's report gets no reply and is not broadcast; the owner's report
	// for another match ID is acknowledged but neither kept nor broadcast.
	forged := gs.L(gs.S("GuestFixture"), gs.S("19"), gs.S("20"), gs.S("1048575"),
		gs.L(append(game.Strs("6", "99"), game.Strs(strings.Split(strings.Repeat("0", 18), "")...)...)...))
	send(guest.lobby, "30", gs.S(matchID), gs.S("0"), forged)
	guest.lobby.SendEmpty(0x3a)
	guest.lobby.Expect(0x3a)
	id, _ := strconv.Atoi(matchID)
	stale := strconv.Itoa(id + 100)
	send(host.lobby, "30", gs.S(stale), gs.S("0"), forged)
	expect(host.lobby, gs.S("38"), gs.L(gs.S("30"), strs(stale)))
	// The owner's end-of-round report (45) has a completion.
	send(host.lobby, "45", gs.S(roomID))
	expect(host.lobby, gs.S("38"), gs.L(gs.S("45"), strs(roomID)))
	// It also finishes the match: the ladder is updated and the members get
	// the final statistics (one rated player: no rating or level change).
	for _, m := range []member{host, guest} {
		expect(m.lobby, results...)
	}
	send(guest.lobby, "70", gs.S(roomID))
	// Leaving the room: removed from the room, back in the parent.
	send(guest.lobby, "8", gs.S(roomID))
	expect(guest.lobby, gs.S("38"), gs.L(gs.S("8"), strs(roomID)))
	expect(host.lobby, gs.S("51"), strs("GuestFixture", roomID))
	expectPrefix(host.lobby, "50", "GuestFixture", "0", "1")
	// The leave callback clears the guest's game and member lists before it
	// asks for the group again (operation 9), so the owner is filed under the
	// room again with the listing.
	send(guest.lobby, "9", game.Strs("1", "448")...)
	if got := recv(guest.lobby); !got[0].Is("53") || len(got[1].Items[3].Items) != 1 || !got[1].Items[3].Items[0].Items[2].Is(roomID) {
		t.Fatalf("refresh %s", lobbytest.Show(got))
	}
	expect(guest.lobby, memberEvent("HostFixture", roomID, hostInfo)...)
	// A guest disconnect is a departure from the parent.
	guest.lobby.Close()
	expect(host.lobby, gs.S("51"), strs("GuestFixture", "1"))
	// Leaving the room returns the owner to the parent group.
	send(host.lobby, "8", gs.S(roomID))
	expect(host.lobby, gs.S("38"), gs.L(gs.S("8"), strs(roomID)))
	host.lobby.SendEmpty(0x3a)
	host.lobby.Expect(0x3a)

	// A member already in the parent sees a new game listed before its owner
	// is filed under it, and its removal.
	watcher := lobbyMember(h, "WatcherFixture")
	if len(watcher.children) != 0 {
		t.Fatalf("children %s", lobbytest.Show(watcher.children))
	}
	expectPrefix(watcher.lobby, "50", "HostFixture", "0", "1")
	send(watcher.lobby, "42", gs.B(guestInfo))
	expect(watcher.lobby, gs.S("38"), strs("42"))
	expectPrefix(host.lobby, "50", "WatcherFixture", "0", "1")
	send(host.lobby, "12", create("6")...)
	second := recv(host.lobby)[1].Items[1].Items[0].Text
	if second == roomID {
		t.Fatal("room ID reused")
	}
	got := expectPrefix(watcher.lobby, "53", "1", "256")
	if c := got[1].Items[3].Items; len(c) != 1 || !c[0].Items[0].Is("5") || !c[0].Items[2].Is(second) || !c[0].Items[12].Is("6") {
		t.Fatalf("listing %s", lobbytest.Show(got))
	}
	expectPrefix(watcher.lobby, "50", "HostFixture", "0", second)
	send(host.lobby, "24", joinRoom(second)...)
	recv(host.lobby)
	recv(host.lobby)
	send(host.lobby, "8", gs.S(second))
	expect(host.lobby, gs.S("38"), gs.L(gs.S("8"), strs(second)))
	expect(watcher.lobby, gs.S("51"), strs("HostFixture", second))
	expectPrefix(watcher.lobby, "50", "HostFixture", "0", "1")
	expect(watcher.lobby, gs.S("55"), strs(second))

	// The owner may leave a room it created before its self-join (operation
	// 24): the game is removed and it can create again.
	send(host.lobby, "12", create("8")...)
	third := recv(host.lobby)[1].Items[1].Items[0].Text
	if c := recv(watcher.lobby)[1].Items[3].Items; len(c) != 1 || !c[0].Items[2].Is(third) {
		t.Fatalf("listing %s", lobbytest.Show(c))
	}
	expectPrefix(watcher.lobby, "50", "HostFixture", "0", third)
	send(host.lobby, "8", gs.S(third))
	expect(host.lobby, gs.S("38"), gs.L(gs.S("8"), strs(third)))
	expect(watcher.lobby, gs.S("51"), strs("HostFixture", third))
	expectPrefix(watcher.lobby, "50", "HostFixture", "0", "1")
	expect(watcher.lobby, gs.S("55"), strs(third))

	// An owner disconnect is a departure, then the game's removal.
	send(host.lobby, "12", create("8")...)
	fourth := recv(host.lobby)[1].Items[1].Items[0].Text
	if fourth == third {
		t.Fatal("room ID reused")
	}
	recv(watcher.lobby)
	recv(watcher.lobby)
	host.lobby.Close()
	expect(watcher.lobby, gs.S("51"), strs("HostFixture", fourth))
	expect(watcher.lobby, gs.S("55"), strs(fourth))
}

// The ladder rates players through the router: two members finishing a
// Sharpshooter round (mode 3) both get rating changes in operation 71 and
// land on the stored ladder.
func TestFinishedRoundUpdatesTheStoredLadder(t *testing.T) {
	h, p := harness(t)
	host := lobbyMember(h, "HostFixture")
	send(host.lobby, "42", gs.B(make([]byte, 24)))
	expect(host.lobby, gs.S("38"), strs("42"))
	send(host.lobby, "12", create("8")...)
	roomID := recv(host.lobby)[1].Items[1].Items[0].Text
	send(host.lobby, "24", joinRoom(roomID)...)
	recv(host.lobby)
	recv(host.lobby)
	guest := lobbyMember(h, "GuestFixture")
	recv(guest.lobby) // the owner as a room member
	send(guest.lobby, "42", gs.B(make([]byte, 24)))
	expect(guest.lobby, gs.S("38"), strs("42"))
	recv(host.lobby) // the guest's player data
	send(guest.lobby, "24", joinRoom(roomID)...)
	recv(guest.lobby)
	recv(guest.lobby)
	recv(guest.lobby)
	recv(host.lobby)
	send(host.lobby, "17", gs.S(roomID), gs.S("3"))
	recv(host.lobby)
	matchID := recv(host.lobby)[1].Items[1].Text
	recv(guest.lobby)
	fields := func(team, kills, deaths string) gs.Value {
		values := game.Strs(team, kills)
		for range 15 {
			values = append(values, gs.S("0"))
		}
		return gs.L(append(values, game.Strs(deaths, "0", "60")...)...)
	}
	hostEntry := gs.L(gs.S("HostFixture"), gs.S("19"), gs.S("20"), gs.S("1048575"), fields("5", "3", "1"))
	guestEntry := gs.L(gs.S("GuestFixture"), gs.S("19"), gs.S("20"), gs.S("1048575"), fields("6", "1", "3"))
	send(host.lobby, "30", gs.S(matchID), gs.S("0"), hostEntry, guestEntry)
	expect(host.lobby, gs.S("38"), gs.L(gs.S("30"), strs(matchID)))
	provisional := []gs.Value{gs.S("71"), gs.L(gs.S(matchID), gs.S("38"), gs.L(
		gs.L(gs.S("HostFixture"), strs("0", "16", "3", "3", "1", "0", "0", "1", "0", "0", "0", "60")),
		gs.L(gs.S("GuestFixture"), strs("0", "-16", "1", "1", "3", "0", "0", "1", "0", "0", "0", "60"))))}
	expect(host.lobby, provisional...)
	expect(guest.lobby, provisional...)
	board, err := p.Ladder().Board(context.Background(), 3)
	if err != nil || len(board) != 0 {
		t.Fatalf("provisional results stored: %v %v", board, err)
	}
	send(host.lobby, "45", gs.S(roomID))
	expect(host.lobby, gs.S("38"), gs.L(gs.S("45"), strs(roomID)))
	expect(host.lobby, provisional...)
	expect(guest.lobby, provisional...)
	for _, ladder := range []int{3, 0} {
		board, err := p.Ladder().Board(context.Background(), ladder)
		if err != nil || len(board) != 2 || board[0].Name != "HostFixture" || board[0].Rating != 1016 ||
			board[1].Name != "GuestFixture" || board[1].Rating != 984 {
			t.Fatalf("ladder %d: %+v %v", ladder, board, err)
		}
	}
}
