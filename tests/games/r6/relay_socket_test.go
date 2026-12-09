package r6_test

// The real NAT discovery service and relay over loopback UDP with the
// assembled title in process, wired as internal/server does when
// TUBISOFT_R6_RELAY_MODE=relay, the operator's forced relay, and unset, R6's
// adaptive default (mirrors tests/games/rod/relay_socket_test.go).

import (
	"context"
	"encoding/binary"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/r6"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/srp"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/nat"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/relay"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/servicetest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/titletest"
)

const (
	relayAddress = "203.0.113.9"
	// loopbackIP is every relayed client's address: NAT proofs come from
	// loopback sockets and must match the signed-in lobby address.
	loopbackIP = "127.0.0.1"
)

func quietLog() *slog.Logger {
	if testing.Verbose() {
		return slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func loopbackUDP(t *testing.T) *net.UDPConn {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	return conn
}

func udpPort(conn *net.UDPConn) int { return conn.LocalAddr().(*net.UDPAddr).Port }

func serveNAT(t *testing.T, h *titletest.Harness, mapper nat.Mapper) netip.AddrPort {
	t.Helper()
	conn := loopbackUDP(t)
	d := nat.New(nat.Options{Allowed: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")},
		BigEndian: h.Title.Services.NATBigEndian, Mapper: mapper}, quietLog())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.Serve(ctx, conn)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return netip.AddrPortFrom(netip.MustParseAddr(loopbackIP), uint16(udpPort(conn)))
}

func sendUDP(t *testing.T, conn *net.UDPConn, packet []byte, to netip.AddrPort) {
	t.Helper()
	_, err := conn.WriteToUDPAddrPort(packet, to)
	require.NoError(t, err)
}

func recvUDP(conn *net.UDPConn, timeout time.Duration) ([]byte, netip.AddrPort, error) {
	buf := make([]byte, 4096)
	conn.SetReadDeadline(time.Now().Add(timeout))
	n, from, err := conn.ReadFromUDPAddrPort(buf)
	return buf[:n], from, err
}

func mustRecvUDP(t *testing.T, conn *net.UDPConn) ([]byte, netip.AddrPort) {
	t.Helper()
	packet, from, err := recvUDP(conn, 2*time.Second)
	require.NoError(t, err)
	return packet, from
}

func expectNoUDP(t *testing.T, conn *net.UDPConn) {
	t.Helper()
	packet, _, err := recvUDP(conn, 50*time.Millisecond)
	require.Error(t, err, "unexpected datagram %q", packet)
	var ne net.Error
	require.ErrorAs(t, err, &ne)
	require.True(t, ne.Timeout(), "unexpected datagram %q (%v)", packet, err)
}

func finished(t *testing.T, packet []byte) []byte {
	t.Helper()
	out, err := srp.FinishDatagram(packet)
	require.NoError(t, err)
	return out
}

func natFields(t *testing.T, packet []byte) []gs.Value {
	t.Helper()
	h, err := gs.DecodeHeader(packet[srp.HeaderSize : srp.HeaderSize+gs.HeaderSize])
	require.NoError(t, err)
	plain, err := gs.XORDecrypt(packet[srp.HeaderSize+gs.HeaderSize : srp.HeaderSize+h.Size])
	require.NoError(t, err)
	fields, err := gs.Decode(plain)
	require.NoError(t, err)
	return fields
}

// natLookup runs the native SYN/token/probe flow from control and game
// sockets and returns the reported address word and port.
func natLookup(t *testing.T, server netip.AddrPort, control, gameSocket *net.UDPConn, username string) (uint32, int) {
	t.Helper()
	syn := srp.Window{10, 0x1234, 0, 536}.Append(srp.Header{Size: 8, Flags: srp.IDENT | srp.SYN}.Append(nil))
	sendUDP(t, control, finished(t, syn), server)
	mustRecvUDP(t, control)
	encoded, _ := gs.Encode([]gs.Value{gs.S("1"), gs.L(game.Strs("7", username, r6.Info.Product, r6.Info.SDKVersion)...)})
	payload, _ := gs.XOREncrypt(encoded)
	header, _ := gs.Header{Size: gs.HeaderSize + len(payload), Priority: 1, MessageType: 0xdd, Sender: 8, Receiver: 2}.Encode()
	frame := append(header, payload...)
	request := append(srp.Header{Signature: 0x1234, Size: uint16(len(frame)), Flags: srp.IDENT}.Append(nil), frame...)
	sendUDP(t, control, finished(t, request), server)
	packet, _ := mustRecvUDP(t, control)
	reply := natFields(t, packet)
	require.True(t, reply[0].Is("2") && reply[1].Items[0].Is("7"), "token reply %s", servicetest.Show(reply))
	word, err := strconv.ParseUint(reply[1].Items[1].Text, 10, 32)
	require.NoError(t, err)
	token := binary.BigEndian.AppendUint32(nil, uint32(word))
	sendUDP(t, control, finished(t, srp.Header{Signature: 0x1234, Flags: srp.IDENT | srp.ACK, Segment: 0xffff, Ack: 1}.Append(nil)), server)
	sendUDP(t, gameSocket, token, server)
	echoed, _ := mustRecvUDP(t, gameSocket)
	require.Equal(t, token, echoed, "echo")
	packet, _ = mustRecvUDP(t, control)
	reply = natFields(t, packet)
	require.True(t, reply[0].Is("3") && reply[1].Items[0].Is("7"), "address reply %s", servicetest.Show(reply))
	address, err := strconv.ParseUint(reply[1].Items[1].Text, 10, 32)
	require.NoError(t, err, "address reply %s", servicetest.Show(reply))
	mapped, err := strconv.Atoi(reply[1].Items[2].Text)
	require.NoError(t, err, "address reply %s", servicetest.Show(reply))
	sendUDP(t, control, finished(t, srp.Header{Signature: 0x1234, Flags: srp.IDENT | srp.FIN, Segment: 1, Ack: 2}.Append(nil)), server)
	return uint32(address), mapped
}

// relayPorts finds n consecutive free loopback UDP ports.
func relayPorts(t *testing.T, n int) int {
	t.Helper()
	for range 50 {
		probe := loopbackUDP(t)
		first := udpPort(probe)
		probe.Close()
		if first+n-1 > 65535 {
			continue
		}
		var held []*net.UDPConn
		for p := first; p < first+n; p++ {
			conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: p})
			if err != nil {
				break
			}
			held = append(held, conn)
		}
		for _, conn := range held {
			conn.Close()
		}
		if len(held) == n {
			return first
		}
	}
	require.FailNow(t, "no consecutive free UDP ports")
	return 0
}

