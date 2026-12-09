package rod_test

// Ports tests/test_rod_rooms.py RodLifecycleTests and the socket test of
// tests/test_rod_profile.py through the assembled title (titletest).

import (
	"bytes"
	"context"
	"encoding/binary"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/rod"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/xiii"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/gsconnect"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/servicetest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/titletest"
)

const (
	clientIP = "127.0.0.1"
	password = "fixture-only"
)

var sdk = gs.S(rod.Info.SDKVersion)

type player struct {
	*servicetest.Client
	name string
	wait *servicetest.Client
	info []byte
}

func receive(t *testing.T, c *servicetest.Client, want ...gs.Value) []gs.Value {
	t.Helper()
	h, fields := c.Receive()
	require.Equal(t, 0xd1, h.MessageType, "message type for %s", servicetest.Show(fields))
	titletest.RequireValues(t, want, fields)
	return fields
}

func event(t *testing.T, c *servicetest.Client) []gs.Value {
	t.Helper()
	h, fields := c.Receive()
	require.Equal(t, 0xd1, h.MessageType, "event %s", servicetest.Show(fields))
	require.Len(t, fields, 2, "event %s", servicetest.Show(fields))
	require.True(t, fields[1].IsList(), "event %s", servicetest.Show(fields))
	return fields
}

func heartbeat(t *testing.T, c *servicetest.Client) {
	t.Helper()
	c.SendEmpty(0x3a)
	c.Expect(0x3a)
}

// operationReply skips asynchronous room and player notices.
func operationReply(t *testing.T, c *servicetest.Client) []gs.Value {
	t.Helper()
	for range 30 {
		fields := event(t, c)
		switch fields[0].Text {
		case "50", "51", "53", "55", "66":
			continue
		}
		return fields
	}
	require.FailNow(t, "no operation reply after room/player notices")
	return nil
}

func ok(subtype string, values ...gs.Value) []gs.Value {
	return []gs.Value{gs.S("38"), gs.L(append([]gs.Value{gs.S(subtype)}, values...)...)}
}

func failed(subtype string, values ...gs.Value) []gs.Value {
	return []gs.Value{gs.S("39"), gs.L(gs.S(subtype), gs.L(values...))}
}

func join(rid, password string) []gs.Value {
	return []gs.Value{gs.S("24"), gs.L(game.Strs(rid, password, "448", "0", "1.0")...)}
}

func parentRecord(players string) gs.Value {
	parent, _ := newCodec().ParentLobby(0)
	parent[13] = gs.S(players)
	return gs.L(parent...)
}

func catalog(records ...gs.Value) []gs.Value {
	return []gs.Value{gs.S("53"), gs.L(gs.S("1"), gs.S("256"), gs.L(gs.S("0")), gs.L(records...))}
}

// enterLobby signs in a wait-module session, fetches the lobby server address,
// logs in to it and joins the parent lobby (lobby_login before player data).
func enterLobby(t *testing.T, h *titletest.Harness, name string) *player {
	t.Helper()
	h.CreateAccount(name, password)
	wait := h.WaitLogin(clientIP, name)
	wait.Send(0xd1, gs.S("3"), gs.L(gs.S("1")))
	receive(t, wait, ok("3", gs.L(game.Strs("1", servicetest.WaitHost, "30000")...))...)
	c := h.Connect(clientIP, servicetest.WaitPort)
	c.Handshake()
	c.Send(0xd2, game.Strs(name, "1", "192.0.2.100", "0.0.0.0", "0")...)
	c.Expect(0x26, gs.S("210"), gs.L(gs.S("1")))
	c.Send(0xd1, gs.S("23"), gs.L(game.Strs("1", "", "448")...))
	receive(t, c, ok("23", gs.L(game.Strs("1", "")...))...)
	listing := event(t, c)
	require.True(t, listing[0].Is("53") && listing[1].Items[2].Items[9].Is(rod.Info.Product),
		"parent listing %s", servicetest.Show(listing))
	// Existing members, then the self event, in server order.
	for {
		e := event(t, c)
		require.True(t, e[0].Is("50"), "member event %s", servicetest.Show(e))
		if e[1].Items[0].Is(name) {
			break
		}
	}
	return &player{Client: c, name: name, wait: wait}
}

