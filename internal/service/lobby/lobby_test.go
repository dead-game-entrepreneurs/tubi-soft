package lobby_test

// Ports of the lobby and room parts of internal/lobby/router_test.go
// (tests/test_router_handoffs.py) and internal/lobby/xiii_test.go. The
// router's launcher login is replaced by lobbytest's plain stand-in and the
// srp probe by a recording host channel.

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby/lobbytest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/servicetest"
)

const (
	hostIP  = "192.0.2.2"
	guestIP = "192.0.2.3"
)

var (
	xiiiProduct = lobbytest.XIIIInfo.Product
	op          = lobbytest.Op
)

func strs(texts ...string) []gs.Value {
	out := make([]gs.Value, len(texts))
	for i, t := range texts {
		out[i] = gs.S(t)
	}
	return out
}

func newXIII(t *testing.T) *lobbytest.Harness {
	return lobbytest.New(t, lobbytest.XIIIInfo, lobbytest.XIIIOptions())
}

// activeRoom registers and activates a launcher room, as the launcher and
// host login would.
func activeRoom(t *testing.T, h *lobbytest.Harness, owner, ip string, fields []gs.Value) *lobby.Room {
	t.Helper()
	var room *lobby.Room
	h.Locked(func() {
		var err error
		if room, err = h.Lobby.Register(owner, ip, fields); err != nil {
			t.Fatal(err)
		}
		h.Lobby.Activate(room.ID, room.Owner, room.PeerIP)
	})
	return room
}

func joinRequest(room *lobby.Room, product string) []gs.Value {
	return []gs.Value{gs.S("24"), gs.L(strs(room.IDString(), "", "0", "0", product)...)}
}

func ok38(subtype string, values ...gs.Value) []gs.Value { return lobby.Success(subtype, values...) }

func expectLobby(c *servicetest.Client, fields []gs.Value) { c.T.Helper(); c.Expect(0xd1, fields...) }

func parentRefresh(t *testing.T, codec lobby.Codec, children ...gs.Value) []gs.Value {
	parent, err := codec.ParentLobby(0)
	if err != nil {
		t.Fatal(err)
	}
	return []gs.Value{gs.S("53"), gs.L(gs.S("1"), gs.S("256"), gs.L(parent...), gs.L(children...))}
}

func roomClosed(room *lobby.Room) []gs.Value {
	return []gs.Value{gs.S("55"), gs.L(gs.S(room.IDString()))}
}

func expectRegistered(c *servicetest.Client, id string) {
	c.T.Helper()
	c.Expect(0x26, gs.B([]byte{0xd5}), gs.L(strs(servicetest.WaitHost, strconv.Itoa(servicetest.WaitPort), id, "")...))
}

func TestLaunchersSharingIPRegisterRoomsForTheirOwnVerifiedAccounts(t *testing.T) {
	h := newXIII(t)
	for i, name := range []string{"alpha", "beta"} {
		h.CreateAccount(name, name+"-fixture")
		c := h.Launcher(hostIP, strings.ToUpper(name), name+"-fixture")
		c.Expect(0x26, gs.B([]byte{0x66}), gs.L(gs.S("")))
		c.Send(0xd5, lobbytest.XIIIRegistration("Same room name", "info", hostIP)...)
		expectRegistered(c, strconv.Itoa(1000+i))
		c.Close()
	}
	h.Locked(func() {
		for i, name := range []string{"alpha", "beta"} {
			if !h.Handoffs.Valid(hostIP, name) {
				t.Fatalf("no pending handoff for %s", name)
			}
			room := h.Lobby.Activate(1000+i, name, hostIP)
			if room == nil || room.Owner != name || room.Name != "Same room name" {
				t.Fatalf("room %d: %+v", 1000+i, room)
			}
		}
	})
}

