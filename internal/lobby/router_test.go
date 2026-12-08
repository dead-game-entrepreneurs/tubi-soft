package lobby_test

// Ports of tests/test_router_handoffs.py. The Python tests drove
// router.handle with key=None and skipped the key exchange where only plain
// (0xd2/0xd1) messages are sent; these do the same. Where Python patched the
// crypto, these perform a real handshake.

import (
	"encoding/binary"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/gr2"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/xiii"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/lobby/lobbytest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/rooms"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/srp"
)

const (
	hostIP  = "192.0.2.2"
	guestIP = "192.0.2.3"
)

var hostPeer = netip.MustParseAddrPort("192.0.2.2:1024")

func xiiiRegistration(name, info, ip string) []gs.Value {
	return []gs.Value{gs.S("12"), gs.S("1"), gs.L(
		gs.S("launcher"), gs.S("1"), gs.S(name), gs.S("XIIIPS2US"), gs.S("6"), gs.S("16"), gs.S("0"),
		gs.B([]byte(info)), gs.B([]byte{0}), gs.S(""), gs.S("1.0"), gs.S("XIIIPS21.0"), gs.S("8208"),
		gs.S(ip), gs.S("7777"), gs.B(nil))}
}

func newXIII(t *testing.T, configure func(*lobby.Config)) *lobbytest.Harness {
	return lobbytest.New(t, xiii.New(xiii.Info), nil, configure)
}

// activeRoom registers and activates a launcher room, as the launcher and
// host UDP login would.
func activeRoom(t *testing.T, h *lobbytest.Harness, owner, ip string, fields []gs.Value) *game.Room {
	t.Helper()
	var room *game.Room
	h.Locked(func(st *rooms.State) {
		var err error
		if room, err = st.Registry.Register(owner, ip, fields, h.Profile); err != nil {
			t.Fatal(err)
		}
		st.Registry.Activate(room.ID, room.Owner, room.PeerIP, room.Product)
	})
	return room
}

func joinRequest(room *game.Room, product string) []gs.Value {
	return []gs.Value{gs.S("24"), gs.L(game.Strs(room.IDString(), "", "0", "0", product)...)}
}

func lobbyOp(subtype string, values ...gs.Value) []gs.Value {
	return []gs.Value{gs.S(subtype), gs.L(values...)}
}

func ok38(subtype string, values ...gs.Value) []gs.Value {
	return []gs.Value{gs.S("38"), gs.L(append([]gs.Value{gs.S(subtype)}, values...)...)}
}

func expectLobby(c *lobbytest.Client, fields []gs.Value) { c.T.Helper(); c.Expect(0xd1, fields...) }

func parentRefresh(t *testing.T, profile game.Profile, children ...gs.Value) []gs.Value {
	parent, err := profile.ParentLobby(0)
	if err != nil {
		t.Fatal(err)
	}
	return []gs.Value{gs.S("53"), gs.L(gs.S("1"), gs.S("256"), gs.L(parent...), gs.L(children...))}
}

func roomClosed(room *game.Room) []gs.Value {
	return []gs.Value{gs.S("55"), gs.L(gs.S(room.IDString()))}
}

func launcherSession(h *lobbytest.Harness, username, password string) *lobbytest.Client {
	c := h.Connect(hostIP, lobbytest.LauncherPort)
	c.Handshake()
	c.SendEncrypted(0x66, game.Strs(username, password, "1.0")...)
	return c
}

func expectRegistered(c *lobbytest.Client, id string) {
	c.T.Helper()
	c.Expect(0x26, gs.B([]byte{0xd5}), gs.L(game.Strs(lobbytest.WaitHost, strconv.Itoa(lobbytest.WaitPort), id, "")...))
}