type relayHarness struct {
	t     *testing.T
	h     *titletest.Harness
	nat   netip.AddrPort
	ports []int
	relay *relay.Relay
}

// newRelayHarness enables R6's relay in the operator's forced mode
// (TUBISOFT_R6_RELAY_MODE=relay).
func newRelayHarness(t *testing.T, players int) *relayHarness {
	t.Helper()
	return newModeHarness(t, players, "relay", relay.ModeRelay)
}

// newModeHarness enables R6's relay in the requested mode the way
// internal/server does: resolve the mode, validate the configuration, create
// the relay with the title's codec, attach it, start it, and serve NAT with
// it as Mapper.
func newModeHarness(t *testing.T, players int, requested string, want relay.Mode) *relayHarness {
	first := relayPorts(t, players)
	h := harness(t)
	conn := h.Title.Services.Connectivity
	mode, _, err := conn.Mode(r6.Info.Slug, requested)
	require.NoError(t, err)
	require.Equal(t, want, mode, "R6 mode for %q", requested)
	cfg := &relay.Config{Bind: netip.MustParseAddr(loopbackIP), Address: netip.MustParseAddr(relayAddress),
		First: first, Last: first + players - 1}
	if mode == relay.ModeAdaptive {
		cfg.Adaptive = conn.Adaptive
	}
	require.NoError(t, cfg.Validate(), "relay config")
	r := &relayHarness{t: t, h: h}
	for p := cfg.First; p <= cfg.Last; p++ {
		r.ports = append(r.ports, p)
	}
	r.relay = relay.New(h.RT, cfg, h.Title.Lobby, conn.Relay)
	require.Equal(t, mode, r.relay.Mode())
	h.Locked(func() { h.Title.AttachRelay(r.relay) })
	ctx, cancel := context.WithCancel(context.Background())
	if err := r.relay.Start(ctx); err != nil {
		cancel()
		require.NoError(t, err)
	}
	t.Cleanup(func() {
		cancel()
		r.relay.Close()
	})
	r.nat = serveNAT(t, h, r.relay.Observe)
	return r
}

