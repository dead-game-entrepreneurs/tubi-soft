// Package lobby is the Lobby server: parent lobbies, hosted and dedicated rooms, membership and
// joins (0xd2, 0xd1 and the launcher's 0xd5/0xd9). See docs/services/lobby.md.
package lobby

import (
	"context"
	"encoding/binary"
	"errors"
	"net/netip"
	"strconv"
	"time"

	"github.com/dead-game-entrepreneurs/tubi-soft/internal/game"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubi-soft/internal/service"
)

// PendingRoomDuration bounds a registration awaiting its host's login.
const PendingRoomDuration = 120 * time.Second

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

// Member identifies a room member by source IP and case-folded account.
type Member struct{ IP, User string }

// Room is a transient hosted or dedicated room, guarded by Runtime.Mu.
type Room struct {
	RoomSpec
	ID               int
	Owner, OwnerName string // case-folded identity; spelling sent at sign-in
	PeerIP           string
	PublicAddress    string // optional relay advertisement
	Active           bool
	PendingUntil     time.Time
	Members          map[Member]struct{}
	MemberInfo       map[Member][]byte
	HostConnections  map[any]struct{}
	Dedicated        bool
	WorkerPlayers    int
	WorkerRunID      string
	// RoundStarted is when the room's current round started (zero between rounds), and
	// RoundState the latest round start's state value (MarkRound; docs/services/stats.md).
	RoundStarted time.Time
	RoundState   string
}

// LobbyMember is a signed-in parent-lobby member.
type LobbyMember struct {
	Name, Product         string
	Address, LocalAddress string
	// Send queues a lobby event (0xd1 push) on the member's connection.
	Send      func([]gs.Value)
	Info      []byte
	Group     string
	Announced bool
	// The parent lobby joined (operation 23); Group is it or a room in it.
	Lobby string
}

func (m *LobbyMember) InRoom() bool { return m.Group != m.Lobby }

// Dedicated is a healthy dedicated gameplay server's advertisement.
type Dedicated struct {
	Spec    RoomSpec
	Address string
	RunID   string
	Players int
}

// Directory is the title codec for discovery and parent lobbies.
type Directory interface {
	DiscoveryLogin(fields []gs.Value) error
	JoinParentLobby(fields []gs.Value) ([]gs.Value, error)
	ParentPlayerInfo(fields []gs.Value) ([]byte, error)
	LobbyIDs() []string
	ParentLobby(players int) ([]gs.Value, error)
	LobbyRecord(lobby string, players int) ([]gs.Value, error)
	GroupRefresh(values []gs.Value) (withChildren, resendMembers bool, err error)
	GroupRefreshFlags(values []gs.Value) (string, error)
	RoomCatalog(fields []gs.Value) error
	LauncherGroups() ([]gs.Value, error)
}

// Rooms is the title codec for room records and in-room operations.
type Rooms interface {
	Registration(fields []gs.Value, peerIP string) (RoomSpec, error)
	GroupFlags(flags string) (string, error)
	RoomJoinResult(room *Room) ([]gs.Value, error)
	RoomJoinFailure(room *Room, reason string) []gs.Value
	LobbyCreateResult(room *Room) ([]gs.Value, error)
	RoomUpdate(room *Room, subtype int, values []gs.Value) ([]gs.Value, error)
	RoomUpdateEvent(room *Room, subtype int) ([]gs.Value, error)
	RoomNotice(room *Room, subtype int, values []gs.Value) error
	RoomNoticeReply(room *Room, subtype int) []gs.Value
	RoomPlayerInfo(fields []gs.Value) ([]byte, error)
	GameStartedFields(room *Room) ([]gs.Value, error)
	GameConnected(room *Room, fields []gs.Value) error
	GameTransition(room *Room, fields []gs.Value) error
	HostEndpoint(room *Room, peerIP string) string
	PlayerEndpoint(info []byte, peerIP string) string
	// RoomStats is the room's game settings for the public stats document; only names the
	// title's notes establish (docs/services/stats.md#game-dependent-fields).
	RoomStats(room *Room) RoomStats
}

