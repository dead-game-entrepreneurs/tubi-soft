package hostchannel

import (
	"context"
	"encoding/binary"
	"net"
	"net/netip"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/srp"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/router"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/hostchanneltest"
)

// Ports internal/srp's probe tests that read the channel's session state;
// tests/service/hostchannel drives it over UDP.

var (
	hdr      = hostchanneltest.Hdr
	syn      = hostchanneltest.SYN
	request  = hostchanneltest.Request
	response = hostchanneltest.Response
	hostPeer = hostchanneltest.HostPeer
)

type sent struct {
	packet []byte
	peer   netip.AddrPort
}

type harness struct {
	rt       *service.Runtime
	rooms    *hostchanneltest.Rooms
	handoffs *router.Handoffs
	probe    *Service
	sent     []sent
	now      time.Time
}

func newHarness(t *testing.T) *harness {
	h := &harness{now: time.Unix(1_000_000, 0)}
	info := hostchanneltest.XIIIInfo
	h.rt = service.NewRuntime(&info, nil, hostchanneltest.Quiet())
	h.rt.Now = func() time.Time { return h.now }
	h.rooms = hostchanneltest.NewRooms(h.rt)
	h.handoffs = router.NewHandoffs(h.rt.Now)
	h.probe = New(h.rt, h.handoffs, h.rooms, hostchanneltest.XIIICodec{})
	// Record sends and follow room removals, as Serve does.
	h.probe.send = func(packet []byte, peer netip.AddrPort) { h.sent = append(h.sent, sent{packet, peer}) }
	t.Cleanup(service.Subscribe(h.rt, lobby.RoomRemoved, h.probe.roomRemoved))
	return h
}

func (h *harness) last() []byte { return h.sent[len(h.sent)-1].packet }

func (h *harness) register(owner, info string) *lobby.Room {
	return h.rooms.Register(owner, hostPeer.Addr().String(), hostchanneltest.XIIISpec(info))
}

func (h *harness) grant(user string, until time.Time) { h.handoffs.Grant("192.0.2.2", user, until) }

func TestDataSequencePassesWindowSizeAndWrapsAtTwiceTheWindow(t *testing.T) {
	// A window of ten means a 20-slot ring: 9 continues at 10 and 19 wraps to 0. See
	// docs/games/xiii/network-protocol.md#audit-during-the-first-working-match.
	h := newHarness(t)
	s := newSession(0x1234, 0, h.now)
	s.nextSegment = 9
	var sequences []uint16
	for range 12 {
		h.probe.sendMessage(hostPeer, s, 0, []byte("frame"))
		header, _ := srp.ParseHeader(h.last())
		sequences = append(sequences, header.Segment)
	}
	want := []uint16{9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 0}
	require.Equal(t, want, sequences)
}