type relayPlayer struct {
	name      string
	lobby     *servicetest.Client
	game      *net.UDPConn
	relayPort int
	record    []byte
	// members are the parent members' events received before its own
	// player data was accepted.
	members [][]gs.Value
}

// enterParent signs name in from loopback and joins the parent lobby.
func (r *relayHarness) enterParent(name string) *servicetest.Client {
	r.t.Helper()
	return r.joinParent(r.h.WaitLogin(loopbackIP, name), name)
}

// joinParent logs a signed-in player in to the lobby server and joins the
// parent lobby.
func (r *relayHarness) joinParent(wait *servicetest.Client, name string) *servicetest.Client {
	t, h := r.t, r.h
	t.Helper()
	send(wait, "3", gs.S("1"))
	expect(wait, lobbyAddress().Items...)
	lob := h.Connect(loopbackIP, servicetest.WaitPort)
	lob.Handshake()
	lob.Send(0xd2, game.Strs(name, "1", "192.0.2.100", "0.0.0.0", "0")...)
	lob.Expect(0x26, gs.S("210"), strs("1"))
	send(lob, "23", game.Strs("1", "", "256")...)
	expect(lob, gs.S("38"), gs.L(gs.S("23"), strs("1", "")))
	expectPrefix(lob, "53", "1", "256")
	return lob
}

// player creates an account, enters the parent lobby, proves its game
// socket's mapping through NAT and publishes the relay record NAT reported.
func (r *relayHarness) player(name string) *relayPlayer {
	r.t.Helper()
	return r.relayed(name, false)
}

// signedInPlayer is player in the retail order: NAT discovery is a stage of
// the sign-in state machine 0x00541c70, before the lobby server login and
// the parent lobby.
func (r *relayHarness) signedInPlayer(name string) *relayPlayer {
	r.t.Helper()
	return r.relayed(name, true)
}

func (r *relayHarness) relayed(name string, atSignIn bool) *relayPlayer {
	t := r.t
	t.Helper()
	r.h.CreateAccount(name, password)
	var lob *servicetest.Client
	wait := r.h.WaitLogin(loopbackIP, name)
	if !atSignIn {
		lob = r.joinParent(wait, name)
	}
	control, gameSocket := loopbackUDP(t), loopbackUDP(t)
	word, mapped := natLookup(t, r.nat, control, gameSocket, name)
	// Forced: NAT reports the player's own address with its lease port (NATOwnAddress; a relay
	// address would match the host's and send the guest to relay:3658). Adaptive: the observed
	// endpoint, with a lease kept in reserve.
	address := loopbackIP
	if r.relay.Mode() == relay.ModeAdaptive {
		require.Equal(t, udpPort(gameSocket), mapped, "observed port")
	} else {
		require.Contains(t, r.ports, mapped, "mapped port")
	}
	require.Equal(t, natWord(address), word, "mapped address")
	if atSignIn {
		lob = r.joinParent(wait, name)
	}
	p := &relayPlayer{name: name, lobby: lob, game: gameSocket, relayPort: mapped}
	p.record = playerRecord(address, mapped)
	send(lob, "42", gs.B(p.record))
	for {
		got := recv(lob)
		if got[0].Is("38") {
			titletest.RequireValues(t, []gs.Value{gs.S("38"), strs("42")}, got)
			break
		}
		require.True(t, got[0].Is("50"), "member event %s", servicetest.Show(got))
		p.members = append(p.members, got)
	}
	return p
}

