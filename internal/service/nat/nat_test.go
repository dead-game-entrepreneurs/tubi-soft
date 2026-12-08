package nat

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/srp"
)

type sent struct {
	packet []byte
	peer   netip.AddrPort
}

type harness struct {
	*Service
	sent []sent
	now  time.Time
	logs bytes.Buffer
}

func start(t *testing.T, bigEndian bool, mapper Mapper) *harness {
	t.Helper()
	h := &harness{now: time.Unix(1_000_000, 0)}
	h.Service = New(Options{Allowed: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}, BigEndian: bigEndian, Mapper: mapper},
		slog.New(slog.NewTextHandler(&h.logs, nil)))
	h.Now = func() time.Time { return h.now }
	h.port = 30002
	h.send = func(packet []byte, peer netip.AddrPort) { h.sent = append(h.sent, sent{packet, peer}) }
	return h
}

func (h *harness) last() sent { return h.sent[len(h.sent)-1] }

func (h *harness) handshake(peer netip.AddrPort) {
	h.receive(srp.Window{10, 0x1234, 0, 536}.Append(srp.Header{Size: 8, Flags: srp.IDENT | srp.SYN}.Append(nil)), peer)
}

func (h *harness) ack(peer netip.AddrPort, sequence uint16) {
	h.receive(srp.Header{Signature: 0x1234, Flags: srp.IDENT | srp.ACK, Segment: 0xffff, Ack: sequence}.Append(nil), peer)
}

func controlRequest(requestID string, segment uint16) []byte {
	encoded, _ := gs.Encode([]gs.Value{gs.S("1"), gs.L(gs.S(requestID), gs.S("XIIIPS2US"), gs.S("1.0"), gs.S("XIIIPS21.0"))})
	payload, _ := gs.XOREncrypt(encoded)
	header, _ := gs.Header{Size: gs.HeaderSize + len(payload), Priority: 1, MessageType: 0xdd, Sender: 8, Receiver: 2}.Encode()
	frame := append(header, payload...)
	return append(srp.Header{Signature: 0x1234, Size: uint16(len(frame)), Flags: srp.IDENT, Segment: segment}.Append(nil), frame...)
}

func fields(t *testing.T, packet []byte) (gs.Header, []gs.Value) {
	t.Helper()
	header, err := gs.DecodeHeader(packet[srp.HeaderSize : srp.HeaderSize+gs.HeaderSize])
	if err != nil {
		t.Fatal(err)
	}
	plain, err := gs.XORDecrypt(packet[srp.HeaderSize+gs.HeaderSize : srp.HeaderSize+header.Size])
	if err != nil {
		t.Fatal(err)
	}
	values, err := gs.Decode(plain)
	if err != nil {
		t.Fatal(err)
	}
	return header, values
}

func sequence(packet []byte) uint16 {
	h, _ := srp.ParseHeader(packet)
	return h.Segment
}

// checksumValid: XIII saves the received checksum, overwrites that word with
// its negotiated seed, then recalculates and compares (0x01d52384). An
// odd-length packet does not have the usual Checksum(full packet) == 0
// invariant.
func checksumValid(packet []byte) bool {
	h, _ := srp.ParseHeader(packet)
	return h.Checksum == srp.Checksum(append([]byte{0, 0}, packet[2:]...))
}

