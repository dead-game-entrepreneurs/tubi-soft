package match_test

// An end-to-end round on a members title (mirroring
// internal/games/r6/lobby_test.go TestFinishedRoundUpdatesTheStoredLadder)
// with a fake match codec and ladder.

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/match"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/lobbytest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/servicetest"
)

const (
	hostIP  = "192.0.2.2"
	guestIP = "192.0.2.3"
)

type codec struct{}

func (codec) MatchStartedEvent(room *lobby.Room, matchID int) ([]gs.Value, error) {
	return []gs.Value{gs.S("62"), gs.L(gs.S(room.IDString()), gs.S(strconv.Itoa(matchID)))}, nil
}

func (codec) MatchResultsEvent(matchID string, entries []gs.Value, mode gs.Value, changes any) ([]gs.Value, error) {
	for _, e := range entries {
		if !e.IsList() {
			return nil, fmt.Errorf("unsupported entry")
		}
	}
	text := "none"
	if changes != nil {
		text = changes.(string)
	}
	return resultsEvent(matchID, entries, mode, text), nil
}

func resultsEvent(matchID string, entries []gs.Value, mode gs.Value, changes string) []gs.Value {
	return []gs.Value{gs.S("71"), gs.L(gs.S(matchID), mode, gs.L(entries...), gs.S(changes))}
}

type ladderCall struct {
	record  bool
	entries []gs.Value
	mode    gs.Value
}

type ladder struct {
	mu    sync.Mutex
	calls []ladderCall
	// fail is returned by later Provisional calls (a storage failure).
	fail error
	// during runs inside the next Provisional call, with Runtime.Mu released.
	during func()
}

func (l *ladder) call(record bool, entries []gs.Value, mode gs.Value) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, ladderCall{record, entries, mode})
	kind := "provisional"
	if record {
		kind = "recorded"
	}
	return kind + ":" + strconv.Itoa(len(entries))
}

func (l *ladder) Provisional(_ context.Context, entries []gs.Value, mode gs.Value) (any, error) {
	changes := l.call(false, entries, mode)
	l.mu.Lock()
	during := l.during
	l.during = nil
	l.mu.Unlock()
	if during != nil {
		during()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.fail != nil {
		return nil, l.fail
	}
	return changes, nil
}

func (l *ladder) failWith(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.fail = err
}

func (l *ladder) Record(_ context.Context, entries []gs.Value, mode gs.Value) (any, error) {
	return l.call(true, entries, mode), nil
}

func (l *ladder) Calls() []ladderCall {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]ladderCall(nil), l.calls...)
}

func harness(t *testing.T, ladder match.Ladder) (*lobbytest.Harness, *match.Service) {
	t.Helper()
	h := lobbytest.New(t, lobbytest.MembersInfo, lobbytest.MembersOptions())
	opts := match.Options{Codec: codec{}}
	if ladder != nil {
		opts.Ladder = ladder
	}
	m := match.New(h.RT, h.Lobby, opts)
	h.Lobby.AttachMatch(m)
	return h, m
}

func send(c *servicetest.Client, subtype string, values ...gs.Value) {
	c.Send(0xd1, lobbytest.Op(subtype, values...)...)
}

func recv(c *servicetest.Client) []gs.Value {
	c.T.Helper()
	_, fields := c.Receive()
	return fields
}

func expect(c *servicetest.Client, want ...gs.Value) {
	c.T.Helper()
	c.Expect(0xd1, want...)
}

func strs(texts ...string) gs.Value {
	out := make([]gs.Value, len(texts))
	for i, t := range texts {
		out[i] = gs.S(t)
	}
	return gs.L(out...)
}

// member signs in to the lobby server, joins the parent and publishes its
// player data.
func member(t *testing.T, h *lobbytest.Harness, ip, name string) *servicetest.Client {
	t.Helper()
	c := h.PlainLobbyLogin(ip, name)
	send(c, "23", gs.S("1"), gs.S(""), gs.S("256"))
	expect(c, gs.S("38"), gs.L(gs.S("23"), strs("1", "")))
	recv(c) // the parent (53)
	return c
}

// room is a host and a guest in the host's room 1000.
func room(t *testing.T, h *lobbytest.Harness) (host, guest *servicetest.Client) {
	t.Helper()
	host = member(t, h, hostIP, "HostFixture")
	send(host, "42", gs.B(make([]byte, 24)))
	expect(host, lobby.Success("42")...)
	send(host, "12", lobbytest.MembersCreate("8")...)
	expect(host, lobby.Success("12", strs("1000", "", "1"))...)
	send(host, "24", strs("1000", "", "0", "0", "1.0").Items...)
	recv(host)
	recv(host)
	guest = member(t, h, guestIP, "GuestFixture")
	recv(guest) // the owner as a room member
	send(guest, "42", gs.B(make([]byte, 24)))
	expect(guest, lobby.Success("42")...)
	recv(host) // the guest's player data
	send(guest, "24", strs("1000", "", "0", "0", "1.0").Items...)
	recv(guest)
	recv(guest)
	recv(guest)
	recv(host)
	return host, guest
}