func TestLaunchersSharingIPRegisterRoomsForTheirOwnVerifiedAccounts(t *testing.T) {
	h := newXIII(t, nil)
	h.Locked(func(st *rooms.State) {
		for _, name := range []string{"alpha", "beta", "old-session"} {
			st.Authenticated[rooms.Key{IP: hostIP, User: name}] = h.Clock().Now().Add(time.Minute)
		}
	})
	for i, name := range []string{"alpha", "beta"} {
		h.CreateAccount(name, name+"-fixture")
		c := launcherSession(h, strings.ToUpper(name), name+"-fixture")
		c.Expect(0x26, gs.B([]byte{0x66}), gs.L(gs.S("")))
		c.Send(0xd5, xiiiRegistration("Same room name", "info", hostIP)...)
		expectRegistered(c, strconv.Itoa(1000+i))
		c.Close()
	}
	h.Locked(func(st *rooms.State) {
		for i, name := range []string{"alpha", "beta"} {
			if _, ok := st.Pending[rooms.Key{IP: hostIP, User: name}]; !ok {
				t.Fatalf("no pending handoff for %s", name)
			}
			room := st.Registry.Activate(1000+i, name, hostIP, xiii.Info.Product)
			if room == nil || room.Owner != name || room.Name != "Same room name" {
				t.Fatalf("room %d: %+v", 1000+i, room)
			}
		}
	})
}

func TestLauncherDoesNotBorrowAnotherActiveAccountsIdentity(t *testing.T) {
	h := newXIII(t, nil)
	h.Locked(func(st *rooms.State) {
		st.Authenticated[rooms.Key{IP: hostIP, User: "alpha"}] = h.Clock().Now().Add(time.Minute)
	})
	h.CreateAccount("alpha", "alpha-fixture")
	h.CreateAccount("beta", "beta-fixture")
	c := launcherSession(h, "beta", "wrong-fixture")
	// Queued behind the rejected login; never read.
	_ = c.TrySend(0xd5, xiiiRegistration("Same room name", "info", hostIP)...)
	if _, replies := c.ReceiveAll(); len(replies) != 0 {
		t.Fatalf("replies after the key exchange: %v", replies)
	}
	h.Locked(func(st *rooms.State) {
		if len(st.Pending) != 0 {
			t.Fatalf("pending %v", st.Pending)
		}
		for _, name := range []string{"alpha", "beta"} {
			if st.Registry.Activate(1000, name, hostIP, xiii.Info.Product) != nil {
				t.Fatalf("room registered for %s", name)
			}
		}
	})
}

func TestLauncherRetryReturnsExistingPendingRoomID(t *testing.T) {
	h := newXIII(t, nil)
	h.CreateAccount("host", "fixture-password")
	for range 2 {
		c := launcherSession(h, "host", "fixture-password")
		c.Expect(0x26, gs.B([]byte{0x66}), gs.L(gs.S("")))
		c.Send(0xd5, xiiiRegistration("Same room name", "info", hostIP)...)
		expectRegistered(c, "1000")
		c.Close()
	}
	h.Locked(func(st *rooms.State) {
		room := st.Registry.Activate(1000, "host", hostIP, xiii.Info.Product)
		if room == nil {
			t.Fatal("room not registered")
		}
		if got := st.Pending[rooms.Key{IP: room.PeerIP, User: room.Owner}]; !got.Equal(room.PendingUntil) {
			t.Fatalf("pending %v, room %v", got, room.PendingUntil)
		}
	})
}

