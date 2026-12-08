package lobby

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/rooms"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

const keyExchange = 0xdb

const (
	opSuccess = 0x26
	opFailure = 0x27
)

// session is one connection's state. Every field is guarded by the game's
// state lock, which is held while a message is handled.
type session struct {
	srv      *Server
	cfg      *Config
	info     *game.Info
	profile  game.Profile
	st       *rooms.State
	reg      *rooms.Registry
	log      *slog.Logger
	out      *outbox
	peer     string // source IP
	peerAddr string // ip:port for logs
	local    int    // accepting local port

	gamePublic           *gs.PublicKey
	clientKey, serverKey []byte
	loggedInUser         string // case-folded
	waitUser             string // as the game sent it
	lobbyLoggedIn        bool
	joinedParent         bool
	parentInfo           []byte
	friendsLoggedIn      bool
	proxyUser            string
	proxyReady           bool
	directory            ProxyDirectory
	hostRoom             *game.Room
	joinedRoom           *game.Room
	joinEndpointSent     bool
	hostMemberNotified   bool
	closedRoomID         int
	hasClosedRoom        bool
	unregister           func()
}

func newSession(srv *Server, conn net.Conn, out *outbox) *session {
	s := &session{
		srv: srv, cfg: &srv.cfg, profile: srv.cfg.Profile, info: srv.cfg.Profile.Info(),
		st: srv.cfg.State, reg: srv.cfg.State.Registry, log: srv.cfg.Log, out: out,
		peer: hostOf(conn.RemoteAddr()), peerAddr: conn.RemoteAddr().String(), local: portOf(conn.LocalAddr()),
	}
	if srv.cfg.NewDirectory != nil {
		s.directory = srv.cfg.NewDirectory()
	}
	return s
}

func (s *session) start() {
	s.log.Info("connected", "game", s.info.Slug, "peer", s.peerAddr, "local_port", s.local)
	s.unregister = s.reg.AddRemoveListener(s.roomRemoved)
}

func (s *session) logFrame(h gs.Header) {
	s.log.Info("frame", "peer", s.peerAddr, "type", fmt.Sprintf("0x%02x", h.MessageType), "property", h.Property,
		"size", h.Size, "sender", h.Sender, "receiver", h.Receiver)
}

func (s *session) now() time.Time { return s.cfg.Now() }

// --- output helpers -------------------------------------------------------

func frameFor(h gs.Header, fields []gs.Value) ([]byte, error) {
	encoded, err := gs.Encode(fields)
	if err != nil {
		return nil, err
	}
	payload, err := gs.XOREncrypt(encoded)
	if err != nil {
		return nil, err
	}
	h.Size = gs.HeaderSize + len(payload)
	raw, err := h.Encode()
	if err != nil {
		return nil, err
	}
	return append(raw, payload...), nil
}

func (s *session) queue(frame []byte, kind string) bool {
	ok, overflow := s.out.push(frame)
	if overflow {
		s.log.Warn(kind+" notification backlog exceeded; disconnecting", "peer", s.peerAddr, "limit", NotificationBacklogLimit)
	} else if !ok {
		s.log.Info(kind+" notification skipped: connection already closed", "peer", s.peerAddr)
	}
	return ok
}

// reply sends fields addressed back to request with messageType (<0 keeps it).
func (s *session) reply(request gs.Header, messageType int, fields ...gs.Value) error {
	frame, err := frameFor(gs.ResponseHeader(request, 0, messageType), fields)
	if err != nil {
		return err
	}
	s.queue(frame, "reply")
	return nil
}

func (s *session) replyEmpty(request gs.Header) {
	raw, _ := gs.ResponseHeader(request, 0, -1).Encode()
	s.queue(raw, "reply")
}

func (s *session) push(messageType, sender, receiver int, fields []gs.Value, kind string) bool {
	frame, err := frameFor(gs.Header{Priority: 1, MessageType: messageType, Sender: sender, Receiver: receiver}, fields)
	if err != nil {
		s.log.Info(kind+" notification not encoded", "peer", s.peerAddr, "reason", err.Error())
		return false
	}
	return s.queue(frame, kind)
}

// waitPush is an unsolicited wait-module message (server 1 to client 4).
func (s *session) waitPush(messageType int, fields []gs.Value) {
	s.push(messageType, 1, 4, fields, "friends")
}

