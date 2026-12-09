package xiii_test

// Ports of the XIII cases in ProfileTests (tests/test_games.py), and the
// XIII end-to-end scenarios of the old internal/lobby router tests
// (tests/test_router_handoffs.py) that need the real title: its launcher
// registration, its lobby codec and its host channel, run through titletest
// exactly as the server composes them.

import (
	"context"
	"encoding/binary"
	"net"
	"net/netip"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/xiii"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/srp"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/gsconnect"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/title"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/servicetest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/titletest"
)

const (
	// hostIP is loopback: the host's reliable-UDP socket is a real one.
	hostIP  = loopbackIP
	guestIP = "192.0.2.3"
)

func strs(texts ...string) []gs.Value { return game.Strs(texts...) }

func build(t *testing.T) title.Services {
	t.Helper()
	svcs, err := xiii.Definition().Build(title.Env{Info: xiii.Info, Getenv: func(string) (string, bool) { return "", false }})
	require.NoError(t, err)
	return svcs
}

func TestXIIIWireFormatIsPreserved(t *testing.T) {
	got := string(gsconnect.Body(&xiii.Info, "192.0.2.1", 30000, 30001, "192.0.2.1", 30002, 0))
	want := "routerip0=192.0.2.1\r\nrouterport0=30000\r\nrouterlauncherport0=30001\r\n" +
		"natserverip0=192.0.2.1\r\nnatserverport0=30002\r\n"
	require.Equal(t, want, got, "bootstrap")
}

func TestDefinitionComposesLauncherRoomsHostChannelAndFriendsLogin(t *testing.T) {
	svcs := build(t)
	l := svcs.Lobby
	require.NotNil(t, l, "lobby options")
	require.True(t, l.Rooms, "lobby Rooms")
	require.False(t, l.Discovery, "lobby Discovery")
	require.False(t, l.LobbyCreate, "lobby LobbyCreate")
	require.False(t, l.Members, "lobby Members")
	require.Nil(t, l.Dedicated, "lobby Dedicated")
	require.False(t, l.IgnoreLateGameReports, "lobby IgnoreLateGameReports")
	require.IsType(t, xiii.HostCodec{}, svcs.HostChannel, "host channel")
	require.NotNil(t, svcs.Friends, "friends")
	require.False(t, svcs.Friends.Full, "friends Full")
	require.Nil(t, svcs.Proxy, "proxy")
	require.Nil(t, svcs.Match, "match")
	require.False(t, svcs.NATBigEndian, "NATBigEndian")
	require.False(t, svcs.Chat, "chat")
	// Peer-hosted: XIII declares a relay codec.
	require.False(t, svcs.Connectivity.Dedicated, "dedicated")
	require.NotNil(t, svcs.Connectivity.Relay, "relay codec")
}

func TestXIIIHasNoGR2LobbyHooks(t *testing.T) {
	svcs := build(t)
	require.Nil(t, svcs.Router.Notices, "XIII has a notices hook")
	require.Nil(t, svcs.Router.AccountFailure, "XIII has an account-failure hook")
	c := xiii.NewLobbyCodec(xiii.Info)
	_, err := c.JoinParentLobby(strs("1", "", "0"))
	require.ErrorIs(t, err, game.ErrUnsupported, "parent join")
	record := make([]byte, 28)
	for i := range record {
		record[i] = byte(i)
	}
	_, err = c.ParentPlayerInfo([]gs.Value{gs.B(record)})
	require.ErrorIs(t, err, game.ErrUnsupported, "parent player data")
	// Over the wire, an authenticated login-notices request closes the
	// connection without a reply.
	h := titletest.New(t, xiii.Definition(), nil)
	guest := h.PlainLobbyLogin(guestIP, "guest", strs("1", "", "", "")...)
	guest.Send(0xde, gs.S("en"))
	_, replies := guest.ReceiveAll()
	require.Empty(t, replies)
}

