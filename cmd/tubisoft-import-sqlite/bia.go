package main

import (
	"context"
	"database/sql"
	"strings"

	"github.com/jackc/pgx/v5"
)

// The Brothers in Arms ladders (the Python service's games/bia_ladder.py and
// eib_ladder.py), created lazily by the Python service. Counter columns keep
// their names; updated_at turns from Unix seconds into timestamptz.

var biaLadderColumns = []string{"name_key", "score", "kills", "deaths", "fired", "hits", "ranked_rnds",
	"ranked_wins", "friend_rnds", "friend_wins", "ally_matches", "axis_matches", "play_time", "matches"}

var eibSkirmishColumns = []string{"name_key", "map_id", "played", "wins", "allies", "axis", "kills", "objectives",
	"survivors", "completion_best", "completion_total", "best_time", "hits", "fired", "def_kills", "maps_reached"}

func init() {
	importers = append(importers,
		importer{table: "bia_ladder", optional: true, copy: copyBIATable("bia_ladder", biaLadderColumns)},
		importer{table: "eib_ladder", optional: true, copy: copyBIATable("eib_ladder", biaLadderColumns)},
		importer{table: "eib_skirmish", optional: true, copy: copyBIATable("eib_skirmish", eibSkirmishColumns)},
	)
}

// copyBIATable copies a table whose columns are a text name_key, integers and
// a final updated_at.
func copyBIATable(table string, columns []string) func(context.Context, *sql.DB, pgx.Tx) (int, error) {
	return func(ctx context.Context, src *sql.DB, tx pgx.Tx) (int, error) {
		all := append(append([]string{}, columns...), "updated_at")
		return copyQuery(ctx, src, tx, `SELECT `+strings.Join(all, ", ")+` FROM `+table, table, all,
			func(rows *sql.Rows) ([]any, error) {
				var key string
				numbers := make([]int64, len(columns)) // numbers[0] stays unused
				targets := []any{&key}
				for i := 1; i < len(columns); i++ {
					targets = append(targets, &numbers[i])
				}
				var updated int64
				if err := rows.Scan(append(targets, &updated)...); err != nil {
					return nil, err
				}
				row := []any{key}
				for _, n := range numbers[1:] {
					row = append(row, n) // pgx refuses a map_id outside integer's range
				}
				return append(row, epoch(updated)), nil
			})
	}
}
