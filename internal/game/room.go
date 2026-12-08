package game

import (
	"encoding/binary"
	"net/netip"
	"strconv"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
)

// RoomSpec is a title's normalized room registration.
type RoomSpec struct {
	Name, Product, GroupType, ParentID, Flags string
	MaxPlayers, MaxSpectators                 string
	Info, AdditionalInfo                      []byte
	GamePort, GameVersion, SDKVersion         string
	LocalIP                                   string
	// A protected room's join password (Brothers in Arms); never logged.
	Password string
}

// Equal reports whether two registrations have identical settings.
func (s RoomSpec) Equal(o RoomSpec) bool {
	return s.Name == o.Name && s.Product == o.Product && s.GroupType == o.GroupType &&
		s.ParentID == o.ParentID && s.Flags == o.Flags && s.MaxPlayers == o.MaxPlayers &&
		s.MaxSpectators == o.MaxSpectators && string(s.Info) == string(o.Info) &&
		string(s.AdditionalInfo) == string(o.AdditionalInfo) && s.GamePort == o.GamePort &&
		s.GameVersion == o.GameVersion && s.SDKVersion == o.SDKVersion && s.LocalIP == o.LocalIP &&
		s.Password == o.Password
}

// Member identifies a room member by source IP and case-folded account name.
type Member struct{ IP, User string }

// Room is a transient hosted or dedicated game room. All fields are guarded
// by the owning game runtime's state lock.
type Room struct {
	RoomSpec
	ID int
	// Owner is the case-folded owner identity; OwnerName the spelling the
	// game sent at sign-in.
	Owner, OwnerName string
	PeerIP           string
	// PublicAddress optionally advertises a relay; ownership keeps PeerIP.
	PublicAddress   string
	Profile         Profile
	Active          bool
	PendingUntil    time.Time
	Members         map[Member]struct{}
	MemberInfo      map[Member][]byte
	HostConnections map[any]struct{}
	Dedicated       bool
	WorkerPlayers   int
	WorkerRunID     string
}

func NewRoom(id int, owner, peerIP string, spec RoomSpec, profile Profile) *Room {
	return &Room{
		RoomSpec: spec, ID: id, Owner: owner, PeerIP: peerIP, Profile: profile,
		Members: map[Member]struct{}{}, MemberInfo: map[Member][]byte{}, HostConnections: map[any]struct{}{},
	}
}

func (r *Room) IDString() string { return strconv.Itoa(r.ID) }

func (r *Room) owner() Member { return Member{r.PeerIP, r.Owner} }

func (r *Room) PlayerCount() int {
	if r.Dedicated {
		return r.WorkerPlayers
	}
	count := 1
	for m := range r.Members {
		if m != r.owner() {
			count++
		}
	}
	return count
}

// CanJoin checks capacity; hosted rooms reserve the owner's slot before its
// self-join.
func (r *Room) CanJoin(m Member) bool {
	if _, ok := r.Members[m]; ok || (!r.Dedicated && m == r.owner()) {
		return true
	}
	occupied := r.PlayerCount()
	if r.Dedicated && len(r.Members) > occupied {
		// Worker reports can lag authenticated admissions.
		occupied = len(r.Members)
	}
	maximum, err := strconv.Atoi(r.MaxPlayers)
	return err == nil && occupied < maximum
}

func (r *Room) RemoveMember(m Member) {
	delete(r.Members, m)
	delete(r.MemberInfo, m)
}

// GroupFields is the common GS group layout with the title's advertised flags.
func (r *Room) GroupFields() ([]gs.Value, error) {
	flags, err := r.Profile.GroupFlags(r.Flags)
	if err != nil {
		return nil, err
	}
	owner := r.OwnerName
	if owner == "" {
		owner = r.Owner
	}
	public := r.PublicAddress
	if public == "" {
		public = r.PeerIP
	}
	local := r.LocalIP
	if local == "" {
		local = r.PeerIP
	}
	return []gs.Value{
		gs.S(r.GroupType), gs.S(r.Name), gs.S(r.IDString()), gs.S("1"), gs.S(r.ParentID),
		gs.S(flags), gs.S("2"), gs.S(owner), gs.S(""), gs.S(r.Product), gs.B(r.Info), gs.S("0"),
		gs.S(r.MaxPlayers), gs.S(strconv.Itoa(r.PlayerCount())), gs.S(r.MaxSpectators), gs.S("0"),
		gs.S(r.GameVersion), gs.S(r.SDKVersion), gs.S(public), gs.S(local),
	}, nil
}

// LobbyMember is a signed-in parent-lobby member, as announced to the others.
type LobbyMember struct {
	Name, Product         string
	Address, LocalAddress string
	// Send queues a lobby event (0xd1 push) on the member's connection.
	Send      func([]gs.Value)
	Info      []byte
	Group     string
	Announced bool
	// The parent lobby joined (operation 23); Group is the lobby or a room in it.
	Lobby string
}

func (m *LobbyMember) InRoom() bool { return m.Group != m.Lobby }

// EndpointShape describes player data that starts with an IPv4 address and a
// little-endian port (R6 and BiA operation 42) without revealing the address:
// its relation to the connection, and the port.
func EndpointShape(record []byte, peerIP string, bigEndian bool) string {
	if len(record) < 6 {
		return "none"
	}
	raw := [4]byte{record[0], record[1], record[2], record[3]}
	if bigEndian {
		raw = [4]byte{record[3], record[2], record[1], record[0]}
	}
	address := netip.AddrFrom4(raw)
	kind := "other"
	peer, err := netip.ParseAddr(peerIP)
	switch {
	case err == nil && peer == address:
		kind = "peer"
	case address.IsUnspecified():
		kind = "unspecified"
	case netip.MustParsePrefix("192.0.2.0/24").Contains(address):
		kind = "emulated" // PCSX2's Sockets backend
	case address.IsLoopback():
		kind = "loopback"
	default:
		first, second := record[0], record[1]
		if first == 10 || (first == 172 && second >= 16 && second <= 31) || (first == 192 && second == 168) {
			kind = "lan-" + strconv.Itoa(int(first))
		}
	}
	return kind + ":" + strconv.Itoa(int(binary.LittleEndian.Uint16(record[4:6])))
}
