package lobby

import (
	"context"
	"errors"
	"strconv"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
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
	s.Log.Info("lobby request", "game", info.Slug, "peer", s.PeerAddr, "subtype", subtype, "nested_types", kinds(values))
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
		s.Log.Info("discovery login response and experimental parent lobby sent", "peer", s.PeerAddr)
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
		s.Log.Info("product room catalog sent", "game", info.Slug, "peer", s.PeerAddr, "rooms", len(children))
		return service.Keep, nil

	case subtype == 3 && len(values) >= 1 && values[0].Is("1"):
		l.handoffs.GrantDefault(s.Peer, s.User)
		if err := send(Success("3", gs.L(gs.S("1"), gs.S(l.rt.WaitHost), gs.S(strconv.Itoa(l.rt.WaitPort))))...); err != nil {
			return service.Close, err
		}
		s.Log.Info("lobby server address sent", "peer", s.PeerAddr)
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
		s.Log.Info("friend location sent", "game", info.Slug, "peer", s.PeerAddr, "friend", listed, "locations", len(locations))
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
		if l.relay != nil && member != nil {
			if playerInfo, err = l.relay.Confirm(member, playerInfo); err != nil {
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
		s.Log.Info("parent player data updated", "game", info.Slug, "peer", s.PeerAddr, "bytes", len(playerInfo),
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
				s.Log.Info("additional room info unavailable", "peer", s.PeerAddr)
				return service.Keep, nil
			}
			if err := send(Success("46", gs.L(gs.S(room.IDString()), gs.B(room.AdditionalInfo)))...); err != nil {
				return service.Close, err
			}
			s.Log.Info("additional room info sent", "peer", s.PeerAddr, "room", room.ID)
			return service.Keep, nil
		}
	}
	closed := closedString(st)
	if (subtype == 34 || subtype == 70) && l.opts.IgnoreLateGameReports && st.lobbyLoggedIn && st.hasClosedRoom &&
		(st.joinedRoom == nil || st.joinedRoom.ID != st.closedRoomID) && stringsEqual(values, closed) {
		// A queued report raced dedicated-server removal; it grants nothing and has no ACK.
		s.Log.Info("late game report ignored; sign-in retained", "game", info.Slug, "peer", s.PeerAddr, "subtype", subtype, "room", st.closedRoomID)
		return service.Keep, nil
	}
	if subtype == 34 && st.joinedRoom != nil {
		connected := st.joinedRoom
		if l.activeRoom(connected.ID, info.Product) != connected {
			// activeRoom can discover expiry and run roomRemoved synchronously.
			if l.opts.IgnoreLateGameReports && st.lobbyLoggedIn && stringsEqual(values, connected.IDString()) &&
				st.hasClosedRoom && st.closedRoomID == connected.ID {
				s.Log.Info("game-connected report raced worker expiry; sign-in retained", "peer", s.PeerAddr)
				return service.Keep, nil
			}
			return service.Close, errors.New("game-connected worker unavailable")
		}
		if err := l.opts.Codec.GameConnected(connected, values); err != nil {
			return service.Close, err
		}
		s.Log.Info("game connection reported; GS session retained", "game", info.Slug, "peer", s.PeerAddr, "room", connected.ID)
		return service.Keep, nil
	}
	if subtype == 70 && st.joinedRoom != nil {
		if err := l.opts.Codec.GameTransition(st.joinedRoom, values); err != nil {
			return service.Close, err
		}
		s.Log.Info("game transition reported; GS session retained", "game", info.Slug, "peer", s.PeerAddr, "room", st.joinedRoom.ID)
		return service.Keep, nil
	}
	if subtype == 42 && st.joinedRoom != nil && len(values) == 1 && values[0].IsBinary() && len(values[0].Bytes) <= 16384 {
		return keep(l.roomPlayerInfo(s, h, values))
	}
	if subtype == 8 && len(values) == 1 && values[0].IsString() {
		return keep(l.leave(s, h, values[0].Text))
	}
	s.Log.Info("unsupported lobby request", "peer", s.PeerAddr, "subtype", subtype, "nested_types", kinds(values))
	return service.Pass, nil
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
		s.Log.Info("lobby members resent", "game", l.rt.Info.Slug, "peer", s.PeerAddr, "members", count)
	}
	s.Log.Info("lobby group sent", "peer", s.PeerAddr, "active_rooms", l.activeCount())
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
			// Moving to the other lobby type.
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
		s.Log.Info("lobby members sent", "game", l.rt.Info.Slug, "peer", s.PeerAddr, "members", count)
	}
	s.Log.Info("parent lobby join accepted", "game", l.rt.Info.Slug, "peer", s.PeerAddr, "active_rooms", len(children))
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
			l.lobbySend(s, listing)
		}
		if err := l.lobbySetGroup(s, created.IDString()); err != nil {
			return false, err
		}
	}
	s.Log.Info("lobby room created", "game", l.rt.Info.Slug, "peer", s.PeerAddr, "room", created.ID,
		"max_players", created.MaxPlayers, "spectators", created.MaxSpectators, "flags", created.Flags,
		"info_bytes", len(created.Info), "extra_bytes", len(created.AdditionalInfo),
		"host_endpoint", l.opts.Codec.HostEndpoint(created, s.Peer))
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
	s.Log.Info("room update accepted", "game", l.rt.Info.Slug, "peer", s.PeerAddr, "room", room.ID, "subtype", subtype, "game_port", room.GamePort)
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
			s.Log.Info("room info sent", "game", l.rt.Info.Slug, "peer", s.PeerAddr, "room", room.ID, "subtype", subtype, "recipients", len(recipients))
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
	if st.joinedRoom != nil && l.activeRoom(st.joinedRoom.ID, l.rt.Info.Product) == st.joinedRoom {
		room := st.joinedRoom
		if err := l.opts.Codec.RoomNotice(room, subtype, values); err != nil {
			return false, err
		}
		if reply := l.opts.Codec.RoomNoticeReply(room, subtype); reply != nil {
			if err := s.Reply(h, 0xd1, reply...); err != nil {
				return false, err
			}
			s.Log.Info("room report completed", "game", l.rt.Info.Slug, "peer", s.PeerAddr, "room", room.ID, "subtype", subtype)
			if l.match != nil {
				if err := l.match.NoticeCompleted(ctx, s, room, subtype); err != nil {
					return false, err
				}
			}
			return true, nil
		}
		s.Log.Info("room report accepted; no completion", "game", l.rt.Info.Slug, "peer", s.PeerAddr, "room", room.ID, "subtype", subtype)
		return true, nil
	}
	if st.hasClosedRoom && stringsEqual(values, strconv.Itoa(st.closedRoomID)) {
		// A report queued before the room closed.
		s.Log.Info("late room report ignored", "game", l.rt.Info.Slug, "peer", s.PeerAddr, "subtype", subtype, "room", st.closedRoomID)
		return true, nil
	}
	return false, errors.New("room report without an active room")
}

