package bia_test

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/bia"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/servicetest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/titletest"
)

// harness assembles BiA exactly as the server does.
func harness(t *testing.T) *titletest.Harness {
	t.Helper()
	h, _ := newTitle(t)
	return h
}

func parent(t *testing.T, h *titletest.Harness, players int) gs.Value {
	t.Helper()
	record, err := h.Title.Lobby.Codec().ParentLobby(players)
	require.NoError(t, err)
	return gs.L(record...)
}

func TestStaticSignInSequenceReachesTheParentLobby(t *testing.T) {
	h := harness(t)
	const ip, user = "192.0.2.5", "SharedFixture"
	sdk := bia.Info.SDKVersion
	// Account creation (0x004f0dc0): SDK version, username, password and
	// four empty strings.
	creator := h.Connect(ip, servicetest.WaitPort)
	creator.Handshake()
	creator.SendEncrypted(1, game.Strs(sdk, user, "fixture-only", "", "", "", "")...)
	creator.Expect(0x26, gs.B([]byte{1}))
	// 0x004f07b0: username, password, SDK version, one-byte binary.
	login := h.Connect(ip, servicetest.WaitPort)
	login.Handshake()
	login.SendEncrypted(0x66, gs.S(user), gs.S("fixture-only"), gs.S(sdk), gs.B([]byte{1}))
	login.Expect(0x26, gs.B([]byte{0x66}))
	login.SendEmpty(0x5d)
	port := binary.LittleEndian.AppendUint32(nil, servicetest.WaitPort)
	login.Expect(0x26, gs.B([]byte{0x5d}), gs.L(gs.S(servicetest.WaitHost), gs.B(port)))
	wait := h.Connect(ip, servicetest.WaitPort)
	wait.Handshake()
	wait.Send(0x4d, gs.S(user))
	wait.Expect(0x26, gs.B([]byte{0x4d}))
	wait.Send(0xd1, gs.S("21"), gs.L(gs.S(bia.Info.Product)))
	wait.Expect(0xd1, gs.S("38"), gs.L(gs.S("21")))
	wait.Expect(0xd1, gs.S("53"), gs.L(gs.S("1"), gs.S("256"), gs.L(gs.S("0")), gs.L(parent(t, h, 0))))
	// Friends login 0x004f2780 sends two 4-byte binaries.
	wait.Send(0x4e, gs.B(make([]byte, 4)), gs.B(make([]byte, 4)))
	wait.Expect(0x26, gs.B([]byte{0x4e}))
	wait.SendEmpty(0x54)
	wait.Expect(0x26, gs.B([]byte{0x54}))
	wait.Send(0x13, gs.S(user))
	header, fields := wait.Receive()
	require.Equal(t, 0x26, header.MessageType, "player info %s", servicetest.Show(fields))
	require.Len(t, fields, 2, "player info %s", servicetest.Show(fields))
	titletest.RequireValue(t, gs.B([]byte{0x13}), fields[0], "player info")
	require.Len(t, fields[1].Items, 7, "player info %s", servicetest.Show(fields))
	require.True(t, fields[1].Items[0].Is(user), "player info %s", servicetest.Show(fields))
	wait.Send(0xde, gs.S("de"))
	wait.Expect(0x26, gs.B([]byte{0xde}), gs.L(game.Strs(bia.Info.News[0], bia.Info.News[1])...))
	// A password change (0x004f0c40) is declined, not stored, and the wait
	// connection stays open.
	wait.SendEncrypted(0x62, game.Strs("", "new-fixture", user, "", "", "")...)
	wait.Expect(0x27, gs.B([]byte{0x62}))
	// Ladder initialization: lookup, select and proxy login.
	wait.Send(0xcc, gs.S("1"), gs.L(game.Strs("ladderquery", "0", "0")...))
	wait.Expect(0xcc, gs.S("38"), gs.L(gs.S("1"), gs.L(gs.S("ladderquery"), gs.S("0"), gs.S("0"),
		gs.L(gs.L(game.Strs("1", servicetest.WaitHost, "30000")...)))))
	wait.Send(0xcc, gs.S("2"), gs.L(gs.S("1")))
	wait.Expect(0xcc, gs.S("38"), gs.L(gs.S("2"), gs.L(gs.S("1"))))
	proxyLogin := h.Connect(ip, servicetest.WaitPort)
	proxyLogin.Sender, proxyLogin.Receiver = 8, 11
	proxyLogin.Send(0x66, gs.S(user), gs.S(sdk))
	proxyLogin.Expect(0x26, gs.B([]byte{0x66}), gs.L())
	proxyLogin.SendEmpty(0x5d)
	_, fields = proxyLogin.Receive()
	ranking := h.Connect(ip, servicetest.WaitPort)
	ranking.Sender, ranking.Receiver = 8, 11
	ranking.Send(0x4d, fields[1].Items[0])
	ranking.Expect(0x26, gs.B([]byte{0x4d}), gs.L())
	ranking.Send(0xcc, gs.S("1281"), gs.S("7"), gs.L(biaQuery("41", "3", nil)...))
	ranking.Expect(0xcc, gs.S("1281"), gs.S("7"), gs.L(gs.S("38"), gs.L(gs.S("1"), gs.L(gs.S("41"), gs.S("0"), gs.L(), gs.L()))))
	// Lobby address (0x005075e0, operation 3) and the five-field lobby login
	// (0x00507230).
	wait.Send(0xd1, gs.S("3"), gs.L(gs.S("1")))
	wait.Expect(0xd1, gs.S("38"), gs.L(gs.S("3"), gs.L(game.Strs("1", servicetest.WaitHost, "30000")...)))
	room := h.Connect(ip, servicetest.WaitPort)
	room.Handshake()
	room.Send(0xd2, game.Strs(user, "1", "192.0.2.5", "0.0.0.0", "0")...)
	room.Expect(0x26, gs.S("210"), gs.L(gs.S("1")))
	room.Send(0xd1, gs.S("23"), gs.L(game.Strs("1", "", "256")...))
	room.Expect(0xd1, gs.S("38"), gs.L(gs.S("23"), gs.L(game.Strs("1", "")...)))
	room.Expect(0xd1, gs.S("53"), gs.L(gs.S("1"), gs.S("256"), parent(t, h, 1), gs.L()))
	// LobbyRcv_MemberJoined (0x0052bf00) sends operation 42 only when it sees
	// the player's own name (retail run 1).
	room.Expect(0xd1, gs.S("50"), gs.L(gs.S(user), gs.S("0"), gs.S("1"), gs.S(ip), gs.S(ip), gs.B(nil), gs.S("0")))
	room.Send(0xd1, gs.S("42"), gs.L(gs.B(span(0, 12))))
	room.Expect(0xd1, gs.S("38"), gs.L(gs.S("42")))
	room.Send(0xd1, gs.S("9"), gs.L(gs.S("1")))
	room.Expect(0xd1, gs.S("53"), gs.L(gs.S("1"), gs.S("256"), parent(t, h, 1), gs.L()))
	// Session info other than 0x50 bytes is refused without inventing a room.
	room.Send(0xd1, gs.S("12"), gs.L(gs.S("1"), gs.S("Fixture"), gs.S(bia.Info.Product), gs.S("5"), gs.S("4"), gs.S("0"),
		gs.B(nil), gs.S(""), gs.S("1.0"), gs.S(sdk), gs.B(nil)))
	room.ExpectClosed()
}

