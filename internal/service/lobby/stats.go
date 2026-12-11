package lobby

import (
	"strconv"
	"time"

	"github.com/dead-game-entrepreneurs/tubi-soft/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/storage"
)

// RoomStats is a room's game settings for the public stats document: "" for an unknown game type
// or map, snake_case attributes, and never names or addresses (docs/services/stats.md).
type RoomStats struct {
	GameType, Map string
	Attributes    map[string]any
}

// RoomSnapshot is one listed room in a Snapshot.
type RoomSnapshot struct {
	// ID is the room's group ID as a decimal string.
	ID string
	// Playing: a round is under way since StartedAt.
	Playing   bool
	StartedAt time.Time
	// Players counts the room's players; MaxPlayers is its limit, 0 when unknown.
	Players, MaxPlayers int
	Stats               RoomStats
}

// Snapshot is the lobby's public counts: connected clients (an address and account with a live
// session), how many of those are in an active room, and the active rooms in creation order.
type Snapshot struct {
	PlayersOnline, PlayersInRooms int
	Rooms                         []RoomSnapshot
}

// Snapshot counts this title's connected clients and lists its active rooms. Call it with
// Runtime.Mu held; it reads no storage (docs/services/stats.md).
func (l *Service) Snapshot() Snapshot {
	l.syncDedicated()
	// A client's router, wait-module and lobby connections share its address and account.
	online := map[Member]bool{}
	for _, s := range l.sessions {
		account := s.Account
		if account == "" && s.User != "" {
			account = storage.Fold(s.User)
		}
		if account != "" {
			online[Member{IP: s.Peer, User: account}] = true
		}
	}
	inRooms := map[Member]bool{}
	mark := func(ip, name string) {
		if client := (Member{IP: ip, User: storage.Fold(name)}); online[client] {
			inRooms[client] = true
		}
	}
	out := Snapshot{Rooms: []RoomSnapshot{}}
	for _, room := range l.each() {
		if !room.Active || room.Product != l.rt.Info.Product {
			continue
		}
		if !room.Dedicated {
			mark(room.PeerIP, room.Owner)
		}
		for m := range room.Members {
			mark(m.IP, m.User)
		}
		limit, err := strconv.Atoi(room.MaxPlayers)
		if err != nil || limit < 1 {
			limit = 0
		}
		out.Rooms = append(out.Rooms, RoomSnapshot{
			ID: room.IDString(), Playing: !room.RoundStarted.IsZero(), StartedAt: room.RoundStarted,
			Players: room.PlayerCount(), MaxPlayers: limit, Stats: l.opts.Codec.RoomStats(room),
		})
	}
	for _, m := range l.lobbyMembers(nil) {
		if m.InRoom() {
			if id, err := strconv.Atoi(m.Group); err == nil && l.activeRoom(id, l.rt.Info.Product) != nil {
				mark(m.Address, m.Name)
			}
		}
	}
	out.PlayersOnline, out.PlayersInRooms = len(online), len(inRooms)
	return out
}

// MarkRound records an owner's accepted round start (operation 17, whose second value is the
// title's round state) or round end (45) on its room. See docs/services/stats.md#waiting-and-playing.
func MarkRound(room *Room, subtype int, values []gs.Value, now time.Time) {
	switch subtype {
	case 17:
		room.RoundStarted, room.RoundState = now, ""
		if len(values) > 1 && values[1].IsString() {
			room.RoundState = values[1].Text
		}
	case 45:
		room.RoundStarted = time.Time{}
	}
}
