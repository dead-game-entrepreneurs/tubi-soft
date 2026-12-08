package bia_test

import (
	"context"
	"encoding/binary"
	"testing"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/bia"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/lobby/lobbytest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/proxy"
)

// harness is a BiA router with the proxy directory and ranking route wired
// as cmd/tubisoft does.
func harness(t *testing.T) (*lobbytest.Harness, *bia.Profile) {
	t.Helper()
	p, store := profile(t)
	h := lobbytest.New(t, p, store, func(cfg *lobby.Config) {
		cfg.Handoffs = proxy.NewHandoffs()
		cfg.NewDirectory = func() lobby.ProxyDirectory {
			return proxy.NewDirectory(p, lobbytest.WaitHost, lobbytest.WaitPort)
		}
		cfg.QueryReply = func(ctx context.Context, fields []gs.Value, user string) ([]gs.Value, error) {
			return proxy.QueryReply(ctx, p, fields, user, nil)
		}
	})
	return h, p
}

func parent(t *testing.T, p game.Profile, players int) gs.Value {
	t.Helper()
	record, err := p.ParentLobby(players)
	if err != nil {
		t.Fatal(err)
	}
	return gs.L(record...)
}

func TestStaticSignInSequenceReachesTheParentLobby(t *testing.T) {
	h, p := harness(t)
	const ip, user = "192.0.2.5", "SharedFixture"
	sdk := bia.Info.SDKVersion
	// Account creation (0x004f0dc0): SDK version, username, password and
	// four empty strings.
	creator := h.Connect(ip, lobbytest.WaitPort)
	creator.Handshake()
	creator.SendEncrypted(1, game.Strs(sdk, user, "fixture-only", "", "", "", "")...)
	creator.Expect(0x26, gs.B([]byte{1}))
	// 0x004f07b0: username, password, SDK version, one-byte binary.
	login := h.Connect(ip, lobbytest.WaitPort)
	login.Handshake()
	login.SendEncrypted(0x66, gs.S(user), gs.S("fixture-only"), gs.S(sdk), gs.B([]byte{1}))
	login.Expect(0x26, gs.B([]byte{0x66}))
	login.SendEmpty(0x5d)
	port := binary.LittleEndian.AppendUint32(nil, lobbytest.WaitPort)
	login.Expect(0x26, gs.B([]byte{0x5d}), gs.L(gs.S(lobbytest.WaitHost), gs.B(port)))
	wait := h.Connect(ip, lobbytest.WaitPort)
	wait.Handshake()
	wait.Send(0x4d, gs.S(user))
	wait.Expect(0x26, gs.B([]byte{0x4d}))
	wait.Send(0xd1, gs.S("21"), gs.L(gs.S(bia.Info.Product)))
	wait.Expect(0xd1, gs.S("38"), gs.L(gs.S("21")))
	wait.Expect(0xd1, gs.S("53"), gs.L(gs.S("1"), gs.S("256"), gs.L(gs.S("0")), gs.L(parent(t, p, 0))))
	// Friends login 0x004f2780 sends two 4-byte binaries.
	wait.Send(0x4e, gs.B(make([]byte, 4)), gs.B(make([]byte, 4)))
	wait.Expect(0x26, gs.B([]byte{0x4e}))
	wait.SendEmpty(0x54)
	wait.Expect(0x26, gs.B([]byte{0x54}))
	wait.Send(0x13, gs.S(user))
	_, fields := wait.Receive()
	if len(fields) != 2 || !fields[0].Equal(gs.B([]byte{0x13})) || len(fields[1].Items) != 7 || !fields[1].Items[0].Is(user) {
		t.Fatalf("player info %s", lobbytest.Show(fields))
	}
	wait.Send(0xde, gs.S("de"))
	wait.Expect(0x26, gs.B([]byte{0xde}), gs.L(game.Strs(bia.Info.News[0], bia.Info.News[1])...))
	// A password change (0x004f0c40) is declined, not stored, and the wait
	// connection stays open.
	wait.SendEncrypted(0x62, game.Strs("", "new-fixture", user, "", "", "")...)
	wait.Expect(0x27, gs.B([]byte{0x62}))
	// Ladder initialization: lookup, select and proxy login.
	wait.Send(0xcc, gs.S("1"), gs.L(game.Strs("ladderquery", "0", "0")...))
	wait.Expect(0xcc, gs.S("38"), gs.L(gs.S("1"), gs.L(gs.S("ladderquery"), gs.S("0"), gs.S("0"),
		gs.L(gs.L(game.Strs("1", lobbytest.WaitHost, "30000")...)))))
	wait.Send(0xcc, gs.S("2"), gs.L(gs.S("1")))
	wait.Expect(0xcc, gs.S("38"), gs.L(gs.S("2"), gs.L(gs.S("1"))))
	proxyLogin := h.Connect(ip, lobbytest.WaitPort)
	proxyLogin.Sender, proxyLogin.Receiver = 8, 11
	proxyLogin.Send(0x66, gs.S(user), gs.S(sdk))
	proxyLogin.Expect(0x26, gs.B([]byte{0x66}), gs.L())
	proxyLogin.SendEmpty(0x5d)
	_, fields = proxyLogin.Receive()
	ranking := h.Connect(ip, lobbytest.WaitPort)
	ranking.Sender, ranking.Receiver = 8, 11
	ranking.Send(0x4d, fields[1].Items[0])
	ranking.Expect(0x26, gs.B([]byte{0x4d}), gs.L())
	ranking.Send(0xcc, gs.S("1281"), gs.S("7"), gs.L(biaQuery("41", "3", nil)...))
	ranking.Expect(0xcc, gs.S("1281"), gs.S("7"), gs.L(gs.S("38"), gs.L(gs.S("1"), gs.L(gs.S("41"), gs.S("0"), gs.L(), gs.L()))))
	// Lobby address (0x005075e0, operation 3) and the five-field lobby login
	// (0x00507230).
	wait.Send(0xd1, gs.S("3"), gs.L(gs.S("1")))
	wait.Expect(0xd1, gs.S("38"), gs.L(gs.S("3"), gs.L(game.Strs("1", lobbytest.WaitHost, "30000")...)))
	room := h.Connect(ip, lobbytest.WaitPort)
	room.Handshake()
	room.Send(0xd2, game.Strs(user, "1", "192.0.2.5", "0.0.0.0", "0")...)
	room.Expect(0x26, gs.S("210"), gs.L(gs.S("1")))
	room.Send(0xd1, gs.S("23"), gs.L(game.Strs("1", "", "256")...))
	room.Expect(0xd1, gs.S("38"), gs.L(gs.S("23"), gs.L(game.Strs("1", "")...)))
	room.Expect(0xd1, gs.S("53"), gs.L(gs.S("1"), gs.S("256"), parent(t, p, 1), gs.L()))
	// LobbyRcv_MemberJoined (0x0052bf00) sends operation 42 only when it sees
	// the player's own name (retail run 1).
	room.Expect(0xd1, gs.S("50"), gs.L(gs.S(user), gs.S("0"), gs.S("1"), gs.S(ip), gs.S(ip), gs.B(nil), gs.S("0")))
	room.Send(0xd1, gs.S("42"), gs.L(gs.B(span(0, 12))))
	room.Expect(0xd1, gs.S("38"), gs.L(gs.S("42")))
	room.Send(0xd1, gs.S("9"), gs.L(gs.S("1")))
	room.Expect(0xd1, gs.S("53"), gs.L(gs.S("1"), gs.S("256"), parent(t, p, 1), gs.L()))
	// Session info other than 0x50 bytes is refused without inventing a room.
	room.Send(0xd1, gs.S("12"), gs.L(gs.S("1"), gs.S("Fixture"), gs.S(bia.Info.Product), gs.S("5"), gs.S("4"), gs.S("0"),
		gs.B(nil), gs.S(""), gs.S("1.0"), gs.S(sdk), gs.B(nil)))
	room.ExpectClosed()
}

