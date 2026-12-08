// Package relaytest holds the relay tests' fixtures: an environment lookup,
// a 187 runtime, a fake lobby and 187 player/session info builders.
package relaytest

import (
	"encoding/binary"
	"io"
	"log/slog"
	"net/netip"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/rod"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
)

// Env is an environment lookup over values.
func Env(values map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		v, ok := values[name]
		return v, ok
	}
}

// QuietLog is a logger that discards everything.
func QuietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// NewRuntime is a 187 runtime without storage.
func NewRuntime() *service.Runtime {
	info := rod.Info
	return service.NewRuntime(&info, nil, QuietLog())
}

// Lobby is the part of the lobby the relay reads. Guarded by Runtime.Mu.
type Lobby struct {
	Members []*lobby.LobbyMember
	Rooms   map[int]*lobby.Room
	NextID  int
}

func (f *Lobby) LobbyMembers() []*lobby.LobbyMember {
	return append([]*lobby.LobbyMember(nil), f.Members...)
}

func (f *Lobby) ActiveRoom(id int) *lobby.Room {
	if room := f.Rooms[id]; room != nil && room.Active {
		return room
	}
	return nil
}

// Leave drops m from the parent lobby.
func (f *Lobby) Leave(m *lobby.LobbyMember) {
	for i, v := range f.Members {
		if v == m {
			f.Members = append(f.Members[:i:i], f.Members[i+1:]...)
			return
		}
	}
}

// PlayerInfo is 187 player data publishing address:port.
func PlayerInfo(address string, port int) []byte {
	info := make([]byte, rod.PlayerInfoBytes)
	info[1] = 1
	info = rod.RelayCodec{}.WithPlayerAddress(info, netip.MustParseAddr(address))
	binary.LittleEndian.PutUint16(info[8:], uint16(port))
	return info
}

// SessionInfo is 187 session settings advertising game port.
func SessionInfo(port int) []byte {
	info := make([]byte, rod.SessionInfoBytes)
	binary.LittleEndian.PutUint32(info[0:], 1)
	binary.LittleEndian.PutUint16(info[28:], 4)
	binary.LittleEndian.PutUint16(info[32:], uint16(port))
	return info
}
