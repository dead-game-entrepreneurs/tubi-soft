package lobby

import (
	"errors"
	"strconv"
	"time"

	"github.com/dead-game-entrepreneurs/tubi-soft/internal/game"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/service"
)

const (
	firstRoomID = 1000
	// dedicatedOwner is a dedicated room's owner: no account can sign in as it.
	dedicatedOwner = "tubisoft-worker"
)

// ErrActiveRoom rejects a second registration while the owner's room is up.
var ErrActiveRoom = errors.New("owner already has a registered room for this game")

// Equal reports whether two registrations have identical settings.
func (s RoomSpec) Equal(o RoomSpec) bool {
	return s.Name == o.Name && s.Product == o.Product && s.GroupType == o.GroupType &&
		s.ParentID == o.ParentID && s.Flags == o.Flags && s.MaxPlayers == o.MaxPlayers &&
		s.MaxSpectators == o.MaxSpectators && string(s.Info) == string(o.Info) &&
		string(s.AdditionalInfo) == string(o.AdditionalInfo) && s.GamePort == o.GamePort &&
		s.GameVersion == o.GameVersion && s.SDKVersion == o.SDKVersion && s.LocalIP == o.LocalIP &&
		s.Password == o.Password
}

func newRoom(id int, owner, peerIP string, spec RoomSpec) *Room {
	return &Room{
		RoomSpec: spec, ID: id, Owner: owner, PeerIP: peerIP,
		Members: map[Member]struct{}{}, MemberInfo: map[Member][]byte{}, HostConnections: map[any]struct{}{},
	}
}

func (r *Room) IDString() string { return strconv.Itoa(r.ID) }

// OwnerLabel is the owner as logged and listed: the spelling sent at sign-in
// when known, else the case-folded account.
func (r *Room) OwnerLabel() string {
	if r.OwnerName != "" {
		return r.OwnerName
	}
	return r.Owner
}

func (r *Room) owner() Member { return Member{r.PeerIP, r.Owner} }

// IsOwner reports whether m is the room's owner.
func (r *Room) IsOwner(m Member) bool { return !r.Dedicated && m == r.owner() }

// HostAddress is the address guests dial for the room's host: the relay's
// advertisement when the room is relayed, else the owner's address.
func (r *Room) HostAddress() string {
	if r.PublicAddress != "" {
		return r.PublicAddress
	}
	return r.PeerIP
}

// HostLocalAddress is the host's advertised local address, falling back to
// the owner's address.
func (r *Room) HostLocalAddress() string {
	if r.LocalIP != "" {
		return r.LocalIP
	}
	return r.PeerIP
}

// Relayed reports whether the room advertises a relay endpoint.
func (r *Room) Relayed() bool { return r.PublicAddress != "" }

// PlayerCount is a dedicated room's reported players, or a hosted room's
// members plus its owner.
func (r *Room) PlayerCount() int {
	if r.Dedicated {
		return r.WorkerPlayers
	}
	count := 1
	for m := range r.Members {
		if m != r.owner() {
			count++
		}
	}
	return count
}

// CanJoin checks capacity; hosted rooms reserve the owner's slot before its
// self-join.
func (r *Room) CanJoin(m Member) bool {
	if _, ok := r.Members[m]; ok || (!r.Dedicated && m == r.owner()) {
		return true
	}
	occupied := r.PlayerCount()
	if r.Dedicated && len(r.Members) > occupied {
		// Dedicated server reports can lag authenticated admissions.
		occupied = len(r.Members)
	}
	maximum, err := strconv.Atoi(r.MaxPlayers)
	return err == nil && occupied < maximum
}

func (r *Room) RemoveMember(m Member) {
	delete(r.Members, m)
	delete(r.MemberInfo, m)
}

// GroupFields is the common GS group layout with the title's advertised
// flags (Rooms.GroupFlags).
func (l *Service) GroupFields(r *Room) ([]gs.Value, error) { return GroupRecord(r, l.opts.Codec) }

// GroupRecord is the common GS group (room) record with the title's
// advertised flags. Codecs use it for room-update pushes.
func GroupRecord(r *Room, codec Rooms) ([]gs.Value, error) {
	flags, err := codec.GroupFlags(r.Flags)
	if err != nil {
		return nil, err
	}
	owner := r.OwnerLabel()
	public, local := r.HostAddress(), r.HostLocalAddress()
	return []gs.Value{
		gs.S(r.GroupType), gs.S(r.Name), gs.S(r.IDString()), gs.S("1"), gs.S(r.ParentID),
		gs.S(flags), gs.S("2"), gs.S(owner), gs.S(""), gs.S(r.Product), gs.B(r.Info), gs.S("0"),
		gs.S(r.MaxPlayers), gs.S(strconv.Itoa(r.PlayerCount())), gs.S(r.MaxSpectators), gs.S("0"),
		gs.S(r.GameVersion), gs.S(r.SDKVersion), gs.S(public), gs.S(local),
	}, nil
}