func TestOwnerRoomDisconnectClearsUDPRegistrationAndNotifiesGuestWithoutLogout(t *testing.T) {
	var probe *lobbytest.HostProbe
	h := newXIII(t, func(cfg *lobby.Config) { probe = lobbytest.AttachProbe(t, cfg) })
	room := activeRoom(t, h, "host", hostIP, xiiiRegistration("Example", "info", hostIP))
	probe.AddHostSession(hostPeer, 0x1234, 0, 1, room)

	guest := h.PlainLobbyLogin(guestIP, "guest")
	guest.Send(0xd1, joinRequest(room, xiii.Info.Product)...)
	expectLobby(guest, ok38("24", gs.L(gs.S(room.IDString()))))
	guest.Receive() // room record (53)

	host := h.PlainLobbyLogin(hostIP, "host")
	host.Send(0xd1, joinRequest(room, xiii.Info.Product)...)
	expectLobby(host, ok38("24", gs.L(gs.S(room.IDString()))))
	host.Receive()
	host.Send(0xd1, lobbyOp("42", gs.B(nil))...)
	expectLobby(host, ok38("42"))
	host.Receive() // GAME_STARTED (56)
	host.Close()

	h.Locked(func(st *rooms.State) {
		if st.Registry.ActiveRoom(room.ID, "") != nil {
			t.Fatal("room survived its owner's connection")
		}
	})
	if probe.HasSession(hostPeer) {
		t.Fatal("UDP host session survived the room")
	}
	expectLobby(guest, roomClosed(room))
	guest.Send(0xd1, lobbyOp("9", gs.S("1"))...)
	expectLobby(guest, parentRefresh(t, h.Profile))
	guest.Close()
}

func TestOwnerLeavingGroupRemovesRoomButKeepsBrowserConnection(t *testing.T) {
	h := newXIII(t, nil)
	room := activeRoom(t, h, "host", hostIP, xiiiRegistration("Example", "info", hostIP))
	host := h.PlainLobbyLogin(hostIP, "host")
	host.Send(0xd1, joinRequest(room, xiii.Info.Product)...)
	expectLobby(host, ok38("24", gs.L(gs.S(room.IDString()))))
	host.Receive()
	host.Send(0xd1, lobbyOp("8", gs.S("0"))...)
	expectLobby(host, ok38("8", gs.L(gs.S("0"))))
	host.Send(0xd1, lobbyOp("9", gs.S("1"))...)
	expectLobby(host, parentRefresh(t, h.Profile))
	host.Close()
	h.Locked(func(st *rooms.State) {
		if children, _ := st.Registry.Children(xiii.Info.Product, ""); len(children) != 0 {
			t.Fatalf("children %v", children)
		}
	})
}

func TestOwnerDiscoveryConnectionCloseDoesNotRemoveHostedRoom(t *testing.T) {
	h := newXIII(t, nil)
	room := activeRoom(t, h, "host", hostIP, xiiiRegistration("Example", "info", hostIP))
	host := h.PlainLobbyLogin(hostIP, "host")
	host.Send(0xd1, lobbyOp("9", gs.S("1"))...)
	host.Receive()
	host.Close()
	h.Locked(func(st *rooms.State) {
		if st.Registry.ActiveRoom(room.ID, "") != room {
			t.Fatal("discovery connection removed the hosted room")
		}
	})
}

func TestHostRoomRemovalNotifiesGuestAndPreservesAuthenticatedLobby(t *testing.T) {
	h := newXIII(t, nil)
	room := activeRoom(t, h, "host", hostIP, xiiiRegistration("Example", "info", hostIP))
	key := rooms.Key{IP: guestIP, User: "guest"}
	h.Locked(func(st *rooms.State) { st.Authenticated[key] = h.Clock().Now().Add(time.Minute) })
	guest := h.PlainLobbyLogin(guestIP, "guest")
	guest.Send(0xd1, joinRequest(room, xiii.Info.Product)...)
	expectLobby(guest, ok38("24", gs.L(gs.S(room.IDString()))))
	guest.Receive()
	guest.Send(0xd1, lobbyOp("42", gs.B(binary.LittleEndian.AppendUint32(nil, 64508)))...)
	expectLobby(guest, ok38("42"))
	guest.Receive() // GAME_STARTED
	h.Locked(func(st *rooms.State) { st.Registry.Remove(room.ID, room.Owner, room.PeerIP) })
	// The same connection can refresh after its room disappears.
	expectLobby(guest, roomClosed(room))
	guest.Send(0xd1, lobbyOp("8", gs.S("0"))...)
	expectLobby(guest, ok38("8", gs.L(gs.S("0"))))
	guest.Send(0xd1, lobbyOp("8", gs.S(room.IDString()))...)
	expectLobby(guest, ok38("8", gs.L(gs.S(room.IDString()))))
	guest.Send(0xd1, lobbyOp("9", gs.S("1"))...)
	expectLobby(guest, parentRefresh(t, h.Profile))
	guest.Close()
	h.Locked(func(st *rooms.State) {
		if !st.Authenticated[key].After(h.Clock().Now()) {
			t.Fatal("room removal ended the sign-in")
		}
		if len(room.Members) != 0 {
			t.Fatalf("members %v", room.Members)
		}
	})
}

