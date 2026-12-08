package rod_test

// Ports tests/test_rod_rooms.py RodNatTests and tests/test_rod_relay.py
// RodRelaySocketTests: the real NAT discovery service and relay over loopback
// UDP, with the assembled title in process. The relay is wired exactly as
// internal/server does when TUBISOFT_ROD_RELAY_MODE=relay (newRelayHarness).

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/rod"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/srp"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/nat"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/relay"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/servicetest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/title/titletest"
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
	if err != nil {
		t.Fatal(err)
	}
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
	if _, err := conn.WriteToUDPAddrPort(packet, to); err != nil {
		t.Fatal(err)
	}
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
	if err != nil {
		t.Fatal(err)
	}
	return packet, from
}

func expectNoUDP(t *testing.T, conn *net.UDPConn) {
	t.Helper()
	packet, _, err := recvUDP(t, conn, 50*time.Millisecond)
	var ne net.Error
	if err == nil || !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("unexpected datagram %q (%v)", packet, err)
	}
}

func finished(t *testing.T, packet []byte) []byte {
	t.Helper()
	out, err := srp.FinishDatagram(packet)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func natFields(t *testing.T, packet []byte) []gs.Value {
	t.Helper()
	h, err := gs.DecodeHeader(packet[srp.HeaderSize : srp.HeaderSize+gs.HeaderSize])
	if err != nil {
		t.Fatal(err)
	}
	plain, err := gs.XORDecrypt(packet[srp.HeaderSize+gs.HeaderSize : srp.HeaderSize+h.Size])
	if err != nil {
		t.Fatal(err)
	}
	fields, err := gs.Decode(plain)
	if err != nil {
		t.Fatal(err)
	}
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
	if !reply[0].Is("2") || !reply[1].Items[0].Is("7") || !reply[1].Items[2].Is(strconv.Itoa(int(server.Port()))) {
		t.Fatalf("token reply %s", servicetest.Show(reply))
	}
	// 0x0043dc30 applies htonl to this number and sends those four bytes.
	word, err := strconv.ParseUint(reply[1].Items[1].Text, 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	token := binary.BigEndian.AppendUint32(nil, uint32(word))
	sendUDP(t, control, finished(t, srp.Header{Signature: 0x1234, Flags: srp.IDENT | srp.ACK, Segment: 0xffff, Ack: 1}.Append(nil)), server)
	sendUDP(t, gameSocket, token, server)
	if echoed, _ := mustRecvUDP(t, gameSocket); string(echoed) != string(token) {
		t.Fatalf("echo %v", echoed)
	}
	packet, _ = mustRecvUDP(t, control)
	reply = natFields(t, packet)
	if !reply[0].Is("3") || !reply[1].Items[0].Is("7") {
		t.Fatalf("address reply %s", servicetest.Show(reply))
	}
	address, err1 := strconv.ParseUint(reply[1].Items[1].Text, 10, 32)
	mapped, err2 := strconv.Atoi(reply[1].Items[2].Text)
	if err1 != nil || err2 != nil {
		t.Fatalf("address reply %s", servicetest.Show(reply))
	}
	return uint32(address), mapped
}

func TestNativeNATRequestTokenAndHostOrderAddress(t *testing.T) {
	server := serveNAT(t, newRod(t), nil)
	control, gameSocket := loopbackUDP(t), loopbackUDP(t)
	address, mapped := natLookup(t, server, control, gameSocket, "Fixture")
	if want := binary.BigEndian.Uint32([]byte{127, 0, 0, 1}); address != want || mapped != port(gameSocket) {
		t.Fatalf("reported %d:%d", address, mapped)
	}
	raw := make([]byte, rod.PlayerInfoBytes)
	raw[1] = 1
	binary.LittleEndian.PutUint32(raw[4:], address)
	binary.LittleEndian.PutUint16(raw[8:], uint16(mapped))
	if parsed, _ := rod.DecodePlayerInfo(raw); parsed.Address.String() != "127.0.0.1" {
		t.Fatalf("decoded %v", parsed.Address)
	}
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
	t.Fatal("no consecutive free UDP ports")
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
	ports [2]int
	relay *relay.Relay
}

// newRelayHarness enables 187's forced relay the way internal/server does:
// load <Prefix>_* through relay.LoadConfig, create the relay on the title's
// runtime and lobby with the title's codec, attach it to the lobby, start
// its sockets, and serve NAT discovery with the relay as its Mapper.
func newRelayHarness(t *testing.T) *relayHarness {
	first := relayPorts(t)
	values := map[string]string{
		"TUBISOFT_ROD_RELAY_MODE": "relay", "TUBISOFT_ROD_RELAY_BIND_IP": "127.0.0.1",
		"TUBISOFT_ROD_RELAY_ADVERTISE_IP": relayAddress,
		"TUBISOFT_ROD_RELAY_FIRST_PORT":   strconv.Itoa(first), "TUBISOFT_ROD_RELAY_LAST_PORT": strconv.Itoa(first + 1),
	}
	h := newRod(t, titletest.WithEnv(values))
	spec := h.Title.Services.Relay
	if spec == nil {
		t.Fatal("187 has no relay")
	}
	cfg, err := relay.LoadConfig(lookup(values), spec.Prefix, "127.0.0.1", true, nil)
	if err != nil || cfg == nil {
		t.Fatalf("relay config %+v %v", cfg, err)
	}
	r := &relayHarness{t: t, h: h, ports: [2]int{first, first + 1}}
	r.relay = relay.New(h.RT, cfg, h.Title.Lobby, spec.Codec)
	h.Locked(func() { h.Title.Lobby.AttachRelay(r.relay) })
	ctx, cancel := context.WithCancel(context.Background())
	if err := r.relay.Start(ctx); err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		r.relay.Close()
	})
	r.nat = serveNAT(t, h, r.relay.Observe)
	return r
}

