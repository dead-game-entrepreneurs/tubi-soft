package lobby_test

// Ports of internal/rooms/rooms_test.go (tests/test_rooms.py and the registry
// scoping test in tests/test_games.py) onto the lobby service's registry.

import (
	"testing"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby/lobbytest"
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
	if err != nil {
		t.Fatal(err)
	}
	return room
}

func groupFields(t *testing.T, l *lobby.Service, room *lobby.Room) []gs.Value {
	t.Helper()
	fields, err := l.GroupFields(room)
	if err != nil {
		t.Fatal(err)
	}
	return fields
}

func children(t *testing.T, l *lobby.Service) []gs.Value {
	t.Helper()
	list, err := l.Children("")
	if err != nil {
		t.Fatal(err)
	}
	return list
}

func TestCapacityReservesOwnerAndCountsSharedAddressAccountsSeparately(t *testing.T) {
	_, l := registry(t)
	room := mustRegister(t, l, "host", "192.0.2.1", registration())
	room.MaxPlayers = "2"
	owner := lobby.Member{IP: room.PeerIP, User: room.Owner}
	first, second := lobby.Member{IP: "192.0.2.1", User: "first"}, lobby.Member{IP: "192.0.2.1", User: "second"}
	if !room.CanJoin(first) {
		t.Fatal("first refused")
	}
	room.Members[first] = struct{}{}
	if room.CanJoin(second) || !room.CanJoin(owner) {
		t.Fatal("owner slot not reserved")
	}
	room.Members[owner] = struct{}{}
	if !room.CanJoin(first) {
		t.Fatal("existing member refused")
	}
	if got := groupFields(t, l, room)[13]; !got.Is("2") {
		t.Fatalf("player count %v", got)
	}
	delete(room.Members, first)
	if !room.CanJoin(second) {
		t.Fatal("freed slot refused")
	}
}

func TestReducedLimitBlocksNewMembersWithoutEvictingExistingMembers(t *testing.T) {
	_, l := registry(t)
	room := mustRegister(t, l, "host", "192.0.2.1", registration())
	first, second := lobby.Member{IP: "192.0.2.2", User: "first"}, lobby.Member{IP: "192.0.2.3", User: "second"}
	room.Members[first] = struct{}{}
	room.MaxPlayers = "1"
	if room.CanJoin(second) || !room.CanJoin(first) || !room.CanJoin(lobby.Member{IP: room.PeerIP, User: room.Owner}) {
		t.Fatal("reduced limit")
	}
}

func TestDedicatedCapacityCountsReportedPlayersAndPendingGSMembers(t *testing.T) {
	_, l := registry(t)
	room := mustRegister(t, l, "worker", "192.0.2.1", registration())
	room.Dedicated, room.MaxPlayers = true, "2"
	first, second, third := lobby.Member{IP: "192.0.2.2", User: "first"}, lobby.Member{IP: "192.0.2.2", User: "second"},
		lobby.Member{IP: "192.0.2.2", User: "third"}
	room.Members[first] = struct{}{}
	if !room.CanJoin(second) { // No synthetic owner slot.
		t.Fatal("second refused")
	}
	room.Members[second] = struct{}{}
	if room.CanJoin(third) { // Server reports can lag GS.
		t.Fatal("third admitted over pending members")
	}
	room.Members = map[lobby.Member]struct{}{}
	room.WorkerPlayers = 2
	if room.CanJoin(third) {
		t.Fatal("third admitted over reported players")
	}
	room.Members[first] = struct{}{}
	if !room.CanJoin(first) {
		t.Fatal("existing member refused")
	}
}

func TestHostConnectionsRequireOwnershipAndOnlyTheLastDepartureRemovesTheRoom(t *testing.T) {
	_, l := registry(t)
	room := mustRegister(t, l, "host", "198.51.100.2", registration())
	l.Activate(room.ID, room.Owner, room.PeerIP)
	first, second, guest := new(int), new(int), new(int)
	if l.BindHost(room, "guest", room.PeerIP, guest) || l.BindHost(room, "host", "198.51.100.3", guest) {
		t.Fatal("non-owner bound")
	}
	if !l.BindHost(room, room.Owner, room.PeerIP, first) || !l.BindHost(room, room.Owner, room.PeerIP, second) {
		t.Fatal("owner not bound")
	}
	if l.UnbindHost(room, guest) || l.UnbindHost(room, first) {
		t.Fatal("unbinding removed the room early")
	}
	if l.ActiveRoom(room.ID) != room {
		t.Fatal("room gone with a host connection left")
	}
	if !l.UnbindHost(room, second) || l.ActiveRoom(room.ID) != nil {
		t.Fatal("last host connection did not remove the room")
	}
	if l.UnbindHost(room, second) {
		t.Fatal("second unbind removed again")
	}
}