// Members is the title codec for parent-lobby member announcements.
type Members interface {
	LobbyMemberEvent(member *LobbyMember) ([]gs.Value, error)
	LobbyPlayerUpdate(member *LobbyMember) ([]gs.Value, error)
	LobbyMemberLeft(member *LobbyMember) ([]gs.Value, error)
	FriendLocation(member *LobbyMember) ([]gs.Value, error)
}

// Codec is a title's complete lobby codec.
type Codec interface {
	Directory
	Rooms
	Members
}

// Options configure the lobby for one title. Zero values are the common
// behavior; names starting with No negate a default the Python service had.
type Options struct {
	Codec Codec
	// Discovery serves the parent-lobby directory; Rooms adds hosting and
	// joining (Rooms implies Discovery).
	Discovery, Rooms bool
	// LobbyCreate: rooms are created by the lobby server (operation 12)
	// rather than the launcher's 0xd5 registration.
	LobbyCreate bool
	// Members: parent-lobby member announcements on the lobby connection.
	Members bool
	// SelfMemberEvent: a parent join also announces the joiner to itself.
	SelfMemberEvent bool
	// SelfRoomMemberEvent: self join/leave events for the client's own room.
	SelfRoomMemberEvent bool
	// NoRoomJoinMemberResend: a room join does not re-send its members.
	NoRoomJoinMemberResend bool
	// CreatorRoomListing: a room's creator also receives its listing.
	CreatorRoomListing bool
	// NegativeRoomIDs: rooms use non-positive group IDs.
	NegativeRoomIDs bool
	// FriendJoining answers operation 106 (join a friend's lobby or game).
	FriendJoining bool
	// ProductRoomCatalog answers operation 109.
	ProductRoomCatalog bool
	// NoGameStarted: joining guests get no GAME_STARTED (56).
	NoGameStarted bool
	// NoOwnerGameStarted: the owner gets no GAME_STARTED after its own data.
	NoOwnerGameStarted bool
	// RoomNoticeSubtypes are one-way in-room reports handled by RoomNotice.
	RoomNoticeSubtypes []int
	// Dedicated, when set, is polled for a dedicated server room.
	Dedicated func() *Dedicated
	// IgnoreLateGameReports: a 34 or 70 naming the last closed room, which raced its removal, is
	// ignored instead of closing (GR2). See docs/games/gr2/workers.md#join-and-lifetime.
	IgnoreLateGameReports bool
}

// HostChannel is the hosting client's reliable UDP channel
// (internal/service/hostchannel). Called with Runtime.Mu held.
type HostChannel interface {
	MemberInfo(room *Room, username, ip string, info []byte, isNew bool) (bool, error)
	MemberLeft(room *Room, username string)
}

// Relay rewrites peer endpoints for relayed rooms (internal/service/relay).
// Called with Runtime.Mu held; an error closes the connection.
type Relay interface {
	// MemberEvent rewrites a lobby push for one viewer (its account name).
	MemberEvent(event []gs.Value, viewer string) []gs.Value
	// MembershipChanged reports that the player with this Peer.Key moved
	// between groups or rooms.
	MembershipChanged(key any)
	// Confirm checks and rewrites player data a player published (parent or
	// room operation 42).
	Confirm(peer Peer, info []byte) ([]byte, error)
	// Room rewrites a created, activated or updated hosted room's
	// advertisement.
	Room(room *Room) error
	// OwnerRoom is a relayed room as its owner must see it (the room itself for most titles).
	OwnerRoom(room *Room) *Room
}

