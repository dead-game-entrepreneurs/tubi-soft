package friends_test

// Service-level tests for the wait module's friends service. The friends
// scenarios of internal/games/r6, bia and eib lobby_test.go are re-expressed
// against the service with a fake lobby (parent-lobby members and
// lobby.MemberChanged events are driven by the test).

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/friends"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/servicetest"
)

const (
	product  = "FIXTUREPS2"
	password = "fixture-only"
	hostIP   = "192.0.2.10"
	guestIP  = "192.0.2.11"
	// messageTime is the harness clock (2026-12-08 12:00:00 UTC) as
	// 0x003fef10 parses it: year-1900, month-1, day, hour, minute, second.
	messageTime = "1261108120000"
)

var _ friends.Lobby = (*lobby.Service)(nil)

// fakeLobby is the parent lobby's member list, guarded by Runtime.Mu.
type fakeLobby struct{ members []*lobby.LobbyMember }

func (l *fakeLobby) LobbyMembers() []*lobby.LobbyMember { return l.members }

type harness struct {
	*servicetest.Harness
	friends   *friends.Service
	lobby     *fakeLobby
	signedOut []string // SignedOut events, guarded by Runtime.Mu
}

type exchange struct{ public *gs.PublicKey }

var exchangeKey = service.NewKey[exchange]("test.key-exchange")

// newHarness composes the friends service with stand-ins for the router: the
// key exchange (0xdb) and the wait-module login (0x4d [name] sets
// Session.User). withLobby=false passes a nil Lobby.
func newHarness(t *testing.T, opts friends.Options, withLobby bool) *harness {
	t.Helper()
	return newHarnessWithStore(t, opts, withLobby, nil)
}

// newHarnessWithStore is newHarness over store (nil: a fresh memory store).
func newHarnessWithStore(t *testing.T, opts friends.Options, withLobby bool, store storage.Store) *harness {
	t.Helper()
	h := &harness{Harness: servicetest.New(t, game.Info{Slug: "fixture", Product: product}, store)}
	rt := h.RT
	key := servicetest.Key(t)
	rt.Handle(0xdb, func(_ context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
		fields, err := m.Fields()
		if err != nil {
			return service.Close, err
		}
		blob := fields[1].Items[2].Bytes
		st := service.State(s, exchangeKey)
		if fields[0].Is("1") {
			if st.public, err = gs.DecodePublicKey(blob); err != nil {
				return service.Close, err
			}
			own, err := key.PublicKey.Encode()
			if err != nil {
				return service.Close, err
			}
			return service.Keep, s.Reply(m.Header, -1, gs.S("1"), gs.L(gs.S("1"), gs.S(strconv.Itoa(len(own))), gs.B(own)))
		}
		clientKey, err := key.DecryptPKCS1v15(blob)
		if err != nil {
			return service.Close, err
		}
		serverKey := make([]byte, 16)
		rand.Read(serverKey)
		encrypted, err := st.public.EncryptPKCS1v15(rand.Reader, serverKey)
		if err != nil {
			return service.Close, err
		}
		s.SetCiphers(clientKey, serverKey)
		return service.Keep, s.Reply(m.Header, -1, gs.S("2"), gs.L(gs.S("1"), gs.S(strconv.Itoa(len(encrypted))), gs.B(encrypted)))
	})
	rt.Handle(0x4d, func(_ context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
		fields, err := m.Fields()
		if err != nil || len(fields) != 1 || !fields[0].IsString() {
			return service.Close, err
		}
		s.User = fields[0].Text
		return service.Keep, s.Reply(m.Header, service.Success, b(0x4d))
	})
	var members friends.Lobby
	if withLobby {
		h.lobby = &fakeLobby{}
		members = h.lobby
	}
	h.friends = friends.New(rt, opts, members)
	service.Subscribe(rt, friends.SignedOut, func(name string) { h.signedOut = append(h.signedOut, name) })
	return h
}

func b(data ...byte) gs.Value { return gs.B(data) }

func zero4() gs.Value { return gs.B(make([]byte, 4)) }

func le32(n int) gs.Value { return gs.B(binary.LittleEndian.AppendUint32(nil, uint32(n))) }

func strs(texts ...string) gs.Value { return gs.L(game.Strs(texts...)...) }

func record(name string, status int, group, product string) []gs.Value {
	return []gs.Value{gs.S(name), le32(status), gs.S(group), zero4(), zero4(), gs.S(product)}
}

// login opens a wait-module connection for user from ip.
func (h *harness) login(ip, user string) *servicetest.Client {
	h.T.Helper()
	c := h.Connect(ip, servicetest.WaitPort)
	c.Send(0x4d, gs.S(user))
	c.Expect(0x26, b(0x4d))
	return c
}

// account creates user and signs it in.
func (h *harness) account(ip, user string) *servicetest.Client {
	h.T.Helper()
	h.CreateAccount(user, password)
	return h.login(ip, user)
}

// friendsLogin is 0x4e with 0x004f2780's two 4-byte binaries.
func friendsLogin(c *servicetest.Client) {
	c.T.Helper()
	c.Send(0x4e, zero4(), zero4())
	c.Expect(0x26, b(0x4e))
}

// join puts a member into the fake parent lobby and announces it.
func (h *harness) join(name, group string) *lobby.LobbyMember {
	m := &lobby.LobbyMember{Name: name, Product: product, Lobby: "1", Group: group, Announced: true}
	h.Locked(func() {
		h.lobby.members = append(h.lobby.members, m)
		service.Publish(h.RT, lobby.MemberChanged, lobby.MemberChange{Member: m})
	})
	return m
}