func TestLauncherDoesNotBorrowAnotherActiveAccountsIdentity(t *testing.T) {
	h := newXIII(t)
	h.CreateAccount("alpha", "alpha-fixture")
	h.CreateAccount("beta", "beta-fixture")
	h.Grant(hostIP, "alpha")
	c := h.Launcher(hostIP, "beta", "wrong-fixture")
	// Queued behind the rejected login; never read.
	_ = c.TrySend(0xd5, lobbytest.XIIIRegistration("Same room name", "info", hostIP)...)
	if _, replies := c.ReceiveAll(); len(replies) != 0 {
		t.Fatalf("replies: %v", replies)
	}
	h.Locked(func() {
		if h.Handoffs.Valid(hostIP, "beta") {
			t.Fatal("handoff granted to beta")
		}
		for _, name := range []string{"alpha", "beta"} {
			if h.Lobby.Activate(1000, name, hostIP) != nil {
				t.Fatalf("room registered for %s", name)
			}
		}
	})
}

func TestLauncherRequiresSignInAndTheLauncherPort(t *testing.T) {
	h := newXIII(t)
	anonymous := h.Connect(hostIP, servicetest.LauncherPort)
	anonymous.Send(0xd5, lobbytest.XIIIRegistration("Example", "info", hostIP)...)
	anonymous.ExpectClosed()
	h.CreateAccount("host", "fixture-password")
	launcher := h.Launcher(hostIP, "host", "fixture-password")
	launcher.Expect(0x26, gs.B([]byte{0x66}), gs.L(gs.S("")))
	launcher.Send(0xd9, gs.S("1"), gs.S(""))
	launcher.Expect(0x26, gs.B([]byte{0xd9}), gs.L(gs.L(strs("1", "1", "XIII", "0", "8")...)))
	// A rejected registration closes the launcher connection.
	malformed := lobbytest.XIIIRegistration("Example", "info", hostIP)
	malformed[2].Items[7] = gs.S("not binary")
	launcher.Send(0xd5, malformed...)
	launcher.ExpectClosed()
	// The router port is not a launcher.
	wait := h.PlainLobbyLogin(hostIP, "host")
	wait.Send(0xd9, gs.S("1"), gs.S(""))
	wait.ExpectClosed()
}

func TestLauncherRetryReturnsExistingPendingRoomID(t *testing.T) {
	h := newXIII(t)
	h.CreateAccount("host", "fixture-password")
	for range 2 {
		c := h.Launcher(hostIP, "host", "fixture-password")
		c.Expect(0x26, gs.B([]byte{0x66}), gs.L(gs.S("")))
		c.Send(0xd5, lobbytest.XIIIRegistration("Same room name", "info", hostIP)...)
		expectRegistered(c, "1000")
		c.Close()
	}
	h.Locked(func() {
		room := h.Lobby.Activate(1000, "host", hostIP)
		if room == nil {
			t.Fatal("room not registered")
		}
		// The handoff lasts exactly as long as the pending room.
		if !h.Handoffs.Valid(room.PeerIP, room.Owner) {
			t.Fatal("no handoff")
		}
		h.Clock.Advance(room.PendingUntil.Sub(h.Clock.Now()))
		if h.Handoffs.Valid(room.PeerIP, room.Owner) {
			t.Fatal("handoff outlived the pending room")
		}
	})
}

