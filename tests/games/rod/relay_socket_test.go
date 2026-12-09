package rod_test

// Ports tests/test_rod_rooms.py RodNatTests and tests/test_rod_relay.py
// RodRelaySocketTests: the real NAT discovery service and relay over loopback
// UDP, with the assembled title in process. The relay is wired exactly as
// internal/server does when TUBISOFT_ROD_RELAY_MODE=relay (newRelayHarness).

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
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/rod"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/srp"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/nat"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/relay"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/servicetest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/titletest"
)

const relayAddress = "203.0.113.9"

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

func port(conn *net.UDPConn) int { return conn.LocalAddr().(*net.UDPAddr).Port }

// serveNAT runs the title's NAT discovery service on a loopback socket.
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
	return netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(port(conn)))
}

func sendUDP(t *testing.T, conn *net.UDPConn, packet []byte, to netip.AddrPort) {
	t.Helper()
	_, err := conn.WriteToUDPAddrPort(packet, to)
	require.NoError(t, err)
}

func recvUDP(t *testing.T, conn *net.UDPConn, timeout time.Duration) ([]byte, netip.AddrPort, error) {
	t.Helper()
	buf := make([]byte, 4096)
	conn.SetReadDeadline(time.Now().Add(timeout))
	n, from, err := conn.ReadFromUDPAddrPort(buf)
	return buf[:n], from, err
}

func mustRecvUDP(t *testing.T, conn *net.UDPConn) ([]byte, netip.AddrPort) {
	t.Helper()
	packet, from, err := recvUDP(t, conn, 2*time.Second)
	require.NoError(t, err)
	return packet, from
}

func expectNoUDP(t *testing.T, conn *net.UDPConn) {
	t.Helper()
	packet, _, err := recvUDP(t, conn, 50*time.Millisecond)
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
	encoded, _ := gs.Encode([]gs.Value{gs.S("1"), gs.L(game.Strs("7", username, rod.Info.Product, rod.Info.SDKVersion)...)})
	payload, _ := gs.XOREncrypt(encoded)
	header, _ := gs.Header{Size: gs.HeaderSize + len(payload), Priority: 1, MessageType: 0xdd, Sender: 8, Receiver: 2}.Encode()
	frame := append(header, payload...)
	request := append(srp.Header{Signature: 0x1234, Size: uint16(len(frame)), Flags: srp.IDENT}.Append(nil), frame...)
	sendUDP(t, control, finished(t, request), server)
	packet, _ := mustRecvUDP(t, control)
	reply := natFields(t, packet)
	require.True(t, reply[0].Is("2") && reply[1].Items[0].Is("7") && reply[1].Items[2].Is(strconv.Itoa(int(server.Port()))),
		"token reply %s", servicetest.Show(reply))
	// 0x0043dc30 applies htonl to this number and sends those four bytes.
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
	return uint32(address), mapped
}

func TestNativeNATRequestTokenAndHostOrderAddress(t *testing.T) {
	server := serveNAT(t, newRod(t), nil)
	control, gameSocket := loopbackUDP(t), loopbackUDP(t)
	address, mapped := natLookup(t, server, control, gameSocket, "Fixture")
	require.Equal(t, binary.BigEndian.Uint32([]byte{127, 0, 0, 1}), address, "reported address")
	require.Equal(t, port(gameSocket), mapped, "reported port")
	raw := make([]byte, rod.PlayerInfoBytes)
	raw[1] = 1
	binary.LittleEndian.PutUint32(raw[4:], address)
	binary.LittleEndian.PutUint16(raw[8:], uint16(mapped))
	parsed, _ := rod.DecodePlayerInfo(raw)
	require.Equal(t, "127.0.0.1", parsed.Address.String(), "decoded")
}

// relayPorts finds two consecutive free loopback UDP ports.
func relayPorts(t *testing.T, n int) int {
	t.Helper()
	for range 50 {
		first := loopbackUDP(t)
		p := port(first)
		first.Close()
		if p+n-1 > 65535 {
			continue
		}
		var held []*net.UDPConn
		for next := p + 1; next < p+n; next++ {
			conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: next})
			if err != nil {
				break
			}
			held = append(held, conn)
		}
		for _, conn := range held {
			conn.Close()
		}
		if len(held) == n-1 {
			return p
		}
	}
	require.FailNow(t, "no consecutive free UDP ports")
	return 0
}

type relayPlayer struct {
	*player
	game      *net.UDPConn
	relayPort int
}

