package relay

// The adaptive policy (directFirst) with a fake clock and synthetic lobby
// signals: attempt outcomes, failure records, their expiry and bounds, and
// the routing decisions that follow.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

const connectTimeout = 10 * time.Second

type policyHarness struct {
	t     *testing.T
	clock time.Time
	logs  bytes.Buffer
	d     *directFirst
}

func newPolicyHarness(t *testing.T) *policyHarness {
	return newPolicyHarnessWith(t, GameConnectedReport)
}

func newPolicyHarnessWith(t *testing.T, success Success) *policyHarness {
	h := &policyHarness{t: t, clock: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)}
	log := slog.New(slog.NewJSONHandler(&h.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h.d = newDirectFirst(Adaptive{ConnectTimeout: connectTimeout, Success: success}, func() time.Time { return h.clock }, log)
	return h
}

func (h *policyHarness) advance(d time.Duration) { h.clock = h.clock.Add(d) }

func hostRoom(id int, owner, ip string) *lobby.Room {
	return &lobby.Room{ID: id, Owner: storage.Fold(owner), OwnerName: owner, PeerIP: ip, Active: true,
		Members: map[lobby.Member]struct{}{}}
}

func guest(room *lobby.Room, name, ip, reason string) lobby.RoomGuest {
	return lobby.RoomGuest{Room: room, Member: lobby.Member{IP: ip, User: storage.Fold(name)}, Name: name, Reason: reason}
}

// lobbyPeer is a signed-in player outside any room.
func lobbyPeer(name, ip string) lobby.Peer { return lobby.Peer{Key: name, Name: name, Address: ip} }

// lines are the logged records with message msg.
func (h *policyHarness) lines(msg string) []map[string]any {
	h.t.Helper()
	var out []map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(h.logs.Bytes()), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var record map[string]any
		require.NoError(h.t, json.Unmarshal(line, &record))
		if record["msg"] == msg {
			out = append(out, record)
		}
	}
	return out
}

func TestConnectedAttemptKeepsHostDirect(t *testing.T) {
	h := newPolicyHarness(t)
	room := hostRoom(1, "Host", "192.0.2.10")
	h.d.GuestJoined(guest(room, "Guest", "198.51.100.20", ""))
	h.advance(connectTimeout - time.Second)
	h.d.GameConnected(guest(room, "Guest", "198.51.100.20", ""))
	h.advance(time.Hour)
	h.d.Expire()
	h.d.GuestLeft(guest(room, "Guest", "198.51.100.20", "left"))

	require.False(t, h.d.RouteRoom(room))
	require.False(t, h.d.RoutePlayer(lobbyPeer("Host", "192.0.2.10")))
	require.Empty(t, h.d.open)
	require.Empty(t, h.lines("direct attempt failed"))
	connected := h.lines("direct attempt connected")
	require.Len(t, connected, 1)
	assert.Equal(t, "DEBUG", connected[0]["level"])
	assert.Equal(t, "Guest", connected[0]["guest"])
	assert.EqualValues(t, (connectTimeout - time.Second).Milliseconds(), connected[0]["duration_ms"])
}

func TestTimedOutAttemptRelaysTheHost(t *testing.T) {
	h := newPolicyHarness(t)
	room := hostRoom(1, "Host", "192.0.2.10")
	h.d.GuestJoined(guest(room, "Guest", "198.51.100.20", ""))
	h.advance(connectTimeout - time.Millisecond)
	h.d.Expire()
	require.False(t, h.d.RouteRoom(room), "failed before the timeout")
	h.advance(time.Millisecond)
	h.d.Expire()

	require.True(t, h.d.RouteRoom(room), "open room")
	require.True(t, h.d.RouteRoom(hostRoom(2, "HOST", "192.0.2.10")), "next room")
	require.True(t, h.d.RoutePlayer(lobbyPeer("host", "192.0.2.10")), "host in the lobby")
	require.False(t, h.d.RoutePlayer(lobbyPeer("Guest", "198.51.100.20")), "the guest is not charged")
	failed := h.lines("direct attempt failed")
	require.Len(t, failed, 1)
	assert.Equal(t, "INFO", failed[0]["level"])
	assert.EqualValues(t, 1, failed[0]["room"])
	assert.Equal(t, "Host", failed[0]["owner"])
	assert.Equal(t, "192.0.2.10", failed[0]["ip"])
	assert.Equal(t, "Guest", failed[0]["guest"])
	assert.Equal(t, "timeout", failed[0]["reason"])

	// A report after the timeout does not undo the failure.
	h.d.GameConnected(guest(room, "Guest", "198.51.100.20", ""))
	require.Empty(t, h.lines("direct attempt connected"))
}

