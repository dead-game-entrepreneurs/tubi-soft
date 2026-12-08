package gr2

// Opt-in GR2 named-player ranking tables over the shared raw statistics
// (the Python service's games/gr2_ladder.py), used when
// TUBISOFT_NATIVE_RANKINGS=1.
//
// Original table/column contract: 4f4fd0, 406130, 4057c0, 4071e0..4073e0.
// Tubisoft policy: SCORE is team wins; GRADE remains zero (no recovered skill
// formula). COUNTRY/COUNTRY_ID are empty/zero, with no geolocation or country
// data. Only the observed named-alias selector 4 is implemented; other
// selections keep their original empty-success path until their semantics
// are verified.

import (
	"context"
	"errors"
	"strconv"
	"unicode/utf8"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/ladder"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/proxy"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

// Columns are the native table's column names and types, in order.
var Columns = [...][2]string{
	{"GLOBAL_RANK", "integer"}, {"ALIAS", "string"}, {"COUNTRY", "string"}, {"COUNTRY_ID", "integer"},
	{"GRADE", "integer"}, {"SCORE", "integer"}, {"KILL", "integer"}, {"TEAMKILL", "integer"}, {"DEATH", "integer"},
}

// Modes maps the query's ladder number to a shared-ladder mode ("" for all).
var Modes = [...]string{"", "assault", "sabotage", "onslaught", "team-survival"}

const maxAliases = 100

func knownColumn(name string) bool {
	for _, c := range Columns {
		if c[0] == name {
			return true
		}
	}
	return false
}

// StoreRankingTable answers a ranking query from the native ranking store.
// It reuses RankingTable's exact product/version/query validation, and
// answers RankingTable's empty table for anything but named aliases.
func StoreRankingTable(ctx context.Context, info game.Info, fields []gs.Value, store proxy.RankingStore) ([]gs.Value, error) {
	empty, err := RankingTable(info, fields)
	if err != nil {
		return nil, err
	}
	if store == nil {
		return nil, errors.New("matching GR2 ranking store required")
	}
	query := fields[1].Items
	selection := query[4].Items
	sortAndFilter := query[5].Items
	if !selection[0].Is("4") || len(sortAndFilter[1].Items) > 0 || len(sortAndFilter[2].Items) > 0 {
		return empty, nil
	}
	aliases := selection[1].Items
	if len(aliases) > maxAliases {
		return nil, errors.New("bounded alias selection required")
	}
	for _, a := range aliases {
		if n := utf8.RuneCountInString(a.Text); !a.IsString() || n < 1 || n > 128 {
			return nil, errors.New("bounded alias selection required")
		}
	}
	for _, c := range sortAndFilter[0].Items {
		if !c.IsString() || !knownColumn(c.Text) {
			return empty, nil
		}
	}
	// RankingTable has checked the ladder number is at most 4.
	number, _ := strconv.Atoi(query[3].Text)
	mode := Modes[number]
	var rows []gs.Value
	seen := map[string]bool{}
	for _, alias := range aliases {
		key := storage.Fold(alias.Text)
		if seen[key] {
			continue
		}
		seen[key] = true
		record, err := store.AccountStatistics(ctx, alias.Text, info.Product, mode)
		if err != nil {
			return nil, err
		}
		if record == nil {
			continue
		}
		numbers := []int64{record.Rank, 0, 0, record.TeamWins, record.Kills, record.TeamKills, record.Deaths}
		usable := true
		for _, v := range numbers {
			usable = usable && v >= 0 && v <= 0x7fffffff
		}
		if !usable {
			continue
		}
		rows = append(rows, gs.L(gs.S(strconv.FormatInt(record.Rank, 10)), gs.S(record.Name), gs.S(""), gs.S("0"), gs.S("0"),
			gs.S(strconv.FormatInt(record.TeamWins, 10)), gs.S(strconv.FormatInt(record.Kills, 10)),
			gs.S(strconv.FormatInt(record.TeamKills, 10)), gs.S(strconv.FormatInt(record.Deaths, 10))))
	}
	if len(rows) == 0 {
		return empty, nil
	}
	columns := make([]gs.Value, len(Columns))
	for i, c := range Columns {
		columns[i] = gs.L(gs.S(c[0]), gs.S(c[1]))
	}
	return []gs.Value{gs.S("1"), gs.L(query[0], gs.S(strconv.Itoa(len(rows))), gs.L(columns...), gs.L(rows...))}, nil
}

// Rankings adapts the shared ladder to proxy.RankingStore. Definition uses
// it when native rankings are enabled (title.Env.Rankings).
func Rankings(l *ladder.Ladder) proxy.RankingStore { return rankings{l} }

type rankings struct{ ladder *ladder.Ladder }

func (r rankings) AccountStatistics(ctx context.Context, account, product, mode string) (*proxy.AccountStatistics, error) {
	t, err := r.ladder.AccountStatistics(ctx, account, product, mode)
	if err != nil || t == nil {
		return nil, err
	}
	return &proxy.AccountStatistics{Rank: t.Rank, Name: t.Name, RoundsPlayed: t.RoundsPlayed,
		TeamWins: t.TeamWins, Kills: t.Kills, TeamKills: t.TeamKills, Deaths: t.Deaths}, nil
}