// failingProbe fails the test when the router opens a host-channel peer.
type failingProbe struct{ t *testing.T }

func (p failingProbe) MemberInfo(*game.Room, string, string, []byte, bool) (bool, error) {
	p.t.Error("host must not open a peer to itself")
	return false, nil
}

func (p failingProbe) NotifyHost(*game.Room, [][]gs.Value) bool {
	p.t.Error("unexpected host notification")
	return false
}

func TestHostSelfJoinAcceptsEmptyPlayerInfoUntilOwnerConnectionCloses(t *testing.T) {
	h := newXIII(t, func(cfg *lobby.Config) { cfg.Probe = failingProbe{t} })
	room := activeRoom(t, h, "host", hostIP, xiiiRegistration("Example", "info", hostIP))
	host := h.PlainLobbyLogin(hostIP, "host")
	host.Send(0xd1, joinRequest(room, xiii.Info.Product)...)
	expectLobby(host, ok38("24", gs.L(gs.S(room.IDString()))))
	host.Receive()
	host.Send(0xd1, lobbyOp("42", gs.B(nil))...)
	expectLobby(host, ok38("42"))
	started, err := room.Profile.GameStartedFields(room)
	if err != nil {
		t.Fatal(err)
	}
	expectLobby(host, started)
	host.Send(0xd1, lobbyOp("46", gs.S(room.IDString()))...)
	expectLobby(host, ok38("46", gs.L(gs.S(room.IDString()), gs.B(nil))))
	host.Close()
	h.Locked(func(st *rooms.State) {
		if st.Registry.ActiveRoom(room.ID, "") != nil {
			t.Fatal("room survived its owner's connection")
		}
	})
}

func TestLauncherDisconnectDoesNotDiscardPendingHostRoom(t *testing.T) {
	h := newXIII(t, nil)
	h.CreateAccount("host", "fixture-password")
	h.Locked(func(st *rooms.State) {
		st.Authenticated[rooms.Key{IP: hostIP, User: "host"}] = h.Clock().Now().Add(time.Minute)
	})
	c := launcherSession(h, "host", "fixture-password")
	c.Expect(0x26, gs.B([]byte{0x66}), gs.L(gs.S("")))
	c.Send(0xd5, xiiiRegistration("Example", "info", hostIP)...)
	expectRegistered(c, "1000")
	c.Close()
	h.Locked(func(st *rooms.State) {
		if _, ok := st.Pending[rooms.Key{IP: hostIP, User: "host"}]; !ok {
			t.Fatal("no pending host handoff")
		}
		if st.Registry.Activate(1000, "host", hostIP, xiii.Info.Product) == nil {
			t.Fatal("pending room discarded")
		}
	})
}

func TestFriendLoginKeepsWaitConnectionUsable(t *testing.T) {
	h := newXIII(t, nil)
	guest := h.PlainLobbyLogin(guestIP, "guest")
	guest.Send(0x4e, gs.B([]byte("1234")), gs.B([]byte("5678")))
	guest.Expect(0x26, gs.B([]byte{0x4e}))
	guest.SendEmpty(0x5c)
	guest.SendEmpty(0x3a)
	heartbeat := guest.Expect(0x3a)
	if want := (gs.Header{Size: gs.HeaderSize, Priority: 1, MessageType: 0x3a, Sender: 2, Receiver: 1}); heartbeat != want {
		t.Fatalf("heartbeat %+v", heartbeat)
	}
	h.Locked(func(st *rooms.State) {
		if _, ok := st.Authenticated[rooms.Key{IP: guestIP, User: "guest"}]; !ok {
			t.Fatal("heartbeat did not refresh the sign-in")
		}
	})
	guest.Close()
}