func lookup(env map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		v, ok := env[name]
		return v, ok
	}
}

func (r *relayHarness) player(name string) *relayPlayer {
	t := r.t
	t.Helper()
	p := enterLobby(t, r.h, name)
	// Native SYN/token/probe flow over actual UDP sockets. No direct call
	// into the relay can create or admit this mapping.
	control, gameSocket := loopbackUDP(t), loopbackUDP(t)
	address, mapped := natLookup(t, r.nat, control, gameSocket, name)
	if want := binary.BigEndian.Uint32(netip.MustParseAddr(relayAddress).AsSlice()); address != want {
		t.Fatalf("mapped address %d", address)
	}
	if (mapped != r.ports[0] && mapped != r.ports[1]) || mapped == port(gameSocket) {
		t.Fatalf("mapped port %d", mapped)
	}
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
		if !gs.EqualValues(room[18:20], game.Strs(relayAddress, relayAddress)) {
			t.Fatalf("advertised %s", servicetest.Show(room[18:20]))
		}
		if got := binary.LittleEndian.Uint16(room[10].Bytes[32:]); int(got) != host.relayPort {
			t.Fatalf("session port %d", got)
		}
	}
	event(t, guest.Client) // host room membership
	host.Send(0xd1, join(rid, "private")...)
	event(t, host.Client)
	own := event(t, host.Client)
	if !own[0].Is("50") || string(own[1].Items[5].Bytes) != string(playerInfo(clientIP, host.relayPort, true)) {
		t.Fatalf("host self view %s", servicetest.Show(own))
	}
	event(t, host.Client)
	// Knowing a protected room's advertisement grants no relay access.
	sendUDP(t, guest.game, []byte("before join"), relayEndpoint(host.relayPort))
	expectNoUDP(t, host.game)
	guest.Send(0xd1, join(rid, "wrong")...)
	receive(t, guest.Client, failed("24", game.Strs("11", rid, "")...)...)
	guest.Send(0xd1, join(rid, "private")...)
	event(t, guest.Client)
	own = event(t, guest.Client)
	if !own[0].Is("50") || string(own[1].Items[5].Bytes) != string(playerInfo(clientIP, guest.relayPort, true)) {
		t.Fatalf("guest self view %s", servicetest.Show(own))
	}
	event(t, guest.Client)
	joined := event(t, host.Client)
	if string(joined[1].Items[5].Bytes) != string(playerInfo(relayAddress, guest.relayPort, true)) {
		t.Fatalf("guest seen by host %s", servicetest.Show(joined))
	}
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
	if packet, from := mustRecvUDP(t, guest.game); string(packet) != "permit" || from != relayEndpoint(host.relayPort) {
		t.Fatalf("permit %q from %v", packet, from)
	}
	if packet, from := mustRecvUDP(t, host.game); string(packet) != "early join" || from != relayEndpoint(guest.relayPort) {
		t.Fatalf("early join %q from %v", packet, from)
	}
	fixture := append([]byte("opaque-game-fixture\x00"), make([]byte, 128)...)
	for i := range 128 {
		fixture[20+i] = byte(i)
	}
	for _, pair := range [][2]*relayPlayer{{guest, host}, {host, guest}} {
		sender, target := pair[0], pair[1]
		for _, packet := range [][]byte{fixture, {}} {
			sendUDP(t, sender.game, packet, relayEndpoint(target.relayPort))
			delivered, from := mustRecvUDP(t, target.game)
			if string(delivered) != string(packet) || from != relayEndpoint(sender.relayPort) {
				t.Fatalf("delivered %q from %v", delivered, from)
			}
		}
	}
	heartbeat(t, guest.wait)
	guest.Send(0xd1, gs.S("8"), gs.L(gs.S(rid)))
	event(t, guest.Client)
	sendUDP(t, guest.game, []byte("after leave"), relayEndpoint(host.relayPort))
	expectNoUDP(t, host.game)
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
