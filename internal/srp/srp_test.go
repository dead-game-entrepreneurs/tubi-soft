package srp

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"testing"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/rooms"
)

func hdr(h Header) []byte { return h.Append(nil) }

func TestOutboundDatagramsKeepChecksumLoadsAlignedWithoutDeliveringPaddingAsData(t *testing.T) {
	for _, seed := range []uint16{0, 0x80, 0x8080, 0xffff} {
		for length := 1; length < 18; length++ {
			payload := make([]byte, length)
			for i := range payload {
				payload[i] = byte(i)
			}
			original := append(hdr(Header{seed, 0x1234, uint16(length), IDENT | ACK, 1, 0}), payload...)
			packet, err := FinishDatagram(original)
			if err != nil {
				t.Fatal(err)
			}
			if len(packet)%2 != 0 || !bytes.Equal(packet[2:HeaderSize], original[2:HeaderSize]) {
				t.Fatalf("seed %d length %d: %x", seed, length, packet)
			}
			declared, _ := ParseHeader(packet)
			if !bytes.Equal(packet[HeaderSize:HeaderSize+int(declared.Size)], payload) {
				t.Fatalf("payload %x", packet)
			}
			padding := packet[HeaderSize+int(declared.Size):]
			if want := length & 1; len(padding) != want || want == 1 && padding[0] != 0 {
				t.Fatalf("padding %x", padding)
			}
			reseeded := append(binary.LittleEndian.AppendUint16(nil, seed), packet[2:]...)
			if declared.Checksum != Checksum(reseeded) {
				t.Fatalf("checksum %04x", declared.Checksum)
			}
		}
	}
	if _, err := FinishDatagram([]byte("short")); err == nil {
		t.Fatal("short datagram finished")
	}
}

func TestChecksumMatchesSignedByteAnd32BitFoldingInClient(t *testing.T) {
	// MIPS lb at 0x01d520d8 sign-extends the odd leading byte; addu then srl
	// implement 32-bit wrap and unsigned folding.
	for _, c := range []struct {
		data []byte
		want uint16
	}{{[]byte{0x80, 0, 1}, 0xff7f}, {[]byte{0x80}, 0x007f}, {[]byte{0x7f, 0, 1}, 0xfe80}, {nil, 0xffff}} {
		if got := Checksum(c.data); got != c.want {
			t.Errorf("Checksum(%x) = %04x, want %04x", c.data, got, c.want)
		}
	}
}

func syn(segment uint16) []byte {
	return Window{10, 0x1234, 0, 536}.Append(hdr(Header{0, 0, 8, IDENT | SYN, segment, 0}))
}

func TestCandidateSynReplyHasExpectedWindowAndChecksum(t *testing.T) {
	reply, err := SynReply(syn(7))
	if err != nil {
		t.Fatal(err)
	}
	h, _ := ParseHeader(reply)
	if h.Signature != 0x1234 || h.Size != 8 || h.Flags != IDENT|SYN|ACK || h.Segment != 0 || h.Ack != 7 {
		t.Fatalf("header %+v", h)
	}
	if w, _ := ParseWindow(reply); w != (Window{10, 2, 0, 536}) {
		t.Fatalf("window %v", w)
	}
	if h.Checksum == 0 || Checksum(reply) != 0 {
		t.Fatalf("checksum %04x", h.Checksum)
	}
}

func TestRejectsTruncatedAndNonSynPackets(t *testing.T) {
	if _, err := SynReply([]byte("short")); err == nil {
		t.Fatal("short SYN accepted")
	}
	packet := Window{}.Append(hdr(Header{0, 0, 8, IDENT | ACK, 0, 0}))
	if _, err := SynReply(packet); err == nil {
		t.Fatal("non-SYN accepted")
	}
}

type sent struct {
	packet []byte
	peer   netip.AddrPort
}

type harness struct {
	state *rooms.State
	probe *Probe
	sent  []sent
	now   time.Time
}