func TestIgnoreListRequiresActiveFriendsLoginAndAnEmptyRequest(t *testing.T) {
	for scenario, want := range map[string]int{"anonymous": 0, "wait-only": 1, "disconnected": 2, "nonempty": 2} {
		t.Run(scenario, func(t *testing.T) {
			h := newXIII(t, nil)
			var c *lobbytest.Client
			var replies [][]gs.Value
			if scenario == "anonymous" {
				c = h.Connect(guestIP, lobbytest.WaitPort)
			} else {
				c = h.PlainLobbyLogin(guestIP, "guest")
				replies = append(replies, nil)
			}
			if scenario == "disconnected" || scenario == "nonempty" {
				c.Send(0x4e, gs.B(make([]byte, 4)), gs.B(make([]byte, 4)))
				_, fields := c.Receive()
				replies = append(replies, fields)
			}
			if scenario == "disconnected" {
				c.SendEmpty(0x5c)
			}
			if scenario == "nonempty" {
				c.Send(0x54, gs.S("unexpected"))
			} else {
				c.SendEmpty(0x54)
			}
			_, rest := c.ReceiveAll()
			replies = append(replies, rest...)
			for _, r := range replies {
				if gs.EqualValues(r, []gs.Value{gs.B([]byte{0x54})}) {
					t.Fatal("ignore list answered")
				}
			}
			if len(replies) != want {
				t.Fatalf("%d replies, want %d", len(replies), want)
			}
		})
	}
}

func TestLoginNoticesRequireAuthenticationAndASupportedTitleAndLanguage(t *testing.T) {
	for _, tc := range []struct {
		profile       game.Profile
		authenticated bool
		language      string
	}{
		{gr2.New(gr2.Info), false, "en"},
		{xiii.New(xiii.Info), true, "en"},
		{gr2.New(gr2.Info), true, "unexpected"},
	} {
		t.Run(tc.profile.Info().Slug+"/"+tc.language, func(t *testing.T) {
			h := lobbytest.New(t, tc.profile, nil, nil)
			var c *lobbytest.Client
			if tc.authenticated {
				c = h.PlainLobbyLogin(guestIP, "guest")
			} else {
				c = h.Connect(guestIP, lobbytest.WaitPort)
			}
			c.Send(0xde, gs.S(tc.language))
			if _, replies := c.ReceiveAll(); len(replies) != 0 {
				t.Fatalf("replies %v", replies)
			}
		})
	}
}

func TestParentPlayerDataRequiresCurrentParentMembershipAndValidRecord(t *testing.T) {
	record := make([]byte, 28)
	for _, scenario := range []string{"anonymous", "lobby-only", "left-parent", "wrong-size"} {
		t.Run(scenario, func(t *testing.T) {
			h := lobbytest.New(t, gr2.New(gr2.Info), nil, nil)
			var c *lobbytest.Client
			var replies [][]gs.Value
			if scenario == "anonymous" {
				c = h.Connect(guestIP, lobbytest.WaitPort)
			} else {
				c = h.PlainLobbyLogin(guestIP, "guest")
			}
			if scenario == "left-parent" || scenario == "wrong-size" {
				c.Send(0xd1, lobbyOp("23", game.Strs("1", "", "256")...)...)
				for range 2 { // 38 23, then the parent record (53)
					_, fields := c.Receive()
					replies = append(replies, fields)
				}
			}
			if scenario == "left-parent" {
				c.Send(0xd1, lobbyOp("42", gs.B(record))...)
				_, fields := c.Receive()
				replies = append(replies, fields)
				c.Send(0xd1, lobbyOp("8", gs.S("1"))...)
				_, fields = c.Receive()
				replies = append(replies, fields)
			}
			if scenario == "wrong-size" {
				c.Send(0xd1, lobbyOp("42", gs.B(make([]byte, 29)))...)
			} else {
				c.Send(0xd1, lobbyOp("42", gs.B(record))...)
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
				t.Fatalf("last reply %s", lobbytest.Show(replies[len(replies)-1]))
			}
		})
	}
}