func TestOwnerRoomDisconnectClearsRegistrationAndNotifiesGuestWithoutLogout(t *testing.T) {
	h := newXIII(t)
	host := &lobbytest.HostChannel{}
	h.Lobby.AttachHostChannel(host)
	var removed []*lobby.Room
	h.Locked(func() {
		service.Subscribe(h.RT, lobby.RoomRemoved, func(room *lobby.Room) { removed = append(removed, room) })
	})
	room := activeRoom(t, h, "host", hostIP, lobbytest.XIIIRegistration("Example", "info", hostIP))

	guest := h.PlainLobbyLogin(guestIP, "guest")
	guest.Send(0xd1, joinRequest(room, xiiiProduct)...)
	expectLobby(guest, ok38("24", gs.L(gs.S(room.IDString()))))
	guest.Receive() // room record (53)

	owner := h.PlainLobbyLogin(hostIP, "host")
	owner.Send(0xd1, joinRequest(room, xiiiProduct)...)
	expectLobby(owner, ok38("24", gs.L(gs.S(room.IDString()))))
	owner.Receive()
	owner.Send(0xd1, op("42", gs.B(nil))...)
	expectLobby(owner, ok38("42"))
	owner.Receive() // GAME_STARTED (56)
	owner.Close()

	h.Locked(func() {
		if h.Lobby.ActiveRoom(room.ID) != nil {
			t.Fatal("room survived its owner's connection")
		}
		if len(removed) != 1 || removed[0] != room {
			t.Fatalf("removed %v", removed)
		}
	})
	if calls := host.Calls(); len(calls) != 0 {
		t.Fatalf("host channel calls for the owner: %+v", calls)
	}
	expectLobby(guest, roomClosed(room))
	guest.Send(0xd1, op("9", gs.S("1"))...)
	expectLobby(guest, parentRefresh(t, h.Lobby.Codec()))
	guest.Close()
}

func TestOwnerLeavingGroupRemovesRoomButKeepsBrowserConnection(t *testing.T) {
	h := newXIII(t)
	room := activeRoom(t, h, "host", hostIP, lobbytest.XIIIRegistration("Example", "info", hostIP))
	owner := h.PlainLobbyLogin(hostIP, "host")
	owner.Send(0xd1, joinRequest(room, xiiiProduct)...)
	expectLobby(owner, ok38("24", gs.L(gs.S(room.IDString()))))
	owner.Receive()
	owner.Send(0xd1, op("8", gs.S("0"))...)
	expectLobby(owner, ok38("8", gs.L(gs.S("0"))))
	owner.Send(0xd1, op("9", gs.S("1"))...)
	expectLobby(owner, parentRefresh(t, h.Lobby.Codec()))
	owner.Close()
	h.Locked(func() {
		if children, _ := h.Lobby.Children(""); len(children) != 0 {
			t.Fatalf("children %v", children)
		}
	})
}

func TestOwnerDiscoveryConnectionCloseDoesNotRemoveHostedRoom(t *testing.T) {
	h := newXIII(t)
	room := activeRoom(t, h, "host", hostIP, lobbytest.XIIIRegistration("Example", "info", hostIP))
	owner := h.PlainLobbyLogin(hostIP, "host")
	owner.Send(0xd1, op("9", gs.S("1"))...)
	owner.Receive()
	owner.Close()
	h.Locked(func() {
		if h.Lobby.ActiveRoom(room.ID) != room {
			t.Fatal("discovery connection removed the hosted room")
		}
	})
}

func TestHostRoomRemovalNotifiesGuestAndPreservesLobbySession(t *testing.T) {
	h := newXIII(t)
	room := activeRoom(t, h, "host", hostIP, lobbytest.XIIIRegistration("Example", "info", hostIP))
	guest := h.PlainLobbyLogin(guestIP, "guest")
	guest.Send(0xd1, joinRequest(room, xiiiProduct)...)
	expectLobby(guest, ok38("24", gs.L(gs.S(room.IDString()))))
	guest.Receive()
	guest.Send(0xd1, op("42", lobbytest.LE32(64508))...)
	expectLobby(guest, ok38("42"))
	guest.Receive() // GAME_STARTED
	h.Locked(func() { h.Lobby.Remove(room.ID, room.Owner, room.PeerIP) })
	// The same connection can refresh after its room disappears.
	expectLobby(guest, roomClosed(room))
	guest.Send(0xd1, op("8", gs.S("0"))...)
	expectLobby(guest, ok38("8", gs.L(gs.S("0"))))
	guest.Send(0xd1, op("8", gs.S(room.IDString()))...)
	expectLobby(guest, ok38("8", gs.L(gs.S(room.IDString()))))
	guest.Send(0xd1, op("9", gs.S("1"))...)
	expectLobby(guest, parentRefresh(t, h.Lobby.Codec()))
	guest.Close()
	h.Locked(func() {
		if len(room.Members) != 0 {
			t.Fatalf("members %v", room.Members)
		}
	})
}