func lobbyLogin(t *testing.T, h *titletest.Harness, name string) *player {
	t.Helper()
	p := enterLobby(t, h, name)
	p.info = defaultPlayerInfo()
	p.Send(0xd1, gs.S("42"), gs.L(gs.B(p.info)))
	receive(t, p.Client, ok("42")...)
	return p
}

// syncBuffer collects router logs written from server goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// --- tests/test_rod_profile.py RodSocketTests ---

func TestSharedAccountIsolatedHandoffDirectoryAndProductCatalog(t *testing.T) {
	store := storage.NewMemory()
	xh := titletest.New(t, xiii.Definition(), store)
	rh := titletest.New(t, rod.Definition(), store)
	require.Equal(t,
		"routerip0=127.0.0.1\r\nrouterport0=30040\r\nrouterlauncherport0=30041\r\nnatserverip0=127.0.0.1\r\nnatserverport0=30042\r\n",
		string(gsconnect.Body(rh.RT.Info, "127.0.0.1", 30040, 30041, "127.0.0.1", 30042, 0)), "bootstrap")
	connect := func(h *titletest.Harness) *servicetest.Client {
		c := h.Connect(clientIP, servicetest.WaitPort)
		c.Handshake()
		return c
	}
	x := connect(xh)
	x.SendEncrypted(1, game.Strs("1.0", "SharedFixture", password, "", "", "", "")...)
	x.Expect(0x26, gs.B([]byte{1}))
	r := connect(rh)
	r.SendEncrypted(0x66, gs.S("SharedFixture"), gs.S(password), sdk, gs.B([]byte{1}))
	r.Expect(0x26, gs.B([]byte{0x66}))
	r.SendEmpty(0x5d)
	port := make([]byte, 4)
	binary.LittleEndian.PutUint32(port, servicetest.WaitPort)
	r.Expect(0x26, gs.B([]byte{0x5d}), gs.L(gs.S(servicetest.WaitHost), gs.B(port)))
	// The handoff belongs to the 187 runtime.
	wrong := connect(xh)
	wrong.Send(0x4d, gs.S("SharedFixture"))
	wrong.ExpectClosed()
	wait := connect(rh)
	wait.Send(0x4d, gs.S("SharedFixture"))
	wait.Expect(0x26, gs.B([]byte{0x4d}))
	wait.Send(0xd1, gs.S("21"), gs.L(gs.S(rod.Info.Product)))
	receive(t, wait, gs.S("38"), gs.L(gs.S("21")))
	receive(t, wait, catalog(parentRecord("0"))...)
	heartbeat(t, wait)
	// 109 re-adds the parent, even with no hosted games. There is no
	// synthetic room and no guessed 109-success envelope.
	wait.Send(0xd1, gs.S("109"), gs.L(gs.S(rod.Info.Product)))
	receive(t, wait, catalog(parentRecord("0"))...)
	// A foreign product is rejected at this listener.
	wait.Send(0xd1, gs.S("109"), gs.L(gs.S(xiii.Info.Product)))
	wait.ExpectClosed()
	// XIII still authenticates the shared account afterward.
	x = connect(xh)
	x.SendEncrypted(0x66, gs.S("SharedFixture"), gs.S(password), gs.S(xiii.Info.SDKVersion), gs.B([]byte{1}))
	x.Expect(0x26, gs.B([]byte{0x66}))
}

// --- tests/test_rod_rooms.py RodLifecycleTests ---

