// Package server runs the process: one service runtime per enabled title,
// built from its title.Definition, plus GSConnect and the optional private
// results API. It binds every listener before serving any of them.
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/dead-game-entrepreneurs/tubi-soft/internal/app"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/game"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/service"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/service/chat"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/service/friends"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/service/gsconnect"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/service/ladder"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/service/nat"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/service/relay"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/service/results"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/service/stats"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/storage"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/title"
)

// SessionTimeout is a connection's idle limit (300 s in the Python service).
const SessionTimeout = 300 * time.Second

// Options are the process-wide dependencies.
type Options struct {
	Config app.Config
	// Titles are the registered title definitions by slug.
	Titles map[string]title.Definition
	Store  storage.Store
	Key    *gs.PrivateKey
	Log    *slog.Logger
	// Ready, when set, is called once every listener is bound.
	Ready func()
}

// accessAdapter exposes app.AccessPolicy to services that key by IP string.
type accessAdapter struct {
	p       *app.AccessPolicy
	refused *refusals
}

func (a accessAdapter) AllowAuthentication(ip string) bool {
	addr, err := netip.ParseAddr(ip)
	return err == nil && a.p.AllowAuthentication(addr)
}

func (a accessAdapter) HashSlot(ctx context.Context) (func(), error) { return a.p.AcquireHash(ctx) }

func (a accessAdapter) Release(ip string) {
	if addr, err := netip.ParseAddr(ip); err == nil {
		a.p.Release(addr)
	}
}

// listener returns the adapter for one listener, which logs its refusals.
func (a accessAdapter) listener(log *slog.Logger, name string) listenerAccess {
	return listenerAccess{a, log, name}
}

// listenerAccess admits one listener's connections and warns about refusals.
type listenerAccess struct {
	accessAdapter
	log  *slog.Logger
	name string
}

func (l listenerAccess) Acquire(ip string) bool {
	addr, err := netip.ParseAddr(ip)
	if err == nil {
		err = l.p.Acquire(addr)
	}
	if err != nil {
		l.refused.warn(l.log, ip, l.name, err)
	}
	return err == nil
}

func (l listenerAccess) admit(ip string) (func(), bool) {
	if !l.Acquire(ip) {
		return nil, false
	}
	return func() { l.Release(ip) }, true
}

const (
	refusalInterval = time.Minute
	refusalTable    = 2048
)

// refusals rate-limits refused-connection warnings to one per IP per minute,
// tracking at most 2048 addresses, so a connection flood cannot spam the log.
type refusals struct {
	mu   sync.Mutex
	last map[string]time.Time
}

func (r *refusals) warn(log *slog.Logger, ip, listener string, reason error) {
	now := time.Now()
	r.mu.Lock()
	if _, seen := r.last[ip]; !seen && len(r.last) >= refusalTable {
		for key, t := range r.last {
			if now.Sub(t) >= refusalInterval {
				delete(r.last, key)
			}
		}
	}
	t, seen := r.last[ip]
	quiet := seen && now.Sub(t) < refusalInterval || !seen && len(r.last) >= refusalTable
	if !quiet {
		r.last[ip] = now
	}
	r.mu.Unlock()
	if !quiet {
		log.Warn("connection refused", "ip", ip, "listener", listener, "reason", reason.Error())
	}
}

type task struct {
	name string
	run  func(context.Context) error
}

type process struct {
	o       Options
	access  accessAdapter
	tasks   []task
	closers []func()
	shared  *ladder.Ladder
	// friendLists is the friends-list cache every title on the store shares.
	friendLists *friends.Lists
	// stats are the enabled titles in registration order, for /api/v1/stats.
	stats []statsTitle
}

type statsTitle struct {
	stats.Title
	order int
}