// failingHost fails the test when the lobby notifies a host channel.
type failingHost struct{ t *testing.T }

func (f failingHost) MemberInfo(*lobby.Room, string, string, []byte, bool) (bool, error) {
	f.t.Error("host must not open a peer to itself")
	return false, nil
}

func (f failingHost) MemberLeft(*lobby.Room, string) { f.t.Error("unexpected host notification") }

func TestHostSelfJoinAcceptsEmptyPlayerInfoUntilOwnerConnectionCloses(t *testing.T) {
	h := newXIII(t)
	h.Lobby.AttachHostChannel(failingHost{t})
	room := activeRoom(t, h, "host", hostIP, lobbytest.XIIIRegistration("Example", "info", hostIP))
	owner := h.PlainLobbyLogin(hostIP, "host")
	owner.Send(0xd1, joinRequest(room, xiiiProduct)...)
	expectLobby(owner, ok38("24", gs.L(gs.S(room.IDString()))))
	owner.Receive()
	owner.Send(0xd1, op("42", gs.B(nil))...)
	expectLobby(owner, ok38("42"))
	started, err := h.Lobby.Codec().GameStartedFields(room)
	if err != nil {
		t.Fatal(err)
	}
	expectLobby(owner, started)
	owner.Send(0xd1, op("46", gs.S(room.IDString()))...)
	expectLobby(owner, ok38("46", gs.L(gs.S(room.IDString()), gs.B(nil))))
	owner.Close()
	h.Locked(func() {
		if h.Lobby.ActiveRoom(room.ID) != nil {
			t.Fatal("room survived its owner's connection")
		}
	})
}

func TestLauncherDisconnectDoesNotDiscardPendingHostRoom(t *testing.T) {
	h := newXIII(t)
	h.CreateAccount("host", "fixture-password")
	c := h.Launcher(hostIP, "host", "fixture-password")
	c.Expect(0x26, gs.B([]byte{0x66}), gs.L(gs.S("")))
	c.Send(0xd5, lobbytest.XIIIRegistration("Example", "info", hostIP)...)
	expectRegistered(c, "1000")
	c.Close()
	h.Locked(func() {
		if !h.Handoffs.Valid(hostIP, "host") {
			t.Fatal("no pending host handoff")
		}
		if h.Lobby.Activate(1000, "host", hostIP) == nil {
			t.Fatal("pending room discarded")
		}
	})
}

func TestParentPlayerDataRequiresCurrentParentMembershipAndValidRecord(t *testing.T) {
	record := make([]byte, 28)
	for _, scenario := range []string{"anonymous", "lobby-only", "left-parent", "wrong-size"} {
		t.Run(scenario, func(t *testing.T) {
			h := lobbytest.New(t, lobbytest.DiscoveryInfo, lobbytest.DiscoveryOptions())
			var c *servicetest.Client
			var replies [][]gs.Value
			if scenario == "anonymous" {
				c = h.Connect(guestIP, servicetest.WaitPort)
			} else {
				c = h.PlainLobbyLogin(guestIP, "guest")
			}
			if scenario == "left-parent" || scenario == "wrong-size" {
				c.Send(0xd1, op("23", strs("1", "", "256")...)...)
				for range 2 { // 38 23, then the parent record (53)
					_, fields := c.Receive()
					replies = append(replies, fields)
				}
			}
			if scenario == "left-parent" {
				c.Send(0xd1, op("42", gs.B(record))...)
				_, fields := c.Receive()
				replies = append(replies, fields)
				c.Send(0xd1, op("8", gs.S("1"))...)
				_, fields = c.Receive()
				replies = append(replies, fields)
			}
			if scenario == "wrong-size" {
				c.Send(0xd1, op("42", gs.B(make([]byte, 29)))...)
			} else {
				c.Send(0xd1, op("42", gs.B(record))...)
			}
			_, rest := c.ReceiveAll()
			replies = append(replies, rest...)
			count := 0
			for _, r := range replies {
				if gs.EqualValues(r, ok38("42")) {
					count++
				}
			}
			if want := map[bool]int{true: 1, false: 0}[scenario == "left-parent"]; count != want {
				t.Fatalf("%d parent data completions, want %d: %v", count, want, replies)
			}
			if scenario == "left-parent" && !gs.EqualValues(replies[len(replies)-1], ok38("8", gs.L(gs.S("1")))) {
				t.Fatalf("last reply %s", servicetest.Show(replies[len(replies)-1]))
			}
		})
	}
}

