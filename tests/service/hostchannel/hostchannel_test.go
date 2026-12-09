package hostchannel_test

import (
	"context"
	"net"
	"net/netip"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/srp"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/hostchannel"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/router"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/hostchanneltest"
)

// Ports of internal/srp's probe tests over a served loopback UDP socket; the
// tests of the channel's session internals stay with the package.

const hostIP = "127.0.0.1"

type harness struct {
	t        *testing.T
	rt       *service.Runtime
	rooms    *hostchanneltest.Rooms
	handoffs *router.Handoffs
	probe    *hostchannel.Service
	server   netip.AddrPort
	host     *net.UDPConn
	now      time.Time
}

// newHarness serves a host channel on loopback; relay, when set, is
// attached before serving.
func newHarness(t *testing.T, relay hostchannel.Relay) *harness {
	h := &harness{t: t, now: time.Unix(1_000_000, 0)}
	info := hostchanneltest.XIIIInfo
	h.rt = service.NewRuntime(&info, nil, hostchanneltest.Quiet())
	h.rt.Now = func() time.Time { return h.now }
	h.rooms = hostchanneltest.NewRooms(h.rt)
	h.handoffs = router.NewHandoffs(h.rt.Now)
	h.probe = hostchannel.New(h.rt, h.handoffs, h.rooms, hostchanneltest.XIIICodec{})
	if relay != nil {
		h.probe.AttachRelay(relay)
	}
	server := h.listen()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.probe.Serve(ctx, server) }()
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-done)
	})
	h.server = server.LocalAddr().(*net.UDPAddr).AddrPort()
	h.host = h.listen()
	return h
}

func (h *harness) listen() *net.UDPConn {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(h.t, err)
	h.t.Cleanup(func() { conn.Close() })
	return conn
}

func (h *harness) locked(fn func()) {
	h.rt.Mu.Lock()
	defer h.rt.Mu.Unlock()
	fn()
}

func (h *harness) send(packet []byte) {
	h.t.Helper()
	_, err := h.host.WriteToUDPAddrPort(packet, h.server)
	require.NoError(h.t, err)
}

func (h *harness) next() []byte {
	h.t.Helper()
	buf := make([]byte, 4096)
	require.NoError(h.t, h.host.SetReadDeadline(time.Now().Add(3*time.Second)))
	n, err := h.host.Read(buf)
	require.NoError(h.t, err)
	return buf[:n]
}

func (h *harness) silent() {
	h.t.Helper()
	require.NoError(h.t, h.host.SetReadDeadline(time.Now().Add(50*time.Millisecond)))
	n, err := h.host.Read(make([]byte, 4096))
	var ne net.Error
	require.ErrorAs(h.t, err, &ne, "unexpected datagram of %d bytes", n)
	require.True(h.t, ne.Timeout(), "unexpected datagram of %d bytes (%v)", n, err)
}

// register records a pending room for owner at the host's address and
// grants owner's sign-in handoff.
func (h *harness) register(owner, info string) *lobby.Room {
	var room *lobby.Room
	h.locked(func() {
		room = h.rooms.Register(owner, hostIP, hostchanneltest.XIIISpec(info))
		h.handoffs.Grant(hostIP, owner, h.now.Add(time.Minute))
	})
	return room
}

// login opens a session and signs owner in for room, returning the reply.
func (h *harness) login(owner string, room *lobby.Room) []gs.Value {
	h.t.Helper()
	h.send(hostchanneltest.SYN(0))
	h.next()
	h.send(hostchanneltest.Request(0, 0xd2, []gs.Value{gs.S(owner), gs.S(strconv.Itoa(room.ID))}))
	_, fields := hostchanneltest.Response(h.t, h.next())
	return fields
}

func (h *harness) notify(room *lobby.Room, events ...[]gs.Value) bool {
	var sent bool
	h.locked(func() { sent = h.probe.NotifyHost(room, events) })
	return sent
}

func (h *harness) active(room *lobby.Room) bool {
	var active bool
	h.locked(func() { active = h.rooms.ActiveRoom(room.ID) == room })
	return active
}

// emptySegment is answered with an ACK only while a session exists.
func emptySegment(segment uint16) []byte {
	return hostchanneltest.Hdr(srp.Header{Signature: 0x1234, Flags: srp.IDENT, Segment: segment})
}

func TestHostLoginRequiresTheHandoffAndRoomOwnership(t *testing.T) {
	h := newHarness(t, nil)
	room := h.register("user", "description:7777")
	h.send(hostchanneltest.SYN(0))
	h.next()
	id := strconv.Itoa(room.ID)
	for i, payload := range [][]gs.Value{
		{gs.S("other"), gs.S(id)},
		{gs.S("user"), gs.S("99999999999999999999")},
		{gs.S("user"), gs.S(strconv.Itoa(room.ID + 1))},
		{gs.S("user"), gs.S("-" + id)},
	} {
		h.send(hostchanneltest.Request(uint16(i), 0xd2, payload))
	}
	h.silent()
	require.False(t, h.active(room), "unauthorized login accepted")
	h.locked(func() { require.True(t, h.handoffs.Valid(hostIP, "user"), "rejected login consumed the handoff") })
}