func (s *session) lobbySend(event []gs.Value) {
	if s.cfg.Relay != nil && s.waitUser != "" {
		event = s.cfg.Relay.MemberEvent(event, s.waitUser)
	}
	s.push(0xd1, 2, 4, event, "lobby")
}

// account runs a storage call outside the state lock, as Python awaited it.
func (s *session) account(ctx context.Context, op func(context.Context) error) error {
	s.st.Mu.Unlock()
	defer s.st.Mu.Lock()
	if s.cfg.Access != nil {
		release, err := s.cfg.Access.HashSlot(ctx)
		if err != nil {
			return err
		}
		defer release()
	}
	return op(ctx)
}

// unlocked runs a slow call outside the state lock without taking a hash
// slot: Python ran ladder updates in asyncio.to_thread and proxy queries
// inline, outside account_operation's hash_slots semaphore.
func (s *session) unlocked(ctx context.Context, op func(context.Context) error) error {
	s.st.Mu.Unlock()
	defer s.st.Mu.Lock()
	return op(ctx)
}

func (s *session) allowAuth() bool {
	return s.cfg.Access == nil || s.cfg.Access.AllowAuthentication(s.peer)
}

// --- presence and lobby helpers ------------------------------------------

func (s *session) messageTime() string {
	// 0x003fef10: year-1900 (3 digits), month-1, day, hour, minute, second.
	now := s.now().UTC()
	return fmt.Sprintf("%03d%02d%02d%02d%02d%02d", now.Year()-1900, int(now.Month())-1, now.Day(),
		now.Hour(), now.Minute(), now.Second())
}

func (s *session) presence(name string) (int, string) {
	key := storage.Fold(name)
	for _, m := range s.reg.LobbyMembers(s.info.Product, nil) {
		if storage.Fold(m.Name) == key {
			return s.profile.FriendPresence(m.InRoom())
		}
	}
	if _, ok := s.reg.FriendChannels[key]; ok {
		return 0, ""
	}
	return 1, ""
}

func u32(n uint32) gs.Value {
	return gs.B(binary.LittleEndian.AppendUint32(nil, n))
}

func (s *session) friendRecord(name, group string) []gs.Value {
	status, product := s.presence(name)
	return []gs.Value{gs.S(name), u32(uint32(status)), gs.S(group), gs.B(make([]byte, 4)), gs.B(make([]byte, 4)), gs.S(product)}
}

func (s *session) notifyPresence(name string) {
	if !s.info.LobbyMembers {
		return
	}
	key := storage.Fold(name)
	sent := 0
	for watcher, friends := range s.reg.FriendLists {
		entry, ok := friends[key]
		channel, open := s.reg.FriendChannels[watcher]
		if !ok || !open {
			continue
		}
		channel.Push(0x4a, s.friendRecord(entry.Name, entry.Group))
		sent++
	}
	if sent > 0 {
		status, _ := s.presence(name)
		s.log.Info("friend presence update", "game", s.info.Slug, "peer", s.peerAddr, "status", status, "watchers", sent)
	}
}

func (s *session) releaseFriendChannel() {
	if s.waitUser == "" {
		return
	}
	key := storage.Fold(s.waitUser)
	channel, ok := s.reg.FriendChannels[key]
	if ok && channel.Conn == any(s) {
		delete(s.reg.FriendChannels, key)
		delete(s.reg.FriendLists, key)
		s.reg.EndChat(key)
		s.notifyPresence(s.waitUser)
	}
}

func (s *session) lobbyPeers(lobby string, all bool, exclude any) []*game.LobbyMember {
	var out []*game.LobbyMember
	for _, m := range s.reg.LobbyMembers(s.info.Product, exclude) {
		if all || m.Lobby == lobby {
			out = append(out, m)
		}
	}
	return out
}

func (s *session) parentRecord(lobby string, joining bool) (gs.Value, error) {
	var fields []gs.Value
	var err error
	if !s.info.LobbyMembers {
		fields, err = s.profile.ParentLobby(0)
	} else {
		players := len(s.lobbyPeers(lobby, false, nil))
		if joining && s.reg.LobbyMember(s) == nil {
			players++
		}
		fields, err = s.profile.LobbyRecord(lobby, players)
	}
	return gs.L(fields...), err
}

func (s *session) ownLobby() string {
	if s.info.LobbyMembers {
		if m := s.reg.LobbyMember(s); m != nil {
			return m.Lobby
		}
	}
	return "1"
}

func (s *session) multiLobby() bool { return len(s.profile.LobbyIDs()) > 1 }

