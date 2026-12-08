package main

import (
	"context"
	"database/sql"

	"github.com/jackc/pgx/v5"
)

// The Python service creates r6_ladder lazily (R6Ladder.__init__), so it is
// optional. Rows are copied verbatim; updated_at becomes a timestamptz.
func init() {
	importers = append(importers, importer{table: "r6_ladder", optional: true, copy: copyR6Ladder})
}

var r6LadderColumns = []string{"name_key", "ladder", "rating", "frag_score", "kills", "deaths", "team_kills",
	"rounds", "team_rounds", "team_wins", "seconds", "matches", "updated_at"}

func copyR6Ladder(ctx context.Context, src *sql.DB, tx pgx.Tx) (int, error) {
	return copyQuery(ctx, src, tx, `SELECT name_key, ladder, rating, frag_score, kills, deaths, team_kills,
		rounds, team_rounds, team_wins, seconds, matches, updated_at FROM r6_ladder`,
		"r6_ladder", r6LadderColumns,
		func(rows *sql.Rows) ([]any, error) {
			var key string
			var n [11]int64
			var updated int64
			err := rows.Scan(&key, &n[0], &n[1], &n[2], &n[3], &n[4], &n[5], &n[6], &n[7], &n[8], &n[9], &n[10], &updated)
			row := []any{key}
			for _, v := range n {
				row = append(row, v)
			}
			return append(row, epoch(updated)), err
		})
}