func TestDiscoveryTitleRefusesRoomOperations(t *testing.T) {
	h := lobbytest.New(t, lobbytest.DiscoveryInfo, lobbytest.DiscoveryOptions())
	c := h.PlainLobbyLogin(guestIP, "guest")
	c.Send(0xd1, op("24", strs("1000", "", "0", "0", "DISCOVERY")...)...)
	c.ExpectClosed()
	// A host login ([user, room]) needs room support too.
	h.Grant(hostIP, "host")
	host := h.Connect(hostIP, servicetest.WaitPort)
	host.Send(0xd2, gs.S("host"), gs.S("1000"))
	host.ExpectClosed()
}

func TestLobbyLoginRedeemsOnlyThisAddressesHandoffOnce(t *testing.T) {
	h := newXIII(t)
	h.Grant(hostIP, "Host")
	other := h.Connect(guestIP, servicetest.WaitPort)
	other.Send(0xd2, strs("host", "1", "", "", "")...)
	other.ExpectClosed()
	c := h.Connect(hostIP, servicetest.WaitPort)
	c.Send(0xd2, strs("HOST", "1", "", "", "")...)
	c.Expect(0x26, gs.S("210"), gs.L(gs.S("1")))
	again := h.Connect(hostIP, servicetest.WaitPort)
	again.Send(0xd2, strs("host", "1", "", "", "")...)
	again.ExpectClosed()
	// Lobby requests need the sign-in.
	anonymous := h.Connect(hostIP, servicetest.WaitPort)
	anonymous.Send(0xd1, op("9", gs.S("1"))...)
	anonymous.ExpectClosed()
}

func TestLobbyAddressRequestGrantsTheLobbyServerHandoff(t *testing.T) {
	h := newXIII(t)
	wait := h.PlainLobbyLogin(guestIP, "Guest")
	wait.Send(0xd1, op("3", gs.S("1"))...)
	expectLobby(wait, ok38("3", gs.L(strs("1", servicetest.WaitHost, strconv.Itoa(servicetest.WaitPort))...)))
	lob := h.Connect(guestIP, servicetest.WaitPort)
	lob.Send(0xd2, strs("guest", "1", "", "", "")...)
	lob.Expect(0x26, gs.S("210"), gs.L(gs.S("1")))
}

func TestHostLoginActivatesItsRegisteredRoomOnly(t *testing.T) {
	h := newXIII(t)
	var room *lobby.Room
	h.Locked(func() {
		var err error
		room, err = h.Lobby.Register("host", hostIP, lobbytest.XIIIRegistration("Example", "info", hostIP))
		if err != nil {
			t.Fatal(err)
		}
	})
	h.Grant(hostIP, "other")
	other := h.Connect(hostIP, servicetest.WaitPort)
	other.Send(0xd2, gs.S("other"), gs.S(room.IDString()))
	other.ExpectClosed()
	host := h.LobbyLogin(hostIP, "host", gs.S(room.IDString()))
	h.Locked(func() {
		if h.Lobby.ActiveRoom(room.ID) != room || len(room.HostConnections) != 1 {
			t.Fatal("host login did not activate and bind the room")
		}
	})
	host.Close()
	h.Locked(func() {
		if h.Lobby.ActiveRoom(room.ID) != nil {
			t.Fatal("room survived its host connection")
		}
	})
}

