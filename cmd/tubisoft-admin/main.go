// Command tubisoft-admin performs private maintenance on the service's
// PostgreSQL database (TUBISOFT_DATABASE_URL):
//
//	tubisoft-admin ladder -product GHOSTRECON2PS2 [-mode assault]
//
// ladder prints a product's shared match-result board (the first 100 ranked
// accounts) as JSON. Schema setup is done by migrations at startup, and
// backups by pg_dump; the Python admin's init-db and backup are not ported.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/ladder"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

func main() {
	if err := run(context.Background(), os.Args[1:], os.Getenv, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "tubisoft-admin:", err)
		os.Exit(1)
	}
}

const usage = "usage: tubisoft-admin ladder -product PRODUCT [-mode MODE]"

func run(ctx context.Context, args []string, getenv func(string) string, out io.Writer) error {
	if len(args) == 0 || args[0] != "ladder" {
		return errors.New(usage)
	}
	flags := flag.NewFlagSet("tubisoft-admin ladder", flag.ContinueOnError)
	product := flags.String("product", "", "product whose board to print (required)")
	mode := flags.String("mode", "", "only this gameplay mode")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if *product == "" || flags.NArg() != 0 {
		return errors.New("ladder requires -product and no other arguments\n" + usage)
	}
	if err := ladder.Token(*product); err != nil {
		return fmt.Errorf("-product: %w", err)
	}
	if *mode != "" {
		if err := ladder.Token(*mode); err != nil {
			return fmt.Errorf("-mode: %w", err)
		}
	}
	databaseURL := getenv("TUBISOFT_DATABASE_URL")
	if databaseURL == "" {
		return errors.New("TUBISOFT_DATABASE_URL is not set")
	}
	store, err := storage.OpenPostgres(ctx, databaseURL)
	if err != nil {
		return err
	}
	defer store.Close()
	return printBoard(ctx, ladder.New(store), *product, *mode, out)
}

func printBoard(ctx context.Context, l *ladder.Ladder, product, mode string, out io.Writer) error {
	board, err := l.Leaderboard(ctx, product, mode, ladder.DefaultSize, 0)
	if err != nil {
		return err
	}
	text, err := json.MarshalIndent(board, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, string(text))
	return err
}