func TestHeartbeatsReturnOnEachAuthenticatedModuleConnection(t *testing.T) {
	// The wait and room connections have independent receive deadlines.
	// Answering only one must not stand in for answering the other.
	for _, module := range []int{1, 2} {
		t.Run(strconv.Itoa(module), func(t *testing.T) {
			h := newXIII(t, nil)
			c := h.PlainLobbyLogin(guestIP, "guest")
			c.Sender, c.Receiver = 4, module
			for range 8 {
				c.SendEmpty(0x3a)
			}
			want := gs.Header{Size: gs.HeaderSize, Priority: 1, MessageType: 0x3a, Sender: module, Receiver: 4}
			for range 8 {
				if got, fields := c.Receive(); got != want || fields != nil {
					t.Fatalf("got %+v %v, want %+v", got, fields, want)
				}
			}
			c.Close()
		})
	}
}

func TestUnauthenticatedHeartbeatCannotCreateASession(t *testing.T) {
	h := newXIII(t, nil)
	c := h.Connect(guestIP, lobbytest.WaitPort)
	c.Sender, c.Receiver = 4, 1
	c.SendEmpty(0x3a)
	if _, replies := c.ReceiveAll(); len(replies) != 0 {
		t.Fatalf("replies %v", replies)
	}
	h.Locked(func(st *rooms.State) {
		if len(st.Authenticated) != 0 {
			t.Fatalf("authenticated %v", st.Authenticated)
		}
	})
}

func TestGuestRefreshSeesActiveRoomFromAnotherIP(t *testing.T) {
	h := newXIII(t, nil)
	room := activeRoom(t, h, "host", hostIP, xiiiRegistration("Example", "description:7777", hostIP))
	guest := h.PlainLobbyLogin(guestIP, "guest")
	guest.Send(0xd1, lobbyOp("9", gs.S("1"))...)
	header, fields := guest.Receive()
	if header.MessageType != 0xd1 || !fields[0].Is("53") {
		t.Fatalf("got 0x%02x %s", header.MessageType, lobbytest.Show(fields))
	}
	child := fields[1].Items[3].Items[0].Items
	if flags, _ := strconv.Atoi(child[5].Text); !child[2].Is(room.IDString()) || flags != 0x2018 || !child[18].Is(hostIP) {
		t.Fatalf("child %s", lobbytest.Show(child))
	}
	guest.Close()
}