type relayHarness struct {
	t     *testing.T
	h     *titletest.Harness
	nat   netip.AddrPort
	ports []int
	relay *relay.Relay
}

// newRelayHarness enables 187's relay in the operator's forced mode
// (TUBISOFT_ROD_RELAY_MODE=relay).
func newRelayHarness(t *testing.T) *relayHarness {
	t.Helper()
	return newModeHarness(t, "relay", relay.ModeRelay, 2)
}

// newModeHarness enables 187's relay in the requested mode the way
// internal/server does: validate the relay configuration, create the relay
// on the title's runtime and lobby with the title's codec, attach it, start
// its sockets, and serve NAT discovery with the relay as its Mapper.
func newModeHarness(t *testing.T, requested string, want relay.Mode, ports int) *relayHarness {
	first := relayPorts(t, ports)
	h := newRod(t)
	conn := h.Title.Services.Connectivity
	require.NotNil(t, conn.Relay, "187 has no relay codec")
	mode, _, err := conn.Mode(rod.Info.Slug, requested)
	require.NoError(t, err)
	require.Equal(t, want, mode, "187 mode for %q", requested)
	cfg := &relay.Config{Bind: netip.MustParseAddr("127.0.0.1"), Address: netip.MustParseAddr(relayAddress),
		First: first, Last: first + ports - 1}
	if mode == relay.ModeAdaptive {
		cfg.Adaptive = conn.Adaptive
	}
	require.NoError(t, cfg.Validate(), "relay config")
	r := &relayHarness{t: t, h: h}
	for p := first; p <= cfg.Last; p++ {
		r.ports = append(r.ports, p)
	}
	r.relay = relay.New(h.RT, cfg, h.Title.Lobby, conn.Relay)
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

func (r *relayHarness) player(name string) *relayPlayer {
	t := r.t
	t.Helper()
	p := enterLobby(t, r.h, name)
	// Native SYN/token/probe flow over actual UDP sockets. No direct call
	// into the relay can create or admit this mapping.
	control, gameSocket := loopbackUDP(t), loopbackUDP(t)
	address, mapped := natLookup(t, r.nat, control, gameSocket, name)
	require.Equal(t, binary.BigEndian.Uint32(netip.MustParseAddr(relayAddress).AsSlice()), address, "mapped address")
	require.Contains(t, r.ports, mapped, "mapped port")
	require.NotEqual(t, port(gameSocket), mapped, "mapped port")
	p.info = playerInfo(relayAddress, mapped, true)
	p.Send(0xd1, gs.S("42"), gs.L(gs.B(p.info)))
	receive(t, p.Client, ok("42")...)
	sendUDP(t, control, finished(t, srp.Header{Signature: 0x1234, Flags: srp.IDENT | srp.FIN, Segment: 1, Ack: 2}.Append(nil)), r.nat)
	return &relayPlayer{player: p, game: gameSocket, relayPort: mapped}
}

func relayEndpoint(port int) netip.AddrPort {
	return netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(port))
}

