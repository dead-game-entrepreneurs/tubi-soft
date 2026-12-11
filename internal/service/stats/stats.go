// Package stats builds the public revival-stats/v1 document at /api/v1/stats: player counts and
// room settings per title, never names or addresses (docs/stats-api.md, docs/services/stats.md).
package stats

import (
	"encoding/json"
	"math"
	"regexp"
	"time"

	"github.com/dead-game-entrepreneurs/tubi-soft/internal/game"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/service"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/service/lobby"
)

// Schema and Service identify the document (docs/stats-api.md#document).
const (
	Schema  = "revival-stats/v1"
	Service = "tubisoft"
	// maxText is the schema's limit for game_type and map.
	maxText = 128
)

// Title is one enabled title: its identity, runtime and lobby (nil reports no players or rooms).
type Title struct {
	Info  game.Info
	RT    *service.Runtime
	Lobby *lobby.Service
}

// Document is the revival-stats/v1 response.
type Document struct {
	Schema      string `json:"schema"`
	Service     string `json:"service"`
	GeneratedAt string `json:"generated_at"`
	Games       []Game `json:"games"`
}

// Game is one title's entry.
type Game struct {
	Slug             string  `json:"slug"`
	Name             string  `json:"name"`
	Platform         string  `json:"platform"`
	PlayersOnline    int     `json:"players_online"`
	PlayersInLobbies int     `json:"players_in_lobbies"`
	Lobbies          []Lobby `json:"lobbies"`
}

// Lobby is one room; nil pointers encode as null.
type Lobby struct {
	ID         string         `json:"id"`
	State      string         `json:"state"`
	Players    int            `json:"players"`
	MaxPlayers *int           `json:"max_players"`
	GameType   *string        `json:"game_type"`
	Map        *string        `json:"map"`
	Attributes map[string]any `json:"attributes"`
	StartedAt  *string        `json:"started_at"`
}

// Build snapshots each title under its runtime lock, in the order given, and encodes the document.
func Build(titles []Title, now time.Time) ([]byte, error) {
	doc := Document{Schema: Schema, Service: Service, GeneratedAt: timestamp(now), Games: make([]Game, 0, len(titles))}
	for _, t := range titles {
		entry := Game{Slug: t.Info.Slug, Name: t.Info.Name, Platform: t.Info.Platform, Lobbies: []Lobby{}}
		if entry.Name == "" {
			entry.Name = t.Info.DisplayName
		}
		if t.Lobby != nil {
			t.RT.Mu.Lock()
			snap := t.Lobby.Snapshot()
			t.RT.Mu.Unlock()
			entry.PlayersOnline, entry.PlayersInLobbies = snap.PlayersOnline, snap.PlayersInRooms
			for _, room := range snap.Rooms {
				entry.Lobbies = append(entry.Lobbies, lobbyEntry(room))
			}
		}
		doc.Games = append(doc.Games, entry)
	}
	return json.Marshal(doc)
}

func lobbyEntry(room lobby.RoomSnapshot) Lobby {
	out := Lobby{ID: room.ID, State: "waiting", Players: room.Players, GameType: text(room.Stats.GameType),
		Map: text(room.Stats.Map), Attributes: attributes(room.Stats.Attributes)}
	if room.MaxPlayers > 0 {
		limit := room.MaxPlayers
		out.MaxPlayers = &limit
	}
	if room.Playing {
		out.State = "playing"
		if !room.StartedAt.IsZero() {
			started := timestamp(room.StartedAt)
			out.StartedAt = &started
		}
	}
	return out
}

func timestamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func text(s string) *string {
	if s == "" {
		return nil
	}
	if r := []rune(s); len(r) > maxText {
		s = string(r[:maxText])
	}
	return &s
}

var attributeKey = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// attributes keeps the schema's keys and its string, finite number and boolean values.
func attributes(in map[string]any) map[string]any {
	out := map[string]any{}
	for key, value := range in {
		if !attributeKey.MatchString(key) {
			continue
		}
		switch v := value.(type) {
		case string, bool, int, int64, uint32:
			out[key] = v
		case float64:
			if !math.IsInf(v, 0) && !math.IsNaN(v) {
				out[key] = v
			}
		}
	}
	return out
}