// listenTCP binds a TCP listener for the named service and logs it to log.
func (p *process) listenTCP(log *slog.Logger, name string, addr netip.Addr, port int) (net.Listener, error) {
	ln, err := net.Listen("tcp4", netip.AddrPortFrom(addr, uint16(port)).String())
	if err != nil {
		return nil, fmt.Errorf("%s listener: %w", name, err)
	}
	p.closers = append(p.closers, func() { ln.Close() })
	log.Info("listener bound", "service", name, "proto", "tcp", "address", ln.Addr().String())
	return ln, nil
}

// listenUDP binds a UDP socket for the named service and logs it to log.
func (p *process) listenUDP(log *slog.Logger, name string, addr netip.Addr, port int) (*net.UDPConn, error) {
	conn, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(addr, uint16(port))))
	if err != nil {
		return nil, fmt.Errorf("%s listener: %w", name, err)
	}
	p.closers = append(p.closers, func() { conn.Close() })
	log.Info("listener bound", "service", name, "proto", "udp", "address", conn.LocalAddr().String())
	return conn, nil
}

// sharedLadder is the shared match-result ladder, created on first use.
func (p *process) sharedLadder() (*ladder.Ladder, error) {
	if p.shared == nil {
		store, ok := p.o.Store.(storage.ResultLadder)
		if !ok {
			return nil, errors.New("store does not support the shared match ladder")
		}
		p.shared = ladder.New(store)
	}
	return p.shared, nil
}

// Run binds every listener, then serves until ctx ends or a service fails.
func Run(ctx context.Context, o Options) error {
	access := accessAdapter{app.NewAccessPolicy(o.Config.AllowedCIDRs), &refusals{last: map[string]time.Time{}}}
	p := &process{o: o, access: access, friendLists: friends.NewLists()}
	defer func() {
		for i := len(p.closers) - 1; i >= 0; i-- {
			p.closers[i]()
		}
	}()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	products := map[string][]byte{}
	for _, binding := range o.Config.Games {
		body, err := p.title(ctx, binding)
		if err != nil {
			return fmt.Errorf("%s: %w", binding.Info.Slug, err)
		}
		products[binding.Info.Product] = body
	}
	httpLn, err := p.listenTCP(o.Log, "bootstrap", o.Config.HTTPBind, o.Config.HTTPPort)
	if err != nil {
		return err
	}
	boot := gsconnect.New(products, o.Log)
	slices.SortStableFunc(p.stats, func(a, b statsTitle) int { return a.order - b.order })
	titles := make([]stats.Title, len(p.stats))
	for i, t := range p.stats {
		titles[i] = t.Title
	}
	boot.Stats = func() ([]byte, error) { return stats.Build(titles, time.Now()) }
	p.tasks = append(p.tasks, task{"gsconnect", func(ctx context.Context) error { return boot.Serve(ctx, httpLn) }})
	if err := p.results(); err != nil {
		return err
	}
	if o.Ready != nil {
		o.Ready()
	}
	o.Log.Info("server started", "titles", len(o.Config.Games))
	errs := make(chan error, len(p.tasks))
	var wg sync.WaitGroup
	for _, t := range p.tasks {
		wg.Go(func() {
			err := t.run(ctx)
			if err != nil && !errors.Is(err, context.Canceled) && ctx.Err() == nil {
				o.Log.Error("service failed", "service", t.name, "err", err)
				errs <- fmt.Errorf("%s: %w", t.name, err)
			}
			cancel()
		})
	}
	<-ctx.Done()
	o.Log.Info("server stopping")
	wg.Wait()
	close(errs)
	if err := <-errs; err != nil {
		return err
	}
	return ctx.Err()
}

