// Package match is the match lifecycle on the lobby server: operation 30
// (results), the match start after an owner's operation 17 and the recorded
// finish after the owner's completed operation 45. It owns the match
// bookkeeping (IDs, modes, unrecorded results and eligible players); titles
// supply the match events and an optional stored ladder.
package match

import (
	"context"
	"strconv"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

const (
	// MaxMatchModes bounds the remembered operation-17 states.
	MaxMatchModes = 1024
	// MaxMatchResults bounds the unrecorded results.
	MaxMatchResults = 256
)

// Codec is the title's match events. A mode of the zero gs.Value means no
// recorded mode.
type Codec interface {
	// MatchStartedEvent is pushed to the room's members when a round starts.
	MatchStartedEvent(room *lobby.Room, matchID int) ([]gs.Value, error)
	// MatchResultsEvent is pushed to the room's members for accepted or
	// recorded results; changes is nil or what the Ladder returned.
	MatchResultsEvent(matchID string, entries []gs.Value, mode gs.Value, changes any) ([]gs.Value, error)
}

// Ladder is a title's stored match ladder.
// Changes are title-defined values handed back to MatchResultsEvent.
type Ladder interface {
	// Provisional returns a mid-round report's rating changes so far without storing anything.
	// Results validates the report with MatchResultsEvent first; an error closes the owner.
	Provisional(ctx context.Context, entries []gs.Value, mode gs.Value) (any, error)
	// Record stores a finished match's latest report.
	Record(ctx context.Context, entries []gs.Value, mode gs.Value) (any, error)
}

// Options configure the match service. Ladder is optional: without one,
// results are relayed but never kept or recorded.
type Options struct {
	Codec  Codec
	Ladder Ladder
}

// Lobby is what the match service needs from the lobby (*lobby.Service).
type Lobby interface {
	HostRoom(s *service.Session) *lobby.Room
	InRoom(roomID int) []*lobby.LobbyMember
}

// Result is an unfinished match's latest accepted report.
type Result struct {
	RoomID  int
	Entries []gs.Value
}

// Service tracks matches of one runtime. Guarded by Runtime.Mu.
type Service struct {
	rt    *service.Runtime
	lobby Lobby
	opts  Options

	nextMatch int
	modes     *ordered[gs.Value]
	results   *ordered[Result]
	// rooms maps a room to its current match; players are the accounts
	// (case-folded) in the room since its match started.
	rooms   map[int]string
	players map[string]map[string]bool
}

// New creates the match service; it forgets a room's match when the lobby
// removes the room. Attach it with (*lobby.Service).AttachMatch.
func New(rt *service.Runtime, l Lobby, opts Options) *Service {
	m := &Service{
		rt: rt, lobby: l, opts: opts, nextMatch: 1,
		modes: newOrdered[gs.Value](), results: newOrdered[Result](),
		rooms: map[int]string{}, players: map[string]map[string]bool{},
	}
	service.Subscribe(rt, lobby.RoomRemoved, func(room *lobby.Room) { m.Forget(room.ID) })
	return m
}

var _ lobby.Match = (*Service)(nil)

// Forget drops a room's current match and its unrecorded state.
func (m *Service) Forget(roomID int) (string, bool) {
	matchID, ok := m.rooms[roomID]
	if !ok {
		return "", false
	}
	delete(m.rooms, roomID)
	m.results.Delete(matchID)
	m.modes.Delete(matchID)
	delete(m.players, matchID)
	return matchID, true
}

// RoomMatch is a room's current match ID.
func (m *Service) RoomMatch(roomID int) (string, bool) {
	id, ok := m.rooms[roomID]
	return id, ok
}

// Mode is a match's recorded operation-17 state, or the zero Value.
func (m *Service) Mode(matchID string) gs.Value {
	v, _ := m.modes.Get(matchID)
	return v
}

// PendingResult is a match's unrecorded result.
func (m *Service) PendingResult(matchID string) (Result, bool) { return m.results.Get(matchID) }

// nextID allocates a match, remembering its mode when present.
func (m *Service) nextID(mode gs.Value, hasMode bool) int {
	id := m.nextMatch
	m.nextMatch++
	if hasMode {
		m.modes.Set(strconv.Itoa(id), mode)
		for m.modes.Len() > MaxMatchModes {
			m.modes.DeleteOldest()
		}
	}
	return id
}

func (m *Service) setResult(matchID string, result Result) {
	m.results.Set(matchID, result)
	for m.results.Len() > MaxMatchResults {
		m.results.DeleteOldest()
	}
}

// Results handles operation 30 from the room's owner: entries for players
// who were not in the room since the match started are dropped, the ladder
// (if any) checks the report, and the results event goes to the room.
func (m *Service) Results(ctx context.Context, s *service.Session, h gs.Header, values []gs.Value) (service.Outcome, error) {
	matchID := values[0].Text
	ack := lobby.Success("30", gs.L(gs.S(matchID)))
	host := m.lobby.HostRoom(s)
	if host == nil {
		// Only the room's owner reports results.
		s.Log.Info("results rejected", "match", matchID, "reason", "not-room-owner")
		return service.Keep, nil
	}
	active, hasActive := m.rooms[host.ID]
	if !hasActive || matchID != active {
		if err := s.Reply(h, 0xd1, ack...); err != nil {
			return service.Close, err
		}
		s.Log.Info("results rejected", "match", matchID, "room", host.ID, "reason", "not-active-match")
		return service.Keep, nil
	}
	current := host
	mode := m.Mode(matchID)
	ladder := m.opts.Ladder
	members := m.lobby.InRoom(current.ID)
	// Only players in this room since the match started can be rated.
	players := m.players[matchID]
	if players == nil {
		players = map[string]bool{}
		m.players[matchID] = players
	}
	for _, member := range members {
		players[storage.Fold(member.Name)] = true
	}
	reported := values[min(2, len(values)):]
	var entries []gs.Value
	for _, entry := range reported {
		if entry.IsList() && len(entry.Items) > 0 && entry.Items[0].IsString() && !players[storage.Fold(entry.Items[0].Text)] {
			continue
		}
		entries = append(entries, entry)
	}
	dropped := len(reported) - len(entries)
	// The codec validates the report first, so a ladder error is a storage failure.
	event, err := m.opts.Codec.MatchResultsEvent(matchID, entries, mode, nil)
	if err == nil && ladder != nil {
		var changes any
		if err := s.Unlocked(ctx, func(ctx context.Context) error {
			var err error
			changes, err = ladder.Provisional(ctx, entries, mode)
			return err
		}); err != nil {
			// Python closed the connection; the superseded report is not recorded.
			m.results.Delete(matchID)
			return service.Close, err
		}
		// The lock was released: a finish or a new round may have replaced the match.
		if again, ok := m.rooms[current.ID]; !ok || again != matchID || m.lobby.HostRoom(s) != current {
			if err := s.Reply(h, 0xd1, ack...); err != nil {
				return service.Close, err
			}
			s.Log.Info("results rejected", "match", matchID, "room", current.ID, "reason", "not-active-match")
			return service.Keep, nil
		}
		members = m.lobby.InRoom(current.ID)
		event, err = m.opts.Codec.MatchResultsEvent(matchID, entries, mode, changes)
	}
	if err != nil {
		// Unsupported or out-of-range results are acknowledged but not kept;
		// the room stays open.
		if err := s.Reply(h, 0xd1, ack...); err != nil {
			return service.Close, err
		}
		s.Log.Info("results rejected", "match", matchID, "room", current.ID, "players", entryNames(entries),
			"reason", err.Error())
		s.Log.Debug("results payload", "match", matchID, "shape", lobby.Shapes(values[1:], 64))
		return service.Keep, nil
	}
	if ladder != nil {
		m.setResult(matchID, Result{RoomID: current.ID, Entries: entries})
	}
	if err := s.Reply(h, 0xd1, ack...); err != nil {
		return service.Close, err
	}
	if event != nil {
		for _, member := range members {
			member.Send(event)
		}
	}
	s.Log.Info("results accepted", "match", matchID, "room", current.ID, "players", entryNames(entries),
		"dropped", dropped)
	s.Log.Debug("results payload", "match", matchID, "recipients", len(members), "shape", lobby.Shapes(values[1:], 64))
	return service.Keep, nil
}

// RoundStarted starts a new match after the owner's accepted operation 17:
// the unfinished match's results are dropped, the room's members become the
// eligible players and each gets the match-started event.
func (m *Service) RoundStarted(_ context.Context, s *service.Session, room *lobby.Room, values []gs.Value) error {
	m.Forget(room.ID)
	var mode gs.Value
	hasMode := len(values) > 1
	if hasMode {
		mode = values[1]
	}
	matchID := m.nextID(mode, hasMode)
	key := strconv.Itoa(matchID)
	m.rooms[room.ID] = key
	players := map[string]bool{}
	for _, member := range m.lobby.InRoom(room.ID) {
		players[storage.Fold(member.Name)] = true
	}
	m.players[key] = players
	event, err := m.opts.Codec.MatchStartedEvent(room, matchID)
	if err != nil {
		return err
	}
	members := m.lobby.InRoom(room.ID)
	for _, member := range members {
		member.Send(event)
	}
	s.Log.Info("round started", "room", room.ID, "owner", room.OwnerLabel(), "match", matchID,
		"players", memberNames(members))
	s.Log.Debug("round state", "match", matchID, "mode", lobby.ValueShape(mode, 0, 16), "recipients", len(members))
	return nil
}

// NoticeCompleted records the match when the room's owner completes its
// end-of-round report (operation 45) and a ladder is configured.
func (m *Service) NoticeCompleted(ctx context.Context, s *service.Session, room *lobby.Room, subtype int) error {
	if subtype != 45 || m.opts.Ladder == nil || m.lobby.HostRoom(s) != room {
		return nil
	}
	return m.record(ctx, s, room)
}

func (m *Service) record(ctx context.Context, s *service.Session, room *lobby.Room) error {
	matchID, ok := m.rooms[room.ID]
	var pending Result
	var hasPending bool
	var mode gs.Value
	if ok {
		pending, hasPending = m.results.Get(matchID)
		mode = m.Mode(matchID)
	}
	m.Forget(room.ID)
	if !hasPending || pending.RoomID != room.ID {
		return nil
	}
	var changes any
	if err := s.Unlocked(ctx, func(ctx context.Context) error {
		var err error
		changes, err = m.opts.Ladder.Record(ctx, pending.Entries, mode)
		return err
	}); err != nil {
		return err
	}
	event, err := m.opts.Codec.MatchResultsEvent(matchID, pending.Entries, mode, changes)
	if err != nil {
		return err
	}
	members := m.lobby.InRoom(room.ID)
	for _, member := range members {
		member.Send(event)
	}
	s.Log.Info("match recorded", "room", room.ID, "owner", room.OwnerLabel(), "match", matchID,
		"players", entryNames(pending.Entries))
	s.Log.Debug("recorded match state", "match", matchID, "mode", lobby.ValueShape(mode, 0, 16), "recipients", len(members))
	return nil
}

// entryNames lists the player names in result entries (each entry's first
// string), for logs.
func entryNames(entries []gs.Value) []string {
	names := []string{}
	for _, entry := range entries {
		if entry.IsList() && len(entry.Items) > 0 && entry.Items[0].IsString() {
			names = append(names, entry.Items[0].Text)
		}
	}
	return names
}

// memberNames lists lobby members' account names, for logs.
func memberNames(members []*lobby.LobbyMember) []string {
	names := make([]string, len(members))
	for i, member := range members {
		names[i] = member.Name
	}
	return names
}

// ordered is a small insertion-ordered map.
type ordered[V any] struct {
	keys   []string
	values map[string]V
}

func newOrdered[V any]() *ordered[V] { return &ordered[V]{values: map[string]V{}} }

func (o *ordered[V]) Len() int { return len(o.values) }

func (o *ordered[V]) Get(k string) (V, bool) {
	v, ok := o.values[k]
	return v, ok
}

func (o *ordered[V]) Set(k string, v V) {
	if _, ok := o.values[k]; !ok {
		o.keys = append(o.keys, k)
	}
	o.values[k] = v
}

func (o *ordered[V]) Delete(k string) {
	if _, ok := o.values[k]; !ok {
		return
	}
	delete(o.values, k)
	for i, key := range o.keys {
		if key == k {
			o.keys = append(o.keys[:i:i], o.keys[i+1:]...)
			return
		}
	}
}

func (o *ordered[V]) DeleteOldest() {
	if len(o.keys) > 0 {
		o.Delete(o.keys[0])
	}
}