// move changes a member's group and reports it.
func (h *harness) move(m *lobby.LobbyMember, group string) {
	h.Locked(func() {
		m.Group = group
		service.Publish(h.RT, lobby.MemberChanged, lobby.MemberChange{Member: m})
	})
}

// leave removes a member, then reports it (as the lobby does).
func (h *harness) leave(m *lobby.LobbyMember) {
	h.Locked(func() {
		for i, other := range h.lobby.members {
			if other == m {
				h.lobby.members = append(h.lobby.members[:i:i], h.lobby.members[i+1:]...)
				break
			}
		}
		service.Publish(h.RT, lobby.MemberChanged, lobby.MemberChange{Member: m, Left: true})
	})
}

func (h *harness) signedIn(user, address string) (ok bool) {
	h.Locked(func() { ok = h.friends.SignedIn(user, address) })
	return ok
}

func (h *harness) isFriend(owner, target string) (ok bool) {
	h.Locked(func() { ok = h.friends.IsFriend(owner, target) })
	return ok
}

func (h *harness) signOuts() (names []string) {
	h.Locked(func() { names = append(names, h.signedOut...) })
	return names
}

const quiet = 100 * time.Millisecond

// TestFriendsListsMessagesAndIgnores ports R6's friends sequence
// (TestGuestsLearnTheRoomOwnerAndTheOwnerLearnsGuests).
func TestFriendsListsMessagesAndIgnores(t *testing.T) {
	h := newHarness(t, friends.Options{Full: true, ProfileCountryUpdate: true}, true)
	host := h.account(hostIP, "HostFixture")
	guest := h.account(guestIP, "GuestFixture")
	h.join("HostFixture", "1")
	guestMember := h.join("GuestFixture", "1")

	// The lobby player list asks for other members' player info; an empty or
	// unknown name is a GS failure, not a disconnect.
	host.Send(0x13, gs.S("guestfixture"))
	host.Expect(0x26, b(0x13), strs("GuestFixture", "GuestFixture", "", "", "", "", ""))
	for _, name := range []string{"", "NobodyFixture"} {
		host.Send(0x13, gs.S(name))
		host.Expect(0x27, b(0x13), gs.L(zero4()))
	}
	// Player search: one 0x26 per match (not the searcher), then 0x27 with
	// code 0x30 to end the results.
	host.Send(0x08, game.Strs("fixture", "", "", "", "", "0", "")...)
	host.Expect(0x26, b(0x08), gs.L(gs.S("GuestFixture"), zero4(), gs.S("")))
	host.Expect(0x27, b(0x08), gs.L(b(0x30, 0, 0, 0)))
	host.Send(0x08, game.Strs("nobody", "", "", "", "", "0", "")...)
	host.Expect(0x27, b(0x08), gs.L(b(0x30, 0, 0, 0)))

	// Friends: login lists none; adding replies with the name and pushes a
	// 0x4a record (online in the parent lobby).
	friendsLogin(host)
	require.True(t, h.signedIn("hostfixture", hostIP), "signed-in address")
	require.False(t, h.signedIn("HostFixture", guestIP), "signed-in address")
	host.Send(0x4b, gs.S("guestfixture"), gs.S("group"), zero4())
	host.Expect(0x26, b(0x4b), gs.S("GuestFixture"))
	host.Expect(0x4a, record("GuestFixture", 0, "group", "")...)
	for _, name := range []string{"NobodyFixture", "hostfixture"} {
		host.Send(0x4b, gs.S(name), gs.S("group"), zero4())
		host.Expect(0x27, b(0x4b), gs.L(zero4()))
	}
	require.True(t, h.isFriend("hostfixture", "GUESTFIXTURE"), "IsFriend after add")
	require.False(t, h.isFriend("GuestFixture", "HostFixture"), "IsFriend after add")
	// A second friends login on the same account lists the friend.
	friendsLogin(host)
	host.Expect(0x4a, record("GuestFixture", 0, "group", "")...)

	// Watchers get a fresh 0x4a when a friend signs in to friends.
	friendsLogin(guest)
	header := host.Expect(0x4a, record("GuestFixture", 0, "group", "")...)
	require.Equal(t, 1, header.Sender, "presence push sender")
	require.Equal(t, 4, header.Receiver, "presence push receiver")

	// Messages reach a recipient with a friends channel as 0x65 [sender,
	// text, time]; an unknown recipient is reported.
	host.Send(0x58, strs("guestfixture"), gs.S("fixture text"))
	host.Expect(0x26, b(0x58), gs.S("guestfixture"))
	header = guest.Expect(0x65, game.Strs("HostFixture", "fixture text", messageTime)...)
	require.Equal(t, 1, header.Sender, "message push sender")
	require.Equal(t, 4, header.Receiver, "message push receiver")
	host.Send(0x58, strs("NobodyFixture"), gs.S("fixture text"))
	host.Expect(0x27, b(0x58), gs.L(zero4(), gs.S("NobodyFixture")))

	// Ignore list: add (0x4f) replies [op, [name]]; a message from an ignored
	// player is dropped without telling the sender; the list (0x54) is
	// followed by one 0x55 [name] per entry; remove (0x50) replies the same
	// way; failures are 0x27.
	host.Send(0x4f, gs.S("guestfixture"))
	host.Expect(0x26, b(0x4f), strs("GuestFixture"))
	guest.Send(0x58, strs("hostfixture"), gs.S("ignored text"))
	guest.Expect(0x26, b(0x58), gs.S("hostfixture"))
	host.SendEmpty(0x54)
	host.Expect(0x26, b(0x54))
	host.Expect(0x55, gs.S("GuestFixture"))
	for _, name := range []string{"NobodyFixture", "hostfixture"} {
		host.Send(0x4f, gs.S(name))
		host.Expect(0x27, b(0x4f), gs.L(zero4(), strs(name)))
	}
	host.Send(0x50, gs.S("guestfixture"))
	host.Expect(0x26, b(0x50), strs("guestfixture"))
	host.Send(0x50, gs.S("guestfixture"))
	host.Expect(0x27, b(0x50), gs.L(zero4(), strs("guestfixture")))
	guest.Send(0x58, strs("hostfixture"), gs.S("after unignore"))
	guest.Expect(0x26, b(0x58), gs.S("hostfixture"))
	host.Expect(0x65, game.Strs("GuestFixture", "after unignore", messageTime)...)

	// Personal-info updates store only the country (field 5); it comes back as
	// field 4 of player info (0x13), own or other.
	host.Handshake()
	host.SendEncrypted(0x62, game.Strs("", "a", "b", "c", "d", "CA")...)
	host.Expect(0x26, b(0x62))
	host.Send(0x13, gs.S("HostFixture"))
	host.Expect(0x26, b(0x13), strs("HostFixture", "HostFixture", "", "", "CA", "", ""))
	guest.Send(0x13, gs.S("hostfixture"))
	guest.Expect(0x26, b(0x13), strs("HostFixture", "HostFixture", "", "", "CA", "", ""))

	// The friend joins a room: watchers see status 9 and the product.
	h.move(guestMember, "-1000")
	host.Expect(0x4a, record("GuestFixture", 9, "group", product)...)
	host.Send(0x4c, gs.S("guestfixture"))
	host.Expect(0x26, b(0x4c), gs.S("guestfixture"))
	host.Send(0x4c, gs.S("guestfixture"))
	host.Expect(0x27, b(0x4c), gs.L(zero4()))
	require.False(t, h.isFriend("HostFixture", "GuestFixture"), "IsFriend after remove")
	// No longer a watcher: the next move is not reported.
	h.move(guestMember, "1")
	host.ExpectSilence(quiet)
}

