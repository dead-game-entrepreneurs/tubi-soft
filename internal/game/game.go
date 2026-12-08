// Package game defines the contract between the shared GS services and title
// adapters (the Python service's games/base.py). Shared packages never guess a
// title's schema; each adapter implements Profile, usually by embedding Base
// and overriding the hooks its wire format supports.
package game

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

// ErrUnsupported marks an operation whose wire format a title has not
// implemented or verified (UnsupportedOperation in the Python service).
var ErrUnsupported = errors.New("unsupported operation")

// Unsupported returns an ErrUnsupported error naming the title and operation.
func Unsupported(slug, what string) error {
	return fmt.Errorf("%s %s: %w", slug, what, ErrUnsupported)
}

// Info is a title's static identity and capability flags. Defaults are the
// zero values; flags that default to true in the Python service are negated
// here (for example NoGameStarted).
type Info struct {
	Slug, Product, DisplayName, GameVersion, SDKVersion string
	// Router TCP/host UDP, launcher TCP and NAT UDP.
	DefaultPorts      [3]int
	SupportsRooms     bool
	SupportsDiscovery bool
	ProxyServices     []string
	// INI section header for the bootstrap response; "" for none.
	BootstrapSection string
	// Bootstrap keys in order: router IP, router port, launcher port, NAT IP,
	// NAT port, then chat IP and chat port when ChatPort is set. Nil uses
	// DefaultBootstrapKeys.
	BootstrapKeys []string
	// Default chat (IRC) port; 0 for titles without a chat server.
	ChatPort int
	// Rooms created by the lobby server itself (0xd1 operation 12).
	LobbyCreate bool
	// The room owner does not also receive GAME_STARTED after its own
	// in-room player data (owner_game_started=False).
	NoOwnerGameStarted bool
	// Parent-lobby member announcements on the lobby connection itself.
	LobbyMembers bool
	// 0x62 is the personal-info update whose fifth field is the country (R6).
	ProfileCountryUpdate bool
	// A parent join also announces the joining player to itself (BiA).
	SelfMemberEvent bool
	// Self join/leave events for the client's own room membership (187).
	SelfRoomMemberEvent bool
	// A room join does not re-send the room's members
	// (room_join_resends_members=False).
	NoRoomJoinMemberResend bool
	// A group refresh (operation 9) does not re-send the known members
	// (refresh_resends_members=False).
	NoRefreshMemberResend bool
	// A room's creator also receives the new room's listing.
	CreatorRoomListing bool
	// The NAT server's reported address is a host-order integer with the first
	// octet in the high byte (BiA). False puts the first octet in the low byte.
	NATAddressBigEndian bool
	// Game rooms use non-positive group IDs.
	NegativeRoomIDs bool
	// Operation 106 (join a friend's lobby or game) is answered.
	FriendJoining bool
	// Product-wide room catalog on the wait connection (187 operation 109).
	ProductRoomCatalog bool
	// Joining guests do not receive GAME_STARTED (game_started=False).
	NoGameStarted bool
	// The two login notices; TUBISOFT_<SLUG>_NEWS_1/_2 replace them.
	News [2]string
	// One-way in-room reports handled by RoomNotice.
	RoomNoticeSubtypes []int
}

var DefaultBootstrapKeys = []string{"routerip0", "routerport0", "routerlauncherport0", "natserverip0", "natserverport0"}

func (i *Info) HasProxyServices() bool { return len(i.ProxyServices) > 0 }

func (i *Info) IsRoomNotice(subtype int) bool {
	for _, s := range i.RoomNoticeSubtypes {
		if s == subtype {
			return true
		}
	}
	return false
}

// Options are passed to a title's factory.
type Options struct {
	// Info is the definition's Info after configuration overrides (news, and
	// SupportsRooms when a GR2 worker directory is configured).
	Info Info
	// Store holds shared accounts and title ladders.
	Store storage.Store
	Log   *slog.Logger
}

// Definition registers a title in cmd/tubisoft.
type Definition struct {
	Info Info
	New  func(Options) (Profile, error)
}

// Ladder is a title's stored match ladder. Changes are title-defined values
// handed back to the same title's MatchResultsEvent.
type Ladder interface {
	// Provisional validates a mid-round report and returns the rating
	// changes so far without storing anything.
	Provisional(ctx context.Context, entries []gs.Value, mode gs.Value) (any, error)
	// Record stores a finished match's latest report.
	Record(ctx context.Context, entries []gs.Value, mode gs.Value) (any, error)
}