func TestTimeoutIsDetectedByTheNextDecision(t *testing.T) {
	h := newPolicyHarness(t)
	room := hostRoom(1, "Host", "192.0.2.10")
	h.d.GuestJoined(guest(room, "Guest", "198.51.100.20", ""))
	h.advance(connectTimeout)
	require.True(t, h.d.RoutePlayer(lobby.Peer{Key: "Host", Name: "Host", Address: "192.0.2.10", Room: room}))
}

func TestEarlyLeaveRelaysTheHost(t *testing.T) {
	for _, reason := range []string{"left", "moved", "disconnected"} {
		t.Run(reason, func(t *testing.T) {
			h := newPolicyHarness(t)
			room := hostRoom(1, "Host", "192.0.2.10")
			h.d.GuestJoined(guest(room, "Guest", "198.51.100.20", ""))
			h.advance(time.Second)
			h.d.GuestLeft(guest(room, "Guest", "198.51.100.20", reason))
			require.True(t, h.d.RouteRoom(room))
			failed := h.lines("direct attempt failed")
			require.Len(t, failed, 1)
			assert.Equal(t, reason, failed[0]["reason"])
		})
	}
}

func TestRemovedRoomEndsAttemptsWithoutAVerdict(t *testing.T) {
	h := newPolicyHarness(t)
	room := hostRoom(1, "Host", "192.0.2.10")
	h.d.GuestJoined(guest(room, "Guest", "198.51.100.20", ""))
	h.d.GuestJoined(guest(room, "Other", "198.51.100.30", ""))
	h.d.GuestLeft(guest(room, "Guest", "198.51.100.20", "room-removed"))
	h.d.RoomRemoved(room)
	h.advance(2 * connectTimeout)
	h.d.Expire()
	require.False(t, h.d.RouteRoom(hostRoom(2, "Host", "192.0.2.10")))
	require.Empty(t, h.d.open)
	require.Empty(t, h.lines("direct attempt failed"))
}

func TestRoomRemovedPastTheDeadlineRecordsNoFailure(t *testing.T) {
	h := newPolicyHarness(t)
	removed, open := hostRoom(1, "Host", "192.0.2.10"), hostRoom(2, "Other", "192.0.2.11")
	h.d.GuestJoined(guest(removed, "Guest", "198.51.100.20", ""))
	h.d.GuestJoined(guest(open, "Guest", "198.51.100.30", ""))
	h.advance(connectTimeout)
	h.d.RoomRemoved(removed)
	require.False(t, h.d.RouteRoom(hostRoom(3, "Host", "192.0.2.10")), "the removed room's owner was charged")
	require.True(t, h.d.RouteRoom(open), "an active room's attempt did not expire")
	require.Equal(t, []*lobby.Room{open}, h.d.takeFlipped())
}

func TestFailureExpiresAfterItsTTL(t *testing.T) {
	h := newPolicyHarness(t)
	room := hostRoom(1, "Host", "192.0.2.10")
	h.d.GuestJoined(guest(room, "Guest", "198.51.100.20", ""))
	h.d.GuestLeft(guest(room, "Guest", "198.51.100.20", "left"))
	h.advance(failureTTL - time.Second)
	require.True(t, h.d.RouteRoom(hostRoom(2, "Host", "192.0.2.10")))
	h.advance(time.Second)
	require.False(t, h.d.RouteRoom(hostRoom(3, "Host", "192.0.2.10")))
	require.False(t, h.d.RoutePlayer(lobbyPeer("Host", "192.0.2.10")))
	h.d.Expire()
	require.Empty(t, h.d.accounts)
	require.Empty(t, h.d.addresses)
}

