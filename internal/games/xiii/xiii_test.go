package xiii_test

// Ports of the XIII cases in ProfileTests (tests/test_games.py), and the
// XIII end-to-end scenarios of the old internal/lobby router tests
// (tests/test_router_handoffs.py) that need the real title: its launcher
// registration, its lobby codec and its host channel, run through titletest
// exactly as the server composes them.

import (
	"encoding/binary"
	"errors"
	"net/netip"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/xiii"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/srp"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/gsconnect"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/servicetest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/title"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/title/titletest"
)

const (
	hostIP  = "192.0.2.2"
	guestIP = "192.0.2.3"
)

var hostPeer = netip.MustParseAddrPort("192.0.2.2:1024")

func strs(texts ...string) []gs.Value { return game.Strs(texts...) }

func build(t *testing.T) title.Services {
	t.Helper()
	svcs, err := xiii.Definition().Build(title.Env{Info: xiii.Info, Getenv: func(string) (string, bool) { return "", false }})
	if err != nil {
		t.Fatal(err)
	}
	return svcs
}

func TestXIIIWireFormatIsPreserved(t *testing.T) {
	got := string(gsconnect.Body(&xiii.Info, "192.0.2.1", 30000, 30001, "192.0.2.1", 30002, 0))
	want := "routerip0=192.0.2.1\r\nrouterport0=30000\r\nrouterlauncherport0=30001\r\n" +
		"natserverip0=192.0.2.1\r\nnatserverport0=30002\r\n"
	if got != want {
		t.Fatalf("bootstrap %q", got)
	}
}

func TestDefinitionComposesLauncherRoomsHostChannelAndFriendsLogin(t *testing.T) {
	svcs := build(t)
	l := svcs.Lobby
	if l == nil || !l.Rooms || l.Discovery || l.LobbyCreate || l.Members || l.Dedicated != nil || l.IgnoreLateGameReports {
		t.Fatalf("lobby options %+v", l)
	}
	if _, ok := svcs.HostChannel.(xiii.HostCodec); !ok {
		t.Fatalf("host channel %T", svcs.HostChannel)
	}
	if svcs.Friends == nil || svcs.Friends.Full {
		t.Fatalf("friends %+v", svcs.Friends)
	}
	if svcs.Proxy != nil || svcs.Match != nil || svcs.NATBigEndian || svcs.Chat || svcs.Relay != nil {
		t.Fatalf("unexpected services %+v", svcs)
	}
}

func TestXIIIHasNoGR2LobbyHooks(t *testing.T) {
	svcs := build(t)
	if svcs.Router.Notices != nil || svcs.Router.AccountFailure != nil {
		t.Fatal("XIII has router hooks")
	}
	c := xiii.NewLobbyCodec(xiii.Info)
	if _, err := c.JoinParentLobby(strs("1", "", "0")); !errors.Is(err, game.ErrUnsupported) {
		t.Fatalf("parent join: %v", err)
	}
	record := make([]byte, 28)
	for i := range record {
		record[i] = byte(i)
	}
	if _, err := c.ParentPlayerInfo([]gs.Value{gs.B(record)}); !errors.Is(err, game.ErrUnsupported) {
		t.Fatalf("parent player data: %v", err)
	}
	// Over the wire, an authenticated login-notices request closes the
	// connection without a reply.
	h := titletest.New(t, xiii.Definition(), nil)
	guest := h.PlainLobbyLogin(guestIP, "guest", strs("1", "", "", "")...)
	guest.Send(0xde, gs.S("en"))
	if _, replies := guest.ReceiveAll(); len(replies) != 0 {
		t.Fatalf("replies %v", replies)
	}
}