// title builds, assembles and binds one title, returning its bootstrap body.
func (p *process) title(ctx context.Context, binding app.Binding) ([]byte, error) {
	cfg := p.o.Config
	info := binding.Info
	def, ok := p.o.Titles[info.Slug]
	if !ok {
		return nil, errors.New("no registered definition")
	}
	log := p.o.Log.With("game", info.Slug)
	advertise := cfg.AdvertiseIP.String()
	env := title.Env{Info: info, Store: p.o.Store, Log: log, Getenv: cfg.Getenv}
	if cfg.NativeRankings {
		shared, err := p.sharedLadder()
		if err != nil {
			return nil, err
		}
		env.Rankings = shared
	}
	svcs, err := def.Build(env)
	if err != nil {
		return nil, err
	}
	if svcs.Friends != nil {
		svcs.Friends.Lists = p.friendLists
	}
	rt := service.NewRuntime(&info, p.o.Store, log)
	rt.WaitHost, rt.WaitPort = advertise, binding.RouterPort
	rt.Access, rt.Timeout = p.access, SessionTimeout
	tr, err := title.Assemble(rt, p.o.Key, svcs)
	if err != nil {
		return nil, err
	}

	p.stats = append(p.stats, statsTitle{stats.Title{Info: info, RT: rt, Lobby: tr.Lobby}, binding.Registered})
	names := serviceNames(tr)
	mapper, err := p.relay(ctx, log, binding, svcs.Connectivity, tr)
	if err != nil {
		return nil, err
	}
	if mapper != nil {
		names = append(names, "relay")
	}
	if svcs.Chat && binding.ChatPort != 0 {
		if tr.Friends == nil {
			return nil, errors.New("chat requires the friends service")
		}
		ln, err := p.listenTCP(log, "chat", cfg.BindIP, binding.ChatPort)
		if err != nil {
			return nil, err
		}
		server := chat.New(rt, tr.Friends, p.access.listener(log, "chat"))
		p.tasks = append(p.tasks, task{info.Slug + " chat", func(ctx context.Context) error { return server.Serve(ctx, ln) }})
	}
	if tr.Lobby != nil && tr.Lobby.HasDedicated() {
		p.tasks = append(p.tasks, task{info.Slug + " dedicated servers", func(ctx context.Context) error {
			tr.Lobby.PollDedicated(ctx, time.Second)
			return nil
		}})
	}

	routerLn, err := p.listenTCP(log, "router", cfg.BindIP, binding.RouterPort)
	if err != nil {
		return nil, err
	}
	launcherLn, err := p.listenTCP(log, "launcher", cfg.BindIP, binding.LauncherPort)
	if err != nil {
		return nil, err
	}
	hostUDP, err := p.listenUDP(log, "hostchannel", cfg.BindIP, binding.RouterPort)
	if err != nil {
		return nil, err
	}
	natUDP, err := p.listenUDP(log, "nat", cfg.BindIP, binding.NATPort)
	if err != nil {
		return nil, err
	}
	discovery := nat.New(nat.Options{Allowed: cfg.AllowedCIDRs, BigEndian: svcs.NATBigEndian, Anonymous: svcs.NATAnonymous, Mapper: mapper}, log)
	router, launcher := p.access.listener(log, "router"), p.access.listener(log, "launcher")
	p.tasks = append(p.tasks,
		task{info.Slug + " router", func(ctx context.Context) error { return rt.Serve(ctx, routerLn, router.admit) }},
		task{info.Slug + " launcher", func(ctx context.Context) error { return rt.Serve(ctx, launcherLn, launcher.admit) }},
		task{info.Slug + " host channel", func(ctx context.Context) error { return tr.HostChannel.Serve(ctx, hostUDP) }},
		task{info.Slug + " NAT", func(ctx context.Context) error { return discovery.Serve(ctx, natUDP) }},
	)
	args := []any{"product", info.Product, "services", names, "advertise", advertise,
		"router_port", binding.RouterPort, "launcher_port", binding.LauncherPort, "nat_port", binding.NATPort}
	if svcs.Chat && binding.ChatPort != 0 {
		args = append(args, "chat_port", binding.ChatPort)
	}
	log.Info("title enabled", args...)
	return gsconnect.Body(&info, advertise, binding.RouterPort, binding.LauncherPort, advertise, binding.NATPort, binding.ChatPort), nil
}

