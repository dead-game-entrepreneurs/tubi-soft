package lobby

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/rooms"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

// handle processes one frame. keep=false closes the connection; Python broke
// out of its loop after any message it did not explicitly continue from.
func (s *session) handle(ctx context.Context, h gs.Header, payload []byte) (keep bool, err error) {
	if h.MessageType == keyExchange && h.Property == 0 {
		return s.keyExchange(h, payload)
	}
	if h.Property == 2 && s.clientKey != nil && s.serverKey != nil {
		return s.encrypted(ctx, h, payload)
	}
	keep, err = s.plain(ctx, h, payload)
	if !keep && err == nil {
		s.log.Info("unhandled message", "peer", s.peerAddr, "type", fmt.Sprintf("0x%02x", h.MessageType))
	}
	return keep, err
}

func (s *session) keyExchange(h gs.Header, payload []byte) (bool, error) {
	plain, err := gs.XORDecrypt(payload)
	if err != nil {
		return false, err
	}
	fields, err := gs.Decode(plain)
	if err != nil {
		return false, err
	}
	if len(fields) != 2 || !(fields[0].Is("1") || fields[0].Is("2")) || !fields[1].IsList() ||
		len(fields[1].Items) != 3 || !fields[1].Items[2].IsBinary() {
		return false, errors.New("unrecognized key exchange structure")
	}
	blob := fields[1].Items[2].Bytes
	if fields[0].Text == "1" {
		public, err := gs.DecodePublicKey(blob)
		if err != nil {
			return false, err
		}
		s.gamePublic = public
		own, err := s.cfg.Key.PublicKey.Encode()
		if err != nil {
			return false, err
		}
		if err := s.reply(h, -1, gs.S("1"), gs.L(gs.S("1"), gs.S(strconv.Itoa(len(own))), gs.B(own))); err != nil {
			return false, err
		}
		s.log.Info("key exchange", "peer", s.peerAddr, "received", "public", "bits", public.Bits, "sent", "public")
		return true, nil
	}
	if s.gamePublic == nil {
		return false, errors.New("cipher key received before public key")
	}
	clientKey, err := s.cfg.Key.DecryptPKCS1v15(blob)
	if err != nil {
		return false, err
	}
	if len(clientKey) != 16 {
		return false, errors.New("unexpected client cipher key length")
	}
	serverKey, err := randomKey()
	if err != nil {
		return false, err
	}
	encrypted, err := s.gamePublic.EncryptPKCS1v15(cryptoRand, serverKey)
	if err != nil {
		return false, err
	}
	s.clientKey, s.serverKey = clientKey, serverKey
	if err := s.reply(h, -1, gs.S("2"), gs.L(gs.S("1"), gs.S(strconv.Itoa(len(encrypted))), gs.B(encrypted))); err != nil {
		return false, err
	}
	s.log.Info("key exchange", "peer", s.peerAddr, "received", "cipher-key", "sent", "cipher-key")
	return true, nil
}