func TestPlayerPortAndHostOperations(t *testing.T) {
	if port, err := xiii.PlayerPort(binary.LittleEndian.AppendUint32(nil, 7777)); err != nil || port != 7777 {
		t.Fatalf("port %d %v", port, err)
	}
	for _, bad := range [][]byte{nil, {1, 0, 0}, {0, 0, 0, 0}, binary.LittleEndian.AppendUint32(nil, 65536)} {
		if _, err := xiii.PlayerPort(bad); err == nil {
			t.Fatalf("port % x accepted", bad)
		}
	}
	room := &lobby.Room{ID: 1000, Active: true}
	codec := xiii.HostCodec{}
	for _, c := range []struct {
		fields []gs.Value
		ok     bool
	}{
		{[]gs.Value{gs.S("17"), gs.L(strs("1000", "3")...)}, true},
		{[]gs.Value{gs.S("17"), gs.L(strs("1000", "x")...)}, false},
		{[]gs.Value{gs.S("45"), gs.L(gs.S("1000"))}, true},
		{[]gs.Value{gs.S("31"), gs.L(gs.S("1000"), gs.S("1024"), gs.B([]byte("player=5")))}, true},
		{[]gs.Value{gs.S("31"), gs.L(gs.S("1001"), gs.S("1024"), gs.B([]byte("forged")))}, false},
		{[]gs.Value{gs.S("99"), gs.L(gs.S("1000"))}, false},
	} {
		reply, err := codec.HostOperation(room, c.fields)
		if err != nil || (reply != nil) != c.ok {
			t.Fatalf("%s: %s %v", servicetest.Show(c.fields), servicetest.Show(reply), err)
		}
		if c.ok && !gs.EqualValues(reply, []gs.Value{c.fields[0], gs.L(gs.S("1000"))}) {
			t.Fatalf("reply %s", servicetest.Show(reply))
		}
	}
	if string(room.AdditionalInfo) != "player=5" {
		t.Fatalf("additional info %q", room.AdditionalInfo)
	}
	room.Active = false
	if reply, _ := codec.HostOperation(room, []gs.Value{gs.S("45"), gs.L(gs.S("1000"))}); reply != nil {
		t.Fatal("inactive room answered")
	}
}

func TestGameAndHostDescriptionsRoundTrip(t *testing.T) {
	h, err := xiii.ParseHostDescription("2?17?20?10?N?8:7777")
	if err != nil || h.RequestedMaxPlayers != 8 || h.Port != 7777 || h.Description.Private() ||
		h.Description != (xiii.GameDescription{"2", "17", "20", "10", "N"}) {
		t.Fatalf("%+v %v", h, err)
	}
	if encoded, err := h.Encode(); err != nil || encoded != "2?17?20?10?N?8:7777" {
		t.Fatalf("%q %v", encoded, err)
	}
	for _, bad := range []string{"2?17?20?10?N?8", "2?17?20?10?N?x:7777", "2?17?20?10?N?8:0", "2?17?20?N?8:7777", "a:b:c"} {
		if _, err := xiii.ParseHostDescription(bad); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
	if !(xiii.GameDescription{PrivateFlag: "Y"}).Private() {
		t.Fatal("private flag")
	}
	if _, err := (xiii.GameDescription{GameTypeIndex: "a?b"}).Encode(); err == nil {
		t.Fatal("separator accepted")
	}
}

// harness is the XIII title with its host channel sending into a recorder.
type harness struct {
	*titletest.Harness
	mu   sync.Mutex
	sent []datagram
}

type datagram struct {
	packet []byte
	peer   netip.AddrPort
}

func newHarness(t *testing.T) *harness {
	h := &harness{Harness: titletest.New(t, xiii.Definition(), nil)}
	h.Locked(func() {
		detach := h.Title.HostChannel.Attach(func(packet []byte, peer netip.AddrPort) {
			h.mu.Lock()
			h.sent = append(h.sent, datagram{append([]byte(nil), packet...), peer})
			h.mu.Unlock()
		})
		t.Cleanup(func() { h.Locked(detach) })
	})
	return h
}

func (h *harness) datagrams() []datagram {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]datagram(nil), h.sent...)
}

// receive delivers one host datagram to the host channel.
func (h *harness) receive(packet []byte) {
	h.Locked(func() { h.Title.HostChannel.Receive(packet, hostPeer) })
}

