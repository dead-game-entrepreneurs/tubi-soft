package lobby

import (
	"context"
	"errors"
	"strconv"

	"github.com/dead-game-entrepreneurs/tubi-soft/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/service"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/storage"
)

// keep maps the old (handled, error) results onto outcomes: handled keeps
// the connection, anything else closes it.
func keep(ok bool, err error) (service.Outcome, error) {
	if err != nil || !ok {
		return service.Close, err
	}
	return service.Keep, nil
}

// handleRequest is 0xd1, a lobby operation ["subtype", [values...]] from a
// signed-in wait-module or lobby-server session.
func (l *Service) handleRequest(ctx context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
	if s.User == "" {
		return service.Pass, nil
	}
	f, ok, err := fields(m)
	if err != nil {
		return service.Close, err
	}
	if !ok || len(f) != 2 || !f[0].IsString() || !f[1].IsList() || !isDecimal(f[0].Text) || len(f[0].Text) > 3 {
		return service.Pass, nil
	}
	return l.lobbyRequest(ctx, s, m.Header, f)
}

func (l *Service) lobbyRequest(ctx context.Context, s *service.Session, h gs.Header, f []gs.Value) (service.Outcome, error) {
	info := l.rt.Info
	st := state(s)
	subtype, _ := strconv.Atoi(f[0].Text)
	values := f[1].Items
	s.Log.Debug("lobby request", "subtype", subtype, "nested_types", kinds(values))
	var err error
	switch {
	case subtype == 21 || subtype == 3 || subtype == 9 || subtype == 8 || subtype == 23 ||
		(subtype == 42 && st.joinedParent && st.joinedRoom == nil):
		err = l.requireDiscovery()
	default:
		err = l.requireRooms()
	}
	if err != nil {
		return service.Close, err
	}
	send := func(fields ...gs.Value) error { return s.Reply(h, 0xd1, fields...) }

	switch {
	case subtype == 21:
		if err := l.opts.Codec.DiscoveryLogin(values); err != nil {
			return service.Close, err
		}
		if err := send(gs.S("38"), gs.L(gs.S("21"))); err != nil {
			return service.Close, err
		}
		var records []gs.Value
		for _, lobby := range l.opts.Codec.LobbyIDs() {
			record, err := l.parentRecord(s, lobby, false)
			if err != nil {
				return service.Close, err
			}
			records = append(records, record)
		}
		if err := send(gs.S("53"), gs.L(gs.S("1"), gs.S("256"), gs.L(gs.S("0")), gs.L(records...))); err != nil {
			return service.Close, err
		}
		s.Log.Debug("discovery login answered", "lobbies", len(records))
		return service.Keep, nil

	case subtype == 109 && l.opts.ProductRoomCatalog:
		if err := l.opts.Codec.RoomCatalog(values); err != nil {
			return service.Close, err
		}
		// 187 clears its folder list first: re-add the parent before its games.
		parent, err := l.parentRecord(s, "1", false)
		if err != nil {
			return service.Close, err
		}
		children, err := l.Children("")
		if err != nil {
			return service.Close, err
		}
		records := append([]gs.Value{parent}, children...)
		if err := send(gs.S("53"), gs.L(gs.S("1"), gs.S("256"), gs.L(gs.S("0")), gs.L(records...))); err != nil {
			return service.Close, err
		}
		s.Log.Debug("room catalog sent", "rooms", len(children))
		return service.Keep, nil

	case subtype == 3 && len(values) >= 1 && values[0].Is("1"):
		l.handoffs.GrantDefault(s.Peer, s.User)
		if err := send(Success("3", gs.L(gs.S("1"), gs.S(l.rt.WaitHost), gs.S(strconv.Itoa(l.rt.WaitPort))))...); err != nil {
			return service.Close, err
		}
		s.Log.Info("handoff granted", "service", "lobby")
		return service.Keep, nil

	case subtype == 9 && len(values) >= 1 && values[0].IsString() && contains(l.opts.Codec.LobbyIDs(), values[0].Text):
		return keep(l.groupRefresh(s, h, values))

	case subtype == 106 && l.opts.FriendJoining && len(values) == 1 && values[0].IsString() &&
		len(values[0].Text) > 0 && len(values[0].Text) <= 32:
		target := values[0].Text
		listed := l.friends != nil && l.friends.IsFriend(storage.Fold(s.User), storage.Fold(target))
		var locations []gs.Value
		if listed {
			for _, member := range l.lobbyMembers(nil) {
				if storage.Fold(member.Name) == storage.Fold(target) {
					if locations, err = l.opts.Codec.FriendLocation(member); err != nil {
						return service.Close, err
					}
					break
				}
			}
		}
		if err := send(gs.S("106"), gs.L(append([]gs.Value{gs.S(target)}, locations...)...)); err != nil {
			return service.Close, err
		}
		s.Log.Debug("friend location sent", "friend", target, "listed", listed, "locations", len(locations))
		return service.Keep, nil

	case subtype == 23:
		return keep(l.joinParent(s, h, values))

	case subtype == 42 && st.joinedParent && st.joinedRoom == nil:
		playerInfo, err := l.opts.Codec.ParentPlayerInfo(values)
		if err != nil {
			return service.Close, err
		}
		var member *LobbyMember
		if l.opts.Members {
			member = l.Member(s)
		}
		if l.relay != nil && (member != nil || !l.opts.Members) {
			peer, _ := l.relayPeer(s)
			if playerInfo, err = l.relay.Confirm(peer, playerInfo); err != nil {
				return service.Close, err
			}
		}
		st.parentInfo = playerInfo
		if err := send(Success("42")...); err != nil {
			return service.Close, err
		}
		if member != nil {
			wasAnnounced := member.Announced
			member.Info = playerInfo
			member.Announced = true
			if err := l.lobbyPublish(s, wasAnnounced); err != nil {
				return service.Close, err
			}
		}
		s.Log.Debug("parent player data updated", "bytes", len(playerInfo),
			"endpoint", l.opts.Codec.PlayerEndpoint(playerInfo, s.Peer))
		return service.Keep, nil

	case subtype == 12 && l.opts.LobbyCreate:
		return keep(l.createRoom(s, h, values))

	case l.opts.Members && l.match != nil && subtype == 30 && len(values) > 0 && values[0].IsString():
		if _, ok := RoomNumber(values[0]); ok {
			return l.match.Results(ctx, s, h, values)
		}
	}

	if l.opts.LobbyCreate && st.hostRoom != nil && (subtype == 15 || subtype == 17 || subtype == 30 || subtype == 31 || subtype == 33) {
		return keep(l.roomUpdate(ctx, s, h, subtype, values))
	}
	if l.opts.LobbyCreate && l.isRoomNotice(subtype) {
		return keep(l.roomNotice(ctx, s, h, subtype, values))
	}
	if subtype == 24 && len(values) == 5 && allStrings(values) {
		return keep(l.joinRoom(s, h, values))
	}
	if subtype == 46 && len(values) == 1 && values[0].IsString() {
		if id, ok := RoomNumber(values[0]); ok {
			room := l.activeRoom(id, info.Product)
			if room == nil {
				s.Log.Debug("additional room info unavailable", "room", id)
				return service.Keep, nil
			}
			if err := send(Success("46", gs.L(gs.S(room.IDString()), gs.B(room.AdditionalInfo)))...); err != nil {
				return service.Close, err
			}
			s.Log.Debug("additional room info sent", "room", room.ID)
			return service.Keep, nil
		}
	}
	closed := closedString(st)
	if (subtype == 34 || subtype == 70) && l.opts.IgnoreLateGameReports && st.lobbyLoggedIn && st.hasClosedRoom &&
		(st.joinedRoom == nil || st.joinedRoom.ID != st.closedRoomID) && stringsEqual(values, closed) {
		// A queued report raced dedicated-server removal; it grants nothing and has no ACK.
		s.Log.Debug("late game report ignored", "subtype", subtype, "room", st.closedRoomID)
		return service.Keep, nil
	}
	if subtype == 34 && st.joinedRoom != nil {
		connected := st.joinedRoom
		if l.activeRoom(connected.ID, info.Product) != connected {
			// activeRoom can discover expiry and run roomRemoved synchronously.
			if l.opts.IgnoreLateGameReports && st.lobbyLoggedIn && stringsEqual(values, connected.IDString()) &&
				st.hasClosedRoom && st.closedRoomID == connected.ID {
				s.Log.Debug("late game report ignored", "subtype", subtype, "room", connected.ID, "reason", "server-expired")
				return service.Keep, nil
			}
			return service.Close, errors.New("game-connected worker unavailable")
		}
		if err := l.opts.Codec.GameConnected(connected, values); err != nil {
			return service.Close, err
		}
		l.gameConnected(s, connected)
		s.Log.Debug("game connection reported", "room", connected.ID)
		return service.Keep, nil
	}
	if subtype == 70 && st.joinedRoom != nil {
		if err := l.opts.Codec.GameTransition(st.joinedRoom, values); err != nil {
			return service.Close, err
		}
		s.Log.Debug("game transition reported", "room", st.joinedRoom.ID)
		return service.Keep, nil
	}
	if subtype == 42 && st.joinedRoom != nil && len(values) == 1 && values[0].IsBinary() && len(values[0].Bytes) <= 16384 {
		return keep(l.roomPlayerInfo(s, h, values))
	}
	if subtype == 8 && len(values) == 1 && values[0].IsString() {
		return keep(l.leave(s, h, values[0].Text))
	}
	if subtype == 10 && len(values) == 3 && values[0].IsString() && values[1].IsString() && values[2].IsString() {
		return keep(l.kick(s, h, values[0].Text, values[1].Text))
	}
	s.Log.Debug("unsupported lobby request", "subtype", subtype, "nested_types", kinds(values))
	return service.Pass, nil
}

