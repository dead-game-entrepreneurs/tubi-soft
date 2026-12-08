package lobby_test

// Ports of internal/rooms/rooms_test.go (tests/test_rooms.py and the registry
// scoping test in tests/test_games.py) onto the lobby service's registry.

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/lobbytest"
)

func registration() []gs.Value {
	return lobbytest.XIIIRegistration("Example", "2?17?20?10?N?8:7777", "192.0.2.2")
}

// registry is a lobby whose state the test holds locked: tests call the
// registry API directly, as the old rooms tests did.
func registry(t *testing.T) (*lobbytest.Harness, *lobby.Service) {
	t.Helper()
	h := lobbytest.New(t, lobbytest.XIIIInfo, lobbytest.XIIIOptions())
	h.RT.Mu.Lock()
	t.Cleanup(h.RT.Mu.Unlock)
	return h, h.Lobby
}

func mustRegister(t *testing.T, l *lobby.Service, owner, ip string, fields []gs.Value) *lobby.Room {
	t.Helper()
	room, err := l.Register(owner, ip, fields)
	require.NoError(t, err)
	return room
}

func groupFields(t *testing.T, l *lobby.Service, room *lobby.Room) []gs.Value {
	t.Helper()
	fields, err := l.GroupFields(room)
	require.NoError(t, err)
	return fields
}

func children(t *testing.T, l *lobby.Service) []gs.Value {
	t.Helper()
	list, err := l.Children("")
	require.NoError(t, err)
	return list
}

func TestCapacityReservesOwnerAndCountsSharedAddressAccountsSeparately(t *testing.T) {
	_, l := registry(t)
	room := mustRegister(t, l, "host", "192.0.2.1", registration())
	room.MaxPlayers = "2"
	owner := lobby.Member{IP: room.PeerIP, User: room.Owner}
	first, second := lobby.Member{IP: "192.0.2.1", User: "first"}, lobby.Member{IP: "192.0.2.1", User: "second"}
	require.True(t, room.CanJoin(first), "first refused")
	room.Members[first] = struct{}{}
	require.False(t, room.CanJoin(second), "owner slot not reserved")
	require.True(t, room.CanJoin(owner), "owner slot not reserved")
	room.Members[owner] = struct{}{}
	require.True(t, room.CanJoin(first), "existing member refused")
	got := groupFields(t, l, room)[13]
	require.True(t, got.Is("2"), "player count %v", got)
	delete(room.Members, first)
	require.True(t, room.CanJoin(second), "freed slot refused")
}

func TestReducedLimitBlocksNewMembersWithoutEvictingExistingMembers(t *testing.T) {
	_, l := registry(t)
	room := mustRegister(t, l, "host", "192.0.2.1", registration())
	first, second := lobby.Member{IP: "192.0.2.2", User: "first"}, lobby.Member{IP: "192.0.2.3", User: "second"}
	room.Members[first] = struct{}{}
	room.MaxPlayers = "1"
	require.False(t, room.CanJoin(second), "new member admitted over the reduced limit")
	require.True(t, room.CanJoin(first), "existing member evicted")
	require.True(t, room.CanJoin(lobby.Member{IP: room.PeerIP, User: room.Owner}), "owner refused")
}

func TestDedicatedCapacityCountsReportedPlayersAndPendingGSMembers(t *testing.T) {
	_, l := registry(t)
	room := mustRegister(t, l, "worker", "192.0.2.1", registration())
	room.Dedicated, room.MaxPlayers = true, "2"
	first, second, third := lobby.Member{IP: "192.0.2.2", User: "first"}, lobby.Member{IP: "192.0.2.2", User: "second"},
		lobby.Member{IP: "192.0.2.2", User: "third"}
	room.Members[first] = struct{}{}
	require.True(t, room.CanJoin(second), "second refused") // No synthetic owner slot.
	room.Members[second] = struct{}{}
	require.False(t, room.CanJoin(third), "third admitted over pending members") // Server reports can lag GS.
	room.Members = map[lobby.Member]struct{}{}
	room.WorkerPlayers = 2
	require.False(t, room.CanJoin(third), "third admitted over reported players")
	room.Members[first] = struct{}{}
	require.True(t, room.CanJoin(first), "existing member refused")
}