func TestAuthenticatedNATProofsRoomAdvertisementAndTwoWayUDP(t *testing.T) {
	r := newRelayHarness(t)
	host := r.player("RelayHost")
	guest := r.player("RelayGuest")
	event(t, host.Client) // guest's parent member publication
	host.Send(0xd1, gs.S("12"), gs.L(createFields("private", sessionInfo(host.relayPort, 4, 1))...))
	rid := event(t, host.Client)[1].Items[1].Items[0].Text
	for _, p := range []*relayPlayer{host, guest} {
		e := event(t, p.Client)
		room := e[1].Items[3].Items[0].Items
		titletest.RequireValues(t, game.Strs(relayAddress, relayAddress), room[18:20], "advertised")
		require.Equal(t, host.relayPort, int(binary.LittleEndian.Uint16(room[10].Bytes[32:])), "session port")
	}
	event(t, guest.Client) // host room membership
	host.Send(0xd1, join(rid, "private")...)
	event(t, host.Client)
	own := event(t, host.Client)
	require.True(t, own[0].Is("50"), "host self view %s", servicetest.Show(own))
	require.Equal(t, playerInfo(clientIP, host.relayPort, true), own[1].Items[5].Bytes, "host self view %s", servicetest.Show(own))
	event(t, host.Client)
	// Knowing a protected room's advertisement grants no relay access.
	sendUDP(t, guest.game, []byte("before join"), relayEndpoint(host.relayPort))
	expectNoUDP(t, host.game)
	guest.Send(0xd1, join(rid, "wrong")...)
	receive(t, guest.Client, failed("24", game.Strs("11", rid, "")...)...)
	guest.Send(0xd1, join(rid, "private")...)
	event(t, guest.Client)
	own = event(t, guest.Client)
	require.True(t, own[0].Is("50"), "guest self view %s", servicetest.Show(own))
	require.Equal(t, playerInfo(clientIP, guest.relayPort, true), own[1].Items[5].Bytes, "guest self view %s", servicetest.Show(own))
	event(t, guest.Client)
	joined := event(t, host.Client)
	require.Equal(t, playerInfo(relayAddress, guest.relayPort, true), joined[1].Items[5].Bytes, "guest seen by host %s", servicetest.Show(joined))
	changed := append([]byte(nil), own[1].Items[5].Bytes...)
	changed[0] = 2
	guest.Send(0xd1, gs.S("42"), gs.L(gs.B(changed)))
	receive(t, guest.Client, ok("42")...)
	canonical := playerInfo(relayAddress, guest.relayPort, true)
	canonical[0] = 2
	receive(t, host.Client, gs.S("66"), gs.L(gs.S(guest.name), gs.B(canonical)))
	// PCSX2 and endpoint-dependent firewalls only admit a peer after an
	// outbound datagram opens that exact relay path. Preserve early joins
	// until the host's native permit opens its receive path.
	sendUDP(t, guest.game, []byte("early join"), relayEndpoint(host.relayPort))
	expectNoUDP(t, host.game)
	sendUDP(t, host.game, []byte("permit"), relayEndpoint(guest.relayPort))
	packet, from := mustRecvUDP(t, guest.game)
	require.Equal(t, "permit", string(packet))
	require.Equal(t, relayEndpoint(host.relayPort), from, "permit source")
	packet, from = mustRecvUDP(t, host.game)
	require.Equal(t, "early join", string(packet))
	require.Equal(t, relayEndpoint(guest.relayPort), from, "early join source")
	fixture := append([]byte("opaque-game-fixture\x00"), make([]byte, 128)...)
	for i := range 128 {
		fixture[20+i] = byte(i)
	}
	for _, pair := range [][2]*relayPlayer{{guest, host}, {host, guest}} {
		sender, target := pair[0], pair[1]
		for _, packet := range [][]byte{fixture, {}} {
			sendUDP(t, sender.game, packet, relayEndpoint(target.relayPort))
			delivered, from := mustRecvUDP(t, target.game)
			require.Equal(t, packet, delivered, "delivered")
			require.Equal(t, relayEndpoint(sender.relayPort), from, "delivered source")
		}
	}
	// The host's 0x87 introduction naming a member's marker reaches the guest naming the relay.
	marker := rod.Marker(uint16(guest.relayPort)).As4()
	sendUDP(t, host.game, introduction(marker, 3658), relayEndpoint(guest.relayPort))
	delivered, _ := mustRecvUDP(t, guest.game)
	require.Equal(t, introduction(netip.MustParseAddr(relayAddress).As4(), uint32(guest.relayPort)), delivered,
		"rewritten introduction")
	heartbeat(t, guest.wait)
	guest.Send(0xd1, gs.S("8"), gs.L(gs.S(rid)))
	event(t, guest.Client)
	sendUDP(t, guest.game, []byte("after leave"), relayEndpoint(host.relayPort))
	expectNoUDP(t, host.game)
}

// introduction encodes a reliable 0x87 datagram as 187's host sends it (0x00463560): introduced
// player 2, address bytes as given, port.
func introduction(address [4]byte, port uint32) []byte {
	body := []byte{1, 0x10, 0x20, 0x30, 0x40, 0x10, 0x20, 0x30, 0x40, 0x87, 1, 12, 0, 2, 0, 0, 0}
	body = append(body, address[:]...)
	body = binary.LittleEndian.AppendUint32(body, port)
	packet := append([]byte("GARANTEE"), 7, 0, 0, 0)
	for i, b := range body {
		packet = append(packet, b^rod.PacketKey[i%len(rod.PacketKey)])
	}
	return packet
}