// TestPresenceFollowsTheLobbyAndTheFriendsChannel covers every presence
// state: in a room, in the parent lobby, signed in to friends only, offline.
func TestPresenceFollowsTheLobbyAndTheFriendsChannel(t *testing.T) {
	h := newHarness(t, friends.Options{Full: true}, true)
	watcher := h.account(hostIP, "WatcherFixture")
	h.CreateAccount("FriendFixture", password)
	_, ok, err := h.Store.AddFriend(context.Background(), "WatcherFixture", "FriendFixture", "group")
	require.NoError(t, err, "add friend")
	require.True(t, ok, "add friend")
	// Offline friends are listed with status 1.
	friendsLogin(watcher)
	watcher.Expect(0x4a, record("FriendFixture", 1, "group", "")...)
	// A member that was never announced is not reported.
	quietMember := &lobby.LobbyMember{Name: "FriendFixture", Product: product, Lobby: "1", Group: "1"}
	h.Locked(func() {
		service.Publish(h.RT, lobby.MemberChanged, lobby.MemberChange{Member: quietMember})
	})
	watcher.ExpectSilence(quiet)
	// Signed in to friends: 0.
	friend := h.login(guestIP, "FriendFixture")
	friendsLogin(friend)
	watcher.Expect(0x4a, record("FriendFixture", 0, "group", "")...)
	// Announced in the parent lobby, then a room, then back.
	m := h.join("FriendFixture", "1")
	watcher.Expect(0x4a, record("FriendFixture", 0, "group", "")...)
	h.move(m, "1001")
	watcher.Expect(0x4a, record("FriendFixture", 9, "group", product)...)
	// Leaving the lobby falls back to the friends channel.
	h.leave(m)
	watcher.Expect(0x4a, record("FriendFixture", 0, "group", "")...)
	// Search reports the same statuses.
	watcher.Send(0x08, game.Strs("friendfix", "", "", "", "", "0", "")...)
	watcher.Expect(0x26, b(0x08), gs.L(gs.S("FriendFixture"), zero4(), gs.S("")))
	watcher.Expect(0x27, b(0x08), gs.L(b(0x30, 0, 0, 0)))
	// Friends disconnect (0x5c) keeps the sign-in session; watchers see 1 and
	// chat is told.
	friend.SendEmpty(0x5c)
	watcher.Expect(0x4a, record("FriendFixture", 1, "group", "")...)
	require.Equal(t, []string{"friendfixture"}, h.signOuts(), "signed out")
	require.False(t, h.signedIn("FriendFixture", guestIP), "still signed in after 0x5c")
	// The ignore list now needs another friends login; without one it is an
	// unhandled message.
	friend.Send(0x13, gs.S("FriendFixture"))
	friend.Expect(0x26, b(0x13), strs("FriendFixture", "FriendFixture", "", "", "", "", ""))
	friend.SendEmpty(0x54)
	friend.ExpectClosed()
	// Disconnect releases the watcher's own channel once; a second one
	// changes nothing.
	watcher.SendEmpty(0x5c)
	watcher.SendEmpty(0x5c)
	watcher.Send(0x13, gs.S("WatcherFixture"))
	watcher.Expect(0x26, b(0x13), strs("WatcherFixture", "WatcherFixture", "", "", "", "", ""))
	names := h.signOuts()
	require.Len(t, names, 2, "signed out %q", names)
	require.Equal(t, "watcherfixture", names[1], "signed out %q", names)
}