func tokenOf(t *testing.T, packet []byte) []byte {
	t.Helper()
	_, body := fields(t, packet)
	n, err := strconv.ParseUint(body[1].Items[1].Text, 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	return binary.BigEndian.AppendUint32(nil, uint32(n))
}

var controlPeer = netip.MustParseAddrPort("192.0.2.2:1026")

func gamePeer(ip string, port uint16) netip.AddrPort {
	return netip.AddrPortFrom(netip.MustParseAddr(ip), port)
}

func fixedToken(h *harness, token [4]byte) { h.newToken = func() [4]byte { return token } }

func TestOddSizedNATReplyIsAlignedWithoutChangingItsTokenOrDeclaredLength(t *testing.T) {
	h := start(t, false, nil)
	h.handshake(controlPeer)
	token := [4]byte{0xde, 0xad, 0xbe, 0xef}
	fixedToken(h, token)
	h.receive(controlRequest("7", 0), controlPeer)
	packet := h.last().packet
	header, body := fields(t, packet)
	declared, _ := srp.ParseHeader(packet)
	if int(declared.Size) != header.Size || srp.HeaderSize+header.Size != 45 || len(packet) != 46 || packet[45] != 0 {
		t.Fatalf("packet %x", packet)
	}
	want := []gs.Value{gs.S("2"), gs.L(gs.S("7"), gs.S(strconv.FormatUint(uint64(binary.BigEndian.Uint32(token[:])), 10)), gs.S("30002"))}
	if !gs.EqualValues(body, want) || !checksumValid(packet) {
		t.Fatalf("body %v", body)
	}
	h.receive(token[:], gamePeer("192.0.2.2", 7777))
	if len(h.last().packet)%2 != 0 {
		t.Fatal("address reply is not aligned")
	}
}

func TestLostPortAndAddressRepliesAreRetriedIdenticallyUntilAcknowledged(t *testing.T) {
	h := start(t, false, nil)
	h.handshake(controlPeer)
	h.receive(controlRequest("7", 0), controlPeer)
	port := h.last()
	count := len(h.sent)
	h.retryPending()
	if len(h.sent) != count {
		t.Fatal("retried before the interval")
	}
	h.now = h.now.Add(RetryInterval)
	h.retryPending()
	if len(h.sent) != count+1 || !bytes.Equal(h.last().packet, port.packet) || h.last().peer != port.peer {
		t.Fatal("port reply not retried identically")
	}
	h.ack(controlPeer, sequence(port.packet))
	count = len(h.sent)
	h.now = h.now.Add(RetryInterval)
	h.retryPending()
	if len(h.sent) != count {
		t.Fatal("acknowledged port reply retried")
	}

	h.receive(tokenOf(t, port.packet), gamePeer("192.0.2.2", 7777))
	address := h.last()
	count = len(h.sent)
	h.now = h.now.Add(RetryInterval)
	h.retryPending()
	if len(h.sent) != count+1 || !bytes.Equal(h.last().packet, address.packet) || h.last().peer != address.peer {
		t.Fatal("address reply not retried identically")
	}
	h.ack(controlPeer, sequence(address.packet))
	count = len(h.sent)
	h.now = h.now.Add(RetryInterval)
	h.retryPending()
	if len(h.sent) != count {
		t.Fatal("acknowledged address reply retried")
	}
}

func TestRetriesAreBoundedAndDoNotKeepDeadOrRemovedSessionsAlive(t *testing.T) {
	h := start(t, false, nil)
	h.handshake(controlPeer)
	h.receive(controlRequest("7", 0), controlPeer)
	original := h.last()
	lastSeen := h.sessions[controlPeer].lastSeen
	count := len(h.sent)
	for range MaxRetries + 2 {
		h.now = h.now.Add(RetryInterval)
		h.retryPending()
	}
	if len(h.sent) != count+MaxRetries {
		t.Fatalf("sent %d retries", len(h.sent)-count)
	}
	for _, s := range h.sent[count:] {
		if !bytes.Equal(s.packet, original.packet) || s.peer != original.peer {
			t.Fatal("retry differs")
		}
	}
	if !h.sessions[controlPeer].lastSeen.Equal(lastSeen) {
		t.Fatal("retries extended the session")
	}

	h.handshake(controlPeer)
	h.receive(controlRequest("7", 0), controlPeer)
	count = len(h.sent)
	h.now = h.now.Add(SessionLifetime + time.Second)
	h.retryPending()
	if len(h.sent) != count {
		t.Fatal("dead session retried")
	}
	h.remove(controlPeer, "closed")
	h.retryPending()
	if len(h.sent) != count {
		t.Fatal("removed session retried")
	}
}

func TestCorrelatedGameProbeStopsPortRetriesEvenWithoutItsAck(t *testing.T) {
	h := start(t, false, nil)
	h.handshake(controlPeer)
	h.receive(controlRequest("7", 0), controlPeer)
	h.receive(tokenOf(t, h.last().packet), gamePeer("192.0.2.2", 7777))
	address := h.last()
	count := len(h.sent)
	h.now = h.now.Add(RetryInterval)
	h.retryPending()
	if len(h.sent) != count+1 || !bytes.Equal(h.last().packet, address.packet) {
		t.Fatalf("retries %d", len(h.sent)-count)
	}
}

func TestDiagnosticsDistinguishUnacknowledgedAndCompletedLookupsWithoutLoggingTokens(t *testing.T) {
	h := start(t, false, nil)
	token := [4]byte{0xde, 0xad, 0xbe, 0xef}
	fixedToken(h, token)
	h.handshake(controlPeer)
	h.receive(controlRequest("7", 0), controlPeer)
	h.remove(controlPeer, "idle-timeout")
	h.handshake(controlPeer)
	h.receive(controlRequest("7", 0), controlPeer)
	h.ack(controlPeer, sequence(h.last().packet))
	h.receive(token[:], gamePeer("192.0.2.2", 7777))
	h.ack(controlPeer, sequence(h.last().packet))
	h.remove(controlPeer, "closed")
	log := h.logs.String()
	for _, want := range []string{"subtype=2 request=7", "port_acks=0 game_endpoints=0 address_acks=0",
		"NAT port reply acknowledged", "NAT address reply acknowledged", "port_acks=1 game_endpoints=1 address_acks=1"} {
		if !strings.Contains(log, want) {
			t.Errorf("log lacks %q", want)
		}
	}
	for _, private := range []string{fmt.Sprint(token[:]), fmt.Sprintf("%q", token[:]), hex.EncodeToString(token[:]),
		strconv.FormatUint(uint64(binary.BigEndian.Uint32(token[:])), 10)} {
		if strings.Contains(log, private) {
			t.Errorf("log contains %q", private)
		}
	}
}

func TestReportsGameSocketEndpointOnlyAfterItsCorrelatedProbe(t *testing.T) {
	h := start(t, false, nil)
	game := gamePeer("192.0.2.2", 7777)
	h.handshake(controlPeer)
	request := controlRequest("7", 0)
	h.receive(request, controlPeer)
	if len(h.sent) != 2 {
		t.Fatalf("sent %d", len(h.sent))
	}
	response := h.last()
	header, body := fields(t, response.packet)
	if header.MessageType != 0xdd || header.Sender != 2 || header.Receiver != 8 || !body[0].Is("2") ||
		!body[1].Items[0].Is("7") || !body[1].Items[2].Is("30002") || !checksumValid(response.packet) ||
		response.peer != controlPeer {
		t.Fatalf("port reply %+v %v", header, body)
	}
	token := tokenOf(t, response.packet)
	h.receive(token, gamePeer("192.0.2.3", 7777))
	if len(h.sent) != 2 {
		t.Fatal("probe from another address answered")
	}
	h.receive(token, game)
	if echo := h.sent[len(h.sent)-2]; !bytes.Equal(echo.packet, token) || echo.peer != game {
		t.Fatal("probe not echoed")
	}
	address := h.last()
	_, body = fields(t, address.packet)
	if !body[0].Is("3") || !body[1].Items[0].Is("7") || !body[1].Items[2].Is("7777") || address.peer != controlPeer ||
		!checksumValid(address.packet) {
		t.Fatalf("address reply %v", body)
	}
	n, _ := strconv.ParseUint(body[1].Items[1].Text, 10, 32)
	if reported := netip.AddrFrom4([4]byte(binary.LittleEndian.AppendUint32(nil, uint32(n)))); reported != game.Addr() {
		t.Fatalf("reported %v", reported)
	}
	// An unacknowledged lookup completion is retried with the same SRP
	// sequence; once ACKed, periodic probes only keep the game port open.
	h.receive(token, game)
	if !bytes.Equal(h.last().packet, address.packet) || h.last().peer != controlPeer {
		t.Fatal("address reply not repeated")
	}
	h.ack(controlPeer, sequence(address.packet))
	count := len(h.sent)
	h.receive(token, game)
	if len(h.sent) != count+1 || !bytes.Equal(h.last().packet, token) || h.last().peer != game {
		t.Fatal("acknowledged lookup answered more than the echo")
	}
	// A retransmitted original request replays the original replies.
	count = len(h.sent)
	h.receive(request, controlPeer)
	if len(h.sent) != count+2 || !bytes.Equal(h.sent[count].packet, response.packet) ||
		!bytes.Equal(h.sent[count+1].packet, address.packet) || h.sent[count+1].peer != controlPeer {
		t.Fatal("retransmitted request not replayed")
	}
}

func TestSameRequestIDOnTwoPCsStaysSeparateAndStaleTokensExpire(t *testing.T) {
	h := start(t, false, nil)
	peers := []netip.AddrPort{controlPeer, netip.MustParseAddrPort("192.0.2.3:1026")}
	var tokens [][]byte
	for _, peer := range peers {
		h.handshake(peer)
		h.receive(controlRequest("7", 0), peer)
		tokens = append(tokens, tokenOf(t, h.last().packet))
	}
	if bytes.Equal(tokens[0], tokens[1]) {
		t.Fatal("tokens collide")
	}
	count := len(h.sent)
	h.receive(tokens[0], gamePeer("192.0.2.3", 8888))
	if len(h.sent) != count {
		t.Fatal("other PC's token accepted")
	}
	h.receive(tokens[1], gamePeer("192.0.2.3", 8888))
	if h.last().peer != peers[1] {
		t.Fatal("reply to the wrong PC")
	}
	if _, body := fields(t, h.last().packet); !body[1].Items[2].Is("8888") {
		t.Fatalf("body %v", body)
	}
	h.sessions[peers[0]].lastSeen = h.now.Add(-SessionLifetime - time.Second)
	count = len(h.sent)
	h.receive(tokens[0], gamePeer("192.0.2.2", 7777))
	if len(h.sent) != count {
		t.Fatal("stale session's token accepted")
	}
	h.remove(peers[0], "closed")
	if h.tokens[[4]byte(tokens[0])] != nil {
		t.Fatal("removed session's token kept")
	}
	h.receive([]byte("junk"), gamePeer("198.51.100.1", 7777))
	if len(h.sent) != count {
		t.Fatal("disallowed peer answered")
	}
}

func TestHostOrderTitlesGetTheFirstOctetInTheHighByte(t *testing.T) {
	// Brothers in Arms (CNatService 0x0060f230) prints the word byte 3
	// first, so 192.0.2.2 must arrive as 0xc0000202.
	h := start(t, true, nil)
	h.handshake(controlPeer)
	h.receive(controlRequest("7", 0), controlPeer)
	h.receive(tokenOf(t, h.last().packet), gamePeer("192.0.2.2", 7777))
	_, body := fields(t, h.last().packet)
	if !body[0].Is("3") || !body[1].Items[1].Is(strconv.Itoa(0xc0000202)) {
		t.Fatalf("body %v", body)
	}
}

func TestMapperReplacesOrDeclinesTheReportedEndpoint(t *testing.T) {
	var seen []Request
	decline := true
	relay := netip.MustParseAddrPort("192.0.2.200:40000")
	h := start(t, false, func(r Request, observed netip.AddrPort) (netip.AddrPort, bool) {
		seen = append(seen, r)
		if observed != gamePeer("192.0.2.2", 7777) {
			t.Errorf("observed %v", observed)
		}
		return relay, !decline
	})
	h.handshake(controlPeer)
	h.receive(controlRequest("7", 0), controlPeer)
	token := tokenOf(t, h.last().packet)
	count := len(h.sent)
	h.receive(token, gamePeer("192.0.2.2", 7777))
	if len(h.sent) != count+1 || !bytes.Equal(h.last().packet, token) {
		t.Fatal("declined lookup answered more than the echo")
	}
	want := Request{Peer: controlPeer, ID: "7", Username: "XIIIPS2US", Product: "1.0", SDK: "XIIIPS21.0"}
	if len(seen) != 1 || seen[0] != want {
		t.Fatalf("mapper saw %+v", seen)
	}
	decline = false
	h.receive(token, gamePeer("192.0.2.2", 7777))
	_, body := fields(t, h.last().packet)
	n, _ := strconv.ParseUint(body[1].Items[1].Text, 10, 32)
	if reported := netip.AddrFrom4([4]byte(binary.LittleEndian.AppendUint32(nil, uint32(n)))); reported != relay.Addr() ||
		!body[1].Items[2].Is("40000") {
		t.Fatalf("body %v", body)
	}
}

func TestInvalidControlRequestsAreIgnored(t *testing.T) {
	h := start(t, false, nil)
	h.handshake(controlPeer)
	count := len(h.sent)
	for i, id := range []string{"256", "-1", "", "x", strings.Repeat("1", 133)} {
		h.receive(controlRequest(id, uint16(i+1)), controlPeer)
	}
	if len(h.sent) != count {
		t.Fatal("invalid request answered")
	}
	// Control traffic without IDENT, or from an unknown peer, is ignored.
	h.receive(srp.Header{Flags: srp.SYN, Size: 8}.Append(make([]byte, 0, 20))[:12], controlPeer)
	h.receive(controlRequest("7", 9), netip.MustParseAddrPort("192.0.2.9:1026"))
	if len(h.sent) != count {
		t.Fatal("ignored traffic answered")
	}
	// The session table is bounded.
	for i := range MaxSessions + 1 {
		h.handshake(netip.AddrPortFrom(netip.AddrFrom4([4]byte{192, 0, 2, byte(i % 250)}), uint16(2000+i)))
	}
	if len(h.sessions) != MaxSessions {
		t.Fatalf("sessions %d", len(h.sessions))
	}
}

func TestServeAnswersOverUDP(t *testing.T) {
	d := New(Options{Allowed: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	server, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	control, err := net.DialUDP("udp4", nil, server.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer control.Close()
	game, err := net.DialUDP("udp4", nil, server.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer game.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Serve(ctx, server) }()

	read := func(conn *net.UDPConn) []byte {
		t.Helper()
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		buf := make([]byte, 2048)
		n, err := conn.Read(buf)
		if err != nil {
			t.Fatal(err)
		}
		return buf[:n]
	}
	_, _ = control.Write(srp.Window{10, 0x1234, 0, 536}.Append(srp.Header{Size: 8, Flags: srp.IDENT | srp.SYN}.Append(nil)))
	read(control)
	_, _ = control.Write(controlRequest("7", 0))
	port := read(control)
	_, body := fields(t, port)
	if !body[1].Items[2].Is(strconv.Itoa(server.LocalAddr().(*net.UDPAddr).Port)) {
		t.Fatalf("advertised port %v", body)
	}
	token := tokenOf(t, port)
	_, _ = game.Write(token)
	if echo := read(game); !bytes.Equal(echo, token) {
		t.Fatal("probe not echoed")
	}
	_, body = fields(t, read(control))
	if !body[0].Is("3") || !body[1].Items[2].Is(strconv.Itoa(game.LocalAddr().(*net.UDPAddr).Port)) {
		t.Fatalf("address reply %v", body)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not stop")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.sessions) != 0 || len(d.tokens) != 0 {
		t.Fatal("state kept after shutdown")
	}
}