func TestPlayerPortAndHostOperations(t *testing.T) {
	port, err := xiii.PlayerPort(binary.LittleEndian.AppendUint32(nil, 7777))
	require.NoError(t, err)
	require.Equal(t, 7777, port)
	for _, bad := range [][]byte{nil, {1, 0, 0}, {0, 0, 0, 0}, binary.LittleEndian.AppendUint32(nil, 65536)} {
		_, err := xiii.PlayerPort(bad)
		require.Error(t, err, "port % x accepted", bad)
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
		require.NoError(t, err, servicetest.Show(c.fields))
		require.Equal(t, c.ok, reply != nil, "%s answered: %s", servicetest.Show(c.fields), servicetest.Show(reply))
		if c.ok {
			titletest.RequireValues(t, []gs.Value{c.fields[0], gs.L(gs.S("1000"))}, reply)
		}
	}
	require.Equal(t, "player=5", string(room.AdditionalInfo), "additional info")
	room.Active = false
	reply, _ := codec.HostOperation(room, []gs.Value{gs.S("45"), gs.L(gs.S("1000"))})
	require.Nil(t, reply, "inactive room answered")
}

func TestRegistrationFlagsFitTheWireField(t *testing.T) {
	c := xiii.NewLobbyCodec(xiii.Info)
	withFlags := func(flags string) []gs.Value {
		fields := registration("Example", "info", hostIP)
		fields[2].Items[12] = gs.S(flags)
		return fields
	}
	for _, bad := range []string{"4294967296", "99999999999999999999", "-1", "x"} {
		_, err := c.Registration(withFlags(bad), hostIP)
		require.Error(t, err, "flags %q accepted", bad)
		_, err = c.GroupFlags(bad)
		require.Error(t, err, "flags %q rendered", bad)
	}
	spec, err := c.Registration(withFlags("4294967295"), hostIP)
	require.NoError(t, err)
	flags, err := c.GroupFlags(spec.Flags)
	require.NoError(t, err)
	require.Equal(t, "4294967295", flags)
	flags, err = c.GroupFlags("8208")
	require.NoError(t, err)
	require.Equal(t, strconv.Itoa(0x2018), flags)

	// A rejected registration never reaches another player's room list.
	h := newHarness(t)
	h.Locked(func() {
		_, err := h.Title.Lobby.Register("host", hostIP, withFlags("4294967296"))
		require.Error(t, err)
	})
	guest := h.PlainLobbyLogin(guestIP, "guest", strs("1", "", "", "")...)
	guest.Send(0xd1, op("9", gs.S("1"))...)
	expectLobby(guest, parentRefresh())
}

func TestRegistrationStoresTheGamePortInDecimal(t *testing.T) {
	fields := registration("Example", "info", hostIP)
	fields[2].Items[14] = gs.S("032000")
	spec, err := xiii.NewLobbyCodec(xiii.Info).Registration(fields, hostIP)
	require.NoError(t, err)
	require.Equal(t, "32000", spec.GamePort)
}

func TestGameAndHostDescriptionsRoundTrip(t *testing.T) {
	h, err := xiii.ParseHostDescription("2?17?20?10?N?8:7777")
	require.NoError(t, err)
	require.Equal(t, 8, h.RequestedMaxPlayers)
	require.Equal(t, 7777, h.Port)
	require.False(t, h.Description.Private())
	require.Equal(t, xiii.GameDescription{GameTypeIndex: "2", MapIndex: "17", FragLimit: "20", TimeLimit: "10", PrivateFlag: "N"}, h.Description)
	encoded, err := h.Encode()
	require.NoError(t, err)
	require.Equal(t, "2?17?20?10?N?8:7777", encoded)
	for _, bad := range []string{"2?17?20?10?N?8", "2?17?20?10?N?x:7777", "2?17?20?10?N?8:0", "2?17?20?N?8:7777", "a:b:c"} {
		_, err := xiii.ParseHostDescription(bad)
		require.Error(t, err, "%q accepted", bad)
	}
	require.True(t, (xiii.GameDescription{PrivateFlag: "Y"}).Private(), "private flag")
	_, err = (xiii.GameDescription{GameTypeIndex: "a?b"}).Encode()
	require.Error(t, err, "separator accepted")
}

// harness is the XIII title with its host channel served on a loopback UDP
// socket, and the host's socket.
type harness struct {
	*titletest.Harness
	t      *testing.T
	server netip.AddrPort
	host   *net.UDPConn
}

func newHarness(t *testing.T) *harness {
	h := &harness{Harness: titletest.New(t, xiii.Definition(), nil), t: t}
	conn := loopbackUDP(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.Title.HostChannel.Serve(ctx, conn) }()
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-done)
	})
	h.server, h.host = loopbackEndpoint(udpPort(conn)), loopbackUDP(t)
	return h
}