// roomLobby is the parent lobby whose members list a room; all=true for
// single-lobby titles, whose room parent IDs vary.
func (s *session) roomLobby(room *game.Room) (string, bool) {
	if s.multiLobby() {
		return room.ParentID, false
	}
	return "", true
}

func (s *session) roomParent(lobby string) string {
	if s.multiLobby() {
		return lobby
	}
	return ""
}

func (s *session) inRoom(roomID int) []*game.LobbyMember {
	var out []*game.LobbyMember
	group := strconv.Itoa(roomID)
	for _, m := range s.reg.LobbyMembers(s.info.Product, nil) {
		if m.Group == group {
			out = append(out, m)
		}
	}
	return out
}

func (s *session) lobbyPublish(playerUpdate bool) error {
	member := s.reg.LobbyMember(s)
	if member == nil || !member.Announced {
		return nil
	}
	var event []gs.Value
	var err error
	if playerUpdate {
		event, err = s.profile.LobbyPlayerUpdate(member)
	} else {
		event, err = s.profile.LobbyMemberEvent(member)
	}
	if err != nil {
		return err
	}
	others := s.lobbyPeers(member.Lobby, false, s)
	for _, other := range others {
		other.Send(event)
	}
	s.log.Info("lobby member announced", "game", s.info.Slug, "peer", s.peerAddr, "group", member.Group,
		"info_bytes", len(member.Info), "recipients", len(others))
	s.notifyPresence(member.Name)
	return nil
}

// lobbySetGroup moves this member; group "" returns it to its parent lobby.
func (s *session) lobbySetGroup(group string) error {
	member := s.reg.LobbyMember(s)
	if member != nil && group == "" {
		group = member.Lobby
	}
	if member == nil || member.Group == group {
		return nil
	}
	if s.cfg.Relay != nil {
		s.cfg.Relay.MembershipChanged(member)
	}
	if member.Announced && member.InRoom() {
		// Leaving a room: others drop the member from the room's list.
		event, err := s.profile.LobbyMemberLeft(member)
		if err != nil {
			return err
		}
		for _, other := range s.lobbyPeers(member.Lobby, false, s) {
			other.Send(event)
		}
		if s.info.SelfRoomMemberEvent && group == "1" {
			// 187 clears its own negative group ID on operation 51.
			s.lobbySend(event)
		}
	}
	member.Group = group
	if err := s.lobbyPublish(false); err != nil {
		return err
	}
	if s.info.SelfRoomMemberEvent && group == "1" && member.Announced {
		event, err := s.profile.LobbyMemberEvent(member)
		if err != nil {
			return err
		}
		s.lobbySend(event)
	}
	return nil
}

func (s *session) lobbyDepart() error {
	member := s.reg.LobbyLeave(s)
	if member == nil || !member.Announced {
		return nil
	}
	event, err := s.profile.LobbyMemberLeft(member)
	if err != nil {
		return err
	}
	others := s.lobbyPeers(member.Lobby, false, nil)
	for _, other := range others {
		other.Send(event)
	}
	s.log.Info("lobby member departure sent", "game", s.info.Slug, "peer", s.peerAddr, "group", member.Group,
		"recipients", len(others))
	s.notifyPresence(member.Name)
	return nil
}

func (s *session) roomRemoved(room *game.Room) {
	if s.joinedRoom != room {
		var member *game.LobbyMember
		if s.info.LobbyMembers {
			member = s.reg.LobbyMember(s)
		}
		if member != nil && room.Product == s.info.Product &&
			(room.Owner != storage.Fold(member.Name) || room.PeerIP != s.peer) {
			// Parent members drop the game from their lists.
			s.lobbySend([]gs.Value{gs.S("55"), gs.L(gs.S(room.IDString()))})
		}
		return
	}
	who := game.Member{IP: s.peer, User: storage.Fold(s.waitUser)}
	s.joinedRoom.RemoveMember(who)
	s.joinedRoom = nil
	s.closedRoomID, s.hasClosedRoom = room.ID, true
	s.joinEndpointSent = false
	s.hostMemberNotified = false
	if s.push(0xd1, 2, 4, []gs.Value{gs.S("55"), gs.L(gs.S(room.IDString()))}, "room-closed") {
		s.log.Info("room-closed notification sent; sign-in session retained", "peer", s.peerAddr, "room", room.ID)
	}
	if s.info.LobbyMembers {
		if err := s.lobbySetGroup(""); err != nil {
			s.log.Info("room-closed lobby update failed", "game", s.info.Slug, "peer", s.peerAddr, "reason", err.Error())
		}
	}
}