func TestHostConnectionsRequireOwnershipAndOnlyTheLastDepartureRemovesTheRoom(t *testing.T) {
	_, l := registry(t)
	room := mustRegister(t, l, "host", "198.51.100.2", registration())
	l.Activate(room.ID, room.Owner, room.PeerIP)
	first, second, guest := new(int), new(int), new(int)
	require.False(t, l.BindHost(room, "guest", room.PeerIP, guest), "non-owner bound")
	require.False(t, l.BindHost(room, "host", "198.51.100.3", guest), "owner bound from another address")
	require.True(t, l.BindHost(room, room.Owner, room.PeerIP, first), "owner not bound")
	require.True(t, l.BindHost(room, room.Owner, room.PeerIP, second), "owner not bound")
	require.False(t, l.UnbindHost(room, guest), "unbinding a stranger removed the room")
	require.False(t, l.UnbindHost(room, first), "unbinding removed the room early")
	require.Same(t, room, l.ActiveRoom(room.ID), "room gone with a host connection left")
	require.True(t, l.UnbindHost(room, second), "last host connection did not remove the room")
	require.Nil(t, l.ActiveRoom(room.ID), "last host connection did not remove the room")
	require.False(t, l.UnbindHost(room, second), "second unbind removed again")
}

func gameStartedAddresses(t *testing.T, l *lobby.Service, room *lobby.Room) []gs.Value {
	t.Helper()
	fields, err := l.Codec().GameStartedFields(room)
	require.NoError(t, err)
	return fields[1].Items[3:]
}

func texts(values []gs.Value, want ...string) bool {
	if len(values) != len(want) {
		return false
	}
	for i := range values {
		if !values[i].Is(want[i]) {
			return false
		}
	}
	return true
}

func TestPublicAndClientSuppliedAddressesRemainDistinctAndNonempty(t *testing.T) {
	_, l := registry(t)
	room := mustRegister(t, l, "host", "198.51.100.2", registration())
	l.Activate(room.ID, room.Owner, room.PeerIP)
	got := gameStartedAddresses(t, l, room)
	require.True(t, texts(got, "198.51.100.2", "192.0.2.2"), "game started %v", got)
	got = groupFields(t, l, room)[18:]
	require.True(t, texts(got, "198.51.100.2", "192.0.2.2"), "group %v", got)
}

func TestUnusableSuppliedAddressesFallBackToObservedAddress(t *testing.T) {
	for _, supplied := range []string{"", "not-an-address", "0.0.0.0", "127.0.0.1", "255.255.255.255"} {
		t.Run(supplied, func(t *testing.T) {
			_, l := registry(t)
			values := registration()
			values[2].Items[13] = gs.S(supplied)
			room := mustRegister(t, l, "host", "198.51.100.2", values)
			l.Activate(room.ID, room.Owner, room.PeerIP)
			got := gameStartedAddresses(t, l, room)
			require.True(t, texts(got, room.PeerIP, room.PeerIP), "game started %v", got)
			got = groupFields(t, l, room)[18:]
			require.True(t, texts(got, room.PeerIP, room.PeerIP), "group %v", got)
		})
	}
}

func TestRemoveEventRequiresOwnerAndOccursOnce(t *testing.T) {
	h, l := registry(t)
	room := mustRegister(t, l, "user", "192.0.2.2", registration())
	var removed []*lobby.Room
	unsubscribe := service.Subscribe(h.RT, lobby.RoomRemoved, func(room *lobby.Room) { removed = append(removed, room) })
	l.Remove(room.ID, "other", room.PeerIP)
	require.Empty(t, removed, "non-owner removal")
	l.Remove(room.ID, room.Owner, room.PeerIP)
	l.Remove(room.ID, room.Owner, room.PeerIP)
	require.Len(t, removed, 1)
	require.Same(t, room, removed[0])
	unsubscribe()
	next := mustRegister(t, l, "user", "192.0.2.2", registration())
	l.Remove(next.ID, next.Owner, next.PeerIP)
	require.Len(t, removed, 1, "unsubscribed listener called")
}