func TestHostMatchAndScoreUpdatesAreAcknowledgedForOwnedRoom(t *testing.T) {
	h := newHarness(t, nil)
	room := h.register("user", "description:7777")
	h.login("user", room)
	id := strconv.Itoa(room.ID)
	for _, c := range []struct {
		segment uint16
		subtype string
		values  []gs.Value
	}{
		{1, "17", []gs.Value{gs.S(id), gs.S("0")}},
		{2, "31", []gs.Value{gs.S(id), gs.S("1024"), gs.B([]byte("player=5"))}},
		{3, "45", []gs.Value{gs.S(id)}},
	} {
		packet := hostchanneltest.Request(c.segment, 0xd1, []gs.Value{gs.S(c.subtype), gs.L(c.values...)})
		h.send(packet)
		reply := h.next()
		gh, fields := hostchanneltest.Response(t, reply)
		require.Equal(t, 0x26, gh.MessageType, "subtype %s reply %+v %v", c.subtype, gh, fields)
		require.True(t, gs.EqualValues(fields, []gs.Value{gs.S(c.subtype), gs.L(gs.S(id))}),
			"subtype %s reply %+v %v", c.subtype, gh, fields)
		require.Zero(t, srp.Checksum(reply), "reply checksum")
		h.send(packet)
		require.Equal(t, reply, h.next(), "retransmitted request not answered from cache")
	}
	h.locked(func() { require.Equal(t, "player=5", string(room.AdditionalInfo)) })
	h.send(hostchanneltest.Request(4, 0xd1, []gs.Value{gs.S("31"), gs.L(gs.S("9999"), gs.S("1024"), gs.B([]byte("forged")))}))
	h.silent()
	h.locked(func() { require.Equal(t, "player=5", string(room.AdditionalInfo), "forged room update accepted") })
}

func TestNotificationsFollowTheLoginAndFINEndsTheRoom(t *testing.T) {
	h := newHarness(t, nil)
	room := h.register("user", "description:7777")
	h.login("user", room)
	require.True(t, h.notify(room, []gs.Value{gs.S("51"), gs.L(gs.S("guest"))}), "notification not sent")
	header, err := srp.ParseHeader(h.next())
	require.NoError(t, err)
	require.Equal(t, uint16(2), header.Segment, "the login reply took sequence 1")
	h.send(hostchanneltest.Hdr(srp.Header{Signature: 0x1234, Flags: srp.IDENT | srp.FIN, Segment: 1}))
	h.next() // the FIN's acknowledgement
	require.False(t, h.active(room), "FIN kept the room")
	h.send(emptySegment(2))
	h.silent()
}

func TestRepeatedSYNKeepsTheLoggedInSession(t *testing.T) {
	h := newHarness(t, nil)
	room := h.register("user", "description:7777")
	h.login("user", room)
	h.send(hostchanneltest.SYN(0))
	h.next() // SYN-ACK again
	require.True(t, h.active(room), "repeated SYN removed the room")
	require.True(t, h.notify(room, []gs.Value{gs.S("51"), gs.L(gs.S("guest"))}), "room lost its session")
	header, err := srp.ParseHeader(h.next())
	require.NoError(t, err)
	require.Equal(t, uint16(2), header.Segment, "repeated SYN reset the sequence")
	id := strconv.Itoa(room.ID)
	h.send(hostchanneltest.Request(1, 0xd1, []gs.Value{gs.S("45"), gs.L(gs.S(id))}))
	_, fields := hostchanneltest.Response(t, h.next())
	require.True(t, gs.EqualValues([]gs.Value{gs.S("45"), gs.L(gs.S(id))}, fields), "host operation %v", fields)
}

func TestNewHandshakeEndsTheLoggedInSessionAndItsRoom(t *testing.T) {
	h := newHarness(t, nil)
	room := h.register("user", "description:7777")
	h.login("user", room)
	syn := srp.Window{10, 0x5678, 0, 536}.Append(hostchanneltest.Hdr(srp.Header{Size: 8, Flags: srp.IDENT | srp.SYN}))
	h.send(syn)
	h.next() // SYN-ACK for the new session
	require.False(t, h.active(room), "a new handshake kept the old session's room")
	require.False(t, h.notify(room, []gs.Value{gs.S("51"), gs.L(gs.S("guest"))}), "notified a removed room")
	// The new session is open but owns no room.
	h.send(hostchanneltest.Hdr(srp.Header{Signature: 0x5678, Flags: srp.IDENT, Segment: 1}))
	h.next()
}

// rewriteRelay replaces every event's address field, as a relay shows a
// guest at its relay endpoint.
type rewriteRelay struct{ rooms []*lobby.Room }

func (r *rewriteRelay) HostEvents(room *lobby.Room, events [][]gs.Value) [][]gs.Value {
	r.rooms = append(r.rooms, room)
	out := make([][]gs.Value, len(events))
	for i, event := range events {
		out[i] = []gs.Value{event[0], gs.L(event[1].Items[0], gs.S("203.0.113.9"))}
	}
	return out
}

func TestHostNotificationsPassThroughTheRelay(t *testing.T) {
	r := &rewriteRelay{}
	h := newHarness(t, r)
	room := h.register("user", "description:7777")
	h.login("user", room)
	event := []gs.Value{gs.S("50"), gs.L(gs.S("guest"), gs.S("192.0.2.3"))}
	require.True(t, h.notify(room, event), "notification not sent")
	h.locked(func() { require.Equal(t, []*lobby.Room{room}, r.rooms) })
	_, fields := hostchanneltest.Response(t, h.next())
	require.True(t, gs.EqualValues([]gs.Value{gs.S("50"), gs.L(gs.S("guest"), gs.S("203.0.113.9"))}, fields),
		"sent %v", fields)
	require.True(t, event[1].Items[1].Is("192.0.2.3"), "event modified")
}