func TestRepeatedFailureRefreshesTheTTL(t *testing.T) {
	h := newPolicyHarness(t)
	fail := func(id int) {
		room := hostRoom(id, "Host", "192.0.2.10")
		h.d.GuestJoined(guest(room, "Guest", "198.51.100.20", ""))
		h.d.GuestLeft(guest(room, "Guest", "198.51.100.20", "left"))
	}
	fail(1)
	h.advance(failureTTL / 2)
	fail(2)
	h.advance(failureTTL/2 + time.Second)
	require.True(t, h.d.RoutePlayer(lobbyPeer("Host", "192.0.2.10")))
}

func TestFailureIndexesAreBounded(t *testing.T) {
	h := newPolicyHarness(t)
	h.d.hostLimit = 3
	for i := range 5 {
		room := hostRoom(i+1, fmt.Sprintf("Host%d", i), fmt.Sprintf("192.0.2.%d", 10+i))
		h.d.GuestJoined(guest(room, "Guest", "198.51.100.20", ""))
		h.d.GuestLeft(guest(room, "Guest", "198.51.100.20", "left"))
		h.advance(time.Minute)
	}
	require.Len(t, h.d.accounts, 3)
	require.Len(t, h.d.addresses, 3)
	// The soonest-expiring (oldest) failures were evicted.
	require.False(t, h.d.RoutePlayer(lobbyPeer("Host0", "192.0.2.10")))
	require.False(t, h.d.RoutePlayer(lobbyPeer("Host1", "192.0.2.11")))
	for i := 2; i < 5; i++ {
		require.True(t, h.d.RoutePlayer(lobbyPeer(fmt.Sprintf("Host%d", i), fmt.Sprintf("192.0.2.%d", 10+i))), "host %d", i)
	}
	// Expired entries are dropped before anything live is evicted.
	h.advance(failureTTL - 2*time.Minute)
	room := hostRoom(9, "Late", "192.0.2.99")
	h.d.GuestJoined(guest(room, "Guest", "198.51.100.20", ""))
	h.d.GuestLeft(guest(room, "Guest", "198.51.100.20", "left"))
	require.True(t, h.d.RoutePlayer(lobbyPeer("Host4", "192.0.2.14")))
	require.True(t, h.d.RoutePlayer(lobbyPeer("Late", "192.0.2.99")))
	require.LessOrEqual(t, len(h.d.accounts), 3)
}

func TestOpenAttemptsAreBounded(t *testing.T) {
	h := newPolicyHarness(t)
	h.d.limit = 2
	room := hostRoom(1, "Host", "192.0.2.10")
	for i := range 3 {
		h.d.GuestJoined(guest(room, fmt.Sprintf("Guest%d", i), "198.51.100.20", ""))
	}
	require.Len(t, h.d.open, 2)
	untracked := h.lines("join attempt not tracked")
	require.Len(t, untracked, 1)
	assert.Equal(t, "WARN", untracked[0]["level"])
	assert.Equal(t, "attempt-capacity", untracked[0]["reason"])
}

func TestFailureCarriesOverByAddressAndAccount(t *testing.T) {
	h := newPolicyHarness(t)
	room := hostRoom(1, "Host", "192.0.2.10")
	h.d.GuestJoined(guest(room, "Guest", "198.51.100.20", ""))
	h.d.GuestLeft(guest(room, "Guest", "198.51.100.20", "disconnected"))

	require.True(t, h.d.RoutePlayer(lobbyPeer("NewAccount", "192.0.2.10")), "new account on the same connection")
	require.True(t, h.d.RouteRoom(hostRoom(2, "NewAccount", "192.0.2.10")))
	require.True(t, h.d.RoutePlayer(lobbyPeer("Host", "203.0.113.50")), "same account elsewhere")
	require.True(t, h.d.RouteRoom(hostRoom(3, "Host", "203.0.113.50")))
	require.False(t, h.d.RoutePlayer(lobbyPeer("Stranger", "203.0.113.50")))
	require.False(t, h.d.RouteRoom(hostRoom(4, "Stranger", "203.0.113.50")))
}

