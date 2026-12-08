package server

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/app"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/gr2"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/rod"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/irc"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/ladder"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/results"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/rooms"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

func gameEnabled(cfg app.Config, slug string) bool {
	return slices.ContainsFunc(cfg.Games, func(b app.Binding) bool { return b.Definition.Info.Slug == slug })
}

// ValidateExtras checks title-specific settings that live outside
// app.LoadConfig, so a bad setting fails before any listener starts.
func ValidateExtras(cfg app.Config) error {
	_, err := rod.LoadRelayConfig(cfg.Getenv, cfg.AdvertiseIP.String(), gameEnabled(cfg, "rod"), cfg.ReservedPorts())
	return err
}

// titleExtras starts a title's optional services: the 187 relay, the Earned
// in Blood chat server and the GR2 worker directory.
func titleExtras(ctx context.Context, o Options, binding app.Binding, profile game.Profile, state *rooms.State,
	access accessAdapter, log *slog.Logger) (extras, error) {
	var x extras
	switch profile.Info().Slug {
	case "rod":
		cfg, err := rod.LoadRelayConfig(o.Config.Getenv, o.Config.AdvertiseIP.String(), true, o.Config.ReservedPorts())
		if err != nil || cfg == nil {
			return x, err
		}
		relay := rod.NewRelay(cfg, state, log)
		// Start binds the pool and forwards in the background until ctx ends.
		if err := relay.Start(ctx); err != nil {
			return x, err
		}
		x.closers = append(x.closers, relay.Close)
		x.relay = relay
		x.mapper = relay.Observe
	case "eib":
		if binding.ChatPort == 0 {
			break
		}
		ln, err := listenTCP(o.Config.BindIP, binding.ChatPort)
		if err != nil {
			return x, err
		}
		x.closers = append(x.closers, func() { ln.Close() })
		// Created before the router serves so early sign-outs are revoked.
		chat := irc.New(state, profile, o.Store, access, log)
		x.services = append(x.services, service{"eib chat", func(ctx context.Context) error { return chat.Serve(ctx, ln) }})
	case "gr2":
		if o.Config.NativeRankings {
			shared, err := sharedLadder(o)
			if err != nil {
				return x, err
			}
			x.rankings = gr2.Rankings(shared)
		}
		if path := o.Config.GR2WorkerState; path != "" {
			state.Mu.Lock()
			state.Registry.WorkerProvider = gr2.WorkerProvider(path, profile)
			state.Mu.Unlock()
			x.services = append(x.services, service{"gr2 worker directory", func(ctx context.Context) error {
				gr2.PollWorker(ctx, state, time.Second)
				return nil
			}})
		}
	}
	return x, nil
}

func listenTCP(addr netip.Addr, port int) (net.Listener, error) {
	return net.Listen("tcp4", netip.AddrPortFrom(addr, uint16(port)).String())
}

func sharedLadder(o Options) (*ladder.Ladder, error) {
	store, ok := o.Store.(storageResultLadder)
	if !ok {
		return nil, errors.New("store does not support the shared match ladder")
	}
	return ladder.New(store), nil
}

// sharedExtras starts process-wide optional services (the results API).
func sharedExtras(ctx context.Context, o Options) (extras, error) {
	var x extras
	if !o.Config.ResultsEnabled() {
		return x, nil
	}
	shared, err := sharedLadder(o)
	if err != nil {
		return x, err
	}
	grants, err := results.LoadGrants(o.Config.ResultsKeyring)
	if err != nil {
		return x, err
	}
	handler, err := results.NewHandler(shared, grants, o.Log)
	if err != nil {
		return x, err
	}
	ln, err := results.Listen(o.Config.ResultsPort)
	if err != nil {
		return x, err
	}
	x.closers = append(x.closers, func() { ln.Close() })
	x.services = append(x.services, service{"results API", func(ctx context.Context) error { return handler.Serve(ctx, ln) }})
	return x, nil
}

type storageResultLadder = interface {
	storage.Store
	storage.ResultLadder
}