func TestHostNotificationRetriesStopOnAckWithoutReplacingCachedRequestReply(t *testing.T) {
	h := newHarness(t)
	room := h.register("host", "info")
	h.rooms.Activate(room.ID, "host", room.PeerIP)
	s := newSession(0x1234, 0, h.now)
	s.nextSegment, s.hasLastSegment, s.lastSegment, s.lastReply, s.room = 19, true, 7, []byte("request-reply"), room
	h.probe.sessions[hostPeer] = s
	ok, err := h.probe.MemberInfo(room, "HOST", room.PeerIP, []byte("1234"), true)
	require.NoError(t, err)
	require.False(t, ok, "owner data forwarded")
	info := binary.LittleEndian.AppendUint32(nil, 64510)
	ok, err = h.probe.MemberInfo(room, "guest", "192.0.2.3", info, true)
	require.NoError(t, err)
	require.True(t, ok, "guest data not forwarded")
	packet := h.last()
	require.Equal(t, uint16(0), s.nextSegment, "session %+v", s)
	require.Equal(t, uint16(7), s.lastSegment, "session %+v", s)
	require.Equal(t, "request-reply", string(s.lastReply), "session %+v", s)
	header, _ := srp.ParseHeader(packet)
	require.Equal(t, uint16(srp.IDENT), header.Flags, "notification header %+v", header)
	require.Equal(t, uint16(19), header.Segment, "notification header %+v", header)
	require.Equal(t, uint16(0xffff), header.Ack, "notification header %+v", header)
	frames := packet[srp.HeaderSize : srp.HeaderSize+int(header.Size)]
	var events [][]gs.Value
	for len(frames) > 0 {
		gh, _ := gs.DecodeHeader(frames[:gs.HeaderSize])
		require.Equal(t, 0xd1, gh.MessageType, "event header %+v", gh)
		require.Equal(t, 2, gh.Sender, "event header %+v", gh)
		require.Equal(t, 4, gh.Receiver, "event header %+v", gh)
		require.Equal(t, 1, gh.Priority, "event header %+v", gh)
		plain, _ := gs.XORDecrypt(frames[gs.HeaderSize:gh.Size])
		fields, err := gs.Decode(plain)
		require.NoError(t, err)
		events = append(events, fields)
		frames = frames[gh.Size:]
	}
	require.Len(t, events, 2, "events %v", events)
	require.True(t, events[0][0].Is("50"), "events %v", events)
	require.True(t, events[1][0].Is("66"), "events %v", events)
	require.Equal(t, info, events[1][1].Items[1].Bytes, "events %v", events)

	s.notifications[19].sentAt = h.now.Add(-2 * time.Second)
	h.probe.retryNotifications()
	require.Len(t, h.sent, 2, "retry sent %v", h.sent)
	require.Equal(t, packet, h.sent[0].packet, "retry sent %v", h.sent)
	require.Equal(t, packet, h.sent[1].packet, "retry sent %v", h.sent)
	require.Equal(t, hostPeer, h.sent[1].peer, "retry sent %v", h.sent)
	h.probe.receive(hdr(srp.Header{Signature: 0x1234, Flags: srp.IDENT | srp.ACK, Segment: 0xffff, Ack: 19}), hostPeer)
	require.Empty(t, s.notifications)
	h.now = h.now.Add(10 * time.Second)
	h.probe.retryNotifications()
	require.Len(t, h.sent, 2, "acknowledged notification retried")
}

// Invalid guest data is an error and sends nothing; the owner's data is skipped unparsed.
func TestMemberInfoRejectsInvalidGuestDataAndMemberLeftNotifies(t *testing.T) {
	h := newHarness(t)
	room := h.register("host", "info")
	h.rooms.Activate(room.ID, "host", room.PeerIP)
	s := newSession(0x1234, 0, h.now)
	s.room = room
	h.probe.sessions[hostPeer] = s
	ok, err := h.probe.MemberInfo(room, "guest", "192.0.2.3", []byte("bad"), true)
	require.Error(t, err, "invalid guest data")
	require.False(t, ok, "invalid guest data")
	ok, err = h.probe.MemberInfo(room, "host", room.PeerIP, []byte("bad"), true)
	require.NoError(t, err, "owner data")
	require.False(t, ok, "owner data")
	require.Empty(t, h.sent, "notification sent")
	h.probe.MemberLeft(room, "guest")
	require.Len(t, h.sent, 1, "member-left not sent")
	packet := h.last()
	header, _ := srp.ParseHeader(packet)
	gh, _ := gs.DecodeHeader(packet[srp.HeaderSize : srp.HeaderSize+gs.HeaderSize])
	plain, _ := gs.XORDecrypt(packet[srp.HeaderSize+gs.HeaderSize : srp.HeaderSize+int(header.Size)])
	fields, err := gs.Decode(plain)
	require.NoError(t, err)
	require.Equal(t, 0xd1, gh.MessageType, "member-left %+v %v", gh, fields)
	require.True(t, gs.EqualValues(fields, []gs.Value{gs.S("51"), gs.L(gs.S("guest"))}), "member-left %+v %v", gh, fields)
}

