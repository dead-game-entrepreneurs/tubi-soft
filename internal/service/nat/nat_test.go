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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
		slog.New(slog.NewTextHandler(&h.logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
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
	require.NoError(t, err)
	plain, err := gs.XORDecrypt(packet[srp.HeaderSize+gs.HeaderSize : srp.HeaderSize+header.Size])
	require.NoError(t, err)
	values, err := gs.Decode(plain)
	require.NoError(t, err)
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
	require.NoError(t, err)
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
	require.Equal(t, header.Size, int(declared.Size), "packet %x", packet)
	require.Equal(t, 45, srp.HeaderSize+header.Size, "packet %x", packet)
	require.Len(t, packet, 46, "packet %x", packet)
	require.Zero(t, packet[45], "packet %x", packet)
	want := []gs.Value{gs.S("2"), gs.L(gs.S("7"), gs.S(strconv.FormatUint(uint64(binary.BigEndian.Uint32(token[:])), 10)), gs.S("30002"))}
	require.True(t, gs.EqualValues(body, want), "body %v", body)
	require.True(t, checksumValid(packet), "checksum of %x", packet)
	h.receive(token[:], gamePeer("192.0.2.2", 7777))
	require.Zero(t, len(h.last().packet)%2, "address reply is not aligned")
}

func TestLostPortAndAddressRepliesAreRetriedIdenticallyUntilAcknowledged(t *testing.T) {
	h := start(t, false, nil)
	h.handshake(controlPeer)
	h.receive(controlRequest("7", 0), controlPeer)
	port := h.last()
	count := len(h.sent)
	h.retryPending()
	require.Len(t, h.sent, count, "retried before the interval")
	h.now = h.now.Add(RetryInterval)
	h.retryPending()
	require.Len(t, h.sent, count+1, "port reply not retried")
	require.Equal(t, port, h.last(), "port reply not retried identically")
	h.ack(controlPeer, sequence(port.packet))
	count = len(h.sent)
	h.now = h.now.Add(RetryInterval)
	h.retryPending()
	require.Len(t, h.sent, count, "acknowledged port reply retried")

	h.receive(tokenOf(t, port.packet), gamePeer("192.0.2.2", 7777))
	address := h.last()
	count = len(h.sent)
	h.now = h.now.Add(RetryInterval)
	h.retryPending()
	require.Len(t, h.sent, count+1, "address reply not retried")
	require.Equal(t, address, h.last(), "address reply not retried identically")
	h.ack(controlPeer, sequence(address.packet))
	count = len(h.sent)
	h.now = h.now.Add(RetryInterval)
	h.retryPending()
	require.Len(t, h.sent, count, "acknowledged address reply retried")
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
	require.Len(t, h.sent, count+MaxRetries, "sent %d retries", len(h.sent)-count)
	for _, s := range h.sent[count:] {
		require.Equal(t, original, s, "retry differs")
	}
	require.True(t, h.sessions[controlPeer].lastSeen.Equal(lastSeen), "retries extended the session")

	h.handshake(controlPeer)
	h.receive(controlRequest("7", 0), controlPeer)
	count = len(h.sent)
	h.now = h.now.Add(SessionLifetime + time.Second)
	h.retryPending()
	require.Len(t, h.sent, count, "dead session retried")
	h.remove(controlPeer, "closed")
	h.retryPending()
	require.Len(t, h.sent, count, "removed session retried")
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
	require.Len(t, h.sent, count+1, "retries %d", len(h.sent)-count)
	require.Equal(t, address.packet, h.last().packet, "retry is not the address reply")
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
		"nat port reply acknowledged", "nat address reply acknowledged", "port_acks=1 game_endpoints=1 address_acks=1",
		`msg="nat lookup completed" ip=192.0.2.2 port=1026 user=XIIIPS2US request=7 game_port=7777 mapped=192.0.2.2:7777`} {
		assert.Contains(t, log, want, "log lacks %q", want)
	}
	for _, private := range []string{fmt.Sprint(token[:]), fmt.Sprintf("%q", token[:]), hex.EncodeToString(token[:]),
		strconv.FormatUint(uint64(binary.BigEndian.Uint32(token[:])), 10)} {
		assert.NotContains(t, log, private, "log contains %q", private)
	}
}