func (s *session) encrypted(ctx context.Context, h gs.Header, payload []byte) (bool, error) {
	var fields []gs.Value
	decoded := false
	direction := ""
	for _, candidate := range []struct {
		name string
		key  []byte
	}{{"client", s.clientKey}, {"server", s.serverKey}} {
		plain, err := gs.DecryptPayload(candidate.key, payload)
		if err != nil {
			continue
		}
		if fields, err = gs.Decode(plain); err != nil {
			continue
		}
		decoded, direction = true, candidate.name
		break
	}
	if !decoded {
		s.log.Info("encrypted payload rejected with both key directions", "peer", s.peerAddr)
		return false, nil
	}
	s.log.Info("encrypted message", "peer", s.peerAddr, "type", fmt.Sprintf("0x%02x", h.MessageType),
		"key", direction, "decoded_fields", len(fields), "field_types", kinds(fields))
	switch {
	case h.MessageType == 1 && len(fields) == 7 && game.AllStrings(fields):
		if !s.allowAuth() {
			s.log.Info("account request throttled", "peer", s.peerAddr)
			return false, nil
		}
		// Product version, username, password, then four optional fields.
		problem := storage.CreationProblem(fields[1].Text, fields[2].Text)
		created := false
		if problem == "" {
			err := s.account(ctx, func(ctx context.Context) error {
				var err error
				created, err = s.cfg.Store.CreateAccount(ctx, fields[1].Text, fields[2].Text)
				return err
			})
			if err != nil {
				return false, err
			}
		}
		if created {
			if err := s.reply(h, opSuccess, gs.B([]byte{byte(h.MessageType)})); err != nil {
				return false, err
			}
			s.log.Info("account stored; experimental success response sent", "peer", s.peerAddr)
		} else {
			reason := problem
			if reason == "" {
				reason = "duplicate"
			}
			if failure := s.profile.AccountFailure(1, reason); failure != nil {
				if err := s.reply(h, opFailure, failure...); err != nil {
					return false, err
				}
				s.log.Info("account creation rejected; failure response sent", "game", s.info.Slug, "peer", s.peerAddr, "reason", reason)
			} else {
				s.log.Info("account creation refused; no failure response for this title", "peer", s.peerAddr, "reason", reason)
			}
		}
		// Python closed the connection after every account request.
		return false, nil

	case h.MessageType == 0x66 && len(fields) == 4 && game.AllStrings(fields[:3]) && fields[3].IsBinary():
		if !s.allowAuth() {
			s.log.Info("login request throttled", "peer", s.peerAddr)
			return false, nil
		}
		ok, err := s.verify(ctx, fields[0].Text, fields[1].Text)
		if err != nil {
			return false, err
		}
		if ok {
			if err := s.reply(h, opSuccess, gs.B([]byte{byte(h.MessageType)})); err != nil {
				return false, err
			}
			s.log.Info("local login accepted", "peer", s.peerAddr)
			s.loggedInUser = storage.Fold(fields[0].Text)
			s.st.Authenticated[rooms.Key{IP: s.peer, User: s.loggedInUser}] = s.now().Add(rooms.HandoffDuration)
			return true, nil
		}
		var exists bool
		if err := s.account(ctx, func(ctx context.Context) error {
			var err error
			_, exists, err = s.cfg.Store.FindAccount(ctx, fields[0].Text)
			return err
		}); err != nil {
			return false, err
		}
		reason := "unknown-account"
		if exists {
			reason = "password"
		}
		if failure := s.profile.AccountFailure(0x66, reason); failure != nil {
			if err := s.reply(h, opFailure, failure...); err != nil {
				return false, err
			}
			s.log.Info("local login rejected; failure response sent", "game", s.info.Slug, "peer", s.peerAddr, "reason", reason)
		} else {
			s.log.Info("local login rejected; failure response not implemented", "peer", s.peerAddr)
		}
		return false, nil

	case h.MessageType == 0x66 && len(fields) == 3 && game.AllStrings(fields) && s.local != s.cfg.WaitPort:
		if !s.allowAuth() {
			s.log.Info("launcher login throttled", "peer", s.peerAddr)
			return false, nil
		}
		// The launcher sends the sign-in username/password, then the version.
		ok, err := s.verify(ctx, fields[0].Text, fields[1].Text)
		if err != nil {
			return false, err
		}
		if ok {
			s.loggedInUser = storage.Fold(fields[0].Text)
			// Launcher callback 0x01d65440 needs a nested list with a string.
			if err := s.reply(h, opSuccess, gs.B([]byte{0x66}), gs.L(gs.S(""))); err != nil {
				return false, err
			}
			s.log.Info("launcher credentials accepted", "peer", s.peerAddr)
			return true, nil
		}
		s.log.Info("launcher credentials rejected", "peer", s.peerAddr)
		return false, nil

	case h.MessageType == 0x62 && s.waitUser != "" && s.info.ProfileCountryUpdate && len(fields) == 6 && game.AllStrings(fields):
		// R6 personal-info update; only the country (field 5) is stored.
		var stored bool
		if err := s.account(ctx, func(ctx context.Context) error {
			var err error
			stored, err = s.cfg.Store.SetCountry(ctx, s.waitUser, fields[5].Text)
			return err
		}); err != nil {
			return false, err
		}
		if err := s.reply(h, opSuccess, gs.B([]byte{0x62})); err != nil {
			return false, err
		}
		s.log.Info("profile update acknowledged", "game", s.info.Slug, "peer", s.peerAddr, "country_stored", stored,
			"field_bytes", byteLens(fields))
		return true, nil

	case h.MessageType == 0x62 && s.waitUser != "" && s.info.LobbyMembers && len(fields) == 6 && game.AllStrings(fields):
		// Brothers in Arms password change: not implemented, GSFAIL completes it.
		if err := s.reply(h, opFailure, gs.B([]byte{0x62})); err != nil {
			return false, err
		}
		s.log.Info("account update declined", "game", s.info.Slug, "peer", s.peerAddr)
		return true, nil
	}
	return false, nil
}