// member signs user in from ip and joins the parent lobby; it returns the
// lobby and wait connections.
func member(t *testing.T, h *titletest.Harness, ip, user, lobbyID string) (*servicetest.Client, *servicetest.Client) {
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
	header, fields := c.Receive()
	require.Equal(t, 0xd1, header.MessageType, "parent record %s", servicetest.Show(fields))
	require.Len(t, fields, 2, "parent record %s", servicetest.Show(fields))
	require.True(t, fields[0].Is("53") && fields[1].Items[0].Is(lobbyID), "parent record %s", servicetest.Show(fields))
	return c, wait
}

func memberEvent(name, group, ip string, info []byte) []gs.Value {
	return []gs.Value{gs.S("50"), gs.L(gs.S(name), gs.S("0"), gs.S(group), gs.S(ip), gs.S(ip), gs.B(info), gs.S("0"))}
}

func receive(t *testing.T, c *servicetest.Client) []gs.Value {
	t.Helper()
	header, fields := c.Receive()
	require.Equal(t, 0xd1, header.MessageType, "lobby event %s", servicetest.Show(fields))
	require.Len(t, fields, 2, "lobby event %s", servicetest.Show(fields))
	require.True(t, fields[1].IsList(), "lobby event %s", servicetest.Show(fields))
	return fields
}