func gameStartedAddresses(t *testing.T, l *lobby.Service, room *lobby.Room) []gs.Value {
	t.Helper()
	fields, err := l.Codec().GameStartedFields(room)
	if err != nil {
		t.Fatal(err)
	}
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
	if got := gameStartedAddresses(t, l, room); !texts(got, "198.51.100.2", "192.0.2.2") {
		t.Fatalf("game started %v", got)
	}
	if got := groupFields(t, l, room)[18:]; !texts(got, "198.51.100.2", "192.0.2.2") {
		t.Fatalf("group %v", got)
	}
}

func TestUnusableSuppliedAddressesFallBackToObservedAddress(t *testing.T) {
	for _, supplied := range []string{"", "not-an-address", "0.0.0.0", "127.0.0.1", "255.255.255.255"} {
		t.Run(supplied, func(t *testing.T) {
			_, l := registry(t)
			values := registration()
			values[2].Items[13] = gs.S(supplied)
			room := mustRegister(t, l, "host", "198.51.100.2", values)
			l.Activate(room.ID, room.Owner, room.PeerIP)
			if got := gameStartedAddresses(t, l, room); !texts(got, room.PeerIP, room.PeerIP) {
				t.Fatalf("game started %v", got)
			}
			if got := groupFields(t, l, room)[18:]; !texts(got, room.PeerIP, room.PeerIP) {
				t.Fatalf("group %v", got)
			}
		})
	}
}

func TestRemoveEventRequiresOwnerAndOccursOnce(t *testing.T) {
	h, l := registry(t)
	room := mustRegister(t, l, "user", "192.0.2.2", registration())
	var removed []*lobby.Room
	unsubscribe := service.Subscribe(h.RT, lobby.RoomRemoved, func(room *lobby.Room) { removed = append(removed, room) })
	l.Remove(room.ID, "other", room.PeerIP)
	if len(removed) != 0 {
		t.Fatal("non-owner removal")
	}
	l.Remove(room.ID, room.Owner, room.PeerIP)
	l.Remove(room.ID, room.Owner, room.PeerIP)
	if len(removed) != 1 || removed[0] != room {
		t.Fatalf("removed %v", removed)
	}
	unsubscribe()
	next := mustRegister(t, l, "user", "192.0.2.2", registration())
	l.Remove(next.ID, next.Owner, next.PeerIP)
	if len(removed) != 1 {
		t.Fatal("unsubscribed listener called")
	}
}

func TestRoomRequiresOwnerActivationAndDisappearsOnRemove(t *testing.T) {
	_, l := registry(t)
	room := mustRegister(t, l, "user", "192.0.2.2", registration())
	if len(children(t, l)) != 0 {
		t.Fatal("pending room listed")
	}
	if l.Activate(room.ID, "other", "192.0.2.2") != nil || l.Activate(room.ID, "user", "192.0.2.3") != nil {
		t.Fatal("activated by another owner or address")
	}
	if l.Activate(room.ID, "user", "192.0.2.2") != room {
		t.Fatal("owner activation failed")
	}
	listed := children(t, l)
	if !listed[0].Items[2].Is(room.IDString()) || string(listed[0].Items[10].Bytes) != "2?17?20?10?N?8:7777" {
		t.Fatalf("children %v", listed)
	}
	l.Remove(room.ID, "other", "192.0.2.2")
	if len(children(t, l)) != 1 {
		t.Fatal("removed by another owner")
	}
	l.Remove(room.ID, "user", "192.0.2.2")
	if len(children(t, l)) != 0 {
		t.Fatal("room still listed")
	}
}