// member signs user in from ip and joins the parent lobby; it returns the
// lobby and wait connections.
func member(t *testing.T, h *lobbytest.Harness, ip, user, lobbyID string) (*lobbytest.Client, *lobbytest.Client) {
	t.Helper()
	h.CreateAccount(user, "fixture-only")
	wait := h.WaitLogin(ip, user)
	wait.Send(0xd1, gs.S("3"), gs.L(gs.S("1")))
	wait.Receive()
	c := h.Connect(ip, lobbytest.WaitPort)
	c.Handshake()
	c.Send(0xd2, game.Strs(user, "1", "192.0.2.5", "0.0.0.0", "0")...)
	c.Expect(0x26, gs.S("210"), gs.L(gs.S("1")))
	c.Send(0xd1, gs.S("23"), gs.L(game.Strs(lobbyID, "", "256")...))
	c.Expect(0xd1, gs.S("38"), gs.L(gs.S("23"), gs.L(game.Strs(lobbyID, "")...)))
	_, fields := c.Receive()
	if len(fields) != 2 || !fields[0].Is("53") || !fields[1].Items[0].Is(lobbyID) {
		t.Fatalf("parent record %s", lobbytest.Show(fields))
	}
	return c, wait
}

func memberEvent(name, group, ip string, info []byte) []gs.Value {
	return []gs.Value{gs.S("50"), gs.L(gs.S(name), gs.S("0"), gs.S(group), gs.S(ip), gs.S(ip), gs.B(info), gs.S("0"))}
}

