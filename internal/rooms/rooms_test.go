package rooms

// Ports of tests/test_rooms.py and the registry scoping test in
// tests/test_games.py.

import (
	"testing"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/xiii"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
)

var testNow = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

func newTestRegistry() *Registry { return NewRegistry(func() time.Time { return testNow }) }

func registration() []gs.Value {
	return []gs.Value{gs.S("12"), gs.S("1"), gs.L(
		gs.S("launcher"), gs.S("1"), gs.S("Example"), gs.S("XIIIPS2US"), gs.S("6"), gs.S("16"), gs.S("0"),
		gs.B([]byte("2?17?20?10?N?8:7777")), gs.B([]byte{0}), gs.S(""), gs.S("1.0"), gs.S("XIIIPS21.0"),
		gs.S("8208"), gs.S("192.0.2.2"), gs.S("7777"), gs.B(nil))}
}

var profile = xiii.New(xiii.Info)

func mustRegister(t *testing.T, r *Registry, owner, ip string, fields []gs.Value) *game.Room {
	t.Helper()
	room, err := r.Register(owner, ip, fields, profile)
	if err != nil {
		t.Fatal(err)
	}
	return room
}

func groupFields(t *testing.T, room *game.Room) []gs.Value {
	t.Helper()
	fields, err := room.GroupFields()
	if err != nil {
		t.Fatal(err)
	}
	return fields
}

func children(t *testing.T, r *Registry, product string) []gs.Value {
	t.Helper()
	list, err := r.Children(product, "")
	if err != nil {
		t.Fatal(err)
	}
	return list
}

func TestCapacityReservesOwnerAndCountsSharedAddressAccountsSeparately(t *testing.T) {
	room := mustRegister(t, newTestRegistry(), "host", "192.0.2.1", registration())
	room.MaxPlayers = "2"
	owner := game.Member{IP: room.PeerIP, User: room.Owner}
	first, second := game.Member{IP: "192.0.2.1", User: "first"}, game.Member{IP: "192.0.2.1", User: "second"}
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
	if got := groupFields(t, room)[13]; !got.Is("2") {
		t.Fatalf("player count %v", got)
	}
	delete(room.Members, first)
	if !room.CanJoin(second) {
		t.Fatal("freed slot refused")
	}
}

func TestReducedLimitBlocksNewMembersWithoutEvictingExistingMembers(t *testing.T) {
	room := mustRegister(t, newTestRegistry(), "host", "192.0.2.1", registration())
	first, second := game.Member{IP: "192.0.2.2", User: "first"}, game.Member{IP: "192.0.2.3", User: "second"}
	room.Members[first] = struct{}{}
	room.MaxPlayers = "1"
	if room.CanJoin(second) || !room.CanJoin(first) || !room.CanJoin(game.Member{IP: room.PeerIP, User: room.Owner}) {
		t.Fatal("reduced limit")
	}
}

func TestDedicatedCapacityCountsReportedPlayersAndPendingGSMembers(t *testing.T) {
	room := mustRegister(t, newTestRegistry(), "worker", "192.0.2.1", registration())
	room.Dedicated, room.MaxPlayers = true, "2"
	first, second, third := game.Member{IP: "192.0.2.2", User: "first"}, game.Member{IP: "192.0.2.2", User: "second"},
		game.Member{IP: "192.0.2.2", User: "third"}
	room.Members[first] = struct{}{}
	if !room.CanJoin(second) { // No synthetic owner slot.
		t.Fatal("second refused")
	}
	room.Members[second] = struct{}{}
	if room.CanJoin(third) { // Worker report can lag GS.
		t.Fatal("third admitted over pending members")
	}
	room.Members = map[game.Member]struct{}{}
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
	r := newTestRegistry()
	room := mustRegister(t, r, "host", "198.51.100.2", registration())
	r.Activate(room.ID, room.Owner, room.PeerIP, room.Product)
	first, second, guest := new(int), new(int), new(int)
	if r.BindHost(room, "guest", room.PeerIP, guest) || r.BindHost(room, "host", "198.51.100.3", guest) {
		t.Fatal("non-owner bound")
	}
	if !r.BindHost(room, room.Owner, room.PeerIP, first) || !r.BindHost(room, room.Owner, room.PeerIP, second) {
		t.Fatal("owner not bound")
	}
	if r.UnbindHost(room, guest) || r.UnbindHost(room, first) {
		t.Fatal("unbinding removed the room early")
	}
	if r.ActiveRoom(room.ID, "") != room {
		t.Fatal("room gone with a host connection left")
	}
	if !r.UnbindHost(room, second) || r.ActiveRoom(room.ID, "") != nil {
		t.Fatal("last host connection did not remove the room")
	}
	if r.UnbindHost(room, second) {
		t.Fatal("second unbind removed again")
	}
}

func gameStartedAddresses(t *testing.T, room *game.Room) []gs.Value {
	t.Helper()
	fields, err := room.Profile.GameStartedFields(room)
	if err != nil {
		t.Fatal(err)
	}
	return fields[1].Items[3:]
}

