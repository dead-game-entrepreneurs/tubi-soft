package lobby_test

import (
	"encoding/binary"
	"testing"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/xiii"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/lobby/lobbytest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/rooms"
)

func registration(ip string) []gs.Value {
	return []gs.Value{gs.S("12"), gs.S("1"), gs.L(
		gs.S("launcher"), gs.S("1"), gs.S("Example"), gs.S("XIIIPS2US"), gs.S("6"), gs.S("16"), gs.S("0"),
		gs.B([]byte("info")), gs.B([]byte{0}), gs.S(""), gs.S("1.0"), gs.S("XIIIPS21.0"), gs.S("8208"),
		gs.S(ip), gs.S("7777"), gs.B(nil))}
}

func TestAccountLoginAndWaitModuleHandoff(t *testing.T) {
	h := lobbytest.New(t, xiii.New(xiii.Info), nil, nil)
	c := h.Connect("192.0.2.2", lobbytest.WaitPort)
	c.Handshake()
	c.SendEncrypted(1, game.Strs("1.0", "Fixture", "fixture-only", "", "", "", "")...)
	c.Expect(0x26, gs.B([]byte{1}))
	c.ExpectClosed()

	c = h.Connect("192.0.2.2", lobbytest.WaitPort)
	c.Handshake()
	c.SendEncrypted(0x66, gs.S("FIXTURE"), gs.S("wrong"), gs.S("1.0"), gs.B([]byte{0}))
	c.ExpectClosed()

	c = h.Connect("192.0.2.2", lobbytest.WaitPort)
	c.Handshake()
	c.SendEncrypted(0x66, gs.S("FIXTURE"), gs.S("fixture-only"), gs.S("1.0"), gs.B([]byte{0}))
	c.Expect(0x26, gs.B([]byte{0x66}))
	c.SendEmpty(0x5d)
	port := make([]byte, 4)
	binary.LittleEndian.PutUint32(port, lobbytest.WaitPort)
	c.Expect(0x26, gs.B([]byte{0x5d}), gs.L(gs.S(lobbytest.WaitHost), gs.B(port)))

	// Another IP cannot redeem the handoff.
	other := h.Connect("192.0.2.9", lobbytest.WaitPort)
	other.Handshake()
	other.Send(0x4d, gs.S("fixture"))
	other.ExpectClosed()

	wait := h.Connect("192.0.2.2", lobbytest.WaitPort)
	wait.Handshake()
	wait.Send(0x4d, gs.S("fixture"))
	wait.Expect(0x26, gs.B([]byte{0x4d}))
	wait.SendEmpty(0x3a)
	hb := wait.Expect(0x3a)
	if hb.Sender != 2 || hb.Receiver != 1 {
		t.Fatalf("heartbeat route %+v", hb)
	}
}

func TestHostedRoomJoinAndRemoval(t *testing.T) {
	h := lobbytest.New(t, xiii.New(xiii.Info), nil, nil)
	h.CreateAccount("host", "fixture-password")
	launcher := h.Connect("192.0.2.2", lobbytest.LauncherPort)
	launcher.Handshake()
	launcher.SendEncrypted(0x66, game.Strs("host", "fixture-password", "1.0")...)
	launcher.Expect(0x26, gs.B([]byte{0x66}), gs.L(gs.S("")))
	launcher.Send(0xd5, registration("192.0.2.2")...)
	launcher.Expect(0x26, gs.B([]byte{0xd5}), gs.L(game.Strs(lobbytest.WaitHost, "30000", "1000", "")...))
	// A retry keeps the pending room ID.
	launcher.Send(0xd5, registration("192.0.2.2")...)
	launcher.Expect(0x26, gs.B([]byte{0xd5}), gs.L(game.Strs(lobbytest.WaitHost, "30000", "1000", "")...))

	host := h.LobbyLogin("192.0.2.2", "host", gs.S("1000"))
	guest := h.LobbyLogin("192.0.2.3", "guest", game.Strs("1", "", "", "")...)
	guest.Send(0xd1, gs.S("9"), gs.L(gs.S("1")))
	h2, fields := guest.Receive()
	if h2.MessageType != 0xd1 || len(fields) != 2 || len(fields[1].Items[3].Items) != 1 {
		t.Fatalf("refresh %s", lobbytest.Show(fields))
	}
	guest.Send(0xd1, gs.S("24"), gs.L(game.Strs("1000", "", "0", "0", "XIIIPS2US")...))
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
	parent, _ := xiii.New(xiii.Info).ParentLobby(0)
	guest.Expect(0xd1, gs.S("53"), gs.L(gs.S("1"), gs.S("256"), gs.L(parent...), gs.L()))
	h.Locked(func(st *rooms.State) {
		if st.Registry.ActiveRoom(1000, "") != nil {
			t.Fatal("room survived its owner")
		}
	})
	guest.ExpectSilence(50 * time.Millisecond)
}