func (p *relayPlayer) endpoint() netip.AddrPort {
	return netip.AddrPortFrom(netip.MustParseAddr(relayAddress), uint16(p.relayPort))
}

func relaySocket(port int) netip.AddrPort {
	return netip.AddrPortFrom(netip.MustParseAddr(loopbackIP), uint16(port))
}

// requireRelayedMember checks event 50 for member as another player sees
// it: the relay address in both address fields and its relay endpoint.
func requireRelayedMember(t *testing.T, event []gs.Value, member *relayPlayer, group string) {
	t.Helper()
	titletest.RequireValues(t, []gs.Value{gs.S("50"), gs.L(gs.S(member.name), gs.S("0"), gs.S(group),
		gs.S(relayAddress), gs.S(relayAddress), gs.B(playerRecord(relayAddress, member.relayPort)), gs.S("0"))}, event)
}

// requireRelayedListing checks a child record: the relay's addresses and
// the host's relay endpoint in its game data.
func requireRelayedListing(t *testing.T, record gs.Value, roomID string, host *relayPlayer) {
	t.Helper()
	fields := record.Items
	require.Len(t, fields, 20, "record %s", servicetest.Show(fields))
	titletest.RequireValue(t, gs.S(roomID), fields[2])
	titletest.RequireValues(t, game.Strs(relayAddress, relayAddress), fields[18:20], "advertised addresses")
	require.Equal(t, gameData(relayAddress, host.relayPort), fields[10].Bytes, "game data")
}

// requireOwnerListing checks the owner's own child record: its real address and its relay port in
// its game data, so the host's match server (0x00210130) does not skip relayed members as being at
// its own address.
func requireOwnerListing(t *testing.T, record gs.Value, roomID string, host *relayPlayer) {
	t.Helper()
	fields := record.Items
	require.Len(t, fields, 20, "record %s", servicetest.Show(fields))
	titletest.RequireValue(t, gs.S(roomID), fields[2])
	titletest.RequireValues(t, game.Strs(loopbackIP, loopbackIP), fields[18:20], "owner's addresses")
	require.Equal(t, gameData(loopbackIP, host.relayPort), fields[10].Bytes, "owner's game data")
}

// createRoom has host create a game whose data embeds stale endpoint and
// join it, and returns the room ID and the owner's room record.
func createRoom(t *testing.T, host *relayPlayer, stale netip.AddrPort) (string, gs.Value) {
	t.Helper()
	fields := create("8")
	fields[6] = gs.B(gameData(stale.Addr().String(), int(stale.Port())))
	send(host.lobby, "12", fields...)
	roomID := recv(host.lobby)[1].Items[1].Items[0].Text
	send(host.lobby, "24", joinRoom(roomID)...)
	expect(host.lobby, gs.S("38"), gs.L(gs.S("24"), strs(roomID, "")))
	own := expectPrefix(host.lobby, "53", roomID)
	return roomID, own[1].Items[2]
}

// forwardBothWays sends opaque datagrams each way between a and b and checks
// that each arrives from the sender's relay socket.
func forwardBothWays(t *testing.T, a, b *relayPlayer) {
	t.Helper()
	fixture := append([]byte("opaque-r6-fixture\x00"), make([]byte, 128)...)
	for i := range 128 {
		fixture[18+i] = byte(i)
	}
	for _, pair := range [][2]*relayPlayer{{a, b}, {b, a}} {
		sender, target := pair[0], pair[1]
		for _, packet := range [][]byte{fixture, {}} {
			sendUDP(t, sender.game, packet, relaySocket(target.relayPort))
			delivered, from := mustRecvUDP(t, target.game)
			require.Equal(t, packet, delivered, "%s to %s", sender.name, target.name)
			require.Equal(t, relaySocket(sender.relayPort), from, "%s to %s source", sender.name, target.name)
		}
	}
}

