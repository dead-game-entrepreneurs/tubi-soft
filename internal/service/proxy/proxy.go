// Package proxy is the Proxy: ladders and persistent data. It answers the
// service directory (0xcc) on the authenticated wait connection and owns the
// proxy route (sender 8 to receiver 11) on the router's listener: the proxy
// login (0x66), the redirect (0x5d) and its ticket (0x4d), heartbeats (0x3a)
// and ranking queries (0xcc).
//
// Title-specific service names and result schemas belong to the title. No
// credentials, peer addresses, tickets or query contents are persisted.
package proxy

import (
	"context"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

// Options are a title's proxy configuration.
type Options struct {
	// Services are the directory's service names (GR2: "ladderquery"). The
	// proxy route exists only when there is at least one.
	Services []string
	// SDKVersion is the version a proxy login presents after selection.
	SDKVersion string
	// Rankings builds the ranking table for a query's inner fields (the
	// query envelope is validated first). An error closes the connection;
	// nil leaves ranking queries unsupported.
	Rankings func(ctx context.Context, fields []gs.Value, username string) ([]gs.Value, error)
}

// Service is one runtime's proxy.
type Service struct {
	rt       *service.Runtime
	opts     Options
	handoffs *Handoffs
}

// session is the proxy's per-connection state.
type session struct {
	// user is the case-folded proxy account; ready marks a redeemed ticket.
	user      string
	ready     bool
	directory *Directory
}

var sessionKey = service.NewKey[session]("proxy")

// New registers the proxy's handlers in rt. Register it before the router:
// it Passes 0x5d, 0x3a and 0x4d it does not own.
func New(rt *service.Runtime, opts Options) *Service {
	p := &Service{rt: rt, opts: opts, handoffs: NewHandoffs()}
	p.handoffs.Now = rt.Now
	rt.Handle(0x5d, p.redirect)
	rt.Handle(0x3a, p.heartbeat)
	rt.Handle(0x66, p.login)
	rt.Handle(0x4d, p.ticket)
	rt.Handle(0xcc, p.query)
	return p
}

// Handoffs are this runtime's proxy tickets and login authorizations.
func (p *Service) Handoffs() *Handoffs { return p.handoffs }

func (p *Service) slug() string { return p.rt.Info.Slug }

func (p *Service) route(m *service.Message) bool {
	sender, receiver := m.Route()
	return sender == 8 && receiver == 11 && len(p.opts.Services) > 0
}

func (p *Service) state(s *service.Session) *session {
	st := service.State(s, sessionKey)
	if st.directory == nil {
		st.directory = NewDirectory(p.opts.Services, p.rt.WaitHost, p.rt.WaitPort)
	}
	return st
}

func (p *Service) redirect(_ context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
	st := p.state(s)
	if !p.route(m) || !m.Empty() || st.user == "" || st.ready {
		return service.Pass, nil
	}
	ticket, err := p.handoffs.Issue(s.Peer, st.user)
	if err != nil {
		return service.Close, err
	}
	if err := s.Reply(m.Header, service.Success, gs.B([]byte{0x5d}),
		gs.L(gs.S(ticket), gs.S(p.rt.WaitHost), gs.S(strconv.Itoa(p.rt.WaitPort)))); err != nil {
		return service.Close, err
	}
	s.Log.Info("proxy redirect sent", "game", p.slug(), "peer", s.PeerAddr)
	return service.Keep, nil
}

func (p *Service) heartbeat(_ context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
	if !p.route(m) || !m.Empty() || !p.state(s).ready {
		return service.Pass, nil
	}
	s.ReplyEmpty(m.Header)
	s.Log.Info("proxy heartbeat", "game", p.slug(), "peer", s.PeerAddr)
	return service.Keep, nil
}

// fields decodes a non-empty body; ok=false passes the message on.
func fields(m *service.Message) (values []gs.Value, ok bool, err error) {
	if m.Empty() {
		return nil, false, nil
	}
	values, err = m.Fields()
	return values, err == nil, err
}

func (p *Service) login(_ context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
	st := p.state(s)
	if !p.route(m) || st.user != "" || s.User != "" {
		return service.Pass, nil
	}
	values, ok, err := fields(m)
	if err != nil {
		return service.Close, err
	}
	if !ok || len(values) != 2 || !game.AllStrings(values) {
		return service.Pass, nil
	}
	if !s.AllowAuthentication() {
		s.Log.Info("proxy login throttled", "game", p.slug(), "peer", s.PeerAddr)
		return service.Close, nil
	}
	// USERNAME/VERSION: redeem this account's prior verified selection.
	if !p.handoffs.ConsumeLogin(s.Peer, values[0].Text, values[1].Text) {
		s.Log.Info("proxy login grant rejected", "game", p.slug(), "peer", s.PeerAddr)
		return service.Close, nil
	}
	st.user = storage.Fold(values[0].Text)
	if err := s.Reply(m.Header, service.Success, gs.B([]byte{0x66}), gs.L()); err != nil {
		return service.Close, err
	}
	s.Log.Info("proxy login grant accepted", "game", p.slug(), "peer", s.PeerAddr)
	return service.Keep, nil
}

func (p *Service) ticket(_ context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
	st := p.state(s)
	if !p.route(m) || st.user != "" || s.User != "" {
		return service.Pass, nil
	}
	values, ok, err := fields(m)
	if err != nil {
		return service.Close, err
	}
	if !ok || len(values) != 1 || !values[0].IsString() {
		return service.Pass, nil
	}
	user, redeemed := p.handoffs.Redeem(s.Peer, values[0].Text)
	if !redeemed {
		s.Log.Info("proxy ticket rejected", "game", p.slug(), "peer", s.PeerAddr)
		return service.Close, nil
	}
	st.user, st.ready = user, true
	if err := s.Reply(m.Header, service.Success, gs.B([]byte{0x4d}), gs.L()); err != nil {
		return service.Close, err
	}
	s.Log.Info("proxy ticket accepted", "game", p.slug(), "peer", s.PeerAddr)
	return service.Keep, nil
}

// query answers 0xcc: the directory on the wait connection, or a ranking
// query on a proxy route that redeemed its ticket.
func (p *Service) query(ctx context.Context, s *service.Session, m *service.Message) (service.Outcome, error) {
	st := p.state(s)
	route := p.route(m)
	directory := s.User != "" && !route
	if !directory && !(route && st.ready) {
		return service.Pass, nil
	}
	values, ok, err := fields(m)
	if err != nil {
		return service.Close, err
	}
	if !ok {
		return service.Pass, nil
	}
	if directory {
		return p.directory(s, st, m.Header, values)
	}
	var reply []gs.Value
	if err := s.Unlocked(ctx, func(ctx context.Context) error {
		var err error
		reply, err = QueryReply(ctx, values, st.user, p.rankings)
		return err
	}); err != nil {
		return service.Close, err
	}
	if err := s.Reply(m.Header, -1, reply...); err != nil {
		return service.Close, err
	}
	s.Log.Info("ranking result", "game", p.slug(), "peer", s.PeerAddr, "request", shapes(values, 8))
	return service.Keep, nil
}

func (p *Service) rankings(ctx context.Context, fields []gs.Value, username string) ([]gs.Value, error) {
	if p.opts.Rankings == nil {
		return nil, game.Unsupported(p.slug(), "ranking queries")
	}
	return p.opts.Rankings(ctx, fields, username)
}

func (p *Service) directory(s *service.Session, st *session, h gs.Header, values []gs.Value) (service.Outcome, error) {
	reply, err := st.directory.Reply(values)
	if err != nil {
		return service.Close, err
	}
	if len(values) > 0 && values[0].Is("2") {
		if err := p.handoffs.AuthorizeLogin(s.Peer, s.User, p.opts.SDKVersion); err != nil {
			return service.Close, err
		}
	}
	if reply != nil {
		if err := s.Reply(h, -1, reply...); err != nil {
			return service.Close, err
		}
	}
	op := ""
	if len(values) > 0 {
		op = valueShape(values[0], 0, 4)
	}
	s.Log.Info("proxy directory handled", "game", p.slug(), "peer", s.PeerAddr, "operation", op)
	return service.Keep, nil
}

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