func registration(name, info, ip string) []gs.Value {
	return []gs.Value{gs.S("12"), gs.S("1"), gs.L(
		gs.S("launcher"), gs.S("1"), gs.S(name), gs.S(xiii.Info.Product), gs.S("6"), gs.S("16"), gs.S("0"),
		gs.B([]byte(info)), gs.B([]byte{0}), gs.S(""), gs.S("1.0"), gs.S(xiii.Info.SDKVersion), gs.S("8208"),
		gs.S(ip), gs.S("7777"), gs.B(nil))}
}

// activeRoom registers and activates a launcher room, as the launcher and
// host login would.
func activeRoom(t *testing.T, h *harness, owner, ip string, fields []gs.Value) *lobby.Room {
	t.Helper()
	var room *lobby.Room
	h.Locked(func() {
		var err error
		if room, err = h.Title.Lobby.Register(owner, ip, fields); err != nil {
			t.Fatal(err)
		}
		h.Title.Lobby.Activate(room.ID, room.Owner, room.PeerIP)
	})
	return room
}

func op(subtype string, values ...gs.Value) []gs.Value {
	return []gs.Value{gs.S(subtype), gs.L(values...)}
}

func joinRequest(room *lobby.Room) []gs.Value {
	return op("24", strs(room.IDString(), "", "0", "0", xiii.Info.Product)...)
}

func expectLobby(c *servicetest.Client, fields []gs.Value) { c.T.Helper(); c.Expect(0xd1, fields...) }

func parentRefresh(children ...gs.Value) []gs.Value {
	parent, _ := xiii.NewLobbyCodec(xiii.Info).ParentLobby(0)
	return []gs.Value{gs.S("53"), gs.L(gs.S("1"), gs.S("256"), gs.L(parent...), gs.L(children...))}
}

// launcher signs in on the launcher port through the router.
func launcher(h *harness, ip, username, password string) *servicetest.Client {
	c := h.Connect(ip, servicetest.LauncherPort)
	c.Handshake()
	c.SendEncrypted(0x66, strs(username, password, "1.0")...)
	return c
}

func expectRegistered(c *servicetest.Client, id string) {
	c.T.Helper()
	c.Expect(0x26, gs.B([]byte{0xd5}), gs.L(strs(servicetest.WaitHost, strconv.Itoa(servicetest.WaitPort), id, "")...))
}

func srpHeader(h srp.Header) []byte { return h.Append(nil) }

func syn() []byte {
	return srp.Window{10, 0x1234, 0, 536}.Append(srpHeader(srp.Header{Size: 8, Flags: srp.IDENT | srp.SYN}))
}

func hostRequest(segment uint16, messageType int, payload []gs.Value) []byte {
	encoded, _ := gs.Encode(payload)
	encrypted, _ := gs.XOREncrypt(encoded)
	header, _ := gs.Header{Size: gs.HeaderSize + len(encrypted), Priority: 1, MessageType: messageType,
		Sender: 4, Receiver: 2}.Encode()
	frame := append(header, encrypted...)
	return append(srpHeader(srp.Header{Size: uint16(len(frame)), Flags: srp.IDENT, Segment: segment}), frame...)
}

// frames decodes the GS frames of the host-channel datagrams sent to
// hostPeer, returning each datagram's segment and the frames' fields.
func frames(t *testing.T, sent []datagram) (segments []uint16, headers []gs.Header, events [][]gs.Value) {
	t.Helper()
	for _, d := range sent {
		if d.peer != hostPeer || len(d.packet)%2 != 0 {
			t.Fatalf("datagram to %v, %d bytes", d.peer, len(d.packet))
		}
		udp, err := srp.ParseHeader(d.packet)
		if err != nil {
			t.Fatal(err)
		}
		segments = append(segments, udp.Segment)
		body := d.packet[srp.HeaderSize : srp.HeaderSize+int(udp.Size)]
		for len(body) > 0 {
			gh, err := gs.DecodeHeader(body[:gs.HeaderSize])
			if err != nil {
				t.Fatal(err)
			}
			plain, err := gs.XORDecrypt(body[gs.HeaderSize:gh.Size])
			if err != nil {
				t.Fatal(err)
			}
			fields, err := gs.Decode(plain)
			if err != nil {
				t.Fatal(err)
			}
			headers = append(headers, gh)
			events = append(events, fields)
			body = body[gh.Size:]
		}
	}
	return segments, headers, events
}

