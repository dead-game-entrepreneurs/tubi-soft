package hostchannel

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"testing"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/srp"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/router"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

// Ports internal/srp's probe tests against a fake lobby registry (the
// datagram tests live in internal/protocol/srp).

func hdr(h srp.Header) []byte { return h.Append(nil) }

func syn(segment uint16) []byte {
	return srp.Window{10, 0x1234, 0, 536}.Append(hdr(srp.Header{Size: 8, Flags: srp.IDENT | srp.SYN, Segment: segment}))
}

var xiiiInfo = game.Info{Slug: "xiii", Product: "XIIIPS2US", DisplayName: "XIII", GameVersion: "1.0",
	SDKVersion: "XIIIPS21.0", DefaultPorts: [3]int{30000, 30001, 30002}}

// fakeRooms is the part of the lobby registry the host channel uses, with
// the old rooms.Registry semantics.
type fakeRooms struct {
	rt     *service.Runtime
	rooms  map[int]*lobby.Room
	nextID int
}

func newFakeRooms(rt *service.Runtime) *fakeRooms {
	return &fakeRooms{rt: rt, rooms: map[int]*lobby.Room{}, nextID: 1}
}

func (f *fakeRooms) register(owner, peerIP string, spec lobby.RoomSpec) *lobby.Room {
	room := &lobby.Room{RoomSpec: spec, ID: f.nextID, Owner: storage.Fold(owner), OwnerName: owner, PeerIP: peerIP,
		PendingUntil: f.rt.Now().Add(lobby.PendingRoomDuration), Members: map[lobby.Member]struct{}{},
		MemberInfo: map[lobby.Member][]byte{}, HostConnections: map[any]struct{}{}}
	f.nextID++
	f.rooms[room.ID] = room
	return room
}

func (f *fakeRooms) Activate(id int, owner, peerIP string) *lobby.Room {
	f.ExpirePending()
	room := f.rooms[id]
	if room == nil || room.Dedicated || room.Owner != owner || room.PeerIP != peerIP {
		return nil
	}
	room.Active = true
	return room
}

func (f *fakeRooms) Remove(id int, owner, peerIP string) {
	room := f.rooms[id]
	if room == nil || room.Owner != owner || room.PeerIP != peerIP {
		return
	}
	delete(f.rooms, id)
	room.Active = false
	room.HostConnections = map[any]struct{}{}
	service.Publish(f.rt, lobby.RoomRemoved, room)
}

func (f *fakeRooms) ActiveRoom(id int) *lobby.Room {
	if room := f.rooms[id]; room != nil && room.Active {
		return room
	}
	return nil
}

func (f *fakeRooms) ExpirePending() {
	now := f.rt.Now()
	for id, room := range f.rooms {
		if !room.Active && !room.PendingUntil.After(now) {
			delete(f.rooms, id)
		}
	}
}

func (f *fakeRooms) activeCount() int {
	n := 0
	for _, room := range f.rooms {
		if room.Active {
			n++
		}
	}
	return n
}

// xiiiCodec copies the XIII host-channel hooks from the Python service's
// games/xiii.py (the real codec lives with the title).
type xiiiCodec struct{}

func (xiiiCodec) PlayerPort(info []byte) (int, error) {
	if len(info) != 4 {
		return 0, errors.New("XIII player info requires one four-byte port")
	}
	port := binary.LittleEndian.Uint32(info)
	if port < 1 || port > 65535 {
		return 0, errors.New("invalid XIII player-info port")
	}
	return int(port), nil
}

func (xiiiCodec) MemberEvents(room *lobby.Room, username, ip string, info []byte, isNew bool) ([][]gs.Value, error) {
	var events [][]gs.Value
	if isNew {
		events = append(events, []gs.Value{gs.S("50"), gs.L(gs.S(username), gs.S("0"), gs.S(strconv.Itoa(room.ID)),
			gs.S(ip), gs.S(""), gs.B(nil), gs.S("0"))})
	}
	return append(events, []gs.Value{gs.S("66"), gs.L(gs.S(username), gs.B(info))}), nil
}