func TestRejectsUnsupportedRequestsAndDuplicateActiveRooms(t *testing.T) {
	_, l := registry(t)
	malformed := registration()
	malformed[2].Items[7] = gs.S("not binary")
	if _, err := l.Register("user", "192.0.2.2", malformed); err == nil {
		t.Fatal("malformed registration accepted")
	}
	private := registration()
	private[2].Items[9] = gs.S("secret")
	if _, err := l.Register("user", "192.0.2.2", private); err == nil {
		t.Fatal("password registration accepted")
	}
	room := mustRegister(t, l, "user", "192.0.2.2", registration())
	l.Activate(room.ID, room.Owner, room.PeerIP)
	if _, err := l.Register("user", "192.0.2.2", registration()); err != lobby.ErrActiveRoom {
		t.Fatalf("duplicate active room: %v", err)
	}
}

func TestRegistrationWithNewSettingsReplacesUnfinishedRoom(t *testing.T) {
	_, l := registry(t)
	room := mustRegister(t, l, "user", "192.0.2.2", registration())
	updated := registration()
	updated[2].Items[7] = gs.B([]byte("2?18?20?10?N?8:7777"))
	replacement := mustRegister(t, l, room.Owner, room.PeerIP, updated)
	if replacement.ID == room.ID {
		t.Fatal("room ID kept")
	}
	if l.Activate(room.ID, room.Owner, room.PeerIP) != nil {
		t.Fatal("replaced room activated")
	}
	if l.Activate(replacement.ID, room.Owner, room.PeerIP) != replacement {
		t.Fatal("replacement not activated")
	}
	if string(replacement.Info) != "2?18?20?10?N?8:7777" {
		t.Fatalf("info %q", replacement.Info)
	}
}

func TestPendingRoomSurvivesLauncherCloseButEventuallyExpires(t *testing.T) {
	h, l := registry(t)
	room := mustRegister(t, l, "user", "192.0.2.2", registration())
	h.Clock.Advance(lobby.PendingRoomDuration - time.Second)
	l.ExpirePending()
	if l.Activate(room.ID, "user", "192.0.2.2") != room {
		t.Fatal("room expired early")
	}
	h.Clock.Advance(2 * time.Second)
	l.ExpirePending()
	if len(children(t, l)) != 1 {
		t.Fatal("active room expired")
	}
	abandoned := mustRegister(t, l, "other", "192.0.2.3", registration())
	h.Clock.Advance(lobby.PendingRoomDuration)
	l.ExpirePending()
	if l.Activate(abandoned.ID, "other", "192.0.2.3") != nil {
		t.Fatal("abandoned room activated")
	}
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
		if c.l.Activate(c.room.ID, c.room.Owner, c.room.PeerIP) != c.room {
			t.Fatalf("room %d not activated", c.room.ID)
		}
		listed := children(t, c.l)
		if len(listed) != 1 || !listed[0].Items[2].Is(c.room.IDString()) {
			t.Fatalf("children of %s: %v", c.room.Product, listed)
		}
	}
	if _, err := xiii.Register("other", first.PeerIP, scoped(fixtureInfo.Product)); err == nil {
		t.Fatal("registration for another product accepted")
	}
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
		if len(listed) != 1 || !listed[0].Items[2].Is("1000") || !listed[0].Items[13].Is("3") || !listed[0].Items[18].Is("203.0.113.5") {
			t.Fatalf("children %v", listed)
		}
		room := l.ActiveRoom(1000)
		if room == nil || !room.Dedicated || l.BindHost(room, room.Owner, room.PeerIP, new(int)) {
			t.Fatalf("dedicated room %+v", room)
		}
		current.Players = 5
		if got := children(t, l)[0].Items[13]; !got.Is("5") {
			t.Fatalf("players %v", got)
		}
		current = &lobby.Dedicated{Spec: spec, Address: "203.0.113.5", RunID: "b"}
		if l.ActiveRoom(1000) != nil || l.ActiveRoom(1001) == nil || len(removed) != 1 || removed[0] != 1000 {
			t.Fatalf("new run: removed %v", removed)
		}
		current = nil
		if len(children(t, l)) != 0 || len(removed) != 2 {
			t.Fatalf("server gone: removed %v", removed)
		}
	})
}