func TestAccountLoginAndWaitModuleHandoff(t *testing.T) {
	h := newHarness(t)
	c := h.Connect(hostIP, servicetest.WaitPort)
	c.Handshake()
	c.SendEncrypted(1, strs("1.0", "Fixture", "fixture-only", "", "", "", "")...)
	c.Expect(0x26, gs.B([]byte{1}))
	c.ExpectClosed()

	c = h.Connect(hostIP, servicetest.WaitPort)
	c.Handshake()
	c.SendEncrypted(0x66, gs.S("FIXTURE"), gs.S("wrong"), gs.S("1.0"), gs.B([]byte{0}))
	c.ExpectClosed()

	c = h.Connect(hostIP, servicetest.WaitPort)
	c.Handshake()
	c.SendEncrypted(0x66, gs.S("FIXTURE"), gs.S("fixture-only"), gs.S("1.0"), gs.B([]byte{0}))
	c.Expect(0x26, gs.B([]byte{0x66}))
	c.SendEmpty(0x5d)
	c.Expect(0x26, gs.B([]byte{0x5d}), gs.L(gs.S(servicetest.WaitHost), gs.B(binary.LittleEndian.AppendUint32(nil, servicetest.WaitPort))))

	// Another IP cannot redeem the handoff.
	other := h.Connect("192.0.2.9", servicetest.WaitPort)
	other.Handshake()
	other.Send(0x4d, gs.S("fixture"))
	other.ExpectClosed()

	wait := h.Connect(hostIP, servicetest.WaitPort)
	wait.Handshake()
	wait.Send(0x4d, gs.S("fixture"))
	wait.Expect(0x26, gs.B([]byte{0x4d}))
	wait.SendEmpty(0x3a)
	if hb := wait.Expect(0x3a); hb.Sender != 2 || hb.Receiver != 1 {
		t.Fatalf("heartbeat route %+v", hb)
	}
	// The friends login every title answered keeps the wait connection
	// usable, and so does its empty ignore list.
	wait.Send(0x4e, gs.B([]byte("1234")), gs.B([]byte("5678")))
	wait.Expect(0x26, gs.B([]byte{0x4e}))
	wait.SendEmpty(0x54)
	wait.Expect(0x26, gs.B([]byte{0x54}))
	wait.SendEmpty(0x5c)
	wait.SendEmpty(0x3a)
	wait.Expect(0x3a)
}

func TestLauncherRetryReturnsExistingPendingRoomID(t *testing.T) {
	h := newHarness(t)
	h.CreateAccount("host", "fixture-password")
	for range 2 {
		c := launcher(h, hostIP, "host", "fixture-password")
		c.Expect(0x26, gs.B([]byte{0x66}), gs.L(gs.S("")))
		c.Send(0xd5, registration("Same room name", "info", hostIP)...)
		expectRegistered(c, "1000")
		// A launcher disconnect does not discard the pending room.
		c.Close()
	}
	h.Locked(func() {
		if !h.Title.Router.Handoffs().Valid(hostIP, "host") {
			t.Fatal("no pending host handoff")
		}
		if h.Title.Lobby.Activate(1000, "host", hostIP) == nil {
			t.Fatal("room not registered")
		}
	})
}

func TestLauncherDoesNotBorrowAnotherAccountsIdentity(t *testing.T) {
	h := newHarness(t)
	h.CreateAccount("alpha", "alpha-fixture")
	h.CreateAccount("beta", "beta-fixture")
	h.Grant(hostIP, "alpha")
	c := launcher(h, hostIP, "beta", "wrong-fixture")
	// Queued behind the rejected login; never read.
	_ = c.TrySend(0xd5, registration("Same room name", "info", hostIP)...)
	if _, replies := c.ReceiveAll(); len(replies) != 0 {
		t.Fatalf("replies after the key exchange: %v", replies)
	}
	h.Locked(func() {
		for _, name := range []string{"alpha", "beta"} {
			if h.Title.Lobby.Activate(1000, name, hostIP) != nil {
				t.Fatalf("room registered for %s", name)
			}
		}
	})
}