func (xiiiCodec) MemberLeft(username string) ([]gs.Value, error) {
	return []gs.Value{gs.S("51"), gs.L(gs.S(username))}, nil
}

func (xiiiCodec) HostOperation(room *lobby.Room, fields []gs.Value) ([]gs.Value, error) {
	id := strconv.Itoa(room.ID)
	if !room.Active || len(fields) != 2 || !fields[0].IsString() || !fields[1].IsList() {
		return nil, nil
	}
	subtype, values := fields[0].Text, fields[1].Items
	if len(values) == 0 || !values[0].Is(id) {
		return nil, nil
	}
	switch {
	case subtype == "17" && len(values) == 2 && values[1].IsString():
		if !isDecimal(values[1].Text) {
			return nil, nil
		}
	case subtype == "45" && len(values) == 1:
	case subtype == "31" && len(values) == 3 && values[1].Is("1024") && values[2].IsBinary() &&
		len(values[2].Bytes) <= 16384:
		room.AdditionalInfo = values[2].Bytes
	default:
		return nil, nil
	}
	return []gs.Value{gs.S(subtype), gs.L(gs.S(id))}, nil
}

type sent struct {
	packet []byte
	peer   netip.AddrPort
}

type harness struct {
	rt       *service.Runtime
	rooms    *fakeRooms
	handoffs *router.Handoffs
	probe    *Service
	sent     []sent
	now      time.Time
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func newHarness(t *testing.T) *harness {
	h := &harness{now: time.Unix(1_000_000, 0)}
	info := xiiiInfo
	h.rt = service.NewRuntime(&info, nil, quiet())
	h.rt.Now = func() time.Time { return h.now }
	h.rooms = newFakeRooms(h.rt)
	h.handoffs = router.NewHandoffs(h.rt.Now)
	h.probe = New(h.rt, h.handoffs, h.rooms, xiiiCodec{})
	detach := h.probe.Attach(func(packet []byte, peer netip.AddrPort) { h.sent = append(h.sent, sent{packet, peer}) })
	t.Cleanup(detach)
	return h
}

func (h *harness) last() []byte { return h.sent[len(h.sent)-1].packet }

var hostPeer = netip.MustParseAddrPort("192.0.2.2:1024")

func xiiiSpec(info string) lobby.RoomSpec {
	return lobby.RoomSpec{Name: "Example", Product: xiiiInfo.Product, GroupType: "6", ParentID: "1", Flags: "8208",
		MaxPlayers: "16", MaxSpectators: "0", Info: []byte(info), AdditionalInfo: nil, GamePort: "7777",
		GameVersion: "1.0", SDKVersion: "XIIIPS21.0", LocalIP: "192.0.2.2"}
}

func (h *harness) register(owner, info string) *lobby.Room {
	return h.rooms.register(owner, hostPeer.Addr().String(), xiiiSpec(info))
}

func (h *harness) grant(user string, until time.Time) { h.handoffs.Grant("192.0.2.2", user, until) }

func request(segment uint16, messageType int, payload []gs.Value) []byte {
	encoded, _ := gs.Encode(payload)
	encrypted, _ := gs.XOREncrypt(encoded)
	gsHeader, _ := gs.Header{Size: gs.HeaderSize + len(encrypted), Priority: 1, MessageType: messageType,
		Sender: 4, Receiver: 2}.Encode()
	frame := append(gsHeader, encrypted...)
	return append(hdr(srp.Header{Size: uint16(len(frame)), Flags: srp.IDENT, Segment: segment}), frame...)
}

func response(t *testing.T, packet []byte) (gs.Header, []gs.Value) {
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
		header, _ := srp.ParseHeader(h.last())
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
	room := h.register("host", "info")
	h.rooms.Activate(room.ID, "host", room.PeerIP)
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
	header, _ := srp.ParseHeader(packet)
	if header.Flags != srp.IDENT || header.Segment != 19 || header.Ack != 0xffff {
		t.Fatalf("notification header %+v", header)
	}
	frames := packet[srp.HeaderSize : srp.HeaderSize+int(header.Size)]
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
	h.probe.receive(hdr(srp.Header{Signature: 0x1234, Flags: srp.IDENT | srp.ACK, Segment: 0xffff, Ack: 19}), hostPeer)
	if len(s.notifications) != 0 {
		t.Fatalf("notifications %v", s.notifications)
	}
	h.now = h.now.Add(10 * time.Second)
	h.probe.retryNotifications()
	if len(h.sent) != 2 {
		t.Fatalf("acknowledged notification retried")
	}
}

// The lobby's PlayerPort call moved into MemberInfo: invalid guest data is
// an error (closing the guest's connection) and nothing is sent; the
// owner's data is skipped before it is parsed.
func TestMemberInfoRejectsInvalidGuestDataAndMemberLeftNotifies(t *testing.T) {
	h := newHarness(t)
	room := h.register("host", "info")
	h.rooms.Activate(room.ID, "host", room.PeerIP)
	s := newSession(0x1234, 0, h.now)
	s.room = room
	h.probe.sessions[hostPeer] = s
	if ok, err := h.probe.MemberInfo(room, "guest", "192.0.2.3", []byte("bad"), true); ok || err == nil {
		t.Fatalf("invalid guest data: %v %v", ok, err)
	}
	if ok, err := h.probe.MemberInfo(room, "host", room.PeerIP, []byte("bad"), true); ok || err != nil {
		t.Fatalf("owner data: %v %v", ok, err)
	}
	if len(h.sent) != 0 {
		t.Fatal("notification sent")
	}
	h.probe.MemberLeft(room, "guest")
	if len(h.sent) != 1 {
		t.Fatal("member-left not sent")
	}
	packet := h.last()
	header, _ := srp.ParseHeader(packet)
	gh, _ := gs.DecodeHeader(packet[srp.HeaderSize : srp.HeaderSize+gs.HeaderSize])
	plain, _ := gs.XORDecrypt(packet[srp.HeaderSize+gs.HeaderSize : srp.HeaderSize+int(header.Size)])
	fields, err := gs.Decode(plain)
	if err != nil || gh.MessageType != 0xd1 ||
		!gs.EqualValues(fields, []gs.Value{gs.S("51"), gs.L(gs.S("guest"))}) {
		t.Fatalf("member-left %+v %v %v", gh, fields, err)
	}
}

func TestNotificationRetriesAreBoundedAndRingSlotsAreNotReused(t *testing.T) {
	h := newHarness(t)
	room := h.register("host", "info")
	h.rooms.Activate(room.ID, "host", room.PeerIP)
	s := newSession(0x1234, 0, h.now)
	s.room = room
	h.probe.sessions[hostPeer] = s
	event := [][]gs.Value{{gs.S("51"), gs.L(gs.S("guest"))}}
	if !h.probe.NotifyHost(room, event) {
		t.Fatal("notification not sent")
	}
	// The ring slot is busy until acknowledged: data replies and further
	// notifications wait for it after a full ring.
	for range srp.SequenceModulus - 1 {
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
	if want := count + srp.SequenceModulus*(MaxAttempts-1); len(h.sent) != want {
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
	packet := hdr(srp.Header{Signature: 0x1234, Flags: srp.IDENT, Segment: 2, Ack: 0xffff})
	h.probe.receive(packet, hostPeer)
	if len(h.sent) != 1 || h.sent[0].peer != hostPeer {
		t.Fatalf("sent %v", h.sent)
	}
	ack := h.sent[0].packet
	if got, _ := srp.ParseHeader(ack); got.Signature != 0x1234 || got.Size != 0 || got.Flags != srp.IDENT|srp.ACK ||
		got.Segment != 0xffff || got.Ack != 2 || len(ack) != srp.HeaderSize {
		t.Fatalf("ack %+v", got)
	}
	if srp.Checksum(ack) != 0 {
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
	h.probe.receive(hdr(srp.Header{Signature: 0x1234, Flags: srp.IDENT | srp.ACK, Segment: 0xffff, Ack: 7}), hostPeer)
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
	h.grant("user", h.now) // expired
	h.probe.receive(syn(0), hostPeer)
	if len(h.sent) != 0 {
		t.Fatal("SYN with an expired handoff answered")
	}
	h.grant("user", h.now.Add(time.Minute))
	h.probe.receive(append(syn(0), make([]byte, MaxDatagram)...), hostPeer)
	h.probe.receive(hdr(srp.Header{Size: 1, Flags: srp.IDENT | srp.SYN}), hostPeer) // declared size too long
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
	room := h.register("user", "2?17?20?10?N?8:7777")
	h.grant("user", h.now.Add(time.Minute))
	h.probe.receive(syn(0), hostPeer)
	packet := request(0, 0xd2, []gs.Value{gs.S("User"), gs.S(strconv.Itoa(room.ID))})
	h.probe.receive(append(packet, make([]byte, 548-len(packet))...), hostPeer)
	if !room.Active {
		t.Fatal("room not activated")
	}
	if h.handoffs.Valid("192.0.2.2", "user") {
		t.Fatal("pending handoff not consumed")
	}
	reply := h.last()
	if srp.Checksum(reply) != 0 {
		t.Fatal("reply checksum")
	}
	gh, fields := response(t, reply)
	want := []gs.Value{gs.S("210"), gs.L(gs.S("1"), gs.S(strconv.Itoa(room.ID)))}
	if gh.MessageType != 0x26 || gh.Sender != 2 || gh.Receiver != 4 || !gs.EqualValues(fields, want) {
		t.Fatalf("reply %+v %v", gh, fields)
	}
	if n := h.rooms.activeCount(); n != 1 {
		t.Fatalf("active rooms %d", n)
	}
	h.probe.receive(hdr(srp.Header{Flags: srp.IDENT | srp.FIN, Segment: 1, Ack: 1}), hostPeer)
	if n := h.rooms.activeCount(); n != 0 {
		t.Fatalf("active rooms %d", n)
	}
	if len(h.probe.sessions) != 0 {
		t.Fatal("session kept after FIN")
	}
}

func TestHostLoginRequiresTheHandoffAndRoomOwnership(t *testing.T) {
	h := newHarness(t)
	room := h.register("user", "description:7777")
	h.grant("user", h.now.Add(time.Minute))
	h.probe.receive(syn(0), hostPeer)
	count := len(h.sent)
	id := strconv.Itoa(room.ID)
	for i, payload := range [][]gs.Value{
		{gs.S("other"), gs.S(id)},
		{gs.S("user"), gs.S("99999999999999999999")},
		{gs.S("user"), gs.S(strconv.Itoa(room.ID + 1))},
		{gs.S("user"), gs.S("-" + id)},
	} {
		h.probe.receive(request(uint16(i), 0xd2, payload), hostPeer)
	}
	if len(h.sent) != count || room.Active {
		t.Fatal("unauthorized login accepted")
	}
	if !h.handoffs.Valid("192.0.2.2", "user") {
		t.Fatal("rejected login consumed the handoff")
	}
}

func TestHostMatchAndScoreUpdatesAreAcknowledgedForOwnedRoom(t *testing.T) {
	h := newHarness(t)
	room := h.register("user", "description:7777")
	h.grant("user", h.now.Add(time.Minute))
	h.probe.receive(syn(0), hostPeer)
	id := strconv.Itoa(room.ID)
	h.probe.receive(request(0, 0xd2, []gs.Value{gs.S("user"), gs.S(id)}), hostPeer)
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
		if srp.Checksum(reply) != 0 {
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
	room := h.register("user", "description:7777")
	h.grant("user", h.now.Add(time.Minute))
	h.probe.receive(syn(0), hostPeer)
	h.probe.receive(request(0, 0xd2, []gs.Value{gs.S("user"), gs.S(strconv.Itoa(room.ID))}), hostPeer)
	// The room closes through its owner's TCP connection.
	h.rooms.Remove(room.ID, room.Owner, room.PeerIP)
	if len(h.probe.sessions) != 0 {
		t.Fatal("session kept for a removed room")
	}

	room = h.register("user", "description:7777")
	h.grant("user", h.now.Add(time.Minute))
	h.probe.receive(syn(0), hostPeer)
	h.probe.receive(request(0, 0xd2, []gs.Value{gs.S("user"), gs.S(strconv.Itoa(room.ID))}), hostPeer)
	h.now = h.now.Add(ActiveIdle)
	h.probe.expireSessions()
	if len(h.probe.sessions) != 1 || !room.Active {
		t.Fatal("session expired early")
	}
	h.now = h.now.Add(time.Second)
	h.probe.expireSessions()
	if len(h.probe.sessions) != 0 || h.rooms.ActiveRoom(room.ID) != nil {
		t.Fatal("idle session or its room kept")
	}
}

func TestInProcessHooksDriveTheChannelWithoutASocket(t *testing.T) {
	h := newHarness(t)
	room := h.register("user", "description:7777")
	h.rooms.Activate(room.ID, "user", room.PeerIP)
	h.probe.AddHostSession(hostPeer, 0x1234, 0, 3, room)
	if !h.probe.HasSession(hostPeer) {
		t.Fatal("session not installed")
	}
	if !h.probe.NotifyHost(room, [][]gs.Value{{gs.S("51"), gs.L(gs.S("guest"))}}) {
		t.Fatal("notification not sent")
	}
	if header, _ := srp.ParseHeader(h.last()); header.Segment != 3 {
		t.Fatalf("sequence %d", header.Segment)
	}
	h.probe.Receive(hdr(srp.Header{Signature: 0x1234, Flags: srp.IDENT | srp.FIN, Segment: 1}), hostPeer)
	if h.probe.HasSession(hostPeer) || h.rooms.ActiveRoom(room.ID) != nil {
		t.Fatal("FIN kept the session or its room")
	}
}

func TestServeAnswersOverUDPAndEndsSessionsOnShutdown(t *testing.T) {
	now := time.Now()
	info := xiiiInfo
	rt := service.NewRuntime(&info, nil, quiet())
	rt.Now = func() time.Time { return now }
	rooms := newFakeRooms(rt)
	handoffs := router.NewHandoffs(rt.Now)
	probe := New(rt, handoffs, rooms, xiiiCodec{})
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

	rt.Mu.Lock()
	room := rooms.register("user", "127.0.0.1", xiiiSpec("description:7777"))
	handoffs.Grant("127.0.0.1", "user", now.Add(time.Minute))
	rt.Mu.Unlock()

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
	if h, _ := srp.ParseHeader(exchange(syn(0))); h.Flags != srp.IDENT|srp.SYN|srp.ACK {
		t.Fatalf("SYN-ACK %+v", h)
	}
	if _, fields := response(t, exchange(request(0, 0xd2, []gs.Value{gs.S("user"), gs.S(strconv.Itoa(room.ID))}))); !fields[0].Is("210") {
		t.Fatalf("login reply %v", fields)
	}
	rt.Mu.Lock()
	if !probe.NotifyHost(room, [][]gs.Value{{gs.S("51"), gs.L(gs.S("guest"))}}) {
		t.Fatal("notification not sent")
	}
	rt.Mu.Unlock()
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 2048)
	if n, err := client.Read(buf); err != nil || n < srp.HeaderSize {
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
	rt.Mu.Lock()
	defer rt.Mu.Unlock()
	if len(probe.sessions) != 0 || rooms.ActiveRoom(room.ID) != nil {
		t.Fatal("shutdown kept the host session or its room")
	}
	if probe.NotifyHost(room, [][]gs.Value{{gs.S("51"), gs.L(gs.S("guest"))}}) {
		t.Fatal("notified after shutdown")
	}
}