// logBuffer collects JSON log lines written from server goroutines.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// has reports an info line whose fields print as want.
func (b *logBuffer) has(want map[string]string) bool {
	lines := bufio.NewScanner(strings.NewReader(b.String()))
	for lines.Scan() {
		var line map[string]any
		if json.Unmarshal(lines.Bytes(), &line) != nil || line["level"] != "INFO" {
			continue
		}
		match := true
		for k, v := range want {
			if fmt.Sprint(line[k]) != v {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func TestPlayersSeeThemselvesAndEachOtherOnce(t *testing.T) {
	h := harness(t)
	logs := &logBuffer{}
	h.RT.Log = slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	const firstIP, secondIP = "192.0.2.10", "192.0.2.11"
	sdk := bia.Info.SDKVersion
	firstInfo, secondInfo := span(0, 12), span(12, 24)
	first, firstWait := member(t, h, firstIP, "FirstFixture", "1")
	fields := receive(t, first)
	require.True(t, fields[1].Items[0].Is("FirstFixture"), "own member event %s", servicetest.Show(fields))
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
		require.True(t, fields[0].Is("53"), "refresh %s", servicetest.Show(fields))
		require.True(t, fields[1].Items[2].Items[13].Is("2"), "refresh %s", servicetest.Show(fields))
	}
	first.SendEmpty(0x3a)
	first.Expect(0x3a)
	// The first player creates a protected match. The creator also gets the
	// listing (CreateRoomReply waits for it).
	first.Send(0xd1, gs.S("12"), gs.L(biaCreate(create{password: "pw-fixture"})...))
	fields = receive(t, first)
	require.True(t, fields[0].Is("38"), "create reply %s", servicetest.Show(fields))
	require.True(t, fields[1].Items[0].Is("12"), "create reply %s", servicetest.Show(fields))
	result := fields[1].Items[1].Items
	roomID := result[0].Text
	require.Len(t, result, 3, "create result %s", servicetest.Show(result))
	require.True(t, result[2].Is("1"), "create result %s", servicetest.Show(result))
	for _, c := range []*servicetest.Client{first, second} {
		fields := receive(t, c)
		children := fields[1].Items[3].Items
		require.True(t, fields[0].Is("53"), "listing %s", servicetest.Show(fields))
		require.Len(t, children, 1, "listing %s", servicetest.Show(fields))
		require.True(t, children[0].Items[2].Is(roomID), "listing %s", servicetest.Show(fields))
		require.Equal(t, session, children[0].Items[10].Bytes, "listing session info")
	}
	second.Expect(0xd1, memberEvent("FirstFixture", roomID, firstIP, firstInfo)...)
	// 0x0050b490 joins with the room's password.
	first.Send(0xd1, gs.S("24"), gs.L(game.Strs(roomID, "pw-fixture", "0", "128", sdk)...))
	first.Expect(0xd1, gs.S("38"), gs.L(gs.S("24"), gs.L(game.Strs(roomID, "")...)))
	fields = receive(t, first)
	require.True(t, fields[0].Is("53") && fields[1].Items[0].Is(roomID) && fields[1].Items[1].Is("64"),
		"room record %s", servicetest.Show(fields))
	// Retail run 9: the timed refresh (0x40) leaves the rooms out, and
	// JoinLobbyReply's refresh (0x1c0) re-sends the members.
	second.Send(0xd1, gs.S("9"), gs.L(game.Strs("1", "64")...))
	fields = receive(t, second)
	require.True(t, fields[0].Is("53"), "timed refresh %s", servicetest.Show(fields))
	require.Empty(t, fields[1].Items[3].Items, "timed refresh %s", servicetest.Show(fields))
	second.Send(0xd1, gs.S("9"), gs.L(game.Strs("1", "448")...))
	fields = receive(t, second)
	require.Len(t, fields[1].Items[3].Items, 1, "join refresh %s", servicetest.Show(fields))
	require.True(t, fields[1].Items[3].Items[0].Items[2].Is(roomID), "join refresh %s", servicetest.Show(fields))
	second.Expect(0xd1, memberEvent("FirstFixture", roomID, firstIP, firstInfo)...)
	// Joining a friend's game (operation 106 on the wait connection): the
	// friend's lobby, then the room.
	secondWait.Send(0x4e, gs.B(make([]byte, 4)), gs.B(make([]byte, 4)))
	secondWait.Expect(0x26, gs.B([]byte{0x4e}))
	secondWait.Send(0x4b, gs.S("firstfixture"), gs.S("group"), gs.B(make([]byte, 4)))
	secondWait.Expect(0x26, gs.B([]byte{0x4b}), gs.S("FirstFixture"))
	h4a, fields := secondWait.Receive()
	require.Equal(t, 0x4a, h4a.MessageType, "friend record %s", servicetest.Show(fields))
	require.True(t, fields[0].Is("FirstFixture"), "friend record %s", servicetest.Show(fields))
	require.Equal(t, "\x09\x00\x00\x00", string(fields[1].Bytes), "friend record status")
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
	for _, c := range []*servicetest.Client{first, second} {
		fields := receive(t, c)
		group := fields[1].Items[2].Items
		require.True(t, fields[0].Is("53") && fields[1].Items[0].Is(roomID) && fields[1].Items[1].Is("64"),
			"room info %s", servicetest.Show(fields))
		require.True(t, group[2].Is(roomID), "room info %s", servicetest.Show(fields))
		require.Equal(t, next, group[10].Bytes, "room session info")
	}
	// A wrong password is a GSFAIL reply, not a disconnect.
	second.Send(0xd1, gs.S("24"), gs.L(game.Strs(roomID, "Nope-Secret-3", "0", "128", sdk)...))
	second.Expect(0xd1, gs.S("39"), gs.L(gs.S("24"), gs.L(game.Strs("11", roomID, "")...)))
	second.Send(0xd1, gs.S("24"), gs.L(game.Strs(roomID, "pw-fixture", "0", "128", sdk)...))
	second.Expect(0xd1, gs.S("38"), gs.L(gs.S("24"), gs.L(game.Strs(roomID, "")...)))
	fields = receive(t, second)
	require.True(t, fields[0].Is("53") && fields[1].Items[0].Is(roomID), "room record %s", servicetest.Show(fields))
	titletest.RequireValues(t, game.Strs("FirstFixture", "0", roomID), receive(t, second)[1].Items[:3], "member")
	titletest.RequireValues(t, game.Strs("SecondFixture", "0", roomID), receive(t, first)[1].Items[:3], "member")
	// Starting a match tells everyone in the room (operation 62).
	first.Send(0xd1, gs.S("17"), gs.L(game.Strs(roomID, "1")...))
	first.Expect(0xd1, gs.S("38"), gs.L(gs.S("17"), gs.L(gs.S(roomID))))
	var ids []string
	for _, c := range []*servicetest.Client{first, second} {
		fields := receive(t, c)
		require.True(t, fields[0].Is("62") && fields[1].Items[0].Is(roomID), "match start %s", servicetest.Show(fields))
		ids = append(ids, fields[1].Items[1].Text)
	}
	matchID := ids[0]
	require.NotEmpty(t, matchID, "owner's match ID")
	require.Equal(t, matchID, ids[1], "guest's match ID")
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
	for _, c := range []*servicetest.Client{first, second} {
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
	titletest.RequireValues(t, game.Strs("SecondFixture", "0", "1"), receive(t, first)[1].Items[:3], "member")
	// Leaving the parent tells the remaining player.
	second.Send(0xd1, gs.S("8"), gs.L(gs.S("1")))
	second.Expect(0xd1, gs.S("38"), gs.L(gs.S("8"), gs.L(gs.S("1"))))
	first.Expect(0xd1, gs.S("51"), gs.L(game.Strs("SecondFixture", "1")...))
	// Info lines say who did what, from where; room passwords never appear.
	for _, want := range []map[string]string{
		{"msg": "lobby login accepted", "user": "FirstFixture", "ip": firstIP},
		{"msg": "parent lobby joined", "user": "SecondFixture", "ip": secondIP, "lobby": "1"},
		{"msg": "room created", "user": "FirstFixture", "room": roomID, "owner": "FirstFixture", "protected": "true"},
		{"msg": "room join refused", "user": "SecondFixture", "room": roomID, "reason": "wrong-password"},
		{"msg": "room joined", "user": "SecondFixture", "room": roomID, "owner": "FirstFixture"},
		{"msg": "round started", "room": roomID, "match": matchID, "players": "[FirstFixture SecondFixture]"},
		{"msg": "results accepted", "room": roomID, "match": matchID, "players": "[FirstFixture SecondFixture]"},
		{"msg": "match recorded", "room": roomID, "match": matchID, "players": "[FirstFixture SecondFixture]"},
		{"msg": "room left", "user": "SecondFixture", "room": roomID, "reason": "left"},
		{"msg": "parent lobby left", "user": "SecondFixture", "lobby": "1", "reason": "left"},
	} {
		require.Eventually(t, func() bool { return logs.has(want) }, 2*time.Second, 5*time.Millisecond,
			"no log line %v in\n%s", want, logs.String())
	}
	for _, secret := range []string{"pw-fixture", "Nope-Secret-3", "fixture-only"} {
		require.NotContains(t, logs.String(), secret, "password logged")
	}
}
