package eib_test

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/eib"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/servicetest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/titletest"
)

func record14(t *testing.T, h *titletest.Harness, lobby string, players int) gs.Value {
	t.Helper()
	fields, err := h.Title.Lobby.Codec().LobbyRecord(lobby, players)
	require.NoError(t, err)
	return gs.L(fields...)
}

func TestStaticSignInSequenceReachesTheParentLobby(t *testing.T) {
	h, _ := newTitle(t)
	const ip, user = "192.0.2.5", "SharedFixture"
	sdk := eib.Info.SDKVersion
	creator := h.Connect(ip, servicetest.WaitPort)
	creator.Handshake()
	creator.SendEncrypted(1, game.Strs(sdk, user, "fixture-only", "", "", "", "")...)
	creator.Expect(0x26, gs.B([]byte{1}))
	// Retail run 1: a taken name got no reply and the game waited. Refusals
	// are GSFAIL with a four-byte reason (callback 0x004fc2c0), each request
	// on its own connection as in the retail log.
	for _, c := range []struct {
		user, password string
		reason         byte
	}{{"sharedfixture", "other-fixture", 1}, {"xxxxxxxxxxxxxxxxx", "fixture-only", 3}, {"OtherFixture", "", 11}} {
		creator := h.Connect(ip, servicetest.WaitPort)
		creator.Handshake()
		creator.SendEncrypted(1, game.Strs(sdk, c.user, c.password, "", "", "", "")...)
		creator.Expect(0x27, gs.B([]byte{1}), gs.L(gs.B([]byte{c.reason, 0, 0, 0})))
	}
	login := h.Connect(ip, servicetest.WaitPort)
	login.Handshake()
	login.SendEncrypted(0x66, gs.S(user), gs.S("fixture-only"), gs.S(sdk), gs.B([]byte{1}))
	login.Expect(0x26, gs.B([]byte{0x66}))
	login.SendEmpty(0x5d)
	login.Receive()
	wait := h.Connect(ip, servicetest.WaitPort)
	wait.Handshake()
	wait.Send(0x4d, gs.S(user))
	wait.Expect(0x26, gs.B([]byte{0x4d}))
	wait.Send(0xd1, gs.S("21"), gs.L(gs.S(eib.Info.Product)))
	wait.Expect(0xd1, gs.S("38"), gs.L(gs.S("21")))
	wait.Expect(0xd1, gs.S("53"), gs.L(gs.S("1"), gs.S("256"), gs.L(gs.S("0")),
		gs.L(record14(t, h, "1", 0), record14(t, h, "2", 0))))
	// Player info: field 0 is the IRCID (LoginRcv_PlayerInfo 0x004fba00
	// copies 10 bytes) and field 1 the alias.
	wait.Send(0x13, gs.S(user))
	_, fields := wait.Receive()
	titletest.RequireValue(t, gs.B([]byte{0x13}), fields[0], "player info %s", servicetest.Show(fields))
	require.Len(t, fields[1].Items, 7, "player info %s", servicetest.Show(fields))
	titletest.RequireValues(t, game.Strs(eib.ChatID(user), user), fields[1].Items[:2], "player info")
	wait.Send(0xde, gs.S("en"))
	wait.Expect(0x26, gs.B([]byte{0xde}), gs.L(game.Strs(eib.Info.News[0], eib.Info.News[1])...))
	wait.Send(0xd1, gs.S("3"), gs.L(gs.S("1")))
	wait.Expect(0xd1, gs.S("38"), gs.L(gs.S("3"), gs.L(game.Strs("1", servicetest.WaitHost, "30000")...)))
	c := h.Connect(ip, servicetest.WaitPort)
	c.Handshake()
	c.Send(0xd2, game.Strs(user, "1", "192.0.2.5", "0.0.0.0", "0")...)
	c.Expect(0x26, gs.S("210"), gs.L(gs.S("1")))
	c.Send(0xd1, gs.S("23"), gs.L(game.Strs("1", "", "256")...))
	c.Expect(0xd1, gs.S("38"), gs.L(gs.S("23"), gs.L(game.Strs("1", "")...)))
	parent, _ := codec(h).ParentLobby(1)
	c.Expect(0xd1, gs.S("53"), gs.L(gs.S("1"), gs.S("256"), gs.L(parent...), gs.L()))
	c.Expect(0xd1, gs.S("50"), gs.L(gs.S(user), gs.S("0"), gs.S("1"), gs.S(ip), gs.S(ip), gs.B(nil), gs.S("0")))
}