func (s *session) verify(ctx context.Context, username, password string) (bool, error) {
	var ok bool
	err := s.account(ctx, func(ctx context.Context) error {
		var err error
		ok, err = s.cfg.Store.VerifyAccount(ctx, username, password)
		return err
	})
	return ok, err
}

func (s *session) plain(ctx context.Context, h gs.Header, payload []byte) (bool, error) {
	proxyRoute := h.Sender == 8 && h.Receiver == 11 && s.info.HasProxyServices()
	if proxyRoute && h.Property == 0 && h.MessageType == 0x5d && len(payload) == 0 && s.proxyUser != "" && !s.proxyReady {
		ticket, err := s.cfg.Handoffs.Issue(s.peer, s.proxyUser)
		if err != nil {
			return false, err
		}
		if err := s.reply(h, opSuccess, gs.B([]byte{0x5d}), gs.L(gs.S(ticket), gs.S(s.cfg.WaitHost), gs.S(strconv.Itoa(s.cfg.WaitPort)))); err != nil {
			return false, err
		}
		s.log.Info("proxy redirect sent", "game", s.info.Slug, "peer", s.peerAddr)
		return true, nil
	}
	if proxyRoute && h.Property == 0 && h.MessageType == 0x3a && len(payload) == 0 && s.proxyReady {
		s.replyEmpty(h)
		s.log.Info("proxy heartbeat", "game", s.info.Slug, "peer", s.peerAddr)
		return true, nil
	}
	if h.Property == 0 && h.MessageType == 0x5c && len(payload) == 0 && s.waitUser != "" {
		// Friends-disconnect is separate from router logout.
		s.friendsLoggedIn = false
		s.releaseFriendChannel()
		s.log.Info("friends channel disconnected; sign-in session retained", "peer", s.peerAddr)
		return true, nil
	}
	if h.Property == 0 && h.MessageType == 0x54 && len(payload) == 0 && s.waitUser != "" && s.friendsLoggedIn {
		// Ignore list request; GSSUCCESS with only the operation ID completes it.
		if err := s.reply(h, opSuccess, gs.B([]byte{0x54})); err != nil {
			return false, err
		}
		if s.info.LobbyMembers {
			// R6 then adds each pushed 0x55 [name] to its ignore list.
			var listed []string
			if err := s.account(ctx, func(ctx context.Context) error {
				var err error
				listed, err = s.cfg.Store.Ignored(ctx, s.waitUser)
				return err
			}); err != nil {
				return false, err
			}
			for _, name := range listed {
				if err := s.reply(h, 0x55, gs.S(name)); err != nil {
					return false, err
				}
			}
			s.log.Info("ignore list sent", "game", s.info.Slug, "peer", s.peerAddr, "entries", len(listed))
			return true, nil
		}
		s.log.Info("empty ignore list completed", "game", s.info.Slug, "peer", s.peerAddr)
		return true, nil
	}
	if h.Property == 0 && h.MessageType == 0x3a && len(payload) == 0 && s.waitUser != "" {
		s.st.Authenticated[rooms.Key{IP: s.peer, User: storage.Fold(s.waitUser)}] = s.now().Add(rooms.HandoffDuration)
		// The retail reader times out after 180 s without received bytes.
		s.replyEmpty(h)
		s.log.Info("wait module heartbeat; empty STILLALIVE returned", "peer", s.peerAddr)
		return true, nil
	}
	if h.Property == 0 && h.MessageType == 0x5d && s.loggedInUser != "" {
		now := s.now()
		for key, expiry := range s.st.Pending {
			if !expiry.After(now) {
				delete(s.st.Pending, key)
			}
		}
		s.st.Pending[rooms.Key{IP: s.peer, User: s.loggedInUser}] = now.Add(rooms.HandoffDuration)
		port := []byte{byte(s.cfg.WaitPort), byte(s.cfg.WaitPort >> 8), 0, 0}
		if err := s.reply(h, opSuccess, gs.B([]byte{0x5d}), gs.L(gs.S(s.cfg.WaitHost), gs.B(port))); err != nil {
			return false, err
		}
		s.log.Info("wait module address sent", "peer", s.peerAddr)
		return true, nil
	}
	if h.Property != 0 || len(payload) == 0 {
		return false, nil
	}
	plain, err := gs.XORDecrypt(payload)
	if err != nil {
		return false, err
	}
	fields, err := gs.Decode(plain)
	if err != nil {
		return false, err
	}
	s.log.Info("plain message structure", "peer", s.peerAddr, "count", len(fields), "field_types", kinds(fields))
	return s.plainFields(ctx, h, fields, proxyRoute)
}