// Profile is a title adapter. Methods returning a nil []gs.Value with a nil
// error mean "none" where the Python hook returned None. Any error closes the
// requesting connection, as a raised ValueError did in the Python service.
//
// A mode argument of the zero gs.Value means no recorded mode (None).
type Profile interface {
	Info() *Info

	Bootstrap(address string, routerPort, launcherPort int, natAddress string, natPort, chatPort int) []byte
	DiscoveryLogin(fields []gs.Value) error
	JoinParentLobby(fields []gs.Value) ([]gs.Value, error)
	ParentPlayerInfo(fields []gs.Value) ([]byte, error)
	RoomPlayerInfo(fields []gs.Value) ([]byte, error)
	PlayerEndpoint(info []byte, peerIP string) string
	RoomCatalog(fields []gs.Value) error
	AccountFailure(messageType int, reason string) []gs.Value
	LoginNotices(fields []gs.Value) ([]gs.Value, error)
	RankingTable(fields []gs.Value, username string) ([]gs.Value, error)
	Registration(fields []gs.Value, peerIP string) (RoomSpec, error)
	ParentLobby(players int) ([]gs.Value, error)
	PlayerInfoID(name string) string
	LobbyIDs() []string
	LobbyRecord(lobby string, players int) ([]gs.Value, error)
	LauncherGroups() ([]gs.Value, error)
	GroupFlags(flags string) (string, error)
	GameStartedFields(room *Room) ([]gs.Value, error)
	HostEndpoint(room *Room, peerIP string) string
	GroupRefresh(values []gs.Value) (withChildren, resendMembers bool, err error)
	GroupRefreshFlags(values []gs.Value) (string, error)
	FriendPresence(inRoom bool) (status int, product string)
	RoomUpdateEvent(room *Room, subtype int) ([]gs.Value, error)
	FriendLocation(member *LobbyMember) ([]gs.Value, error)
	RoomJoinFailure(room *Room, reason string) []gs.Value
	RoomJoinResult(room *Room) ([]gs.Value, error)
	LobbyCreateResult(room *Room) ([]gs.Value, error)
	RoomUpdate(room *Room, subtype int, values []gs.Value) ([]gs.Value, error)
	RoomNotice(room *Room, subtype int, values []gs.Value) error
	RoomNoticeReply(room *Room, subtype int) []gs.Value
	GameConnected(room *Room, fields []gs.Value) error
	GameTransition(room *Room, fields []gs.Value) error
	PlayerPort(info []byte) (int, error)
	// MemberEvents are the host-channel events for a guest's player data.
	MemberEvents(room *Room, username, ip string, info []byte, isNew bool) ([][]gs.Value, error)
	MemberLeft(username string) ([]gs.Value, error)
	HostOperation(room *Room, fields []gs.Value) ([]gs.Value, error)
	LobbyMemberEvent(member *LobbyMember) ([]gs.Value, error)
	LobbyPlayerUpdate(member *LobbyMember) ([]gs.Value, error)
	LobbyMemberLeft(member *LobbyMember) ([]gs.Value, error)
	MatchStartedEvent(room *Room, matchID int) ([]gs.Value, error)
	MatchResultsEvent(matchID string, entries []gs.Value, mode gs.Value, changes any) ([]gs.Value, error)
	// MatchLadder is the title's stored ladder, or nil.
	MatchLadder() Ladder
	LadderRankingTable(ctx context.Context, fields []gs.Value, username string) ([]gs.Value, error)
}

// Base implements every hook with the Python base class's default. Embed it
// and call Bind(self) from the constructor: defaults that call other hooks
// (LobbyRecord, LobbyPlayerUpdate, LadderRankingTable) dispatch through the
// bound profile so overrides apply.
type Base struct {
	Meta Info
	self Profile
}

func NewBase(info Info) Base { return Base{Meta: info} }

func (b *Base) Bind(self Profile) { b.self = self }
func (b *Base) Info() *Info       { return &b.Meta }

func (b *Base) bound() Profile {
	if b.self == nil {
		panic("game: Base.Bind was not called for " + b.Meta.Slug)
	}
	return b.self
}

func (b *Base) unsupported(what string) error { return Unsupported(b.Meta.Slug, what) }

func (b *Base) RequireRooms() error {
	if !b.Meta.SupportsRooms {
		return b.unsupported("room operations")
	}
	return nil
}

func (b *Base) RequireDiscovery() error {
	if !b.Meta.SupportsDiscovery && !b.Meta.SupportsRooms {
		return b.unsupported("discovery")
	}
	return nil
}

func (b *Base) Bootstrap(address string, routerPort, launcherPort int, natAddress string, natPort, chatPort int) []byte {
	keys := b.Meta.BootstrapKeys
	if keys == nil {
		keys = DefaultBootstrapKeys
	}
	values := []string{address, strconv.Itoa(routerPort), strconv.Itoa(launcherPort)}
	if natAddress != "" && natPort != 0 {
		values = append(values, natAddress, strconv.Itoa(natPort))
		if chatPort != 0 {
			values = append(values, address, strconv.Itoa(chatPort))
		}
	}
	var lines []string
	if b.Meta.BootstrapSection != "" {
		lines = append(lines, "["+b.Meta.BootstrapSection+"]")
	}
	for i, value := range values {
		if i >= len(keys) {
			break
		}
		lines = append(lines, keys[i]+"="+value)
	}
	return []byte(strings.Join(lines, "\r\n") + "\r\n")
}

func (b *Base) DiscoveryLogin([]gs.Value) error { return b.RequireDiscovery() }
func (b *Base) JoinParentLobby([]gs.Value) ([]gs.Value, error) {
	return nil, b.unsupported("parent lobby join")
}
func (b *Base) ParentPlayerInfo([]gs.Value) ([]byte, error) {
	return nil, b.unsupported("parent player data")
}