func TestGuestJoinAndLeaveUseRegisteredRoom(t *testing.T) {
	var probe *lobbytest.HostProbe
	h := newXIII(t, func(cfg *lobby.Config) { probe = lobbytest.AttachProbe(t, cfg) })
	room := activeRoom(t, h, "host", hostIP, xiiiRegistration("Example", "description:7777", hostIP))
	probe.AddHostSession(hostPeer, 0x1234, 0, 19, room)
	guest := h.PlainLobbyLogin(guestIP, "guest")
	h.Locked(func(*rooms.State) { room.AdditionalInfo = []byte("host=0") })
	id := room.IDString()
	guest.Send(0xd1, lobbyOp("46", gs.S(id))...)
	expectLobby(guest, ok38("46", gs.L(gs.S(id), gs.B([]byte("host=0")))))
	guest.Send(0xd1, joinRequest(room, xiii.Info.Product)...)
	expectLobby(guest, ok38("24", gs.L(gs.S(id))))
	header, record := guest.Receive()
	if header.MessageType != 0xd1 || !record[0].Is("53") || !game.StringsEqual(record[1].Items[:2], id, "64") ||
		!record[1].Items[2].Items[13].Is("2") {
		t.Fatalf("room record %s", lobbytest.Show(record))
	}
	playerInfo := binary.LittleEndian.AppendUint32(nil, 64510)
	updatedInfo := binary.LittleEndian.AppendUint32(nil, 64511)
	guest.Send(0xd1, lobbyOp("42", gs.B(playerInfo))...)
	expectLobby(guest, ok38("42"))
	expectLobby(guest, []gs.Value{gs.S("56"), gs.L(gs.S(id), gs.B(nil), gs.S("7777"), gs.S(hostIP), gs.S(hostIP))})
	guest.Send(0xd1, lobbyOp("42", gs.B(updatedInfo))...)
	expectLobby(guest, ok38("42"))
	guest.Send(0xd1, lobbyOp("8", gs.S(id))...)
	expectLobby(guest, ok38("8", gs.L(gs.S(id))))
	guest.Close()
	h.Locked(func(*rooms.State) {
		if len(room.Members) != 0 || len(room.MemberInfo) != 0 {
			t.Fatalf("members %v, info %v", room.Members, room.MemberInfo)
		}
	})

	// The guest TCP update reaches only the owning host's UDP channel.
	sent := probe.Sent()
	var segments []uint16
	var events [][]gs.Value
	for _, d := range sent {
		if d.Peer != hostPeer || len(d.Packet)%2 != 0 {
			t.Fatalf("datagram to %v, %d bytes", d.Peer, len(d.Packet))
		}
		udp, err := srp.ParseHeader(d.Packet)
		if err != nil {
			t.Fatal(err)
		}
		segments = append(segments, udp.Segment)
		frames := d.Packet[srp.HeaderSize : srp.HeaderSize+int(udp.Size)]
		for len(frames) > 0 {
			gh, err := gs.DecodeHeader(frames[:gs.HeaderSize])
			if err != nil {
				t.Fatal(err)
			}
			if gh.MessageType != 0xd1 || gh.Sender != 2 || gh.Receiver != 4 {
				t.Fatalf("event header %+v", gh)
			}
			plain, err := gs.XORDecrypt(frames[gs.HeaderSize:gh.Size])
			if err != nil {
				t.Fatal(err)
			}
			fields, err := gs.Decode(plain)
			if err != nil {
				t.Fatal(err)
			}
			events = append(events, fields)
			frames = frames[gh.Size:]
		}
	}
	if len(segments) != 3 || segments[0] != 19 || segments[1] != 0 || segments[2] != 1 {
		t.Fatalf("segments %v", segments)
	}
	want := [][]gs.Value{
		{gs.S("50"), gs.L(gs.S("guest"), gs.S("0"), gs.S(id), gs.S(guestIP), gs.S(""), gs.B(nil), gs.S("0"))},
		{gs.S("66"), gs.L(gs.S("guest"), gs.B(playerInfo))},
		{gs.S("66"), gs.L(gs.S("guest"), gs.B(updatedInfo))},
		{gs.S("51"), gs.L(gs.S("guest"))},
	}
	if len(events) != len(want) {
		t.Fatalf("events %v", events)
	}
	for i := range want {
		if !gs.EqualValues(events[i], want[i]) {
			t.Fatalf("event %d: %s, want %s", i, lobbytest.Show(events[i]), lobbytest.Show(want[i]))
		}
	}
}

// From tests/test_service.py: the router rejects an oversized frame from its
// header, before waiting for the body.
func TestRouterFrameLimitRejectsLengthBeforeReadingBody(t *testing.T) {
	raw, err := gs.Header{Size: 70000, Priority: 1, MessageType: 0xdb, Sender: 8, Receiver: 2}.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := gs.ReadFrame(strings.NewReader(string(raw)), lobby.MaxFrame); err == nil ||
		!strings.Contains(err.Error(), "limit") {
		t.Fatalf("ReadFrame: %v", err)
	}
	h := newXIII(t, nil)
	c := h.Connect(guestIP, lobbytest.WaitPort)
	c.SendRaw(raw)
	c.ExpectClosed()
}