// From internal/lobby/xiii_test.go, with the host signing in on the real
// host channel instead of a lobby connection.
func TestHostedRoomJoinAndRemoval(t *testing.T) {
	h := newHarness(t)
	h.CreateAccount("host", "fixture-password")
	l := launcher(h, hostIP, "host", "fixture-password")
	l.Expect(0x26, gs.B([]byte{0x66}), gs.L(gs.S("")))
	l.Send(0xd5, registration("Example", "info", hostIP)...)
	expectRegistered(l, "1000")
	// A retry keeps the pending room ID.
	l.Send(0xd5, registration("Example", "info", hostIP)...)
	expectRegistered(l, "1000")

	// The launcher's handoff admits the host's UDP login for its room.
	h.receive(syn())
	h.receive(hostRequest(0, 0xd2, strs("Host", "1000")))
	_, headers, replies := frames(t, h.datagrams()[1:])
	if len(replies) != 1 || headers[0].MessageType != 0x26 ||
		!gs.EqualValues(replies[0], []gs.Value{gs.S("210"), gs.L(strs("1", "1000")...)}) {
		t.Fatalf("host login %s", servicetest.Show(replies[0]))
	}
	var room *lobby.Room
	h.Locked(func() { room = h.Title.Lobby.ActiveRoom(1000) })
	if room == nil {
		t.Fatal("host login did not activate the room")
	}

	guest := h.PlainLobbyLogin(guestIP, "guest", strs("1", "", "", "")...)
	guest.Send(0xd1, op("9", gs.S("1"))...)
	header, fields := guest.Receive()
	if header.MessageType != 0xd1 || len(fields) != 2 || len(fields[1].Items[3].Items) != 1 {
		t.Fatalf("refresh %s", servicetest.Show(fields))
	}
	guest.Send(0xd1, joinRequest(room)...)
	expectLobby(guest, op("38", gs.S("24"), gs.L(gs.S("1000"))))
	guest.Receive() // room record (53)
	info := []byte{0xfc, 0xfb, 0, 0}
	guest.Send(0xd1, op("42", gs.B(info))...)
	expectLobby(guest, op("38", gs.S("42")))
	expectLobby(guest, []gs.Value{gs.S("56"), gs.L(gs.S("1000"), gs.B(nil), gs.S("7777"), gs.S(hostIP), gs.S(hostIP))})
	before := len(h.datagrams())
	_, _, events := frames(t, h.datagrams()[2:])
	want := [][]gs.Value{
		{gs.S("50"), gs.L(gs.S("guest"), gs.S("0"), gs.S("1000"), gs.S(guestIP), gs.S(""), gs.B(nil), gs.S("0"))},
		{gs.S("66"), gs.L(gs.S("guest"), gs.B(info))},
	}
	if len(events) != len(want) || !gs.EqualValues(events[0], want[0]) || !gs.EqualValues(events[1], want[1]) {
		t.Fatalf("host events %v", events)
	}

	// The host channel closing removes the room and tells the guest, whose
	// sign-in survives.
	h.receive(srpHeader(srp.Header{Flags: srp.IDENT | srp.FIN, Segment: 1, Ack: 1}))
	expectLobby(guest, []gs.Value{gs.S("55"), gs.L(gs.S("1000"))})
	guest.Send(0xd1, op("8", gs.S("1000"))...)
	expectLobby(guest, op("38", gs.S("8"), gs.L(gs.S("1000"))))
	guest.Send(0xd1, op("9", gs.S("1"))...)
	expectLobby(guest, parentRefresh())
	h.Locked(func() {
		if h.Title.Lobby.ActiveRoom(1000) != nil {
			t.Fatal("room survived its host")
		}
		if h.Title.HostChannel.HasSession(hostPeer) {
			t.Fatal("host session survived FIN")
		}
	})
	// Only the FIN's acknowledgement followed; no leave event for a room
	// that is gone.
	if sent := h.datagrams(); len(sent) != before+1 {
		t.Fatalf("%d datagrams after FIN", len(sent)-before)
	}
	guest.ExpectSilence(50 * time.Millisecond)
}