func member(t *testing.T, h *titletest.Harness, ip, user, lobbyID string) *servicetest.Client {
	t.Helper()
	h.CreateAccount(user, "fixture-only")
	wait := h.WaitLogin(ip, user)
	wait.Send(0xd1, gs.S("3"), gs.L(gs.S("1")))
	wait.Receive()
	c := h.Connect(ip, servicetest.WaitPort)
	c.Handshake()
	c.Send(0xd2, game.Strs(user, "1", "192.0.2.5", "0.0.0.0", "0")...)
	c.Expect(0x26, gs.S("210"), gs.L(gs.S("1")))
	c.Send(0xd1, gs.S("23"), gs.L(game.Strs(lobbyID, "", "256")...))
	c.Expect(0xd1, gs.S("38"), gs.L(gs.S("23"), gs.L(game.Strs(lobbyID, "")...)))
	_, fields := c.Receive()
	require.True(t, fields[0].Is("53") && fields[1].Items[0].Is(lobbyID), "parent record %s", servicetest.Show(fields))
	return c
}

// playerData is operation 42, which follows the player's own member event.
func playerData(c *servicetest.Client) {
	c.Send(0xd1, gs.S("42"), gs.L(gs.B(make([]byte, 12))))
	c.Expect(0xd1, gs.S("38"), gs.L(gs.S("42")))
}

func TestTwoPlayersFinishASkirmishMatchInTheSkirmishLobby(t *testing.T) {
	h, _ := newTitle(t)
	sdk := eib.Info.SDKVersion
	// A player in the Adversarial lobby sees nothing of the Skirmish lobby's
	// members or rooms.
	adversary := member(t, h, "192.0.2.9", "AdversaryFixture", "1")
	adversary.Receive() // its own member event
	playerData(adversary)
	first := member(t, h, "192.0.2.10", "FirstFixture", "2")
	_, own := first.Receive()
	titletest.RequireValues(t, game.Strs("FirstFixture", "0", "2"), own[1].Items[:3], "own event")
	playerData(first)
	second := member(t, h, "192.0.2.11", "SecondFixture", "2")
	second.Receive() // the first player
	second.Receive() // itself
	playerData(second)
	first.Receive() // the second player
	// A room must name the creator's own lobby.
	first.Send(0xd1, gs.S("12"), gs.L(eibCreate("2", "", "2", "")...))
	_, fields := first.Receive()
	roomID := fields[1].Items[1].Items[0].Text
	// Lobby server 1: CreateRoomReply joins the room through it.
	titletest.RequireValues(t, []gs.Value{gs.S("38"), gs.L(gs.S("12"), gs.L(game.Strs(roomID, "", "1")...))}, fields, "create reply")
	for _, c := range []*servicetest.Client{first, second} {
		_, fields := c.Receive()
		require.True(t, fields[0].Is("53"), "listing %s", servicetest.Show(fields))
	}
	second.Receive() // the owner moved into the room
	first.Send(0xd1, gs.S("24"), gs.L(game.Strs(roomID, "", "0", "128", sdk)...))
	first.Receive()
	first.Receive()
	second.Send(0xd1, gs.S("24"), gs.L(game.Strs(roomID, "", "0", "128", sdk)...))
	second.Expect(0xd1, gs.S("38"), gs.L(gs.S("24"), gs.L(game.Strs(roomID, "")...)))
	for _, c := range []*servicetest.Client{second, second, first} {
		c.Receive()
	}
	first.Send(0xd1, gs.S("17"), gs.L(game.Strs(roomID, "1")...))
	first.Expect(0xd1, gs.S("38"), gs.L(gs.S("17"), gs.L(gs.S(roomID))))
	var ids []string
	for _, c := range []*servicetest.Client{first, second} {
		_, fields := c.Receive()
		require.True(t, fields[0].Is("62"), "match start %s", servicetest.Show(fields))
		ids = append(ids, fields[1].Items[1].Text)
	}
	matchID := ids[0]
	require.NotEmpty(t, matchID, "host's match ID")
	require.Equal(t, matchID, ids[1], "guest's match ID")
	// An out-of-range report (map 256) is acknowledged but not kept, and the
	// room stays open (retail run 5 closed it).
	first.Send(0xd1, gs.S("30"), gs.L(gs.S(matchID), gs.S("0"), skirmish("FirstFixture", 1, 256, 0, 0, 0, 0, 0, 10, 40, 3, 0)))
	first.Expect(0xd1, gs.S("38"), gs.L(gs.S("30"), gs.L(gs.S(matchID))))
	// A Defense mission (map 22): fields 7-9 carry the values.
	first.Send(0xd1, gs.S("30"), gs.L(gs.S(matchID), gs.S("0"),
		skirmish("FirstFixture", 1, 22, 0, 0, 0, 0, 0, 10, 40, 3, 0),
		skirmish("SecondFixture", 1, 22, 0, 0, 0, 0, 0, 5, 20, 1, 0)))
	first.Expect(0xd1, gs.S("38"), gs.L(gs.S("30"), gs.L(gs.S(matchID))))
	first.Send(0xd1, gs.S("45"), gs.L(gs.S(roomID)))
	first.Expect(0xd1, gs.S("38"), gs.L(gs.S("45"), gs.L(game.Strs(roomID, "1")...)))
	for _, c := range []*servicetest.Client{first, second} {
		c.Expect(0xd1, gs.S("71"), gs.L(gs.S(matchID), gs.S("38"), gs.L(
			gs.L(gs.S("FirstFixture"), gs.L(game.Strs("0", "1", "0", "1", "0", "0", "0", "0", "10", "40", "25", "3")...)),
			gs.L(gs.S("SecondFixture"), gs.L(game.Strs("0", "1", "0", "1", "0", "0", "0", "0", "5", "20", "25", "1")...)))))
	}
	// The Adversarial lobby has one player and no rooms; the Skirmish lobby
	// has two players and the room. Refresh replies echo the request's 0x40
	// and 0x100.
	adversary.Send(0xd1, gs.S("9"), gs.L(game.Strs("1", "448")...))
	adversary.Expect(0xd1, gs.S("53"), gs.L(gs.S("1"), gs.S("320"), record14(t, h, "1", 1), gs.L()))
	second.Send(0xd1, gs.S("9"), gs.L(game.Strs("2", "64")...))
	second.Expect(0xd1, gs.S("53"), gs.L(gs.S("2"), gs.S("64"), record14(t, h, "2", 2), gs.L()))
	second.Send(0xd1, gs.S("9"), gs.L(game.Strs("2", "448")...))
	_, rooms := second.Receive()
	require.Len(t, rooms[1].Items[3].Items, 1, "rooms %s", servicetest.Show(rooms))
	require.True(t, rooms[1].Items[3].Items[0].Items[2].Is(roomID), "rooms %s", servicetest.Show(rooms))
	// Retail run 10: the lobby list kept counting a player who had left. A
	// player in the other lobby sees the count drop.
	adversary.Send(0xd1, gs.S("9"), gs.L(game.Strs("2", "64")...))
	_, count := adversary.Receive()
	titletest.RequireValue(t, gs.S("2"), count[1].Items[2].Items[13], "count %s", servicetest.Show(count))
	second.Close()
	adversary.Send(0xd1, gs.S("9"), gs.L(game.Strs("2", "64")...))
	adversary.Expect(0xd1, gs.S("53"), gs.L(gs.S("2"), gs.S("64"), record14(t, h, "2", 1), gs.L()))
}