func TestPublicAndClientSuppliedAddressesRemainDistinctAndNonempty(t *testing.T) {
	r := newTestRegistry()
	room := mustRegister(t, r, "host", "198.51.100.2", registration())
	r.Activate(room.ID, room.Owner, room.PeerIP, room.Product)
	if got := gameStartedAddresses(t, room); !game.StringsEqual(got, "198.51.100.2", "192.0.2.2") {
		t.Fatalf("game started %v", got)
	}
	if got := groupFields(t, room)[18:]; !game.StringsEqual(got, "198.51.100.2", "192.0.2.2") {
		t.Fatalf("group %v", got)
	}
}

func TestUnusableSuppliedAddressesFallBackToObservedAddress(t *testing.T) {
	for _, supplied := range []string{"", "not-an-address", "0.0.0.0", "127.0.0.1", "255.255.255.255"} {
		t.Run(supplied, func(t *testing.T) {
			r := newTestRegistry()
			values := registration()
			values[2].Items[13] = gs.S(supplied)
			room := mustRegister(t, r, "host", "198.51.100.2", values)
			r.Activate(room.ID, room.Owner, room.PeerIP, room.Product)
			if got := gameStartedAddresses(t, room); !game.StringsEqual(got, room.PeerIP, room.PeerIP) {
				t.Fatalf("game started %v", got)
			}
			if got := groupFields(t, room)[18:]; !game.StringsEqual(got, room.PeerIP, room.PeerIP) {
				t.Fatalf("group %v", got)
			}
		})
	}
}

func TestRemoveEventRequiresOwnerAndOccursOnce(t *testing.T) {
	r := newTestRegistry()
	room := mustRegister(t, r, "user", "192.0.2.2", registration())
	var removed []*game.Room
	unregister := r.AddRemoveListener(func(room *game.Room) { removed = append(removed, room) })
	r.Remove(room.ID, "other", room.PeerIP)
	if len(removed) != 0 {
		t.Fatal("non-owner removal")
	}
	r.Remove(room.ID, room.Owner, room.PeerIP)
	r.Remove(room.ID, room.Owner, room.PeerIP)
	if len(removed) != 1 || removed[0] != room {
		t.Fatalf("removed %v", removed)
	}
	unregister()
	next := mustRegister(t, r, "user", "192.0.2.2", registration())
	r.Remove(next.ID, next.Owner, next.PeerIP)
	if len(removed) != 1 {
		t.Fatal("unregistered listener called")
	}
}

func TestRemoveDropsTheRoomsUnrecordedMatch(t *testing.T) {
	r := newTestRegistry()
	room := mustRegister(t, r, "user", "192.0.2.2", registration())
	other := mustRegister(t, r, "other", "192.0.2.3", registration())
	for _, owned := range []*game.Room{room, other} {
		matchID := itoa(r.NextMatchID(gs.S("3"), true))
		r.RoomMatches[owned.ID] = matchID
		r.MatchResults.Set(matchID, MatchResult{RoomID: owned.ID})
		r.MatchPlayers[matchID] = map[string]bool{owned.Owner: true}
	}
	kept := r.RoomMatches[other.ID]
	r.Remove(room.ID, room.Owner, room.PeerIP)
	if len(r.RoomMatches) != 1 || r.RoomMatches[other.ID] != kept {
		t.Fatalf("room matches %v", r.RoomMatches)
	}
	for name, keys := range map[string][]string{"results": r.MatchResults.keys, "modes": r.matchModes.keys} {
		if len(keys) != 1 || keys[0] != kept {
			t.Fatalf("%s %v", name, keys)
		}
	}
	if _, ok := r.MatchPlayers[kept]; !ok || len(r.MatchPlayers) != 1 {
		t.Fatalf("players %v", r.MatchPlayers)
	}
	if _, ok := r.ForgetMatch(room.ID); ok {
		t.Fatal("removed room still had a match")
	}
}

func TestRoomRequiresOwnerActivationAndDisappearsOnRemove(t *testing.T) {
	r := newTestRegistry()
	room := mustRegister(t, r, "user", "192.0.2.2", registration())
	if len(children(t, r, xiii.Info.Product)) != 0 {
		t.Fatal("pending room listed")
	}
	if r.Activate(room.ID, "other", "192.0.2.2", room.Product) != nil || r.Activate(room.ID, "user", "192.0.2.3", room.Product) != nil {
		t.Fatal("activated by another owner or address")
	}
	if r.Activate(room.ID, "user", "192.0.2.2", room.Product) != room {
		t.Fatal("owner activation failed")
	}
	listed := children(t, r, xiii.Info.Product)
	if !listed[0].Items[2].Is(room.IDString()) || string(listed[0].Items[10].Bytes) != "2?17?20?10?N?8:7777" {
		t.Fatalf("children %v", listed)
	}
	r.Remove(room.ID, "other", "192.0.2.2")
	if len(children(t, r, xiii.Info.Product)) != 1 {
		t.Fatal("removed by another owner")
	}
	r.Remove(room.ID, "user", "192.0.2.2")
	if len(children(t, r, xiii.Info.Product)) != 0 {
		t.Fatal("room still listed")
	}
}

