// Package rooms holds a game runtime's transient lobby state: rooms, parent
// lobby members, friends channels, match bookkeeping and sign-in handoffs.
// Title adapters own registration and join schemas.
//
// Everything here is guarded by State.Mu. The Python service ran on one
// asyncio thread; the Go runtime holds Mu while handling a message and
// releases it only around storage calls, where Python awaited.
package rooms

import (
	"errors"
	"sync"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
)

const (
	PendingRoomDuration = 120 * time.Second
	HandoffDuration     = 120 * time.Second
	firstRoomID         = 1000
	maxMatchModes       = 1024
	MaxMatchResults     = 256
)

// Key identifies a sign-in handoff by source IP and case-folded account.
type Key struct{ IP, User string }

// State is one game runtime's shared lobby state.
type State struct {
	Mu       sync.Mutex
	Registry *Registry
	// Pending sign-in handoffs (router/launcher to wait module or host).
	Pending map[Key]time.Time
	// Recently authenticated players, refreshed by wait-module heartbeats.
	Authenticated map[Key]time.Time
}

func NewState(now func() time.Time) *State {
	return &State{Registry: NewRegistry(now), Pending: map[Key]time.Time{}, Authenticated: map[Key]time.Time{}}
}

// FriendChannel is a signed-in friends connection: Push sends a wait-module
// message (server 1 to client 4) on it.
type FriendChannel struct {
	Conn any
	Push func(messageType int, fields []gs.Value)
}

// Worker is a healthy dedicated gameplay worker's advertisement.
type Worker struct {
	Spec    game.RoomSpec
	Address string
	RunID   string
	Profile game.Profile
	Players int
}

// MatchResult is an unfinished match's latest accepted report.
type MatchResult struct {
	RoomID  int
	Entries []gs.Value
}

type listener struct{ fn func(*game.Room) }

type lobbyEntry struct {
	conn   any
	member *game.LobbyMember
}

// Registry is the room and lobby directory of one game runtime.
type Registry struct {
	now   func() time.Time
	rooms map[int]*game.Room
	order []int // insertion order, as Python dicts iterate
	lobby []lobbyEntry

	FriendChannels map[string]FriendChannel
	// Stored friends of each signed-in watcher: friend key -> entry.
	FriendLists map[string]map[string]Friend
	// Address each signed-in friends channel connected from.
	ChatHosts map[string]string
	// Called with a case-folded name when its friends session ends.
	ChatRevokers []func(string)

	nextMatch    int
	matchModes   *ordered[gs.Value]
	MatchResults *ordered[MatchResult]
	RoomMatches  map[int]string
	MatchPlayers map[string]map[string]bool

	nextID    int
	listeners []*listener

	WorkerProvider func() *Worker
	workerID       int
	hasWorker      bool
	syncingWorker  bool
}

// Friend is a watcher's stored friend: display name and group.
type Friend struct{ Name, Group string }

func NewRegistry(now func() time.Time) *Registry {
	if now == nil {
		now = time.Now
	}
	return &Registry{
		now: now, rooms: map[int]*game.Room{},
		FriendChannels: map[string]FriendChannel{}, FriendLists: map[string]map[string]Friend{},
		ChatHosts: map[string]string{}, nextMatch: 1,
		matchModes: newOrdered[gs.Value](), MatchResults: newOrdered[MatchResult](),
		RoomMatches: map[int]string{}, MatchPlayers: map[string]map[string]bool{}, nextID: firstRoomID,
	}
}

func (r *Registry) Now() time.Time { return r.now() }

// EndChat forgets a signed-out player's chat address and revokes their chat.
func (r *Registry) EndChat(key string) {
	delete(r.ChatHosts, key)
	for _, revoke := range append([]func(string){}, r.ChatRevokers...) {
		revoke(key)
	}
}

func (r *Registry) insert(room *game.Room) {
	r.rooms[room.ID] = room
	r.order = append(r.order, room.ID)
}

func (r *Registry) delete(id int) {
	delete(r.rooms, id)
	for i, v := range r.order {
		if v == id {
			r.order = append(r.order[:i:i], r.order[i+1:]...)
			break
		}
	}
}

func (r *Registry) each() []*game.Room {
	out := make([]*game.Room, 0, len(r.order))
	for _, id := range r.order {
		out = append(out, r.rooms[id])
	}
	return out
}