// Peer is a signed-in player as a relay sees it (RelayPeers).
type Peer struct {
	// Key is comparable: the player's *LobbyMember (or the *Room it hosts as a non-member) in a
	// members title, else its Member, shared by all its connections and rooms.
	Key           any
	Name, Address string
	// Room is the active room the player plays in (recorded as its member,
	// or hosting it without a lobby connection); nil outside a room.
	Room *Room
}

// RoomGuest is a guest's step in a hosted room, published for an adaptive
// relay policy (GuestJoined, GameConnected, GuestLeft).
type RoomGuest struct {
	Room   *Room
	Member Member
	// Name is the account as the client spelled it.
	Name string
	// Reason is why the guest left (GuestLeft only): left, moved,
	// disconnected or room-removed.
	Reason string
}

// Friends answers whether owner lists target (operation 106).
type Friends interface {
	IsFriend(owner, target string) bool
}

// Match receives the match lifecycle (internal/service/match).
type Match interface {
	// Results handles operation 30 for a members title.
	Results(ctx context.Context, s *service.Session, h gs.Header, values []gs.Value) (service.Outcome, error)
	// RoundStarted runs after an accepted operation-17 room update.
	RoundStarted(ctx context.Context, s *service.Session, room *Room, values []gs.Value) error
	// NoticeCompleted runs after a room notice with a completion reply.
	NoticeCompleted(ctx context.Context, s *service.Session, room *Room, subtype int) error
}

// MemberChange is published when a parent-lobby member joins, moves,
// updates its data or leaves (friends derives presence from it).
type MemberChange struct {
	Member *LobbyMember
	Left   bool
	// Session is the member's connection (for logs; may be nil).
	Session *service.Session
}

var (
	// RoomRemoved is published after a room leaves the registry.
	RoomRemoved = service.NewTopic[*Room]("lobby.room-removed")
	// MemberChanged is published on parent-lobby membership changes.
	MemberChanged = service.NewTopic[MemberChange]("lobby.member-changed")
	// GuestJoined is published when a player other than the owner joins a
	// hosted room.
	GuestJoined = service.NewTopic[RoomGuest]("lobby.guest-joined")
	// GameConnected is published when a room member's game-connected report
	// (operation 34) is accepted.
	GameConnected = service.NewTopic[RoomGuest]("lobby.game-connected")
	// GuestLeft is published when a guest leaves a hosted room.
	GuestLeft = service.NewTopic[RoomGuest]("lobby.guest-left")
)

// Base implements every codec method with the Python base class's default. Embed it and call
// Bind with the outer codec so defaults that call other hooks reach its overrides.
type Base struct {
	Slug string
	// BigEndianAddresses: player data addresses are host-order integers
	// (first octet high), as the NAT service reports them for this title.
	BigEndianAddresses bool
	// NoRefreshMemberResend: a group refresh does not re-send members.
	NoRefreshMemberResend bool
	self                  Codec
}

func (b *Base) Bind(self Codec) { b.self = self }

func (b *Base) bound() Codec {
	if b.self == nil {
		panic("lobby: Base.Bind was not called for " + b.Slug)
	}
	return b.self
}

func (b *Base) unsupported(what string) error { return game.Unsupported(b.Slug, what) }

