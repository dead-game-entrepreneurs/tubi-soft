package relay_test

// Ports the socket half of internal/games/rod/relay_socket_test.go
// (tests/test_rod_rooms.py RodNatTests, tests/test_rod_relay.py
// RodRelaySocketTests): the real NAT discovery service and relay over
// loopback UDP. The lobby is a fake here; the router+lobby versions need the
// wave-2 integration harness.

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/rod"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/srp"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/nat"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/relay"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/relaytest"
)

const relayAddress = "203.0.113.9"

func loopbackUDP(t *testing.T) *net.UDPConn {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	return conn
}

func port(conn *net.UDPConn) int { return conn.LocalAddr().(*net.UDPAddr).Port }

// serveNAT runs a discovery service on a loopback socket.
func serveNAT(t *testing.T, mapper nat.Mapper) netip.AddrPort {
	t.Helper()
	conn := loopbackUDP(t)
	d := nat.New(nat.Options{Allowed: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")},
		BigEndian: true, Mapper: mapper}, relaytest.QuietLog())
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
	var ne net.Error
	require.Error(t, err, "unexpected datagram %q", packet)
	require.True(t, errors.As(err, &ne) && ne.Timeout(), "unexpected datagram %q (%v)", packet, err)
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
	encoded, _ := gs.Encode([]gs.Value{gs.S("1"), gs.L(gs.S("7"), gs.S(username), gs.S(rod.Info.Product), gs.S(rod.Info.SDKVersion))})
	payload, _ := gs.XOREncrypt(encoded)
	header, _ := gs.Header{Size: gs.HeaderSize + len(payload), Priority: 1, MessageType: 0xdd, Sender: 8, Receiver: 2}.Encode()
	frame := append(header, payload...)
	request := append(srp.Header{Signature: 0x1234, Size: uint16(len(frame)), Flags: srp.IDENT}.Append(nil), frame...)
	sendUDP(t, control, finished(t, request), server)
	packet, _ := mustRecvUDP(t, control)
	reply := natFields(t, packet)
	require.True(t, reply[0].Is("2"), "token reply %v", reply)
	require.True(t, reply[1].Items[0].Is("7"), "token reply %v", reply)
	require.True(t, reply[1].Items[2].Is(strconv.Itoa(int(server.Port()))), "token reply %v", reply)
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
	require.True(t, reply[0].Is("3"), "address reply %v", reply)
	require.True(t, reply[1].Items[0].Is("7"), "address reply %v", reply)
	address, err := strconv.ParseUint(reply[1].Items[1].Text, 10, 32)
	require.NoError(t, err, "address reply %v", reply)
	mapped, err := strconv.Atoi(reply[1].Items[2].Text)
	require.NoError(t, err, "address reply %v", reply)
	return uint32(address), mapped
}

func TestNativeNATRequestTokenAndHostOrderAddress(t *testing.T) {
	server := serveNAT(t, nil)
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
func relayPorts(t *testing.T) int {
	t.Helper()
	for range 50 {
		first := loopbackUDP(t)
		p := port(first)
		first.Close()
		if p >= 65535 {
			continue
		}
		second, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: p + 1})
		if err != nil {
			continue
		}
		second.Close()
		return p
	}
	require.FailNow(t, "no consecutive free UDP ports")
	return 0
}

type socketPlayer struct {
	member    *lobby.LobbyMember
	game      *net.UDPConn
	relayPort int
}

func relayEndpoint(port int) netip.AddrPort {
	return netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(port))
}