func TestIntroductionRewrite(t *testing.T) {
	relayIP := netip.MustParseAddr(relayAddress)
	members := map[int]bool{32401: true, 32402: true}
	member := func(port int) bool { return members[port] }
	rewrite := func(packet []byte) []byte { return rod.RelayCodec{}.RewritePacket(packet, relayIP, member) }
	ip := relayIP.As4()
	hostOrder := [4]byte{ip[3], ip[2], ip[1], ip[0]}
	marker := rod.Marker(32402).As4()
	require.Equal(t, "198.18.126.146", rod.Marker(32402).String())
	// A marker in network order (the local-address branch), and in host order.
	require.Equal(t, introduction(ip, 32402), rewrite(introduction(marker, 3658)))
	require.Equal(t, introduction(hostOrder, 32402),
		rewrite(introduction([4]byte{marker[3], marker[2], marker[1], marker[0]}, 3658)))
	// A member's relay port at its real address (the private-address branch) gets the relay address.
	require.Equal(t, introduction(hostOrder, 32401), rewrite(introduction([4]byte{0x8d, 2, 168, 192}, 32401)))
	// Unchanged: already the relay, a marker or port of no member, other datagrams.
	require.Nil(t, rewrite(introduction(hostOrder, 32401)))
	require.Nil(t, rewrite(introduction(rod.Marker(32499).As4(), 3658)))
	require.Nil(t, rewrite(introduction([4]byte{192, 0, 2, 100}, 3658)))
	other := introduction(marker, 3658)
	other[12+9] ^= 0x87 ^ 0x83
	require.Nil(t, rewrite(other), "another message type")
	require.Nil(t, rewrite(append(introduction(marker, 3658), 0)), "another length")
	require.Nil(t, rewrite([]byte("opaque-game-fixture")))
}

// directPlayer joins the parent lobby, proves its game socket through NAT
// (187 probes on the parent join) and publishes the observed endpoint NAT
// reported in adaptive mode.
func (r *relayHarness) directPlayer(name string) *relayPlayer {
	t := r.t
	t.Helper()
	p := enterLobby(t, r.h, name)
	control, gameSocket := loopbackUDP(t), loopbackUDP(t)
	address, mapped := natLookup(t, r.nat, control, gameSocket, name)
	require.Equal(t, binary.BigEndian.Uint32(netip.MustParseAddr(clientIP).AsSlice()), address, "observed address")
	require.Equal(t, port(gameSocket), mapped, "observed port")
	p.info = playerInfo(clientIP, mapped, true)
	p.Send(0xd1, gs.S("42"), gs.L(gs.B(p.info)))
	receive(t, p.Client, ok("42")...)
	sendUDP(t, control, finished(t, srp.Header{Signature: 0x1234, Flags: srp.IDENT | srp.FIN, Segment: 1, Ack: 2}.Append(nil)), r.nat)
	return &relayPlayer{player: p, game: gameSocket, relayPort: mapped}
}

// until reads c's lobby events until one satisfies match, which it returns.
func until(t *testing.T, c *servicetest.Client, what string, match func([]gs.Value) bool) []gs.Value {
	t.Helper()
	for range 20 {
		if e := event(t, c); match(e) {
			return e
		}
	}
	require.FailNow(t, "no "+what)
	return nil
}

// memberEventOf matches event 50 for name.
func memberEventOf(name string) func([]gs.Value) bool {
	return func(e []gs.Value) bool { return e[0].Is("50") && len(e[1].Items) > 5 && e[1].Items[0].Is(name) }
}