func TestNotificationRetriesAreBoundedAndRingSlotsAreNotReused(t *testing.T) {
	h := newHarness(t)
	room := h.register("host", "info")
	h.rooms.Activate(room.ID, "host", room.PeerIP)
	s := newSession(0x1234, 0, h.now)
	s.room = room
	h.probe.sessions[hostPeer] = s
	event := [][]gs.Value{{gs.S("51"), gs.L(gs.S("guest"))}}
	require.True(t, h.probe.NotifyHost(room, event), "notification not sent")
	// The ring slot is busy until acknowledged: data replies and further
	// notifications wait for it after a full ring.
	for range srp.SequenceModulus - 1 {
		require.True(t, h.probe.NotifyHost(room, event), "notification not sent")
	}
	require.False(t, h.probe.NotifyHost(room, event), "ring slot reused")
	count := len(h.sent)
	h.probe.sendMessage(hostPeer, s, 0, []byte("frame"))
	require.Len(t, h.sent, count, "data reply overwrote a pending notification")
	for range MaxAttempts + 2 {
		h.now = h.now.Add(RetryInterval)
		h.probe.retryNotifications()
	}
	require.Len(t, h.sent, count+srp.SequenceModulus*(MaxAttempts-1))
	require.Empty(t, s.notifications, "expired notifications kept")
	// Oversized events and other products are never sent.
	big := [][]gs.Value{{gs.S("66"), gs.L(gs.S("guest"), gs.B(make([]byte, MaxNotification)))}}
	require.False(t, h.probe.NotifyHost(room, big), "oversized notification sent")
	other := *room
	other.Product = "OTHER"
	require.False(t, h.probe.NotifyHost(&other, event), "other product notified")
}

func TestEmptyReliableSegmentGetsAckWithoutConsumingDataSequence(t *testing.T) {
	h := newHarness(t)
	s := newSession(0x1234, 0, h.now)
	s.nextSegment, s.hasLastSegment, s.lastSegment, s.lastReply = 7, true, 5, []byte("cached-data-response")
	h.probe.sessions[hostPeer] = s
	packet := hdr(srp.Header{Signature: 0x1234, Flags: srp.IDENT, Segment: 2, Ack: 0xffff})
	h.probe.receive(packet, hostPeer)
	require.Len(t, h.sent, 1, "sent %v", h.sent)
	require.Equal(t, hostPeer, h.sent[0].peer, "sent %v", h.sent)
	ack := h.sent[0].packet
	got, _ := srp.ParseHeader(ack)
	require.Equal(t, uint16(0x1234), got.Signature, "ack %+v", got)
	require.Equal(t, uint16(0), got.Size, "ack %+v", got)
	require.Equal(t, uint16(srp.IDENT|srp.ACK), got.Flags, "ack %+v", got)
	require.Equal(t, uint16(0xffff), got.Segment, "ack %+v", got)
	require.Equal(t, uint16(2), got.Ack, "ack %+v", got)
	require.Len(t, ack, srp.HeaderSize, "ack %+v", got)
	require.Zero(t, srp.Checksum(ack), "ack checksum")
	h.probe.receive(packet, hostPeer)
	require.Equal(t, ack, h.last(), "second ack differs")
	require.Equal(t, uint16(7), s.nextSegment, "session %+v", s)
	require.Equal(t, uint16(5), s.lastSegment, "session %+v", s)
	require.Equal(t, "cached-data-response", string(s.lastReply), "session %+v", s)
	count := len(h.sent)
	h.probe.receive(hdr(srp.Header{Signature: 0x1234, Flags: srp.IDENT | srp.ACK, Segment: 0xffff, Ack: 7}), hostPeer)
	require.Len(t, h.sent, count, "pure ACK answered")
}

func TestDatagramsWithoutSessionOrPendingHandoffAreIgnored(t *testing.T) {
	h := newHarness(t)
	h.probe.receive(syn(0), hostPeer)
	require.Empty(t, h.sent, "SYN without a pending handoff answered")
	require.Empty(t, h.probe.sessions, "SYN without a pending handoff opened a session")
	h.grant("user", h.now) // expired
	h.probe.receive(syn(0), hostPeer)
	require.Empty(t, h.sent, "SYN with an expired handoff answered")
	h.grant("user", h.now.Add(time.Minute))
	h.probe.receive(append(syn(0), make([]byte, MaxDatagram)...), hostPeer)
	h.probe.receive(hdr(srp.Header{Size: 1, Flags: srp.IDENT | srp.SYN}), hostPeer) // declared size too long
	require.Empty(t, h.sent, "malformed datagram answered")
	h.probe.receive(syn(0), hostPeer)
	require.Len(t, h.sent, 1, "SYN not answered")
	require.NotNil(t, h.probe.sessions[hostPeer], "SYN opened no session")
}