func TestOwnerRoomDisconnectClearsUDPSessionAndNotifiesGuestWithoutLogout(t *testing.T) {
	h := newHarness(t)
	room := activeRoom(t, h, "host", hostIP, registration("Example", "info", hostIP))
	h.Locked(func() { h.Title.HostChannel.AddHostSession(hostPeer, 0x1234, 0, 1, room) })

	guest := h.PlainLobbyLogin(guestIP, "guest", strs("1", "", "", "")...)
	guest.Send(0xd1, joinRequest(room)...)
	expectLobby(guest, op("38", gs.S("24"), gs.L(gs.S(room.IDString()))))
	guest.Receive() // room record (53)

	// The host's own empty player data opens no host-channel peer.
	host := h.PlainLobbyLogin(hostIP, "host", strs("1", "", "", "")...)
	host.Send(0xd1, joinRequest(room)...)
	expectLobby(host, op("38", gs.S("24"), gs.L(gs.S(room.IDString()))))
	host.Receive()
	host.Send(0xd1, op("42", gs.B(nil))...)
	expectLobby(host, op("38", gs.S("42")))
	started, err := xiii.NewLobbyCodec(xiii.Info).GameStartedFields(room)
	if err != nil {
		t.Fatal(err)
	}
	expectLobby(host, started)
	host.Send(0xd1, op("46", gs.S(room.IDString()))...)
	expectLobby(host, op("38", gs.S("46"), gs.L(gs.S(room.IDString()), gs.B(nil))))
	if sent := h.datagrams(); len(sent) != 0 {
		t.Fatalf("%d datagrams for the owner", len(sent))
	}
	host.Close()

	h.Locked(func() {
		if h.Title.Lobby.ActiveRoom(room.ID) != nil {
			t.Fatal("room survived its owner's connection")
		}
		if h.Title.HostChannel.HasSession(hostPeer) {
			t.Fatal("UDP host session survived the room")
		}
	})
	expectLobby(guest, []gs.Value{gs.S("55"), gs.L(gs.S(room.IDString()))})
	guest.Send(0xd1, op("9", gs.S("1"))...)
	expectLobby(guest, parentRefresh())
	guest.Close()
}

func TestGuestRefreshSeesActiveRoomFromAnotherIP(t *testing.T) {
	h := newHarness(t)
	room := activeRoom(t, h, "host", hostIP, registration("Example", "description:7777", hostIP))
	guest := h.PlainLobbyLogin(guestIP, "guest", strs("1", "", "", "")...)
	guest.Send(0xd1, op("9", gs.S("1"))...)
	header, fields := guest.Receive()
	if header.MessageType != 0xd1 || !fields[0].Is("53") {
		t.Fatalf("got 0x%02x %s", header.MessageType, servicetest.Show(fields))
	}
	child := fields[1].Items[3].Items[0].Items
	if flags, _ := strconv.Atoi(child[5].Text); !child[2].Is(room.IDString()) || flags != 0x2018 || !child[18].Is(hostIP) {
		t.Fatalf("child %s", servicetest.Show(child))
	}
	guest.Close()
}

