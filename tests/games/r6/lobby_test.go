package r6_test

// Ports R6SignInTests and R6ParentMemberTests of tests/test_r6_profile.py,
// which drive the Python router over real sockets, onto the assembled title
// (titletest) with a memory store.

import (
	"context"
	"encoding/binary"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/r6"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/xiii"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/servicetest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/titletest"
)

// clientIP is every test client's address, as 127.0.0.1 was in Python.
const clientIP = "198.51.100.10"

const password = "fixture-only"

// harness assembles R6 exactly as the server does.
func harness(t *testing.T) *titletest.Harness {
	t.Helper()
	return titletest.New(t, r6.Definition(), nil)
}

// ladder is the title's stored ladder (the match service's).
func storedLadder(h *titletest.Harness) *r6.Ladder { return h.Title.Services.Match.Ladder.(*r6.Ladder) }

func b(data ...byte) gs.Value { return gs.B(data) }

func zero4() gs.Value { return gs.B(make([]byte, 4)) }

func le32(n int) gs.Value {
	raw := make([]byte, 4)
	binary.LittleEndian.PutUint32(raw, uint32(n))
	return gs.B(raw)
}

func strs(texts ...string) gs.Value { return gs.L(game.Strs(texts...)...) }

// recv returns the next frame's fields.
func recv(c *servicetest.Client) []gs.Value {
	c.T.Helper()
	_, fields := c.Receive()
	return fields
}

// expect checks the next frame's fields, whatever its type.
func expect(c *servicetest.Client, want ...gs.Value) {
	c.T.Helper()
	titletest.RequireValues(c.T, want, recv(c))
}

// expectPrefix checks fields[0] and the first n items of fields[1].
func expectPrefix(c *servicetest.Client, want ...string) []gs.Value {
	c.T.Helper()
	got := recv(c)
	require.Len(c.T, got, 2, "got %s, want prefix %q", servicetest.Show(got), want)
	titletest.RequireValue(c.T, gs.S(want[0]), got[0], "want prefix %q", want)
	require.True(c.T, got[1].IsList(), "got %s, want prefix %q", servicetest.Show(got), want)
	require.GreaterOrEqual(c.T, len(got[1].Items), len(want)-1, "got %s, want prefix %q", servicetest.Show(got), want)
	titletest.RequireValues(c.T, game.Strs(want[1:]...), got[1].Items[:len(want)-1], "want prefix %q", want)
	return got
}