func TestAccountErrorsReplyWithoutCreatingOrChangingAccounts(t *testing.T) {
	logs := &syncBuffer{}
	h := newRod(t)
	// Sessions log through the runtime's logger from their first frame.
	h.RT.Log = slog.New(slog.NewTextHandler(logs, nil))
	h.CreateAccount("AuthFixture", password)
	for _, c := range []struct {
		name, password string
		code           byte
	}{{"AbsentFixture", password, 4}, {"AUTHFIXTURE", "wrong-fixture-pw-7c3", 15}} {
		client := h.Connect(clientIP, servicetest.WaitPort)
		client.Handshake()
		client.Sender, client.Receiver = 4, 1 // retail 187's account-message route
		client.SendEncrypted(0x66, gs.S(c.name), gs.S(c.password), sdk, gs.B([]byte{1}))
		header := client.Expect(0x27, gs.B([]byte{0x66}), gs.L(gs.B([]byte{c.code, 0, 0, 0})))
		require.Equal(t, 1, header.Sender, "route %+v", header)
		require.Equal(t, 4, header.Receiver, "route %+v", header)
		client.ExpectClosed()
		out := logs.String()
		// The rejection names the attempted account, never the password.
		require.Contains(t, out, "user="+c.name, "attempted account not logged")
		require.NotContains(t, out, c.password, "password logged")
	}
	ctx := context.Background()
	_, found, err := h.Store.FindAccount(ctx, "AbsentFixture")
	require.NoError(t, err)
	require.False(t, found, "rejected login created an account")
	duplicate := h.Connect(clientIP, servicetest.WaitPort)
	duplicate.Handshake()
	duplicate.SendEncrypted(1, game.Strs("1.0", "AUTHFIXTURE", "replacement", "", "", "", "")...)
	duplicate.Expect(0x27, gs.B([]byte{1}), gs.L(gs.B([]byte{1, 0, 0, 0})))
	valid, _ := h.Store.VerifyAccount(ctx, "authfixture", password)
	require.True(t, valid, "original password lost")
	replaced, _ := h.Store.VerifyAccount(ctx, "authfixture", "replacement")
	require.False(t, replaced, "duplicate replaced the account")
	// A rejected attempt neither authenticates nor grants a wait handoff.
	wrongWait := h.Connect(clientIP, servicetest.WaitPort)
	wrongWait.Handshake()
	wrongWait.Send(0x4d, gs.S("AbsentFixture"))
	wrongWait.ExpectClosed()
	signIn := h.Connect(clientIP, servicetest.WaitPort)
	signIn.Handshake()
	signIn.SendEncrypted(0x66, gs.S("AUTHFIXTURE"), gs.S(password), sdk, gs.B([]byte{1}))
	signIn.Expect(0x26, gs.B([]byte{0x66}))
}

func TestNewsKeepsWaitAndLobbyConnectionsUsable(t *testing.T) {
	h := newRod(t)
	p := lobbyLogin(t, h, "NewsFixture")
	for _, language := range []string{"en", "fr", "es"} {
		p.wait.Send(0xde, gs.S(language))
		p.wait.Expect(0x26, gs.B([]byte{0xde}), gs.L(game.Strs(rod.Info.News[0], rod.Info.News[1])...))
		heartbeat(t, p.wait)
		heartbeat(t, p.Client)
	}
	// Opening News must not discard the authenticated directory session.
	p.wait.Send(0xd1, gs.S("109"), gs.L(gs.S(rod.Info.Product)))
	// The signed-in player is still in the parent lobby.
	receive(t, p.wait, catalog(parentRecord("1"))...)
}

func createRoom(t *testing.T, p *player, values []gs.Value) string {
	t.Helper()
	p.Send(0xd1, gs.S("12"), gs.L(values...))
	reply := operationReply(t, p.Client)
	require.True(t, gs.EqualValues(reply[:1], game.Strs("38")) && reply[1].Items[0].Is("12"),
		"create reply %s", servicetest.Show(reply))
	return reply[1].Items[1].Items[0].Text
}

