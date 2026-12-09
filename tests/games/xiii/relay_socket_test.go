package xiii_test

// XIII's relay end to end over loopback UDP (the operator's forced mode and
// the adaptive default), mirroring
// tests/games/rod/relay_socket_test.go: real NAT discovery through the
// relay's mapper, launcher registration of the NAT-reported port, the host's
// reliable-UDP login, the host's own lobby join, a guest join, and gameplay
// datagrams through the relay. The relay is wired as internal/server does in
// TUBISOFT_XIII_RELAY_MODE=relay, and unset (adaptive).

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/xiii"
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
	loopbackIP   = "127.0.0.1"
)

func loopbackUDP(t *testing.T) *net.UDPConn {
	t.Helper()
	return udpOn(t, loopbackIP)
}

// udpOn binds a UDP socket on ip; players get distinct loopback addresses because XIII's
// anonymous NAT lookups are matched to a player by address.
func udpOn(t *testing.T, ip string) *net.UDPConn {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP(ip)})
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	return conn
}

func udpPort(conn *net.UDPConn) int { return conn.LocalAddr().(*net.UDPAddr).Port }

func loopbackEndpoint(port int) netip.AddrPort {
	return netip.AddrPortFrom(netip.MustParseAddr(loopbackIP), uint16(port))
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

// srpFrames decodes the GS frames of one reliable-UDP datagram.
func srpFrames(t *testing.T, packet []byte) (srp.Header, [][]gs.Value) {
	t.Helper()
	h, err := srp.ParseHeader(packet)
	require.NoError(t, err)
	body := packet[srp.HeaderSize : srp.HeaderSize+int(h.Size)]
	var out [][]gs.Value
	for len(body) > 0 {
		gh, err := gs.DecodeHeader(body[:gs.HeaderSize])
		require.NoError(t, err)
		plain, err := gs.XORDecrypt(body[gs.HeaderSize:gh.Size])
		require.NoError(t, err)
		fields, err := gs.Decode(plain)
		require.NoError(t, err)
		out = append(out, fields)
		body = body[gh.Size:]
	}
	return h, out
}

// natLookup runs XIII's SYN/token/probe flow from control and game sockets
// and returns the reported endpoint (s_addr word, first octet low).
func natLookup(t *testing.T, server netip.AddrPort, control, gameSocket *net.UDPConn) netip.AddrPort {
	t.Helper()
	sendUDP(t, control, finished(t, syn()), server)
	mustRecvUDP(t, control)
	encoded, _ := gs.Encode([]gs.Value{gs.S("1"), gs.L(strs("7", xiii.Info.Product, xiii.Info.SDKVersion, xiii.Info.GameVersion)...)})
	payload, _ := gs.XOREncrypt(encoded)
	header, _ := gs.Header{Size: gs.HeaderSize + len(payload), Priority: 1, MessageType: 0xdd, Sender: 8, Receiver: 2}.Encode()
	frame := append(header, payload...)
	sendUDP(t, control, finished(t, append(srpHeader(srp.Header{Signature: 0x1234, Size: uint16(len(frame)), Flags: srp.IDENT}), frame...)), server)
	packet, _ := mustRecvUDP(t, control)
	_, replies := srpFrames(t, packet)
	reply := replies[0]
	require.True(t, reply[0].Is("2") && reply[1].Items[0].Is("7"), "token reply %s", servicetest.Show(reply))
	word, err := strconv.ParseUint(reply[1].Items[1].Text, 10, 32)
	require.NoError(t, err)
	token := binary.BigEndian.AppendUint32(nil, uint32(word))
	sendUDP(t, control, finished(t, srpHeader(srp.Header{Signature: 0x1234, Flags: srp.IDENT | srp.ACK, Segment: 0xffff, Ack: 1})), server)
	sendUDP(t, gameSocket, token, server)
	echoed, _ := mustRecvUDP(t, gameSocket)
	require.Equal(t, token, echoed, "echo")
	packet, _ = mustRecvUDP(t, control)
	_, replies = srpFrames(t, packet)
	reply = replies[0]
	require.True(t, reply[0].Is("3") && reply[1].Items[0].Is("7"), "address reply %s", servicetest.Show(reply))
	address, err := strconv.ParseUint(reply[1].Items[1].Text, 10, 32)
	require.NoError(t, err)
	mapped, err := strconv.Atoi(reply[1].Items[2].Text)
	require.NoError(t, err)
	sendUDP(t, control, finished(t, srpHeader(srp.Header{Signature: 0x1234, Flags: srp.IDENT | srp.FIN, Segment: 1, Ack: 2})), server)
	return netip.AddrPortFrom(netip.AddrFrom4([4]byte(binary.LittleEndian.AppendUint32(nil, uint32(address)))), uint16(mapped))
}

// relayPorts finds two consecutive free loopback UDP ports.
func relayPorts(t *testing.T, n int) int {
	t.Helper()
	for range 50 {
		first := loopbackUDP(t)
		p := udpPort(first)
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

type relayRig struct {
	h     *titletest.Harness
	ports []int
	nat   netip.AddrPort
	host  netip.AddrPort
}

// newRelayRig is newModeRig in the operator's forced mode
// (TUBISOFT_XIII_RELAY_MODE=relay).
func newRelayRig(t *testing.T) *relayRig {
	t.Helper()
	return newModeRig(t, "relay", relay.ModeRelay, 2)
}

// newModeRig assembles XIII, starts its relay in the requested mode as
// internal/server does, serves NAT discovery with the relay as its Mapper
// and serves the host channel on a loopback socket.
func newModeRig(t *testing.T, requested string, want relay.Mode, ports int) *relayRig {
	first := relayPorts(t, ports)
	h := titletest.New(t, xiii.Definition(), nil)
	conn := h.Title.Services.Connectivity
	mode, _, err := conn.Mode(xiii.Info.Slug, requested)
	require.NoError(t, err)
	require.Equal(t, want, mode, "XIII mode for %q", requested)
	cfg := &relay.Config{Bind: netip.MustParseAddr(loopbackIP), Address: netip.MustParseAddr(relayAddress),
		First: first, Last: first + ports - 1}
	if mode == relay.ModeAdaptive {
		cfg.Adaptive = conn.Adaptive
	}
	require.NoError(t, cfg.Validate())
	r := relay.New(h.RT, cfg, h.Title.Lobby, conn.Relay)
	h.Locked(func() { h.Title.AttachRelay(r) })
	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, r.Start(ctx))

	natConn := loopbackUDP(t)
	discovery := nat.New(nat.Options{Allowed: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")},
		BigEndian: h.Title.Services.NATBigEndian, Anonymous: h.Title.Services.NATAnonymous, Mapper: r.Observe}, h.RT.Log)
	hostConn := loopbackUDP(t)
	done := make(chan struct{}, 2)
	go func() { discovery.Serve(ctx, natConn); done <- struct{}{} }()
	go func() { h.Title.HostChannel.Serve(ctx, hostConn); done <- struct{}{} }()
	t.Cleanup(func() {
		cancel()
		<-done
		<-done
		r.Close()
	})
	rig := &relayRig{h: h, nat: loopbackEndpoint(udpPort(natConn)), host: loopbackEndpoint(udpPort(hostConn))}
	for p := first; p <= cfg.Last; p++ {
		rig.ports = append(rig.ports, p)
	}
	return rig
}

// relayRegistration is XIII's 0xd5 registration of a NAT-reported game port.
func relayRegistration(port int) []gs.Value {
	p := strconv.Itoa(port)
	return []gs.Value{gs.S("12"), gs.S("1"), gs.L(
		gs.S("launcher"), gs.S("1"), gs.S("Relayed"), gs.S(xiii.Info.Product), gs.S("6"), gs.S("16"), gs.S("0"),
		gs.B([]byte("2?17?20?10?N?8:"+p)), gs.B([]byte{0}), gs.S(""), gs.S("1.0"), gs.S(xiii.Info.SDKVersion),
		gs.S("8208"), gs.S("203.0.113.110"), gs.S(p), gs.B(nil))}
}

func TestForcedRelayLauncherHostGuestAndTwoWayUDP(t *testing.T) {
	rig := newRelayRig(t)
	h := rig.h
	relayIP := netip.MustParseAddr(relayAddress)

	// The host signs in on the launcher, then proves its game socket's
	// mapping before registering: NAT reports a relay lease at the host's own address, since
	// 0x00382670 takes its LAN branch (alternate address, own port 7777) when GAME_STARTED's
	// host address equals the NAT address.
	h.CreateAccount("Host", "fixture-password")
	l := h.Connect(loopbackIP, servicetest.LauncherPort)
	l.Handshake()
	l.SendEncrypted(0x66, strs("Host", "fixture-password", "1.0")...)
	l.Expect(0x26, gs.B([]byte{0x66}), gs.L(gs.S("")))
	hostGame := loopbackUDP(t)
	hostLease := natLookup(t, rig.nat, loopbackUDP(t), hostGame)
	require.Equal(t, netip.MustParseAddr(loopbackIP), hostLease.Addr(), "host NAT address: its own")
	require.Contains(t, rig.ports, int(hostLease.Port()), "host NAT port")
	l.Send(0xd5, relayRegistration(int(hostLease.Port()))...)
	expectRegistered(l, "1000")
	l.Close()

	// The host channel login activates the room; the registration's port
	// confirms the host's lease, so the room advertises the relay.
	control := loopbackUDP(t)
	sendUDP(t, control, finished(t, syn()), rig.host)
	mustRecvUDP(t, control)
	sendUDP(t, control, finished(t, hostRequest(0, 0xd2, strs("Host", "1000"))), rig.host)
	packet, _ := mustRecvUDP(t, control)
	_, replies := srpFrames(t, packet)
	require.Len(t, replies, 1, "host login")
	titletest.RequireValues(t, []gs.Value{gs.S("210"), gs.L(strs("1", "1000")...)}, replies[0], "host login")
	lease := strconv.Itoa(int(hostLease.Port()))
	h.Locked(func() {
		room := h.Title.Lobby.ActiveRoom(1000)
		require.NotNil(t, room)
		require.True(t, room.Relayed(), "room not relayed")
		require.Equal(t, relayAddress, room.HostAddress())
		require.Equal(t, relayAddress, room.HostLocalAddress())
		require.Equal(t, lease, room.GamePort)
		require.Equal(t, "2?17?20?10?N?8:"+lease, string(room.Info))
		require.Equal(t, loopbackIP, room.PeerIP, "ownership stays real")
	})
	started := []gs.Value{gs.S("56"), gs.L(gs.S("1000"), gs.B(nil), gs.S(lease), gs.S(relayAddress), gs.S(relayAddress))}

	// The host joins its own room over TCP with empty player data.
	hostLobby := h.PlainLobbyLogin(loopbackIP, "Host", strs("1", "", "", "")...)
	hostLobby.Send(0xd1, op("24", strs("1000", "", "0", "0", xiii.Info.Product)...)...)
	expectLobby(hostLobby, op("38", gs.S("24"), gs.L(gs.S("1000"))))
	_, record := hostLobby.Receive()
	titletest.RequireValues(t, strs(relayAddress, relayAddress), record[1].Items[2].Items[18:20], "room record")
	hostLobby.Send(0xd1, op("42", gs.B(nil))...)
	expectLobby(hostLobby, op("38", gs.S("42")))
	expectLobby(hostLobby, started)

	// The guest proves its mapping before joining and publishes the
	// NAT-reported port as its player data.
	h.CreateAccount("Guest", "fixture-password")
	// The guest shares the host's address, as two consoles in one household do.
	const guestIP = loopbackIP
	guestLobby := h.PlainLobbyLogin(guestIP, "Guest", strs("1", "", "", "")...)
	guestGame := udpOn(t, guestIP)
	guestLease := natLookup(t, rig.nat, udpOn(t, guestIP), guestGame)
	require.Equal(t, netip.MustParseAddr(guestIP), guestLease.Addr(), "guest NAT address: its own")
	require.NotEqual(t, relayIP, guestLease.Addr(), "GAME_STARTED's relay address must differ from the guest's NAT address")
	require.Contains(t, rig.ports, int(guestLease.Port()), "guest NAT port")
	require.NotEqual(t, hostLease.Port(), guestLease.Port())
	guestLobby.Send(0xd1, op("24", strs("1000", "", "0", "0", xiii.Info.Product)...)...)
	expectLobby(guestLobby, op("38", gs.S("24"), gs.L(gs.S("1000"))))
	guestLobby.Receive() // room record
	guestInfo := le32(uint32(guestLease.Port()))
	guestLobby.Send(0xd1, op("42", gs.B(guestInfo))...)
	expectLobby(guestLobby, op("38", gs.S("42")))
	expectLobby(guestLobby, started)

	// The host learns the guest at the relay: 50 names the relay address,
	// 66 the guest's relay port.
	packet, _ = mustRecvUDP(t, control)
	notice, events := srpFrames(t, packet)
	require.Len(t, events, 2, "host events")
	titletest.RequireValues(t, []gs.Value{gs.S("50"), gs.L(gs.S("Guest"), gs.S("0"), gs.S("1000"), gs.S(relayAddress),
		gs.S(relayAddress), gs.B(nil), gs.S("0"))}, events[0], "event 50")
	titletest.RequireValues(t, []gs.Value{gs.S("66"), gs.L(gs.S("Guest"), gs.B(guestInfo))}, events[1], "event 66")
	sendUDP(t, control, finished(t, srpHeader(srp.Header{Signature: 0x1234, Flags: srp.IDENT | srp.ACK, Segment: 0xffff,
		Ack: notice.Segment})), rig.host)
	h.Locked(func() { require.Len(t, h.Title.Lobby.RelayPeers(), 2, "one peer per player") })

	// The host opens the guest with NAT\0 (held until the guest's path is
	// open), the guest dials the room's endpoint, then gameplay flows.
	sendUDP(t, hostGame, []byte("NAT\x00"), loopbackEndpoint(int(guestLease.Port())))
	expectNoUDP(t, guestGame)
	sendUDP(t, guestGame, []byte("HELLO"), loopbackEndpoint(int(hostLease.Port())))
	packet, from := mustRecvUDP(t, hostGame)
	require.Equal(t, "HELLO", string(packet))
	require.Equal(t, loopbackEndpoint(int(guestLease.Port())), from, "guest seen at its relay port")
	packet, from = mustRecvUDP(t, guestGame)
	require.Equal(t, "NAT\x00", string(packet))
	require.Equal(t, loopbackEndpoint(int(hostLease.Port())), from, "host seen at its relay port")
	fixture := make([]byte, 512)
	for i := range fixture {
		fixture[i] = byte(i)
	}
	for _, pair := range [][2]*net.UDPConn{{guestGame, hostGame}, {hostGame, guestGame}} {
		sender, target := pair[0], pair[1]
		to, source := guestLease, hostLease
		if sender == guestGame {
			to, source = hostLease, guestLease
		}
		for _, payload := range [][]byte{fixture, {}} {
			sendUDP(t, sender, payload, loopbackEndpoint(int(to.Port())))
			delivered, from := mustRecvUDP(t, target)
			require.Equal(t, payload, delivered)
			require.Equal(t, loopbackEndpoint(int(source.Port())), from)
		}
	}

	// A guest that left is no longer forwarded.
	guestLobby.Send(0xd1, op("8", gs.S("1000"))...)
	expectLobby(guestLobby, op("38", gs.S("8"), gs.L(gs.S("1000"))))
	sendUDP(t, guestGame, []byte("after leave"), loopbackEndpoint(int(hostLease.Port())))
	expectNoUDP(t, hostGame)
	var room *lobby.Room
	h.Locked(func() { room = h.Title.Lobby.ActiveRoom(1000) })
	require.NotNil(t, room, "the room survives its guest")
}

// In forced mode a launcher host whose registration names a port NAT did not
// report is refused at login: its room stays pending and unlisted. A
// registration of the NAT-reported port then activates relayed.
func TestForcedRelayRefusesARoomWithoutTheOwnersLease(t *testing.T) {
	rig := newRelayRig(t)
	h := rig.h
	h.CreateAccount("Host", "fixture-password")
	l := h.Connect(loopbackIP, servicetest.LauncherPort)
	l.Handshake()
	l.SendEncrypted(0x66, strs("Host", "fixture-password", "1.0")...)
	l.Expect(0x26, gs.B([]byte{0x66}), gs.L(gs.S("")))
	hostLease := natLookup(t, rig.nat, loopbackUDP(t), loopbackUDP(t))
	l.Send(0xd5, relayRegistration(7777)...)
	expectRegistered(l, "1000")
	control := loopbackUDP(t)
	sendUDP(t, control, finished(t, syn()), rig.host)
	mustRecvUDP(t, control)
	sendUDP(t, control, finished(t, hostRequest(0, 0xd2, strs("Host", "1000"))), rig.host)
	expectNoUDP(t, control)
	h.Locked(func() {
		require.Nil(t, h.Title.Lobby.ActiveRoom(1000), "room activated without the relay")
		require.True(t, h.Title.Router.Handoffs().Valid(loopbackIP, "host"), "refused login consumed the handoff")
	})

	l.Send(0xd5, relayRegistration(int(hostLease.Port()))...)
	expectRegistered(l, "1001")
	sendUDP(t, control, finished(t, hostRequest(1, 0xd2, strs("Host", "1001"))), rig.host)
	packet, _ := mustRecvUDP(t, control)
	_, replies := srpFrames(t, packet)
	require.Len(t, replies, 1, "host login")
	titletest.RequireValues(t, []gs.Value{gs.S("210"), gs.L(strs("1", "1001")...)}, replies[0], "host login")
	h.Locked(func() {
		room := h.Title.Lobby.ActiveRoom(1001)
		require.NotNil(t, room)
		require.True(t, room.Relayed())
		require.Equal(t, strconv.Itoa(int(hostLease.Port())), room.GamePort)
	})
}

// hostEvents reads host-channel datagrams on control, acknowledging each,
// until one carries an event satisfying match; it returns that datagram's
// events.
func hostEvents(t *testing.T, rig *relayRig, control *net.UDPConn, what string, match func([]gs.Value) bool) [][]gs.Value {
	t.Helper()
	for range 20 {
		packet, _ := mustRecvUDP(t, control)
		header, events := srpFrames(t, packet)
		if header.Size > 0 {
			sendUDP(t, control, finished(t, srpHeader(srp.Header{Signature: 0x1234, Flags: srp.IDENT | srp.ACK,
				Segment: 0xffff, Ack: header.Segment})), rig.host)
		}
		for _, e := range events {
			if match(e) {
				return events
			}
		}
	}
	require.FailNow(t, "no "+what)
	return nil
}

// XIII's default adaptive mode: XIII sends no game-connected report, so a
// guest still in the room after the timeout counts as connected and one that
// leaves first is a failure. NAT reports the observed endpoint and keeps a
// lease in reserve; the failure relays the open room at the host's lease at
// once, and the next guest goes through the relay with no new probe by the
// host.
func TestAdaptiveRelaysTheHostAfterADirectFailure(t *testing.T) {
	rig := newModeRig(t, "adaptive", relay.ModeAdaptive, 3)
	h := rig.h
	h.CreateAccount("Host", "fixture-password")
	l := h.Connect(loopbackIP, servicetest.LauncherPort)
	l.Handshake()
	l.SendEncrypted(0x66, strs("Host", "fixture-password", "1.0")...)
	l.Expect(0x26, gs.B([]byte{0x66}), gs.L(gs.S("")))
	hostGame := loopbackUDP(t)
	hostNAT := natLookup(t, rig.nat, loopbackUDP(t), hostGame)
	require.Equal(t, loopbackEndpoint(udpPort(hostGame)), hostNAT, "host NAT reply: the observed endpoint")
	l.Send(0xd5, relayRegistration(int(hostNAT.Port()))...)
	expectRegistered(l, "1000")
	l.Close()
	control := loopbackUDP(t)
	sendUDP(t, control, finished(t, syn()), rig.host)
	mustRecvUDP(t, control)
	sendUDP(t, control, finished(t, hostRequest(0, 0xd2, strs("Host", "1000"))), rig.host)
	mustRecvUDP(t, control)
	direct := strconv.Itoa(int(hostNAT.Port()))
	h.Locked(func() {
		room := h.Title.Lobby.ActiveRoom(1000)
		require.NotNil(t, room)
		require.False(t, room.Relayed(), "a direct room relayed")
		require.Equal(t, direct, room.GamePort)
	})
	hostLobby := h.PlainLobbyLogin(loopbackIP, "Host", strs("1", "", "", "")...)
	hostLobby.Send(0xd1, op("24", strs("1000", "", "0", "0", xiii.Info.Product)...)...)
	expectLobby(hostLobby, op("38", gs.S("24"), gs.L(gs.S("1000"))))
	hostLobby.Receive()
	hostLobby.Send(0xd1, op("42", gs.B(nil))...)
	expectLobby(hostLobby, op("38", gs.S("42")))
	hostLobby.Receive() // GAME_STARTED

	// guest proves its game socket, joins and publishes the reported port.
	guests := 0
	guest := func(name string) (*servicetest.Client, *net.UDPConn, []byte, []gs.Value) {
		t.Helper()
		guests++
		ip := fmt.Sprintf("127.0.0.%d", guests+1)
		h.CreateAccount(name, "fixture-password")
		c := h.PlainLobbyLogin(ip, name, strs("1", "", "", "")...)
		game := udpOn(t, ip)
		reported := natLookup(t, rig.nat, udpOn(t, ip), game)
		require.Equal(t, netip.AddrPortFrom(netip.MustParseAddr(ip), uint16(udpPort(game))), reported, "%s NAT reply", name)
		c.Send(0xd1, op("24", strs("1000", "", "0", "0", xiii.Info.Product)...)...)
		expectLobby(c, op("38", gs.S("24"), gs.L(gs.S("1000"))))
		c.Receive() // room record
		info := le32(uint32(reported.Port()))
		c.Send(0xd1, op("42", gs.B(info))...)
		expectLobby(c, op("38", gs.S("42")))
		_, started := c.Receive()
		return c, game, info, started
	}

	// 1. The first guest joins direct and leaves before the timeout.
	firstLobby, _, firstInfo, started := guest("First")
	titletest.RequireValues(t, []gs.Value{gs.S("56"), gs.L(gs.S("1000"), gs.B(nil), gs.S(direct), gs.S(loopbackIP),
		gs.S("203.0.113.110"))}, started, "direct GAME_STARTED")
	events := hostEvents(t, rig, control, "first guest's events", func(e []gs.Value) bool { return e[0].Is("66") })
	titletest.RequireValues(t, []gs.Value{gs.S("66"), gs.L(gs.S("First"), gs.B(firstInfo))}, events[len(events)-1],
		"direct event 66")
	firstLobby.Send(0xd1, op("8", gs.S("1000"))...)
	expectLobby(firstLobby, op("38", gs.S("8"), gs.L(gs.S("1000"))))
	var hostLease string
	h.Locked(func() {
		room := h.Title.Lobby.ActiveRoom(1000)
		require.True(t, room.Relayed(), "room not relayed after the failure")
		hostLease = room.GamePort
		require.Equal(t, "2?17?20?10?N?8:"+hostLease, string(room.Info))
	})
	leasePort, err := strconv.Atoi(hostLease)
	require.NoError(t, err)
	require.Contains(t, rig.ports, leasePort)

	// 2. The next guest's join reads the relay; the host sees it at its lease.
	_, lateGame, lateInfo, started := guest("Late")
	titletest.RequireValues(t, []gs.Value{gs.S("56"), gs.L(gs.S("1000"), gs.B(nil), gs.S(hostLease), gs.S(relayAddress),
		gs.S(relayAddress))}, started, "relayed GAME_STARTED")
	events = hostEvents(t, rig, control, "late guest's events", func(e []gs.Value) bool {
		return e[0].Is("66") && e[1].Items[0].Is("Late")
	})
	var latePort uint32
	for _, e := range events {
		switch {
		case e[0].Is("50"):
			titletest.RequireValues(t, strs(relayAddress, relayAddress), e[1].Items[3:5], "event 50 addresses")
		case e[0].Is("66"):
			latePort = binary.LittleEndian.Uint32(e[1].Items[1].Bytes)
		}
	}
	require.Contains(t, rig.ports, int(latePort), "late guest's lease")
	require.NotEqual(t, lateInfo, le32(latePort), "the host sees the lease, not the observed port")

	sendUDP(t, hostGame, []byte("NAT\x00"), loopbackEndpoint(int(latePort)))
	expectNoUDP(t, lateGame)
	sendUDP(t, lateGame, []byte("HELLO"), loopbackEndpoint(leasePort))
	packet, from := mustRecvUDP(t, hostGame)
	require.Equal(t, "HELLO", string(packet))
	require.Equal(t, loopbackEndpoint(int(latePort)), from)
	packet, from = mustRecvUDP(t, lateGame)
	require.Equal(t, "NAT\x00", string(packet))
	require.Equal(t, loopbackEndpoint(leasePort), from)
	sendUDP(t, hostGame, []byte("WELCOME"), loopbackEndpoint(int(latePort)))
	packet, _ = mustRecvUDP(t, lateGame)
	require.Equal(t, "WELCOME", string(packet))
}
