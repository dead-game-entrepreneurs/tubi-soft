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
	"sync"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/app"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/chat"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/gsconnect"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/ladder"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/nat"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/relay"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/results"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/title"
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
type accessAdapter struct{ p *app.AccessPolicy }

func (a accessAdapter) AllowAuthentication(ip string) bool {
	addr, err := netip.ParseAddr(ip)
	return err == nil && a.p.AllowAuthentication(addr)
}

func (a accessAdapter) HashSlot(ctx context.Context) (func(), error) { return a.p.AcquireHash(ctx) }

func (a accessAdapter) Acquire(ip string) bool {
	addr, err := netip.ParseAddr(ip)
	return err == nil && a.p.Acquire(addr)
}

func (a accessAdapter) Release(ip string) {
	if addr, err := netip.ParseAddr(ip); err == nil {
		a.p.Release(addr)
	}
}

func (a accessAdapter) admit(ip string) (func(), bool) {
	if !a.Acquire(ip) {
		return nil, false
	}
	return func() { a.Release(ip) }, true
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
	p := &process{o: o, access: accessAdapter{app.NewAccessPolicy(o.Config.AllowedCIDRs)}}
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
	rt := service.NewRuntime(&info, p.o.Store, log)
	rt.WaitHost, rt.WaitPort = advertise, binding.RouterPort
	rt.Access, rt.Timeout = p.access, SessionTimeout
	tr, err := title.Assemble(rt, p.o.Key, svcs)
	if err != nil {
		return nil, err
	}

	var mapper nat.Mapper
	names := serviceNames(tr)
	if spec := svcs.Relay; spec != nil {
		rcfg, err := relay.LoadConfig(cfg.Getenv, spec.Prefix, advertise, true, cfg.ReservedPorts())
		if err != nil {
			return nil, err
		}
		if rcfg != nil {
			if tr.Lobby == nil {
				return nil, errors.New("a relay requires the lobby service")
			}
			r := relay.New(rt, rcfg, tr.Lobby, spec.Codec)
			// Start binds the pool and forwards in the background until ctx ends.
			if err := r.Start(ctx); err != nil {
				return nil, err
			}
			p.closers = append(p.closers, r.Close)
			tr.Lobby.AttachRelay(r)
			mapper = r.Observe
			names = append(names, "relay")
		}
	}
	if svcs.Chat && binding.ChatPort != 0 {
		if tr.Friends == nil {
			return nil, errors.New("chat requires the friends service")
		}
		ln, err := p.listenTCP(log, "chat", cfg.BindIP, binding.ChatPort)
		if err != nil {
			return nil, err
		}
		server := chat.New(rt, tr.Friends, p.access)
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
	discovery := nat.New(nat.Options{Allowed: cfg.AllowedCIDRs, BigEndian: svcs.NATBigEndian, Mapper: mapper}, log)
	p.tasks = append(p.tasks,
		task{info.Slug + " router", func(ctx context.Context) error { return rt.Serve(ctx, routerLn, p.access.admit) }},
		task{info.Slug + " launcher", func(ctx context.Context) error { return rt.Serve(ctx, launcherLn, p.access.admit) }},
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