// relay resolves the title's connectivity mode, logs it, and for relay and
// adaptive modes starts the relay on the title's pool and attaches it to the
// lobby and the host channel. It returns the NAT mapper (nil without a
// relay).
func (p *process) relay(ctx context.Context, log *slog.Logger, binding app.Binding, conn title.Connectivity,
	tr *title.Runtime) (nat.Mapper, error) {
	cfg := p.o.Config
	mode, placeholder, err := conn.Mode(binding.Info.Slug, binding.RelayMode)
	if err != nil {
		return nil, err
	}
	pool := strconv.Itoa(binding.RelayFirst) + "-" + strconv.Itoa(binding.RelayLast)
	switch {
	case mode == "":
		log.Info("connectivity", "mode", "dedicated")
		return nil, nil
	case placeholder:
		log.Warn("relay disabled; players behind NAT may be unable to host", "mode", string(mode),
			"relay_ports", pool, "reason", relay.Implemented(conn.Relay).Error())
		return nil, nil
	case mode == relay.ModeDirect:
		log.Warn("relay disabled; players behind NAT may be unable to host", "mode", string(mode),
			"relay_ports", pool)
		return nil, nil
	}
	if binding.RelayFirst == 0 {
		return nil, errors.New("a relay needs a relay pool (game.Info.RelayPool)")
	}
	rcfg := &relay.Config{Bind: cfg.RelayBindIP, Address: cfg.RelayAdvertiseIP,
		First: binding.RelayFirst, Last: binding.RelayLast}
	if mode == relay.ModeAdaptive {
		rcfg.Adaptive = conn.Adaptive
	}
	if err := rcfg.Validate(); err != nil {
		return nil, fmt.Errorf("TUBISOFT_RELAY_ADVERTISE_IP or the relay pool: %w", err)
	}
	r := relay.New(tr.RT, rcfg, tr.Lobby, conn.Relay)
	// Start binds the pool and forwards in the background until ctx ends.
	if err := r.Start(ctx); err != nil {
		return nil, err
	}
	p.closers = append(p.closers, r.Close)
	tr.RT.Mu.Lock()
	tr.AttachRelay(r)
	tr.RT.Mu.Unlock()
	log.Info("connectivity", "mode", string(mode), "relay_address", rcfg.Address.String(),
		"relay_bind", rcfg.Bind.String(), "relay_ports", pool)
	return r.Observe, nil
}

func serviceNames(tr *title.Runtime) []string {
	names := []string{"router", "hostchannel", "nat"}
	if tr.Proxy != nil {
		names = append(names, "proxy")
	}
	if tr.Friends != nil {
		names = append(names, "friends")
	}
	if tr.Lobby != nil {
		names = append(names, "lobby")
	}
	if tr.Match != nil {
		names = append(names, "match")
	}
	if tr.Services.Chat {
		names = append(names, "chat")
	}
	return names
}

// results starts the private worker results API when configured.
func (p *process) results() error {
	cfg := p.o.Config
	if !cfg.ResultsEnabled() {
		return nil
	}
	shared, err := p.sharedLadder()
	if err != nil {
		return err
	}
	grants, err := results.LoadGrants(cfg.ResultsKeyring)
	if err != nil {
		return err
	}
	handler, err := results.NewHandler(shared, grants, p.o.Log)
	if err != nil {
		return err
	}
	ln, err := results.Listen(cfg.ResultsPort)
	if err != nil {
		return fmt.Errorf("results listener: %w", err)
	}
	p.closers = append(p.closers, func() { ln.Close() })
	p.o.Log.Info("listener bound", "service", "results", "proto", "tcp", "address", ln.Addr().String(),
		"workers", len(grants))
	p.tasks = append(p.tasks, task{"results API", func(ctx context.Context) error { return handler.Serve(ctx, ln) }})
	return nil
}

// Titles indexes definitions by slug and lists their identities in order,
// for app.LoadConfig.
func Titles(defs ...title.Definition) (map[string]title.Definition, []game.Info) {
	bySlug := make(map[string]title.Definition, len(defs))
	infos := make([]game.Info, 0, len(defs))
	for _, d := range defs {
		bySlug[d.Info.Slug] = d
		infos = append(infos, d.Info)
	}
	return bySlug, infos
}