// kick is operation 10 [room ID, player, text]: the owner removes a player from its room (187's
// 0x0041ecd0 sends it when a guest drops out of the session). The player leaves as on its own
// operation 8, without a reply of its own. Success is [room ID, player] (reader 0x00376330); a
// request from a session that does not own that room fails with [1, room ID, player]. A player
// already gone counts as kicked. See docs/services/lobby.md.
func (l *Service) kick(s *service.Session, h gs.Header, roomID, name string) (bool, error) {
	st := state(s)
	room := st.hostRoom
	if room == nil || room.IDString() != roomID || storage.Fold(name) == storage.Fold(s.User) {
		s.Log.Info("kick refused", "room", roomID, "player", name)
		return true, s.Reply(h, 0xd1, gs.S("39"), gs.L(gs.S("10"), gs.L(gs.S("1"), gs.S(roomID), gs.S(name))))
	}
	var target *service.Session
	for _, other := range l.sessions {
		if other != s && state(other).joinedRoom == room && storage.Fold(other.User) == storage.Fold(name) {
			target = other
			break
		}
	}
	if target != nil {
		l.departRoom(target, "kicked")
		if l.opts.Members {
			if err := l.lobbySetGroup(target, ""); err != nil {
				return false, err
			}
		}
	}
	s.Log.Info("player kicked", "room", room.ID, "player", name, "present", target != nil)
	return true, s.Reply(h, 0xd1, Success("10", gs.L(gs.S(roomID), gs.S(name)))...)
}