func (b *Base) RoomPlayerInfo(fields []gs.Value) ([]byte, error) {
	if len(fields) != 1 || !fields[0].IsBinary() || len(fields[0].Bytes) > 16384 {
		return nil, errors.New("invalid room player data")
	}
	return fields[0].Bytes, nil
}

func (b *Base) PlayerEndpoint(info []byte, peerIP string) string {
	return EndpointShape(info, peerIP, b.Meta.NATAddressBigEndian)
}

func (b *Base) RoomCatalog([]gs.Value) error          { return b.unsupported("product room catalog") }
func (b *Base) AccountFailure(int, string) []gs.Value { return nil }
func (b *Base) LoginNotices([]gs.Value) ([]gs.Value, error) {
	return nil, b.unsupported("login notices")
}
func (b *Base) RankingTable([]gs.Value, string) ([]gs.Value, error) {
	return nil, b.unsupported("ranking queries")
}
func (b *Base) Registration([]gs.Value, string) (RoomSpec, error) {
	return RoomSpec{}, b.unsupported("registration")
}
func (b *Base) ParentLobby(int) ([]gs.Value, error) { return nil, b.unsupported("parent lobby") }
func (b *Base) PlayerInfoID(name string) string     { return name }
func (b *Base) LobbyIDs() []string                  { return []string{"1"} }
func (b *Base) LobbyRecord(_ string, players int) ([]gs.Value, error) {
	return b.bound().ParentLobby(players)
}
func (b *Base) LauncherGroups() ([]gs.Value, error) { return nil, b.unsupported("launcher groups") }
func (b *Base) GroupFlags(string) (string, error)   { return "", b.unsupported("group flags") }
func (b *Base) GameStartedFields(*Room) ([]gs.Value, error) {
	return nil, b.unsupported("join completion")
}
func (b *Base) HostEndpoint(*Room, string) string { return "unknown" }
func (b *Base) GroupRefresh([]gs.Value) (bool, bool, error) {
	return true, !b.Meta.NoRefreshMemberResend, nil
}
func (b *Base) GroupRefreshFlags([]gs.Value) (string, error) { return "256", nil }
func (b *Base) FriendPresence(inRoom bool) (int, string) {
	if inRoom {
		return 9, b.Meta.Product
	}
	return 0, ""
}
func (b *Base) RoomUpdateEvent(*Room, int) ([]gs.Value, error) { return nil, nil }
func (b *Base) FriendLocation(*LobbyMember) ([]gs.Value, error) {
	return nil, b.unsupported("friend joining")
}
func (b *Base) RoomJoinFailure(*Room, string) []gs.Value { return nil }
func (b *Base) RoomJoinResult(room *Room) ([]gs.Value, error) {
	return []gs.Value{gs.S(strconv.Itoa(room.ID))}, nil
}
func (b *Base) LobbyCreateResult(*Room) ([]gs.Value, error) {
	return nil, b.unsupported("lobby room creation")
}
func (b *Base) RoomUpdate(*Room, int, []gs.Value) ([]gs.Value, error) {
	return nil, b.unsupported("lobby room updates")
}
func (b *Base) RoomNotice(*Room, int, []gs.Value) error { return b.unsupported("room reports") }
func (b *Base) RoomNoticeReply(*Room, int) []gs.Value   { return nil }
func (b *Base) GameConnected(*Room, []gs.Value) error {
	return b.unsupported("game-connected notification")
}
func (b *Base) GameTransition(*Room, []gs.Value) error {
	return b.unsupported("game-transition notification")
}
func (b *Base) PlayerPort([]byte) (int, error) { return 0, b.unsupported("player info") }
func (b *Base) MemberEvents(*Room, string, string, []byte, bool) ([][]gs.Value, error) {
	return nil, b.unsupported("member notifications")
}
func (b *Base) MemberLeft(string) ([]gs.Value, error) { return nil, b.unsupported("member leave") }
func (b *Base) HostOperation(*Room, []gs.Value) ([]gs.Value, error) {
	return nil, b.unsupported("host operations")
}
func (b *Base) LobbyMemberEvent(*LobbyMember) ([]gs.Value, error) {
	return nil, b.unsupported("lobby member notifications")
}
func (b *Base) LobbyPlayerUpdate(member *LobbyMember) ([]gs.Value, error) {
	return b.bound().LobbyMemberEvent(member)
}
func (b *Base) LobbyMemberLeft(*LobbyMember) ([]gs.Value, error) {
	return nil, b.unsupported("lobby member leave")
}
func (b *Base) MatchStartedEvent(*Room, int) ([]gs.Value, error) {
	return nil, b.unsupported("match start notifications")
}
func (b *Base) MatchResultsEvent(string, []gs.Value, gs.Value, any) ([]gs.Value, error) {
	return nil, b.unsupported("match result notifications")
}
func (b *Base) MatchLadder() Ladder { return nil }
func (b *Base) LadderRankingTable(_ context.Context, fields []gs.Value, username string) ([]gs.Value, error) {
	return b.bound().RankingTable(fields, username)
}
