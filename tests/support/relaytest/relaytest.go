// Package relaytest holds the relay tests' fixtures: an environment lookup,
// a 187 runtime, a fake lobby and 187 player/session info builders.
package relaytest

import (
	"encoding/binary"
	"io"
	"log/slog"
	"net/netip"
	"slices"
	"strconv"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/rod"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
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
	// Sessions are the signed-in connections' address and case-folded
	// account, members or not (SignedIn).
	Sessions []lobby.Member
	// Relayed records the rooms announced through RelayedRoom.
	Relayed []*lobby.Room
}

// RelayedRoom records room.
func (f *Lobby) RelayedRoom(room *lobby.Room) { f.Relayed = append(f.Relayed, room) }

// SignedIn reports a session with address and account name.
func (f *Lobby) SignedIn(address, name string) bool {
	for _, s := range f.Sessions {
		if s.IP == address && s.User == storage.Fold(name) {
			return true
		}
	}
	return false
}

// SignedInAccounts lists the distinct accounts with a session from address.
func (f *Lobby) SignedInAccounts(address string) []string {
	var out []string
	for _, s := range f.Sessions {
		if s.IP == address && !slices.Contains(out, s.User) {
			out = append(out, s.User)
		}
	}
	return out
}

// SignOut drops every session with address and account name.
func (f *Lobby) SignOut(address, name string) {
	kept := f.Sessions[:0:0]
	for _, s := range f.Sessions {
		if s.IP != address || s.User != storage.Fold(name) {
			kept = append(kept, s)
		}
	}
	f.Sessions = kept
}

// RelayPeers lists the members as the lobby does for a members title: a
// member's Room is its group's active room when it is recorded there.
func (f *Lobby) RelayPeers() []lobby.Peer {
	var out []lobby.Peer
	for _, m := range f.Members {
		p := Peer(m)
		if id, err := strconv.Atoi(m.Group); err == nil && m.InRoom() {
			if room := f.ActiveRoom(id); room != nil {
				if _, ok := room.Members[lobby.Member{IP: m.Address, User: storage.Fold(m.Name)}]; ok {
					p.Room = room
				}
			}
		}
		out = append(out, p)
	}
	return out
}

// Peer is m as the relay identifies it (without its room).
func Peer(m *lobby.LobbyMember) lobby.Peer {
	return lobby.Peer{Key: m, Name: m.Name, Address: m.Address}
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
	info, err := rod.RelayCodec{}.WithPlayerEndpoint(info, netip.AddrPortFrom(netip.MustParseAddr(address), uint16(port)))
	if err != nil {
		panic(err)
	}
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