func TestRejectsUnsupportedRequestsAndDuplicateActiveRooms(t *testing.T) {
	r := newTestRegistry()
	malformed := registration()
	malformed[2].Items[7] = gs.S("not binary")
	if _, err := r.Register("user", "192.0.2.2", malformed, profile); err == nil {
		t.Fatal("malformed registration accepted")
	}
	private := registration()
	private[2].Items[9] = gs.S("secret")
	if _, err := r.Register("user", "192.0.2.2", private, profile); err == nil {
		t.Fatal("password registration accepted")
	}
	room := mustRegister(t, r, "user", "192.0.2.2", registration())
	r.Activate(room.ID, room.Owner, room.PeerIP, room.Product)
	if _, err := r.Register("user", "192.0.2.2", registration(), profile); err == nil {
		t.Fatal("duplicate active room accepted")
	}
}

func TestRegistrationWithNewSettingsReplacesUnfinishedRoom(t *testing.T) {
	r := newTestRegistry()
	room := mustRegister(t, r, "user", "192.0.2.2", registration())
	updated := registration()
	updated[2].Items[7] = gs.B([]byte("2?18?20?10?N?8:7777"))
	replacement := mustRegister(t, r, room.Owner, room.PeerIP, updated)
	if replacement.ID == room.ID {
		t.Fatal("room ID kept")
	}
	if r.Activate(room.ID, room.Owner, room.PeerIP, room.Product) != nil {
		t.Fatal("replaced room activated")
	}
	if r.Activate(replacement.ID, room.Owner, room.PeerIP, room.Product) != replacement {
		t.Fatal("replacement not activated")
	}
	if string(replacement.Info) != "2?18?20?10?N?8:7777" {
		t.Fatalf("info %q", replacement.Info)
	}
}

func TestPendingRoomSurvivesLauncherCloseButEventuallyExpires(t *testing.T) {
	r := newTestRegistry()
	room := mustRegister(t, r, "user", "192.0.2.2", registration())
	r.ExpirePending(room.PendingUntil.Add(-time.Second))
	if r.Activate(room.ID, "user", "192.0.2.2", room.Product) != room {
		t.Fatal("room expired early")
	}
	r.ExpirePending(room.PendingUntil.Add(time.Second))
	if len(children(t, r, xiii.Info.Product)) != 1 {
		t.Fatal("active room expired")
	}
	abandoned := mustRegister(t, r, "other", "192.0.2.3", registration())
	r.ExpirePending(abandoned.PendingUntil)
	if r.Activate(abandoned.ID, "other", "192.0.2.3", abandoned.Product) != nil {
		t.Fatal("abandoned room activated")
	}
	mustRegister(t, r, "other", "192.0.2.3", registration())
}

// From tests/test_games.py.
func TestRoomCatalogAndActivationAreScopedEvenForSameOwnerAndIP(t *testing.T) {
	fixtureInfo := xiii.Info
	fixtureInfo.Slug, fixtureInfo.Product = "fixture", "FIXTURE"
	other := xiii.New(fixtureInfo)
	scoped := func(product string) []gs.Value {
		return []gs.Value{gs.S("12"), gs.S("1"), gs.L(
			gs.S("launcher"), gs.S("1"), gs.S("Same name"), gs.S(product), gs.S("6"), gs.S("16"), gs.S("0"),
			gs.B([]byte("opaque")), gs.B([]byte{0}), gs.S(""), gs.S("1.0"), gs.S("fixture-sdk"), gs.S("8208"),
			gs.S("192.0.2.2"), gs.S("7777"), gs.B(nil))}
	}
	r := newTestRegistry()
	first, err := r.Register("shared", "192.0.2.2", scoped(xiii.Info.Product), profile)
	if err != nil {
		t.Fatal(err)
	}
	second, err := r.Register("shared", "192.0.2.2", scoped(fixtureInfo.Product), other)
	if err != nil {
		t.Fatal(err)
	}
	if r.Activate(second.ID, "shared", second.PeerIP, xiii.Info.Product) != nil {
		t.Fatal("activated under another product")
	}
	for _, room := range []*game.Room{first, second} {
		if r.Activate(room.ID, room.Owner, room.PeerIP, room.Product) != room {
			t.Fatalf("room %d not activated", room.ID)
		}
		listed := children(t, r, room.Product)
		if len(listed) != 1 || !listed[0].Items[2].Is(room.IDString()) {
			t.Fatalf("children of %s: %v", room.Product, listed)
		}
	}
	if r.ActiveRoom(second.ID, xiii.Info.Product) != nil {
		t.Fatal("other product's room visible")
	}
	if _, err := r.Register("other", first.PeerIP, scoped(fixtureInfo.Product), profile); err == nil {
		t.Fatal("registration for another product accepted")
	}
}