func entry(name, score string) gs.Value { return gs.L(gs.S(name), gs.S(score)) }

func TestRoundResultsAreRatedProvisionallyAndRecordedWhenTheOwnerFinishes(t *testing.T) {
	ladder := &ladder{}
	h, m := harness(t, ladder)
	host, guest := room(t, h)
	send(host, "17", gs.S("1000"), gs.S("3"))
	expect(host, lobby.Success("17", strs("1000"))...)
	started := []gs.Value{gs.S("62"), strs("1000", "1")}
	expect(host, started...)
	expect(guest, started...)

	// Only the owner reports; a guest's report is ignored without a reply.
	send(guest, "30", gs.S("1"), gs.S("0"), entry("GuestFixture", "9"))
	// A report for another match is acknowledged and dropped.
	send(host, "30", gs.S("99"), gs.S("0"), entry("HostFixture", "9"))
	expect(host, lobby.Success("30", strs("99"))...)

	// Entries for players who were never in the room are dropped.
	reported := []gs.Value{entry("HostFixture", "3"), entry("GuestFixture", "1")}
	send(host, "30", gs.S("1"), gs.S("0"), reported[0], reported[1], entry("Stranger", "7"))
	expect(host, lobby.Success("30", strs("1"))...)
	provisional := resultsEvent("1", reported, gs.S("3"), "provisional:2")
	expect(host, provisional...)
	expect(guest, provisional...)
	h.Locked(func() {
		r, ok := m.PendingResult("1")
		require.True(t, ok, "no pending result")
		require.Equal(t, 1000, r.RoomID)
		require.Len(t, r.Entries, 2)
	})

	// The owner's completed end-of-round report records the latest results.
	send(host, "45", gs.S("1000"))
	expect(host, gs.S("38"), gs.L(gs.S("45"), strs("1000")))
	recorded := resultsEvent("1", reported, gs.S("3"), "recorded:2")
	expect(host, recorded...)
	expect(guest, recorded...)
	calls := ladder.Calls()
	require.Len(t, calls, 2, "ladder calls %+v", calls)
	require.False(t, calls[0].record, "first ladder call recorded")
	require.True(t, calls[1].record, "second ladder call not recorded")
	require.True(t, gs.EqualValues(calls[1].entries, reported), "recorded entries %+v", calls[1].entries)
	require.True(t, calls[1].mode.Is("3"), "recorded mode %+v", calls[1].mode)
	h.Locked(func() {
		_, ok := m.RoomMatch(1000)
		require.False(t, ok, "recorded match still current")
	})
	// The recorded match takes no more results, and a second finish records
	// nothing.
	send(host, "30", gs.S("1"), gs.S("0"), reported[0])
	expect(host, lobby.Success("30", strs("1"))...)
	send(host, "45", gs.S("1000"))
	expect(host, gs.S("38"), gs.L(gs.S("45"), strs("1000")))
	host.ExpectSilence(50 * time.Millisecond)
	guest.ExpectSilence(50 * time.Millisecond)
	require.Len(t, ladder.Calls(), 2)
}

func TestANewRoundDropsTheUnfinishedResults(t *testing.T) {
	ladder := &ladder{}
	h, m := harness(t, ladder)
	host, guest := room(t, h)
	send(host, "17", gs.S("1000"), gs.S("3"))
	recv(host)
	recv(host)
	recv(guest)
	send(host, "30", gs.S("1"), gs.S("0"), entry("HostFixture", "3"))
	recv(host)
	recv(host)
	recv(guest)
	send(host, "17", gs.S("1000"), gs.S("4"))
	expect(host, lobby.Success("17", strs("1000"))...)
	expect(host, gs.S("62"), strs("1000", "2"))
	expect(guest, gs.S("62"), strs("1000", "2"))
	h.Locked(func() {
		_, ok := m.PendingResult("1")
		require.False(t, ok, "previous round's results kept")
		id, ok := m.RoomMatch(1000)
		require.True(t, ok, "no current match")
		require.Equal(t, "2", id)
		require.True(t, m.Mode("2").Is("4"), "new round's mode")
		require.False(t, m.Mode("1").Is("3"), "previous round's mode kept")
	})
	// The finish has nothing to record.
	send(host, "45", gs.S("1000"))
	expect(host, gs.S("38"), gs.L(gs.S("45"), strs("1000")))
	host.ExpectSilence(50 * time.Millisecond)
}