// SyncWorker reflects a healthy dedicated worker without a synthetic owner.
func (r *Registry) SyncWorker() {
	if r.WorkerProvider == nil || r.syncingWorker {
		return
	}
	r.syncingWorker = true
	defer func() { r.syncingWorker = false }()
	worker := r.WorkerProvider()
	var current *game.Room
	if r.hasWorker {
		current = r.rooms[r.workerID]
	}
	if current != nil && (worker == nil || worker.RunID != current.WorkerRunID) {
		r.hasWorker = false
		r.Remove(current.ID, current.Owner, current.PeerIP)
		current = nil
	}
	if worker == nil {
		return
	}
	if current == nil {
		current = game.NewRoom(r.nextID, "tubisoft-worker", worker.Address, worker.Spec, worker.Profile)
		current.Dedicated, current.WorkerRunID, current.Active = true, worker.RunID, true
		r.nextID++
		r.workerID, r.hasWorker = current.ID, true
		r.insert(current)
	}
	current.Name = worker.Spec.Name
	current.Info = worker.Spec.Info
	current.AdditionalInfo = worker.Spec.AdditionalInfo
	current.PeerIP = worker.Address
	current.LocalIP = worker.Spec.LocalIP
	current.GamePort = worker.Spec.GamePort
	current.MaxPlayers = worker.Spec.MaxPlayers
	current.WorkerPlayers = worker.Players
}

// AddRemoveListener registers fn for room removals and returns its
// unregistration.
func (r *Registry) AddRemoveListener(fn func(*game.Room)) func() {
	l := &listener{fn}
	r.listeners = append(r.listeners, l)
	return func() {
		for i, v := range r.listeners {
			if v == l {
				r.listeners = append(r.listeners[:i:i], r.listeners[i+1:]...)
				return
			}
		}
	}
}

var ErrActiveRoom = errors.New("owner already has a registered room for this game")

// Register validates a title registration and stores a pending room.
func (r *Registry) Register(owner, peerIP string, fields []gs.Value, profile game.Profile) (*game.Room, error) {
	now := r.now()
	r.ExpirePending(now)
	info := profile.Info()
	if !info.SupportsRooms {
		return nil, game.Unsupported(info.Slug, "room operations")
	}
	spec, err := profile.Registration(fields, peerIP)
	if err != nil {
		return nil, err
	}
	if spec.Product != info.Product {
		return nil, errors.New("registration product does not match listener")
	}
	pendingUntil := now.Add(PendingRoomDuration)
	for _, existing := range r.each() {
		if existing.Owner != owner || existing.PeerIP != peerIP || existing.Product != info.Product {
			continue
		}
		if existing.Active {
			return nil, ErrActiveRoom
		}
		// A repeated launcher request can race the host's UDP login. Keep its
		// room ID unless the host changed the registration settings.
		if existing.RoomSpec.Equal(spec) {
			existing.PendingUntil = pendingUntil
			return existing, nil
		}
		r.delete(existing.ID)
		break
	}
	id := r.nextID
	if info.NegativeRoomIDs {
		id = -id
	}
	room := game.NewRoom(id, owner, peerIP, spec, profile)
	room.PendingUntil = pendingUntil
	r.nextID++
	r.insert(room)
	return room, nil
}

func (r *Registry) Activate(id int, owner, peerIP, product string) *game.Room {
	r.ExpirePending(r.now())
	room := r.rooms[id]
	if room == nil || room.Dedicated || room.Owner != owner || room.PeerIP != peerIP || room.Product != product {
		return nil
	}
	room.Active = true
	return room
}

// ExpirePending discards registrations that never completed the host handoff.
func (r *Registry) ExpirePending(now time.Time) {
	for _, room := range r.each() {
		if !room.Active && !room.PendingUntil.After(now) {
			r.delete(room.ID)
		}
	}
}

// BindHost binds only the authenticated owner's actual room connection.
func (r *Registry) BindHost(room *game.Room, owner, peerIP string, conn any) bool {
	if room.Dedicated || r.ActiveRoom(room.ID, "") != room || owner != room.Owner || peerIP != room.PeerIP {
		return false
	}
	room.HostConnections[conn] = struct{}{}
	return true
}

// UnbindHost removes a host connection; the room goes with its last one.
func (r *Registry) UnbindHost(room *game.Room, conn any) bool {
	if _, ok := room.HostConnections[conn]; !ok {
		return false
	}
	delete(room.HostConnections, conn)
	if len(room.HostConnections) == 0 && r.ActiveRoom(room.ID, "") == room {
		r.Remove(room.ID, room.Owner, room.PeerIP)
		return true
	}
	return false
}