func (l *Service) insert(room *Room) {
	l.rooms[room.ID] = room
	l.order = append(l.order, room.ID)
}

func (l *Service) delete(id int) {
	delete(l.rooms, id)
	for i, v := range l.order {
		if v == id {
			l.order = append(l.order[:i:i], l.order[i+1:]...)
			break
		}
	}
}

// each lists the rooms in insertion order, as Python dicts iterate.
func (l *Service) each() []*Room {
	out := make([]*Room, 0, len(l.order))
	for _, id := range l.order {
		out = append(out, l.rooms[id])
	}
	return out
}

// syncDedicated reflects a healthy dedicated server without a synthetic owner.
func (l *Service) syncDedicated() {
	if l.opts.Dedicated == nil || l.syncing {
		return
	}
	l.syncing = true
	defer func() { l.syncing = false }()
	server := l.opts.Dedicated()
	var current *Room
	if l.hasDedicated {
		current = l.rooms[l.dedicatedID]
	}
	if current != nil && (server == nil || server.RunID != current.WorkerRunID) {
		l.hasDedicated = false
		l.rt.Log.Info("dedicated server disappeared", "room", current.ID, "run", current.WorkerRunID,
			"address", current.PeerIP, "game_port", current.GamePort)
		l.remove(current.ID, current.Owner, current.PeerIP, "dedicated-server-gone")
		current = nil
	}
	if server == nil {
		return
	}
	appeared := current == nil
	if appeared {
		current = newRoom(l.nextID, dedicatedOwner, server.Address, server.Spec)
		current.Dedicated, current.WorkerRunID, current.Active = true, server.RunID, true
		l.nextID++
		l.dedicatedID, l.hasDedicated = current.ID, true
		l.insert(current)
	}
	changed := !appeared && (current.Name != server.Spec.Name || string(current.Info) != string(server.Spec.Info) ||
		string(current.AdditionalInfo) != string(server.Spec.AdditionalInfo) || current.PeerIP != server.Address ||
		current.LocalIP != server.Spec.LocalIP || current.GamePort != server.Spec.GamePort ||
		current.MaxPlayers != server.Spec.MaxPlayers)
	players := current.WorkerPlayers
	// A dedicated server's round runs while anyone plays on it (docs/services/stats.md).
	switch {
	case server.Players > 0 && current.RoundStarted.IsZero():
		current.RoundStarted = l.rt.Now()
	case server.Players == 0:
		current.RoundStarted = time.Time{}
	}
	current.Name = server.Spec.Name
	current.Info = server.Spec.Info
	current.AdditionalInfo = server.Spec.AdditionalInfo
	current.PeerIP = server.Address
	current.LocalIP = server.Spec.LocalIP
	current.GamePort = server.Spec.GamePort
	current.MaxPlayers = server.Spec.MaxPlayers
	current.WorkerPlayers = server.Players
	switch {
	case appeared:
		l.rt.Log.Info("dedicated server appeared", "room", current.ID, "run", current.WorkerRunID,
			"address", current.PeerIP, "game_port", current.GamePort, "players", current.WorkerPlayers,
			"max_players", current.MaxPlayers)
	case changed:
		l.rt.Log.Info("dedicated server changed", "room", current.ID, "run", current.WorkerRunID,
			"address", current.PeerIP, "game_port", current.GamePort, "players", current.WorkerPlayers,
			"max_players", current.MaxPlayers)
	case players != current.WorkerPlayers:
		l.rt.Log.Debug("dedicated server players", "room", current.ID, "players", current.WorkerPlayers)
	}
}

// Register validates a registration and stores a pending room. owner is the
// case-folded account.
func (l *Service) Register(owner, peerIP string, fields []gs.Value) (*Room, error) {
	now := l.rt.Now()
	l.expirePending(now)
	info := l.rt.Info
	if !l.opts.Rooms {
		return nil, game.Unsupported(info.Slug, "room operations")
	}
	spec, err := l.opts.Codec.Registration(fields, peerIP)
	if err != nil {
		return nil, err
	}
	if spec.Product != info.Product {
		return nil, errors.New("registration product does not match listener")
	}
	pendingUntil := now.Add(PendingRoomDuration)
	for _, existing := range l.each() {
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
		l.delete(existing.ID)
		l.rt.Log.Debug("pending room replaced", "room", existing.ID, "owner", existing.OwnerLabel())
		break
	}
	id := l.nextID
	if l.opts.NegativeRoomIDs {
		id = -id
	}
	room := newRoom(id, owner, peerIP, spec)
	room.PendingUntil = pendingUntil
	l.nextID++
	l.insert(room)
	return room, nil
}