// viewRoom is room as s sees it: the relay's owner view for the room's owner, else room.
func (l *Service) viewRoom(s *service.Session, room *Room) *Room {
	if l.relay == nil || state(s).hostRoom != room {
		return room
	}
	return l.relay.OwnerRoom(room)
}

func closedString(st *sessionState) string {
	if !st.hasClosedRoom {
		return "\x00none"
	}
	return strconv.Itoa(st.closedRoomID)
}

func (l *Service) groupRefresh(s *service.Session, h gs.Header, values []gs.Value) (bool, error) {
	lobby := values[0].Text
	withChildren, resend, err := l.opts.Codec.GroupRefresh(values)
	if err != nil {
		return false, err
	}
	flags, err := l.opts.Codec.GroupRefreshFlags(values)
	if err != nil {
		return false, err
	}
	children := []gs.Value{}
	if withChildren {
		if children, err = l.Children(l.roomParent(lobby)); err != nil {
			return false, err
		}
	}
	parent, err := l.parentRecord(s, lobby, false)
	if err != nil {
		return false, err
	}
	if err := s.Reply(h, 0xd1, gs.S("53"), gs.L(gs.S(lobby), gs.S(flags), parent, gs.L(children...))); err != nil {
		return false, err
	}
	if l.opts.Members && resend {
		// R6 clears its game and member lists after leaving a room; file the
		// known members again so hosted games reappear.
		count := 0
		for _, m := range l.lobbyPeers(lobby, false, s) {
			if !m.Announced {
				continue
			}
			event, err := l.opts.Codec.LobbyMemberEvent(m)
			if err != nil {
				return false, err
			}
			l.lobbySend(s, event)
			count++
		}
		s.Log.Debug("lobby members resent", "lobby", lobby, "members", count)
	}
	s.Log.Debug("lobby group sent", "lobby", lobby, "active_rooms", l.activeCount())
	return true, nil
}

