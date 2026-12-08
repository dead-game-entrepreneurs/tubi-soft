// Command tubisoft runs the Tubisoft Ubisoft Game Services revival: the
// enabled title runtimes, the gsinit bootstrap and optional private services.
// Configuration comes from TUBISOFT_* environment variables.
package main

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/app"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/bia"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/eib"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/gr2"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/r6"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/rod"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/xiii"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/server"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/gsconnect"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/title"
)

// definitions lists every title the binary ships, in catalog order.
func definitions() []title.Definition {
	return []title.Definition{xiii.Definition(), gr2.Definition(), r6.Definition(), bia.Definition(), rod.Definition(), eib.Definition()}
}

func main() {
	healthcheck := flag.Bool("healthcheck", false, "check the local bootstrap listener and exit")
	flag.Parse()
	if *healthcheck {
		if err := gsconnect.Healthcheck(healthAddress(), 3*time.Second); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	titles, infos := server.Titles(definitions()...)
	cfg, err := app.LoadConfig(os.LookupEnv, infos)
	if err != nil {
		fmt.Fprintln(os.Stderr, "tubisoft: configuration:", err)
		os.Exit(2)
	}
	log := app.NewLogger(os.Stdout, cfg.LogLevel)
	slugs := make([]string, 0, len(cfg.Games))
	for _, binding := range cfg.Games {
		slugs = append(slugs, binding.Info.Slug)
	}
	log.Info("starting", "titles", slugs, "log_level", cfg.LogLevel.String())
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	store, err := storage.OpenPostgres(ctx, cfg.DatabaseURL)
	if err != nil {
		log.Error("database unavailable", "err", err)
		os.Exit(1)
	}
	defer store.Close()
	pemKey, err := store.RouterKey(ctx, func() ([]byte, error) {
		key, err := gs.GenerateKey(rand.Reader, gs.RouterKeyBits)
		if err != nil {
			return nil, err
		}
		return key.MarshalPKCS8PEM()
	})
	if err != nil {
		log.Error("router key unavailable", "err", err)
		os.Exit(1)
	}
	key, err := gs.ParsePrivateKeyPEM(pemKey)
	if err != nil || key.Bits != gs.RouterKeyBits {
		log.Error("router key invalid", "reason", "not a 512-bit RSA key", "err", err)
		os.Exit(1)
	}
	err = server.Run(ctx, server.Options{Config: cfg, Titles: titles, Store: store, Key: key, Log: log})
	if err != nil && !errors.Is(err, context.Canceled) {
		log.Error("server failed", "err", err)
		os.Exit(1)
	}
	log.Info("stopped")
}

// healthAddress is the bootstrap listener without loading the full
// configuration (which needs the database URL).
func healthAddress() string {
	host := os.Getenv("TUBISOFT_HTTP_BIND")
	if host == "" || host == "0.0.0.0" {
		host = "127.0.0.1"
	}
	port := 8080
	if value, err := strconv.Atoi(os.Getenv("TUBISOFT_HTTP_PORT")); err == nil {
		port = value
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}