func (s *session) recordMatch(ctx context.Context, ladder game.Ladder, room *game.Room) error {
	matchID, ok := s.reg.RoomMatches[room.ID]
	var pending rooms.MatchResult
	var hasPending bool
	var mode gs.Value
	if ok {
		pending, hasPending = s.reg.MatchResults.Get(matchID)
		mode = s.reg.MatchMode(matchID)
	}
	s.reg.ForgetMatch(room.ID)
	if !hasPending || pending.RoomID != room.ID {
		return nil
	}
	var changes any
	err := s.unlocked(ctx, func(ctx context.Context) error {
		var err error
		changes, err = ladder.Record(ctx, pending.Entries, mode)
		return err
	})
	if err != nil {
		return err
	}
	event, err := s.profile.MatchResultsEvent(matchID, pending.Entries, mode, changes)
	if err != nil {
		return err
	}
	members := s.inRoom(room.ID)
	for _, m := range members {
		m.Send(event)
	}
	s.log.Info("match recorded", "game", s.info.Slug, "peer", s.peerAddr, "room", room.ID, "match", matchID,
		"mode", valueShape(mode, 0, 16), "recipients", len(members))
	return nil
}

func (s *session) finish() {
	if s.unregister != nil {
		s.unregister()
	}
	s.releaseFriendChannel()
	if s.info.LobbyMembers {
		if err := s.lobbyDepart(); err != nil {
			s.log.Info("lobby departure failed", "game", s.info.Slug, "peer", s.peerAddr, "reason", err.Error())
		}
	}
	if s.joinedRoom != nil && s.waitUser != "" {
		s.joinedRoom.RemoveMember(game.Member{IP: s.peer, User: storage.Fold(s.waitUser)})
		s.notifyMemberLeft(s.joinedRoom)
	}
	if s.hostRoom != nil {
		removed := s.reg.UnbindHost(s.hostRoom, s)
		s.log.Info("owner room connection closed", "peer", s.peerAddr, "room", s.hostRoom.ID, "removed", removed)
	}
}

func (s *session) notifyMemberLeft(room *game.Room) {
	if s.cfg.Probe == nil || !s.hostMemberNotified {
		return
	}
	event, err := room.Profile.MemberLeft(s.waitUser)
	if err != nil {
		s.log.Info("member leave notification failed", "peer", s.peerAddr, "reason", err.Error())
		return
	}
	s.cfg.Probe.NotifyHost(room, [][]gs.Value{event})
}

// --- logging helpers ------------------------------------------------------

// valueShape describes a GS value for logs: decimal strings are shown, other
// strings and binary values only by length, so names never appear.
func valueShape(v gs.Value, depth, limit int) string {
	switch v.Kind {
	case gs.List:
		if depth >= 4 {
			return "list" + strconv.Itoa(len(v.Items))
		}
		parts := make([]string, 0, len(v.Items))
		for i, item := range v.Items {
			if i >= limit {
				break
			}
			parts = append(parts, valueShape(item, depth+1, limit))
		}
		more := ""
		if len(v.Items) > limit {
			more = ",..."
		}
		return "[" + strings.Join(parts, ",") + more + "]"
	case gs.Binary:
		return "bin" + strconv.Itoa(len(v.Bytes))
	case gs.String:
		text := strings.TrimPrefix(v.Text, "-")
		if game.IsDecimal(text) && len(text) <= 10 {
			return v.Text
		}
		return "str" + strconv.Itoa(utf8.RuneCountInString(v.Text))
	}
	return "none"
}

func shapes(values []gs.Value, limit int) string { return valueShape(gs.L(values...), 0, limit) }

func kinds(values []gs.Value) []string {
	out := make([]string, len(values))
	for i, v := range values {
		switch v.Kind {
		case gs.String:
			out[i] = "str"
		case gs.Binary:
			out[i] = "bytes"
		case gs.List:
			out[i] = "list"
		}
	}
	return out
}

func byteLens(values []gs.Value) []int {
	out := make([]int, len(values))
	for i, v := range values {
		out[i] = len(v.Text)
	}
	return out
}

func randomKey() ([]byte, error) {
	key := make([]byte, 16)
	_, err := rand.Read(key)
	return key, err
}

func equalSecret(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