// TestClosingTheFriendsConnectionSignsOut covers the close hook: only the
// connection holding the channel releases it.
func TestClosingTheFriendsConnectionSignsOut(t *testing.T) {
	h := newHarness(t, friends.Options{Full: true}, true)
	watcher := h.account(hostIP, "WatcherFixture")
	friend := h.account(guestIP, "FriendFixture")
	friendsLogin(watcher)
	watcher.Send(0x4b, gs.S("FriendFixture"), gs.S("group"), zero4())
	watcher.Expect(0x26, b(0x4b), gs.S("FriendFixture"))
	watcher.Expect(0x4a, record("FriendFixture", 1, "group", "")...)
	friendsLogin(friend)
	watcher.Expect(0x4a, record("FriendFixture", 0, "group", "")...)
	// Another connection of the same account (the lobby server's) closing
	// leaves the channel alone.
	other := h.login(guestIP, "FriendFixture")
	other.Close()
	watcher.ExpectSilence(quiet)
	require.True(t, h.signedIn("FriendFixture", guestIP), "channel released by another connection")
	require.Empty(t, h.signOuts(), "channel released by another connection")
	// A newer friends login takes the channel over; the older connection's
	// 0x5c no longer releases it.
	newer := h.login(guestIP, "FriendFixture")
	friendsLogin(newer)
	watcher.Expect(0x4a, record("FriendFixture", 0, "group", "")...)
	friend.SendEmpty(0x5c)
	friend.Send(0x13, gs.S("FriendFixture"))
	friend.Receive()
	require.True(t, h.signedIn("FriendFixture", guestIP), "older connection released the newer channel")
	newer.Close()
	watcher.Expect(0x4a, record("FriendFixture", 1, "group", "")...)
	require.Equal(t, []string{"friendfixture"}, h.signOuts(), "signed out")
	require.False(t, h.signedIn("FriendFixture", guestIP), "still signed in after close")
	// The watcher's own close forgets its list.
	watcher.Close()
	require.False(t, h.isFriend("WatcherFixture", "FriendFixture"), "list kept after the watcher closed")
}

// TestCustomPresenceAndPlayerInfoID covers the title hooks: Brothers in Arms
// reports 8 and its product in the lobby; Earned in Blood's player info
// carries the IRCID.
func TestCustomPresenceAndPlayerInfoID(t *testing.T) {
	presence := func(inRoom bool) (int, string) {
		if inRoom {
			return 9, product
		}
		return 8, product
	}
	id := func(name string) string { return "p" + strings.ToLower(name)[:3] }
	h := newHarness(t, friends.Options{Full: true, Presence: presence, PlayerInfoID: id}, true)
	second := h.account(guestIP, "SecondFixture")
	h.CreateAccount("FirstFixture", password)
	first := h.join("FirstFixture", "1")
	friendsLogin(second)
	second.Send(0x4b, gs.S("firstfixture"), gs.S("group"), zero4())
	second.Expect(0x26, b(0x4b), gs.S("FirstFixture"))
	second.Expect(0x4a, record("FirstFixture", 8, "group", product)...)
	h.move(first, "1002")
	second.Expect(0x4a, record("FirstFixture", 9, "group", product)...)
	// Own and other player info use the ID; a lobby member's spelling wins.
	second.Send(0x13, gs.S("secondfixture"))
	second.Expect(0x26, b(0x13), strs("psec", "SecondFixture", "", "", "", "", ""))
	second.Send(0x13, gs.S("FIRSTFIXTURE"))
	second.Expect(0x26, b(0x13), strs("pfir", "FirstFixture", "", "", "", "", ""))
	require.Equal(t, "pthi", h.friends.PlayerInfoID("ThirdFixture"))
	// Without the country update, Full declines 0x62 (BiA's password change)
	// and the connection stays open.
	second.Handshake()
	second.SendEncrypted(0x62, game.Strs("", "new-fixture", "SecondFixture", "", "", "")...)
	second.Expect(0x27, b(0x62))
	second.SendEncrypted(0x62, game.Strs("", "new-fixture", "SecondFixture", "", "")...)
	second.ExpectClosed()
}

// TestMessagesReportTheFirstUndeliveredRecipient covers several recipients
// and the 255-byte text limit.
func TestMessagesReportTheFirstUndeliveredRecipient(t *testing.T) {
	h := newHarness(t, friends.Options{Full: true}, false)
	sender := h.account(hostIP, "SenderFixture")
	reader := h.account(guestIP, "ReaderFixture")
	friendsLogin(sender)
	friendsLogin(reader)
	// A partial character at the limit is dropped.
	text := strings.Repeat("a", 254) + "é"
	sender.Send(0x58, strs("AbsentOne", "readerfixture", "AbsentTwo"), gs.S(text))
	sender.Expect(0x27, b(0x58), gs.L(zero4(), gs.S("AbsentOne")))
	reader.Expect(0x65, game.Strs("SenderFixture", strings.Repeat("a", 254), messageTime)...)
	// An empty recipient is undelivered too; a non-empty one is named first.
	sender.Send(0x58, strs(""), gs.S("text"))
	sender.Expect(0x27, b(0x58), gs.L(zero4(), gs.S("")))
	sender.Send(0x58, strs("", "AbsentOne"), gs.S("text"))
	sender.Expect(0x27, b(0x58), gs.L(zero4(), gs.S("AbsentOne")))
	// At most 20 recipients.
	sender.Send(0x58, gs.L(game.Strs(strings.Split(strings.Repeat("x,", 21)[:41], ",")...)...), gs.S("text"))
	sender.ExpectClosed()
}