func (s *session) plainFields(ctx context.Context, h gs.Header, fields []gs.Value, proxyRoute bool) (bool, error) {
	t := h.MessageType
	if proxyRoute && t == 0x66 && s.proxyUser == "" && s.waitUser == "" && len(fields) == 2 && game.AllStrings(fields) {
		if !s.allowAuth() {
			s.log.Info("proxy login throttled", "game", s.info.Slug, "peer", s.peerAddr)
			return false, nil
		}
		// USERNAME/VERSION: redeem this account's prior verified selection.
		if !s.cfg.Handoffs.ConsumeLogin(s.peer, fields[0].Text, fields[1].Text) {
			s.log.Info("proxy login grant rejected", "game", s.info.Slug, "peer", s.peerAddr)
			return false, nil
		}
		s.proxyUser = storage.Fold(fields[0].Text)
		if err := s.reply(h, opSuccess, gs.B([]byte{0x66}), gs.L()); err != nil {
			return false, err
		}
		s.log.Info("proxy login grant accepted", "game", s.info.Slug, "peer", s.peerAddr)
		return true, nil
	}
	if proxyRoute && t == 0x4d && s.proxyUser == "" && s.waitUser == "" && len(fields) == 1 && fields[0].IsString() {
		user, ok := s.cfg.Handoffs.Redeem(s.peer, fields[0].Text)
		if !ok {
			s.log.Info("proxy ticket rejected", "game", s.info.Slug, "peer", s.peerAddr)
			return false, nil
		}
		s.proxyUser, s.proxyReady = user, true
		if err := s.reply(h, opSuccess, gs.B([]byte{0x4d}), gs.L()); err != nil {
			return false, err
		}
		s.log.Info("proxy ticket accepted", "game", s.info.Slug, "peer", s.peerAddr)
		return true, nil
	}
	if t == 0xcc && s.waitUser != "" && !proxyRoute {
		if s.directory == nil {
			return false, game.Unsupported(s.info.Slug, "proxy directory")
		}
		reply, err := s.directory.Reply(fields)
		if err != nil {
			return false, err
		}
		if len(fields) > 0 && fields[0].Is("2") {
			if err := s.cfg.Handoffs.AuthorizeLogin(s.peer, s.waitUser, s.info.SDKVersion); err != nil {
				return false, err
			}
		}
		if reply != nil {
			if err := s.reply(h, -1, reply...); err != nil {
				return false, err
			}
		}
		op := ""
		if len(fields) > 0 {
			op = valueShape(fields[0], 0, 4)
		}
		s.log.Info("proxy directory handled", "game", s.info.Slug, "peer", s.peerAddr, "operation", op)
		return true, nil
	}
	if proxyRoute && t == 0xcc && s.proxyReady {
		var reply []gs.Value
		if err := s.unlocked(ctx, func(ctx context.Context) error {
			var err error
			reply, err = s.cfg.QueryReply(ctx, fields, s.proxyUser)
			return err
		}); err != nil {
			return false, err
		}
		if err := s.reply(h, -1, reply...); err != nil {
			return false, err
		}
		s.log.Info("ranking result", "game", s.info.Slug, "peer", s.peerAddr, "request", shapes(fields, 8))
		return true, nil
	}
	if t == 0xd9 && s.local != s.cfg.WaitPort && s.loggedInUser != "" && len(fields) == 2 && game.AllStrings(fields) {
		// Launcher parent group records, followed by an implicit end.
		groups, err := s.profile.LauncherGroups()
		if err != nil {
			return false, err
		}
		if err := s.reply(h, opSuccess, gs.B([]byte{0xd9}), gs.L(groups...)); err != nil {
			return false, err
		}
		s.log.Info("experimental launcher parent list sent", "peer", s.peerAddr)
		return true, nil
	}
	if t == 0xd5 && s.local != s.cfg.WaitPort && s.loggedInUser != "" {
		if len(fields) == 3 && fields[2].IsList() {
			s.log.Info("registration structure", "peer", s.peerAddr, "field_types", kinds(fields[2].Items))
		}
		room, err := s.reg.Register(s.loggedInUser, s.peer, fields, s.profile)
		if err != nil {
			s.log.Info("registration rejected", "peer", s.peerAddr, "reason", err.Error())
			return false, nil
		}
		s.st.Pending[rooms.Key{IP: s.peer, User: s.loggedInUser}] = room.PendingUntil
		if err := s.reply(h, opSuccess, gs.B([]byte{0xd5}), gs.L(gs.S(s.cfg.WaitHost), gs.S(strconv.Itoa(s.cfg.WaitPort)), gs.S(room.IDString()), gs.S(""))); err != nil {
			return false, err
		}
		s.log.Info("local room registered; awaiting host login", "peer", s.peerAddr, "id", room.ID)
		return true, nil
	}

	switch {
	case t == 0x4d && len(fields) == 1 && fields[0].IsString() && s.clientKey != nil && s.serverKey != nil:
		if s.takeHandoff(fields[0].Text) {
			if err := s.reply(h, opSuccess, gs.B([]byte{0x4d})); err != nil {
				return false, err
			}
			s.waitUser = fields[0].Text
			s.log.Info("wait module login accepted", "peer", s.peerAddr)
			return true, nil
		}
		s.log.Info("wait module login rejected: no pending handoff", "peer", s.peerAddr)
		return false, nil

	case t == 0xd2 && len(fields) >= 2 && fields[0].IsString() && (fields[1].IsString() || fields[1].IsBinary()):
		return s.lobbyLogin(h, fields)

	case t == 0xde && s.waitUser != "":
		notices, err := s.profile.LoginNotices(fields)
		if err != nil {
			return false, err
		}
		if err := s.reply(h, opSuccess, gs.B([]byte{0xde}), gs.L(notices...)); err != nil {
			return false, err
		}
		s.log.Info("login notices sent", "game", s.info.Slug, "peer", s.peerAddr)
		return true, nil

	case t == 0x13 && s.waitUser != "" && len(fields) == 1 && fields[0].IsString() && storage.Fold(fields[0].Text) == storage.Fold(s.waitUser):
		profile := game.Strs(s.profile.PlayerInfoID(s.waitUser), s.waitUser, "", "", "", "", "")
		if s.info.LobbyMembers {
			// Field 4 is the country shown in Personal Settings.
			var country string
			if err := s.account(ctx, func(ctx context.Context) error {
				var err error
				country, err = s.cfg.Store.Country(ctx, s.waitUser)
				return err
			}); err != nil {
				return false, err
			}
			profile[4] = gs.S(country)
		}
		if err := s.reply(h, opSuccess, gs.B([]byte{0x13}), gs.L(profile...)); err != nil {
			return false, err
		}
		s.log.Info("player info sent", "peer", s.peerAddr, "field_bytes", byteLens(profile))
		return true, nil

	case t == 0x08 && s.waitUser != "" && s.info.LobbyMembers && len(fields) == 7 && game.AllStrings(fields):
		return s.playerSearch(ctx, h, fields)

	case t == 0x13 && s.waitUser != "" && s.info.LobbyMembers && len(fields) == 1 && fields[0].IsString():
		return s.memberInfo(ctx, h, fields[0].Text)

	case t == 0x4e && s.waitUser != "" && len(fields) == 2 && fields[0].IsBinary() && len(fields[0].Bytes) == 4 &&
		fields[1].IsBinary() && len(fields[1].Bytes) == 4:
		return s.friendsLogin(ctx, h)

	case t == 0x4b && s.waitUser != "" && s.friendsLoggedIn && s.info.LobbyMembers && len(fields) == 3 &&
		fields[0].IsString() && fields[1].IsString() && fields[2].IsBinary() && len(fields[2].Bytes) == 4:
		return s.addFriend(ctx, h, fields[0].Text, fields[1].Text)

	case t == 0x58 && s.waitUser != "" && s.friendsLoggedIn && s.info.LobbyMembers && len(fields) == 2 &&
		fields[0].IsList() && len(fields[0].Items) > 0 && len(fields[0].Items) <= 20 && game.AllStrings(fields[0].Items) &&
		fields[1].IsString():
		return s.message(ctx, h, fields[0].Items, fields[1].Text)

	case (t == 0x4f || t == 0x50) && s.waitUser != "" && s.friendsLoggedIn && s.info.LobbyMembers && len(fields) == 1 && fields[0].IsString():
		return s.ignore(ctx, h, fields[0].Text)

	case t == 0x4c && s.waitUser != "" && s.friendsLoggedIn && s.info.LobbyMembers && len(fields) == 1 && fields[0].IsString():
		return s.removeFriend(ctx, h, fields[0].Text)

	case t == 0xd1 && s.waitUser != "" && len(fields) == 2 && fields[0].IsString() && fields[1].IsList() &&
		game.IsDecimal(fields[0].Text) && len(fields[0].Text) <= 3:
		return s.lobbyRequest(ctx, h, fields)
	}
	return false, nil
}