func (l *Service) joinRoom(s *service.Session, h gs.Header, values []gs.Value) (bool, error) {
	st := state(s)
	id, ok := RoomNumber(values[0])
	if !ok || !isDecimal(values[2].Text) || !isDecimal(values[3].Text) {
		s.Log.Info("unsupported room join request", "peer", s.PeerAddr)
		return false, nil
	}
	room := l.activeRoom(id, l.rt.Info.Product)
	if room == nil {
		s.Log.Info("room join rejected: room unavailable", "peer", s.PeerAddr)
		return false, nil
	}
	if !equalSecret(values[1].Text, room.Password) {
		// Titles without protected rooms close; Brothers in Arms gets GSFAIL.
		failure := l.opts.Codec.RoomJoinFailure(room, "password")
		if failure == nil {
			s.Log.Info("unsupported room join request", "peer", s.PeerAddr)
			return false, nil
		}
		if err := s.Reply(h, 0xd1, gs.S("39"), gs.L(gs.S("24"), gs.L(failure...))); err != nil {
			return false, err
		}
		s.Log.Info("room join refused", "game", l.rt.Info.Slug, "peer", s.PeerAddr, "room", room.ID, "reason", "password")
		return true, nil
	}
	member := Member{IP: s.Peer, User: storage.Fold(s.User)}
	if !room.CanJoin(member) {
		// Reject before releasing the current room or changing membership.
		failure := l.opts.Codec.RoomJoinFailure(room, "full")
		s.Log.Info("room join refused", "game", l.rt.Info.Slug, "peer", s.PeerAddr, "room", room.ID, "reason", "full")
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
	}
	room.Members[member] = struct{}{}
	st.joinedRoom = room
	if l.BindHost(room, storage.Fold(s.User), s.Peer, s) {
		st.hostRoom = room
	}
	st.joinEndpointSent = false
	st.hostMemberNotified = false
	result, err := l.opts.Codec.RoomJoinResult(room)
	if err != nil {
		return false, err
	}
	// XIII expects the room ID in this lobby-success envelope's inner list.
	if err := s.Reply(h, 0xd1, Success("24", gs.L(result...))...); err != nil {
		return false, err
	}
	group, err := l.GroupFields(room)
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
		s.Log.Info("room members sent", "game", l.rt.Info.Slug, "peer", s.PeerAddr, "room", room.ID, "members", sent)
	}
	s.Log.Info("experimental room join accepted", "peer", s.PeerAddr, "room", room.ID)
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
		s.Log.Info("player info rejected: host room unavailable", "peer", s.PeerAddr)
		return false, nil
	}
	who := Member{IP: s.Peer, User: storage.Fold(s.User)}
	isOwner := who == room.owner()
	var member *LobbyMember
	if l.opts.Members {
		member = l.Member(s)
	}
	if member != nil {
		if l.relay != nil {
			if playerInfo, err = l.relay.Confirm(member, playerInfo); err != nil {
				return false, err
			}
		}
		if string(member.Info) != string(playerInfo) {
			member.Info = playerInfo
			if err := l.lobbyPublish(s, true); err != nil {
				return false, err
			}
		}
	} else if l.host != nil && !isOwner && !room.Dedicated {
		notified, err := l.host.MemberInfo(room, s.User, s.Peer, values[0].Bytes, !st.hostMemberNotified)
		if err != nil {
			return false, err
		}
		st.hostMemberNotified = st.hostMemberNotified || notified
		s.Log.Info("member endpoint", "peer", s.PeerAddr, "host_notified", notified)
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
		s.Log.Info("host endpoint sent", "peer", s.PeerAddr, "room", room.ID, "host", room.PeerIP, "port", room.GamePort)
	}
	s.Log.Info("player info updated", "peer", s.PeerAddr, "room", room.ID)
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
	if st.hasClosedRoom {
		allowed[strconv.Itoa(st.closedRoomID)] = true
	}
	if st.hostRoom != nil {
		// The owner may leave a room it created before its self-join.
		allowed[st.hostRoom.IDString()] = true
	}
	if !allowed[group] {
		s.Log.Info("room leave ignored: group not associated with this session", "peer", s.PeerAddr)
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
	s.Log.Info("room leave accepted; sign-in session retained", "peer", s.PeerAddr, "group", group)
	if st.joinedRoom != nil {
		st.closedRoomID, st.hasClosedRoom = st.joinedRoom.ID, true
	}
	st.joinedRoom = nil
	if st.hostRoom != nil {
		removed := l.UnbindHost(st.hostRoom, s)
		s.Log.Info("owner left room", "peer", s.PeerAddr, "room", st.hostRoom.ID, "removed", removed)
		st.hostRoom = nil
	}
	return true, nil
}