func (l *Service) joinParent(s *service.Session, h gs.Header, values []gs.Value) (bool, error) {
	st := state(s)
	if !st.lobbyLoggedIn {
		return false, errors.New("parent join requires lobby server login")
	}
	result, err := l.opts.Codec.JoinParentLobby(values)
	if err != nil {
		return false, err
	}
	if len(values) == 0 || !values[0].IsString() {
		return false, errors.New("parent join without a lobby ID")
	}
	lobby := values[0].Text
	if l.opts.Members {
		if current := l.Member(s); current != nil && current.Lobby != lobby {
			// Moving to the other lobby type leaves its room first.
			l.departRoom(s, "moved")
			if err := l.lobbyDepart(s); err != nil {
				return false, err
			}
		}
	}
	st.joinedParent = true
	st.parentInfo = nil
	if err := s.Reply(h, 0xd1, Success("23", gs.L(result...))...); err != nil {
		return false, err
	}
	// The parent exists even without hosted games; this is directory
	// membership, not a synthetic room.
	children, err := l.Children(l.roomParent(lobby))
	if err != nil {
		return false, err
	}
	parent, err := l.parentRecord(s, lobby, true)
	if err != nil {
		return false, err
	}
	if err := s.Reply(h, 0xd1, gs.S("53"), gs.L(gs.S(lobby), gs.S("256"), parent, gs.L(children...))); err != nil {
		return false, err
	}
	if l.opts.Members {
		joining := &LobbyMember{Name: s.User, Product: l.rt.Info.Product, Address: s.Peer,
			Send: func(event []gs.Value) { l.lobbySend(s, event) }, Group: lobby, Lobby: lobby}
		l.lobbyJoin(s, joining)
		count := 0
		for _, m := range l.lobbyPeers(lobby, false, s) {
			if !m.Announced {
				continue
			}
			event, err := l.opts.Codec.LobbyMemberEvent(m)
			if err != nil {
				return false, err
			}
			l.lobbySend(s, event)
			count++
		}
		if l.opts.SelfMemberEvent {
			// The joiner's own event, after the existing members, completes the join.
			event, err := l.opts.Codec.LobbyMemberEvent(joining)
			if err != nil {
				return false, err
			}
			l.lobbySend(s, event)
		}
		s.Log.Debug("lobby members sent", "lobby", lobby, "members", count)
	}
	l.parentJoined(s, lobby, len(children))
	return true, nil
}