func TestGuestRefreshSeesActiveRoomFromAnotherIP(t *testing.T) {
	h := newXIII(t)
	room := activeRoom(t, h, "host", hostIP, lobbytest.XIIIRegistration("Example", "description:7777", hostIP))
	guest := h.PlainLobbyLogin(guestIP, "guest")
	guest.Send(0xd1, op("9", gs.S("1"))...)
	header, fields := guest.Receive()
	if header.MessageType != 0xd1 || !fields[0].Is("53") {
		t.Fatalf("got 0x%02x %s", header.MessageType, servicetest.Show(fields))
	}
	child := fields[1].Items[3].Items[0].Items
	if flags, _ := strconv.Atoi(child[5].Text); !child[2].Is(room.IDString()) || flags != 0x2018 || !child[18].Is(hostIP) {
		t.Fatalf("child %s", servicetest.Show(child))
	}
	guest.Close()
}

func TestGuestJoinAndLeaveUseRegisteredRoom(t *testing.T) {
	h := newXIII(t)
	host := &lobbytest.HostChannel{}
	h.Lobby.AttachHostChannel(host)
	room := activeRoom(t, h, "host", hostIP, lobbytest.XIIIRegistration("Example", "description:7777", hostIP))
	guest := h.PlainLobbyLogin(guestIP, "guest")
	h.Locked(func() { room.AdditionalInfo = []byte("host=0") })
	id := room.IDString()
	guest.Send(0xd1, op("46", gs.S(id))...)
	expectLobby(guest, ok38("46", gs.L(gs.S(id), gs.B([]byte("host=0")))))
	guest.Send(0xd1, joinRequest(room, xiiiProduct)...)
	expectLobby(guest, ok38("24", gs.L(gs.S(id))))
	header, record := guest.Receive()
	if header.MessageType != 0xd1 || !record[0].Is("53") || !texts(record[1].Items[:2], id, "64") ||
		!record[1].Items[2].Items[13].Is("2") {
		t.Fatalf("room record %s", servicetest.Show(record))
	}
	playerInfo := lobbytest.LE32(64510)
	updatedInfo := lobbytest.LE32(64511)
	guest.Send(0xd1, op("42", playerInfo)...)
	expectLobby(guest, ok38("42"))
	expectLobby(guest, []gs.Value{gs.S("56"), gs.L(gs.S(id), gs.B(nil), gs.S("7777"), gs.S(hostIP), gs.S(hostIP))})
	guest.Send(0xd1, op("42", updatedInfo)...)
	expectLobby(guest, ok38("42"))
	guest.Send(0xd1, op("8", gs.S(id))...)
	expectLobby(guest, ok38("8", gs.L(gs.S(id))))
	guest.Close()
	h.Locked(func() {
		if len(room.Members) != 0 || len(room.MemberInfo) != 0 {
			t.Fatalf("members %v, info %v", room.Members, room.MemberInfo)
		}
	})
	// The guest's player data reaches only the owning room's host channel:
	// new, then updated, then the departure.
	calls := host.Calls()
	want := []lobbytest.HostCall{
		{Room: room, Username: "guest", IP: guestIP, Info: playerInfo.Bytes, IsNew: true},
		{Room: room, Username: "guest", IP: guestIP, Info: updatedInfo.Bytes},
		{Left: true, Room: room, Username: "guest"},
	}
	if len(calls) != len(want) {
		t.Fatalf("calls %+v", calls)
	}
	for i := range want {
		got := calls[i]
		if got.Left != want[i].Left || got.Room != want[i].Room || got.Username != want[i].Username || got.IP != want[i].IP ||
			string(got.Info) != string(want[i].Info) || got.IsNew != want[i].IsNew {
			t.Fatalf("call %d: %+v, want %+v", i, got, want[i])
		}
	}
}