func TestReportsGameSocketEndpointOnlyAfterItsCorrelatedProbe(t *testing.T) {
	h := start(t, false, nil)
	game := gamePeer("192.0.2.2", 7777)
	h.handshake(controlPeer)
	request := controlRequest("7", 0)
	h.receive(request, controlPeer)
	require.Len(t, h.sent, 2)
	response := h.last()
	header, body := fields(t, response.packet)
	require.Equal(t, 0xdd, header.MessageType, "port reply %+v %v", header, body)
	require.Equal(t, 2, header.Sender, "port reply %+v %v", header, body)
	require.Equal(t, 8, header.Receiver, "port reply %+v %v", header, body)
	require.True(t, body[0].Is("2"), "port reply %v", body)
	require.True(t, body[1].Items[0].Is("7"), "port reply %v", body)
	require.True(t, body[1].Items[2].Is("30002"), "port reply %v", body)
	require.True(t, checksumValid(response.packet), "port reply checksum")
	require.Equal(t, controlPeer, response.peer)
	token := tokenOf(t, response.packet)
	h.receive(token, gamePeer("192.0.2.3", 7777))
	require.Len(t, h.sent, 2, "probe from another address answered")
	h.receive(token, game)
	require.Equal(t, sent{token, game}, h.sent[len(h.sent)-2], "probe not echoed")
	address := h.last()
	_, body = fields(t, address.packet)
	require.True(t, body[0].Is("3"), "address reply %v", body)
	require.True(t, body[1].Items[0].Is("7"), "address reply %v", body)
	require.True(t, body[1].Items[2].Is("7777"), "address reply %v", body)
	require.Equal(t, controlPeer, address.peer)
	require.True(t, checksumValid(address.packet), "address reply checksum")
	n, _ := strconv.ParseUint(body[1].Items[1].Text, 10, 32)
	reported := netip.AddrFrom4([4]byte(binary.LittleEndian.AppendUint32(nil, uint32(n))))
	require.Equal(t, game.Addr(), reported)
	// An unacknowledged lookup completion is retried with the same SRP
	// sequence; once ACKed, periodic probes only keep the game port open.
	h.receive(token, game)
	require.Equal(t, sent{address.packet, controlPeer}, h.last(), "address reply not repeated")
	h.ack(controlPeer, sequence(address.packet))
	count := len(h.sent)
	h.receive(token, game)
	require.Len(t, h.sent, count+1, "acknowledged lookup answered more than the echo")
	require.Equal(t, sent{token, game}, h.last(), "acknowledged lookup answered more than the echo")
	// A retransmitted original request replays the original replies.
	count = len(h.sent)
	h.receive(request, controlPeer)
	require.Len(t, h.sent, count+2, "retransmitted request not replayed")
	require.Equal(t, response.packet, h.sent[count].packet, "retransmitted request not replayed")
	require.Equal(t, sent{address.packet, controlPeer}, h.sent[count+1], "retransmitted request not replayed")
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
	require.NotEqual(t, tokens[0], tokens[1], "tokens collide")
	count := len(h.sent)
	h.receive(tokens[0], gamePeer("192.0.2.3", 8888))
	require.Len(t, h.sent, count, "other PC's token accepted")
	h.receive(tokens[1], gamePeer("192.0.2.3", 8888))
	require.Equal(t, peers[1], h.last().peer, "reply to the wrong PC")
	_, body := fields(t, h.last().packet)
	require.True(t, body[1].Items[2].Is("8888"), "body %v", body)
	h.sessions[peers[0]].lastSeen = h.now.Add(-SessionLifetime - time.Second)
	count = len(h.sent)
	h.receive(tokens[0], gamePeer("192.0.2.2", 7777))
	require.Len(t, h.sent, count, "stale session's token accepted")
	h.remove(peers[0], "closed")
	require.Nil(t, h.tokens[[4]byte(tokens[0])], "removed session's token kept")
	h.receive([]byte("junk"), gamePeer("198.51.100.1", 7777))
	require.Len(t, h.sent, count, "disallowed peer answered")
}

func TestHostOrderTitlesGetTheFirstOctetInTheHighByte(t *testing.T) {
	// Brothers in Arms (CNatService 0x0060f230) prints the word byte 3
	// first, so 192.0.2.2 must arrive as 0xc0000202.
	h := start(t, true, nil)
	h.handshake(controlPeer)
	h.receive(controlRequest("7", 0), controlPeer)
	h.receive(tokenOf(t, h.last().packet), gamePeer("192.0.2.2", 7777))
	_, body := fields(t, h.last().packet)
	require.True(t, body[0].Is("3"), "body %v", body)
	require.True(t, body[1].Items[1].Is(strconv.Itoa(0xc0000202)), "body %v", body)
}