func (r *Registry) Remove(id int, owner, peerIP string) {
	room := r.rooms[id]
	if room == nil || room.Owner != owner || room.PeerIP != peerIP {
		return
	}
	r.delete(id)
	room.Active = false
	room.HostConnections = map[any]struct{}{}
	r.ForgetMatch(id)
	for _, l := range append([]*listener{}, r.listeners...) {
		l.fn(room)
	}
}

// ActiveRoom returns an active room, optionally only of one product ("" any).
func (r *Registry) ActiveRoom(id int, product string) *game.Room {
	r.SyncWorker()
	room := r.rooms[id]
	if room != nil && room.Active && (product == "" || room.Product == product) {
		return room
	}
	return nil
}

// ForgetMatch drops a room's current match and its unrecorded state.
func (r *Registry) ForgetMatch(roomID int) (string, bool) {
	matchID, ok := r.RoomMatches[roomID]
	if !ok {
		return "", false
	}
	delete(r.RoomMatches, roomID)
	r.MatchResults.Delete(matchID)
	r.matchModes.Delete(matchID)
	delete(r.MatchPlayers, matchID)
	return matchID, true
}

// NextMatchID allocates a match, remembering its mode when present.
func (r *Registry) NextMatchID(mode gs.Value, hasMode bool) int {
	id := r.nextMatch
	r.nextMatch++
	if hasMode {
		r.matchModes.Set(itoa(id), mode)
		for r.matchModes.Len() > maxMatchModes {
			r.matchModes.DeleteOldest()
		}
	}
	return id
}

// MatchMode is a match's recorded operation-17 state, or the zero Value.
func (r *Registry) MatchMode(matchID string) gs.Value {
	v, _ := r.matchModes.Get(matchID)
	return v
}

// SetMatchResult stores a match's latest results, bounding the table.
func (r *Registry) SetMatchResult(matchID string, result MatchResult) {
	r.MatchResults.Set(matchID, result)
	for r.MatchResults.Len() > MaxMatchResults {
		r.MatchResults.DeleteOldest()
	}
}

func (r *Registry) LobbyJoin(conn any, member *game.LobbyMember) *game.LobbyMember {
	for _, e := range r.lobby {
		if e.conn == conn {
			return e.member
		}
	}
	r.lobby = append(r.lobby, lobbyEntry{conn, member})
	return member
}

func (r *Registry) LobbyMember(conn any) *game.LobbyMember {
	for _, e := range r.lobby {
		if e.conn == conn {
			return e.member
		}
	}
	return nil
}

func (r *Registry) LobbyLeave(conn any) *game.LobbyMember {
	for i, e := range r.lobby {
		if e.conn == conn {
			r.lobby = append(r.lobby[:i:i], r.lobby[i+1:]...)
			return e.member
		}
	}
	return nil
}

// LobbyMembers lists a product's members in join order, excluding one
// connection (nil excludes none).
func (r *Registry) LobbyMembers(product string, exclude any) []*game.LobbyMember {
	var out []*game.LobbyMember
	for _, e := range r.lobby {
		if (exclude == nil || e.conn != exclude) && e.member.Product == product {
			out = append(out, e.member)
		}
	}
	return out
}

// Children lists active rooms' group records, optionally of one parent ("" all).
func (r *Registry) Children(product, parent string) ([]gs.Value, error) {
	r.SyncWorker()
	out := []gs.Value{}
	for _, room := range r.each() {
		if room.Active && room.Product == product && (parent == "" || room.ParentID == parent) {
			fields, err := room.GroupFields()
			if err != nil {
				return nil, err
			}
			out = append(out, gs.L(fields...))
		}
	}
	return out, nil
}

// ActiveCount counts active rooms of a product (for logs).
func (r *Registry) ActiveCount(product string) int {
	r.SyncWorker()
	n := 0
	for _, room := range r.rooms {
		if room.Active && room.Product == product {
			n++
		}
	}
	return n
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

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	neg := i < 0
	if neg {
		i = -i
	}
	var b [20]byte
	n := len(b)
	for i > 0 {
		n--
		b[n] = byte('0' + i%10)
		i /= 10
	}
	if neg {
		n--
		b[n] = '-'
	}
	return string(b[n:])
}