func expectSelfAndRoom(t *testing.T, p *player, count string) {
	t.Helper()
	own := event(t, p.Client)
	require.True(t, own[0].Is("50") && own[1].Items[0].Is(p.name), "own %s", servicetest.Show(own))
	room := event(t, p.Client)
	require.True(t, room[0].Is("53") && room[1].Items[2].Items[13].Is(count), "room %s", servicetest.Show(room))
}

func TestFullRoomRejectsExtraJoinPreservesOwnerSlotAndAllowsRetry(t *testing.T) {
	h := newRod(t)
	host := lobbyLogin(t, h, "CapacityHost")
	first := lobbyLogin(t, h, "CapacityFirst")
	second := lobbyLogin(t, h, "CapacitySecond")
	values := createFields("", sessionInfo(7777, 2, 1))
	values[4] = gs.S("2")
	rid := createRoom(t, host, values)
	request := join(rid, "")
	// Both joiners race for the single non-owner slot before the owner
	// self-joins. Account names differ but all share one observed IP.
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, c := range []*player{first, second} {
		wg.Go(func() { errs[i] = c.TrySend(0xd1, request...) })
	}
	wg.Wait()
	require.NoError(t, errs[0], "first join")
	require.NoError(t, errs[1], "second join")
	results := [][]gs.Value{operationReply(t, first.Client), operationReply(t, second.Client)}
	accepted, refused := ok("24", gs.L(game.Strs(rid, "")...)), failed("24", game.Strs("7", rid, "")...)
	winner, loser := first, second
	switch {
	case gs.EqualValues(results[0], accepted) && gs.EqualValues(results[1], refused):
	case gs.EqualValues(results[1], accepted) && gs.EqualValues(results[0], refused):
		winner, loser = second, first
	default:
		require.FailNow(t, "one join accepted and one refused", "results %s %s",
			servicetest.Show(results[0]), servicetest.Show(results[1]))
	}
	heartbeat(t, loser.Client)
	// A full room still admits its reserved owner and an existing member's
	// retry; neither adds an extra occupied slot.
	for _, p := range []*player{host, winner} {
		p.Send(0xd1, request...)
		titletest.RequireValues(t, accepted, operationReply(t, p.Client), "join")
		expectSelfAndRoom(t, p, "2")
	}
	loser.Send(0xd1, request...)
	titletest.RequireValues(t, refused, operationReply(t, loser.Client), "join")
	// Leaving releases the slot immediately, without dropping the refused
	// client's sign-in or parent-lobby connection.
	winner.Send(0xd1, gs.S("8"), gs.L(gs.S(rid)))
	titletest.RequireValues(t, ok("8", gs.L(gs.S(rid))), operationReply(t, winner.Client), "leave")
	loser.Send(0xd1, request...)
	titletest.RequireValues(t, accepted, operationReply(t, loser.Client), "retry")
	expectSelfAndRoom(t, loser, "2")
}