// send delivers one host datagram to the host channel.
func (h *harness) send(packet []byte) {
	h.t.Helper()
	sendUDP(h.t, h.host, finished(h.t, packet), h.server)
}

// next is the host channel's next datagram to the host.
func (h *harness) next() []byte {
	h.t.Helper()
	packet, from := mustRecvUDP(h.t, h.host)
	require.Equal(h.t, h.server, from, "datagram source")
	return packet
}

// hostLogin opens the host's reliable-UDP session and signs it in for room
// id, returning the login reply.
func (h *harness) hostLogin(id string) []gs.Value {
	h.t.Helper()
	h.send(syn())
	h.next()
	h.send(hostRequest(0, 0xd2, strs("Host", id)))
	_, headers, replies := frames(h.t, [][]byte{h.next()})
	require.Len(h.t, replies, 1, "host login")
	require.Equal(h.t, 0x26, headers[0].MessageType, "host login")
	return replies[0]
}

// requireNoHostSession checks that an empty reliable segment, which a host
// session acknowledges, goes unanswered.
func (h *harness) requireNoHostSession() {
	h.t.Helper()
	h.send(srpHeader(srp.Header{Flags: srp.IDENT, Segment: 30}))
	expectNoUDP(h.t, h.host)
}

// hostedRoom registers the host's launcher room 1000 and signs the host in
// on the host channel, as the retail host does.
func hostedRoom(t *testing.T, h *harness, info string) *lobby.Room {
	t.Helper()
	h.CreateAccount("host", "fixture-password")
	l := launcher(h, hostIP, "host", "fixture-password")
	l.Expect(0x26, gs.B([]byte{0x66}), gs.L(gs.S("")))
	l.Send(0xd5, registration("Example", info, hostIP)...)
	expectRegistered(l, "1000")
	titletest.RequireValues(t, []gs.Value{gs.S("210"), gs.L(strs("1", "1000")...)}, h.hostLogin("1000"), "host login")
	var room *lobby.Room
	h.Locked(func() { room = h.Title.Lobby.ActiveRoom(1000) })
	require.NotNil(t, room, "host login did not activate the room")
	return room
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
	var err error
	h.Locked(func() {
		if room, err = h.Title.Lobby.Register(owner, ip, fields); err == nil {
			h.Title.Lobby.Activate(room.ID, room.Owner, room.PeerIP)
		}
	})
	require.NoError(t, err)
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

// frames decodes the GS frames of host-channel datagrams, returning each
// datagram's segment and the frames' headers and fields.
func frames(t *testing.T, packets [][]byte) (segments []uint16, headers []gs.Header, events [][]gs.Value) {
	t.Helper()
	for _, packet := range packets {
		require.Zero(t, len(packet)%2, "datagram of %d bytes", len(packet))
		udp, err := srp.ParseHeader(packet)
		require.NoError(t, err)
		segments = append(segments, udp.Segment)
		body := packet[srp.HeaderSize : srp.HeaderSize+int(udp.Size)]
		for len(body) > 0 {
			gh, err := gs.DecodeHeader(body[:gs.HeaderSize])
			require.NoError(t, err)
			plain, err := gs.XORDecrypt(body[gs.HeaderSize:gh.Size])
			require.NoError(t, err)
			fields, err := gs.Decode(plain)
			require.NoError(t, err)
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
	// The server keeps an answered account request's connection open; the game closes it.
	c.ExpectSilence(100 * time.Millisecond)
	c.Close()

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
	hb := wait.Expect(0x3a)
	require.Equal(t, 2, hb.Sender, "heartbeat sender")
	require.Equal(t, 1, hb.Receiver, "heartbeat receiver")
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
	var handoff bool
	var room *lobby.Room
	h.Locked(func() {
		handoff = h.Title.Router.Handoffs().Valid(hostIP, "host")
		room = h.Title.Lobby.Activate(1000, "host", hostIP)
	})
	require.True(t, handoff, "no pending host handoff")
	require.NotNil(t, room, "room not registered")
}

func TestLauncherDoesNotBorrowAnotherAccountsIdentity(t *testing.T) {
	h := newHarness(t)
	h.CreateAccount("alpha", "alpha-fixture")
	h.CreateAccount("beta", "beta-fixture")
	h.Grant(hostIP, "alpha")
	c := launcher(h, hostIP, "beta", "wrong-fixture")
	// Queued behind the rejected login; never read.
	_ = c.TrySend(0xd5, registration("Same room name", "info", hostIP)...)
	_, replies := c.ReceiveAll()
	require.Empty(t, replies, "replies after the key exchange")
	for _, name := range []string{"alpha", "beta"} {
		var room *lobby.Room
		h.Locked(func() { room = h.Title.Lobby.Activate(1000, name, hostIP) })
		require.Nil(t, room, "room registered for %s", name)
	}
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
	titletest.RequireValues(t, []gs.Value{gs.S("210"), gs.L(strs("1", "1000")...)}, h.hostLogin("1000"), "host login")
	var room *lobby.Room
	h.Locked(func() { room = h.Title.Lobby.ActiveRoom(1000) })
	require.NotNil(t, room, "host login did not activate the room")

	guest := h.PlainLobbyLogin(guestIP, "guest", strs("1", "", "", "")...)
	guest.Send(0xd1, op("9", gs.S("1"))...)
	header, fields := guest.Receive()
	require.Equal(t, 0xd1, header.MessageType, "refresh %s", servicetest.Show(fields))
	require.Len(t, fields, 2, "refresh %s", servicetest.Show(fields))
	require.Len(t, fields[1].Items[3].Items, 1, "refresh %s", servicetest.Show(fields))
	guest.Send(0xd1, joinRequest(room)...)
	expectLobby(guest, op("38", gs.S("24"), gs.L(gs.S("1000"))))
	guest.Receive() // room record (53)
	info := []byte{0xfc, 0xfb, 0, 0}
	guest.Send(0xd1, op("42", gs.B(info))...)
	expectLobby(guest, op("38", gs.S("42")))
	expectLobby(guest, []gs.Value{gs.S("56"), gs.L(gs.S("1000"), gs.B(nil), gs.S("7777"), gs.S(hostIP), gs.S(hostIP))})
	_, _, events := frames(t, [][]byte{h.next()})
	want := [][]gs.Value{
		{gs.S("50"), gs.L(gs.S("guest"), gs.S("0"), gs.S("1000"), gs.S(guestIP), gs.S(""), gs.B(nil), gs.S("0"))},
		{gs.S("66"), gs.L(gs.S("guest"), gs.B(info))},
	}
	require.Len(t, events, len(want), "host events")
	for i := range want {
		titletest.RequireValues(t, want[i], events[i], "host event %d", i)
	}

	// The host channel closing removes the room and tells the guest, whose
	// sign-in survives.
	h.send(srpHeader(srp.Header{Flags: srp.IDENT | srp.FIN, Segment: 1, Ack: 1}))
	ack, err := srp.ParseHeader(h.next())
	require.NoError(t, err)
	require.Equal(t, uint16(1), ack.Ack, "FIN acknowledgement")
	expectLobby(guest, []gs.Value{gs.S("55"), gs.L(gs.S("1000"))})
	guest.Send(0xd1, op("8", gs.S("1000"))...)
	expectLobby(guest, op("38", gs.S("8"), gs.L(gs.S("1000"))))
	guest.Send(0xd1, op("9", gs.S("1"))...)
	expectLobby(guest, parentRefresh())
	var active *lobby.Room
	h.Locked(func() { active = h.Title.Lobby.ActiveRoom(1000) })
	require.Nil(t, active, "room survived its host")
	// No leave event for a room that is gone, and no session survived FIN.
	h.requireNoHostSession()
	guest.ExpectSilence(50 * time.Millisecond)
}

func TestOwnerRoomDisconnectClearsUDPSessionAndNotifiesGuestWithoutLogout(t *testing.T) {
	h := newHarness(t)
	room := hostedRoom(t, h, "info")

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
	require.NoError(t, err)
	expectLobby(host, started)
	host.Send(0xd1, op("46", gs.S(room.IDString()))...)
	expectLobby(host, op("38", gs.S("46"), gs.L(gs.S(room.IDString()), gs.B(nil))))
	expectNoUDP(t, h.host)
	host.Close()

	expectLobby(guest, []gs.Value{gs.S("55"), gs.L(gs.S(room.IDString()))})
	var active *lobby.Room
	h.Locked(func() { active = h.Title.Lobby.ActiveRoom(room.ID) })
	require.Nil(t, active, "room survived its owner's connection")
	h.requireNoHostSession()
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
	require.Equal(t, 0xd1, header.MessageType, servicetest.Show(fields))
	titletest.RequireValue(t, gs.S("53"), fields[0], servicetest.Show(fields))
	child := fields[1].Items[3].Items[0].Items
	titletest.RequireValue(t, gs.S(room.IDString()), child[2], "child %s", servicetest.Show(child))
	flags, _ := strconv.Atoi(child[5].Text)
	require.Equal(t, 0x2018, flags, "child %s", servicetest.Show(child))
	titletest.RequireValue(t, gs.S(hostIP), child[18], "child %s", servicetest.Show(child))
	guest.Close()
}

func TestGuestJoinAndLeaveReachTheOwningHostChannel(t *testing.T) {
	h := newHarness(t)
	room := hostedRoom(t, h, "description:7777")
	id := room.IDString()
	// The login reply took sequence 1; host operations advance it to 19.
	for segment := uint16(1); segment <= 17; segment++ {
		h.send(hostRequest(segment, 0xd1, op("45", gs.S(id))))
		_, _, replies := frames(t, [][]byte{h.next()})
		titletest.RequireValues(t, op("45", gs.S(id)), replies[0], "host operation %d", segment)
	}
	guest := h.PlainLobbyLogin(guestIP, "guest", strs("1", "", "", "")...)
	h.Locked(func() { room.AdditionalInfo = []byte("host=0") })
	guest.Send(0xd1, op("46", gs.S(id))...)
	expectLobby(guest, op("38", gs.S("46"), gs.L(gs.S(id), gs.B([]byte("host=0")))))
	guest.Send(0xd1, joinRequest(room)...)
	expectLobby(guest, op("38", gs.S("24"), gs.L(gs.S(id))))
	header, record := guest.Receive()
	require.Equal(t, 0xd1, header.MessageType, "room record %s", servicetest.Show(record))
	titletest.RequireValue(t, gs.S("53"), record[0], "room record")
	titletest.RequireValues(t, strs(id, "64"), record[1].Items[:2], "room record")
	titletest.RequireValue(t, gs.S("2"), record[1].Items[2].Items[13], "room record %s", servicetest.Show(record))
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
	var members, memberInfo int
	h.Locked(func() { members, memberInfo = len(room.Members), len(room.MemberInfo) })
	require.Zero(t, members, "members")
	require.Zero(t, memberInfo, "member info")

	// The guest's TCP updates reach only the owning host's UDP channel, on
	// the sequence ring (19, then wrapping to 0).
	segments, headers, events := frames(t, [][]byte{h.next(), h.next(), h.next()})
	expectNoUDP(t, h.host)
	require.Equal(t, []uint16{19, 0, 1}, segments)
	for _, gh := range headers {
		require.Equal(t, 0xd1, gh.MessageType, "event header %+v", gh)
		require.Equal(t, 2, gh.Sender, "event header %+v", gh)
		require.Equal(t, 4, gh.Receiver, "event header %+v", gh)
	}
	want := [][]gs.Value{
		{gs.S("50"), gs.L(gs.S("guest"), gs.S("0"), gs.S(id), gs.S(guestIP), gs.S(""), gs.B(nil), gs.S("0"))},
		{gs.S("66"), gs.L(gs.S("guest"), gs.B(playerInfo))},
		{gs.S("66"), gs.L(gs.S("guest"), gs.B(updatedInfo))},
		{gs.S("51"), gs.L(gs.S("guest"))},
	}
	require.Len(t, events, len(want), "events")
	for i := range want {
		titletest.RequireValues(t, want[i], events[i], "event %d", i)
	}
}

func TestInvalidGuestPlayerDataClosesOnlyTheGuest(t *testing.T) {
	h := newHarness(t)
	room := hostedRoom(t, h, "info")
	guest := h.PlainLobbyLogin(guestIP, "guest", strs("1", "", "", "")...)
	guest.Send(0xd1, joinRequest(room)...)
	expectLobby(guest, op("38", gs.S("24"), gs.L(gs.S(room.IDString()))))
	guest.Receive()
	guest.Send(0xd1, op("42", gs.B([]byte{1, 2, 3}))...)
	guest.ExpectClosed()
	var active *lobby.Room
	var members int
	h.Locked(func() { active, members = h.Title.Lobby.ActiveRoom(room.ID), len(room.Members) })
	require.Same(t, room, active, "active room")
	require.Zero(t, members, "members")
}