func TestRelayedRoomRecordsMemberEventsAndTwoWayUDP(t *testing.T) {
	r := newRelayHarness(t, 2)
	host := r.player("RelayHost")
	guest := r.player("RelayGuest")
	require.Len(t, guest.members, 1, "members before the guest's data")
	requireRelayedMember(t, guest.members[0], host, "1")
	requireRelayedMember(t, recv(host.lobby), guest, "1")
	require.NotEqual(t, host.relayPort, guest.relayPort)

	// The host embeds a stale endpoint (PCSX2's emulated address); every
	// copy of the game data names the host's relay endpoint instead.
	roomID, own := createRoom(t, host, netip.MustParseAddrPort("192.0.2.100:3658"))
	requireOwnerListing(t, own, roomID, host)
	listing := expectPrefix(guest.lobby, "53", "1", "256")
	require.Len(t, listing[1].Items[3].Items, 1, "listing %s", servicetest.Show(listing))
	requireRelayedListing(t, listing[1].Items[3].Items[0], roomID, host)
	requireRelayedMember(t, recv(guest.lobby), host, roomID)

	// Operation 33 (game port, local address) and 31 (new game data) are
	// relayed again.
	send(host.lobby, "33", gs.S(roomID), gs.B(nil), gs.S("3658"), gs.S("203.0.113.120"))
	expect(host.lobby, gs.S("38"), gs.L(gs.S("33"), strs(roomID)))
	send(host.lobby, "31", gs.S(roomID), gs.B(gameData("192.0.2.100", 3658)))
	expect(host.lobby, gs.S("38"), gs.L(gs.S("31"), strs(roomID)))

	send(guest.lobby, "24", joinRoom(roomID)...)
	expect(guest.lobby, gs.S("38"), gs.L(gs.S("24"), strs(roomID, "")))
	requireRelayedListing(t, expectPrefix(guest.lobby, "53", roomID)[1].Items[2], roomID, host)
	requireRelayedMember(t, recv(guest.lobby), host, roomID)
	requireRelayedMember(t, recv(host.lobby), guest, roomID)
	// The join callback republishes the record (0x00404300 -> 0x004013a0).
	send(guest.lobby, "42", gs.B(guest.record))
	expect(guest.lobby, gs.S("38"), strs("42"))

	// The guest's first datagrams wait until the host's PERMIT PING opens
	// the reverse path; then both flow.
	sendUDP(t, guest.game, []byte("early join"), relaySocket(host.relayPort))
	expectNoUDP(t, host.game)
	sendUDP(t, host.game, []byte("PERMIT PING"), relaySocket(guest.relayPort))
	packet, from := mustRecvUDP(t, guest.game)
	require.Equal(t, "PERMIT PING", string(packet))
	require.Equal(t, relaySocket(host.relayPort), from, "permit source")
	packet, from = mustRecvUDP(t, host.game)
	require.Equal(t, "early join", string(packet))
	require.Equal(t, relaySocket(guest.relayPort), from, "early join source")
	forwardBothWays(t, guest, host)

	send(guest.lobby, "8", gs.S(roomID))
	expect(guest.lobby, gs.S("38"), gs.L(gs.S("8"), strs(roomID)))
	sendUDP(t, guest.game, []byte("after leave"), relaySocket(host.relayPort))
	expectNoUDP(t, host.game)
}