func TestFlipWhileTheRoomIsOpen(t *testing.T) {
	h := newPolicyHarness(t)
	room := hostRoom(1, "Host", "192.0.2.10")
	first := lobby.Peer{Key: "First", Name: "First", Address: "198.51.100.20", Room: room}
	host := lobby.Peer{Key: "Host", Name: "Host", Address: "192.0.2.10", Room: room}
	h.d.GuestJoined(guest(room, "First", "198.51.100.20", ""))
	h.d.GameConnected(guest(room, "First", "198.51.100.20", ""))
	h.d.GuestJoined(guest(room, "Second", "198.51.100.30", ""))
	h.advance(connectTimeout)

	// The failed room is queued for the relay to advertise again; its
	// direct guests stay direct, before and after.
	require.True(t, h.d.RouteRoom(room))
	require.Equal(t, []*lobby.Room{room}, h.d.takeFlipped())
	require.Empty(t, h.d.takeFlipped())
	require.True(t, h.d.RoutePlayer(host))
	require.False(t, h.d.RoutePlayer(first), "guest of a direct room")

	room.PublicAddress = "203.0.113.9" // Relay.Room rewrote it.
	require.False(t, h.d.RoutePlayer(first), "a guest that joined while direct")
	third := lobby.Peer{Key: "Third", Name: "Third", Address: "198.51.100.40", Room: room}
	h.d.GuestJoined(guest(room, "Third", "198.51.100.40", ""))
	require.True(t, h.d.RoutePlayer(third), "a guest of the relayed room")
	h.d.GuestLeft(guest(room, "First", "198.51.100.20", "left"))
	h.d.GuestJoined(guest(room, "First", "198.51.100.20", ""))
	require.True(t, h.d.RoutePlayer(first), "rejoined after the room was relayed")

	// Relayed for the room's lifetime, past the host's failure.
	h.advance(failureTTL)
	require.True(t, h.d.RouteRoom(room))
	require.False(t, h.d.RouteRoom(hostRoom(2, "Host", "192.0.2.10")))
}

func TestRelayedAttemptsRecordNoFailure(t *testing.T) {
	h := newPolicyHarness(t)
	relayed := hostRoom(1, "Host", "192.0.2.10")
	relayed.PublicAddress = "203.0.113.9"
	h.d.GuestJoined(guest(relayed, "Guest", "198.51.100.20", ""))
	h.advance(connectTimeout)
	h.d.Expire()
	require.Empty(t, h.d.accounts)
	require.Len(t, h.lines("relayed attempt failed"), 1)
	require.Empty(t, h.d.takeFlipped(), "a relayed room is not advertised again")
}

// Titles without a game-connected report (XIII, 187): a guest still in the
// room after ConnectTimeout succeeded; one that leaves before it failed.
func TestStayedInRoomSignal(t *testing.T) {
	h := newPolicyHarnessWith(t, StayedInRoom)
	stayed := hostRoom(1, "Host", "192.0.2.10")
	h.d.GuestJoined(guest(stayed, "Guest", "198.51.100.20", ""))
	h.advance(connectTimeout)
	h.d.Expire()
	require.False(t, h.d.RouteRoom(stayed), "a guest that stayed failed the host")
	connected := h.lines("direct attempt connected")
	require.Len(t, connected, 1)
	assert.Equal(t, "stayed", connected[0]["reason"])

	left := hostRoom(2, "Other", "192.0.2.11")
	h.d.GuestJoined(guest(left, "Guest", "198.51.100.20", ""))
	h.advance(connectTimeout - time.Second)
	h.d.GuestLeft(guest(left, "Guest", "198.51.100.20", "left"))
	require.True(t, h.d.RouteRoom(left), "an early leave did not fail the host")
	require.Equal(t, []*lobby.Room{left}, h.d.takeFlipped())
}

func TestAdaptiveNeedsAKnownSuccessSignal(t *testing.T) {
	require.NoError(t, Adaptive{ConnectTimeout: time.Second, Success: StayedInRoom}.validate())
	require.Error(t, Adaptive{ConnectTimeout: time.Second, Success: Success(9)}.validate())
}