func receive(t *testing.T, c *lobbytest.Client) []gs.Value {
	t.Helper()
	_, fields := c.Receive()
	if len(fields) != 2 || !fields[1].IsList() {
		t.Fatalf("lobby event %s", lobbytest.Show(fields))
	}
	return fields
}

func TestPlayersSeeThemselvesAndEachOtherOnce(t *testing.T) {
	h, _ := harness(t)
	const firstIP, secondIP = "192.0.2.10", "192.0.2.11"
	sdk := bia.Info.SDKVersion
	firstInfo, secondInfo := span(0, 12), span(12, 24)
	first, firstWait := member(t, h, firstIP, "FirstFixture", "1")
	if fields := receive(t, first); !fields[1].Items[0].Is("FirstFixture") {
		t.Fatalf("own member event %s", lobbytest.Show(fields))
	}
	first.Send(0xd1, gs.S("42"), gs.L(gs.B(firstInfo)))
	first.Expect(0xd1, gs.S("38"), gs.L(gs.S("42")))
	// The second player learns of the first, then of itself.
	second, secondWait := member(t, h, secondIP, "SecondFixture", "1")
	second.Expect(0xd1, memberEvent("FirstFixture", "1", firstIP, firstInfo)...)
	second.Expect(0xd1, memberEvent("SecondFixture", "1", secondIP, nil)...)
	second.Send(0xd1, gs.S("42"), gs.L(gs.B(secondInfo)))
	second.Expect(0xd1, gs.S("38"), gs.L(gs.S("42")))
	first.Expect(0xd1, memberEvent("SecondFixture", "1", secondIP, secondInfo)...)
	// Tick's timed refresh (operation 9, flags 0x40) gets the group record
	// only; members are not announced again.
	for range 3 {
		first.Send(0xd1, gs.S("9"), gs.L(game.Strs("1", "64")...))
		fields := receive(t, first)
		if !fields[0].Is("53") || !fields[1].Items[2].Items[13].Is("2") {
			t.Fatalf("refresh %s", lobbytest.Show(fields))
		}
	}
	first.SendEmpty(0x3a)
	first.Expect(0x3a)
	// The first player creates a protected match. The creator also gets the
	// listing (CreateRoomReply waits for it).
	first.Send(0xd1, gs.S("12"), gs.L(biaCreate(create{password: "pw-fixture"})...))
	fields := receive(t, first)
	if !fields[0].Is("38") || !fields[1].Items[0].Is("12") {
		t.Fatalf("create reply %s", lobbytest.Show(fields))
	}
	result := fields[1].Items[1].Items
	roomID := result[0].Text
	if len(result) != 3 || !result[2].Is("1") {
		t.Fatalf("create result %s", lobbytest.Show(result))
	}
	for _, c := range []*lobbytest.Client{first, second} {
		fields := receive(t, c)
		children := fields[1].Items[3].Items
		if !fields[0].Is("53") || len(children) != 1 || !children[0].Items[2].Is(roomID) ||
			string(children[0].Items[10].Bytes) != string(session) {
			t.Fatalf("listing %s", lobbytest.Show(fields))
		}
	}
	second.Expect(0xd1, memberEvent("FirstFixture", roomID, firstIP, firstInfo)...)
	// 0x0050b490 joins with the room's password.
	first.Send(0xd1, gs.S("24"), gs.L(game.Strs(roomID, "pw-fixture", "0", "128", sdk)...))
	first.Expect(0xd1, gs.S("38"), gs.L(gs.S("24"), gs.L(game.Strs(roomID, "")...)))
	if fields := receive(t, first); !fields[0].Is("53") || !fields[1].Items[0].Is(roomID) || !fields[1].Items[1].Is("64") {
		t.Fatalf("room record %s", lobbytest.Show(fields))
	}
	// Retail run 9: the timed refresh (0x40) leaves the rooms out, and
	// JoinLobbyReply's refresh (0x1c0) re-sends the members.
	second.Send(0xd1, gs.S("9"), gs.L(game.Strs("1", "64")...))
	if fields := receive(t, second); !fields[0].Is("53") || len(fields[1].Items[3].Items) != 0 {
		t.Fatalf("timed refresh %s", lobbytest.Show(fields))
	}
	second.Send(0xd1, gs.S("9"), gs.L(game.Strs("1", "448")...))
	if fields := receive(t, second); len(fields[1].Items[3].Items) != 1 || !fields[1].Items[3].Items[0].Items[2].Is(roomID) {
		t.Fatalf("join refresh %s", lobbytest.Show(fields))
	}
	second.Expect(0xd1, memberEvent("FirstFixture", roomID, firstIP, firstInfo)...)
	// Joining a friend's game (operation 106 on the wait connection): the
	// friend's lobby, then the room.
	secondWait.Send(0x4e, gs.B(make([]byte, 4)), gs.B(make([]byte, 4)))
	secondWait.Expect(0x26, gs.B([]byte{0x4e}))
	secondWait.Send(0x4b, gs.S("firstfixture"), gs.S("group"), gs.B(make([]byte, 4)))
	secondWait.Expect(0x26, gs.B([]byte{0x4b}), gs.S("FirstFixture"))
	h4a, fields := secondWait.Receive()
	if h4a.MessageType != 0x4a || !fields[0].Is("FirstFixture") || string(fields[1].Bytes) != "\x09\x00\x00\x00" {
		t.Fatalf("friend record 0x%02x %s", h4a.MessageType, lobbytest.Show(fields))
	}
	secondWait.Send(0xd1, gs.S("106"), gs.L(gs.S("FirstFixture")))
	secondWait.Expect(0xd1, gs.S("106"), gs.L(gs.S("FirstFixture"), gs.L(game.Strs("1", "1")...), gs.L(game.Strs("1", roomID)...)))
	// A player who is not on the requester's list is unavailable.
	firstWait.Send(0xd1, gs.S("106"), gs.L(gs.S("SecondFixture")))
	firstWait.Expect(0xd1, gs.S("106"), gs.L(gs.S("SecondFixture")))
	// Play Next Game (retail run 11): operation 31 with new session info,
	// then the room's record (53, flags 0x40) for everyone, the owner
	// included.
	next := span(1, 81)
	first.Send(0xd1, gs.S("31"), gs.L(gs.S(roomID), gs.S("64"), gs.B(next)))
	first.Expect(0xd1, gs.S("38"), gs.L(gs.S("31"), gs.L(gs.S(roomID))))
	for _, c := range []*lobbytest.Client{first, second} {
		fields := receive(t, c)
		group := fields[1].Items[2].Items
		if !fields[0].Is("53") || !fields[1].Items[0].Is(roomID) || !fields[1].Items[1].Is("64") ||
			!group[2].Is(roomID) || string(group[10].Bytes) != string(next) {
			t.Fatalf("room info %s", lobbytest.Show(fields))
		}
	}
	// A wrong password is a GSFAIL reply, not a disconnect.
	second.Send(0xd1, gs.S("24"), gs.L(game.Strs(roomID, "wrong", "0", "128", sdk)...))
	second.Expect(0xd1, gs.S("39"), gs.L(gs.S("24"), gs.L(game.Strs("11", roomID, "")...)))
	second.Send(0xd1, gs.S("24"), gs.L(game.Strs(roomID, "pw-fixture", "0", "128", sdk)...))
	second.Expect(0xd1, gs.S("38"), gs.L(gs.S("24"), gs.L(game.Strs(roomID, "")...)))
	if fields := receive(t, second); !fields[0].Is("53") || !fields[1].Items[0].Is(roomID) {
		t.Fatalf("room record %s", lobbytest.Show(fields))
	}
	if fields := receive(t, second); !gs.EqualValues(fields[1].Items[:3], game.Strs("FirstFixture", "0", roomID)) {
		t.Fatalf("member %s", lobbytest.Show(fields))
	}
	if fields := receive(t, first); !gs.EqualValues(fields[1].Items[:3], game.Strs("SecondFixture", "0", roomID)) {
		t.Fatalf("member %s", lobbytest.Show(fields))
	}
	// Starting a match tells everyone in the room (operation 62).
	first.Send(0xd1, gs.S("17"), gs.L(game.Strs(roomID, "1")...))
	first.Expect(0xd1, gs.S("38"), gs.L(gs.S("17"), gs.L(gs.S(roomID))))
	var matchID string
	for _, c := range []*lobbytest.Client{first, second} {
		fields := receive(t, c)
		if !fields[0].Is("62") || !fields[1].Items[0].Is(roomID) {
			t.Fatalf("match start %s", lobbytest.Show(fields))
		}
		matchID = fields[1].Items[1].Text
	}
	// Retail run 8: both players report 44; the owner then sends results
	// (30) and the round end (45). Neither closes the connection.
	second.Send(0xd1, gs.S("44"), gs.L(gs.S(roomID)))
	first.Send(0xd1, gs.S("30"), gs.L(gs.S(matchID), gs.S("0"),
		versus("FirstFixture", "1", "2", "1", "40", "9", "300", "1", "0"),
		versus("SecondFixture", "-1", "1", "2", "30", "5", "300", "0", "0")))
	first.Expect(0xd1, gs.S("38"), gs.L(gs.S("30"), gs.L(gs.S(matchID))))
	first.Send(0xd1, gs.S("45"), gs.L(gs.S(roomID)))
	first.Expect(0xd1, gs.S("38"), gs.L(gs.S("45"), gs.L(game.Strs(roomID, "1")...)))
	// The round end records the match: both players get their thirteen
	// totals (operation 71). A Friendly win adds no SCORE.
	for _, c := range []*lobbytest.Client{first, second} {
		c.Expect(0xd1, gs.S("71"), gs.L(gs.S(matchID), gs.S("38"), gs.L(
			gs.L(gs.S("FirstFixture"), gs.L(game.Strs("0", "2", "1", "40", "9", "22", "0", "0", "1", "1", "0", "1", "300")...)),
			gs.L(gs.S("SecondFixture"), gs.L(game.Strs("0", "1", "2", "30", "5", "16", "0", "0", "1", "0", "1", "0", "300")...)))))
	}
	second.SendEmpty(0x3a)
	second.Expect(0x3a)
	// Leaving the room returns the guest to the lobby group: operation 51
	// removes it from the room, operation 50 files it under the lobby again.
	second.Send(0xd1, gs.S("8"), gs.L(gs.S(roomID)))
	second.Expect(0xd1, gs.S("38"), gs.L(gs.S("8"), gs.L(gs.S(roomID))))
	first.Expect(0xd1, gs.S("51"), gs.L(game.Strs("SecondFixture", roomID)...))
	if fields := receive(t, first); !gs.EqualValues(fields[1].Items[:3], game.Strs("SecondFixture", "0", "1")) {
		t.Fatalf("member %s", lobbytest.Show(fields))
	}
	// Leaving the parent tells the remaining player.
	second.Send(0xd1, gs.S("8"), gs.L(gs.S("1")))
	second.Expect(0xd1, gs.S("38"), gs.L(gs.S("8"), gs.L(gs.S("1"))))
	first.Expect(0xd1, gs.S("51"), gs.L(game.Strs("SecondFixture", "1")...))
}