// TestPeerMessagesReachTheRecipientAsType5a: 187's friend request and EiB's invitation are 0x5b
// [recipient, [bin4 length, data]]; the recipient gets 0x5a with the sender's name.
func TestPeerMessagesReachTheRecipientAsType5a(t *testing.T) {
	h := newHarness(t, friends.Options{Full: true}, false)
	sender := h.account(hostIP, "SenderFixture")
	reader := h.account(guestIP, "ReaderFixture")
	friendsLogin(sender)
	friendsLogin(reader)
	data := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}
	payload := gs.L(gs.B(binary.LittleEndian.AppendUint32(nil, uint32(len(data)))), gs.B(data))
	sender.Send(0x5b, gs.S("readerfixture"), payload)
	sender.Expect(0x26, b(0x5b), gs.S("readerfixture"))
	reader.Expect(0x5a, gs.S("SenderFixture"), payload)
	// No friends channel: the sender is told.
	sender.Send(0x5b, gs.S("AbsentOne"), payload)
	sender.Expect(0x27, b(0x5b), gs.L(zero4(), gs.S("AbsentOne")))
	// An ignored sender is told it was delivered; nothing reaches the recipient.
	reader.Send(0x4f, gs.S("SenderFixture"))
	reader.Receive()
	sender.Send(0x5b, gs.S("ReaderFixture"), payload)
	sender.Expect(0x26, b(0x5b), gs.S("ReaderFixture"))
	reader.Send(0x13, gs.S("ReaderFixture"))
	reader.Expect(0x26, b(0x13), strs("ReaderFixture", "ReaderFixture", "", "", "", "", ""))
	// Oversized data is unhandled.
	sender.Send(0x5b, gs.S("ReaderFixture"), gs.L(zero4(), gs.B(make([]byte, friends.MaxPeerData+1))))
	sender.ExpectClosed()
}

// TestTitlesWithoutLobbyMembers covers Full=false: friends login and the
// ignore list are acknowledged, own player info is served without the
// country, and every other friends message is unhandled.
func TestTitlesWithoutLobbyMembers(t *testing.T) {
	h := newHarness(t, friends.Options{}, false)
	h.CreateAccount("OtherFixture", password)
	c := h.account(hostIP, "SharedFixture")
	_, err := h.Store.SetCountry(context.Background(), "SharedFixture", "CA")
	require.NoError(t, err)
	friendsLogin(c)
	require.False(t, h.signedIn("SharedFixture", hostIP), "channel registered without Full")
	c.SendEmpty(0x54)
	c.Expect(0x26, b(0x54))
	c.Send(0x13, gs.S("sharedfixture"))
	c.Expect(0x26, b(0x13), strs("SharedFixture", "SharedFixture", "", "", "", "", ""))
	c.SendEmpty(0x5c)
	c.Send(0x13, gs.S("SharedFixture"))
	c.Receive()
	require.Empty(t, h.signOuts(), "sign-out without a channel")
	for _, send := range []func(*servicetest.Client){
		func(c *servicetest.Client) { c.Send(0x13, gs.S("OtherFixture")) },
		func(c *servicetest.Client) { c.Send(0x08, game.Strs("fixture", "", "", "", "", "0", "")...) },
		func(c *servicetest.Client) { c.Send(0x4b, gs.S("OtherFixture"), gs.S("group"), zero4()) },
		func(c *servicetest.Client) { c.Send(0x4c, gs.S("OtherFixture")) },
		func(c *servicetest.Client) { c.Send(0x4f, gs.S("OtherFixture")) },
		func(c *servicetest.Client) { c.Send(0x50, gs.S("OtherFixture")) },
		func(c *servicetest.Client) { c.Send(0x58, strs("OtherFixture"), gs.S("text")) },
		func(c *servicetest.Client) { c.Send(0x5b, gs.S("OtherFixture"), gs.L(zero4(), gs.B(nil))) },
		func(c *servicetest.Client) {
			c.Handshake()
			c.SendEncrypted(0x62, game.Strs("", "a", "b", "c", "d", "CA")...)
		},
	} {
		c := h.login(hostIP, "SharedFixture")
		friendsLogin(c)
		send(c)
		c.ExpectClosed()
	}
}