// TestOwnerKickRemovesTheGuestAndKeepsTheRoom: operation 10 [room, player, text] is the owner's
// kick (0x0041ecd0, sent when a guest drops out of the session); the reply is [room, player]
// (0x00376330). An unsupported 10 used to close the owner's connection and remove the room.
func TestOwnerKickRemovesTheGuestAndKeepsTheRoom(t *testing.T) {
	h := newRod(t)
	host := lobbyLogin(t, h, "KickHost")
	guest := lobbyLogin(t, h, "KickGuest")
	values := createFields("", sessionInfo(7777, 2, 1))
	values[4] = gs.S("2")
	rid := createRoom(t, host, values)
	accepted := ok("24", gs.L(game.Strs(rid, "")...))
	host.Send(0xd1, join(rid, "")...)
	titletest.RequireValues(t, accepted, operationReply(t, host.Client), "owner join")
	expectSelfAndRoom(t, host, "1")
	guest.Send(0xd1, join(rid, "")...)
	titletest.RequireValues(t, accepted, operationReply(t, guest.Client), "guest join")
	expectSelfAndRoom(t, guest, "2")
	// Only the owner may kick, and not itself.
	guest.Send(0xd1, gs.S("10"), gs.L(game.Strs(rid, "KickHost", "")...))
	titletest.RequireValues(t, failed("10", game.Strs("1", rid, "KickHost")...), operationReply(t, guest.Client), "guest kick")
	host.Send(0xd1, gs.S("10"), gs.L(game.Strs(rid, "kickhost", "")...))
	titletest.RequireValues(t, failed("10", game.Strs("1", rid, "kickhost")...), operationReply(t, host.Client), "self kick")
	host.Send(0xd1, gs.S("10"), gs.L(game.Strs(rid, "kickguest", "")...))
	titletest.RequireValues(t, ok("10", gs.L(game.Strs(rid, "kickguest")...)), operationReply(t, host.Client), "kick")
	// The guest is told it left (187 clears its negative group on its own 51) and the slot is free.
	for {
		e := event(t, guest.Client)
		if e[0].Is("51") && e[1].Items[0].Is("KickGuest") {
			break
		}
	}
	heartbeat(t, host.Client)
	// A player already gone counts as kicked.
	host.Send(0xd1, gs.S("10"), gs.L(game.Strs(rid, "KickGuest", "")...))
	titletest.RequireValues(t, ok("10", gs.L(game.Strs(rid, "KickGuest")...)), operationReply(t, host.Client), "repeat kick")
	guest.Send(0xd1, join(rid, "")...)
	titletest.RequireValues(t, accepted, operationReply(t, guest.Client), "rejoin")
}

func TestRefusedSwitchToFullRoomPreservesCurrentHostedRoom(t *testing.T) {
	h := newRod(t)
	target := lobbyLogin(t, h, "SwitchTarget")
	owner := lobbyLogin(t, h, "SwitchOwner")
	onePlayerRoom := func(p *player) string {
		values := createFields("", sessionInfo(7777, 1, 1))
		values[4] = gs.S("1")
		rid := createRoom(t, p, values)
		p.Send(0xd1, join(rid, "")...)
		titletest.RequireValues(t, ok("24", gs.L(game.Strs(rid, "")...)), operationReply(t, p.Client), "self join")
		return rid
	}
	targetID := onePlayerRoom(target)
	sourceID := onePlayerRoom(owner)
	owner.Send(0xd1, join(targetID, "")...)
	titletest.RequireValues(t, failed("24", game.Strs("7", targetID, "")...), operationReply(t, owner.Client), "switch")
	// Refusal must occur before unbinding or removing the owner's current
	// room, or discarding its existing joined-room membership.
	owner.Send(0xd1, gs.S("31"), gs.L(gs.S(sourceID), gs.S("64"), gs.B(sessionInfo(7777, 1, 2))))
	titletest.RequireValues(t, ok("31", gs.L(gs.S(sourceID))), operationReply(t, owner.Client), "update")
	owner.Send(0xd1, gs.S("42"), gs.L(gs.B(owner.info)))
	titletest.RequireValues(t, ok("42"), operationReply(t, owner.Client), "player info")
	owner.wait.Send(0xd1, gs.S("109"), gs.L(gs.S(rod.Info.Product)))
	listing := event(t, owner.wait)
	ids := map[string]bool{}
	for _, record := range listing[1].Items[3].Items {
		ids[record.Items[2].Text] = true
	}
	require.Equal(t, map[string]bool{"1": true, sourceID: true, targetID: true}, ids, "catalog")
}

