package main

// Shared match-result ladder tables (the Python service's ladder.py), which
// LadderStore created lazily in accounts.sqlite3. Events precede the results
// that reference them. Payloads and digests are copied verbatim, so a worker
// retrying a round recorded before the cutover still gets an idempotent reply.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

func init() {
	importers = append(importers,
		importer{table: "ladder_events", optional: true, copy: copyLadderEvents},
		importer{table: "ladder_results", optional: true, copy: copyLadderResults},
	)
}

// checkLadderSchema refuses a ladder of a version other than the one
// ladder.py writes (ladder_schema 'match-results' = 1).
func checkLadderSchema(ctx context.Context, src *sql.DB) error {
	present, err := tableExists(ctx, src, "ladder_schema")
	if err != nil || !present {
		return err
	}
	var version int
	err = src.QueryRowContext(ctx, `SELECT version FROM ladder_schema WHERE component = 'match-results'`).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	if version != 1 {
		return fmt.Errorf("ladder schema version %d is not supported", version)
	}
	return nil
}

func copyLadderEvents(ctx context.Context, src *sql.DB, tx pgx.Tx) (int, error) {
	if err := checkLadderSchema(ctx, src); err != nil {
		return 0, err
	}
	return copyQuery(ctx, src, tx,
		`SELECT worker, match_id, round_no, product, mode, digest, ranked, winner, created_at, payload FROM ladder_events`,
		"ladder_events", []string{"worker", "match_id", "round_no", "product", "mode", "digest", "ranked",
			"winner", "created_at", "payload"},
		func(rows *sql.Rows) ([]any, error) {
			var worker, match, product, mode, digest, payload string
			var round, ranked, created int64
			var winner sql.NullInt64
			if err := rows.Scan(&worker, &match, &round, &product, &mode, &digest, &ranked, &winner, &created, &payload); err != nil {
				return nil, err
			}
			if ranked != 0 && ranked != 1 {
				return nil, fmt.Errorf("round %s/%s/%d: ranked flag %d", worker, match, round, ranked)
			}
			if sum := sha256.Sum256([]byte(payload)); hex.EncodeToString(sum[:]) != digest {
				return nil, fmt.Errorf("round %s/%s/%d: digest does not match its payload", worker, match, round)
			}
			var w *int64
			if winner.Valid {
				w = &winner.Int64
			}
			return []any{worker, match, round, product, mode, digest, ranked == 1, w, epoch(created), payload}, nil
		})
}

func copyLadderResults(ctx context.Context, src *sql.DB, tx pgx.Tx) (int, error) {
	columns := []string{"worker", "match_id", "round_no", "slot", "account", "team",
		"kills", "deaths", "team_kills", "suicides", "shots", "hits", "play_ms", "rounds_won"}
	query := `SELECT worker, match_id, round_no, slot, account, team, kills, deaths, team_kills, suicides,
		shots, hits, play_ms, rounds_won FROM ladder_results`
	return copyQuery(ctx, src, tx, query, "ladder_results", columns, func(rows *sql.Rows) ([]any, error) {
		var worker, match string
		var account sql.NullString
		var n [11]int64 // round_no, slot, team, then the counters
		if err := rows.Scan(&worker, &match, &n[0], &n[1], &account, &n[2],
			&n[3], &n[4], &n[5], &n[6], &n[7], &n[8], &n[9], &n[10]); err != nil {
			return nil, err
		}
		var a *string
		if account.Valid {
			a = &account.String
		}
		row := []any{worker, match, n[0], n[1], a, n[2]}
		for _, v := range n[3:] {
			row = append(row, v)
		}
		return row, nil
	})
}