// TestEveryHandlerNeedsItsPreconditions: no identity, no friends login, empty
// or extra bodies and wrong shapes are unhandled (the connection closes).
func TestEveryHandlerNeedsItsPreconditions(t *testing.T) {
	h := newHarness(t, friends.Options{Full: true, ProfileCountryUpdate: true}, true)
	h.CreateAccount("SharedFixture", password)
	h.CreateAccount("OtherFixture", password)
	anonymous := []func(*servicetest.Client){
		func(c *servicetest.Client) { c.Send(0x4e, zero4(), zero4()) },
		func(c *servicetest.Client) { c.SendEmpty(0x5c) },
		func(c *servicetest.Client) { c.SendEmpty(0x54) },
		func(c *servicetest.Client) { c.Send(0x13, gs.S("SharedFixture")) },
		func(c *servicetest.Client) { c.Send(0x13, gs.S("OtherFixture")) },
		func(c *servicetest.Client) { c.Send(0x08, game.Strs("fixture", "", "", "", "", "0", "")...) },
		func(c *servicetest.Client) {
			c.Handshake()
			c.SendEncrypted(0x62, game.Strs("", "a", "b", "c", "d", "CA")...)
		},
	}
	for i, send := range anonymous {
		c := h.Connect(hostIP, servicetest.WaitPort)
		send(c)
		c.ExpectClosed()
		if i == 0 {
			require.False(t, h.signedIn("SharedFixture", hostIP), "anonymous friends login")
		}
	}
	// Signed in but before friends login (0x4e).
	beforeFriends := []func(*servicetest.Client){
		func(c *servicetest.Client) { c.SendEmpty(0x54) },
		func(c *servicetest.Client) { c.Send(0x4b, gs.S("OtherFixture"), gs.S("group"), zero4()) },
		func(c *servicetest.Client) { c.Send(0x4c, gs.S("OtherFixture")) },
		func(c *servicetest.Client) { c.Send(0x4f, gs.S("OtherFixture")) },
		func(c *servicetest.Client) { c.Send(0x50, gs.S("OtherFixture")) },
		func(c *servicetest.Client) { c.Send(0x58, strs("OtherFixture"), gs.S("text")) },
	}
	for _, send := range beforeFriends {
		c := h.login(hostIP, "SharedFixture")
		send(c)
		c.ExpectClosed()
	}
	// Wrong shapes after friends login.
	malformed := []func(*servicetest.Client){
		func(c *servicetest.Client) { c.Send(0x4e, zero4(), b(0, 0, 0)) },
		func(c *servicetest.Client) { c.Send(0x4e, zero4()) },
		func(c *servicetest.Client) { c.SendEmpty(0x4e) },
		func(c *servicetest.Client) { c.Send(0x5c, gs.S("x")) },
		func(c *servicetest.Client) { c.Send(0x54, gs.S("x")) },
		func(c *servicetest.Client) { c.Send(0x13, gs.S("SharedFixture"), gs.S("x")) },
		func(c *servicetest.Client) { c.SendEmpty(0x13) },
		func(c *servicetest.Client) { c.Send(0x08, game.Strs("fixture", "", "", "", "", "0")...) },
		func(c *servicetest.Client) { c.Send(0x4b, gs.S("OtherFixture"), gs.S("group"), b(0)) },
		func(c *servicetest.Client) { c.Send(0x4c, b(1)) },
		func(c *servicetest.Client) { c.Send(0x4f, gs.S("a"), gs.S("b")) },
		func(c *servicetest.Client) { c.Send(0x50, gs.L()) },
		func(c *servicetest.Client) { c.Send(0x58, gs.L(), gs.S("text")) },
		func(c *servicetest.Client) { c.Send(0x58, gs.L(b(1)), gs.S("text")) },
		func(c *servicetest.Client) { c.Send(0x58, strs("OtherFixture"), b(1)) },
		func(c *servicetest.Client) {
			c.Handshake()
			c.SendEncrypted(0x62, gs.S(""), gs.S("a"), gs.S("b"), gs.S("c"), gs.S("d"), b(1))
		},
		// A malformed body is rejected before any condition.
		func(c *servicetest.Client) { c.SendRaw(append(header(0x13, 3), 0xff, 0xff, 0xff)) },
	}
	for _, send := range malformed {
		c := h.login(hostIP, "SharedFixture")
		friendsLogin(c)
		send(c)
		c.ExpectClosed()
	}
}

// header is a plain frame header for a body of n bytes.
func header(messageType, n int) []byte {
	raw, _ := gs.Header{Size: gs.HeaderSize + n, Priority: 1, MessageType: messageType, Sender: 1, Receiver: 2}.Encode()
	return raw
}

// TestSignedInNeedsTheSameAddress mirrors chat's check.
func TestSignedInNeedsTheSameAddress(t *testing.T) {
	h := newHarness(t, friends.Options{Full: true}, false)
	c := h.account(hostIP, "SharedFixture")
	require.False(t, h.signedIn("SharedFixture", hostIP), "signed in before friends login")
	friendsLogin(c)
	require.True(t, h.signedIn("SHAREDFIXTURE", hostIP), "SignedIn")
	require.False(t, h.signedIn("SharedFixture", guestIP), "SignedIn from another address")
	require.False(t, h.signedIn("Other", hostIP), "SignedIn for another account")
	// The same account from another address takes the channel.
	moved := h.login(guestIP, "SharedFixture")
	friendsLogin(moved)
	require.False(t, h.signedIn("SharedFixture", hostIP), "SignedIn after the channel moved")
	require.True(t, h.signedIn("SharedFixture", guestIP), "SignedIn after the channel moved")
}