// takeHandoff consumes this IP's pending handoff for a user, if unexpired.
func (s *session) takeHandoff(user string) bool {
	key := rooms.Key{IP: s.peer, User: storage.Fold(user)}
	expiry, ok := s.st.Pending[key]
	delete(s.st.Pending, key)
	return ok && expiry.After(s.now())
}

func (s *session) lobbyLogin(h gs.Header, fields []gs.Value) (bool, error) {
	var err error
	if len(fields) == 2 {
		err = s.requireRooms()
	} else {
		err = s.requireDiscovery()
	}
	if err != nil {
		return false, err
	}
	if !s.takeHandoff(fields[0].Text) {
		s.log.Info("lobby server login rejected: no pending handoff", "peer", s.peerAddr)
		return false, nil
	}
	if len(fields) == 2 {
		if !fields[1].IsString() || !game.IsDecimal(fields[1].Text) {
			s.log.Info("host lobby login rejected: invalid room id", "peer", s.peerAddr)
			return false, nil
		}
		id, err := strconv.Atoi(fields[1].Text)
		if err != nil {
			return false, nil
		}
		candidate := s.reg.Activate(id, storage.Fold(fields[0].Text), s.peer, s.info.Product)
		if candidate == nil {
			s.log.Info("host lobby login rejected: room ownership mismatch", "peer", s.peerAddr)
			return false, nil
		}
		if s.hostRoom != nil && s.hostRoom != candidate {
			s.reg.UnbindHost(s.hostRoom, s)
		}
		s.hostRoom = candidate
		s.reg.BindHost(candidate, storage.Fold(fields[0].Text), s.peer, s)
	}
	if err := s.reply(h, opSuccess, gs.S("210"), gs.L(fields[1])); err != nil {
		return false, err
	}
	s.waitUser = fields[0].Text
	s.log.Info("lobby server login accepted", "peer", s.peerAddr)
	s.lobbyLoggedIn = true
	s.joinedParent = false
	s.parentInfo = nil
	return true, nil
}