// Activate marks the owner's pending room active. A relay that cannot
// advertise a launcher room leaves it pending and returns nil.
func (l *Service) Activate(id int, owner, peerIP string) *Room {
	l.expirePending(l.rt.Now())
	room := l.rooms[id]
	if room == nil || room.Dedicated || room.Owner != owner || room.PeerIP != peerIP || room.Product != l.rt.Info.Product {
		return nil
	}
	wasActive := room.Active
	room.Active = true
	if l.relay != nil && !l.opts.LobbyCreate {
		// Launcher-registered rooms are advertised from activation on; a
		// lobby-created room was rewritten before activation (createRoom).
		if err := l.relay.Room(room); err != nil {
			if !wasActive {
				room.Active = false
				l.rt.Log.Info("room activation refused", "room", room.ID, "owner", room.OwnerLabel(), "reason", err.Error())
				return nil
			}
			l.rt.Log.Info("room not relayed", "room", room.ID, "owner", room.OwnerLabel(), "reason", err.Error())
		}
	}
	return room
}

// ExpirePending discards registrations that never completed the handoff.
func (l *Service) ExpirePending() { l.expirePending(l.rt.Now()) }

func (l *Service) expirePending(now time.Time) {
	for _, room := range l.each() {
		if !room.Active && !room.PendingUntil.After(now) {
			l.delete(room.ID)
			l.rt.Log.Info("room removed", "room", room.ID, "owner", room.OwnerLabel(), "reason", "registration-expired")
		}
	}
}

// BindHost binds the authenticated owner's room connection (any comparable
// token: a *service.Session or a host-channel session).
func (l *Service) BindHost(room *Room, owner, peerIP string, conn any) bool {
	if room.Dedicated || l.activeRoom(room.ID, "") != room || owner != room.Owner || peerIP != room.PeerIP {
		return false
	}
	room.HostConnections[conn] = struct{}{}
	return true
}

// UnbindHost removes a host connection; the room goes with its last one.
func (l *Service) UnbindHost(room *Room, conn any) bool {
	if _, ok := room.HostConnections[conn]; !ok {
		return false
	}
	delete(room.HostConnections, conn)
	if len(room.HostConnections) == 0 && l.activeRoom(room.ID, "") == room {
		l.remove(room.ID, room.Owner, room.PeerIP, "host-left")
		return true
	}
	return false
}

// Remove deletes the owner's room and publishes RoomRemoved; then the
// lobby's own sessions drop it (members leave, parent members unlist it).
func (l *Service) Remove(id int, owner, peerIP string) { l.remove(id, owner, peerIP, "") }

func (l *Service) remove(id int, owner, peerIP, reason string) {
	room := l.rooms[id]
	if room == nil || room.Owner != owner || room.PeerIP != peerIP {
		return
	}
	l.delete(id)
	attrs := []any{"room", room.ID, "owner", room.OwnerLabel(), "members", len(room.Members)}
	if reason != "" {
		attrs = append(attrs, "reason", reason)
	}
	l.rt.Log.Info("room removed", attrs...)
	room.Active = false
	room.HostConnections = map[any]struct{}{}
	service.Publish(l.rt, RoomRemoved, room)
	for _, s := range append([]*service.Session(nil), l.sessions...) {
		l.roomRemoved(s, room)
	}
}

// ActiveRoom returns an active room of this title, or nil.
func (l *Service) ActiveRoom(id int) *Room { return l.activeRoom(id, l.rt.Info.Product) }

// activeRoom returns an active room, optionally only of one product ("" any).
func (l *Service) activeRoom(id int, product string) *Room {
	l.syncDedicated()
	room := l.rooms[id]
	if room != nil && room.Active && (product == "" || room.Product == product) {
		return room
	}
	return nil
}

// Children lists active rooms' group records, optionally of one parent
// lobby ("" all).
func (l *Service) Children(parent string) ([]gs.Value, error) {
	l.syncDedicated()
	out := []gs.Value{}
	for _, room := range l.each() {
		if room.Active && room.Product == l.rt.Info.Product && (parent == "" || room.ParentID == parent) {
			fields, err := l.GroupFields(room)
			if err != nil {
				return nil, err
			}
			out = append(out, gs.L(fields...))
		}
	}
	return out, nil
}

// activeCount counts active rooms (for logs).
func (l *Service) activeCount() int {
	l.syncDedicated()
	n := 0
	for _, room := range l.rooms {
		if room.Active && room.Product == l.rt.Info.Product {
			n++
		}
	}
	return n
}