// TestReauthenticationEndsTheFormerFriendsChannel: once Session.User changes,
// the former account's channel no longer reaches the connection, and the next
// friends login or the close releases it.
func TestReauthenticationEndsTheFormerFriendsChannel(t *testing.T) {
	h := newHarness(t, friends.Options{Full: true}, false)
	h.CreateAccount("LatterFixture", password)
	c := h.account(hostIP, "FormerFixture")
	watcher := h.account(guestIP, "WatcherFixture")
	friendsLogin(watcher)
	for _, name := range []string{"FormerFixture", "LatterFixture"} {
		watcher.Send(0x4b, gs.S(name), gs.S("group"), zero4())
		watcher.Expect(0x26, b(0x4b), gs.S(name))
		watcher.Expect(0x4a, record(name, 1, "group", "")...)
	}
	friendsLogin(c)
	watcher.Expect(0x4a, record("FormerFixture", 0, "group", "")...)

	c.Send(0x4d, gs.S("LatterFixture"))
	c.Expect(0x26, b(0x4d))
	watcher.Send(0x58, strs("FormerFixture"), gs.S("text"))
	watcher.Expect(0x27, b(0x58), gs.L(zero4(), gs.S("FormerFixture")))
	c.ExpectSilence(quiet)
	require.False(t, h.signedIn("FormerFixture", hostIP), "former account still signed in")
	require.False(t, h.signedIn("LatterFixture", hostIP), "signed in without a friends login")

	// The next friends login releases the former channel, then binds the new one.
	c.Send(0x4e, zero4(), zero4())
	watcher.Expect(0x4a, record("FormerFixture", 1, "group", "")...)
	c.Expect(0x26, b(0x4e))
	watcher.Expect(0x4a, record("LatterFixture", 0, "group", "")...)
	require.Equal(t, []string{"formerfixture"}, h.signOuts(), "signed out")
	require.True(t, h.signedIn("LatterFixture", hostIP), "new account not signed in")

	// Closing after another reauthentication releases the channel it holds.
	c.Send(0x4d, gs.S("FormerFixture"))
	c.Expect(0x26, b(0x4d))
	c.Close()
	watcher.Expect(0x4a, record("LatterFixture", 1, "group", "")...)
	require.Equal(t, []string{"formerfixture", "latterfixture"}, h.signOuts(), "signed out")
}

// gatedStore pauses the next Friends, AddFriend or Ignoring call, after it
// reaches the store, once armed; removes reports each RemoveFriend call.
type gatedStore struct {
	storage.Store
	friendsArmed, addArmed, ignoringArmed atomic.Bool
	entered, release                      chan struct{}
	removes                               chan struct{}
}

func newGatedStore() *gatedStore {
	return &gatedStore{Store: storage.NewMemory(), entered: make(chan struct{}), release: make(chan struct{}),
		removes: make(chan struct{}, 8)}
}

func (g *gatedStore) gate(armed *atomic.Bool) {
	if armed.CompareAndSwap(true, false) {
		g.entered <- struct{}{}
		<-g.release
	}
}

func (g *gatedStore) Friends(ctx context.Context, owner string) ([]storage.Friend, error) {
	listed, err := g.Store.Friends(ctx, owner)
	g.gate(&g.friendsArmed)
	return listed, err
}

func (g *gatedStore) AddFriend(ctx context.Context, owner, friend, group string) (string, bool, error) {
	name, ok, err := g.Store.AddFriend(ctx, owner, friend, group)
	g.gate(&g.addArmed)
	return name, ok, err
}

func (g *gatedStore) Ignoring(ctx context.Context, owner string, names []string) (map[string]bool, error) {
	ignoring, err := g.Store.Ignoring(ctx, owner, names)
	g.gate(&g.ignoringArmed)
	return ignoring, err
}

func (g *gatedStore) RemoveFriend(ctx context.Context, owner, friend string) (bool, error) {
	g.removes <- struct{}{}
	return g.Store.RemoveFriend(ctx, owner, friend)
}

func (g *gatedStore) waitEntered(t *testing.T) {
	t.Helper()
	select {
	case <-g.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the gated call did not reach the store")
	}
}

// TestARecipientReauthenticatingDuringTheIgnoreLookupGetsNothing: a message is
// not pushed to a channel whose connection changed account while unlocked.
func TestARecipientReauthenticatingDuringTheIgnoreLookupGetsNothing(t *testing.T) {
	store := newGatedStore()
	h := newHarnessWithStore(t, friends.Options{Full: true}, false, store)
	h.CreateAccount("LatterFixture", password)
	recipient := h.account(hostIP, "FormerFixture")
	sender := h.account(guestIP, "SenderFixture")
	friendsLogin(recipient)
	friendsLogin(sender)

	store.ignoringArmed.Store(true)
	sender.Send(0x58, strs("FormerFixture"), gs.S("text"))
	store.waitEntered(t)
	recipient.Send(0x4d, gs.S("LatterFixture"))
	recipient.Expect(0x26, b(0x4d))
	close(store.release)
	sender.Expect(0x27, b(0x58), gs.L(zero4(), gs.S("FormerFixture")))
	recipient.ExpectSilence(quiet)
}

// TestAnAddDuringAFriendsLoginReadIsKept: another session of the account
// adding a friend while a friends login reads keeps the friend in the list.
func TestAnAddDuringAFriendsLoginReadIsKept(t *testing.T) {
	store := newGatedStore()
	h := newHarnessWithStore(t, friends.Options{Full: true}, false, store)
	h.CreateAccount("FriendFixture", password)
	first := h.account(hostIP, "SharedFixture")
	friendsLogin(first)

	store.friendsArmed.Store(true)
	second := h.login(guestIP, "SharedFixture")
	friendsLogin(second)
	store.waitEntered(t)
	// The add waits for the read, then updates the list it published.
	first.Send(0x4b, gs.S("FriendFixture"), gs.S("group"), zero4())
	first.ExpectSilence(quiet)
	close(store.release)
	first.Expect(0x26, b(0x4b), gs.S("FriendFixture"))
	first.Expect(0x4a, record("FriendFixture", 1, "group", "")...)
	second.ExpectSilence(quiet)
	require.True(t, h.isFriend("SharedFixture", "FriendFixture"), "added friend lost from the list")
}