func TestFullRoomClosesJoinWithoutLeavingTheCurrentRoom(t *testing.T) {
	h := newXIII(t)
	first := activeRoom(t, h, "host", hostIP, lobbytest.XIIIRegistration("First", "info", hostIP))
	full := activeRoom(t, h, "other", "192.0.2.9", lobbytest.XIIIRegistration("Full", "info", "192.0.2.9"))
	h.Locked(func() { full.MaxPlayers = "1" })
	guest := h.PlainLobbyLogin(guestIP, "guest")
	guest.Send(0xd1, joinRequest(first, xiiiProduct)...)
	expectLobby(guest, ok38("24", gs.L(gs.S(first.IDString()))))
	guest.Receive()
	guest.Send(0xd1, joinRequest(full, xiiiProduct)...)
	guest.ExpectClosed()
	h.Locked(func() {
		// The close hook then dropped the guest from its room.
		if len(first.Members) != 0 || len(full.Members) != 0 {
			t.Fatalf("members %v %v", first.Members, full.Members)
		}
	})
}

// From internal/lobby/xiii_test.go.
func TestHostedRoomJoinAndRemoval(t *testing.T) {
	h := newXIII(t)
	h.CreateAccount("host", "fixture-password")
	launcher := h.Launcher("192.0.2.2", "host", "fixture-password")
	launcher.Expect(0x26, gs.B([]byte{0x66}), gs.L(gs.S("")))
	launcher.Send(0xd5, registration2("192.0.2.2")...)
	launcher.Expect(0x26, gs.B([]byte{0xd5}), gs.L(strs(servicetest.WaitHost, "30000", "1000", "")...))
	// A retry keeps the pending room ID.
	launcher.Send(0xd5, registration2("192.0.2.2")...)
	launcher.Expect(0x26, gs.B([]byte{0xd5}), gs.L(strs(servicetest.WaitHost, "30000", "1000", "")...))

	// The launcher's handoff admits the host's lobby login for its room.
	host := h.Connect("192.0.2.2", servicetest.WaitPort)
	host.Send(0xd2, gs.S("host"), gs.S("1000"))
	host.Expect(0x26, gs.S("210"), gs.L(gs.S("1000")))
	guest := h.LobbyLogin("192.0.2.3", "guest", strs("1", "", "", "")...)
	guest.Send(0xd1, gs.S("9"), gs.L(gs.S("1")))
	h2, fields := guest.Receive()
	if h2.MessageType != 0xd1 || len(fields) != 2 || len(fields[1].Items[3].Items) != 1 {
		t.Fatalf("refresh %s", servicetest.Show(fields))
	}
	guest.Send(0xd1, gs.S("24"), gs.L(strs("1000", "", "0", "0", "XIIIPS2US")...))
	guest.Expect(0xd1, gs.S("38"), gs.L(gs.S("24"), gs.L(gs.S("1000"))))
	guest.Receive() // room record (53)
	guest.Send(0xd1, gs.S("42"), gs.L(gs.B([]byte{0xfc, 0xfb, 0, 0})))
	guest.Expect(0xd1, gs.S("38"), gs.L(gs.S("42")))
	guest.Expect(0xd1, gs.S("56"), gs.L(gs.S("1000"), gs.B(nil), gs.S("7777"), gs.S("192.0.2.2"), gs.S("192.0.2.2")))

	// The owner's connection closing removes the room and tells the guest,
	// whose sign-in survives.
	host.Close()
	guest.Expect(0xd1, gs.S("55"), gs.L(gs.S("1000")))
	guest.Send(0xd1, gs.S("8"), gs.L(gs.S("1000")))
	guest.Expect(0xd1, gs.S("38"), gs.L(gs.S("8"), gs.L(gs.S("1000"))))
	guest.Send(0xd1, gs.S("9"), gs.L(gs.S("1")))
	parent, _ := h.Lobby.Codec().ParentLobby(0)
	guest.Expect(0xd1, gs.S("53"), gs.L(gs.S("1"), gs.S("256"), gs.L(parent...), gs.L()))
	h.Locked(func() {
		if h.Lobby.ActiveRoom(1000) != nil {
			t.Fatal("room survived its owner")
		}
	})
	guest.ExpectSilence(50 * time.Millisecond)
}

func registration2(ip string) []gs.Value { return lobbytest.XIIIRegistration("Example", "info", ip) }