func newHarness(t *testing.T) *harness {
	h := &harness{now: time.Unix(1_000_000, 0)}
	h.state = rooms.NewState(func() time.Time { return h.now })
	h.probe = New(h.state, newXIII(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	h.probe.send = func(packet []byte, peer netip.AddrPort) { h.sent = append(h.sent, sent{packet, peer}) }
	unregister := h.state.Registry.AddRemoveListener(h.probe.roomRemoved)
	t.Cleanup(unregister)
	return h
}

func (h *harness) last() []byte { return h.sent[len(h.sent)-1].packet }

var hostPeer = netip.MustParseAddrPort("192.0.2.2:1024")

func registration(info string) []gs.Value {
	return []gs.Value{gs.S("12"), gs.S("1"), gs.L(gs.S("launcher"), gs.S("1"), gs.S("Example"),
		gs.S("XIIIPS2US"), gs.S("6"), gs.S("16"), gs.S("0"), gs.B([]byte(info)), gs.B([]byte{0}),
		gs.S(""), gs.S("1.0"), gs.S("XIIIPS21.0"), gs.S("8208"), gs.S("192.0.2.2"), gs.S("7777"), gs.B(nil))}
}

func (h *harness) register(t *testing.T, owner, info string) *game.Room {
	t.Helper()
	room, err := h.state.Registry.Register(owner, hostPeer.Addr().String(), registration(info), h.probe.profile)
	if err != nil {
		t.Fatal(err)
	}
	return room
}

func request(segment uint16, messageType int, payload []gs.Value) []byte {
	encoded, _ := gs.Encode(payload)
	encrypted, _ := gs.XOREncrypt(encoded)
	gsHeader, _ := gs.Header{Size: gs.HeaderSize + len(encrypted), Priority: 1, MessageType: messageType,
		Sender: 4, Receiver: 2}.Encode()
	frame := append(gsHeader, encrypted...)
	return append(hdr(Header{0, 0, uint16(len(frame)), IDENT, segment, 0}), frame...)
}

func response(t *testing.T, packet []byte) (gs.Header, []gs.Value) {
	t.Helper()
	h, err := gs.DecodeHeader(packet[HeaderSize : HeaderSize+gs.HeaderSize])
	if err != nil {
		t.Fatal(err)
	}
	plain, err := gs.XORDecrypt(packet[HeaderSize+gs.HeaderSize : HeaderSize+h.Size])
	if err != nil {
		t.Fatal(err)
	}
	fields, err := gs.Decode(plain)
	if err != nil {
		t.Fatal(err)
	}
	return h, fields
}

func TestDataSequencePassesWindowSizeAndWrapsAtTwiceTheWindow(t *testing.T) {
	// Client 0x01d52ee0 shifts the SYN-ACK's window left once for its receive
	// ring. Live ACKs ceased when the old implementation sent sequence zero
	// after nine instead of continuing at ten.
	h := newHarness(t)
	s := newSession(0x1234, 0, h.now)
	s.nextSegment = 9
	var sequences []uint16
	for range 12 {
		h.probe.sendMessage(hostPeer, s, 0, []byte("frame"))
		header, _ := ParseHeader(h.last())
		sequences = append(sequences, header.Segment)
	}
	want := []uint16{9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 0}
	if len(sequences) != len(want) {
		t.Fatalf("got %v", sequences)
	}
	for i := range want {
		if sequences[i] != want[i] {
			t.Fatalf("got %v", sequences)
		}
	}
}

func TestHostNotificationRetriesStopOnAckWithoutReplacingCachedRequestReply(t *testing.T) {
	h := newHarness(t)
	room := h.register(t, "host", "info")
	h.state.Registry.Activate(room.ID, "host", room.PeerIP, room.Product)
	s := newSession(0x1234, 0, h.now)
	s.nextSegment, s.hasLastSegment, s.lastSegment, s.lastReply, s.room = 19, true, 7, []byte("request-reply"), room
	h.probe.sessions[hostPeer] = s
	if ok, err := h.probe.MemberInfo(room, "HOST", room.PeerIP, []byte("1234"), true); ok || err != nil {
		t.Fatalf("owner data forwarded: %v %v", ok, err)
	}
	info := binary.LittleEndian.AppendUint32(nil, 64510)
	if ok, err := h.probe.MemberInfo(room, "guest", "192.0.2.3", info, true); !ok || err != nil {
		t.Fatalf("guest data not forwarded: %v %v", ok, err)
	}
	packet := h.last()
	if s.nextSegment != 0 || s.lastSegment != 7 || string(s.lastReply) != "request-reply" {
		t.Fatalf("session %+v", s)
	}
	header, _ := ParseHeader(packet)
	if header.Flags != IDENT || header.Segment != 19 || header.Ack != 0xffff {
		t.Fatalf("notification header %+v", header)
	}
	frames := packet[HeaderSize : HeaderSize+int(header.Size)]
	var events [][]gs.Value
	for len(frames) > 0 {
		gh, _ := gs.DecodeHeader(frames[:gs.HeaderSize])
		if gh.MessageType != 0xd1 || gh.Sender != 2 || gh.Receiver != 4 || gh.Priority != 1 {
			t.Fatalf("event header %+v", gh)
		}
		plain, _ := gs.XORDecrypt(frames[gs.HeaderSize:gh.Size])
		fields, err := gs.Decode(plain)
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, fields)
		frames = frames[gh.Size:]
	}
	if len(events) != 2 || !events[0][0].Is("50") || !events[1][0].Is("66") ||
		!bytes.Equal(events[1][1].Items[1].Bytes, info) {
		t.Fatalf("events %v", events)
	}

	s.notifications[19].sentAt = h.now.Add(-2 * time.Second)
	h.probe.retryNotifications()
	if len(h.sent) != 2 || !bytes.Equal(h.sent[0].packet, packet) || !bytes.Equal(h.sent[1].packet, packet) ||
		h.sent[1].peer != hostPeer {
		t.Fatalf("retry sent %v", h.sent)
	}
	h.probe.receive(hdr(Header{0, 0x1234, 0, IDENT | ACK, 0xffff, 19}), hostPeer)
	if len(s.notifications) != 0 {
		t.Fatalf("notifications %v", s.notifications)
	}
	h.now = h.now.Add(10 * time.Second)
	h.probe.retryNotifications()
	if len(h.sent) != 2 {
		t.Fatalf("acknowledged notification retried")
	}
}

func TestNotificationRetriesAreBoundedAndRingSlotsAreNotReused(t *testing.T) {
	h := newHarness(t)
	room := h.register(t, "host", "info")
	h.state.Registry.Activate(room.ID, "host", room.PeerIP, room.Product)
	s := newSession(0x1234, 0, h.now)
	s.room = room
	h.probe.sessions[hostPeer] = s
	event := [][]gs.Value{{gs.S("51"), gs.L(gs.S("guest"))}}
	if !h.probe.NotifyHost(room, event) {
		t.Fatal("notification not sent")
	}
	// The ring slot is busy until acknowledged: data replies and further
	// notifications wait for it after a full ring.
	for range SequenceModulus - 1 {
		if !h.probe.NotifyHost(room, event) {
			t.Fatal("notification not sent")
		}
	}
	if h.probe.NotifyHost(room, event) {
		t.Fatal("ring slot reused")
	}
	count := len(h.sent)
	h.probe.sendMessage(hostPeer, s, 0, []byte("frame"))
	if len(h.sent) != count {
		t.Fatal("data reply overwrote a pending notification")
	}
	for range MaxAttempts + 2 {
		h.now = h.now.Add(RetryInterval)
		h.probe.retryNotifications()
	}
	if want := count + SequenceModulus*(MaxAttempts-1); len(h.sent) != want {
		t.Fatalf("sent %d, want %d", len(h.sent), want)
	}
	if len(s.notifications) != 0 {
		t.Fatal("expired notifications kept")
	}
	// Oversized events and other products are never sent.
	big := [][]gs.Value{{gs.S("66"), gs.L(gs.S("guest"), gs.B(make([]byte, MaxNotification)))}}
	if h.probe.NotifyHost(room, big) {
		t.Fatal("oversized notification sent")
	}
	other := *room
	other.Product = "OTHER"
	if h.probe.NotifyHost(&other, event) {
		t.Fatal("other product notified")
	}
}

func TestEmptyReliableSegmentGetsAckWithoutConsumingDataSequence(t *testing.T) {
	h := newHarness(t)
	s := newSession(0x1234, 0, h.now)
	s.nextSegment, s.hasLastSegment, s.lastSegment, s.lastReply = 7, true, 5, []byte("cached-data-response")
	h.probe.sessions[hostPeer] = s
	packet := hdr(Header{0, 0x1234, 0, IDENT, 2, 0xffff})
	h.probe.receive(packet, hostPeer)
	if len(h.sent) != 1 || h.sent[0].peer != hostPeer {
		t.Fatalf("sent %v", h.sent)
	}
	ack := h.sent[0].packet
	if got, _ := ParseHeader(ack); got.Signature != 0x1234 || got.Size != 0 || got.Flags != IDENT|ACK ||
		got.Segment != 0xffff || got.Ack != 2 || len(ack) != HeaderSize {
		t.Fatalf("ack %+v", got)
	}
	if Checksum(ack) != 0 {
		t.Fatal("ack checksum")
	}
	h.probe.receive(packet, hostPeer)
	if !bytes.Equal(h.last(), ack) {
		t.Fatal("second ack differs")
	}
	if s.nextSegment != 7 || s.lastSegment != 5 || string(s.lastReply) != "cached-data-response" {
		t.Fatalf("session %+v", s)
	}
	count := len(h.sent)
	h.probe.receive(hdr(Header{0, 0x1234, 0, IDENT | ACK, 0xffff, 7}), hostPeer)
	if len(h.sent) != count {
		t.Fatal("pure ACK answered")
	}
}

func TestDatagramsWithoutSessionOrPendingHandoffAreIgnored(t *testing.T) {
	h := newHarness(t)
	h.probe.receive(syn(0), hostPeer)
	if len(h.sent) != 0 || len(h.probe.sessions) != 0 {
		t.Fatal("SYN without a pending handoff answered")
	}
	h.state.Pending[rooms.Key{IP: "192.0.2.2", User: "user"}] = h.now // expired
	h.probe.receive(syn(0), hostPeer)
	if len(h.sent) != 0 {
		t.Fatal("SYN with an expired handoff answered")
	}
	h.state.Pending[rooms.Key{IP: "192.0.2.2", User: "user"}] = h.now.Add(time.Minute)
	h.probe.receive(append(syn(0), make([]byte, MaxDatagram)...), hostPeer)
	h.probe.receive(hdr(Header{0, 0, 1, IDENT | SYN, 0, 0}), hostPeer) // declared size too long
	if len(h.sent) != 0 {
		t.Fatal("malformed datagram answered")
	}
	h.probe.receive(syn(0), hostPeer)
	if len(h.sent) != 1 || h.probe.sessions[hostPeer] == nil {
		t.Fatal("SYN not answered")
	}
}

func TestPaddedHostLoginActivatesAndCleansRoom(t *testing.T) {
	h := newHarness(t)
	room := h.register(t, "user", "2?17?20?10?N?8:7777")
	h.state.Pending[rooms.Key{IP: "192.0.2.2", User: "user"}] = h.now.Add(time.Minute)
	h.probe.receive(syn(0), hostPeer)
	packet := request(0, 0xd2, []gs.Value{gs.S("User"), gs.S(room.IDString())})
	h.probe.receive(append(packet, make([]byte, 548-len(packet))...), hostPeer)
	if !room.Active {
		t.Fatal("room not activated")
	}
	if _, ok := h.state.Pending[rooms.Key{IP: "192.0.2.2", User: "user"}]; ok {
		t.Fatal("pending handoff not consumed")
	}
	reply := h.last()
	if Checksum(reply) != 0 {
		t.Fatal("reply checksum")
	}
	gh, fields := response(t, reply)
	want := []gs.Value{gs.S("210"), gs.L(gs.S("1"), gs.S(room.IDString()))}
	if gh.MessageType != 0x26 || gh.Sender != 2 || gh.Receiver != 4 || !gs.EqualValues(fields, want) {
		t.Fatalf("reply %+v %v", gh, fields)
	}
	if children, _ := h.state.Registry.Children(room.Product, ""); len(children) != 1 {
		t.Fatalf("children %v", children)
	}
	h.probe.receive(hdr(Header{0, 0, 0, IDENT | FIN, 1, 1}), hostPeer)
	if children, _ := h.state.Registry.Children(room.Product, ""); len(children) != 0 {
		t.Fatalf("children %v", children)
	}
	if len(h.probe.sessions) != 0 {
		t.Fatal("session kept after FIN")
	}
}

func TestHostLoginRequiresTheHandoffAndRoomOwnership(t *testing.T) {
	h := newHarness(t)
	room := h.register(t, "user", "description:7777")
	h.state.Pending[rooms.Key{IP: "192.0.2.2", User: "user"}] = h.now.Add(time.Minute)
	h.probe.receive(syn(0), hostPeer)
	count := len(h.sent)
	for i, payload := range [][]gs.Value{
		{gs.S("other"), gs.S(room.IDString())},
		{gs.S("user"), gs.S("99999999999999999999")},
		{gs.S("user"), gs.S(strconv.Itoa(room.ID + 1))},
		{gs.S("user"), gs.S("-" + room.IDString())},
	} {
		h.probe.receive(request(uint16(i), 0xd2, payload), hostPeer)
	}
	if len(h.sent) != count || room.Active {
		t.Fatal("unauthorized login accepted")
	}
}

func TestHostMatchAndScoreUpdatesAreAcknowledgedForOwnedRoom(t *testing.T) {
	h := newHarness(t)
	room := h.register(t, "user", "description:7777")
	h.state.Pending[rooms.Key{IP: "192.0.2.2", User: "user"}] = h.now.Add(time.Minute)
	h.probe.receive(syn(0), hostPeer)
	h.probe.receive(request(0, 0xd2, []gs.Value{gs.S("user"), gs.S(room.IDString())}), hostPeer)
	id := room.IDString()
	for _, c := range []struct {
		segment uint16
		subtype string
		values  []gs.Value
	}{
		{1, "17", []gs.Value{gs.S(id), gs.S("0")}},
		{2, "31", []gs.Value{gs.S(id), gs.S("1024"), gs.B([]byte("player=5"))}},
		{3, "45", []gs.Value{gs.S(id)}},
	} {
		packet := request(c.segment, 0xd1, []gs.Value{gs.S(c.subtype), gs.L(c.values...)})
		h.probe.receive(packet, hostPeer)
		reply := h.last()
		gh, fields := response(t, reply)
		if gh.MessageType != 0x26 || !gs.EqualValues(fields, []gs.Value{gs.S(c.subtype), gs.L(gs.S(id))}) {
			t.Fatalf("subtype %s reply %+v %v", c.subtype, gh, fields)
		}
		if Checksum(reply) != 0 {
			t.Fatal("reply checksum")
		}
		count := len(h.sent)
		h.probe.receive(packet, hostPeer)
		if len(h.sent) != count+1 || !bytes.Equal(h.last(), reply) {
			t.Fatal("retransmitted request not answered from cache")
		}
	}
	if string(room.AdditionalInfo) != "player=5" {
		t.Fatalf("additional info %q", room.AdditionalInfo)
	}
	count := len(h.sent)
	h.probe.receive(request(4, 0xd1, []gs.Value{gs.S("31"), gs.L(gs.S("9999"), gs.S("1024"), gs.B([]byte("forged")))}), hostPeer)
	if len(h.sent) != count || string(room.AdditionalInfo) != "player=5" {
		t.Fatal("forged room update accepted")
	}
}

func TestRoomRemovalAndIdleExpiryEndHostSessions(t *testing.T) {
	h := newHarness(t)
	room := h.register(t, "user", "description:7777")
	h.state.Pending[rooms.Key{IP: "192.0.2.2", User: "user"}] = h.now.Add(time.Minute)
	h.probe.receive(syn(0), hostPeer)
	h.probe.receive(request(0, 0xd2, []gs.Value{gs.S("user"), gs.S(room.IDString())}), hostPeer)
	// The room closes through its owner's TCP connection.
	h.state.Registry.Remove(room.ID, room.Owner, room.PeerIP)
	if len(h.probe.sessions) != 0 {
		t.Fatal("session kept for a removed room")
	}

	room = h.register(t, "user", "description:7777")
	h.state.Pending[rooms.Key{IP: "192.0.2.2", User: "user"}] = h.now.Add(time.Minute)
	h.probe.receive(syn(0), hostPeer)
	h.probe.receive(request(0, 0xd2, []gs.Value{gs.S("user"), gs.S(room.IDString())}), hostPeer)
	h.now = h.now.Add(ActiveIdle)
	h.probe.expireSessions()
	if len(h.probe.sessions) != 1 || !room.Active {
		t.Fatal("session expired early")
	}
	h.now = h.now.Add(time.Second)
	h.probe.expireSessions()
	if len(h.probe.sessions) != 0 || h.state.Registry.ActiveRoom(room.ID, "") != nil {
		t.Fatal("idle session or its room kept")
	}
}

func TestServeAnswersOverUDPAndEndsSessionsOnShutdown(t *testing.T) {
	now := time.Now()
	state := rooms.NewState(func() time.Time { return now })
	probe := New(state, newXIII(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	server, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	client, err := net.DialUDP("udp4", nil, server.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	state.Mu.Lock()
	room, err := state.Registry.Register("user", "127.0.0.1", registration("description:7777"), probe.profile)
	if err != nil {
		t.Fatal(err)
	}
	state.Pending[rooms.Key{IP: "127.0.0.1", User: "user"}] = now.Add(time.Minute)
	state.Mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- probe.Serve(ctx, server) }()

	exchange := func(packet []byte) []byte {
		t.Helper()
		if _, err := client.Write(packet); err != nil {
			t.Fatal(err)
		}
		_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
		buf := make([]byte, 2048)
		n, err := client.Read(buf)
		if err != nil {
			t.Fatal(err)
		}
		return buf[:n]
	}
	if h, _ := ParseHeader(exchange(syn(0))); h.Flags != IDENT|SYN|ACK {
		t.Fatalf("SYN-ACK %+v", h)
	}
	if _, fields := response(t, exchange(request(0, 0xd2, []gs.Value{gs.S("user"), gs.S(room.IDString())}))); !fields[0].Is("210") {
		t.Fatalf("login reply %v", fields)
	}
	state.Mu.Lock()
	if !probe.NotifyHost(room, [][]gs.Value{{gs.S("51"), gs.L(gs.S("guest"))}}) {
		t.Fatal("notification not sent")
	}
	state.Mu.Unlock()
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 2048)
	if n, err := client.Read(buf); err != nil || n < HeaderSize {
		t.Fatalf("notification not received: %v", err)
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
	state.Mu.Lock()
	defer state.Mu.Unlock()
	if len(probe.sessions) != 0 || state.Registry.ActiveRoom(room.ID, "") != nil {
		t.Fatal("shutdown kept the host session or its room")
	}
	if probe.NotifyHost(room, [][]gs.Value{{gs.S("51"), gs.L(gs.S("guest"))}}) {
		t.Fatal("notified after shutdown")
	}
}