func TestMovingToTheOtherLobbyLeavesTheRoom(t *testing.T) {
	h, _ := newTitle(t)
	sdk := eib.Info.SDKVersion
	owner := member(t, h, "192.0.2.10", "OwnerFixture", "2")
	owner.Receive() // its own member event
	playerData(owner)
	guest := member(t, h, "192.0.2.11", "GuestFixture", "2")
	guest.Receive() // the owner
	guest.Receive() // itself
	playerData(guest)
	owner.Receive() // the guest
	owner.Send(0xd1, gs.S("12"), gs.L(eibCreate("2", "", "2", "")...))
	_, fields := owner.Receive()
	roomID := fields[1].Items[1].Items[0].Text
	owner.Receive() // listing
	guest.Receive() // listing
	guest.Receive() // the owner moved into the room
	owner.Send(0xd1, gs.S("24"), gs.L(game.Strs(roomID, "", "0", "128", sdk)...))
	owner.Receive()
	owner.Receive()
	guest.Send(0xd1, gs.S("24"), gs.L(game.Strs(roomID, "", "0", "128", sdk)...))
	guest.Expect(0xd1, gs.S("38"), gs.L(gs.S("24"), gs.L(game.Strs(roomID, "")...)))
	guest.Receive()
	guest.Receive()
	owner.Receive() // the guest moved into the room
	id, err := strconv.Atoi(roomID)
	require.NoError(t, err)
	guest.Send(0xd1, gs.S("23"), gs.L(game.Strs("1", "", "256")...))
	guest.Expect(0xd1, gs.S("38"), gs.L(gs.S("23"), gs.L(game.Strs("1", "")...)))
	h.Locked(func() {
		room := h.Title.Lobby.ActiveRoom(id)
		require.NotNil(t, room, "room removed")
		require.Equal(t, 1, room.PlayerCount(), "guest still counted")
		require.Len(t, h.Title.Lobby.InRoom(id), 1, "guest still listed in the room")
	})
}