func TestNATProofsConfirmationAndTwoWayUDPOverSockets(t *testing.T) {
	first := relayPorts(t)
	cfg, err := relay.LoadConfig(relaytest.Env(map[string]string{
		"TUBISOFT_ROD_RELAY_MODE": "relay", "TUBISOFT_ROD_RELAY_BIND_IP": "127.0.0.1",
		"TUBISOFT_ROD_RELAY_ADVERTISE_IP": relayAddress,
		"TUBISOFT_ROD_RELAY_FIRST_PORT":   strconv.Itoa(first), "TUBISOFT_ROD_RELAY_LAST_PORT": strconv.Itoa(first + 1),
	}), rod.RelayEnvPrefix, "127.0.0.1", true, nil)
	require.NoError(t, err)
	rt := relaytest.NewRuntime()
	lob := &relaytest.Lobby{Rooms: map[int]*lobby.Room{}}
	r := relay.New(rt, cfg, lob, rod.RelayCodec{})
	require.NoError(t, r.Start(context.Background()))
	t.Cleanup(r.Close)
	server := serveNAT(t, r.Observe)

	player := func(name string) *socketPlayer {
		t.Helper()
		m := &lobby.LobbyMember{Name: name, Product: rod.Info.Product, Address: "127.0.0.1", Send: func([]gs.Value) {},
			Group: "1", Lobby: "1"}
		rt.Mu.Lock()
		lob.Members = append(lob.Members, m)
		rt.Mu.Unlock()
		// Native SYN/token/probe flow over actual UDP sockets. No direct
		// call into the relay can create or admit this mapping.
		control, gameSocket := loopbackUDP(t), loopbackUDP(t)
		address, mapped := natLookup(t, server, control, gameSocket, name)
		require.Equal(t, binary.BigEndian.Uint32(netip.MustParseAddr(relayAddress).AsSlice()), address, "mapped address")
		require.Contains(t, []int{first, first + 1}, mapped, "mapped port")
		require.NotEqual(t, port(gameSocket), mapped, "mapped port")
		rt.Mu.Lock()
		info, err := r.Confirm(m, relaytest.PlayerInfo(relayAddress, mapped))
		m.Info = info
		rt.Mu.Unlock()
		require.NoError(t, err)
		sendUDP(t, control, finished(t, srp.Header{Signature: 0x1234, Flags: srp.IDENT | srp.FIN, Segment: 1, Ack: 2}.Append(nil)), server)
		return &socketPlayer{member: m, game: gameSocket, relayPort: mapped}
	}
	host, guest := player("RelayHost"), player("RelayGuest")

	rt.Mu.Lock()
	room := &lobby.Room{RoomSpec: lobby.RoomSpec{Product: rod.Info.Product, Info: relaytest.SessionInfo(7777), GamePort: "7777"},
		ID: -1, Owner: storage.Fold(host.member.Name), PeerIP: "127.0.0.1", Active: true,
		Members: map[lobby.Member]struct{}{}}
	err = r.Room(room)
	rt.Mu.Unlock()
	require.NoError(t, err)
	require.Equal(t, relayAddress, room.PublicAddress, "advertised address")
	require.Equal(t, strconv.Itoa(host.relayPort), room.GamePort, "advertised port")
	require.Equal(t, host.relayPort, int(binary.LittleEndian.Uint16(room.Info[32:])), "advertised session port")
	rt.Mu.Lock()
	lob.Rooms[room.ID] = room
	room.Members[lobby.Member{IP: "127.0.0.1", User: storage.Fold(host.member.Name)}] = struct{}{}
	host.member.Group = "-1"
	rt.Mu.Unlock()
	// Knowing the room's advertisement grants no relay access.
	sendUDP(t, guest.game, []byte("before join"), relayEndpoint(host.relayPort))
	expectNoUDP(t, host.game)

	rt.Mu.Lock()
	room.Members[lobby.Member{IP: "127.0.0.1", User: storage.Fold(guest.member.Name)}] = struct{}{}
	guest.member.Group = "-1"
	r.MembershipChanged(guest.member)
	rt.Mu.Unlock()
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
	for _, pair := range [][2]*socketPlayer{{guest, host}, {host, guest}} {
		sender, target := pair[0], pair[1]
		for _, packet := range [][]byte{fixture, {}} {
			sendUDP(t, sender.game, packet, relayEndpoint(target.relayPort))
			delivered, from := mustRecvUDP(t, target.game)
			require.Equal(t, string(packet), string(delivered), "delivered")
			require.Equal(t, relayEndpoint(sender.relayPort), from, "delivered source")
		}
	}
	rt.Mu.Lock()
	guest.member.Group = "1"
	r.MembershipChanged(guest.member)
	rt.Mu.Unlock()
	sendUDP(t, guest.game, []byte("after leave"), relayEndpoint(host.relayPort))
	expectNoUDP(t, host.game)
}