func (s *session) requireRooms() error {
	if !s.info.SupportsRooms {
		return game.Unsupported(s.info.Slug, "room operations")
	}
	return nil
}

func (s *session) requireDiscovery() error {
	if !s.info.SupportsDiscovery && !s.info.SupportsRooms {
		return game.Unsupported(s.info.Slug, "discovery")
	}
	return nil
}

func (s *session) playerSearch(ctx context.Context, h gs.Header, fields []gs.Value) (bool, error) {
	// One result per 0x26 [name, u32 status, product]; 0x27 code 0x30 ends.
	var names []string
	if err := s.account(ctx, func(ctx context.Context) error {
		var err error
		names, err = s.cfg.Store.SearchAccounts(ctx, fields[0].Text, 20)
		return err
	}); err != nil {
		return false, err
	}
	sent := 0
	for _, name := range names {
		if storage.Fold(name) == storage.Fold(s.waitUser) {
			continue
		}
		status, product := s.presence(name)
		if err := s.reply(h, opSuccess, gs.B([]byte{0x08}), gs.L(gs.S(name), u32(uint32(status)), gs.S(product))); err != nil {
			return false, err
		}
		sent++
	}
	if err := s.reply(h, opFailure, gs.B([]byte{0x08}), gs.L(u32(0x30))); err != nil {
		return false, err
	}
	s.log.Info("player search answered", "game", s.info.Slug, "peer", s.peerAddr, "results", sent)
	return true, nil
}