func TestRoomRequiresOwnerActivationAndDisappearsOnRemove(t *testing.T) {
	_, l := registry(t)
	room := mustRegister(t, l, "user", "192.0.2.2", registration())
	require.Empty(t, children(t, l), "pending room listed")
	require.Nil(t, l.Activate(room.ID, "other", "192.0.2.2"), "activated by another owner")
	require.Nil(t, l.Activate(room.ID, "user", "192.0.2.3"), "activated from another address")
	require.Same(t, room, l.Activate(room.ID, "user", "192.0.2.2"), "owner activation failed")
	listed := children(t, l)
	require.True(t, listed[0].Items[2].Is(room.IDString()), "children %v", listed)
	require.Equal(t, "2?17?20?10?N?8:7777", string(listed[0].Items[10].Bytes), "children %v", listed)
	l.Remove(room.ID, "other", "192.0.2.2")
	require.Len(t, children(t, l), 1, "removed by another owner")
	l.Remove(room.ID, "user", "192.0.2.2")
	require.Empty(t, children(t, l), "room still listed")
}

func TestRejectsUnsupportedRequestsAndDuplicateActiveRooms(t *testing.T) {
	_, l := registry(t)
	malformed := registration()
	malformed[2].Items[7] = gs.S("not binary")
	_, err := l.Register("user", "192.0.2.2", malformed)
	require.Error(t, err, "malformed registration accepted")
	private := registration()
	private[2].Items[9] = gs.S("secret")
	_, err = l.Register("user", "192.0.2.2", private)
	require.Error(t, err, "password registration accepted")
	room := mustRegister(t, l, "user", "192.0.2.2", registration())
	l.Activate(room.ID, room.Owner, room.PeerIP)
	_, err = l.Register("user", "192.0.2.2", registration())
	require.ErrorIs(t, err, lobby.ErrActiveRoom, "duplicate active room")
}

func TestRegistrationWithNewSettingsReplacesUnfinishedRoom(t *testing.T) {
	_, l := registry(t)
	room := mustRegister(t, l, "user", "192.0.2.2", registration())
	updated := registration()
	updated[2].Items[7] = gs.B([]byte("2?18?20?10?N?8:7777"))
	replacement := mustRegister(t, l, room.Owner, room.PeerIP, updated)
	require.NotEqual(t, room.ID, replacement.ID, "room ID kept")
	require.Nil(t, l.Activate(room.ID, room.Owner, room.PeerIP), "replaced room activated")
	require.Same(t, replacement, l.Activate(replacement.ID, room.Owner, room.PeerIP), "replacement not activated")
	require.Equal(t, "2?18?20?10?N?8:7777", string(replacement.Info))
}

func TestPendingRoomSurvivesLauncherCloseButEventuallyExpires(t *testing.T) {
	h, l := registry(t)
	room := mustRegister(t, l, "user", "192.0.2.2", registration())
	h.Clock.Advance(lobby.PendingRoomDuration - time.Second)
	l.ExpirePending()
	require.Same(t, room, l.Activate(room.ID, "user", "192.0.2.2"), "room expired early")
	h.Clock.Advance(2 * time.Second)
	l.ExpirePending()
	require.Len(t, children(t, l), 1, "active room expired")
	abandoned := mustRegister(t, l, "other", "192.0.2.3", registration())
	h.Clock.Advance(lobby.PendingRoomDuration)
	l.ExpirePending()
	require.Nil(t, l.Activate(abandoned.ID, "other", "192.0.2.3"), "abandoned room activated")
	mustRegister(t, l, "other", "192.0.2.3", registration())
}