func send(c *servicetest.Client, subtype string, values ...gs.Value) {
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

func parent(t *testing.T, h *titletest.Harness, players int) gs.Value {
	t.Helper()
	record, err := h.Title.Lobby.Codec().ParentLobby(players)
	require.NoError(t, err)
	return gs.L(record...)
}

func waitPort() gs.Value { return le32(servicetest.WaitPort) }

// routerLogin signs in on the router (0x66 with 0x00410220's three strings
// plus a one-byte binary) and asks for the wait module.
func routerLogin(h *titletest.Harness, user string) *servicetest.Client {
	h.T.Helper()
	c := h.Connect(clientIP, servicetest.WaitPort)
	c.Handshake()
	c.SendEncrypted(0x66, gs.S(user), gs.S(password), gs.S(r6.Info.SDKVersion), b(1))
	c.Expect(0x26, b(0x66))
	c.SendEmpty(0x5d)
	c.Expect(0x26, b(0x5d), gs.L(gs.S(servicetest.WaitHost), waitPort()))
	return c
}

func waitLogin(h *titletest.Harness, user string) *servicetest.Client {
	h.T.Helper()
	c := h.Connect(clientIP, servicetest.WaitPort)
	c.Handshake()
	c.Send(0x4d, gs.S(user))
	c.Expect(0x26, b(0x4d))
	return c
}

func lobbyAddress() gs.Value {
	return gs.L(gs.S("38"), gs.L(gs.S("3"), strs("1", servicetest.WaitHost, strconv.Itoa(servicetest.WaitPort))))
}

// lobbyLogin is 0x00428f30's five lobby-login fields (str, num, str, str, num).
func lobbyLogin(h *titletest.Harness, user string) *servicetest.Client {
	h.T.Helper()
	c := h.Connect(clientIP, servicetest.WaitPort)
	c.Handshake()
	c.Send(0xd2, game.Strs(user, "1", "192.0.2.5", "0.0.0.0", "0")...)
	c.Expect(0x26, gs.S("210"), strs("1"))
	return c
}

func TestStaticSignInSequenceReachesTheLobbyServer(t *testing.T) {
	h := harness(t)
	h.CreateAccount("SharedFixture", password)
	routerLogin(h, "SharedFixture")
	wait := waitLogin(h, "SharedFixture")
	// State machine 0x00541c70: lobby discovery, friends, player info,
	// language notices, ladder, then the lobby address.
	send(wait, "21", gs.S(r6.Info.Product))
	expect(wait, gs.S("38"), strs("21"))
	expect(wait, gs.S("53"), gs.L(gs.S("1"), gs.S("256"), strs("0"), gs.L(parent(t, h, 0))))
	wait.Send(0x4e, zero4(), zero4())
	expect(wait, b(0x4e))
	wait.SendEmpty(0x54)
	expect(wait, b(0x54))
	wait.Send(0x13, gs.S("SharedFixture"))
	got := recv(wait)
	require.NotEmpty(t, got, "player info")
	titletest.RequireValue(t, b(0x13), got[0], "player info %s", servicetest.Show(got))
	wait.Send(0xde, gs.S("ge"))
	wait.Expect(0x26, b(0xde), strs(r6.Info.News[0], r6.Info.News[1]))
	wait.Send(0xcc, gs.S("1"), strs("ladderquery", "0", "0"))
	expect(wait, gs.S("38"), gs.L(gs.S("1"), gs.L(gs.S("ladderquery"), gs.S("0"), gs.S("0"),
		gs.L(strs("1", servicetest.WaitHost, strconv.Itoa(servicetest.WaitPort))))))
	wait.Send(0xcc, gs.S("2"), strs("1"))
	expect(wait, gs.S("38"), gs.L(gs.S("2"), strs("1")))

	login := h.Connect(clientIP, servicetest.WaitPort)
	login.Sender, login.Receiver = 8, 11
	login.Send(0x66, gs.S("SharedFixture"), gs.S(r6.Info.SDKVersion))
	login.Expect(0x26, b(0x66), gs.L())
	login.SendEmpty(0x5d)
	ticket := recv(login)[1].Items[0]
	ranking := h.Connect(clientIP, servicetest.WaitPort)
	ranking.Sender, ranking.Receiver = 8, 11
	ranking.Send(0x4d, ticket)
	expect(ranking, b(0x4d), gs.L())
	wait.Send(0xcc, strs("3", "1"))
	ranking.Send(0xcc, gs.S("1281"), gs.S("7"), r6Query(41))
	header, fields := ranking.Receive()
	// The stored ladder answers with every column, the requested ones first;
	// an unplayed account has zeros.
	require.Equal(t, 0xcc, header.MessageType, "ranking %s", servicetest.Show(fields))
	titletest.RequireValues(t, game.Strs("1281", "7"), fields[:2], "ranking")
	titletest.RequireValue(t, gs.S("38"), fields[2].Items[0], "ranking %s", servicetest.Show(fields))
	table := fields[2].Items[1].Items[1].Items
	titletest.RequireValues(t, game.Strs("41", "1"), table[:2], "table")
	titletest.RequireValues(t, []gs.Value{strs("ALIAS", "ALIAS"), strs("LEVEL", "LEVEL")}, table[2].Items[:2], "table columns")
	require.Len(t, table[2].Items, 15, "table %s", servicetest.Show(table))
	row := append(game.Strs("SharedFixture"), game.Strs(strings.Split(strings.Repeat("0", 14), "")...)...)
	titletest.RequireValue(t, gs.L(gs.L(row...)), table[3], "rows")
	// A ticket issued for R6 cannot be redeemed on XIII.
	login.SendEmpty(0x5d)
	other := titletest.New(t, xiii.Definition(), h.Store)
	wrong := other.Connect(clientIP, servicetest.WaitPort)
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
	expect(lob, gs.S("53"), gs.L(gs.S("1"), gs.S("256"), parent(t, h, 1), gs.L()))
	record := make([]byte, 24)
	for i := range record {
		record[i] = byte(i)
	}
	send(lob, "42", gs.B(record))
	lob.Expect(0xd1, gs.S("38"), strs("42"))
	send(lob, "9", gs.S("1"))
	expect(lob, gs.S("53"), gs.L(gs.S("1"), gs.S("256"), parent(t, h, 1), gs.L()))
	// Create Game (0x00417dd0) through the lobby server.
	send(lob, "12", create("8")...)
	header, fields = lob.Receive()
	require.Equal(t, 0xd1, header.MessageType, "create %s", servicetest.Show(fields))
	titletest.RequireValue(t, gs.S("38"), fields[0], "create %s", servicetest.Show(fields))
	titletest.RequireValue(t, gs.S("12"), fields[1].Items[0], "create %s", servicetest.Show(fields))
	require.Len(t, fields[1].Items[1].Items, 3, "create %s", servicetest.Show(fields))
	titletest.RequireValue(t, gs.S("1"), fields[1].Items[1].Items[2], "create %s", servicetest.Show(fields))
	roomID := fields[1].Items[1].Items[0].Text
	send(lob, "9", game.Strs("1", "256")...)
	children := recv(lob)[1].Items[3].Items
	require.Len(t, children, 1, "children %s", servicetest.Show(children))
	titletest.RequireValue(t, gs.S(roomID), children[0].Items[2], "children %s", servicetest.Show(children))
	titletest.RequireValue(t, gs.S("Fixture room"), children[0].Items[1], "children %s", servicetest.Show(children))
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
	children = recv(lob)[1].Items[3].Items
	require.Len(t, children, 1, "children %s", servicetest.Show(children))
	titletest.RequireValue(t, gs.S(roomID), children[0].Items[2], "children %s", servicetest.Show(children))
	// Leaving removes the owner's room.
	send(lob, "8", gs.S(roomID))
	expect(lob, gs.S("38"), gs.L(gs.S("8"), strs(roomID)))
	send(lob, "9", game.Strs("1", "256")...)
	children = recv(lob)[1].Items[3].Items
	require.Empty(t, children, "children %s", servicetest.Show(children))
	send(lob, "24", joinRoom(roomID)...)
	lob.ExpectClosed()
}

type member struct {
	lobby, wait *servicetest.Client
	players     int
	children    []gs.Value
}

func lobbyMember(h *titletest.Harness, user string) member {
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
	titletest.RequireValue(h.T, gs.S("53"), fields[0], "parent %s", servicetest.Show(fields))
	players, _ := strconv.Atoi(fields[1].Items[2].Items[13].Text)
	return member{lob, wait, players, fields[1].Items[3].Items}
}

func memberEvent(name, group string, info []byte) []gs.Value {
	return []gs.Value{gs.S("50"), gs.L(gs.S(name), gs.S("0"), gs.S(group), gs.S(clientIP), gs.S(clientIP), gs.B(info), gs.S("0"))}
}

func TestGuestsLearnTheRoomOwnerAndTheOwnerLearnsGuests(t *testing.T) {
	h := harness(t)
	hostInfo, guestInfo := make([]byte, 24), make([]byte, 24)
	for i := range hostInfo {
		hostInfo[i], guestInfo[i] = byte(i), byte(24+i)
	}
	host := lobbyMember(h, "HostFixture")
	require.Empty(t, host.children, "children %s", servicetest.Show(host.children))
	send(host.lobby, "42", gs.B(hostInfo))
	expect(host.lobby, gs.S("38"), strs("42"))
	send(host.lobby, "12", create("8")...)
	roomID := recv(host.lobby)[1].Items[1].Items[0].Text
	require.True(t, strings.HasPrefix(roomID, "-"), "room ID %q", roomID)
	send(host.lobby, "24", joinRoom(roomID)...)
	expect(host.lobby, gs.S("38"), gs.L(gs.S("24"), strs(roomID, "")))
	got := recv(host.lobby)
	titletest.RequireValue(t, gs.S("HostFixture"), got[1].Items[2].Items[7], "room record %s", servicetest.Show(got))

	// The child record carries the owner's exact sign-in name, and the
	// joining guest receives the owner as a room member.
	require.Equal(t, 1, host.players, "host players")
	guest := lobbyMember(h, "GuestFixture")
	require.Equal(t, 2, guest.players, "guest players")
	require.Len(t, guest.children, 1, "children %s", servicetest.Show(guest.children))
	titletest.RequireValue(t, gs.S(roomID), guest.children[0].Items[2], "children %s", servicetest.Show(guest.children))
	titletest.RequireValue(t, gs.S("HostFixture"), guest.children[0].Items[7], "children %s", servicetest.Show(guest.children))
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
	header, fields := host.wait.Receive()
	require.Equal(t, 0x4a, header.MessageType, "friend %s", servicetest.Show(fields))
	titletest.RequireValue(t, gs.S("GuestFixture"), fields[0], "friend %s", servicetest.Show(fields))
	titletest.RequireValue(t, gs.S("group"), fields[2], "friend %s", servicetest.Show(fields))
	// Messages reach a recipient with a friends channel as 0x65.
	guest.wait.Send(0x4e, zero4(), zero4())
	guest.wait.Expect(0x26, b(0x4e))
	// Watchers get a fresh 0x4a when a friend's presence changes.
	header, fields = host.wait.Receive()
	require.Equal(t, 0x4a, header.MessageType, "presence %s", servicetest.Show(fields))
	titletest.RequireValues(t, []gs.Value{gs.S("GuestFixture"), zero4()}, fields[:2], "presence")
	host.wait.Send(0x58, strs("guestfixture"), gs.S("fixture text"))
	host.wait.Expect(0x26, b(0x58), gs.S("guestfixture"))
	header, fields = guest.wait.Receive()
	require.Equal(t, 0x65, header.MessageType, "message %s", servicetest.Show(fields))
	titletest.RequireValues(t, game.Strs("HostFixture", "fixture text"), fields[:2], "message")
	// Time as parsed by 0x003fef10: YYY (year-1900) MM (month-1) DD hh mm ss.
	require.Regexp(t, `^1[0-9]{2}(0[0-9]|1[01])[0-3][0-9][0-2][0-9][0-5][0-9][0-5][0-9]$`, fields[2].Text, "message time")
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
	header, _ = guest.wait.Receive()
	require.Equal(t, 0x26, header.MessageType, "message reply")
	header, fields = host.wait.Receive()
	require.Equal(t, 0x65, header.MessageType, "message %s", servicetest.Show(fields))
	titletest.RequireValues(t, game.Strs("GuestFixture", "after unignore"), fields[:2], "message")
	// Personal-info updates store only the country (field 5); it comes back as
	// field 4 of player info (0x13), own or other.
	host.wait.SendEncrypted(0x62, game.Strs("", "a", "b", "c", "d", "CA")...)
	host.wait.Expect(0x26, b(0x62))
	for _, c := range []struct {
		client *servicetest.Client
		name   string
	}{{host.wait, "HostFixture"}, {guest.wait, "hostfixture"}} {
		c.client.Send(0x13, gs.S(c.name))
		c.client.Expect(0x26, b(0x13), strs("HostFixture", "HostFixture", "", "", "CA", "", ""))
	}
	// Joining files the guest under the room (counted by the others) and
	// gives the guest the room's members.
	send(guest.lobby, "24", joinRoom(roomID)...)
	expect(guest.lobby, gs.S("38"), gs.L(gs.S("24"), strs(roomID, "")))
	got = expectPrefix(guest.lobby, "53", roomID, "64")
	titletest.RequireValue(t, gs.S("8"), got[1].Items[2].Items[12], "room record %s", servicetest.Show(got))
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
		titletest.RequireValue(t, gs.S("62"), got[0], "match start %s", servicetest.Show(got))
		titletest.RequireValue(t, gs.S(roomID), got[1].Items[0], "match start %s", servicetest.Show(got))
		require.True(t, game.IsDecimal(got[1].Items[1].Text), "match start %s", servicetest.Show(got))
		matchIDs[got[1].Items[1].Text] = true
	}
	require.Len(t, matchIDs, 1, "match IDs")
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
	got = recv(guest.lobby)
	titletest.RequireValue(t, gs.S("53"), got[0], "refresh %s", servicetest.Show(got))
	require.Len(t, got[1].Items[3].Items, 1, "refresh %s", servicetest.Show(got))
	titletest.RequireValue(t, gs.S(roomID), got[1].Items[3].Items[0].Items[2], "refresh %s", servicetest.Show(got))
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
	require.Empty(t, watcher.children, "children %s", servicetest.Show(watcher.children))
	expectPrefix(watcher.lobby, "50", "HostFixture", "0", "1")
	send(watcher.lobby, "42", gs.B(guestInfo))
	expect(watcher.lobby, gs.S("38"), strs("42"))
	expectPrefix(host.lobby, "50", "WatcherFixture", "0", "1")
	send(host.lobby, "12", create("6")...)
	second := recv(host.lobby)[1].Items[1].Items[0].Text
	require.NotEqual(t, roomID, second, "room ID reused")
	got = expectPrefix(watcher.lobby, "53", "1", "256")
	listing := got[1].Items[3].Items
	require.Len(t, listing, 1, "listing %s", servicetest.Show(got))
	titletest.RequireValue(t, gs.S("5"), listing[0].Items[0], "listing %s", servicetest.Show(got))
	titletest.RequireValue(t, gs.S(second), listing[0].Items[2], "listing %s", servicetest.Show(got))
	titletest.RequireValue(t, gs.S("6"), listing[0].Items[12], "listing %s", servicetest.Show(got))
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
	listing = recv(watcher.lobby)[1].Items[3].Items
	require.Len(t, listing, 1, "listing %s", servicetest.Show(listing))
	titletest.RequireValue(t, gs.S(third), listing[0].Items[2], "listing %s", servicetest.Show(listing))
	expectPrefix(watcher.lobby, "50", "HostFixture", "0", third)
	send(host.lobby, "8", gs.S(third))
	expect(host.lobby, gs.S("38"), gs.L(gs.S("8"), strs(third)))
	expect(watcher.lobby, gs.S("51"), strs("HostFixture", third))
	expectPrefix(watcher.lobby, "50", "HostFixture", "0", "1")
	expect(watcher.lobby, gs.S("55"), strs(third))

	// An owner disconnect is a departure, then the game's removal.
	send(host.lobby, "12", create("8")...)
	fourth := recv(host.lobby)[1].Items[1].Items[0].Text
	require.NotEqual(t, third, fourth, "room ID reused")
	recv(watcher.lobby)
	recv(watcher.lobby)
	host.lobby.Close()
	expect(watcher.lobby, gs.S("51"), strs("HostFixture", fourth))
	expect(watcher.lobby, gs.S("55"), strs(fourth))
}

// The ladder rates players through the lobby and match services: two
// members finishing a Sharpshooter round (mode 3) both get rating changes in
// operation 71 and land on the stored ladder.
func TestFinishedRoundUpdatesTheStoredLadder(t *testing.T) {
	h := harness(t)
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
	board, err := storedLadder(h).Board(context.Background(), 3)
	require.NoError(t, err)
	require.Empty(t, board, "provisional results stored")
	send(host.lobby, "45", gs.S(roomID))
	expect(host.lobby, gs.S("38"), gs.L(gs.S("45"), strs(roomID)))
	expect(host.lobby, provisional...)
	expect(guest.lobby, provisional...)
	for _, ladder := range []int{3, 0} {
		board, err := storedLadder(h).Board(context.Background(), ladder)
		require.NoError(t, err, "ladder %d", ladder)
		require.Len(t, board, 2, "ladder %d: %+v", ladder, board)
		require.Equal(t, "HostFixture", board[0].Name, "ladder %d", ladder)
		require.EqualValues(t, 1016, board[0].Rating, "ladder %d", ladder)
		require.Equal(t, "GuestFixture", board[1].Name, "ladder %d", ladder)
		require.EqualValues(t, 984, board[1].Rating, "ladder %d", ladder)
	}
}