func TestMapperReplacesOrDeclinesTheReportedEndpoint(t *testing.T) {
	var seen []Request
	decline := true
	relay := netip.MustParseAddrPort("192.0.2.200:40000")
	h := start(t, false, func(r Request, observed netip.AddrPort) (netip.AddrPort, bool) {
		seen = append(seen, r)
		assert.Equal(t, gamePeer("192.0.2.2", 7777), observed)
		return relay, !decline
	})
	h.handshake(controlPeer)
	h.receive(controlRequest("7", 0), controlPeer)
	token := tokenOf(t, h.last().packet)
	count := len(h.sent)
	h.receive(token, gamePeer("192.0.2.2", 7777))
	require.Len(t, h.sent, count+1, "declined lookup answered more than the echo")
	require.Equal(t, token, h.last().packet, "declined lookup answered more than the echo")
	want := Request{Peer: controlPeer, ID: "7", Username: "XIIIPS2US", Product: "1.0", SDK: "XIIIPS21.0"}
	require.Equal(t, []Request{want}, seen, "mapper saw")
	decline = false
	h.receive(token, gamePeer("192.0.2.2", 7777))
	_, body := fields(t, h.last().packet)
	n, _ := strconv.ParseUint(body[1].Items[1].Text, 10, 32)
	reported := netip.AddrFrom4([4]byte(binary.LittleEndian.AppendUint32(nil, uint32(n))))
	require.Equal(t, relay.Addr(), reported, "body %v", body)
	require.True(t, body[1].Items[2].Is("40000"), "body %v", body)
}

func TestInvalidControlRequestsAreIgnored(t *testing.T) {
	h := start(t, false, nil)
	h.handshake(controlPeer)
	count := len(h.sent)
	for i, id := range []string{"256", "-1", "", "x", strings.Repeat("1", 133)} {
		h.receive(controlRequest(id, uint16(i+1)), controlPeer)
	}
	require.Len(t, h.sent, count, "invalid request answered")
	// Control traffic without IDENT, or from an unknown peer, is ignored.
	h.receive(srp.Header{Flags: srp.SYN, Size: 8}.Append(make([]byte, 0, 20))[:12], controlPeer)
	h.receive(controlRequest("7", 9), netip.MustParseAddrPort("192.0.2.9:1026"))
	require.Len(t, h.sent, count, "ignored traffic answered")
	// The session table is bounded.
	for i := range MaxSessions + 1 {
		h.handshake(netip.AddrPortFrom(netip.AddrFrom4([4]byte{192, 0, 2, byte(i % 250)}), uint16(2000+i)))
	}
	require.Len(t, h.sessions, MaxSessions)
}

func TestServeAnswersOverUDP(t *testing.T) {
	d := New(Options{Allowed: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	server, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer server.Close()
	control, err := net.DialUDP("udp4", nil, server.LocalAddr().(*net.UDPAddr))
	require.NoError(t, err)
	defer control.Close()
	game, err := net.DialUDP("udp4", nil, server.LocalAddr().(*net.UDPAddr))
	require.NoError(t, err)
	defer game.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Serve(ctx, server) }()

	read := func(conn *net.UDPConn) []byte {
		t.Helper()
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		buf := make([]byte, 2048)
		n, err := conn.Read(buf)
		require.NoError(t, err)
		return buf[:n]
	}
	_, _ = control.Write(srp.Window{10, 0x1234, 0, 536}.Append(srp.Header{Size: 8, Flags: srp.IDENT | srp.SYN}.Append(nil)))
	read(control)
	_, _ = control.Write(controlRequest("7", 0))
	port := read(control)
	_, body := fields(t, port)
	require.True(t, body[1].Items[2].Is(strconv.Itoa(server.LocalAddr().(*net.UDPAddr).Port)), "advertised port %v", body)
	token := tokenOf(t, port)
	_, _ = game.Write(token)
	require.Equal(t, token, read(game), "probe not echoed")
	_, body = fields(t, read(control))
	require.True(t, body[0].Is("3"), "address reply %v", body)
	require.True(t, body[1].Items[2].Is(strconv.Itoa(game.LocalAddr().(*net.UDPAddr).Port)), "address reply %v", body)
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "Serve did not stop")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	require.Empty(t, d.sessions, "sessions kept after shutdown")
	require.Empty(t, d.tokens, "tokens kept after shutdown")
}
