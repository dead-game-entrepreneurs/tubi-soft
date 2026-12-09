package lobby

import (
	"context"
	"strconv"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

// fields decodes a plain message with a body; an empty body is not ours.
func fields(m *service.Message) ([]gs.Value, bool, error) {
	if m.Empty() {
		return nil, false, nil
	}
	f, err := m.Fields()
	if err != nil {
		return nil, false, err
	}
	return f, true, nil
}

// handleLogin is 0xd2, the lobby-server login ([user, room] host, [user, lobby, ...] client);
// it redeems the router's handoff. See docs/services/lobby.md#messages-it-owns.
func (l *Service) handleLogin(_ context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
	f, ok, err := fields(m)
	if err != nil {
		return service.Close, err
	}
	if !ok || len(f) < 2 || !f[0].IsString() || !(f[1].IsString() || f[1].IsBinary()) {
		return service.Pass, nil
	}
	h := m.Header
	if len(f) == 2 {
		err = l.requireRooms()
	} else {
		err = l.requireDiscovery()
	}
	if err != nil {
		return service.Close, err
	}
	if s.User != "" && storage.Fold(s.User) != storage.Fold(f[0].Text) {
		// Rooms and members are keyed by the signed-in account; a connection keeps one.
		s.Log.Info("lobby login rejected", "user", f[0].Text, "reason", "account-change")
		return service.Close, nil
	}
	if !l.handoffs.Take(s.Peer, f[0].Text) {
		s.Log.Info("lobby login rejected", "user", f[0].Text, "reason", "no-handoff")
		return service.Close, nil
	}
	st := state(s)
	if len(f) == 2 {
		if !f[1].IsString() || !isDecimal(f[1].Text) {
			s.Log.Info("lobby login rejected", "user", f[0].Text, "reason", "invalid-room-id")
			return service.Close, nil
		}
		id, err := strconv.Atoi(f[1].Text)
		if err != nil {
			return service.Close, nil
		}
		owner := storage.Fold(f[0].Text)
		candidate := l.Activate(id, owner, s.Peer)
		if candidate == nil {
			s.Log.Info("lobby login rejected", "user", f[0].Text, "room", id, "reason", "not-room-owner")
			return service.Close, nil
		}
		if st.hostRoom != nil && st.hostRoom != candidate {
			l.UnbindHost(st.hostRoom, s)
		}
		st.hostRoom = candidate
		l.BindHost(candidate, owner, s.Peer, s)
	}
	if err := s.Reply(h, service.Success, gs.S("210"), gs.L(f[1])); err != nil {
		return service.Close, err
	}
	s.SetUser(f[0].Text)
	if st.hostRoom != nil && len(f) == 2 {
		s.Log.Info("lobby login accepted", "room", st.hostRoom.ID, "role", "host")
	} else {
		s.Log.Info("lobby login accepted", "role", "client")
	}
	st.lobbyLoggedIn = true
	st.joinedParent = false
	st.parentInfo = nil
	return service.Keep, nil
}

// handleGroups is the launcher's 0xd9: parent group records, followed by an
// implicit end.
func (l *Service) handleGroups(_ context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
	if !s.OnLauncher() || s.Account == "" {
		return service.Pass, nil
	}
	f, ok, err := fields(m)
	if err != nil {
		return service.Close, err
	}
	if !ok || len(f) != 2 || !allStrings(f) {
		return service.Pass, nil
	}
	groups, err := l.opts.Codec.LauncherGroups()
	if err != nil {
		return service.Close, err
	}
	if err := s.Reply(m.Header, service.Success, gs.B([]byte{0xd9}), gs.L(groups...)); err != nil {
		return service.Close, err
	}
	s.Log.Debug("launcher parent list sent")
	return service.Keep, nil
}

// handleRegistration is the launcher's 0xd5 room registration; the granted handoff lets the
// host's lobby or host-channel login activate it. See docs/services/lobby.md#messages-it-owns.
func (l *Service) handleRegistration(_ context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
	if !s.OnLauncher() || s.Account == "" {
		return service.Pass, nil
	}
	f, ok, err := fields(m)
	if err != nil {
		return service.Close, err
	}
	if !ok {
		return service.Pass, nil
	}
	if len(f) == 3 && f[2].IsList() {
		s.Log.Debug("registration structure", "field_types", kinds(f[2].Items))
	}
	if l.opts.LobbyCreate {
		// These titles create rooms with operation 12; no host login can redeem a launcher room.
		s.Log.Info("room registration rejected", "reason", "lobby-created-rooms")
		return service.Close, nil
	}
	room, err := l.Register(s.Account, s.Peer, f)
	if err != nil {
		s.Log.Info("room registration rejected", "reason", err.Error())
		return service.Close, nil
	}
	l.handoffs.Grant(s.Peer, s.Account, room.PendingUntil)
	if err := s.Reply(m.Header, service.Success, gs.B([]byte{0xd5}), gs.L(gs.S(l.rt.WaitHost),
		gs.S(strconv.Itoa(l.rt.WaitPort)), gs.S(room.IDString()), gs.S(""))); err != nil {
		return service.Close, err
	}
	s.Log.Info("room registered", "room", room.ID, "owner", room.OwnerLabel(), "max_players", room.MaxPlayers,
		"game_port", room.GamePort, "protected", room.Password != "")
	return service.Keep, nil
}