// 187's default adaptive mode: a guest still in the room after the timeout
// counts as connected; one that leaves first is a failure, which relays the
// open room at the host's lease (held since its NAT proof) at once. The next
// guest goes through the relay with no new NAT probe.
func TestAdaptiveRelaysTheHostAfterADirectFailure(t *testing.T) {
	r := newModeHarness(t, "adaptive", relay.ModeAdaptive, 3)
	host := r.directPlayer("DirectHost")
	first := r.directPlayer("DirectGuest")
	late := r.directPlayer("LateGuest")
	seen := until(t, host.Client, "guest event", memberEventOf(first.name))
	titletest.RequireValues(t, []gs.Value{gs.S(clientIP), gs.S(clientIP), gs.B(first.info)}, seen[1].Items[3:6], "direct guest")
	host.Send(0xd1, gs.S("12"), gs.L(createFields("", sessionInfo(host.relayPort, 4, 1))...))
	rid := until(t, host.Client, "create reply", func(e []gs.Value) bool { return e[0].Is("38") })[1].Items[1].Items[0].Text
	host.Send(0xd1, join(rid, "")...)
	until(t, host.Client, "host join", func(e []gs.Value) bool { return e[0].Is("38") && e[1].Items[0].Is("24") })

	// 1. The first guest joins direct and leaves before the timeout.
	first.Send(0xd1, join(rid, "")...)
	until(t, first.Client, "guest join", func(e []gs.Value) bool { return e[0].Is("38") && e[1].Items[0].Is("24") })
	first.Send(0xd1, gs.S("8"), gs.L(gs.S(rid)))
	until(t, first.Client, "leave reply", func(e []gs.Value) bool { return e[0].Is("38") && e[1].Items[0].Is("8") })
	var room lobby.Room
	id, okID := lobby.RoomNumber(gs.S(rid))
	require.True(t, okID)
	r.h.Locked(func() { room = *r.h.Title.Lobby.ActiveRoom(id) })
	require.True(t, room.Relayed(), "room not relayed after the failure")
	hostRelay, err := strconv.Atoi(room.GamePort)
	require.NoError(t, err)
	require.Contains(t, r.ports, hostRelay, "host lease")
	require.Equal(t, hostRelay, int(binary.LittleEndian.Uint16(room.Info[32:])), "session port")

	// The lobby announces the relayed room and its owner again.
	listing := until(t, late.Client, "relayed listing", func(e []gs.Value) bool {
		return e[0].Is("53") && len(e[1].Items) > 3 && len(e[1].Items[3].Items) == 1 &&
			len(e[1].Items[3].Items[0].Items) == 20 && e[1].Items[3].Items[0].Items[18].Is(relayAddress)
	})
	require.Equal(t, hostRelay, int(binary.LittleEndian.Uint16(listing[1].Items[3].Items[0].Items[10].Bytes[32:])),
		"listed session port")
	seen = until(t, late.Client, "host seen by the late guest", memberEventOf(host.name))
	titletest.RequireValues(t, []gs.Value{gs.S(relayAddress), gs.S(relayAddress), gs.B(playerInfo(relayAddress, hostRelay, true))},
		seen[1].Items[3:6], "relayed host")

	// 2. The next guest joins through the relay.
	late.Send(0xd1, join(rid, "")...)
	until(t, late.Client, "late join", func(e []gs.Value) bool { return e[0].Is("38") && e[1].Items[0].Is("24") })
	seen = until(t, host.Client, "late guest seen by the host", memberEventOf(late.name))
	parsed, err := rod.DecodePlayerInfo(seen[1].Items[5].Bytes)
	require.NoError(t, err)
	require.Equal(t, relayAddress, parsed.Address.String())
	lateRelay := parsed.Port
	titletest.RequireValues(t, game.Strs(relayAddress, rod.Marker(uint16(lateRelay)).String()), seen[1].Items[3:5], "relayed guest")
	require.Contains(t, r.ports, lateRelay)
	require.NotEqual(t, hostRelay, lateRelay)

	sendUDP(t, late.game, []byte("early join"), relayEndpoint(hostRelay))
	expectNoUDP(t, host.game)
	sendUDP(t, host.game, []byte("permit"), relayEndpoint(lateRelay))
	packet, from := mustRecvUDP(t, late.game)
	require.Equal(t, "permit", string(packet))
	require.Equal(t, relayEndpoint(hostRelay), from, "permit source")
	packet, from = mustRecvUDP(t, host.game)
	require.Equal(t, "early join", string(packet))
	require.Equal(t, relayEndpoint(lateRelay), from, "early join source")
	sendUDP(t, host.game, []byte("race"), relayEndpoint(lateRelay))
	packet, _ = mustRecvUDP(t, late.game)
	require.Equal(t, "race", string(packet))
}

// rod_relay.py confirm raises ValueError for player data without a matching
// NAT proof, and router.py (lines 1089-1090 and 1428-1429) lets it close the
// publishing connection.
func TestUnprovedPlayerDataClosesTheConnection(t *testing.T) {
	r := newRelayHarness(t)
	p := enterLobby(t, r.h, "Unproved")
	p.Send(0xd1, gs.S("42"), gs.L(gs.B(playerInfo(relayAddress, r.ports[0], true))))
	p.ExpectClosed()
}

// router.py:1118-1119 calls relay.room before registry.activate; its
// ValueError closes the owner's connection and leaves the room inactive.
func TestRoomWithoutConfirmedOwnerEndpointIsNotCreated(t *testing.T) {
	r := newRelayHarness(t)
	owner := enterLobby(t, r.h, "Unconfirmed")
	owner.Send(0xd1, gs.S("12"), gs.L(createFields("", nil)...))
	owner.ExpectClosed()
}