func (s *session) memberInfo(ctx context.Context, h gs.Header, name string) (bool, error) {
	var known string
	if name != "" {
		for _, m := range s.reg.LobbyMembers(s.info.Product, nil) {
			if storage.Fold(m.Name) == storage.Fold(name) {
				known = m.Name
				break
			}
		}
		if known == "" {
			// Search results and friends need not be online.
			if err := s.account(ctx, func(ctx context.Context) error {
				found, ok, err := s.cfg.Store.FindAccount(ctx, name)
				if ok {
					known = found
				}
				return err
			}); err != nil {
				return false, err
			}
		}
	}
	if known == "" {
		if err := s.reply(h, opFailure, gs.B([]byte{0x13}), gs.L(gs.B(make([]byte, 4)))); err != nil {
			return false, err
		}
		s.log.Info("player info unavailable", "game", s.info.Slug, "peer", s.peerAddr, "name_bytes", len(name))
		return true, nil
	}
	var country string
	if err := s.account(ctx, func(ctx context.Context) error {
		var err error
		country, err = s.cfg.Store.Country(ctx, known)
		return err
	}); err != nil {
		return false, err
	}
	profile := game.Strs(s.profile.PlayerInfoID(known), known, "", "", country, "", "")
	if err := s.reply(h, opSuccess, gs.B([]byte{0x13}), gs.L(profile...)); err != nil {
		return false, err
	}
	s.log.Info("member player info sent", "game", s.info.Slug, "peer", s.peerAddr, "field_bytes", byteLens(profile))
	return true, nil
}

func (s *session) friendsLogin(ctx context.Context, h gs.Header) (bool, error) {
	key := storage.Fold(s.waitUser)
	if s.info.LobbyMembers {
		// Registered before the reply so a message sent right after is deliverable.
		s.reg.FriendChannels[key] = rooms.FriendChannel{Conn: s, Push: s.waitPush}
		s.reg.ChatHosts[key] = s.peer
	}
	if err := s.reply(h, opSuccess, gs.B([]byte{0x4e})); err != nil {
		return false, err
	}
	if s.info.LobbyMembers {
		var listed []storage.Friend
		if err := s.account(ctx, func(ctx context.Context) error {
			var err error
			listed, err = s.cfg.Store.Friends(ctx, s.waitUser)
			return err
		}); err != nil {
			return false, err
		}
		entries := map[string]rooms.Friend{}
		for _, f := range listed {
			if err := s.reply(h, 0x4a, s.friendRecord(f.Name, f.Group)...); err != nil {
				return false, err
			}
			entries[storage.Fold(f.Name)] = rooms.Friend{Name: f.Name, Group: f.Group}
		}
		s.reg.FriendLists[key] = entries
		s.log.Info("friends list sent", "game", s.info.Slug, "peer", s.peerAddr, "friends", len(listed))
		s.notifyPresence(s.waitUser)
	}
	s.friendsLoggedIn = true
	s.log.Info("experimental friends login accepted", "peer", s.peerAddr)
	return true, nil
}