func TestTwoPlayersProtectedRoomRefreshNextRoundAndHostExit(t *testing.T) {
	h := newRod(t)
	host := lobbyLogin(t, h, "HostFixture")
	guest := lobbyLogin(t, h, "GuestFixture")
	// Guest publication is delivered to the existing host.
	e := event(t, host.Client)
	require.True(t, e[0].Is("50") && e[1].Items[0].Is(guest.name), "publication %s", servicetest.Show(e))
	require.Equal(t, guest.info, e[1].Items[5].Bytes, "publication %s", servicetest.Show(e))
	host.Send(0xd1, gs.S("12"), gs.L(createFields("fixture", nil)...))
	reply := event(t, host.Client)
	require.True(t, reply[0].Is("38") && reply[1].Items[0].Is("12"), "create %s", servicetest.Show(reply))
	rid := reply[1].Items[1].Items[0].Text
	require.True(t, strings.HasPrefix(rid, "-"), "room ID %s", rid)
	// Both clients receive the created room, then the guest learns its owner.
	for _, p := range []*player{host, guest} {
		e := event(t, p.Client)
		record := e[1].Items[3].Items[0].Items
		require.True(t, e[0].Is("53") && record[2].Is(rid) && record[5].Is("1"), // native password-prompt predicate
			"listing %s", servicetest.Show(e))
	}
	e = event(t, guest.Client)
	require.True(t, e[0].Is("50"), "owner %s", servicetest.Show(e))
	titletest.RequireValues(t, game.Strs(host.name, "0", rid), e[1].Items[:3], "owner")
	// The creator self-joins after its operation-12 reply.
	host.Send(0xd1, join(rid, "fixture")...)
	receive(t, host.Client, ok("24", gs.L(game.Strs(rid, "")...))...)
	e = event(t, host.Client)
	require.True(t, e[0].Is("50") && e[1].Items[0].Is(host.name) && e[1].Items[2].Is(rid), "own %s", servicetest.Show(e))
	e = event(t, host.Client)
	require.True(t, e[0].Is("53") && e[1].Items[0].Is(rid) && e[1].Items[1].Is("64") && e[1].Items[2].Items[13].Is("1"),
		"room %s", servicetest.Show(e))
	// Wrong passwords fail without closing the signed-in connection.
	guest.Send(0xd1, join(rid, "wrong")...)
	receive(t, guest.Client, failed("24", game.Strs("11", rid, "")...)...)
	heartbeat(t, guest.Client)
	guest.Send(0xd1, join(rid, "fixture")...)
	receive(t, guest.Client, ok("24", gs.L(game.Strs(rid, "")...))...)
	e = event(t, guest.Client)
	require.True(t, e[0].Is("50") && e[1].Items[0].Is(guest.name) && e[1].Items[2].Is(rid), "own %s", servicetest.Show(e))
	e = event(t, guest.Client)
	require.True(t, e[0].Is("53") && e[1].Items[2].Items[13].Is("2"), "room %s", servicetest.Show(e))
	// The parent directory already delivered the owner; the native join
	// callback opens those cached peers. Do not add the owner twice.
	e = event(t, host.Client)
	require.True(t, e[0].Is("50") && e[1].Items[0].Is(guest.name) && e[1].Items[2].Is(rid), "joined %s", servicetest.Show(e))
	// Player info completion must not invent a GAME_STARTED endpoint.
	for _, p := range []*player{host, guest} {
		p.Send(0xd1, gs.S("42"), gs.L(gs.B(p.info)))
		receive(t, p.Client, ok("42")...)
		heartbeat(t, p.Client)
	}
	// A changed player record updates the existing peer, without a second
	// member-joined event (the native join callback adds peers).
	host.info = append([]byte{1}, host.info[1:]...)
	host.Send(0xd1, gs.S("42"), gs.L(gs.B(host.info)))
	receive(t, host.Client, ok("42")...)
	receive(t, guest.Client, gs.S("66"), gs.L(gs.S(host.name), gs.B(host.info)))
	// The product catalog goes through the wait channel.
	guest.wait.Send(0xd1, gs.S("109"), gs.L(gs.S(rod.Info.Product)))
	records := event(t, guest.wait)[1].Items[3].Items
	require.Len(t, records, 2, "catalog %s", servicetest.Show(records))
	require.True(t, records[0].Items[2].Is("1") && records[1].Items[2].Is(rid) &&
		records[1].Items[9].Is(rod.Info.Product) && records[1].Items[13].Is("2"), "catalog %s", servicetest.Show(records))
	// Catalog refresh retains member state; replaying joins here would
	// duplicate the game's in-room peers.
	heartbeat(t, guest.wait)
	// Update the opaque settings for the next race and push to both clients.
	next := sessionInfo(8888, 4, 2)
	host.Send(0xd1, gs.S("31"), gs.L(gs.S(rid), gs.S("64"), gs.B(next)))
	receive(t, host.Client, ok("31", gs.L(gs.S(rid)))...)
	for _, p := range []*player{host, guest} {
		e := event(t, p.Client)
		require.True(t, e[0].Is("53") && e[1].Items[0].Is(rid) && e[1].Items[1].Is("64"), "settings %s", servicetest.Show(e))
		require.Equal(t, next, e[1].Items[2].Items[10].Bytes, "settings %s", servicetest.Show(e))
	}
	// Start and finish a match twice on the same room and GS connections.
	for _, match := range []string{"1", "2"} {
		// 0x0041ef10 -> 15, whose callback sends 33 with empty data, zero
		// port and empty address. It awaits both completions.
		host.Send(0xd1, gs.S("15"), gs.L(gs.S(rid)))
		receive(t, host.Client, ok("15", gs.L(gs.S(rid)))...)
		host.Send(0xd1, gs.S("33"), gs.L(gs.S(rid), gs.B(nil), gs.S("0"), gs.S("")))
		receive(t, host.Client, ok("33", gs.L(gs.S(rid)))...)
		for _, p := range []*player{host, guest} {
			e := event(t, p.Client)
			require.True(t, e[0].Is("53"), "endpoint refresh %s", servicetest.Show(e))
		}
		host.Send(0xd1, gs.S("17"), gs.L(game.Strs(rid, "0", "0")...))
		receive(t, host.Client, ok("17", gs.L(gs.S(rid)))...)
		for _, p := range []*player{host, guest} {
			e := event(t, p.Client)
			require.True(t, e[0].Is("53"), "start refresh %s", servicetest.Show(e))
			receive(t, p.Client, gs.S("62"), gs.L(gs.S(rid), gs.S(match)))
		}
		for _, subtype := range []string{"34", "44", "70"} {
			guest.Send(0xd1, gs.S(subtype), gs.L(gs.S(rid)))
			heartbeat(t, guest.Client)
		}
		host.Send(0xd1, gs.S("45"), gs.L(gs.S(rid)))
		receive(t, host.Client, ok("45", gs.L(gs.S(rid)))...)
	}
	// A guest leaves, refreshes and rejoins without signing in again.
	guest.Send(0xd1, gs.S("8"), gs.L(gs.S(rid)))
	receive(t, guest.Client, ok("8", gs.L(gs.S(rid)))...)
	receive(t, guest.Client, gs.S("51"), gs.L(gs.S(guest.name), gs.S(rid)))
	e = event(t, guest.Client)
	require.True(t, e[0].Is("50") && e[1].Items[0].Is(guest.name) && e[1].Items[2].Is("1"), "back in parent %s", servicetest.Show(e))
	receive(t, host.Client, gs.S("51"), gs.L(gs.S(guest.name), gs.S(rid)))
	e = event(t, host.Client)
	require.True(t, e[0].Is("50") && e[1].Items[2].Is("1"), "guest in parent %s", servicetest.Show(e))
	guest.Send(0xd1, gs.S("9"), gs.L(game.Strs("1", "448")...))
	e = event(t, guest.Client)
	children := e[1].Items[3].Items
	require.Len(t, children, 1, "refresh %s", servicetest.Show(e))
	require.True(t, children[0].Items[2].Is(rid), "refresh %s", servicetest.Show(e))
	heartbeat(t, guest.Client)
	guest.Send(0xd1, join(rid, "fixture")...)
	receive(t, guest.Client, ok("24", gs.L(game.Strs(rid, "")...))...)
	event(t, guest.Client) // self room member
	event(t, guest.Client) // room info
	event(t, host.Client)  // guest member
	// An owner disconnect removes its room and retains the guest's login.
	host.Close()
	var events [][]gs.Value
	var shown []string
	for range 4 {
		e := event(t, guest.Client)
		events = append(events, e)
		shown = append(shown, servicetest.Show(e))
	}
	has := func(match func([]gs.Value) bool) bool {
		for _, e := range events {
			if match(e) {
				return true
			}
		}
		return false
	}
	exitEvents := strings.Join(shown, " ")
	require.True(t, has(func(e []gs.Value) bool { return gs.EqualValues(e, []gs.Value{gs.S("55"), gs.L(gs.S(rid))}) }),
		"room removal missing from owner exit events %s", exitEvents)
	require.True(t, has(func(e []gs.Value) bool {
		return gs.EqualValues(e, []gs.Value{gs.S("51"), gs.L(gs.S(guest.name), gs.S(rid))})
	}), "guest room departure missing from owner exit events %s", exitEvents)
	require.True(t, has(func(e []gs.Value) bool {
		return e[0].Is("50") && e[1].Items[0].Is(guest.name) && e[1].Items[2].Is("1")
	}), "guest parent membership missing from owner exit events %s", exitEvents)
	require.True(t, has(func(e []gs.Value) bool { return e[0].Is("51") && e[1].Items[0].Is(host.name) }),
		"host departure missing from owner exit events %s", exitEvents)
	heartbeat(t, guest.Client)
	guest.wait.Send(0xd1, gs.S("109"), gs.L(gs.S(rod.Info.Product)))
	records = event(t, guest.wait)[1].Items[3].Items
	require.Len(t, records, 1, "catalog %s", servicetest.Show(records))
	require.True(t, records[0].Items[2].Is("1"), "catalog %s", servicetest.Show(records))
	heartbeat(t, guest.wait)
}