func (b *Base) DiscoveryLogin([]gs.Value) error { return nil }
func (b *Base) JoinParentLobby([]gs.Value) ([]gs.Value, error) {
	return nil, b.unsupported("parent lobby join")
}
func (b *Base) ParentPlayerInfo([]gs.Value) ([]byte, error) {
	return nil, b.unsupported("parent player data")
}
func (b *Base) LobbyIDs() []string                  { return []string{"1"} }
func (b *Base) ParentLobby(int) ([]gs.Value, error) { return nil, b.unsupported("parent lobby") }
func (b *Base) LobbyRecord(_ string, players int) ([]gs.Value, error) {
	return b.bound().ParentLobby(players)
}
func (b *Base) GroupRefresh([]gs.Value) (bool, bool, error) {
	return true, !b.NoRefreshMemberResend, nil
}
func (b *Base) GroupRefreshFlags([]gs.Value) (string, error) { return "256", nil }
func (b *Base) RoomCatalog([]gs.Value) error                 { return b.unsupported("product room catalog") }
func (b *Base) LauncherGroups() ([]gs.Value, error)          { return nil, b.unsupported("launcher groups") }
func (b *Base) Registration([]gs.Value, string) (RoomSpec, error) {
	return RoomSpec{}, b.unsupported("registration")
}
func (b *Base) GroupFlags(string) (string, error) { return "", b.unsupported("group flags") }
func (b *Base) RoomJoinResult(room *Room) ([]gs.Value, error) {
	return []gs.Value{gs.S(strconv.Itoa(room.ID))}, nil
}
func (b *Base) RoomJoinFailure(*Room, string) []gs.Value { return nil }
func (b *Base) LobbyCreateResult(*Room) ([]gs.Value, error) {
	return nil, b.unsupported("lobby room creation")
}
func (b *Base) RoomUpdate(*Room, int, []gs.Value) ([]gs.Value, error) {
	return nil, b.unsupported("lobby room updates")
}
func (b *Base) RoomUpdateEvent(*Room, int) ([]gs.Value, error) { return nil, nil }
func (b *Base) RoomNotice(*Room, int, []gs.Value) error        { return b.unsupported("room reports") }
func (b *Base) RoomNoticeReply(*Room, int) []gs.Value          { return nil }
func (b *Base) RoomPlayerInfo(fields []gs.Value) ([]byte, error) {
	if len(fields) != 1 || !fields[0].IsBinary() || len(fields[0].Bytes) > 16384 {
		return nil, errors.New("invalid room player data")
	}
	return fields[0].Bytes, nil
}
func (b *Base) GameStartedFields(*Room) ([]gs.Value, error) {
	return nil, b.unsupported("join completion")
}
func (b *Base) GameConnected(*Room, []gs.Value) error {
	return b.unsupported("game-connected notification")
}
func (b *Base) GameTransition(*Room, []gs.Value) error {
	return b.unsupported("game-transition notification")
}
func (b *Base) HostEndpoint(*Room, string) string { return "unknown" }
func (b *Base) PlayerEndpoint(info []byte, peerIP string) string {
	return EndpointShape(info, peerIP, b.BigEndianAddresses)
}
func (b *Base) RoomStats(*Room) RoomStats { return RoomStats{} }
func (b *Base) LobbyMemberEvent(*LobbyMember) ([]gs.Value, error) {
	return nil, b.unsupported("lobby member notifications")
}
func (b *Base) LobbyPlayerUpdate(member *LobbyMember) ([]gs.Value, error) {
	return b.bound().LobbyMemberEvent(member)
}
func (b *Base) LobbyMemberLeft(*LobbyMember) ([]gs.Value, error) {
	return nil, b.unsupported("lobby member leave")
}
func (b *Base) FriendLocation(*LobbyMember) ([]gs.Value, error) {
	return nil, b.unsupported("friend joining")
}

// EndpointShape describes player data starting with an IPv4 address and LE port, for logs:
// "address:port (kind)", kind being peer, lan-N, emulated, loopback, unspecified or other.
func EndpointShape(record []byte, peerIP string, bigEndian bool) string {
	if len(record) < 6 {
		return "none"
	}
	raw := [4]byte{record[0], record[1], record[2], record[3]}
	if bigEndian {
		raw = [4]byte{record[3], record[2], record[1], record[0]}
	}
	address := netip.AddrFrom4(raw)
	octets := address.As4()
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
		first, second := octets[0], octets[1]
		if first == 10 || (first == 172 && second >= 16 && second <= 31) || (first == 192 && second == 168) {
			kind = "lan-" + strconv.Itoa(int(first))
		}
	}
	port := binary.LittleEndian.Uint16(record[4:6])
	return netip.AddrPortFrom(address, port).String() + " (" + kind + ")"
}
