// Package server composes the enabled game runtimes, the bootstrap HTTP
// listener and the optional private services into one process.
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/app"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/bootstrap"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/nat"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/proxy"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/rooms"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/srp"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

// SessionTimeout is the router's idle limit (300 s in the Python service).
const SessionTimeout = 300 * time.Second

// Options are the process-wide dependencies.
type Options struct {
	Config app.Config
	Store  storage.Store
	Key    *gs.PrivateKey
	Log    *slog.Logger
	// Ready, when set, is called once every listener is bound.
	Ready func()
}

// accessAdapter exposes app.AccessPolicy to packages that key by IP string.
type accessAdapter struct{ p *app.AccessPolicy }

func (a accessAdapter) AllowAuthentication(ip string) bool {
	addr, err := netip.ParseAddr(ip)
	return err == nil && a.p.AllowAuthentication(addr)
}

func (a accessAdapter) HashSlot(ctx context.Context) (func(), error) { return a.p.AcquireHash(ctx) }

// Acquire and Release serve the chat server's per-IP connection limits.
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
	addr, err := netip.ParseAddr(ip)
	if err != nil || !a.p.Acquire(addr) {
		return nil, false
	}
	return func() { a.p.Release(addr) }, true
}

type service struct {
	name string
	run  func(context.Context) error
}

// Run binds every listener, then serves until ctx ends or a service fails.
func Run(ctx context.Context, o Options) error {
	cfg := o.Config
	log := o.Log
	policy := app.NewAccessPolicy(cfg.AllowedCIDRs)
	access := accessAdapter{policy}
	advertise := cfg.AdvertiseIP.String()
	var services []service
	var closers []func()
	defer func() {
		for i := len(closers) - 1; i >= 0; i-- {
			closers[i]()
		}
	}()
	listenTCP := func(addr netip.Addr, port int) (net.Listener, error) {
		ln, err := net.Listen("tcp4", netip.AddrPortFrom(addr, uint16(port)).String())
		if err == nil {
			closers = append(closers, func() { ln.Close() })
		}
		return ln, err
	}
	listenUDP := func(addr netip.Addr, port int) (*net.UDPConn, error) {
		conn, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(addr, uint16(port))))
		if err == nil {
			closers = append(closers, func() { conn.Close() })
		}
		return conn, err
	}

	products := map[string][]byte{}
	for _, binding := range cfg.Games {
		info := binding.Definition.Info
		glog := log.With("game", info.Slug)
		profile, err := binding.Definition.New(game.Options{Info: info, Store: o.Store, Log: glog})
		if err != nil {
			return fmt.Errorf("%s: %w", info.Slug, err)
		}
		info = *profile.Info()
		products[info.Product] = profile.Bootstrap(advertise, binding.RouterPort, binding.LauncherPort, advertise, binding.NATPort, binding.ChatPort)
		state := rooms.NewState(nil)
		extras, err := titleExtras(ctx, o, binding, profile, state, access, glog)
		if err != nil {
			return fmt.Errorf("%s: %w", info.Slug, err)
		}
		services = append(services, extras.services...)
		closers = append(closers, extras.closers...)

		probe := srp.New(state, profile, glog)
		handoffs := proxy.NewHandoffs()
		var relay lobby.Relay
		if extras.relay != nil {
			relay = extras.relay
		}
		router := lobby.New(lobby.Config{
			Profile: profile, State: state, Key: o.Key, Store: o.Store,
			WaitHost: advertise, WaitPort: binding.RouterPort, Timeout: SessionTimeout,
			Access: access, Probe: probe, Relay: relay, Handoffs: handoffs,
			NewDirectory: func() lobby.ProxyDirectory { return proxy.NewDirectory(profile, advertise, binding.RouterPort) },
			QueryReply: func(ctx context.Context, fields []gs.Value, user string) ([]gs.Value, error) {
				return proxy.QueryReply(ctx, profile, fields, user, extras.rankings)
			},
			Log: glog,
		})
		routerLn, err := listenTCP(cfg.BindIP, binding.RouterPort)
		if err != nil {
			return err
		}
		launcherLn, err := listenTCP(cfg.BindIP, binding.LauncherPort)
		if err != nil {
			return err
		}
		hostUDP, err := listenUDP(cfg.BindIP, binding.RouterPort)
		if err != nil {
			return err
		}
		natUDP, err := listenUDP(cfg.BindIP, binding.NATPort)
		if err != nil {
			return err
		}
		discovery := nat.New(cfg.AllowedCIDRs, info.NATAddressBigEndian, extras.mapper, glog)
		services = append(services,
			service{info.Slug + " router", func(ctx context.Context) error { return router.Serve(ctx, routerLn, access.admit) }},
			service{info.Slug + " launcher", func(ctx context.Context) error { return router.Serve(ctx, launcherLn, access.admit) }},
			service{info.Slug + " host UDP", func(ctx context.Context) error { return probe.Serve(ctx, hostUDP) }},
			service{info.Slug + " NAT", func(ctx context.Context) error { return discovery.Serve(ctx, natUDP) }},
		)
		ports := []string{strconv.Itoa(binding.RouterPort), strconv.Itoa(binding.LauncherPort), strconv.Itoa(binding.NATPort)}
		if binding.ChatPort != 0 {
			ports = append(ports, strconv.Itoa(binding.ChatPort))
		}
		log.Info("enabling game", "game", info.Slug, "product", info.Product,
			"discovery", info.SupportsDiscovery || info.SupportsRooms, "rooms", info.SupportsRooms, "ports", ports)
	}

	httpLn, err := listenTCP(cfg.HTTPBind, cfg.HTTPPort)
	if err != nil {
		return err
	}
	boot := bootstrap.New(products, log)
	services = append(services, service{"bootstrap", func(ctx context.Context) error { return boot.Serve(ctx, httpLn) }})
	shared, err := sharedExtras(ctx, o)
	if err != nil {
		return err
	}
	services = append(services, shared.services...)
	closers = append(closers, shared.closers...)

	if o.Ready != nil {
		o.Ready()
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errs := make(chan error, len(services))
	var wg sync.WaitGroup
	for _, svc := range services {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := svc.run(ctx)
			if err != nil && !errors.Is(err, context.Canceled) && ctx.Err() == nil {
				errs <- fmt.Errorf("%s: %w", svc.name, err)
			}
			cancel()
		}()
	}
	<-ctx.Done()
	wg.Wait()
	close(errs)
	if err := <-errs; err != nil {
		return err
	}
	return ctx.Err()
}

// extras are a title's optional services (relay, chat, worker directory).
type extras struct {
	services []service
	closers  []func()
	relay    lobby.Relay
	mapper   nat.Mapper
	rankings proxy.RankingStore
}
