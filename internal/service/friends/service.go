// Package friends is the wait module's friends and presence service: friends
// login (0x4e), stored friend lists (0x4b add, 0x4c remove), friend messages
// (0x58), the ignore list (0x4f/0x50/0x54), friends disconnect (0x5c), player
// search (0x08), player info (0x13) and the encrypted profile update (0x62).
//
// It owns the signed-in friends channels (one per account, with the address it
// connected from), the stored friend lists of signed-in watchers, and presence:
// watchers get a fresh 0x4a friend record whenever a friend signs in or out of
// the friends service or moves in the parent lobby (lobby.MemberChanged).
//
// Every handler requires the session's wait-module or lobby identity
// (Session.User). Without Options.Full only the friends login acknowledgement,
// the empty ignore list, friends disconnect and the player's own info are
// served, as titles without parent-lobby members had them.
//
// Exports for other services: IsFriend (lobby.Friends, operation 106),
// SignedIn and PlayerInfoID (chat), and the SignedOut topic.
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
	// Full enables the parent-lobby members behaviors: stored friends,
	// presence pushes, messages, ignore add/remove and list entries, player
	// search, other players' info and the 0x62 password-change decline.
	Full bool
	// ProfileCountryUpdate: encrypted 0x62 is the personal-info update whose
	// sixth field is the country (R6).
	ProfileCountryUpdate bool
	// PlayerInfoID is field 0 of player info (0x13); nil uses the name.
	PlayerInfoID func(name string) string
	// Presence is a lobby member's friend status and product; nil is 9 and
	// the title's product in a room, 0 and "" in the parent lobby.
	Presence func(inRoom bool) (status int, product string)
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
	// loggedIn: this connection completed friends login (0x4e).
	loggedIn bool
}

var stateKey = service.NewKey[sessionState]("friends")

// Service is one runtime's friends service. Its state is guarded by
// Runtime.Mu.
type Service struct {
	rt    *service.Runtime
	opts  Options
	lobby Lobby

	// channels: case-folded account -> its signed-in friends channel.
	channels map[string]channel
	// lists: stored friends of each signed-in watcher, friend key -> entry.
	lists map[string]map[string]storage.Friend
}

// New registers the friends handlers, close hook and presence subscription in
// rt. members may be nil (a nil interface, not a typed nil pointer) for titles
// without parent-lobby members.
func New(rt *service.Runtime, opts Options, members Lobby) *Service {
	f := &Service{rt: rt, opts: opts, lobby: members,
		channels: map[string]channel{}, lists: map[string]map[string]storage.Friend{}}
	rt.Handle(0x5c, f.disconnect)
	rt.Handle(0x54, f.ignoreList)
	rt.Handle(0x13, f.playerInfo)
	rt.Handle(0x08, f.search)
	rt.Handle(0x4e, f.friendsLogin)
	rt.Handle(0x4b, f.addFriend)
	rt.Handle(0x58, f.message)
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
	_, listed := f.lists[storage.Fold(owner)][storage.Fold(target)]
	return listed
}