// The engine relays N players; R6 rooms hold up to 64 (Registration). Both
// guests share the relay address in every record and differ only by port.
func TestThreePlayerRelayedRoom(t *testing.T) {
	r := newRelayHarness(t, 3)
	host := r.player("RelayHost")
	first := r.player("RelayGuestOne")
	requireRelayedMember(t, recv(host.lobby), first, "1")
	second := r.player("RelayGuestTwo")
	require.Len(t, second.members, 2, "members before the second guest's data")
	requireRelayedMember(t, recv(host.lobby), second, "1")
	requireRelayedMember(t, recv(first.lobby), second, "1")
	require.ElementsMatch(t, r.ports, []int{host.relayPort, first.relayPort, second.relayPort})

	roomID, _ := createRoom(t, host, netip.MustParseAddrPort("192.0.2.100:3658"))
	for _, g := range []*relayPlayer{first, second} {
		expectPrefix(g.lobby, "53", "1", "256")
		requireRelayedMember(t, recv(g.lobby), host, roomID)
	}
	send(first.lobby, "24", joinRoom(roomID)...)
	expect(first.lobby, gs.S("38"), gs.L(gs.S("24"), strs(roomID, "")))
	expectPrefix(first.lobby, "53", roomID)
	requireRelayedMember(t, recv(first.lobby), host, roomID)
	requireRelayedMember(t, recv(host.lobby), first, roomID)
	requireRelayedMember(t, recv(second.lobby), first, roomID)

	send(second.lobby, "24", joinRoom(roomID)...)
	expect(second.lobby, gs.S("38"), gs.L(gs.S("24"), strs(roomID, "")))
	expectPrefix(second.lobby, "53", roomID)
	// The room's members, owner first: equal addresses, distinct endpoints.
	seen := map[string]netip.AddrPort{}
	for range 2 {
		event := recv(second.lobby)
		name := event[1].Items[0].Text
		member := map[string]*relayPlayer{host.name: host, first.name: first}[name]
		require.NotNil(t, member, "member %s", servicetest.Show(event))
		requireRelayedMember(t, event, member, roomID)
		parsed, err := relayCodec.PlayerEndpoint(event[1].Items[5].Bytes)
		require.NoError(t, err)
		seen[name] = netip.AddrPortFrom(parsed.Address, uint16(parsed.Port))
	}
	require.Equal(t, map[string]netip.AddrPort{host.name: host.endpoint(), first.name: first.endpoint()}, seen)
	requireRelayedMember(t, recv(host.lobby), second, roomID)
	requireRelayedMember(t, recv(first.lobby), second, roomID)

	// The host's PERMIT PING waits for each guest's first datagram.
	for _, g := range []*relayPlayer{first, second} {
		sendUDP(t, host.game, []byte("PERMIT PING"), relaySocket(g.relayPort))
		expectNoUDP(t, g.game)
		sendUDP(t, g.game, []byte("join"), relaySocket(host.relayPort))
		packet, from := mustRecvUDP(t, host.game)
		require.Equal(t, "join", string(packet))
		require.Equal(t, relaySocket(g.relayPort), from)
		packet, from = mustRecvUDP(t, g.game)
		require.Equal(t, "PERMIT PING", string(packet))
		require.Equal(t, relaySocket(host.relayPort), from)
		forwardBothWays(t, g, host)
	}
	// Each guest's datagrams reach only their destination.
	expectNoUDP(t, first.game)
	expectNoUDP(t, second.game)
}

// The retail order: both players prove their game sockets at sign-in, before
// the parent join; the relay holds those proofs until their operation 42,
// then carries a room created and joined through it.
func TestSignInNATProofsCarryARelayedRoom(t *testing.T) {
	r := newRelayHarness(t, 2)
	host := r.signedInPlayer("EarlyHost")
	guest := r.signedInPlayer("EarlyGuest")
	require.Len(t, guest.members, 1, "members before the guest's data")
	requireRelayedMember(t, guest.members[0], host, "1")
	requireRelayedMember(t, recv(host.lobby), guest, "1")
	require.ElementsMatch(t, r.ports, []int{host.relayPort, guest.relayPort})

	roomID, own := createRoom(t, host, netip.MustParseAddrPort("192.0.2.100:3658"))
	requireOwnerListing(t, own, roomID, host)
	listing := expectPrefix(guest.lobby, "53", "1", "256")
	requireRelayedListing(t, listing[1].Items[3].Items[0], roomID, host)
	requireRelayedMember(t, recv(guest.lobby), host, roomID)
	send(guest.lobby, "24", joinRoom(roomID)...)
	expect(guest.lobby, gs.S("38"), gs.L(gs.S("24"), strs(roomID, "")))
	requireRelayedListing(t, expectPrefix(guest.lobby, "53", roomID)[1].Items[2], roomID, host)
	requireRelayedMember(t, recv(guest.lobby), host, roomID)
	requireRelayedMember(t, recv(host.lobby), guest, roomID)
	send(guest.lobby, "42", gs.B(guest.record))
	expect(guest.lobby, gs.S("38"), strs("42"))

	sendUDP(t, host.game, []byte("PERMIT PING"), relaySocket(guest.relayPort))
	expectNoUDP(t, guest.game)
	sendUDP(t, guest.game, []byte("join"), relaySocket(host.relayPort))
	packet, from := mustRecvUDP(t, host.game)
	require.Equal(t, "join", string(packet))
	require.Equal(t, relaySocket(guest.relayPort), from, "join source")
	packet, from = mustRecvUDP(t, guest.game)
	require.Equal(t, "PERMIT PING", string(packet))
	require.Equal(t, relaySocket(host.relayPort), from, "permit source")
	forwardBothWays(t, guest, host)
}