func TestGuestJoinAndLeaveReachTheOwningHostChannel(t *testing.T) {
	h := newHarness(t)
	room := activeRoom(t, h, "host", hostIP, registration("Example", "description:7777", hostIP))
	h.Locked(func() { h.Title.HostChannel.AddHostSession(hostPeer, 0x1234, 0, 19, room) })
	guest := h.PlainLobbyLogin(guestIP, "guest", strs("1", "", "", "")...)
	h.Locked(func() { room.AdditionalInfo = []byte("host=0") })
	id := room.IDString()
	guest.Send(0xd1, op("46", gs.S(id))...)
	expectLobby(guest, op("38", gs.S("46"), gs.L(gs.S(id), gs.B([]byte("host=0")))))
	guest.Send(0xd1, joinRequest(room)...)
	expectLobby(guest, op("38", gs.S("24"), gs.L(gs.S(id))))
	header, record := guest.Receive()
	if header.MessageType != 0xd1 || !record[0].Is("53") || !game.StringsEqual(record[1].Items[:2], id, "64") ||
		!record[1].Items[2].Items[13].Is("2") {
		t.Fatalf("room record %s", servicetest.Show(record))
	}
	playerInfo := binary.LittleEndian.AppendUint32(nil, 64510)
	updatedInfo := binary.LittleEndian.AppendUint32(nil, 64511)
	guest.Send(0xd1, op("42", gs.B(playerInfo))...)
	expectLobby(guest, op("38", gs.S("42")))
	expectLobby(guest, []gs.Value{gs.S("56"), gs.L(gs.S(id), gs.B(nil), gs.S("7777"), gs.S(hostIP), gs.S(hostIP))})
	guest.Send(0xd1, op("42", gs.B(updatedInfo))...)
	expectLobby(guest, op("38", gs.S("42")))
	guest.Send(0xd1, op("8", gs.S(id))...)
	expectLobby(guest, op("38", gs.S("8"), gs.L(gs.S(id))))
	guest.Close()
	h.Locked(func() {
		if len(room.Members) != 0 || len(room.MemberInfo) != 0 {
			t.Fatalf("members %v, info %v", room.Members, room.MemberInfo)
		}
	})

	// The guest's TCP updates reach only the owning host's UDP channel, on
	// the sequence ring (19, then wrapping to 0).
	segments, headers, events := frames(t, h.datagrams())
	if len(segments) != 3 || segments[0] != 19 || segments[1] != 0 || segments[2] != 1 {
		t.Fatalf("segments %v", segments)
	}
	for _, gh := range headers {
		if gh.MessageType != 0xd1 || gh.Sender != 2 || gh.Receiver != 4 {
			t.Fatalf("event header %+v", gh)
		}
	}
	want := [][]gs.Value{
		{gs.S("50"), gs.L(gs.S("guest"), gs.S("0"), gs.S(id), gs.S(guestIP), gs.S(""), gs.B(nil), gs.S("0"))},
		{gs.S("66"), gs.L(gs.S("guest"), gs.B(playerInfo))},
		{gs.S("66"), gs.L(gs.S("guest"), gs.B(updatedInfo))},
		{gs.S("51"), gs.L(gs.S("guest"))},
	}
	if len(events) != len(want) {
		t.Fatalf("events %v", events)
	}
	for i := range want {
		if !gs.EqualValues(events[i], want[i]) {
			t.Fatalf("event %d: %s, want %s", i, servicetest.Show(events[i]), servicetest.Show(want[i]))
		}
	}
}

func TestInvalidGuestPlayerDataClosesOnlyTheGuest(t *testing.T) {
	h := newHarness(t)
	room := activeRoom(t, h, "host", hostIP, registration("Example", "info", hostIP))
	h.Locked(func() { h.Title.HostChannel.AddHostSession(hostPeer, 0x1234, 0, 1, room) })
	guest := h.PlainLobbyLogin(guestIP, "guest", strs("1", "", "", "")...)
	guest.Send(0xd1, joinRequest(room)...)
	expectLobby(guest, op("38", gs.S("24"), gs.L(gs.S(room.IDString()))))
	guest.Receive()
	guest.Send(0xd1, op("42", gs.B([]byte{1, 2, 3}))...)
	guest.ExpectClosed()
	h.Locked(func() {
		if h.Title.Lobby.ActiveRoom(room.ID) != room || len(room.Members) != 0 {
			t.Fatalf("room %v, members %v", h.Title.Lobby.ActiveRoom(room.ID), room.Members)
		}
	})
}
