package lobby

import (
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
		s.Log.Info("room left", "room", st.joinedRoom.ID, "owner", st.joinedRoom.OwnerLabel(), "reason", "disconnected")
	}
	if st.hostRoom != nil {
		removed := l.UnbindHost(st.hostRoom, s)
		s.Log.Debug("owner room connection closed", "room", st.hostRoom.ID, "removed", removed)
	}
	l.parentLeft(s, "disconnected")
}