// R6's default adaptive mode. NAT discovery runs once per sign-in; its proof
// keeps a lease in reserve while NAT reports the observed endpoint. The
// first guest joins direct and leaves without operation 34, which relays the
// open room at the host's lease at once; the next guest's join goes through
// the relay with no new NAT probe.
func TestAdaptiveRelaysTheHostAfterADirectFailure(t *testing.T) {
	r := newModeHarness(t, 3, "adaptive", relay.ModeAdaptive)
	host := r.signedInPlayer("DirectHost")
	first := r.signedInPlayer("DirectGuest")
	requireDirectMember(t, recv(host.lobby), first, "1")
	late := r.signedInPlayer("LateGuest")
	requireDirectMember(t, recv(host.lobby), late, "1")
	requireDirectMember(t, recv(first.lobby), late, "1")

	direct := gameData(loopbackIP, host.relayPort)
	fields := create("8")
	fields[6] = gs.B(direct)
	send(host.lobby, "12", fields...)
	roomID := recv(host.lobby)[1].Items[1].Items[0].Text
	send(host.lobby, "24", joinRoom(roomID)...)
	expect(host.lobby, gs.S("38"), gs.L(gs.S("24"), strs(roomID, "")))
	require.Equal(t, direct, expectPrefix(host.lobby, "53", roomID)[1].Items[2].Items[10].Bytes, "direct game data")
	for _, g := range []*relayPlayer{first, late} {
		expectPrefix(g.lobby, "53", "1", "256")
		requireDirectMember(t, recv(g.lobby), host, roomID)
	}

	// 1. The first guest joins direct and leaves without operation 34.
	send(first.lobby, "24", joinRoom(roomID)...)
	expect(first.lobby, gs.S("38"), gs.L(gs.S("24"), strs(roomID, "")))
	require.Equal(t, direct, expectPrefix(first.lobby, "53", roomID)[1].Items[2].Items[10].Bytes, "direct game data")
	requireDirectMember(t, recv(first.lobby), host, roomID)
	requireDirectMember(t, recv(host.lobby), first, roomID)
	requireDirectMember(t, recv(late.lobby), first, roomID)
	send(first.lobby, "8", gs.S(roomID))
	for {
		if got := recv(first.lobby); got[0].Is("38") {
			titletest.RequireValues(t, []gs.Value{gs.S("38"), gs.L(gs.S("8"), strs(roomID))}, got, "leave reply")
			break
		}
	}
	var room lobby.Room
	r.h.Locked(func() { room = *r.h.Title.Lobby.ActiveRoom(roomIDNumber(t, roomID)) })
	require.True(t, room.Relayed(), "room not relayed after the failure")
	hostRelay, err := strconv.Atoi(room.GamePort)
	require.NoError(t, err)
	require.Contains(t, r.ports, hostRelay, "host lease")
	require.Equal(t, gameData(relayAddress, hostRelay), room.Info, "relayed game data")
	// The lobby lists the relayed room again and re-announces its host.
	listing := expectPrefix(late.lobby, "53", "1", "256")
	requireRelayedListing(t, listing[1].Items[3].Items[0], roomID, &relayPlayer{relayPort: hostRelay})
	titletest.RequireValues(t, []gs.Value{gs.S("50"), gs.L(gs.S(host.name), gs.S("0"), gs.S(roomID),
		gs.S(relayAddress), gs.S(relayAddress), gs.B(playerRecord(relayAddress, hostRelay)), gs.S("0"))}, recv(late.lobby),
		"re-announced host")
	for _, c := range []*servicetest.Client{host.lobby, late.lobby} {
		require.True(t, recv(c)[0].Is("51"), "guest left the room")
		require.True(t, recv(c)[0].Is("50"), "guest back in the lobby")
	}

	// 2. The next guest joins through the relay.
	send(late.lobby, "24", joinRoom(roomID)...)
	expect(late.lobby, gs.S("38"), gs.L(gs.S("24"), strs(roomID, "")))
	require.Equal(t, gameData(relayAddress, hostRelay), expectPrefix(late.lobby, "53", roomID)[1].Items[2].Items[10].Bytes,
		"joined game data")
	seenHost := recv(late.lobby)
	titletest.RequireValues(t, []gs.Value{gs.S("50"), gs.L(gs.S(host.name), gs.S("0"), gs.S(roomID),
		gs.S(relayAddress), gs.S(relayAddress), gs.B(playerRecord(relayAddress, hostRelay)), gs.S("0"))}, seenHost, "host")
	seenLate := recv(host.lobby)
	parsed, err := relayCodec.PlayerEndpoint(seenLate[1].Items[5].Bytes)
	require.NoError(t, err)
	require.Equal(t, relayAddress, parsed.Address.String(), "late guest at the relay")
	lateRelay := parsed.Port
	require.Contains(t, r.ports, lateRelay)
	require.NotEqual(t, hostRelay, lateRelay)
	titletest.RequireValues(t, []gs.Value{gs.S("50"), gs.L(gs.S(late.name), gs.S("0"), gs.S(roomID),
		gs.S(relayAddress), gs.S(relayAddress), gs.B(playerRecord(relayAddress, lateRelay)), gs.S("0"))}, seenLate, "late guest")
	send(late.lobby, "42", gs.B(late.record))
	expect(late.lobby, gs.S("38"), strs("42"))

	sendUDP(t, host.game, []byte("PERMIT PING"), relaySocket(lateRelay))
	expectNoUDP(t, late.game)
	sendUDP(t, late.game, []byte("join"), relaySocket(hostRelay))
	packet, from := mustRecvUDP(t, host.game)
	require.Equal(t, "join", string(packet))
	require.Equal(t, relaySocket(lateRelay), from, "join source")
	packet, from = mustRecvUDP(t, late.game)
	require.Equal(t, "PERMIT PING", string(packet))
	require.Equal(t, relaySocket(hostRelay), from, "permit source")
	host.relayPort, late.relayPort = hostRelay, lateRelay
	forwardBothWays(t, late, host)
}