// TestFriendChangesApplyInStorageOrder: an add that is stored before a remove
// from another session of the account cannot restore the removed friend.
func TestFriendChangesApplyInStorageOrder(t *testing.T) {
	store := newGatedStore()
	h := newHarnessWithStore(t, friends.Options{Full: true}, false, store)
	h.CreateAccount("FriendFixture", password)
	adder := h.account(hostIP, "SharedFixture")
	friendsLogin(adder)
	remover := h.login(guestIP, "SharedFixture")
	friendsLogin(remover)

	store.addArmed.Store(true)
	adder.Send(0x4b, gs.S("FriendFixture"), gs.S("group"), zero4())
	store.waitEntered(t)
	remover.Send(0x4c, gs.S("FriendFixture"))
	removed := false
	select {
	case <-store.removes:
		// Without ordering the remove finishes here, before the add resumes.
		remover.Expect(0x26, b(0x4c), gs.S("FriendFixture"))
		removed = true
	case <-time.After(quiet):
	}
	close(store.release)
	adder.Expect(0x26, b(0x4b), gs.S("FriendFixture"))
	adder.Expect(0x4a, record("FriendFixture", 1, "group", "")...)
	if !removed {
		// The serialized remove replies after it updates the cache.
		remover.Expect(0x26, b(0x4c), gs.S("FriendFixture"))
	}
	require.False(t, h.isFriend("SharedFixture", "FriendFixture"), "removed friend restored")
}

// TestAFriendsLoginReadWaitsForTheAccountsWrites: a newer connection's
// login and disconnect wait for an earlier login's read, leaving no list.
func TestAFriendsLoginReadWaitsForTheAccountsWrites(t *testing.T) {
	store := newGatedStore()
	h := newHarnessWithStore(t, friends.Options{Full: true}, false, store)
	h.CreateAccount("FriendFixture", password)
	first := h.account(hostIP, "SharedFixture")
	friendsLogin(first)
	first.Send(0x4b, gs.S("FriendFixture"), gs.S("group"), zero4())
	first.Expect(0x26, b(0x4b), gs.S("FriendFixture"))
	first.Expect(0x4a, record("FriendFixture", 1, "group", "")...)

	store.friendsArmed.Store(true)
	first.Send(0x4e, zero4(), zero4())
	first.Expect(0x26, b(0x4e))
	store.waitEntered(t)
	second := h.login(guestIP, "SharedFixture")
	friendsLogin(second)
	second.ExpectSilence(quiet)
	close(store.release)
	first.Expect(0x4a, record("FriendFixture", 1, "group", "")...)
	second.Expect(0x4a, record("FriendFixture", 1, "group", "")...)
	second.SendEmpty(0x5c)
	// The own player info reply shows the disconnect was handled.
	second.Send(0x13, gs.S("SharedFixture"))
	second.Expect(0x26, b(0x13), gs.L(game.Strs("SharedFixture", "SharedFixture", "", "", "", "", "")...))
	require.False(t, h.signedIn("SharedFixture", guestIP), "signed in after the disconnect")
	require.False(t, h.isFriend("SharedFixture", "FriendFixture"), "friends listed without a friends channel")
}

// TestTitlesOnOneStoreShareFriendsLists: a friend added or removed on one
// title is reflected in another title's list for the same account.
func TestTitlesOnOneStoreShareFriendsLists(t *testing.T) {
	store, lists := storage.NewMemory(), friends.NewLists()
	bia := newHarnessWithStore(t, friends.Options{Full: true, Lists: lists}, false, store)
	eib := newHarnessWithStore(t, friends.Options{Full: true, Lists: lists}, false, store)
	bia.CreateAccount("FriendFixture", password)
	onBIA := bia.account(hostIP, "SharedFixture")
	onEIB := eib.login(guestIP, "SharedFixture")
	friendsLogin(onEIB)
	onEIB.Send(0x4b, gs.S("FriendFixture"), gs.S("group"), zero4())
	onEIB.Expect(0x26, b(0x4b), gs.S("FriendFixture"))
	onEIB.Expect(0x4a, record("FriendFixture", 1, "group", "")...)
	require.False(t, bia.isFriend("SharedFixture", "FriendFixture"), "listed without a friends login on the title")
	onEIB.Send(0x4c, gs.S("FriendFixture"))
	onEIB.Expect(0x26, b(0x4c), gs.S("FriendFixture"))
	friendsLogin(onBIA)

	onEIB.Send(0x4b, gs.S("FriendFixture"), gs.S("group"), zero4())
	onEIB.Expect(0x26, b(0x4b), gs.S("FriendFixture"))
	onEIB.Expect(0x4a, record("FriendFixture", 1, "group", "")...)
	require.True(t, bia.isFriend("SharedFixture", "FriendFixture"), "add not seen by the other title")
	onBIA.Send(0x4c, gs.S("FriendFixture"))
	onBIA.Expect(0x26, b(0x4c), gs.S("FriendFixture"))
	require.False(t, eib.isFriend("SharedFixture", "FriendFixture"), "remove not seen by the other title")

	// Signing out of one title keeps the other's list.
	onBIA.Send(0x4b, gs.S("FriendFixture"), gs.S("group"), zero4())
	onBIA.Expect(0x26, b(0x4b), gs.S("FriendFixture"))
	onBIA.Expect(0x4a, record("FriendFixture", 1, "group", "")...)
	onBIA.Close()
	require.Eventually(t, func() bool { return !bia.signedIn("SharedFixture", hostIP) }, 5*time.Second, 10*time.Millisecond)
	require.False(t, bia.isFriend("SharedFixture", "FriendFixture"), "listed after signing out")
	require.True(t, eib.isFriend("SharedFixture", "FriendFixture"), "other title's list dropped")
}