// SignedIn reports a friends channel for user that connected from address.
func (f *Service) SignedIn(user, address string) bool {
	ch, ok := f.channels[storage.Fold(user)]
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
	if _, ok := f.channels[key]; ok {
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
// listing it. peer is the address of the connection that caused the change,
// for logs ("" when the lobby reported it).
func (f *Service) notifyPresence(name, peer string) {
	if !f.opts.Full {
		return
	}
	key := storage.Fold(name)
	sent := 0
	for watcher, friends := range f.lists {
		entry, ok := friends[key]
		ch, open := f.channels[watcher]
		if !ok || !open {
			continue
		}
		ch.push(0x4a, f.friendRecord(entry.Name, entry.Group))
		sent++
	}
	if sent > 0 {
		status, _ := f.presence(name)
		args := []any{"game", f.slug(), "status", status, "watchers", sent}
		if peer != "" {
			args = append(args, "peer", peer)
		}
		f.rt.Log.Info("friend presence update", args...)
	}
}

// memberChanged follows the lobby: an announced member joining, moving,
// updating its data or leaving changes its presence. Members that were never
// announced are not reported, as the lobby did not report them.
func (f *Service) memberChanged(change lobby.MemberChange) {
	if change.Member == nil || !change.Member.Announced {
		return
	}
	f.notifyPresence(change.Member.Name, "")
}

// releaseFriendChannel ends this connection's friends channel (if it still
// holds it): the watcher's list is forgotten, chat is told (SignedOut) and
// watchers get the new presence. It is also the close hook.
func (f *Service) releaseFriendChannel(s *service.Session) {
	if s.User == "" {
		return
	}
	key := storage.Fold(s.User)
	ch, ok := f.channels[key]
	if ok && ch.s == s {
		delete(f.channels, key)
		delete(f.lists, key)
		service.Publish(f.rt, SignedOut, key)
		f.notifyPresence(s.User, s.PeerAddr)
	}
}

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

func byteLens(values []gs.Value) []int {
	out := make([]int, len(values))
	for i, v := range values {
		out[i] = len(v.Text)
	}
	return out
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
	service.State(s, stateKey).loggedIn = false
	f.releaseFriendChannel(s)
	s.Log.Info("friends channel disconnected; sign-in session retained", "peer", s.PeerAddr)
	return service.Keep, nil
}

// ignoreList is 0x54: GSSUCCESS with only the operation ID completes it;
// with Full, each stored entry follows as 0x55 [name].
func (f *Service) ignoreList(ctx context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
	if !m.Empty() || s.User == "" || !service.State(s, stateKey).loggedIn {
		return service.Pass, nil
	}
	if err := s.Reply(m.Header, opSuccess, op(0x54)); err != nil {
		return service.Close, err
	}
	if !f.opts.Full {
		s.Log.Info("empty ignore list completed", "game", f.slug(), "peer", s.PeerAddr)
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
	s.Log.Info("ignore list sent", "game", f.slug(), "peer", s.PeerAddr, "entries", len(listed))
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
	s.Log.Info("player info sent", "peer", s.PeerAddr, "field_bytes", byteLens(profile))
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
		s.Log.Info("player info unavailable", "game", f.slug(), "peer", s.PeerAddr, "name_bytes", len(name))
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
	s.Log.Info("member player info sent", "game", f.slug(), "peer", s.PeerAddr, "field_bytes", byteLens(profile))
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
	s.Log.Info("player search answered", "game", f.slug(), "peer", s.PeerAddr, "results", sent)
	return service.Keep, nil
}

// friendsLogin is 0x4e (two 4-byte binaries). With Full it registers the
// friends channel, lists the stored friends as 0x4a records and tells
// watchers.
func (f *Service) friendsLogin(ctx context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
	fields, ok, err := plainFields(m)
	if !ok || s.User == "" || len(fields) != 2 || !isBinary4(fields[0]) || !isBinary4(fields[1]) {
		return service.Pass, err
	}
	key := storage.Fold(s.User)
	if f.opts.Full {
		// Registered before the reply so a message sent right after is deliverable.
		f.channels[key] = channel{s: s, host: s.Peer}
	}
	if err := s.Reply(m.Header, opSuccess, op(0x4e)); err != nil {
		return service.Close, err
	}
	if f.opts.Full {
		var listed []storage.Friend
		if err := s.Storage(ctx, func(ctx context.Context) error {
			var err error
			listed, err = f.rt.Store.Friends(ctx, s.User)
			return err
		}); err != nil {
			return service.Close, err
		}
		entries := map[string]storage.Friend{}
		for _, friend := range listed {
			if err := s.Reply(m.Header, 0x4a, f.friendRecord(friend.Name, friend.Group)...); err != nil {
				return service.Close, err
			}
			entries[storage.Fold(friend.Name)] = storage.Friend{Name: friend.Name, Group: friend.Group}
		}
		f.lists[key] = entries
		s.Log.Info("friends list sent", "game", f.slug(), "peer", s.PeerAddr, "friends", len(listed))
		f.notifyPresence(s.User, s.PeerAddr)
	}
	service.State(s, stateKey).loggedIn = true
	s.Log.Info("experimental friends login accepted", "peer", s.PeerAddr)
	return service.Keep, nil
}

// fullFields decodes a message for the Full handlers that need friends login.
func (f *Service) fullFields(s *service.Session, m *service.Message) ([]gs.Value, bool, error) {
	fields, ok, err := plainFields(m)
	if !ok || s.User == "" || !service.State(s, stateKey).loggedIn || !f.opts.Full {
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
	if err := s.Storage(ctx, func(ctx context.Context) error {
		var err error
		added, ok, err = f.rt.Store.AddFriend(ctx, s.User, name, group)
		return err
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
		key := storage.Fold(s.User)
		if f.lists[key] == nil {
			f.lists[key] = map[string]storage.Friend{}
		}
		f.lists[key][storage.Fold(added)] = storage.Friend{Name: added, Group: group}
		if err := s.Reply(m.Header, 0x4a, f.friendRecord(added, group)...); err != nil {
			return service.Close, err
		}
	}
	s.Log.Info("friend add", "game", f.slug(), "peer", s.PeerAddr, "added", ok)
	return service.Keep, nil
}

// message is 0x58 [[recipients (1-20)], text]: delivered as 0x65 [sender,
// text, time] to recipients with a friends channel who do not ignore the
// sender.
func (f *Service) message(ctx context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
	fields, ok, err := f.fullFields(s, m)
	if !ok || len(fields) != 2 || !fields[0].IsList() || len(fields[0].Items) == 0 || len(fields[0].Items) > 20 ||
		!game.AllStrings(fields[0].Items) || !fields[1].IsString() {
		return service.Pass, err
	}
	recipients := fields[0].Items
	text := truncateUTF8(fields[1].Text, 255)
	undelivered := ""
	withheld := 0
	for _, r := range recipients {
		ch, ok := f.channels[storage.Fold(r.Text)]
		if !ok {
			if undelivered == "" {
				undelivered = r.Text
			}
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
		ch.push(0x65, game.Strs(s.User, text, f.messageTime()))
	}
	if undelivered == "" {
		err = s.Reply(m.Header, opSuccess, op(0x58), recipients[0])
	} else {
		err = s.Reply(m.Header, opFailure, op(0x58), gs.L(zero4(), gs.S(undelivered)))
	}
	if err != nil {
		return service.Close, err
	}
	s.Log.Info("friend message", "game", f.slug(), "peer", s.PeerAddr, "recipients", len(recipients),
		"delivered", undelivered == "", "withheld", withheld)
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
	action := "remove"
	if adding {
		action = "add"
	}
	s.Log.Info("ignore "+action, "game", f.slug(), "peer", s.PeerAddr, "done", done)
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
	if err := s.Storage(ctx, func(ctx context.Context) error {
		var err error
		removed, err = f.rt.Store.RemoveFriend(ctx, s.User, name)
		return err
	}); err != nil {
		return service.Close, err
	}
	if removed {
		if list := f.lists[storage.Fold(s.User)]; list != nil {
			delete(list, storage.Fold(name))
		}
		err = s.Reply(m.Header, opSuccess, op(0x4c), gs.S(name))
	} else {
		err = s.Reply(m.Header, opFailure, op(0x4c), gs.L(zero4()))
	}
	if err != nil {
		return service.Close, err
	}
	s.Log.Info("friend remove", "game", f.slug(), "peer", s.PeerAddr, "removed", removed)
	return service.Keep, nil
}

// profileUpdate is encrypted 0x62 with six strings: R6's personal-info update
// (only the country, field 5, is stored), or Brothers in Arms' password
// change, which is declined (GSFAIL completes it).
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
		s.Log.Info("profile update acknowledged", "game", f.slug(), "peer", s.PeerAddr, "country_stored", stored,
			"field_bytes", byteLens(fields))
		return service.Keep, nil
	case f.opts.Full:
		if err := s.Reply(m.Header, opFailure, op(0x62)); err != nil {
			return service.Close, err
		}
		s.Log.Info("account update declined", "game", f.slug(), "peer", s.PeerAddr)
		return service.Keep, nil
	}
	return service.Pass, nil
}
