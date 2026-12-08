package lobby

import (
	"context"
	"crypto/rand"
	"errors"
	"strconv"
	"unicode/utf8"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/rooms"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

var cryptoRand = rand.Reader

func decodeRune(b []byte) (rune, int) {
	r, size := utf8.DecodeRune(b)
	if r == utf8.RuneError && size <= 1 {
		return -1, 1
	}
	return r, size
}

func success(subtype string, values ...gs.Value) []gs.Value {
	return []gs.Value{gs.S("38"), gs.L(append([]gs.Value{gs.S(subtype)}, values...)...)}
}

// lobbyRequest handles 0xd1 lobby operations.
func (s *session) lobbyRequest(ctx context.Context, h gs.Header, fields []gs.Value) (bool, error) {
	subtype, _ := strconv.Atoi(fields[0].Text)
	values := fields[1].Items
	s.log.Info("lobby request", "game", s.info.Slug, "peer", s.peerAddr, "subtype", subtype, "nested_types", kinds(values))
	var err error
	switch {
	case subtype == 21 || subtype == 3 || subtype == 9 || subtype == 8 || subtype == 23 ||
		(subtype == 42 && s.joinedParent && s.joinedRoom == nil):
		err = s.requireDiscovery()
	default:
		err = s.requireRooms()
	}
	if err != nil {
		return false, err
	}
	send := func(fields ...gs.Value) error { return s.reply(h, 0xd1, fields...) }

	switch {
	case subtype == 21:
		if err := s.profile.DiscoveryLogin(values); err != nil {
			return false, err
		}
		if err := send(gs.S("38"), gs.L(gs.S("21"))); err != nil {
			return false, err
		}
		var records []gs.Value
		for _, lobby := range s.profile.LobbyIDs() {
			record, err := s.parentRecord(lobby, false)
			if err != nil {
				return false, err
			}
			records = append(records, record)
		}
		if err := send(gs.S("53"), gs.L(gs.S("1"), gs.S("256"), gs.L(gs.S("0")), gs.L(records...))); err != nil {
			return false, err
		}
		s.log.Info("discovery login response and experimental parent lobby sent", "peer", s.peerAddr)
		return true, nil

	case subtype == 109 && s.info.ProductRoomCatalog:
		if err := s.profile.RoomCatalog(values); err != nil {
			return false, err
		}
		// 187 clears its folder list first: re-add the parent before its games.
		parent, err := s.parentRecord("1", false)
		if err != nil {
			return false, err
		}
		children, err := s.reg.Children(s.info.Product, "")
		if err != nil {
			return false, err
		}
		records := append([]gs.Value{parent}, children...)
		if err := send(gs.S("53"), gs.L(gs.S("1"), gs.S("256"), gs.L(gs.S("0")), gs.L(records...))); err != nil {
			return false, err
		}
		s.log.Info("product room catalog sent", "game", s.info.Slug, "peer", s.peerAddr, "rooms", len(children))
		return true, nil

	case subtype == 3 && len(values) >= 1 && values[0].Is("1"):
		s.st.Pending[rooms.Key{IP: s.peer, User: storage.Fold(s.waitUser)}] = s.now().Add(rooms.HandoffDuration)
		if err := send(success("3", gs.L(gs.S("1"), gs.S(s.cfg.WaitHost), gs.S(strconv.Itoa(s.cfg.WaitPort))))...); err != nil {
			return false, err
		}
		s.log.Info("lobby server address sent", "peer", s.peerAddr)
		return true, nil

	case subtype == 9 && len(values) >= 1 && values[0].IsString() && contains(s.profile.LobbyIDs(), values[0].Text):
		return s.groupRefresh(h, values)

	case subtype == 106 && s.info.FriendJoining && len(values) == 1 && values[0].IsString() &&
		len(values[0].Text) > 0 && len(values[0].Text) <= 32:
		target := values[0].Text
		friends := s.reg.FriendLists[storage.Fold(s.waitUser)]
		_, listed := friends[storage.Fold(target)]
		var locations []gs.Value
		if listed {
			for _, m := range s.reg.LobbyMembers(s.info.Product, nil) {
				if storage.Fold(m.Name) == storage.Fold(target) {
					if locations, err = s.profile.FriendLocation(m); err != nil {
						return false, err
					}
					break
				}
			}
		}
		if err := send(gs.S("106"), gs.L(append([]gs.Value{gs.S(target)}, locations...)...)); err != nil {
			return false, err
		}
		s.log.Info("friend location sent", "game", s.info.Slug, "peer", s.peerAddr, "friend", listed, "locations", len(locations))
		return true, nil

	case subtype == 23:
		return s.joinParent(h, values)

	case subtype == 42 && s.joinedParent && s.joinedRoom == nil:
		info, err := s.profile.ParentPlayerInfo(values)
		if err != nil {
			return false, err
		}
		var member *game.LobbyMember
		if s.info.LobbyMembers {
			member = s.reg.LobbyMember(s)
		}
		if s.cfg.Relay != nil && member != nil {
			if info, err = s.cfg.Relay.Confirm(member, info); err != nil {
				return false, err
			}
		}
		s.parentInfo = info
		if err := send(success("42")...); err != nil {
			return false, err
		}
		if member != nil {
			wasAnnounced := member.Announced
			member.Info = info
			member.Announced = true
			if err := s.lobbyPublish(wasAnnounced); err != nil {
				return false, err
			}
		}
		s.log.Info("parent player data updated", "game", s.info.Slug, "peer", s.peerAddr, "bytes", len(info),
			"endpoint", s.profile.PlayerEndpoint(info, s.peer))
		return true, nil

	case subtype == 12 && s.info.LobbyCreate:
		return s.createRoom(h, values)

	case s.info.LobbyMembers && subtype == 30 && len(values) > 0 && values[0].IsString():
		if _, ok := game.RoomNumber(values[0]); ok {
			return s.matchResults(ctx, h, values)
		}

	}

	if s.info.LobbyCreate && s.hostRoom != nil && (subtype == 15 || subtype == 17 || subtype == 30 || subtype == 31 || subtype == 33) {
		return s.roomUpdate(h, subtype, values)
	}
	if s.info.LobbyCreate && s.info.IsRoomNotice(subtype) {
		return s.roomNotice(ctx, h, subtype, values)
	}
	if subtype == 24 && len(values) == 5 && game.AllStrings(values) {
		return s.joinRoom(h, values)
	}
	if subtype == 46 && len(values) == 1 && values[0].IsString() {
		if id, ok := game.RoomNumber(values[0]); ok {
			room := s.reg.ActiveRoom(id, s.info.Product)
			if room == nil {
				s.log.Info("additional room info unavailable", "peer", s.peerAddr)
				return true, nil
			}
			if err := send(success("46", gs.L(gs.S(room.IDString()), gs.B(room.AdditionalInfo)))...); err != nil {
				return false, err
			}
			s.log.Info("additional room info sent", "peer", s.peerAddr, "room", room.ID)
			return true, nil
		}
	}
	closed := s.closedString()
	if (subtype == 34 || subtype == 70) && s.info.Slug == "gr2" && s.lobbyLoggedIn && s.hasClosedRoom &&
		(s.joinedRoom == nil || s.joinedRoom.ID != s.closedRoomID) && game.StringsEqual(values, closed) {
		// A queued report raced worker removal; it grants nothing and has no ACK.
		s.log.Info("late game report ignored; sign-in retained", "game", s.info.Slug, "peer", s.peerAddr, "subtype", subtype, "room", s.closedRoomID)
		return true, nil
	}
	if subtype == 34 && s.joinedRoom != nil {
		connected := s.joinedRoom
		if s.reg.ActiveRoom(connected.ID, s.info.Product) != connected {
			// ActiveRoom can discover expiry and run roomRemoved synchronously.
			if s.info.Slug == "gr2" && s.lobbyLoggedIn && game.StringsEqual(values, connected.IDString()) &&
				s.hasClosedRoom && s.closedRoomID == connected.ID {
				s.log.Info("game-connected report raced worker expiry; sign-in retained", "peer", s.peerAddr)
				return true, nil
			}
			return false, errors.New("game-connected worker unavailable")
		}
		if err := s.profile.GameConnected(connected, values); err != nil {
			return false, err
		}
		s.log.Info("game connection reported; GS session retained", "game", s.info.Slug, "peer", s.peerAddr, "room", connected.ID)
		return true, nil
	}
	if subtype == 70 && s.joinedRoom != nil {
		if err := s.profile.GameTransition(s.joinedRoom, values); err != nil {
			return false, err
		}
		s.log.Info("game transition reported; GS session retained", "game", s.info.Slug, "peer", s.peerAddr, "room", s.joinedRoom.ID)
		return true, nil
	}
	if subtype == 42 && s.joinedRoom != nil && len(values) == 1 && values[0].IsBinary() && len(values[0].Bytes) <= 16384 {
		return s.roomPlayerInfo(h, values)
	}
	if subtype == 8 && len(values) == 1 && values[0].IsString() {
		return s.leave(h, values[0].Text)
	}
	s.log.Info("unsupported lobby request", "peer", s.peerAddr, "subtype", subtype, "nested_types", kinds(values))
	return false, nil
}

func contains(list []string, v string) bool {
	for _, item := range list {
		if item == v {
			return true
		}
	}
	return false
}

func (s *session) closedString() string {
	if !s.hasClosedRoom {
		return "\x00none"
	}
	return strconv.Itoa(s.closedRoomID)
}

func (s *session) groupRefresh(h gs.Header, values []gs.Value) (bool, error) {
	lobby := values[0].Text
	withChildren, resend, err := s.profile.GroupRefresh(values)
	if err != nil {
		return false, err
	}
	flags, err := s.profile.GroupRefreshFlags(values)
	if err != nil {
		return false, err
	}
	children := []gs.Value{}
	if withChildren {
		var err error
		if children, err = s.reg.Children(s.info.Product, s.roomParent(lobby)); err != nil {
			return false, err
		}
	}
	parent, err := s.parentRecord(lobby, false)
	if err != nil {
		return false, err
	}
	if err := s.reply(h, 0xd1, gs.S("53"), gs.L(gs.S(lobby), gs.S(flags), parent, gs.L(children...))); err != nil {
		return false, err
	}
	if s.info.LobbyMembers && resend {
		// R6 clears its game and member lists after leaving a room; file the
		// known members again so hosted games reappear.
		count := 0
		for _, m := range s.lobbyPeers(lobby, false, s) {
			if !m.Announced {
				continue
			}
			event, err := s.profile.LobbyMemberEvent(m)
			if err != nil {
				return false, err
			}
			s.lobbySend(event)
			count++
		}
		s.log.Info("lobby members resent", "game", s.info.Slug, "peer", s.peerAddr, "members", count)
	}
	s.log.Info("lobby group sent", "peer", s.peerAddr, "active_rooms", s.reg.ActiveCount(s.info.Product))
	return true, nil
}

func (s *session) joinParent(h gs.Header, values []gs.Value) (bool, error) {
	if !s.lobbyLoggedIn {
		return false, errors.New("parent join requires lobby server login")
	}
	result, err := s.profile.JoinParentLobby(values)
	if err != nil {
		return false, err
	}
	if len(values) == 0 || !values[0].IsString() {
		return false, errors.New("parent join without a lobby ID")
	}
	lobby := values[0].Text
	if s.info.LobbyMembers {
		if current := s.reg.LobbyMember(s); current != nil && current.Lobby != lobby {
			// Moving to the other lobby type.
			if err := s.lobbyDepart(); err != nil {
				return false, err
			}
		}
	}
	s.joinedParent = true
	s.parentInfo = nil
	if err := s.reply(h, 0xd1, success("23", gs.L(result...))...); err != nil {
		return false, err
	}
	// The parent exists even without hosted games; this is directory
	// membership, not a synthetic room.
	children, err := s.reg.Children(s.info.Product, s.roomParent(lobby))
	if err != nil {
		return false, err
	}
	parent, err := s.parentRecord(lobby, true)
	if err != nil {
		return false, err
	}
	if err := s.reply(h, 0xd1, gs.S("53"), gs.L(gs.S(lobby), gs.S("256"), parent, gs.L(children...))); err != nil {
		return false, err
	}
	if s.info.LobbyMembers {
		joining := &game.LobbyMember{Name: s.waitUser, Product: s.info.Product, Address: s.peer, Send: s.lobbySend,
			Group: lobby, Lobby: lobby}
		s.reg.LobbyJoin(s, joining)
		count := 0
		for _, m := range s.lobbyPeers(lobby, false, s) {
			if !m.Announced {
				continue
			}
			event, err := s.profile.LobbyMemberEvent(m)
			if err != nil {
				return false, err
			}
			s.lobbySend(event)
			count++
		}
		if s.info.SelfMemberEvent {
			// The joiner's own event, after the existing members, completes the join.
			event, err := s.profile.LobbyMemberEvent(joining)
			if err != nil {
				return false, err
			}
			s.lobbySend(event)
		}
		s.log.Info("lobby members sent", "game", s.info.Slug, "peer", s.peerAddr, "members", count)
	}
	s.log.Info("parent lobby join accepted", "game", s.info.Slug, "peer", s.peerAddr, "active_rooms", len(children))
	return true, nil
}

func (s *session) createRoom(h gs.Header, values []gs.Value) (bool, error) {
	// The creating connection becomes the room's owner binding.
	if !s.lobbyLoggedIn || !s.joinedParent || s.hostRoom != nil {
		return false, errors.New("room creation requires parent lobby membership")
	}
	owner := storage.Fold(s.waitUser)
	if s.multiLobby() && (len(values) == 0 || !values[0].Is(s.ownLobby())) {
		return false, errors.New("room creation names another parent lobby")
	}
	created, err := s.reg.Register(owner, s.peer, values, s.profile)
	if err != nil {
		return false, err
	}
	created.OwnerName = s.waitUser
	if s.cfg.Relay != nil {
		// Before activation: a rejection leaves the room unactivated.
		if err := s.cfg.Relay.Room(created); err != nil {
			return false, err
		}
	}
	s.reg.Activate(created.ID, owner, s.peer, s.info.Product)
	s.reg.BindHost(created, owner, s.peer, s)
	s.hostRoom = created
	result, err := s.profile.LobbyCreateResult(created)
	if err != nil {
		return false, err
	}
	if err := s.reply(h, 0xd1, success("12", gs.L(result...))...); err != nil {
		return false, err
	}
	if s.info.LobbyMembers {
		// List the game for the other members before announcing its owner.
		lobby := s.ownLobby()
		parent, err := s.parentRecord(lobby, false)
		if err != nil {
			return false, err
		}
		group, err := created.GroupFields()
		if err != nil {
			return false, err
		}
		listing := []gs.Value{gs.S("53"), gs.L(gs.S(lobby), gs.S("256"), parent, gs.L(gs.L(group...)))}
		roomLobby, all := s.roomLobby(created)
		for _, other := range s.lobbyPeers(roomLobby, all, s) {
			other.Send(listing)
		}
		if s.info.CreatorRoomListing {
			s.lobbySend(listing)
		}
		if err := s.lobbySetGroup(created.IDString()); err != nil {
			return false, err
		}
	}
	s.log.Info("lobby room created", "game", s.info.Slug, "peer", s.peerAddr, "room", created.ID,
		"max_players", created.MaxPlayers, "spectators", created.MaxSpectators, "flags", created.Flags,
		"info_bytes", len(created.Info), "extra_bytes", len(created.AdditionalInfo),
		"host_endpoint", s.profile.HostEndpoint(created, s.peer))
	return true, nil
}

func (s *session) matchResults(ctx context.Context, h gs.Header, values []gs.Value) (bool, error) {
	matchID := values[0].Text
	ack := success("30", gs.L(gs.S(matchID)))
	if s.hostRoom == nil {
		// Only the room's owner reports results.
		s.log.Info("match results ignored", "game", s.info.Slug, "peer", s.peerAddr, "reason", "not-room-owner")
		return true, nil
	}
	active, hasActive := s.reg.RoomMatches[s.hostRoom.ID]
	if !hasActive || matchID != active {
		if err := s.reply(h, 0xd1, ack...); err != nil {
			return false, err
		}
		s.log.Info("match results ignored", "game", s.info.Slug, "peer", s.peerAddr, "room", s.hostRoom.ID, "reason", "not-active-match")
		return true, nil
	}
	current := s.hostRoom
	mode := s.reg.MatchMode(matchID)
	ladder := s.profile.MatchLadder()
	members := s.inRoom(current.ID)
	// Only players in this room since the match started can be rated.
	players := s.reg.MatchPlayers[matchID]
	if players == nil {
		players = map[string]bool{}
		s.reg.MatchPlayers[matchID] = players
	}
	for _, m := range members {
		players[storage.Fold(m.Name)] = true
	}
	var entries []gs.Value
	for _, entry := range values[min(2, len(values)):] {
		if entry.IsList() && len(entry.Items) > 0 && entry.Items[0].IsString() && !players[storage.Fold(entry.Items[0].Text)] {
			continue
		}
		entries = append(entries, entry)
	}
	dropped := len(values[min(2, len(values)):]) - len(entries)
	var changes any
	var event []gs.Value
	err := func() error {
		if ladder != nil {
			if err := s.unlocked(ctx, func(ctx context.Context) error {
				var err error
				changes, err = ladder.Provisional(ctx, entries, mode)
				return err
			}); err != nil {
				return err
			}
		}
		var err error
		event, err = s.profile.MatchResultsEvent(matchID, entries, mode, changes)
		return err
	}()
	if err != nil {
		// Unsupported or out-of-range results are acknowledged but not kept;
		// the room stays open.
		if err := s.reply(h, 0xd1, ack...); err != nil {
			return false, err
		}
		s.log.Info("match results rejected", "game", s.info.Slug, "peer", s.peerAddr, "room", current.ID,
			"reason", err.Error(), "shape", shapes(values[1:], 64))
		return true, nil
	}
	if ladder != nil {
		s.reg.SetMatchResult(matchID, rooms.MatchResult{RoomID: current.ID, Entries: entries})
	}
	if err := s.reply(h, 0xd1, ack...); err != nil {
		return false, err
	}
	if event != nil {
		for _, m := range members {
			m.Send(event)
		}
	}
	s.log.Info("match results received", "game", s.info.Slug, "peer", s.peerAddr, "match", matchID, "room", current.ID,
		"recipients", len(members), "dropped_non_members", dropped, "shape", shapes(values[1:], 64))
	return true, nil
}

func (s *session) roomUpdate(h gs.Header, subtype int, values []gs.Value) (bool, error) {
	room := s.hostRoom
	reply, err := s.profile.RoomUpdate(room, subtype, values)
	if err != nil {
		return false, err
	}
	if s.cfg.Relay != nil {
		if err := s.cfg.Relay.Room(room); err != nil {
			return false, err
		}
	}
	if err := s.reply(h, 0xd1, success(strconv.Itoa(subtype), gs.L(reply...))...); err != nil {
		return false, err
	}
	s.log.Info("room update accepted", "game", s.info.Slug, "peer", s.peerAddr, "room", room.ID, "subtype", subtype, "game_port", room.GamePort)
	if s.info.LobbyMembers {
		event, err := s.profile.RoomUpdateEvent(room, subtype)
		if err != nil {
			return false, err
		}
		if event != nil {
			lobby, all := s.roomLobby(room)
			recipients := s.lobbyPeers(lobby, all, nil)
			for _, m := range recipients {
				m.Send(event)
			}
			s.log.Info("room info sent", "game", s.info.Slug, "peer", s.peerAddr, "room", room.ID, "subtype", subtype, "recipients", len(recipients))
		}
	}
	if s.info.LobbyMembers && subtype == 17 {
		// A new round drops the unfinished one's results.
		s.reg.ForgetMatch(room.ID)
		var mode gs.Value
		hasMode := len(values) > 1
		if hasMode {
			mode = values[1]
		}
		matchID := s.reg.NextMatchID(mode, hasMode)
		key := strconv.Itoa(matchID)
		s.reg.RoomMatches[room.ID] = key
		players := map[string]bool{}
		for _, m := range s.inRoom(room.ID) {
			players[storage.Fold(m.Name)] = true
		}
		s.reg.MatchPlayers[key] = players
		event, err := s.profile.MatchStartedEvent(room, matchID)
		if err != nil {
			return false, err
		}
		members := s.inRoom(room.ID)
		for _, m := range members {
			m.Send(event)
		}
		s.log.Info("match start sent", "game", s.info.Slug, "peer", s.peerAddr, "room", room.ID, "match", matchID,
			"state", valueShape(mode, 0, 16), "recipients", len(members))
	}
	return true, nil
}

func (s *session) roomNotice(ctx context.Context, h gs.Header, subtype int, values []gs.Value) (bool, error) {
	if s.joinedRoom != nil && s.reg.ActiveRoom(s.joinedRoom.ID, s.info.Product) == s.joinedRoom {
		room := s.joinedRoom
		if err := s.profile.RoomNotice(room, subtype, values); err != nil {
			return false, err
		}
		if reply := s.profile.RoomNoticeReply(room, subtype); reply != nil {
			if err := s.reply(h, 0xd1, reply...); err != nil {
				return false, err
			}
			s.log.Info("room report completed", "game", s.info.Slug, "peer", s.peerAddr, "room", room.ID, "subtype", subtype)
			if ladder := s.profile.MatchLadder(); subtype == 45 && ladder != nil && s.hostRoom == room {
				if err := s.recordMatch(ctx, ladder, room); err != nil {
					return false, err
				}
			}
			return true, nil
		}
		s.log.Info("room report accepted; no completion", "game", s.info.Slug, "peer", s.peerAddr, "room", room.ID, "subtype", subtype)
		return true, nil
	}
	if s.hasClosedRoom && game.StringsEqual(values, strconv.Itoa(s.closedRoomID)) {
		// A report queued before the room closed.
		s.log.Info("late room report ignored", "game", s.info.Slug, "peer", s.peerAddr, "subtype", subtype, "room", s.closedRoomID)
		return true, nil
	}
	return false, errors.New("room report without an active room")
}

func (s *session) joinRoom(h gs.Header, values []gs.Value) (bool, error) {
	id, ok := game.RoomNumber(values[0])
	if !ok || !game.IsDecimal(values[2].Text) || !game.IsDecimal(values[3].Text) {
		s.log.Info("unsupported room join request", "peer", s.peerAddr)
		return false, nil
	}
	room := s.reg.ActiveRoom(id, s.info.Product)
	if room == nil {
		s.log.Info("room join rejected: room unavailable", "peer", s.peerAddr)
		return false, nil
	}
	if !equalSecret(values[1].Text, room.Password) {
		// Titles without protected rooms close; Brothers in Arms gets GSFAIL.
		failure := s.profile.RoomJoinFailure(room, "password")
		if failure == nil {
			s.log.Info("unsupported room join request", "peer", s.peerAddr)
			return false, nil
		}
		if err := s.reply(h, 0xd1, gs.S("39"), gs.L(gs.S("24"), gs.L(failure...))); err != nil {
			return false, err
		}
		s.log.Info("room join refused", "game", s.info.Slug, "peer", s.peerAddr, "room", room.ID, "reason", "password")
		return true, nil
	}
	member := game.Member{IP: s.peer, User: storage.Fold(s.waitUser)}
	if !room.CanJoin(member) {
		// Reject before releasing the current room or changing membership.
		failure := s.profile.RoomJoinFailure(room, "full")
		s.log.Info("room join refused", "game", s.info.Slug, "peer", s.peerAddr, "room", room.ID, "reason", "full")
		if failure == nil {
			return false, nil
		}
		if err := s.reply(h, 0xd1, gs.S("39"), gs.L(gs.S("24"), gs.L(failure...))); err != nil {
			return false, err
		}
		return true, nil
	}
	if s.hostRoom != nil && s.hostRoom != room {
		s.reg.UnbindHost(s.hostRoom, s)
		s.hostRoom = nil
	}
	if s.joinedRoom != nil {
		s.joinedRoom.RemoveMember(member)
	}
	room.Members[member] = struct{}{}
	s.joinedRoom = room
	if s.reg.BindHost(room, storage.Fold(s.waitUser), s.peer, s) {
		s.hostRoom = room
	}
	s.joinEndpointSent = false
	s.hostMemberNotified = false
	result, err := s.profile.RoomJoinResult(room)
	if err != nil {
		return false, err
	}
	// XIII expects the room ID in this lobby-success envelope's inner list.
	if err := s.reply(h, 0xd1, success("24", gs.L(result...))...); err != nil {
		return false, err
	}
	group, err := room.GroupFields()
	if err != nil {
		return false, err
	}
	roomFrame, err := frameFor(gs.ResponseHeader(h, 0, 0xd1), []gs.Value{gs.S("53"), gs.L(gs.S(room.IDString()), gs.S("64"), gs.L(group...))})
	if err != nil {
		return false, err
	}
	selfFirst := s.info.LobbyMembers && s.info.SelfRoomMemberEvent
	if !selfFirst {
		s.queue(roomFrame, "reply")
	}
	if s.info.LobbyMembers {
		if err := s.lobbySetGroup(room.IDString()); err != nil {
			return false, err
		}
		if s.info.SelfRoomMemberEvent {
			if m := s.reg.LobbyMember(s); m != nil {
				// 187 files itself first; its peer callback checks self membership.
				event, err := s.profile.LobbyMemberEvent(m)
				if err != nil {
					return false, err
				}
				s.lobbySend(event)
			}
			// The following room info sets the authoritative count.
			s.queue(roomFrame, "reply")
		}
		var present []*game.LobbyMember
		for _, m := range s.reg.LobbyMembers(s.info.Product, s) {
			if m.Announced && m.Group == room.IDString() {
				present = append(present, m)
			}
		}
		sent := 0
		if !s.info.NoRoomJoinMemberResend {
			for _, m := range present {
				event, err := s.profile.LobbyMemberEvent(m)
				if err != nil {
					return false, err
				}
				s.lobbySend(event)
			}
			sent = len(present)
		}
		s.log.Info("room members sent", "game", s.info.Slug, "peer", s.peerAddr, "room", room.ID, "members", sent)
	}
	s.log.Info("experimental room join accepted", "peer", s.peerAddr, "room", room.ID)
	return true, nil
}

func (s *session) roomPlayerInfo(h gs.Header, values []gs.Value) (bool, error) {
	info, err := s.profile.RoomPlayerInfo(values)
	if err != nil {
		return false, err
	}
	room := s.joinedRoom
	if s.reg.ActiveRoom(room.ID, "") != room {
		s.log.Info("player info rejected: host room unavailable", "peer", s.peerAddr)
		return false, nil
	}
	who := game.Member{IP: s.peer, User: storage.Fold(s.waitUser)}
	isOwner := who == game.Member{IP: room.PeerIP, User: room.Owner}
	var member *game.LobbyMember
	if s.info.LobbyMembers {
		member = s.reg.LobbyMember(s)
	}
	if member != nil {
		if s.cfg.Relay != nil {
			if info, err = s.cfg.Relay.Confirm(member, info); err != nil {
				return false, err
			}
		}
		if string(member.Info) != string(info) {
			member.Info = info
			if err := s.lobbyPublish(true); err != nil {
				return false, err
			}
		}
	} else if s.cfg.Probe != nil && !isOwner && !room.Dedicated {
		port, err := room.Profile.PlayerPort(info)
		if err != nil {
			return false, err
		}
		notified, err := s.cfg.Probe.MemberInfo(room, s.waitUser, s.peer, values[0].Bytes, !s.hostMemberNotified)
		if err != nil {
			return false, err
		}
		s.hostMemberNotified = s.hostMemberNotified || notified
		s.log.Info("member endpoint", "peer", s.peerAddr, "game_port", port, "host_notified", notified)
	}
	room.MemberInfo[who] = info
	if err := s.reply(h, 0xd1, success("42")...); err != nil {
		return false, err
	}
	// GAME_STARTED (56) completes the join on the guest.
	if !s.info.NoGameStarted && !s.joinEndpointSent && (!isOwner || !s.info.NoOwnerGameStarted) {
		started, err := room.Profile.GameStartedFields(room)
		if err != nil {
			return false, err
		}
		if err := s.reply(h, 0xd1, started...); err != nil {
			return false, err
		}
		s.joinEndpointSent = true
		s.log.Info("host endpoint sent", "peer", s.peerAddr, "room", room.ID, "host", room.PeerIP, "port", room.GamePort)
	}
	s.log.Info("player info updated", "peer", s.peerAddr, "room", room.ID)
	return true, nil
}

func (s *session) leave(h gs.Header, group string) (bool, error) {
	// Cleanup can name the parent or reset sentinel, or repeat a leave.
	lobby := s.ownLobby()
	allowed := map[string]bool{"0": true, lobby: true}
	if s.joinedRoom != nil {
		allowed[s.joinedRoom.IDString()] = true
	}
	if s.hasClosedRoom {
		allowed[strconv.Itoa(s.closedRoomID)] = true
	}
	if s.hostRoom != nil {
		// The owner may leave a room it created before its self-join.
		allowed[s.hostRoom.IDString()] = true
	}
	if !allowed[group] {
		s.log.Info("room leave ignored: group not associated with this session", "peer", s.peerAddr)
		return true, nil
	}
	toParent := group == "0" || group == lobby
	if toParent {
		s.joinedParent = false
		s.parentInfo = nil
	}
	if s.joinedRoom != nil {
		s.joinedRoom.RemoveMember(game.Member{IP: s.peer, User: storage.Fold(s.waitUser)})
		s.notifyMemberLeft(s.joinedRoom)
	}
	s.hostMemberNotified = false
	if err := s.reply(h, 0xd1, success("8", gs.L(gs.S(group)))...); err != nil {
		return false, err
	}
	if s.info.LobbyMembers {
		var err error
		if toParent {
			err = s.lobbyDepart()
		} else {
			err = s.lobbySetGroup("")
		}
		if err != nil {
			return false, err
		}
	}
	s.log.Info("room leave accepted; sign-in session retained", "peer", s.peerAddr, "group", group)
	if s.joinedRoom != nil {
		s.closedRoomID, s.hasClosedRoom = s.joinedRoom.ID, true
	}
	s.joinedRoom = nil
	if s.hostRoom != nil {
		removed := s.reg.UnbindHost(s.hostRoom, s)
		s.log.Info("owner left room", "peer", s.peerAddr, "room", s.hostRoom.ID, "removed", removed)
		s.hostRoom = nil
	}
	return true, nil
}
