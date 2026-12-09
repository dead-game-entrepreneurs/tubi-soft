package eib_test

// The relay end to end for Earned in Blood, which reuses Road to Hill 30's
// relay codec (tests/games/bia/relay_socket_test.go has the full cases).

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/bia"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/eib"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/relay"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/biatest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/servicetest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/titletest"
)

func requireRelayView(t *testing.T, e []gs.Value, p *biatest.Player, group string) {
	t.Helper()
	require.True(t, e[0].Is("50"), "member event %s", servicetest.Show(e))
	titletest.RequireValues(t, []gs.Value{gs.S(p.Name), gs.S("0"), gs.S(group), gs.S(biatest.RelayAddress),
		gs.S(biatest.RelayAddress), gs.B(biatest.PlayerInfo(p.RelayEndpoint())), gs.S("0")}, e[1].Items, "member event")
}

func requireRelayedRoom(t *testing.T, record []gs.Value, host *biatest.Player) {
	t.Helper()
	titletest.RequireValues(t, game.Strs(biatest.RelayAddress, biatest.RelayAddress), record[18:20], "room addresses")
	require.Equal(t, host.RelayEndpoint(), biatest.Endpoint(record[10].Bytes, 4), "session endpoint")
}

func TestForcedRelayCarriesASkirmishRoom(t *testing.T) {
	conn := biaTitle(t).Title.Services.Connectivity
	h, _ := newTitle(t)
	require.Equal(t, conn, h.Title.Services.Connectivity, "Road to Hill 30's connectivity")
	require.IsType(t, bia.RelayCodec{}, conn.Relay)

	r := biatest.New(t, eib.Definition(), "relay", 2)
	require.Equal(t, relay.ModeRelay, r.Mode, "the operator's forced relay")
	var connected []string
	r.H.Locked(func() {
		stop := service.Subscribe(r.H.RT, lobby.GameConnected, func(g lobby.RoomGuest) { connected = append(connected, g.Name) })
		t.Cleanup(func() { r.H.Locked(stop) })
	})
	host := r.Relayed("SkirmishHost", "2")
	guest := r.Relayed("SkirmishGuest", "2")
	requireRelayView(t, biatest.Event(t, host.Lobby), guest, "2")

	host.Lobby.Send(0xd1, biatest.Create(eib.Info, "2", "", "2", biatest.SessionInfo(host.NATEndpoint))...)
	reply := biatest.Event(t, host.Lobby)
	rid := reply[1].Items[1].Items[0].Text
	titletest.RequireValues(t, biatest.OK("12", gs.L(game.Strs(rid, "", "1")...)), reply, "create reply")
	for _, p := range []*biatest.Player{guest, host} {
		requireRelayedRoom(t, biatest.Event(t, p.Lobby)[1].Items[3].Items[0].Items, host)
	}
	requireRelayView(t, biatest.Event(t, guest.Lobby), host, rid)
	host.Lobby.Send(0xd1, biatest.Join(eib.Info, rid, "")...)
	host.Lobby.Expect(0xd1, biatest.OK("24", gs.L(game.Strs(rid, "")...))...)
	biatest.Event(t, host.Lobby)
	guest.Lobby.Send(0xd1, biatest.Join(eib.Info, rid, "")...)
	guest.Lobby.Expect(0xd1, biatest.OK("24", gs.L(game.Strs(rid, "")...))...)
	requireRelayedRoom(t, biatest.Event(t, guest.Lobby)[1].Items[2].Items, host)
	requireRelayView(t, biatest.Event(t, guest.Lobby), host, rid)
	requireRelayView(t, biatest.Event(t, host.Lobby), guest, rid)

	// The guest's first packets wait for the host's PERMIT PING.
	biatest.SendUDP(t, guest.Game, []byte("connect"), biatest.Loopback(host.RelayPort()))
	biatest.ExpectNoUDP(t, host.Game)
	biatest.SendUDP(t, host.Game, []byte("PERMIT PING"), biatest.Loopback(guest.RelayPort()))
	packet, from := biatest.RecvUDP(t, guest.Game)
	require.Equal(t, "PERMIT PING", string(packet))
	require.Equal(t, biatest.Loopback(host.RelayPort()), from)
	packet, from = biatest.RecvUDP(t, host.Game)
	require.Equal(t, "connect", string(packet))
	require.Equal(t, biatest.Loopback(guest.RelayPort()), from)
	biatest.SendUDP(t, host.Game, []byte("state"), biatest.Loopback(guest.RelayPort()))
	packet, _ = biatest.RecvUDP(t, guest.Game)
	require.Equal(t, "state", string(packet))

	// Retail run 4: the guest's operation 34 reaches GameConnected.
	guest.Lobby.Send(0xd1, gs.S("34"), gs.L(gs.S(rid)))
	guest.Lobby.SendEmpty(0x3a)
	guest.Lobby.Expect(0x3a)
	var got []string
	r.H.Locked(func() { got = append(got, connected...) })
	require.Equal(t, []string{"SkirmishGuest"}, got)
}

// Moving to the other lobby type (operation 23 on the same connection)
// replaces the player's parent membership. NAT discovery ran only at
// sign-in, so the relay keeps that lease pending for the signed-in player
// and the republished record in the new lobby confirms it again.
func TestLeaseSurvivesALobbyTypeSwitch(t *testing.T) {
	r := biatest.New(t, eib.Definition(), "relay", 2)
	p := r.Relayed("Switcher", "1")
	p.Lobby.Send(0xd1, gs.S("23"), gs.L(game.Strs("2", "", "256")...))
	p.Lobby.Expect(0xd1, biatest.OK("23", gs.L(game.Strs("2", "")...))...)
	listing := biatest.Event(t, p.Lobby)
	require.True(t, listing[0].Is("53") && listing[1].Items[0].Is("2"), "parent listing %s", servicetest.Show(listing))
	own := biatest.Event(t, p.Lobby)
	require.True(t, own[0].Is("50") && own[1].Items[0].Is("Switcher"), "own event %s", servicetest.Show(own))
	r.Publish(p)
	watcher := r.Relayed("Watcher", "2")
	requireRelayView(t, biatest.Event(t, p.Lobby), watcher, "2")
	others := r.EnterLobby(r.SignIn("Late"), "2")
	require.Len(t, others, 2)
	requireRelayView(t, others[0], p, "2")
}