func TestPaddedHostLoginActivatesAndCleansRoom(t *testing.T) {
	h := newHarness(t)
	room := h.register("user", "2?17?20?10?N?8:7777")
	h.grant("user", h.now.Add(time.Minute))
	h.probe.receive(syn(0), hostPeer)
	packet := request(0, 0xd2, []gs.Value{gs.S("User"), gs.S(strconv.Itoa(room.ID))})
	h.probe.receive(append(packet, make([]byte, 548-len(packet))...), hostPeer)
	require.True(t, room.Active, "room not activated")
	require.False(t, h.handoffs.Valid("192.0.2.2", "user"), "pending handoff not consumed")
	reply := h.last()
	require.Zero(t, srp.Checksum(reply), "reply checksum")
	gh, fields := response(t, reply)
	want := []gs.Value{gs.S("210"), gs.L(gs.S("1"), gs.S(strconv.Itoa(room.ID)))}
	require.Equal(t, 0x26, gh.MessageType, "reply %+v %v", gh, fields)
	require.Equal(t, 2, gh.Sender, "reply %+v %v", gh, fields)
	require.Equal(t, 4, gh.Receiver, "reply %+v %v", gh, fields)
	require.True(t, gs.EqualValues(fields, want), "reply %+v %v", gh, fields)
	require.Equal(t, 1, h.rooms.ActiveCount(), "active rooms")
	h.probe.receive(hdr(srp.Header{Flags: srp.IDENT | srp.FIN, Segment: 1, Ack: 1}), hostPeer)
	require.Zero(t, h.rooms.ActiveCount(), "active rooms")
	require.Empty(t, h.probe.sessions, "session kept after FIN")
}

func TestRoomRemovalAndIdleExpiryEndHostSessions(t *testing.T) {
	h := newHarness(t)
	room := h.register("user", "description:7777")
	h.grant("user", h.now.Add(time.Minute))
	h.probe.receive(syn(0), hostPeer)
	h.probe.receive(request(0, 0xd2, []gs.Value{gs.S("user"), gs.S(strconv.Itoa(room.ID))}), hostPeer)
	// The room closes through its owner's TCP connection.
	h.rooms.Remove(room.ID, room.Owner, room.PeerIP)
	require.Empty(t, h.probe.sessions, "session kept for a removed room")

	room = h.register("user", "description:7777")
	h.grant("user", h.now.Add(time.Minute))
	h.probe.receive(syn(0), hostPeer)
	h.probe.receive(request(0, 0xd2, []gs.Value{gs.S("user"), gs.S(strconv.Itoa(room.ID))}), hostPeer)
	h.now = h.now.Add(ActiveIdle)
	h.probe.expireSessions()
	require.Len(t, h.probe.sessions, 1, "session expired early")
	require.True(t, room.Active, "room expired early")
	h.now = h.now.Add(time.Second)
	h.probe.expireSessions()
	require.Empty(t, h.probe.sessions, "idle session kept")
	require.Nil(t, h.rooms.ActiveRoom(room.ID), "idle session's room kept")
}

func TestBoundSessionKeepsItsRoomAndRepeatsItsOwnLogin(t *testing.T) {
	h := newHarness(t)
	room := h.register("user", "description:7777")
	other := h.register("other", "description:7777")
	h.grant("user", h.now.Add(time.Minute))
	h.probe.receive(syn(0), hostPeer)
	h.probe.receive(request(0, 0xd2, []gs.Value{gs.S("user"), gs.S(strconv.Itoa(room.ID))}), hostPeer)
	s := h.probe.sessions[hostPeer]
	require.Same(t, room, s.room)
	// Another pending room on the same transport is refused and stays pending.
	h.grant("other", h.now.Add(time.Minute))
	count := len(h.sent)
	h.probe.receive(request(1, 0xd2, []gs.Value{gs.S("other"), gs.S(strconv.Itoa(other.ID))}), hostPeer)
	require.Len(t, h.sent, count, "room change answered")
	require.False(t, other.Active, "room change activated the other room")
	require.True(t, h.handoffs.Valid("192.0.2.2", "other"), "room change consumed the handoff")
	require.Same(t, room, s.room)
	// The same room's login is answered again.
	h.grant("user", h.now.Add(time.Minute))
	h.probe.receive(request(2, 0xd2, []gs.Value{gs.S("user"), gs.S(strconv.Itoa(room.ID))}), hostPeer)
	require.Len(t, h.sent, count+1, "repeated login not answered")
	require.Same(t, room, s.room)
}