// From tests/test_games.py: each title's lobby keeps its own rooms, even
// for the same owner and address.
func TestRoomCatalogAndActivationAreScopedEvenForSameOwnerAndIP(t *testing.T) {
	fixtureInfo := lobbytest.XIIIInfo
	fixtureInfo.Slug, fixtureInfo.Product = "fixture", "FIXTURE"
	scoped := func(product string) []gs.Value {
		return []gs.Value{gs.S("12"), gs.S("1"), gs.L(
			gs.S("launcher"), gs.S("1"), gs.S("Same name"), gs.S(product), gs.S("6"), gs.S("16"), gs.S("0"),
			gs.B([]byte("opaque")), gs.B([]byte{0}), gs.S(""), gs.S("1.0"), gs.S("fixture-sdk"), gs.S("8208"),
			gs.S("192.0.2.2"), gs.S("7777"), gs.B(nil))}
	}
	_, xiii := registry(t)
	other := lobbytest.New(t, fixtureInfo, lobby.Options{Codec: lobbytest.NewXIII(fixtureInfo), Rooms: true})
	other.RT.Mu.Lock()
	defer other.RT.Mu.Unlock()
	first := mustRegister(t, xiii, "shared", "192.0.2.2", scoped(lobbytest.XIIIInfo.Product))
	second := mustRegister(t, other.Lobby, "shared", "192.0.2.2", scoped(fixtureInfo.Product))
	for _, c := range []struct {
		l    *lobby.Service
		room *lobby.Room
	}{{xiii, first}, {other.Lobby, second}} {
		require.Same(t, c.room, c.l.Activate(c.room.ID, c.room.Owner, c.room.PeerIP), "room %d not activated", c.room.ID)
		listed := children(t, c.l)
		require.Len(t, listed, 1, "children of %s: %v", c.room.Product, listed)
		require.True(t, listed[0].Items[2].Is(c.room.IDString()), "children of %s: %v", c.room.Product, listed)
	}
	_, err := xiii.Register("other", first.PeerIP, scoped(fixtureInfo.Product))
	require.Error(t, err, "registration for another product accepted")
}

func TestDedicatedServerIsListedWithoutAnOwnerAndReplacedOnANewRun(t *testing.T) {
	opts := lobbytest.XIIIOptions()
	var current *lobby.Dedicated
	opts.Dedicated = func() *lobby.Dedicated { return current }
	h := lobbytest.New(t, lobbytest.XIIIInfo, opts)
	l := h.Lobby
	var removed []int
	h.Locked(func() {
		service.Subscribe(h.RT, lobby.RoomRemoved, func(room *lobby.Room) { removed = append(removed, room.ID) })
		spec := lobby.RoomSpec{Name: "Dedicated", Product: lobbytest.XIIIInfo.Product, GroupType: "6", ParentID: "1",
			Flags: "0", MaxPlayers: "8", GamePort: "7777"}
		current = &lobby.Dedicated{Spec: spec, Address: "203.0.113.5", RunID: "a", Players: 3}
		listed := children(t, l)
		require.Len(t, listed, 1, "children %v", listed)
		require.True(t, listed[0].Items[2].Is("1000"), "children %v", listed)
		require.True(t, listed[0].Items[13].Is("3"), "children %v", listed)
		require.True(t, listed[0].Items[18].Is("203.0.113.5"), "children %v", listed)
		room := l.ActiveRoom(1000)
		require.NotNil(t, room)
		require.True(t, room.Dedicated, "dedicated room %+v", room)
		require.False(t, l.BindHost(room, room.Owner, room.PeerIP, new(int)), "dedicated room bound a host")
		current.Players = 5
		got := children(t, l)[0].Items[13]
		require.True(t, got.Is("5"), "players %v", got)
		current = &lobby.Dedicated{Spec: spec, Address: "203.0.113.5", RunID: "b"}
		require.Nil(t, l.ActiveRoom(1000), "new run kept the old room")
		require.NotNil(t, l.ActiveRoom(1001), "new run not listed")
		require.Equal(t, []int{1000}, removed, "new run")
		current = nil
		require.Empty(t, children(t, l), "server gone")
		require.Len(t, removed, 2, "server gone: removed %v", removed)
	})
}