func TestWithoutALadderResultsAreRelayedButNeverRecorded(t *testing.T) {
	h, m := harness(t, nil)
	host, guest := room(t, h)
	send(host, "17", gs.S("1000"), gs.S("3"))
	recv(host)
	recv(host)
	recv(guest)
	reported := entry("GuestFixture", "1")
	send(host, "30", gs.S("1"), gs.S("0"), reported)
	expect(host, lobby.Success("30", strs("1"))...)
	expect(host, resultsEvent("1", []gs.Value{reported}, gs.S("3"), "none")...)
	expect(guest, resultsEvent("1", []gs.Value{reported}, gs.S("3"), "none")...)
	// Results the codec refuses are acknowledged; the room stays open.
	send(host, "30", gs.S("1"), gs.S("0"), gs.S("not an entry"))
	expect(host, lobby.Success("30", strs("1"))...)
	send(host, "45", gs.S("1000"))
	expect(host, gs.S("38"), gs.L(gs.S("45"), strs("1000")))
	host.ExpectSilence(50 * time.Millisecond)
	h.Locked(func() {
		_, ok := m.PendingResult("1")
		require.False(t, ok, "results kept without a ladder")
		_, ok = m.RoomMatch(1000)
		require.True(t, ok, "match forgotten without a ladder")
	})
	// Removing the room forgets its match.
	send(host, "8", gs.S("1000"))
	expect(host, lobby.Success("8", strs("1000"))...)
	h.Locked(func() {
		require.Nil(t, h.Lobby.ActiveRoom(1000), "room survived its owner leaving")
		_, ok := m.RoomMatch(1000)
		require.False(t, ok, "removed room's match kept")
	})
}

func TestAnInvalidReportKeepsTheEarlierResultWithoutAskingTheLadder(t *testing.T) {
	ladder := &ladder{}
	h, m := harness(t, ladder)
	host, guest := room(t, h)
	send(host, "17", gs.S("1000"), gs.S("3"))
	recv(host)
	recv(host)
	recv(guest)
	accepted := entry("HostFixture", "3")
	send(host, "30", gs.S("1"), gs.S("0"), accepted)
	recv(host)
	recv(host)
	recv(guest)
	// The codec refuses the report before the ladder sees it; the room stays open.
	send(host, "30", gs.S("1"), gs.S("0"), gs.S("not an entry"))
	expect(host, lobby.Success("30", strs("1"))...)
	host.ExpectSilence(50 * time.Millisecond)
	require.Len(t, ladder.Calls(), 1)
	h.Locked(func() {
		r, ok := m.PendingResult("1")
		require.True(t, ok, "earlier result dropped")
		require.True(t, gs.EqualValues(r.Entries, []gs.Value{accepted}), "kept entries %+v", r.Entries)
	})
}

func TestAReportWhoseMatchEndsDuringTheLadderCheckIsNotKept(t *testing.T) {
	ladder := &ladder{}
	h, m := harness(t, ladder)
	host, guest := room(t, h)
	send(host, "17", gs.S("1000"), gs.S("3"))
	recv(host)
	recv(host)
	recv(guest)
	// Another connection of the owner finishes the match while the ladder runs.
	ladder.during = func() { h.Locked(func() { m.Forget(1000) }) }
	send(host, "30", gs.S("1"), gs.S("0"), entry("HostFixture", "3"))
	expect(host, lobby.Success("30", strs("1"))...)
	host.ExpectSilence(50 * time.Millisecond)
	guest.ExpectSilence(50 * time.Millisecond)
	h.Locked(func() {
		_, ok := m.PendingResult("1")
		require.False(t, ok, "result kept for a finished match")
	})
}

func TestALadderFailureClosesTheOwnerWithoutRecordingTheEarlierResult(t *testing.T) {
	ladder := &ladder{}
	h, m := harness(t, ladder)
	host, guest := room(t, h)
	send(host, "17", gs.S("1000"), gs.S("3"))
	recv(host)
	recv(host)
	recv(guest)
	send(host, "30", gs.S("1"), gs.S("0"), entry("HostFixture", "3"))
	recv(host)
	recv(host)
	recv(guest)
	// A storage failure while checking a newer report ends the owner's
	// connection, as in Python, so the superseded report is never recorded.
	ladder.failWith(errors.New("storage unavailable"))
	send(host, "30", gs.S("1"), gs.S("0"), entry("HostFixture", "5"))
	host.ExpectClosed()
	h.Locked(func() {
		_, ok := m.PendingResult("1")
		require.False(t, ok, "superseded result kept")
		_, ok = m.RoomMatch(1000)
		require.False(t, ok, "match kept after its owner closed")
	})
	for _, call := range ladder.Calls() {
		require.False(t, call.record, "ladder recorded %+v", call)
	}
}