func TestConcurrentRoomsAreJudgedSeparately(t *testing.T) {
	h := newPolicyHarness(t)
	a, b := hostRoom(1, "HostA", "192.0.2.10"), hostRoom(2, "HostB", "192.0.2.11")
	h.d.GuestJoined(guest(a, "Guest", "198.51.100.20", ""))
	h.d.GuestJoined(guest(b, "Guest", "198.51.100.20", ""))
	h.d.GuestJoined(guest(b, "Other", "198.51.100.30", ""))
	h.advance(time.Second)
	h.d.GameConnected(guest(b, "Guest", "198.51.100.20", ""))
	h.d.GameConnected(guest(b, "Other", "198.51.100.30", ""))
	h.d.GuestLeft(guest(a, "Guest", "198.51.100.20", "moved"))
	h.advance(connectTimeout)
	h.d.Expire()

	require.True(t, h.d.RouteRoom(a))
	require.False(t, h.d.RouteRoom(b))
	require.Len(t, h.lines("direct attempt failed"), 1)
	require.Len(t, h.lines("direct attempt connected"), 2)
}

func TestOwnerReportIsNoAttempt(t *testing.T) {
	h := newPolicyHarness(t)
	room := hostRoom(1, "Host", "192.0.2.10")
	h.d.GameConnected(guest(room, "Host", "192.0.2.10", ""))
	h.d.GuestJoined(guest(room, "Guest", "198.51.100.20", ""))
	h.advance(time.Second)
	h.d.GuestJoined(guest(room, "Guest", "198.51.100.20", ""))
	require.Equal(t, h.clock.Add(-time.Second), h.d.open[attempt{room, lobby.Member{IP: "198.51.100.20", User: "guest"}}].started,
		"a repeated join restarted the attempt")
}

func TestSignalsArriveThroughLobbyTopics(t *testing.T) {
	h := newPolicyHarness(t)
	rt := service.NewRuntime(&game.Info{Product: "TEST"}, nil, slog.New(slog.DiscardHandler))
	after := 0
	stop := subscribe(rt, h.d, func() { after++ })
	room := hostRoom(1, "Host", "192.0.2.10")
	service.Publish(rt, lobby.GuestJoined, guest(room, "Guest", "198.51.100.20", ""))
	service.Publish(rt, lobby.GameConnected, guest(room, "Guest", "198.51.100.20", ""))
	service.Publish(rt, lobby.GuestJoined, guest(room, "Other", "198.51.100.30", ""))
	service.Publish(rt, lobby.RoomRemoved, room)
	require.Empty(t, h.d.open)
	service.Publish(rt, lobby.GuestJoined, guest(room, "Other", "198.51.100.30", ""))
	service.Publish(rt, lobby.GuestLeft, guest(room, "Other", "198.51.100.30", "left"))
	require.True(t, h.d.RouteRoom(room))
	require.Equal(t, 9, after, "the relay's hook after each signal, and before each join")

	stop()
	other := hostRoom(2, "Quiet", "192.0.2.12")
	service.Publish(rt, lobby.GuestJoined, guest(other, "Guest", "198.51.100.20", ""))
	require.Empty(t, h.d.open, "delivered after unsubscribing")
}

// A join after a failed attempt's deadline but before the sweep sees the flip
// first, so the new guest is routed like the room it is told to dial.
func TestJoinAppliesADueFlipFirst(t *testing.T) {
	h := newPolicyHarness(t)
	rt := service.NewRuntime(&game.Info{Product: "TEST"}, nil, slog.New(slog.DiscardHandler))
	stop := subscribe(rt, h.d, func() {
		for _, room := range h.d.takeFlipped() {
			room.PublicAddress = "203.0.113.9" // Relay.Room rewrote it.
		}
	})
	defer stop()
	room := hostRoom(1, "Host", "192.0.2.10")
	service.Publish(rt, lobby.GuestJoined, guest(room, "Early", "198.51.100.20", ""))
	h.advance(connectTimeout)
	service.Publish(rt, lobby.GuestJoined, guest(room, "Late", "198.51.100.30", ""))
	require.True(t, room.Relayed())
	late := lobby.Peer{Key: "Late", Name: "Late", Address: "198.51.100.30", Room: room}
	early := lobby.Peer{Key: "Early", Name: "Early", Address: "198.51.100.20", Room: room}
	require.True(t, h.d.RoutePlayer(late), "a guest that joined the relayed room")
	require.False(t, h.d.RoutePlayer(early), "a guest that joined while direct")
}