// requireDirectMember checks event 50 for member unchanged: its own address
// and the observed endpoint it published.
func requireDirectMember(t *testing.T, event []gs.Value, member *relayPlayer, group string) {
	t.Helper()
	titletest.RequireValues(t, []gs.Value{gs.S("50"), gs.L(gs.S(member.name), gs.S("0"), gs.S(group),
		gs.S(loopbackIP), gs.S(loopbackIP), gs.B(member.record), gs.S("0"))}, event)
}

func roomIDNumber(t *testing.T, id string) int {
	t.Helper()
	n, ok := lobby.RoomNumber(gs.S(id))
	require.True(t, ok, "room ID %q", id)
	return n
}

// A record that does not name the player's NAT-proved lease closes the
// publishing connection (relay.ErrNoProof).
func TestUnprovedR6PlayerDataClosesTheConnection(t *testing.T) {
	r := newRelayHarness(t, 2)
	r.h.CreateAccount("Unproved", password)
	lob := r.enterParent("Unproved")
	send(lob, "42", gs.B(playerRecord(relayAddress, r.ports[0])))
	lob.ExpectClosed()
}

// A room whose game data is not the 84 bytes R6 lists cannot be relayed;
// the owner's connection closes before the room is activated.
func TestRelayedRoomNeedsR6GameData(t *testing.T) {
	r := newRelayHarness(t, 2)
	host := r.player("RelayHost")
	send(host.lobby, "12", create("8")...)
	host.lobby.ExpectClosed()
}
