package lobby

import (
	"slices"
	"strconv"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

// sessionState is one connection's lobby state, guarded by Runtime.Mu.
type sessionState struct {
	lobbyLoggedIn      bool
	joinedParent       bool
	parentLobby        string // the joined parent lobby, for logs ("" none)
	parentInfo         []byte
	hostRoom           *Room
	joinedRoom         *Room
	joinEndpointSent   bool
	hostMemberNotified bool
	closedRoomID       int
	hasClosedRoom      bool
}

var stateKey = service.NewKey[sessionState]("lobby")

func state(s *service.Session) *sessionState { return service.State(s, stateKey) }

type lobbyEntry struct {
	session *service.Session
	member  *LobbyMember
}

// HostRoom is a session's hosted room (nil if none).
func (l *Service) HostRoom(s *service.Session) *Room { return state(s).hostRoom }

// JoinedRoom is a session's joined room (nil if none).
func (l *Service) JoinedRoom(s *service.Session) *Room { return state(s).joinedRoom }

// Member returns a session's parent-lobby member, or nil.
func (l *Service) Member(s *service.Session) *LobbyMember {
	for _, e := range l.lobby {
		if e.session == s {
			return e.member
		}
	}
	return nil
}

// LobbyMembers lists this title's signed-in parent-lobby members in join order.
func (l *Service) LobbyMembers() []*LobbyMember { return l.lobbyMembers(nil) }

// lobbyMembers lists the members in join order, excluding one session (nil
// excludes none).
func (l *Service) lobbyMembers(exclude *service.Session) []*LobbyMember {
	var out []*LobbyMember
	for _, e := range l.lobby {
		if exclude == nil || e.session != exclude {
			out = append(out, e.member)
		}
	}
	return out
}

// InRoom lists the members whose group is roomID.
func (l *Service) InRoom(roomID int) []*LobbyMember {
	var out []*LobbyMember
	group := strconv.Itoa(roomID)
	for _, m := range l.lobbyMembers(nil) {
		if m.Group == group {
			out = append(out, m)
		}
	}
	return out
}

func (l *Service) lobbyJoin(s *service.Session, member *LobbyMember) *LobbyMember {
	if current := l.Member(s); current != nil {
		return current
	}
	l.lobby = append(l.lobby, lobbyEntry{s, member})
	return member
}

func (l *Service) lobbyLeave(s *service.Session) *LobbyMember {
	for i, e := range l.lobby {
		if e.session == s {
			l.lobby = append(l.lobby[:i:i], l.lobby[i+1:]...)
			return e.member
		}
	}
	return nil
}

// lobbySend pushes a lobby event (0xd1, module 2 to 4) to s.
func (l *Service) lobbySend(s *service.Session, event []gs.Value) {
	if l.relay != nil && s.User != "" {
		event = l.relay.MemberEvent(event, s.User)
	}
	s.Push(0xd1, 2, 4, event, "lobby")
}

func (l *Service) lobbyPeers(lobby string, all bool, exclude *service.Session) []*LobbyMember {
	var out []*LobbyMember
	for _, m := range l.lobbyMembers(exclude) {
		if all || m.Lobby == lobby {
			out = append(out, m)
		}
	}
	return out
}

func (l *Service) parentRecord(s *service.Session, lobby string, joining bool) (gs.Value, error) {
	var fields []gs.Value
	var err error
	if !l.opts.Members {
		fields, err = l.opts.Codec.ParentLobby(0)
	} else {
		players := len(l.lobbyPeers(lobby, false, nil))
		if joining && l.Member(s) == nil {
			players++
		}
		fields, err = l.opts.Codec.LobbyRecord(lobby, players)
	}
	return gs.L(fields...), err
}

func (l *Service) ownLobby(s *service.Session) string {
	if l.opts.Members {
		if m := l.Member(s); m != nil {
			return m.Lobby
		}
	}
	return "1"
}

func (l *Service) multiLobby() bool { return len(l.opts.Codec.LobbyIDs()) > 1 }

// roomLobby is the parent lobby whose members list a room; all=true for
// single-lobby titles, whose room parent IDs vary.
func (l *Service) roomLobby(room *Room) (string, bool) {
	if l.multiLobby() {
		return room.ParentID, false
	}
	return "", true
}

func (l *Service) roomParent(lobby string) string {
	if l.multiLobby() {
		return lobby
	}
	return ""
}

// lobbyPublish announces s's member to its parent lobby.
func (l *Service) lobbyPublish(s *service.Session, playerUpdate bool) error {
	member := l.Member(s)
	if member == nil || !member.Announced {
		return nil
	}
	var event []gs.Value
	var err error
	if playerUpdate {
		event, err = l.opts.Codec.LobbyPlayerUpdate(member)
	} else {
		event, err = l.opts.Codec.LobbyMemberEvent(member)
	}
	if err != nil {
		return err
	}
	others := l.lobbyPeers(member.Lobby, false, s)
	for _, other := range others {
		other.Send(event)
	}
	s.Log.Debug("lobby member announced", "lobby", member.Lobby, "group", member.Group,
		"info_bytes", len(member.Info), "recipients", len(others))
	service.Publish(l.rt, MemberChanged, MemberChange{Member: member, Session: s})
	return nil
}

// lobbySetGroup moves s's member; group "" returns it to its parent lobby.
func (l *Service) lobbySetGroup(s *service.Session, group string) error {
	member := l.Member(s)
	if member != nil && group == "" {
		group = member.Lobby
	}
	if member == nil || member.Group == group {
		return nil
	}
	if l.relay != nil {
		l.relay.MembershipChanged(member)
	}
	if member.Announced && member.InRoom() {
		// Leaving a room: others drop the member from the room's list.
		event, err := l.opts.Codec.LobbyMemberLeft(member)
		if err != nil {
			return err
		}
		for _, other := range l.lobbyPeers(member.Lobby, false, s) {
			other.Send(event)
		}
		if l.opts.SelfRoomMemberEvent && group == "1" {
			// 187 clears its own negative group ID on operation 51.
			l.lobbySend(s, event)
		}
	}
	member.Group = group
	if err := l.lobbyPublish(s, false); err != nil {
		return err
	}
	if l.opts.SelfRoomMemberEvent && group == "1" && member.Announced {
		event, err := l.opts.Codec.LobbyMemberEvent(member)
		if err != nil {
			return err
		}
		l.lobbySend(s, event)
	}
	return nil
}

// lobbyDepart removes s's member from the parent lobby.
func (l *Service) lobbyDepart(s *service.Session) error {
	member := l.lobbyLeave(s)
	if member == nil || !member.Announced {
		return nil
	}
	event, err := l.opts.Codec.LobbyMemberLeft(member)
	if err != nil {
		return err
	}
	others := l.lobbyPeers(member.Lobby, false, nil)
	for _, other := range others {
		other.Send(event)
	}
	s.Log.Debug("lobby member departure sent", "lobby", member.Lobby, "group", member.Group,
		"recipients", len(others))
	service.Publish(l.rt, MemberChanged, MemberChange{Member: member, Left: true, Session: s})
	return nil
}

// roomRemoved updates one session after a room left the registry.
func (l *Service) roomRemoved(s *service.Session, room *Room) {
	st := state(s)
	if st.joinedRoom != room {
		var member *LobbyMember
		if l.opts.Members {
			member = l.Member(s)
		}
		if member != nil && room.Product == l.rt.Info.Product &&
			(room.Owner != storage.Fold(member.Name) || room.PeerIP != s.Peer) {
			// Parent members drop the game from their lists.
			l.lobbySend(s, []gs.Value{gs.S("55"), gs.L(gs.S(room.IDString()))})
		}
		return
	}
	st.joinedRoom.RemoveMember(Member{IP: s.Peer, User: storage.Fold(s.User)})
	st.joinedRoom = nil
	l.guestEvent(GuestLeft, s, room, "room-removed")
	l.relayMoved(s)
	s.Log.Info("room left", "room", room.ID, "owner", room.OwnerLabel(), "reason", "room-removed")
	st.closedRoomID, st.hasClosedRoom = room.ID, true
	st.joinEndpointSent = false
	st.hostMemberNotified = false
	if s.Push(0xd1, 2, 4, []gs.Value{gs.S("55"), gs.L(gs.S(room.IDString()))}, "room-closed") {
		s.Log.Debug("room closed notice sent", "room", room.ID)
	}
	if l.opts.Members {
		if err := l.lobbySetGroup(s, ""); err != nil {
			s.Log.Warn("room closed lobby update failed", "room", room.ID, "err", err)
		}
	}
}

// parentJoined logs s joining a parent lobby, after leaving another.
func (l *Service) parentJoined(s *service.Session, lobby string, rooms int) {
	st := state(s)
	if st.parentLobby != "" && st.parentLobby != lobby {
		l.parentLeft(s, "moved")
	}
	st.parentLobby = lobby
	s.Log.Info("parent lobby joined", "lobby", lobby, "rooms", rooms)
}

// parentLeft logs s leaving its parent lobby, if it joined one.
func (l *Service) parentLeft(s *service.Session, reason string) {
	st := state(s)
	if st.parentLobby == "" {
		return
	}
	s.Log.Info("parent lobby left", "lobby", st.parentLobby, "reason", reason)
	st.parentLobby = ""
}

func (l *Service) notifyMemberLeft(s *service.Session, room *Room) {
	if l.host == nil || !state(s).hostMemberNotified {
		return
	}
	l.host.MemberLeft(room, s.User)
}

func (l *Service) open(s *service.Session) { l.sessions = append(l.sessions, s) }

// close is the session's lobby cleanup: parent departure, joined-room
// membership and host binding.
func (l *Service) close(s *service.Session) {
	for i, other := range l.sessions {
		if other == s {
			l.sessions = append(l.sessions[:i:i], l.sessions[i+1:]...)
			break
		}
	}
	st := state(s)
	if l.opts.Members {
		if err := l.lobbyDepart(s); err != nil {
			s.Log.Warn("lobby departure failed", "err", err)
		}
	}
	if st.joinedRoom != nil && s.User != "" {
		st.joinedRoom.RemoveMember(Member{IP: s.Peer, User: storage.Fold(s.User)})
		l.notifyMemberLeft(s, st.joinedRoom)
		l.guestEvent(GuestLeft, s, st.joinedRoom, "disconnected")
		s.Log.Info("room left", "room", st.joinedRoom.ID, "owner", st.joinedRoom.OwnerLabel(), "reason", "disconnected")
	}
	if st.hostRoom != nil {
		removed := l.UnbindHost(st.hostRoom, s)
		s.Log.Debug("owner room connection closed", "room", st.hostRoom.ID, "removed", removed)
	}
	l.parentLeft(s, "disconnected")
}

// RelayPeers lists the signed-in players a relay may lease ports to. A
// members title lists its parent-lobby members, then owners of active rooms
// that are not members (keyed by the room). Other titles identify a player
// by address and account (its Member is the Key), the presence its
// lobby-server sessions, launcher sessions (a host about to register) and
// registered rooms, pending or active, share. A player's Room is the active
// room of this title it is recorded in, else the active room it hosts.
func (l *Service) RelayPeers() []Peer {
	var out []Peer
	index := map[Member]int{}
	add := func(key any, name, address string, room *Room) {
		m := Member{IP: address, User: storage.Fold(name)}
		if i, ok := index[m]; ok {
			if !l.opts.Members && out[i].Room == nil {
				out[i].Room = room
			}
			return
		}
		if !l.opts.Members {
			key = m
		}
		index[m] = len(out)
		out = append(out, Peer{Key: key, Name: name, Address: address, Room: room})
	}
	if l.opts.Members {
		for _, m := range l.lobbyMembers(nil) {
			var room *Room
			if m.InRoom() {
				if id, err := strconv.Atoi(m.Group); err == nil {
					room = l.memberRoom(l.activeRoom(id, l.rt.Info.Product), m.Address, m.Name)
				}
			}
			add(m, m.Name, m.Address, room)
		}
	} else {
		for _, s := range l.sessions {
			st := state(s)
			if !st.lobbyLoggedIn || s.User == "" {
				continue
			}
			var room *Room
			if st.joinedRoom != nil && l.activeRoom(st.joinedRoom.ID, l.rt.Info.Product) == st.joinedRoom {
				room = l.memberRoom(st.joinedRoom, s.Peer, s.User)
			}
			if room == nil && st.hostRoom != nil && l.activeRoom(st.hostRoom.ID, l.rt.Info.Product) == st.hostRoom &&
				st.hostRoom.IsOwner(Member{IP: s.Peer, User: storage.Fold(s.User)}) {
				room = st.hostRoom
			}
			add(s, s.User, s.Peer, room)
		}
		if l.opts.Rooms {
			for _, s := range l.sessions {
				if s.OnLauncher() && s.Account != "" {
					add(s, s.Account, s.Peer, nil)
				}
			}
		}
	}
	now := l.rt.Now()
	for _, room := range l.each() {
		if room.Dedicated || room.Product != l.rt.Info.Product {
			continue
		}
		switch {
		case room.Active:
			add(room, room.OwnerLabel(), room.PeerIP, room)
		case !l.opts.Members && room.PendingUntil.After(now):
			add(room, room.OwnerLabel(), room.PeerIP, nil)
		}
	}
	return out
}

// SignedIn reports whether a connection of this title from address is
// signed in as account name: a verified router or launcher login, or a
// redeemed wait-module or lobby handoff. A relay holds a sign-in NAT proof
// pending while it is true.
func (l *Service) SignedIn(address, name string) bool {
	account := storage.Fold(name)
	if account == "" {
		return false
	}
	for _, s := range l.sessions {
		if s.Peer == address && (s.Account == account || (s.User != "" && storage.Fold(s.User) == account)) {
			return true
		}
	}
	return false
}

// SignedInAccounts lists the distinct accounts signed in from address (case-folded).
func (l *Service) SignedInAccounts(address string) []string {
	var out []string
	for _, s := range l.sessions {
		if s.Peer != address {
			continue
		}
		account := s.Account
		if account == "" && s.User != "" {
			account = storage.Fold(s.User)
		}
		if account != "" && !slices.Contains(out, account) {
			out = append(out, account)
		}
	}
	return out
}

// RelayedRoom announces a hosted room that the relay advertised again after
// its owner's direct attempt failed: parent members outside the room get its
// listing, and the owner's member event is sent again (each viewer gets the
// relay's view of it). Members already in the room are sent no listing.
// Titles without parent-lobby members announce nothing.
func (l *Service) RelayedRoom(room *Room) {
	if !l.opts.Members {
		return
	}
	var owner *service.Session
	for _, e := range l.lobby {
		if state(e.session).hostRoom == room {
			owner = e.session
			break
		}
	}
	if owner == nil {
		return
	}
	lobby := l.ownLobby(owner)
	parent, err := l.parentRecord(owner, lobby, false)
	if err == nil {
		var group []gs.Value
		if group, err = l.GroupFields(room); err == nil {
			listing := []gs.Value{gs.S("53"), gs.L(gs.S(lobby), gs.S("256"), parent, gs.L(gs.L(group...)))}
			roomLobby, all := l.roomLobby(room)
			for _, other := range l.lobbyPeers(roomLobby, all, owner) {
				if other.Group != room.IDString() {
					other.Send(listing)
				}
			}
		}
	}
	if err == nil {
		err = l.lobbyPublish(owner, false)
	}
	if err != nil {
		owner.Log.Warn("relayed room announcement failed", "room", room.ID, "err", err)
	}
}

// memberRoom is room when the player is recorded as its member, else nil.
func (l *Service) memberRoom(room *Room, address, name string) *Room {
	if room == nil {
		return nil
	}
	if _, ok := room.Members[Member{IP: address, User: storage.Fold(name)}]; !ok {
		return nil
	}
	return room
}

// relayPeer is s's player as RelayPeers lists it; ok=false when it is not
// listed (a members title's session outside the parent lobby).
func (l *Service) relayPeer(s *service.Session) (Peer, bool) {
	var key any = Member{IP: s.Peer, User: storage.Fold(s.User)}
	if l.opts.Members {
		m := l.Member(s)
		if m == nil {
			return Peer{}, false
		}
		key = m
	}
	for _, p := range l.RelayPeers() {
		if p.Key == key {
			return p, true
		}
	}
	return Peer{}, false
}

// relayMoved reports a room change of s's player to the relay. Members
// titles report through lobbySetGroup instead.
func (l *Service) relayMoved(s *service.Session) {
	if l.relay != nil && !l.opts.Members {
		l.relay.MembershipChanged(Member{IP: s.Peer, User: storage.Fold(s.User)})
	}
}

// guestEvent publishes a guest's step in room; the owner's own steps are
// not guest events.
func (l *Service) guestEvent(topic *service.Topic[RoomGuest], s *service.Session, room *Room, reason string) {
	who := Member{IP: s.Peer, User: storage.Fold(s.User)}
	if room == nil || room.IsOwner(who) {
		return
	}
	service.Publish(l.rt, topic, RoomGuest{Room: room, Member: who, Name: s.User, Reason: reason})
}

// gameConnected publishes s's accepted game-connected report (operation 34,
// a room notice for some titles) in room.
func (l *Service) gameConnected(s *service.Session, room *Room) {
	service.Publish(l.rt, GameConnected, RoomGuest{Room: room, Member: Member{IP: s.Peer, User: storage.Fold(s.User)},
		Name: s.User})
}
