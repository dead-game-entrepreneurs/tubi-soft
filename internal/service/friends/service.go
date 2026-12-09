// Package friends is the wait module's friends, presence, messages and ignore
// list service; messages and collaborators: docs/services/friends.md.
package friends

import (
	"context"
	"encoding/binary"
	"fmt"
	"unicode/utf8"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

// Options configure the friends service for one title.
type Options struct {
	// Full enables the parent-lobby members behaviors (stored friends, presence,
	// messages, ignores, search); docs/services/friends.md#configuration.
	Full bool
	// ProfileCountryUpdate: encrypted 0x62 is the personal-info update whose
	// sixth field is the country (R6).
	ProfileCountryUpdate bool
	// PlayerInfoID is field 0 of player info (0x13); nil uses the name.
	PlayerInfoID func(name string) string
	// Presence is a lobby member's friend status and product; nil is 9 and
	// the title's product in a room, 0 and "" in the parent lobby.
	Presence func(inRoom bool) (status int, product string)
	// Lists is the friends-list cache shared by titles on one store; nil
	// gives this title its own.
	Lists *Lists
}

// Lobby lists the title's signed-in parent-lobby members in join order
// (lobby.Service satisfies it). Called with Runtime.Mu held.
type Lobby interface {
	LobbyMembers() []*lobby.LobbyMember
}

// SignedOut is published with a case-folded account name when that account's
// friends channel ends (disconnect 0x5c or the connection closing).
var SignedOut = service.NewTopic[string]("friends.signed-out")

// GS reply types.
const (
	opSuccess = service.Success
	opFailure = service.Failure
)

// channel is a signed-in friends connection: pushes go to its session (server
// module 1 to client module 4); host is the address it connected from.
type channel struct {
	s    *service.Session
	host string
}

type sessionState struct {
	// account is the case-folded identity this connection's friends login
	// (0x4e) is bound to; "" before it and after sign-out.
	account string
}

var stateKey = service.NewKey[sessionState]("friends")

// Service is one runtime's friends service. Its state is guarded by
// Runtime.Mu.
type Service struct {
	rt    *service.Runtime
	opts  Options
	lobby Lobby

	// channels: case-folded account -> its signed-in friends channel; each
	// keeps the account's list cached in lists, shared by the store's titles.
	channels map[string]channel
	lists    *Lists
}

// New registers the friends handlers, close hook and presence subscription in
// rt. members is a nil interface for titles without parent-lobby members.
func New(rt *service.Runtime, opts Options, members Lobby) *Service {
	lists := opts.Lists
	if lists == nil {
		lists = NewLists()
	}
	f := &Service{rt: rt, opts: opts, lobby: members, channels: map[string]channel{}, lists: lists}
	rt.Handle(0x5c, f.disconnect)
	rt.Handle(0x54, f.ignoreList)
	rt.Handle(0x13, f.playerInfo)
	rt.Handle(0x08, f.search)
	rt.Handle(0x4e, f.friendsLogin)
	rt.Handle(0x4b, f.addFriend)
	rt.Handle(0x58, f.message)
	rt.Handle(0x5b, f.peerMessage)
	rt.Handle(0x4f, f.ignore)
	rt.Handle(0x50, f.ignore)
	rt.Handle(0x4c, f.removeFriend)
	rt.HandleEncrypted(0x62, f.profileUpdate)
	rt.OnClose(f.releaseFriendChannel)
	service.Subscribe(rt, lobby.MemberChanged, f.memberChanged)
	return f
}

// --- API for other services (Runtime.Mu held) ------------------------------

var _ lobby.Friends = (*Service)(nil)

// IsFriend reports whether owner's stored list (while owner is signed in to
// friends) has target. It implements lobby.Friends.
func (f *Service) IsFriend(owner, target string) bool {
	key := storage.Fold(owner)
	if _, ok := f.channel(key); !ok {
		return false
	}
	_, listed := f.lists.friend(key, storage.Fold(target))
	return listed
}

// SignedIn reports a friends channel for user that connected from address.
func (f *Service) SignedIn(user, address string) bool {
	ch, ok := f.channel(storage.Fold(user))
	return ok && ch.host == address
}

// PlayerInfoID is the title's player-info ID for name (the chat nick on
// Earned in Blood).
func (f *Service) PlayerInfoID(name string) string {
	if f.opts.PlayerInfoID != nil {
		return f.opts.PlayerInfoID(name)
	}
	return name
}

// --- helpers ---------------------------------------------------------------

func (f *Service) slug() string { return f.rt.Info.Slug }

// channel returns key's friends channel while its connection still has that
// identity (a reauthentication may have changed it).
func (f *Service) channel(key string) (channel, bool) {
	ch, ok := f.channels[key]
	return ch, ok && storage.Fold(ch.s.User) == key
}

func (f *Service) members() []*lobby.LobbyMember {
	if f.lobby == nil {
		return nil
	}
	return f.lobby.LobbyMembers()
}

func (f *Service) memberPresence(inRoom bool) (int, string) {
	if f.opts.Presence != nil {
		return f.opts.Presence(inRoom)
	}
	if inRoom {
		return 9, f.rt.Info.Product
	}
	return 0, ""
}

// presence is a player's friend status: the lobby member's, else 0 with a
// friends channel, else 1 (offline).
func (f *Service) presence(name string) (int, string) {
	key := storage.Fold(name)
	for _, m := range f.members() {
		if storage.Fold(m.Name) == key {
			return f.memberPresence(m.InRoom())
		}
	}
	if _, ok := f.channel(key); ok {
		return 0, ""
	}
	return 1, ""
}

func u32(n uint32) gs.Value { return gs.B(binary.LittleEndian.AppendUint32(nil, n)) }

func zero4() gs.Value { return gs.B(make([]byte, 4)) }

func op(t int) gs.Value { return gs.B([]byte{byte(t)}) }

func (f *Service) friendRecord(name, group string) []gs.Value {
	status, product := f.presence(name)
	return []gs.Value{gs.S(name), u32(uint32(status)), gs.S(group), zero4(), zero4(), gs.S(product)}
}

// push sends an unsolicited wait-module message on a friends channel.
func (ch channel) push(messageType int, fields []gs.Value) {
	ch.s.Push(messageType, 1, 4, fields, "friends")
}

// notifyPresence sends name's current record to every signed-in watcher
// listing it.
func (f *Service) notifyPresence(name string) {
	if !f.opts.Full {
		return
	}
	key := storage.Fold(name)
	sent := 0
	for watcher := range f.channels {
		ch, open := f.channel(watcher)
		entry, ok := f.lists.friend(watcher, key)
		if !ok || !open {
			continue
		}
		ch.push(0x4a, f.friendRecord(entry.Name, entry.Group))
		sent++
	}
	if sent > 0 {
		status, _ := f.presence(name)
		f.rt.Log.Debug("friend presence update", "user", name, "status", status, "watchers", sent)
	}
}

// memberChanged follows the lobby: an announced member joining, moving,
// updating or leaving changes its presence; unannounced members are skipped.
func (f *Service) memberChanged(change lobby.MemberChange) {
	if change.Member == nil || !change.Member.Announced {
		return
	}
	f.notifyPresence(change.Member.Name)
}

// releaseFriendChannel is the close hook: it signs the connection out.
func (f *Service) releaseFriendChannel(s *service.Session) { f.signOut(s, "closed") }

// signOut ends this connection's friends login and the channel it still holds
// for that account (docs/services/friends.md#collaborators, close hook).
func (f *Service) signOut(s *service.Session, reason string) {
	st := service.State(s, stateKey)
	key := st.account
	if key == "" {
		return
	}
	st.account = ""
	s.Log.Info("friends sign-out", "reason", reason, "account", key)
	ch, ok := f.channels[key]
	if ok && ch.s == s {
		delete(f.channels, key)
		f.lists.release(key)
		service.Publish(f.rt, SignedOut, key)
		f.notifyPresence(key)
	}
}

// bound returns the session's friends state after signing out a friends login
// bound to a former identity (Session.User changed by a reauthentication).
func (f *Service) bound(s *service.Session) *sessionState {
	if st := service.State(s, stateKey); st.account != "" && st.account != storage.Fold(s.User) {
		f.signOut(s, "identity-changed")
	}
	return service.State(s, stateKey)
}

func (f *Service) loggedIn(s *service.Session) bool { return f.bound(s).account != "" }

func (f *Service) messageTime() string {
	// 0x003fef10: year-1900 (3 digits), month-1, day, hour, minute, second.
	now := f.rt.Now().UTC()
	return fmt.Sprintf("%03d%02d%02d%02d%02d%02d", now.Year()-1900, int(now.Month())-1, now.Day(),
		now.Hour(), now.Minute(), now.Second())
}

// truncateUTF8 keeps at most n bytes, dropping a trailing partial character
// (Python's encode()[:n].decode(errors="ignore")).
func truncateUTF8(text string, n int) string {
	raw := []byte(text)
	if len(raw) > n {
		raw = raw[:n]
	}
	out := make([]rune, 0, len(raw))
	for len(raw) > 0 {
		r, size := utf8.DecodeRune(raw)
		if r != utf8.RuneError || size > 1 {
			out = append(out, r)
		}
		raw = raw[size:]
	}
	return string(out)
}

// plainFields decodes a plain message's body; ok=false for an empty body.
// A malformed body is an error, which closes the connection.
func plainFields(m *service.Message) (fields []gs.Value, ok bool, err error) {
	if m.Empty() {
		return nil, false, nil
	}
	fields, err = m.Fields()
	return fields, err == nil, err
}

func isBinary4(v gs.Value) bool { return v.IsBinary() && len(v.Bytes) == 4 }

// --- handlers --------------------------------------------------------------

// disconnect is 0x5c: friends disconnect, separate from router logout.
func (f *Service) disconnect(_ context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
	if !m.Empty() || s.User == "" {
		return service.Pass, nil
	}
	f.signOut(s, "disconnect")
	return service.Keep, nil
}

// ignoreList is 0x54: GSSUCCESS with only the operation ID completes it;
// with Full, each stored entry follows as 0x55 [name].
func (f *Service) ignoreList(ctx context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
	if !m.Empty() || s.User == "" || !f.loggedIn(s) {
		return service.Pass, nil
	}
	if err := s.Reply(m.Header, opSuccess, op(0x54)); err != nil {
		return service.Close, err
	}
	if !f.opts.Full {
		s.Log.Debug("ignore list sent", "entries", 0)
		return service.Keep, nil
	}
	// R6 then adds each pushed 0x55 [name] to its ignore list.
	var listed []string
	if err := s.Storage(ctx, func(ctx context.Context) error {
		var err error
		listed, err = f.rt.Store.Ignored(ctx, s.User)
		return err
	}); err != nil {
		return service.Close, err
	}
	for _, name := range listed {
		if err := s.Reply(m.Header, 0x55, gs.S(name)); err != nil {
			return service.Close, err
		}
	}
	s.Log.Debug("ignore list sent", "entries", len(listed))
	return service.Keep, nil
}

// playerInfo is 0x13: the player's own info, or (Full) any member's or
// account's.
func (f *Service) playerInfo(ctx context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
	fields, ok, err := plainFields(m)
	if !ok || s.User == "" || len(fields) != 1 || !fields[0].IsString() {
		return service.Pass, err
	}
	if storage.Fold(fields[0].Text) == storage.Fold(s.User) {
		return f.ownInfo(ctx, s, m.Header)
	}
	if !f.opts.Full {
		return service.Pass, nil
	}
	return f.memberInfo(ctx, s, m.Header, fields[0].Text)
}

func (f *Service) ownInfo(ctx context.Context, s *service.Session, h gs.Header) (service.Outcome, error) {
	profile := game.Strs(f.PlayerInfoID(s.User), s.User, "", "", "", "", "")
	if f.opts.Full {
		// Field 4 is the country shown in Personal Settings.
		var country string
		if err := s.Storage(ctx, func(ctx context.Context) error {
			var err error
			country, err = f.rt.Store.Country(ctx, s.User)
			return err
		}); err != nil {
			return service.Close, err
		}
		profile[4] = gs.S(country)
	}
	if err := s.Reply(h, opSuccess, op(0x13), gs.L(profile...)); err != nil {
		return service.Close, err
	}
	s.Log.Debug("player info sent", "player", s.User)
	return service.Keep, nil
}

func (f *Service) memberInfo(ctx context.Context, s *service.Session, h gs.Header, name string) (service.Outcome, error) {
	var known string
	if name != "" {
		for _, m := range f.members() {
			if storage.Fold(m.Name) == storage.Fold(name) {
				known = m.Name
				break
			}
		}
		if known == "" {
			// Search results and friends need not be online.
			if err := s.Storage(ctx, func(ctx context.Context) error {
				found, ok, err := f.rt.Store.FindAccount(ctx, name)
				if ok {
					known = found
				}
				return err
			}); err != nil {
				return service.Close, err
			}
		}
	}
	if known == "" {
		if err := s.Reply(h, opFailure, op(0x13), gs.L(zero4())); err != nil {
			return service.Close, err
		}
		s.Log.Debug("player info unavailable", "player", name)
		return service.Keep, nil
	}
	var country string
	if err := s.Storage(ctx, func(ctx context.Context) error {
		var err error
		country, err = f.rt.Store.Country(ctx, known)
		return err
	}); err != nil {
		return service.Close, err
	}
	profile := game.Strs(f.PlayerInfoID(known), known, "", "", country, "", "")
	if err := s.Reply(h, opSuccess, op(0x13), gs.L(profile...)); err != nil {
		return service.Close, err
	}
	s.Log.Debug("player info sent", "player", known, "country", country)
	return service.Keep, nil
}

// search is 0x08: one 0x26 [name, u32 status, product] per match other than
// the searcher, then 0x27 code 0x30 ends the results.
func (f *Service) search(ctx context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
	fields, ok, err := plainFields(m)
	if !ok || s.User == "" || !f.opts.Full || len(fields) != 7 || !game.AllStrings(fields) {
		return service.Pass, err
	}
	var names []string
	if err := s.Storage(ctx, func(ctx context.Context) error {
		var err error
		names, err = f.rt.Store.SearchAccounts(ctx, fields[0].Text, 20)
		return err
	}); err != nil {
		return service.Close, err
	}
	sent := 0
	for _, name := range names {
		if storage.Fold(name) == storage.Fold(s.User) {
			continue
		}
		status, product := f.presence(name)
		if err := s.Reply(m.Header, opSuccess, op(0x08), gs.L(gs.S(name), u32(uint32(status)), gs.S(product))); err != nil {
			return service.Close, err
		}
		sent++
	}
	if err := s.Reply(m.Header, opFailure, op(0x08), gs.L(u32(0x30))); err != nil {
		return service.Close, err
	}
	s.Log.Debug("player search", "query", fields[0].Text, "results", sent)
	return service.Keep, nil
}

// friendsLogin is 0x4e (two 4-byte binaries); with Full it also registers the
// channel and lists the stored friends (docs/services/friends.md).
func (f *Service) friendsLogin(ctx context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
	fields, ok, err := plainFields(m)
	if !ok || s.User == "" || len(fields) != 2 || !isBinary4(fields[0]) || !isBinary4(fields[1]) {
		return service.Pass, err
	}
	key := storage.Fold(s.User)
	f.bound(s).account = key
	if f.opts.Full {
		// Registered before the reply so a message sent right after is deliverable.
		if _, held := f.channels[key]; !held {
			f.lists.acquire(key)
		}
		f.channels[key] = channel{s: s, host: s.Peer}
	}
	if err := s.Reply(m.Header, opSuccess, op(0x4e)); err != nil {
		return service.Close, err
	}
	if f.opts.Full {
		var listed []storage.Friend
		if err := s.Storage(ctx, func(ctx context.Context) error {
			return f.lists.serialize(key, func() error {
				var err error
				if listed, err = f.rt.Store.Friends(ctx, s.User); err == nil {
					f.lists.load(key, listed)
				}
				return err
			})
		}); err != nil {
			return service.Close, err
		}
		for _, friend := range listed {
			if err := s.Reply(m.Header, 0x4a, f.friendRecord(friend.Name, friend.Group)...); err != nil {
				return service.Close, err
			}
		}
		s.Log.Info("friends sign-in", "friends", len(listed))
		f.notifyPresence(s.User)
	} else {
		s.Log.Info("friends sign-in")
	}
	return service.Keep, nil
}

// fullFields decodes a message for the Full handlers that need friends login.
func (f *Service) fullFields(s *service.Session, m *service.Message) ([]gs.Value, bool, error) {
	fields, ok, err := plainFields(m)
	if !ok || s.User == "" || !f.opts.Full || !f.loggedIn(s) {
		return nil, false, err
	}
	return fields, true, nil
}

// addFriend is 0x4b [name, group, 4-byte binary].
func (f *Service) addFriend(ctx context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
	fields, ok, err := f.fullFields(s, m)
	if !ok || len(fields) != 3 || !fields[0].IsString() || !fields[1].IsString() || !isBinary4(fields[2]) {
		return service.Pass, err
	}
	name, group := fields[0].Text, fields[1].Text
	var added string
	key := storage.Fold(s.User)
	if err := s.Storage(ctx, func(ctx context.Context) error {
		return f.lists.serialize(key, func() error {
			var err error
			if added, ok, err = f.rt.Store.AddFriend(ctx, s.User, name, group); err == nil && ok {
				f.lists.edit(key, func(friends map[string]storage.Friend) {
					friends[storage.Fold(added)] = storage.Friend{Name: added, Group: group}
				})
			}
			return err
		})
	}); err != nil {
		return service.Close, err
	}
	if !ok {
		if err := s.Reply(m.Header, opFailure, op(0x4b), gs.L(zero4())); err != nil {
			return service.Close, err
		}
	} else {
		if err := s.Reply(m.Header, opSuccess, op(0x4b), gs.S(added)); err != nil {
			return service.Close, err
		}
		if err := s.Reply(m.Header, 0x4a, f.friendRecord(added, group)...); err != nil {
			return service.Close, err
		}
	}
	if ok {
		s.Log.Info("friend added", "friend", added, "group", group)
	} else {
		s.Log.Info("friend add refused", "friend", name)
	}
	return service.Keep, nil
}

// message is 0x58 [[recipients (1-20)], text], pushed as 0x65 to recipients
// with a channel who do not ignore the sender (docs/services/friends.md).
func (f *Service) message(ctx context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
	fields, ok, err := f.fullFields(s, m)
	if !ok || len(fields) != 2 || !fields[0].IsList() || len(fields[0].Items) == 0 || len(fields[0].Items) > 20 ||
		!game.AllStrings(fields[0].Items) || !fields[1].IsString() {
		return service.Pass, err
	}
	recipients := fields[0].Items
	text := truncateUTF8(fields[1].Text, 255)
	// undelivered names the first missing recipient, preferring a non-empty name.
	undelivered, missed := "", false
	withheld := 0
	for _, r := range recipients {
		key := storage.Fold(r.Text)
		ch, ok := f.channel(key)
		if !ok {
			if undelivered == "" {
				undelivered = r.Text
			}
			missed = true
			continue
		}
		var ignoring map[string]bool
		if err := s.Storage(ctx, func(ctx context.Context) error {
			var err error
			ignoring, err = f.rt.Store.Ignoring(ctx, r.Text, []string{s.User})
			return err
		}); err != nil {
			return service.Close, err
		}
		if ignoring[storage.Fold(s.User)] {
			// Dropped without telling the sender.
			withheld++
			continue
		}
		// The lookup released Runtime.Mu: the recipient may have signed out or
		// reauthenticated meanwhile.
		if now, ok := f.channel(key); !ok || now.s != ch.s {
			if undelivered == "" {
				undelivered = r.Text
			}
			missed = true
			continue
		}
		ch.push(0x65, game.Strs(s.User, text, f.messageTime()))
	}
	if !missed {
		err = s.Reply(m.Header, opSuccess, op(0x58), recipients[0])
	} else {
		err = s.Reply(m.Header, opFailure, op(0x58), gs.L(zero4(), gs.S(undelivered)))
	}
	if err != nil {
		return service.Close, err
	}
	to := make([]string, len(recipients))
	for i, r := range recipients {
		to[i] = r.Text
	}
	s.Log.Info("message sent", "recipients", len(recipients), "to", to, "delivered", !missed,
		"undelivered", undelivered, "withheld", withheld)
	return service.Keep, nil
}

// MaxPeerData bounds a peer message's binary data (EiB sends 16 or 24 bytes, 187 about 12).
const MaxPeerData = 256

// peerMessage is 0x5b [recipient, [bin4 length, bin data]]: a friend-level message the game
// interprets itself (187's friend request; EiB's invitation and chat request). The recipient
// gets 0x5a [sender, [bin4 length, bin data]] (187's reader at 0x0036bfec); the sender gets
// 26 [bin 5b, recipient] or 27 [bin 5b, [bin4 0, recipient]] (187's reply handler 0x0036c55c).
// See docs/services/friends.md.
func (f *Service) peerMessage(ctx context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
	fields, ok, err := f.fullFields(s, m)
	if !ok || len(fields) != 2 || !fields[0].IsString() || !fields[1].IsList() || len(fields[1].Items) != 2 ||
		!isBinary4(fields[1].Items[0]) || !fields[1].Items[1].IsBinary() || len(fields[1].Items[1].Bytes) > MaxPeerData {
		return service.Pass, err
	}
	recipient, payload := fields[0].Text, fields[1]
	key := storage.Fold(recipient)
	delivered, withheld := false, false
	if ch, ok := f.channel(key); ok && key != "" {
		var ignoring map[string]bool
		if err := s.Storage(ctx, func(ctx context.Context) error {
			var err error
			ignoring, err = f.rt.Store.Ignoring(ctx, recipient, []string{s.User})
			return err
		}); err != nil {
			return service.Close, err
		}
		// The lookup released Runtime.Mu: the recipient may have signed out or reauthenticated.
		if now, ok := f.channel(key); ok && now.s == ch.s {
			if withheld = ignoring[storage.Fold(s.User)]; !withheld {
				ch.push(0x5a, []gs.Value{gs.S(s.User), payload})
			}
			// An ignored sender is told it was delivered, as for 0x58.
			delivered = true
		}
	}
	if delivered {
		err = s.Reply(m.Header, opSuccess, op(0x5b), gs.S(recipient))
	} else {
		err = s.Reply(m.Header, opFailure, op(0x5b), gs.L(zero4(), gs.S(recipient)))
	}
	if err != nil {
		return service.Close, err
	}
	s.Log.Info("peer message sent", "to", recipient, "bytes", len(payload.Items[1].Bytes), "delivered", delivered,
		"withheld", withheld)
	return service.Keep, nil
}

// ignore is 0x4f (add) and 0x50 (remove) [name].
func (f *Service) ignore(ctx context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
	fields, ok, err := f.fullFields(s, m)
	if !ok || len(fields) != 1 || !fields[0].IsString() {
		return service.Pass, err
	}
	target := fields[0].Text
	adding := m.Header.MessageType == 0x4f
	name, done := target, false
	if err := s.Storage(ctx, func(ctx context.Context) error {
		var err error
		if adding {
			name, done, err = f.rt.Store.AddIgnored(ctx, s.User, target)
		} else {
			done, err = f.rt.Store.RemoveIgnored(ctx, s.User, target)
		}
		return err
	}); err != nil {
		return service.Close, err
	}
	operation := op(m.Header.MessageType)
	if done {
		err = s.Reply(m.Header, opSuccess, operation, gs.L(gs.S(name)))
	} else {
		err = s.Reply(m.Header, opFailure, operation, gs.L(zero4(), gs.L(gs.S(target))))
	}
	if err != nil {
		return service.Close, err
	}
	event := "ignore removed"
	switch {
	case adding && done:
		event = "ignore added"
	case adding:
		event = "ignore add refused"
	case !done:
		event = "ignore remove refused"
	}
	s.Log.Info(event, "player", name)
	return service.Keep, nil
}

// removeFriend is 0x4c [name].
func (f *Service) removeFriend(ctx context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
	fields, ok, err := f.fullFields(s, m)
	if !ok || len(fields) != 1 || !fields[0].IsString() {
		return service.Pass, err
	}
	name := fields[0].Text
	var removed bool
	key := storage.Fold(s.User)
	if err := s.Storage(ctx, func(ctx context.Context) error {
		return f.lists.serialize(key, func() error {
			var err error
			if removed, err = f.rt.Store.RemoveFriend(ctx, s.User, name); err == nil && removed {
				f.lists.edit(key, func(friends map[string]storage.Friend) { delete(friends, storage.Fold(name)) })
			}
			return err
		})
	}); err != nil {
		return service.Close, err
	}
	if removed {
		err = s.Reply(m.Header, opSuccess, op(0x4c), gs.S(name))
	} else {
		err = s.Reply(m.Header, opFailure, op(0x4c), gs.L(zero4()))
	}
	if err != nil {
		return service.Close, err
	}
	if removed {
		s.Log.Info("friend removed", "friend", name)
	} else {
		s.Log.Info("friend remove refused", "friend", name)
	}
	return service.Keep, nil
}

// profileUpdate is encrypted 0x62 with six strings: a country update or a
// declined password change (docs/services/friends.md).
func (f *Service) profileUpdate(ctx context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
	fields, err := m.Fields()
	if err != nil || s.User == "" || len(fields) != 6 || !game.AllStrings(fields) {
		return service.Pass, err
	}
	switch {
	case f.opts.ProfileCountryUpdate:
		var stored bool
		if err := s.Storage(ctx, func(ctx context.Context) error {
			var err error
			stored, err = f.rt.Store.SetCountry(ctx, s.User, fields[5].Text)
			return err
		}); err != nil {
			return service.Close, err
		}
		if err := s.Reply(m.Header, opSuccess, op(0x62)); err != nil {
			return service.Close, err
		}
		s.Log.Info("profile updated", "country", fields[5].Text, "stored", stored)
		return service.Keep, nil
	case f.opts.Full:
		if err := s.Reply(m.Header, opFailure, op(0x62)); err != nil {
			return service.Close, err
		}
		s.Log.Info("password change declined")
		return service.Keep, nil
	}
	return service.Pass, nil
}
