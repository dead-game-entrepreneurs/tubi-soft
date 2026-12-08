package hostchannel_test

import (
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

// Ports of internal/srp's probe tests that drive the host channel only
// through its in-process hooks (Attach, Receive, AddHostSession); the tests
// of its session internals stay with the package.

var hostPeer = hostchanneltest.HostPeer

type sent struct {
	packet []byte
	peer   netip.AddrPort
}

type harness struct {
	rt       *service.Runtime
	rooms    *hostchanneltest.Rooms
	handoffs *router.Handoffs
	probe    *hostchannel.Service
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
	h.probe = hostchannel.New(h.rt, h.handoffs, h.rooms, hostchanneltest.XIIICodec{})
	detach := h.probe.Attach(func(packet []byte, peer netip.AddrPort) { h.sent = append(h.sent, sent{packet, peer}) })
	t.Cleanup(detach)
	return h
}

func (h *harness) last() []byte { return h.sent[len(h.sent)-1].packet }

func (h *harness) register(owner, info string) *lobby.Room {
	return h.rooms.Register(owner, hostPeer.Addr().String(), hostchanneltest.XIIISpec(info))
}

func (h *harness) grant(user string, until time.Time) { h.handoffs.Grant("192.0.2.2", user, until) }

func TestHostLoginRequiresTheHandoffAndRoomOwnership(t *testing.T) {
	h := newHarness(t)
	room := h.register("user", "description:7777")
	h.grant("user", h.now.Add(time.Minute))
	h.probe.Receive(hostchanneltest.SYN(0), hostPeer)
	count := len(h.sent)
	id := strconv.Itoa(room.ID)
	for i, payload := range [][]gs.Value{
		{gs.S("other"), gs.S(id)},
		{gs.S("user"), gs.S("99999999999999999999")},
		{gs.S("user"), gs.S(strconv.Itoa(room.ID + 1))},
		{gs.S("user"), gs.S("-" + id)},
	} {
		h.probe.Receive(hostchanneltest.Request(uint16(i), 0xd2, payload), hostPeer)
	}
	require.Len(t, h.sent, count, "unauthorized login answered")
	require.False(t, room.Active, "unauthorized login accepted")
	require.True(t, h.handoffs.Valid("192.0.2.2", "user"), "rejected login consumed the handoff")
}

func TestHostMatchAndScoreUpdatesAreAcknowledgedForOwnedRoom(t *testing.T) {
	h := newHarness(t)
	room := h.register("user", "description:7777")
	h.grant("user", h.now.Add(time.Minute))
	h.probe.Receive(hostchanneltest.SYN(0), hostPeer)
	id := strconv.Itoa(room.ID)
	h.probe.Receive(hostchanneltest.Request(0, 0xd2, []gs.Value{gs.S("user"), gs.S(id)}), hostPeer)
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
		h.probe.Receive(packet, hostPeer)
		reply := h.last()
		gh, fields := hostchanneltest.Response(t, reply)
		require.Equal(t, 0x26, gh.MessageType, "subtype %s reply %+v %v", c.subtype, gh, fields)
		require.True(t, gs.EqualValues(fields, []gs.Value{gs.S(c.subtype), gs.L(gs.S(id))}),
			"subtype %s reply %+v %v", c.subtype, gh, fields)
		require.Zero(t, srp.Checksum(reply), "reply checksum")
		count := len(h.sent)
		h.probe.Receive(packet, hostPeer)
		require.Len(t, h.sent, count+1, "retransmitted request not answered")
		require.Equal(t, reply, h.last(), "retransmitted request not answered from cache")
	}
	require.Equal(t, "player=5", string(room.AdditionalInfo))
	count := len(h.sent)
	h.probe.Receive(hostchanneltest.Request(4, 0xd1, []gs.Value{gs.S("31"), gs.L(gs.S("9999"), gs.S("1024"), gs.B([]byte("forged")))}), hostPeer)
	require.Len(t, h.sent, count, "forged room update answered")
	require.Equal(t, "player=5", string(room.AdditionalInfo), "forged room update accepted")
}

func TestInProcessHooksDriveTheChannelWithoutASocket(t *testing.T) {
	h := newHarness(t)
	room := h.register("user", "description:7777")
	h.rooms.Activate(room.ID, "user", room.PeerIP)
	h.probe.AddHostSession(hostPeer, 0x1234, 0, 3, room)
	require.True(t, h.probe.HasSession(hostPeer), "session not installed")
	require.True(t, h.probe.NotifyHost(room, [][]gs.Value{{gs.S("51"), gs.L(gs.S("guest"))}}), "notification not sent")
	header, _ := srp.ParseHeader(h.last())
	require.Equal(t, uint16(3), header.Segment, "sequence")
	h.probe.Receive(hostchanneltest.Hdr(srp.Header{Signature: 0x1234, Flags: srp.IDENT | srp.FIN, Segment: 1}), hostPeer)
	require.False(t, h.probe.HasSession(hostPeer), "FIN kept the session")
	require.Nil(t, h.rooms.ActiveRoom(room.ID), "FIN kept the room")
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
	h := newHarness(t)
	room := h.register("user", "description:7777")
	h.rooms.Activate(room.ID, "user", room.PeerIP)
	h.probe.AddHostSession(hostPeer, 0x1234, 0, 3, room)
	r := &rewriteRelay{}
	h.probe.AttachRelay(r)
	event := []gs.Value{gs.S("50"), gs.L(gs.S("guest"), gs.S("192.0.2.3"))}
	require.True(t, h.probe.NotifyHost(room, [][]gs.Value{event}), "notification not sent")
	require.Equal(t, []*lobby.Room{room}, r.rooms)
	_, fields := hostchanneltest.Response(t, h.last())
	require.True(t, gs.EqualValues([]gs.Value{gs.S("50"), gs.L(gs.S("guest"), gs.S("203.0.113.9"))}, fields),
		"sent %v", fields)
	require.True(t, event[1].Items[1].Is("192.0.2.3"), "event modified")
}