func TestHostLoginFromANewPortReplacesTheOldSession(t *testing.T) {
	h := newHarness(t)
	room := h.register("user", "description:7777")
	h.grant("user", h.now.Add(time.Minute))
	h.probe.receive(syn(0), hostPeer)
	h.probe.receive(request(0, 0xd2, []gs.Value{gs.S("user"), gs.S(strconv.Itoa(room.ID))}), hostPeer)
	moved := netip.AddrPortFrom(hostPeer.Addr(), hostPeer.Port()+1)
	h.grant("user", h.now.Add(time.Minute))
	h.probe.receive(syn(0), moved)
	h.probe.receive(request(0, 0xd2, []gs.Value{gs.S("user"), gs.S(strconv.Itoa(room.ID))}), moved)
	require.Len(t, h.probe.sessions, 1, "old session kept")
	require.Same(t, room, h.probe.sessions[moved].room)
	// The old transport can no longer end the room.
	h.probe.receive(hdr(srp.Header{Flags: srp.IDENT | srp.FIN, Segment: 1, Ack: 1}), hostPeer)
	h.now = h.now.Add(ActiveIdle / 2)
	h.probe.expireSessions()
	require.Same(t, room, h.rooms.ActiveRoom(room.ID), "room removed by the old session")
	require.Len(t, h.probe.sessions, 1, "new session ended")
}

func TestServeAnswersOverUDPAndEndsSessionsOnShutdown(t *testing.T) {
	now := time.Now()
	info := hostchanneltest.XIIIInfo
	rt := service.NewRuntime(&info, nil, hostchanneltest.Quiet())
	rt.Now = func() time.Time { return now }
	rooms := hostchanneltest.NewRooms(rt)
	handoffs := router.NewHandoffs(rt.Now)
	probe := New(rt, handoffs, rooms, hostchanneltest.XIIICodec{})
	server, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer server.Close()
	client, err := net.DialUDP("udp4", nil, server.LocalAddr().(*net.UDPAddr))
	require.NoError(t, err)
	defer client.Close()

	rt.Mu.Lock()
	room := rooms.Register("user", "127.0.0.1", hostchanneltest.XIIISpec("description:7777"))
	handoffs.Grant("127.0.0.1", "user", now.Add(time.Minute))
	rt.Mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- probe.Serve(ctx, server) }()

	exchange := func(packet []byte) []byte {
		t.Helper()
		_, err := client.Write(packet)
		require.NoError(t, err)
		_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
		buf := make([]byte, 2048)
		n, err := client.Read(buf)
		require.NoError(t, err)
		return buf[:n]
	}
	h, _ := srp.ParseHeader(exchange(syn(0)))
	require.Equal(t, uint16(srp.IDENT|srp.SYN|srp.ACK), h.Flags, "SYN-ACK %+v", h)
	gh, fields := response(t, exchange(request(0, 0xd2, []gs.Value{gs.S("user"), gs.S(strconv.Itoa(room.ID))})))
	require.Equal(t, 0x26, gh.MessageType, "login reply %+v", gh)
	require.True(t, fields[0].Is("210"), "login reply %v", fields)
	rt.Mu.Lock()
	notified := probe.NotifyHost(room, [][]gs.Value{{gs.S("51"), gs.L(gs.S("guest"))}})
	rt.Mu.Unlock()
	require.True(t, notified, "notification not sent")
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 2048)
	n, err := client.Read(buf)
	require.NoError(t, err, "notification not received")
	gh, fields = response(t, buf[:n])
	require.Equal(t, 0xd1, gh.MessageType, "notification %+v %v", gh, fields)
	require.True(t, gs.EqualValues(fields, []gs.Value{gs.S("51"), gs.L(gs.S("guest"))}), "notification %v", fields)

	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "Serve did not stop")
	}
	rt.Mu.Lock()
	defer rt.Mu.Unlock()
	require.Empty(t, probe.sessions, "shutdown kept the host session")
	require.Nil(t, rooms.ActiveRoom(room.ID), "shutdown kept the room")
	require.False(t, probe.NotifyHost(room, [][]gs.Value{{gs.S("51"), gs.L(gs.S("guest"))}}), "notified after shutdown")
}
