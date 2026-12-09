// Package router is the Router: connectivity and sign-in. It owns the key
// exchange (0xdb), the encrypted account requests (0x01 new user, 0x66 local
// and launcher login), the wait-module address (0x5d), the wait-module login
// (0x4d), its heartbeat (0x3a) and login notices (0xde), and the sign-in
// handoffs a verified login grants to the wait module, the lobby server and
// host channels.
package router

import (
	"context"
	"crypto/rand"
	"errors"
	"strconv"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

// Options are a title's router hooks.
type Options struct {
	// AccountFailure is the GSFAIL body for a refused account request
	// (messageType 1 or 0x66; reason "duplicate", "unknown-account",
	// "password" or a storage.CreationProblem). Nil, or a nil result, sends
	// no failure reply: the connection just closes.
	AccountFailure func(messageType int, reason string) []gs.Value
	// Notices answers the wait module's login-notices request (0xde). An
	// error closes the connection. Nil leaves login notices unsupported.
	Notices func(fields []gs.Value) ([]gs.Value, error)
}

// Service is one runtime's router.
type Service struct {
	rt       *service.Runtime
	key      *gs.PrivateKey
	opts     Options
	handoffs *Handoffs
}

// session is the router's per-connection state.
type session struct {
	gamePublic *gs.PublicKey
}

var sessionKey = service.NewKey[session]("router")

// cryptoRand is the key-exchange randomness source.
var cryptoRand = rand.Reader

// New registers the router's handlers in rt. key is the router's RSA key.
func New(rt *service.Runtime, key *gs.PrivateKey, opts Options) *Service {
	r := &Service{rt: rt, key: key, opts: opts, handoffs: NewHandoffs(rt.Now)}
	rt.Handle(0xdb, r.keyExchange)
	rt.HandleEncrypted(0x01, r.createAccount)
	rt.HandleEncrypted(0x66, r.login)
	rt.Handle(0x5d, r.waitAddress)
	rt.Handle(0x4d, r.waitLogin)
	rt.Handle(0x3a, r.heartbeat)
	rt.Handle(0xde, r.loginNotices)
	return r
}

// Handoffs are this runtime's pending sign-in handoffs.
func (r *Service) Handoffs() *Handoffs { return r.handoffs }

func (r *Service) slug() string { return r.rt.Info.Slug }

func (r *Service) keyExchange(_ context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
	fields, err := m.Fields()
	if err != nil {
		return service.Close, err
	}
	if len(fields) != 2 || !(fields[0].Is("1") || fields[0].Is("2")) || !fields[1].IsList() ||
		len(fields[1].Items) != 3 || !fields[1].Items[2].IsBinary() {
		return service.Close, errors.New("unrecognized key exchange structure")
	}
	st := service.State(s, sessionKey)
	blob := fields[1].Items[2].Bytes
	if fields[0].Text == "1" {
		public, err := gs.DecodePublicKey(blob)
		if err != nil {
			return service.Close, err
		}
		st.gamePublic = public
		own, err := r.key.PublicKey.Encode()
		if err != nil {
			return service.Close, err
		}
		if err := s.Reply(m.Header, -1, gs.S("1"), gs.L(gs.S("1"), gs.S(strconv.Itoa(len(own))), gs.B(own))); err != nil {
			return service.Close, err
		}
		s.Log.Debug("key exchange", "step", "public", "bits", public.Bits)
		return service.Keep, nil
	}
	if st.gamePublic == nil {
		return service.Close, errors.New("cipher key received before public key")
	}
	clientKey, err := r.key.DecryptPKCS1v15(blob)
	if err != nil {
		return service.Close, err
	}
	if len(clientKey) != 16 {
		return service.Close, errors.New("unexpected client cipher key length")
	}
	serverKey := make([]byte, 16)
	if _, err := rand.Read(serverKey); err != nil {
		return service.Close, err
	}
	encrypted, err := st.gamePublic.EncryptPKCS1v15(cryptoRand, serverKey)
	if err != nil {
		return service.Close, err
	}
	s.SetCiphers(clientKey, serverKey)
	if err := s.Reply(m.Header, -1, gs.S("2"), gs.L(gs.S("1"), gs.S(strconv.Itoa(len(encrypted))), gs.B(encrypted))); err != nil {
		return service.Close, err
	}
	s.Log.Debug("key exchange", "step", "cipher-key")
	return service.Keep, nil
}

func (r *Service) createAccount(ctx context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
	fields, _ := m.Fields()
	if len(fields) != 7 || !game.AllStrings(fields) {
		return service.Pass, nil
	}
	if !s.AllowAuthentication() {
		s.Log.Warn("account request throttled", "user", fields[1].Text)
		return service.Close, nil
	}
	// Product version, username, password, then four optional fields.
	problem := storage.CreationProblem(fields[1].Text, fields[2].Text)
	created := false
	if problem == "" {
		err := s.Storage(ctx, func(ctx context.Context) error {
			var err error
			created, err = r.rt.Store.CreateAccount(ctx, fields[1].Text, fields[2].Text)
			return err
		})
		if err != nil {
			return service.Close, err
		}
	}
	if created {
		if err := s.Reply(m.Header, service.Success, gs.B([]byte{byte(m.Header.MessageType)})); err != nil {
			return service.Close, err
		}
		s.Log.Info("account created", "user", fields[1].Text)
		return service.Keep, nil
	}
	reason := problem
	if reason == "" {
		reason = "duplicate"
	}
	if failure := r.failure(1, reason); failure != nil {
		if err := s.Reply(m.Header, service.Failure, failure...); err != nil {
			return service.Close, err
		}
		s.Log.Info("account refused", "user", fields[1].Text, "reason", reason, "reply", true)
		return service.Keep, nil
	}
	s.Log.Info("account refused", "user", fields[1].Text, "reason", reason, "reply", false)
	// An answered request keeps the connection: R6 queues the reply and reads it on its next tick
	// only while the connection is up (0x0040d990 -> 0x0040d3a0 tears down a closed router
	// connection first), so closing right after the reply can lose it on a slow client. The game
	// closes the connection itself; the idle timeout covers one that does not. A request the title
	// does not answer closes, as in the Python service. See docs/services/router.md.
	return service.Close, nil
}

func (r *Service) failure(messageType int, reason string) []gs.Value {
	if r.opts.AccountFailure == nil {
		return nil
	}
	return r.opts.AccountFailure(messageType, reason)
}

func (r *Service) verify(ctx context.Context, s *service.Session, username, password string) (bool, error) {
	var ok bool
	err := s.Storage(ctx, func(ctx context.Context) error {
		var err error
		ok, err = r.rt.Store.VerifyAccount(ctx, username, password)
		return err
	})
	return ok, err
}

func (r *Service) login(ctx context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
	fields, _ := m.Fields()
	switch {
	case len(fields) == 4 && game.AllStrings(fields[:3]) && fields[3].IsBinary():
		return r.localLogin(ctx, s, m.Header, fields)
	case len(fields) == 3 && game.AllStrings(fields) && s.OnLauncher():
		return r.launcherLogin(ctx, s, m.Header, fields)
	}
	return service.Pass, nil
}

func (r *Service) localLogin(ctx context.Context, s *service.Session, h gs.Header, fields []gs.Value) (service.Outcome, error) {
	if !s.AllowAuthentication() {
		s.Log.Warn("login throttled", "via", "router", "user", fields[0].Text)
		return service.Close, nil
	}
	ok, err := r.verify(ctx, s, fields[0].Text, fields[1].Text)
	if err != nil {
		return service.Close, err
	}
	if ok {
		if err := s.Reply(h, service.Success, gs.B([]byte{byte(h.MessageType)})); err != nil {
			return service.Close, err
		}
		s.Account = storage.Fold(fields[0].Text)
		s.Identify(fields[0].Text)
		s.Log.Info("login accepted", "via", "router")
		r.handoffs.Authenticate(s.Peer, s.Account)
		return service.Keep, nil
	}
	reason, err := r.rejection(ctx, s, fields[0].Text)
	if err != nil {
		return service.Close, err
	}
	failure := r.failure(0x66, reason)
	if failure != nil {
		if err := s.Reply(h, service.Failure, failure...); err != nil {
			return service.Close, err
		}
	}
	s.Log.Info("login rejected", "via", "router", "user", fields[0].Text, "reason", reason, "reply", failure != nil)
	return service.Close, nil
}

// rejection names why a login for username failed verification:
// "unknown-account" or "password".
func (r *Service) rejection(ctx context.Context, s *service.Session, username string) (string, error) {
	var exists bool
	if err := s.Storage(ctx, func(ctx context.Context) error {
		var err error
		_, exists, err = r.rt.Store.FindAccount(ctx, username)
		return err
	}); err != nil {
		return "", err
	}
	if exists {
		return "password", nil
	}
	return "unknown-account", nil
}

func (r *Service) launcherLogin(ctx context.Context, s *service.Session, h gs.Header, fields []gs.Value) (service.Outcome, error) {
	if !s.AllowAuthentication() {
		s.Log.Warn("login throttled", "via", "launcher", "user", fields[0].Text)
		return service.Close, nil
	}
	// The launcher sends the sign-in username/password, then the version.
	ok, err := r.verify(ctx, s, fields[0].Text, fields[1].Text)
	if err != nil {
		return service.Close, err
	}
	if !ok {
		reason, err := r.rejection(ctx, s, fields[0].Text)
		if err != nil {
			return service.Close, err
		}
		s.Log.Info("login rejected", "via", "launcher", "user", fields[0].Text, "reason", reason, "reply", false)
		return service.Close, nil
	}
	s.Account = storage.Fold(fields[0].Text)
	s.Identify(fields[0].Text)
	// Launcher callback 0x01d65440 needs a nested list with a string.
	if err := s.Reply(h, service.Success, gs.B([]byte{0x66}), gs.L(gs.S(""))); err != nil {
		return service.Close, err
	}
	s.Log.Info("login accepted", "via", "launcher")
	return service.Keep, nil
}

// waitAddress answers a signed-in router connection's request for the wait
// module's address and grants the wait-module handoff.
func (r *Service) waitAddress(_ context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
	if s.Account == "" {
		return service.Pass, nil
	}
	r.handoffs.Prune()
	r.handoffs.GrantDefault(s.Peer, s.Account)
	port := []byte{byte(r.rt.WaitPort), byte(r.rt.WaitPort >> 8), 0, 0}
	if err := s.Reply(m.Header, service.Success, gs.B([]byte{0x5d}), gs.L(gs.S(r.rt.WaitHost), gs.B(port))); err != nil {
		return service.Close, err
	}
	s.Log.Info("handoff granted", "service", "wait-module", "wait_host", r.rt.WaitHost, "wait_port", r.rt.WaitPort)
	return service.Keep, nil
}

func (r *Service) waitLogin(_ context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
	if m.Empty() {
		return service.Pass, nil
	}
	fields, err := m.Fields()
	if err != nil {
		return service.Close, err
	}
	if len(fields) != 1 || !fields[0].IsString() || !s.HasCiphers() {
		return service.Pass, nil
	}
	if !r.handoffs.Take(s.Peer, fields[0].Text) {
		s.Log.Info("wait module login rejected", "user", fields[0].Text, "reason", "no-handoff")
		return service.Close, nil
	}
	if err := s.Reply(m.Header, service.Success, gs.B([]byte{0x4d})); err != nil {
		return service.Close, err
	}
	s.SetUser(fields[0].Text)
	s.Log.Info("handoff redeemed", "service", "wait-module")
	return service.Keep, nil
}

func (r *Service) heartbeat(_ context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
	if !m.Empty() || s.User == "" {
		return service.Pass, nil
	}
	r.handoffs.Authenticate(s.Peer, s.User)
	// The retail reader times out after 180 s without received bytes.
	s.ReplyEmpty(m.Header)
	s.Log.Debug("wait module heartbeat")
	return service.Keep, nil
}

func (r *Service) loginNotices(_ context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
	if m.Empty() || s.User == "" {
		return service.Pass, nil
	}
	fields, err := m.Fields()
	if err != nil {
		return service.Close, err
	}
	if r.opts.Notices == nil {
		return service.Close, game.Unsupported(r.slug(), "login notices")
	}
	notices, err := r.opts.Notices(fields)
	if err != nil {
		return service.Close, err
	}
	if err := s.Reply(m.Header, service.Success, gs.B([]byte{0xde}), gs.L(notices...)); err != nil {
		return service.Close, err
	}
	s.Log.Debug("login notices sent", "notices", len(notices))
	return service.Keep, nil
}