func (l *Service) createRoom(s *service.Session, h gs.Header, values []gs.Value) (bool, error) {
	st := state(s)
	// The creating connection becomes the room's owner binding.
	if !st.lobbyLoggedIn || !st.joinedParent || st.hostRoom != nil {
		return false, errors.New("room creation requires parent lobby membership")
	}
	owner := storage.Fold(s.User)
	if l.multiLobby() && (len(values) == 0 || !values[0].Is(l.ownLobby(s))) {
		return false, errors.New("room creation names another parent lobby")
	}
	created, err := l.Register(owner, s.Peer, values)
	if err != nil {
		return false, err
	}
	created.OwnerName = s.User
	if l.relay != nil {
		// Before activation: a rejection leaves the room unactivated.
		if err := l.relay.Room(created); err != nil {
			return false, err
		}
	}
	l.Activate(created.ID, owner, s.Peer)
	l.BindHost(created, owner, s.Peer, s)
	st.hostRoom = created
	result, err := l.opts.Codec.LobbyCreateResult(created)
	if err != nil {
		return false, err
	}
	if err := s.Reply(h, 0xd1, Success("12", gs.L(result...))...); err != nil {
		return false, err
	}
	if l.opts.Members {
		// List the game for the other members before announcing its owner.
		lobby := l.ownLobby(s)
		parent, err := l.parentRecord(s, lobby, false)
		if err != nil {
			return false, err
		}
		group, err := l.GroupFields(created)
		if err != nil {
			return false, err
		}
		listing := []gs.Value{gs.S("53"), gs.L(gs.S(lobby), gs.S("256"), parent, gs.L(gs.L(group...)))}
		roomLobby, all := l.roomLobby(created)
		for _, other := range l.lobbyPeers(roomLobby, all, s) {
			other.Send(listing)
		}
		if l.opts.CreatorRoomListing {
			own, err := l.GroupFields(l.viewRoom(s, created))
			if err != nil {
				return false, err
			}
			l.lobbySend(s, []gs.Value{gs.S("53"), gs.L(gs.S(lobby), gs.S("256"), parent, gs.L(gs.L(own...)))})
		}
		if err := l.lobbySetGroup(s, created.IDString()); err != nil {
			return false, err
		}
	}
	s.Log.Info("room created", "room", created.ID, "owner", created.OwnerLabel(), "lobby", created.ParentID,
		"max_players", created.MaxPlayers, "spectators", created.MaxSpectators, "flags", created.Flags,
		"protected", created.Password != "", "host_endpoint", l.opts.Codec.HostEndpoint(created, s.Peer))
	s.Log.Debug("room data", "room", created.ID, "info_bytes", len(created.Info),
		"extra_bytes", len(created.AdditionalInfo))
	return true, nil
}