func TestOversizedRoomPlayerDataIsNeverSentToTheOtherClient(t *testing.T) {
	h := newRod(t)
	host := lobbyLogin(t, h, "HostFixture")
	guest := lobbyLogin(t, h, "GuestFixture")
	event(t, host.Client) // guest's valid initial publication
	host.Send(0xd1, gs.S("12"), gs.L(createFields("", nil)...))
	rid := event(t, host.Client)[1].Items[1].Items[0].Text
	event(t, host.Client)  // creator listing
	event(t, guest.Client) // room listing
	event(t, guest.Client) // owner member
	guest.Send(0xd1, join(rid, "")...)
	event(t, guest.Client) // join success
	event(t, guest.Client) // self room member
	event(t, guest.Client) // room info
	event(t, host.Client)  // guest member
	guest.Send(0xd1, gs.S("42"), gs.L(gs.B(make([]byte, 13))))
	guest.ExpectClosed()
	// Only departure follows; no oversized operation-50/66 publication.
	receive(t, host.Client, gs.S("51"), gs.L(gs.S(guest.name), gs.S(rid)))
	heartbeat(t, host.Client)
}

func TestProductCatalogIsNotEnabledForXIII(t *testing.T) {
	h := titletest.New(t, xiii.Definition(), nil)
	h.CreateAccount("OtherFixture", password)
	wait := h.WaitLogin(clientIP, "OtherFixture")
	wait.Send(0xd1, gs.S("109"), gs.L(gs.S(xiii.Info.Product)))
	wait.ExpectClosed()
}

// rod.py group_refresh raises ValueError for an unsupported refresh (a third
// value or a non-numeric mask), closing the connection.
func TestUnsupportedGroupRefreshClosesTheConnection(t *testing.T) {
	h := newRod(t)
	p := lobbyLogin(t, h, "RefreshFixture")
	p.Send(0xd1, gs.S("9"), gs.L(game.Strs("1", "448", "extra")...))
	p.ExpectClosed()
}