func (s *session) addFriend(ctx context.Context, h gs.Header, name, group string) (bool, error) {
	var added string
	var ok bool
	if err := s.account(ctx, func(ctx context.Context) error {
		var err error
		added, ok, err = s.cfg.Store.AddFriend(ctx, s.waitUser, name, group)
		return err
	}); err != nil {
		return false, err
	}
	if !ok {
		if err := s.reply(h, opFailure, gs.B([]byte{0x4b}), gs.L(gs.B(make([]byte, 4)))); err != nil {
			return false, err
		}
	} else {
		if err := s.reply(h, opSuccess, gs.B([]byte{0x4b}), gs.S(added)); err != nil {
			return false, err
		}
		key := storage.Fold(s.waitUser)
		if s.reg.FriendLists[key] == nil {
			s.reg.FriendLists[key] = map[string]rooms.Friend{}
		}
		s.reg.FriendLists[key][storage.Fold(added)] = rooms.Friend{Name: added, Group: group}
		if err := s.reply(h, 0x4a, s.friendRecord(added, group)...); err != nil {
			return false, err
		}
	}
	s.log.Info("friend add", "game", s.info.Slug, "peer", s.peerAddr, "added", ok)
	return true, nil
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
		r, size := decodeRune(raw)
		if r >= 0 {
			out = append(out, r)
		}
		raw = raw[size:]
	}
	return string(out)
}

func (s *session) message(ctx context.Context, h gs.Header, recipients []gs.Value, text string) (bool, error) {
	text = truncateUTF8(text, 255)
	undelivered := ""
	withheld := 0
	for _, r := range recipients {
		channel, ok := s.reg.FriendChannels[storage.Fold(r.Text)]
		if !ok {
			if undelivered == "" {
				undelivered = r.Text
			}
			continue
		}
		var ignoring map[string]bool
		if err := s.account(ctx, func(ctx context.Context) error {
			var err error
			ignoring, err = s.cfg.Store.Ignoring(ctx, r.Text, []string{s.waitUser})
			return err
		}); err != nil {
			return false, err
		}
		if ignoring[storage.Fold(s.waitUser)] {
			// Dropped without telling the sender.
			withheld++
			continue
		}
		channel.Push(0x65, game.Strs(s.waitUser, text, s.messageTime()))
	}
	var err error
	if undelivered == "" {
		err = s.reply(h, opSuccess, gs.B([]byte{0x58}), recipients[0])
	} else {
		err = s.reply(h, opFailure, gs.B([]byte{0x58}), gs.L(gs.B(make([]byte, 4)), gs.S(undelivered)))
	}
	if err != nil {
		return false, err
	}
	s.log.Info("friend message", "game", s.info.Slug, "peer", s.peerAddr, "recipients", len(recipients),
		"delivered", undelivered == "", "withheld", withheld)
	return true, nil
}

func (s *session) ignore(ctx context.Context, h gs.Header, target string) (bool, error) {
	adding := h.MessageType == 0x4f
	name, done := target, false
	if err := s.account(ctx, func(ctx context.Context) error {
		var err error
		if adding {
			name, done, err = s.cfg.Store.AddIgnored(ctx, s.waitUser, target)
		} else {
			done, err = s.cfg.Store.RemoveIgnored(ctx, s.waitUser, target)
		}
		return err
	}); err != nil {
		return false, err
	}
	op := gs.B([]byte{byte(h.MessageType)})
	var err error
	if done {
		err = s.reply(h, opSuccess, op, gs.L(gs.S(name)))
	} else {
		err = s.reply(h, opFailure, op, gs.L(gs.B(make([]byte, 4)), gs.L(gs.S(target))))
	}
	if err != nil {
		return false, err
	}
	action := "remove"
	if adding {
		action = "add"
	}
	s.log.Info("ignore "+action, "game", s.info.Slug, "peer", s.peerAddr, "done", done)
	return true, nil
}

func (s *session) removeFriend(ctx context.Context, h gs.Header, name string) (bool, error) {
	var removed bool
	if err := s.account(ctx, func(ctx context.Context) error {
		var err error
		removed, err = s.cfg.Store.RemoveFriend(ctx, s.waitUser, name)
		return err
	}); err != nil {
		return false, err
	}
	var err error
	if removed {
		if list := s.reg.FriendLists[storage.Fold(s.waitUser)]; list != nil {
			delete(list, storage.Fold(name))
		}
		err = s.reply(h, opSuccess, gs.B([]byte{0x4c}), gs.S(name))
	} else {
		err = s.reply(h, opFailure, gs.B([]byte{0x4c}), gs.L(gs.B(make([]byte, 4))))
	}
	if err != nil {
		return false, err
	}
	s.log.Info("friend remove", "game", s.info.Slug, "peer", s.peerAddr, "removed", removed)
	return true, nil
}