func (l *Service) roomUpdate(ctx context.Context, s *service.Session, h gs.Header, subtype int, values []gs.Value) (bool, error) {
	room := state(s).hostRoom
	reply, err := l.opts.Codec.RoomUpdate(room, subtype, values)
	if err != nil {
		return false, err
	}
	if l.relay != nil {
		if err := l.relay.Room(room); err != nil {
			return false, err
		}
	}
	if err := s.Reply(h, 0xd1, Success(strconv.Itoa(subtype), gs.L(reply...))...); err != nil {
		return false, err
	}
	s.Log.Debug("room updated", "room", room.ID, "subtype", subtype, "game_port", room.GamePort)
	MarkRound(room, subtype, values, l.rt.Now())
	if l.opts.Members {
		event, err := l.opts.Codec.RoomUpdateEvent(room, subtype)
		if err != nil {
			return false, err
		}
		if event != nil {
			lobby, all := l.roomLobby(room)
			recipients := l.lobbyPeers(lobby, all, nil)
			for _, m := range recipients {
				m.Send(event)
			}
			s.Log.Debug("room info sent", "room", room.ID, "subtype", subtype, "recipients", len(recipients))
		}
	}
	if l.opts.Members && subtype == 17 && l.match != nil {
		if err := l.match.RoundStarted(ctx, s, room, values); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (l *Service) roomNotice(ctx context.Context, s *service.Session, h gs.Header, subtype int, values []gs.Value) (bool, error) {
	st := state(s)
	// activeRoom can discover a removal and record it as the closed room.
	active := st.joinedRoom != nil && l.activeRoom(st.joinedRoom.ID, l.rt.Info.Product) == st.joinedRoom
	if st.hasClosedRoom && stringsEqual(values, strconv.Itoa(st.closedRoomID)) &&
		(!active || st.joinedRoom.ID != st.closedRoomID) {
		// A report queued before the room closed, even after joining another.
		s.Log.Debug("late room report ignored", "subtype", subtype, "room", st.closedRoomID)
		return true, nil
	}
	if active {
		room := st.joinedRoom
		if err := l.opts.Codec.RoomNotice(room, subtype, values); err != nil {
			return false, err
		}
		if subtype == 34 {
			l.gameConnected(s, room)
		}
		if state(s).hostRoom == room {
			MarkRound(room, subtype, values, l.rt.Now())
		}
		if reply := l.opts.Codec.RoomNoticeReply(room, subtype); reply != nil {
			if err := s.Reply(h, 0xd1, reply...); err != nil {
				return false, err
			}
			s.Log.Debug("room report completed", "room", room.ID, "subtype", subtype)
			if l.match != nil {
				if err := l.match.NoticeCompleted(ctx, s, room, subtype); err != nil {
					return false, err
				}
			}
			return true, nil
		}
		s.Log.Debug("room report accepted", "room", room.ID, "subtype", subtype)
		return true, nil
	}
	return false, errors.New("room report without an active room")
}

func (l *Service) joinRoom(s *service.Session, h gs.Header, values []gs.Value) (bool, error) {
	st := state(s)
	id, ok := RoomNumber(values[0])
	if !ok || !isDecimal(values[2].Text) || !isDecimal(values[3].Text) {
		s.Log.Info("room join refused", "reason", "malformed-request")
		return false, nil
	}
	room := l.activeRoom(id, l.rt.Info.Product)
	if room == nil {
		s.Log.Info("room join refused", "room", id, "reason", "room-unavailable")
		return false, nil
	}
	if !equalSecret(values[1].Text, room.Password) {
		// Titles without protected rooms close; Brothers in Arms gets GSFAIL.
		failure := l.opts.Codec.RoomJoinFailure(room, "password")
		if failure == nil {
			s.Log.Info("room join refused", "room", room.ID, "owner", room.OwnerLabel(), "reason", "wrong-password")
			return false, nil
		}
		if err := s.Reply(h, 0xd1, gs.S("39"), gs.L(gs.S("24"), gs.L(failure...))); err != nil {
			return false, err
		}
		s.Log.Info("room join refused", "room", room.ID, "owner", room.OwnerLabel(), "reason", "wrong-password")
		return true, nil
	}
	member := Member{IP: s.Peer, User: storage.Fold(s.User)}
	if !room.CanJoin(member) {
		// Reject before releasing the current room or changing membership.
		failure := l.opts.Codec.RoomJoinFailure(room, "full")
		s.Log.Info("room join refused", "room", room.ID, "owner", room.OwnerLabel(), "reason", "room-full")
		if failure == nil {
			return false, nil
		}
		if err := s.Reply(h, 0xd1, gs.S("39"), gs.L(gs.S("24"), gs.L(failure...))); err != nil {
			return false, err
		}
		return true, nil
	}
	if st.hostRoom != nil && st.hostRoom != room {
		l.UnbindHost(st.hostRoom, s)
		st.hostRoom = nil
	}
	if st.joinedRoom != nil {
		st.joinedRoom.RemoveMember(member)
		if st.joinedRoom != room {
			l.notifyMemberLeft(s, st.joinedRoom)
			l.guestEvent(GuestLeft, s, st.joinedRoom, "moved")
		}
	}
	room.Members[member] = struct{}{}
	previous := st.joinedRoom
	st.joinedRoom = room
	if l.BindHost(room, storage.Fold(s.User), s.Peer, s) {
		st.hostRoom = room
	}
	st.joinEndpointSent = false
	st.hostMemberNotified = false
	if previous != room {
		l.relayMoved(s)
		l.guestEvent(GuestJoined, s, room, "")
	}
	result, err := l.opts.Codec.RoomJoinResult(room)
	if err != nil {
		return false, err
	}
	// XIII expects the room ID in this lobby-success envelope's inner list.
	if err := s.Reply(h, 0xd1, Success("24", gs.L(result...))...); err != nil {
		return false, err
	}
	group, err := l.GroupFields(l.viewRoom(s, room))
	if err != nil {
		return false, err
	}
	roomFrame, err := s.ReplyFrame(h, 0xd1, gs.S("53"), gs.L(gs.S(room.IDString()), gs.S("64"), gs.L(group...)))
	if err != nil {
		return false, err
	}
	selfFirst := l.opts.Members && l.opts.SelfRoomMemberEvent
	if !selfFirst {
		s.Send(roomFrame)
	}
	if l.opts.Members {
		if err := l.lobbySetGroup(s, room.IDString()); err != nil {
			return false, err
		}
		if l.opts.SelfRoomMemberEvent {
			if m := l.Member(s); m != nil {
				// 187 files itself first; its peer callback checks self membership.
				event, err := l.opts.Codec.LobbyMemberEvent(m)
				if err != nil {
					return false, err
				}
				l.lobbySend(s, event)
			}
			// The following room info sets the authoritative count.
			s.Send(roomFrame)
		}
		var present []*LobbyMember
		for _, m := range l.lobbyMembers(s) {
			if m.Announced && m.Group == room.IDString() {
				present = append(present, m)
			}
		}
		sent := 0
		if !l.opts.NoRoomJoinMemberResend {
			for _, m := range present {
				event, err := l.opts.Codec.LobbyMemberEvent(m)
				if err != nil {
					return false, err
				}
				l.lobbySend(s, event)
			}
			sent = len(present)
		}
		s.Log.Debug("room members sent", "room", room.ID, "members", sent)
	}
	s.Log.Info("room joined", "room", room.ID, "owner", room.OwnerLabel(), "players", room.PlayerCount(),
		"max_players", room.MaxPlayers)
	return true, nil
}

func (l *Service) roomPlayerInfo(s *service.Session, h gs.Header, values []gs.Value) (bool, error) {
	st := state(s)
	playerInfo, err := l.opts.Codec.RoomPlayerInfo(values)
	if err != nil {
		return false, err
	}
	room := st.joinedRoom
	if l.activeRoom(room.ID, "") != room {
		s.Log.Info("player info rejected", "room", room.ID, "reason", "room-unavailable")
		return false, nil
	}
	who := Member{IP: s.Peer, User: storage.Fold(s.User)}
	isOwner := who == room.owner()
	var member *LobbyMember
	if l.opts.Members {
		member = l.Member(s)
	}
	hostInfo := values[0].Bytes
	if l.relay != nil && (member != nil || !l.opts.Members) {
		peer, _ := l.relayPeer(s)
		if playerInfo, err = l.relay.Confirm(peer, playerInfo); err != nil {
			return false, err
		}
		hostInfo = playerInfo
	}
	if member != nil {
		if string(member.Info) != string(playerInfo) {
			member.Info = playerInfo
			if err := l.lobbyPublish(s, true); err != nil {
				return false, err
			}
		}
	} else if l.host != nil && !isOwner && !room.Dedicated {
		notified, err := l.host.MemberInfo(room, s.User, s.Peer, hostInfo, !st.hostMemberNotified)
		if err != nil {
			return false, err
		}
		st.hostMemberNotified = st.hostMemberNotified || notified
		s.Log.Debug("member endpoint", "room", room.ID, "host_notified", notified)
	}
	room.MemberInfo[who] = playerInfo
	if err := s.Reply(h, 0xd1, Success("42")...); err != nil {
		return false, err
	}
	// GAME_STARTED (56) completes the join on the guest.
	if !l.opts.NoGameStarted && !st.joinEndpointSent && (!isOwner || !l.opts.NoOwnerGameStarted) {
		started, err := l.opts.Codec.GameStartedFields(room)
		if err != nil {
			return false, err
		}
		if err := s.Reply(h, 0xd1, started...); err != nil {
			return false, err
		}
		st.joinEndpointSent = true
		s.Log.Debug("host endpoint sent", "room", room.ID, "host_ip", room.HostAddress(), "game_port", room.GamePort)
	}
	s.Log.Debug("player info updated", "room", room.ID)
	return true, nil
}

func (l *Service) leave(s *service.Session, h gs.Header, group string) (bool, error) {
	st := state(s)
	// Cleanup can name the parent or reset sentinel, or repeat a leave.
	lobby := l.ownLobby(s)
	allowed := map[string]bool{"0": true, lobby: true}
	if st.joinedRoom != nil {
		allowed[st.joinedRoom.IDString()] = true
	}
	if st.hostRoom != nil {
		// The owner may leave a room it created before its self-join.
		allowed[st.hostRoom.IDString()] = true
	}
	if !allowed[group] && st.hasClosedRoom && group == strconv.Itoa(st.closedRoomID) {
		// A late leave of the closed room is acknowledged; membership stays.
		s.Log.Debug("room leave acknowledged", "group", group, "reason", "closed-room")
		if err := s.Reply(h, 0xd1, Success("8", gs.L(gs.S(group)))...); err != nil {
			return false, err
		}
		return true, nil
	}
	if !allowed[group] {
		s.Log.Debug("room leave ignored", "group", group, "reason", "not-joined")
		return true, nil
	}
	toParent := group == "0" || group == lobby
	if toParent {
		st.joinedParent = false
		st.parentInfo = nil
	}
	if st.joinedRoom != nil {
		st.joinedRoom.RemoveMember(Member{IP: s.Peer, User: storage.Fold(s.User)})
		l.notifyMemberLeft(s, st.joinedRoom)
		l.guestEvent(GuestLeft, s, st.joinedRoom, "left")
	}
	st.hostMemberNotified = false
	if err := s.Reply(h, 0xd1, Success("8", gs.L(gs.S(group)))...); err != nil {
		return false, err
	}
	if l.opts.Members {
		var err error
		if toParent {
			err = l.lobbyDepart(s)
		} else {
			err = l.lobbySetGroup(s, "")
		}
		if err != nil {
			return false, err
		}
	}
	s.Log.Debug("lobby leave accepted", "group", group)
	if st.joinedRoom != nil {
		s.Log.Info("room left", "room", st.joinedRoom.ID, "owner", st.joinedRoom.OwnerLabel(), "reason", "left")
		st.closedRoomID, st.hasClosedRoom = st.joinedRoom.ID, true
		st.joinedRoom = nil
		l.relayMoved(s)
	}
	if st.hostRoom != nil {
		removed := l.UnbindHost(st.hostRoom, s)
		s.Log.Debug("owner left room", "room", st.hostRoom.ID, "removed", removed)
		st.hostRoom = nil
	}
	if toParent {
		l.parentLeft(s, "left")
	}
	return true, nil
}

// departRoom drops s from its joined and hosted rooms without lobby pushes; the caller moves
// or removes its parent-lobby member.
func (l *Service) departRoom(s *service.Session, reason string) {
	st := state(s)
	if room := st.joinedRoom; room != nil {
		room.RemoveMember(Member{IP: s.Peer, User: storage.Fold(s.User)})
		l.notifyMemberLeft(s, room)
		l.guestEvent(GuestLeft, s, room, reason)
		s.Log.Info("room left", "room", room.ID, "owner", room.OwnerLabel(), "reason", reason)
		st.closedRoomID, st.hasClosedRoom = room.ID, true
		st.joinedRoom = nil
		l.relayMoved(s)
	}
	st.hostMemberNotified = false
	if st.hostRoom != nil {
		removed := l.UnbindHost(st.hostRoom, s)
		s.Log.Debug("owner left room", "room", st.hostRoom.ID, "removed", removed)
		st.hostRoom = nil
	}
}
