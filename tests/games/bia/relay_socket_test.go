package bia_test

// End-to-end relay tests: the real NAT discovery service and relay over
// loopback UDP with the assembled title (tests/support/biatest), mirroring
// tests/games/rod/relay_socket_test.go.

import (
	"fmt"
	"log/slog"
	"net/netip"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/bia"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/relay"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/biatest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/servicetest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/titletest"
)

// guestSteps records the lobby's room signals for the adaptive policy.
type guestSteps struct{ joined, connected, left []lobby.RoomGuest }

func recordSteps(r *biatest.Harness) *guestSteps {
	steps := &guestSteps{}
	r.H.Locked(func() {
		stops := []func(){
			service.Subscribe(r.H.RT, lobby.GuestJoined, func(g lobby.RoomGuest) { steps.joined = append(steps.joined, g) }),
			service.Subscribe(r.H.RT, lobby.GameConnected, func(g lobby.RoomGuest) { steps.connected = append(steps.connected, g) }),
			service.Subscribe(r.H.RT, lobby.GuestLeft, func(g lobby.RoomGuest) { steps.left = append(steps.left, g) }),
		}
		r.T.Cleanup(func() {
			r.H.Locked(func() {
				for _, stop := range stops {
					stop()
				}
			})
		})
	})
	return steps
}

// guestNames lists the guests of one signal, read under the runtime lock.
func guestNames(r *biatest.Harness, steps *[]lobby.RoomGuest) []string {
	var out []string
	r.H.Locked(func() {
		for _, g := range *steps {
			out = append(out, g.Name)
		}
	})
	return out
}

func heartbeat(t *testing.T, c *servicetest.Client) {
	t.Helper()
	c.SendEmpty(0x3a)
	c.Expect(0x3a)
}

// requireRelayView checks a member event as another player sees a relayed
// member: the relay address in both address fields and the member's
// canonical relay record.
func requireRelayView(t *testing.T, e []gs.Value, p *biatest.Player, group string) {
	t.Helper()
	require.True(t, e[0].Is("50"), "member event %s", servicetest.Show(e))
	titletest.RequireValues(t, []gs.Value{gs.S(p.Name), gs.S("0"), gs.S(group), gs.S(biatest.RelayAddress),
		gs.S(biatest.RelayAddress), gs.B(biatest.PlayerInfo(p.RelayEndpoint())), gs.S("0")}, e[1].Items, "member event")
}

// requireRelayedRoom checks a room record advertising the host's relay
// endpoint in its addresses and session info bytes 4-11.
func requireRelayedRoom(t *testing.T, record []gs.Value, host *biatest.Player) {
	t.Helper()
	require.Len(t, record, 20, "room record %s", servicetest.Show(record))
	titletest.RequireValues(t, game.Strs(biatest.RelayAddress, biatest.RelayAddress), record[18:20], "room addresses")
	require.Equal(t, host.RelayEndpoint(), biatest.Endpoint(record[10].Bytes, 4), "session endpoint")
}

// expectForwarded sends packet from one player's game socket to the other's
// relay port and expects it from the sender's relay port.
func expectForwarded(t *testing.T, from, to *biatest.Player, packet []byte) {
	t.Helper()
	biatest.SendUDP(t, from.Game, packet, biatest.Loopback(to.RelayPort()))
	delivered, source := biatest.RecvUDP(t, to.Game)
	require.Equal(t, packet, delivered, "delivered")
	require.Equal(t, biatest.Loopback(from.RelayPort()), source, "delivered source")
}

func TestForcedRelayCarriesAProtectedTwoPlayerMatch(t *testing.T) {
	// The operator's forced relay (TUBISOFT_BIA_RELAY_MODE=relay).
	r := biatest.New(t, bia.Definition(), "relay", 2)
	require.Equal(t, relay.ModeRelay, r.Mode)
	steps := recordSteps(r)
	host := r.Relayed("RelayHost", "1")
	guest := r.SignIn("RelayGuest")
	// The joiner gets the host's event at once, at the relay.
	others := r.EnterLobby(guest, "1")
	require.Len(t, others, 1)
	requireRelayView(t, others[0], host, "1")
	_, ok := r.NATLookup(guest)
	require.True(t, ok, "guest NAT reply")
	r.Publish(guest)
	requireRelayView(t, biatest.Event(t, host.Lobby), guest, "1")

	// CreateRoom fills session info bytes 4-11 from the NAT service.
	host.Lobby.Send(0xd1, biatest.Create(bia.Info, "1", "pw-fixture", "2", biatest.SessionInfo(host.NATEndpoint))...)
	reply := biatest.Event(t, host.Lobby)
	require.True(t, reply[0].Is("38") && reply[1].Items[0].Is("12"), "create reply %s", servicetest.Show(reply))
	rid := reply[1].Items[1].Items[0].Text
	for _, p := range []*biatest.Player{guest, host} {
		listing := biatest.Event(t, p.Lobby)
		require.True(t, listing[0].Is("53"), "listing %s", servicetest.Show(listing))
		requireRelayedRoom(t, listing[1].Items[3].Items[0].Items, host)
	}
	requireRelayView(t, biatest.Event(t, guest.Lobby), host, rid)
	// CreateRoomReply joins at once with the password.
	host.Lobby.Send(0xd1, biatest.Join(bia.Info, rid, "pw-fixture")...)
	host.Lobby.Expect(0xd1, biatest.OK("24", gs.L(game.Strs(rid, "")...))...)
	requireRelayedRoom(t, biatest.Event(t, host.Lobby)[1].Items[2].Items, host)
	// Operation 33 (port 0 in run 6, or a LAN address) leaves the relay
	// advertisement in place.
	host.Lobby.Send(0xd1, gs.S("33"), gs.L(gs.S(rid), gs.B(nil), gs.S("7777"), gs.S("198.51.100.7")))
	host.Lobby.Expect(0xd1, biatest.OK("33", gs.L(gs.S(rid)))...)
	var room lobby.Room
	r.H.Locked(func() { room = *r.H.Title.Lobby.ActiveRoom(roomID(t, rid)) })
	require.Equal(t, fmt.Sprint(host.RelayPort()), room.GamePort)
	require.Equal(t, biatest.RelayAddress, room.LocalIP)
	require.Equal(t, biatest.RelayAddress, room.PublicAddress)
	require.Equal(t, biatest.ClientIP, room.PeerIP, "ownership stays real")

	// Knowing the advertisement grants no relay access before the join.
	biatest.SendUDP(t, guest.Game, []byte("before join"), biatest.Loopback(host.RelayPort()))
	biatest.ExpectNoUDP(t, host.Game)
	guest.Lobby.Send(0xd1, biatest.Join(bia.Info, rid, "wrong")...)
	guest.Lobby.Expect(0xd1, gs.S("39"), gs.L(gs.S("24"), gs.L(game.Strs("11", rid, "")...)))
	guest.Lobby.Send(0xd1, biatest.Join(bia.Info, rid, "pw-fixture")...)
	guest.Lobby.Expect(0xd1, biatest.OK("24", gs.L(game.Strs(rid, "")...))...)
	requireRelayedRoom(t, biatest.Event(t, guest.Lobby)[1].Items[2].Items, host)
	requireRelayView(t, biatest.Event(t, guest.Lobby), host, rid)
	requireRelayView(t, biatest.Event(t, host.Lobby), guest, rid)

	// The guest dials the session endpoint at once (run 6's connecting
	// screen); the relay holds it until the host's PERMIT PING for the
	// guest's event opens the reverse path.
	biatest.SendUDP(t, guest.Game, []byte("connect"), biatest.Loopback(host.RelayPort()))
	biatest.ExpectNoUDP(t, host.Game)
	permit := []byte("PERMIT PING\x00\x00")
	biatest.SendUDP(t, host.Game, permit, biatest.Loopback(guest.RelayPort()))
	packet, from := biatest.RecvUDP(t, guest.Game)
	require.Equal(t, permit, packet)
	require.Equal(t, biatest.Loopback(host.RelayPort()), from, "permit source")
	packet, from = biatest.RecvUDP(t, host.Game)
	require.Equal(t, "connect", string(packet))
	require.Equal(t, biatest.Loopback(guest.RelayPort()), from, "held packet source")
	fixture := make([]byte, 1200)
	for i := range fixture {
		fixture[i] = byte(i)
	}
	for _, packet := range [][]byte{fixture, {}} {
		expectForwarded(t, guest, host, packet)
		expectForwarded(t, host, guest, packet)
	}

	// The guest reports the game connection (operation 34, no reply): the
	// adaptive policy's success signal.
	guest.Lobby.Send(0xd1, gs.S("34"), gs.L(gs.S(rid)))
	heartbeat(t, guest.Lobby)
	require.Equal(t, []string{"RelayGuest"}, guestNames(r, &steps.joined))
	require.Equal(t, []string{"RelayGuest"}, guestNames(r, &steps.connected))

	// Play Next Game (operation 31) replaces the session info; the host's
	// relay endpoint is written back before the record goes out.
	next := biatest.SessionInfo(netip.MustParseAddrPort("198.51.100.7:7777"))
	host.Lobby.Send(0xd1, gs.S("31"), gs.L(gs.S(rid), gs.S("64"), gs.B(next)))
	host.Lobby.Expect(0xd1, biatest.OK("31", gs.L(gs.S(rid)))...)
	for _, p := range []*biatest.Player{guest, host} {
		e := biatest.Event(t, p.Lobby)
		require.True(t, e[0].Is("53") && e[1].Items[1].Is("64"), "room info %s", servicetest.Show(e))
		record := e[1].Items[2].Items
		requireRelayedRoom(t, record, host)
		require.Equal(t, next[12:], record[10].Bytes[12:], "session settings")
	}

	// A republished record (in the room) is checked again and announced in
	// its canonical form.
	guest.Lobby.Send(0xd1, gs.S("42"), gs.L(gs.B(guest.Info)))
	guest.Lobby.Expect(0xd1, biatest.OK("42")...)
	guest.Lobby.Send(0xd1, gs.S("42"), gs.L(gs.B(biatest.PlayerInfo(netip.MustParseAddrPort("198.51.100.7:7777")))))
	guest.Lobby.ExpectClosed()
	titletest.RequireValues(t, []gs.Value{gs.S("51"), gs.L(game.Strs("RelayGuest", rid)...)}, biatest.Event(t, host.Lobby),
		"guest disconnected")
	require.Eventually(t, func() bool { return len(guestNames(r, &steps.left)) == 1 }, 2*time.Second, 5*time.Millisecond)
	biatest.SendUDP(t, guest.Game, []byte("after leave"), biatest.Loopback(host.RelayPort()))
	biatest.ExpectNoUDP(t, host.Game)
}

func roomID(t *testing.T, rid string) int {
	t.Helper()
	id, ok := lobby.RoomNumber(gs.S(rid))
	require.True(t, ok, "room ID %q", rid)
	return id
}

// Every player shares one public address here, as behind CGNAT. Each holds
// its own lease; every pair in the room forwards both ways.
// TestLobbyMembersPingThroughTheRelay: LobbyRcv_MemberJoined sends PERMIT PING to each member's
// endpoint while both are in the parent lobby; the relay forwards it (retail: it was dropped and
// the lobby waited for the ping to time out).
func TestLobbyMembersPingThroughTheRelay(t *testing.T) {
	r := biatest.New(t, bia.Definition(), "relay", 2)
	first := r.Relayed("LobbyFirst", "1")
	second := r.SignIn("LobbySecond")
	r.EnterLobby(second, "1")
	_, ok := r.NATLookup(second)
	require.True(t, ok, "second NAT reply")
	r.Publish(second)
	biatest.Event(t, first.Lobby) // second's member event
	biatest.SendUDP(t, second.Game, []byte("PERMIT PING"), biatest.Loopback(first.RelayPort()))
	biatest.ExpectNoUDP(t, first.Game) // held until the first answers
	biatest.SendUDP(t, first.Game, []byte("PERMIT PING"), biatest.Loopback(second.RelayPort()))
	for _, p := range []*biatest.Player{second, first} {
		packet, _ := biatest.RecvUDP(t, p.Game)
		require.Equal(t, "PERMIT PING", string(packet), p.Name)
	}
}

// TestLobbyPingBeforePublishingIsHeldUntilConfirmed: a joining member pings the members it was
// given before its own operation 42 confirms its lease (retail: dropped as unknown-source, and the
// lobby waited ~30 s); the relay holds it and forwards it once the lease is confirmed.
func TestLobbyPingBeforePublishingIsHeldUntilConfirmed(t *testing.T) {
	r := biatest.New(t, bia.Definition(), "relay", 2)
	first := r.Relayed("EarlyFirst", "1")
	second := r.SignIn("EarlySecond")
	r.EnterLobby(second, "1")
	_, ok := r.NATLookup(second)
	require.True(t, ok, "second NAT reply")
	biatest.SendUDP(t, second.Game, []byte("PERMIT PING"), biatest.Loopback(first.RelayPort()))
	biatest.ExpectNoUDP(t, first.Game)
	r.Publish(second)
	biatest.Event(t, first.Lobby) // second's member event
	biatest.SendUDP(t, first.Game, []byte("PERMIT PING"), biatest.Loopback(second.RelayPort()))
	for _, p := range []*biatest.Player{second, first} {
		packet, _ := biatest.RecvUDP(t, p.Game)
		require.Equal(t, "PERMIT PING", string(packet), p.Name)
	}
}

func TestForcedRelayCarriesAFourPlayerRoomFromOneAddress(t *testing.T) {
	r := biatest.New(t, bia.Definition(), "relay", 4)
	host := r.Relayed("RelayHost", "1")
	players := []*biatest.Player{host}
	for _, name := range []string{"RelayGuestA", "RelayGuestB", "RelayGuestC"} {
		p := r.Relayed(name, "1")
		for _, earlier := range players {
			requireRelayView(t, biatest.Event(t, earlier.Lobby), p, "1")
		}
		players = append(players, p)
	}
	ports := map[int]bool{}
	for _, p := range players {
		ports[p.RelayPort()] = true
	}
	require.Len(t, ports, 4, "distinct leases")

	host.Lobby.Send(0xd1, biatest.Create(bia.Info, "1", "", "4", biatest.SessionInfo(host.NATEndpoint))...)
	rid := biatest.Event(t, host.Lobby)[1].Items[1].Items[0].Text
	for _, p := range players[1:] {
		requireRelayedRoom(t, biatest.Event(t, p.Lobby)[1].Items[3].Items[0].Items, host)
	}
	requireRelayedRoom(t, biatest.Event(t, host.Lobby)[1].Items[3].Items[0].Items, host)
	for _, p := range players[1:] {
		requireRelayView(t, biatest.Event(t, p.Lobby), host, rid)
	}
	host.Lobby.Send(0xd1, biatest.Join(bia.Info, rid, "")...)
	host.Lobby.Expect(0xd1, biatest.OK("24", gs.L(game.Strs(rid, "")...))...)
	biatest.Event(t, host.Lobby)
	for i, guest := range players[1:] {
		guest.Lobby.Send(0xd1, biatest.Join(bia.Info, rid, "")...)
		guest.Lobby.Expect(0xd1, biatest.OK("24", gs.L(game.Strs(rid, "")...))...)
		requireRelayedRoom(t, biatest.Event(t, guest.Lobby)[1].Items[2].Items, host)
		// Everyone else learns of the guest; the guest learns of the room's
		// earlier members, all at the relay.
		for _, other := range players {
			if other != guest {
				requireRelayView(t, biatest.Event(t, other.Lobby), guest, rid)
			}
		}
		for _, earlier := range players[:i+1] {
			requireRelayView(t, biatest.Event(t, guest.Lobby), earlier, rid)
		}
	}
	// Every member's record names the relay address; each client's own NAT
	// address is its real one, so 0x0052b2c0's own-address rule matches no
	// member (docs/games/bia/network.md#connectivity).
	for _, p := range players {
		require.Equal(t, biatest.ClientIP, p.NATEndpoint.Addr().String(), "%s own address", p.Name)
	}
	// Each direction is held until the other side has sent once.
	for _, guest := range players[1:] {
		biatest.SendUDP(t, host.Game, []byte("permit "+guest.Name), biatest.Loopback(guest.RelayPort()))
		biatest.ExpectNoUDP(t, guest.Game)
		expectForwarded(t, guest, host, []byte("to host from "+guest.Name))
		packet, _ := biatest.RecvUDP(t, guest.Game)
		require.Equal(t, "permit "+guest.Name, string(packet), "held permit")
	}
	a, b, c := players[1], players[2], players[3]
	for _, pair := range [][2]*biatest.Player{{a, b}, {b, c}, {c, a}} {
		biatest.SendUDP(t, pair[1].Game, []byte("open"), biatest.Loopback(pair[0].RelayPort()))
		expectForwarded(t, pair[0], pair[1], []byte("mesh"))
		packet, _ := biatest.RecvUDP(t, pair[0].Game)
		require.Equal(t, "open", string(packet), "held packet")
		expectForwarded(t, pair[1], pair[0], []byte("mesh back"))
	}
	// A fifth player cannot get a lease from the full pool.
	extra := r.SignIn("RelayExtra")
	r.EnterLobby(extra, "1")
	_, ok := r.NATLookup(extra)
	require.False(t, ok, "lease from a full pool")
}

// The default adaptive mode: NAT discovery runs once per sign-in, and its
// proof keeps a relay lease in reserve while NAT reports the observed
// endpoint. The first join is direct; the guest leaves without operation 34
// (retail run 6's give-up), which relays the open room at the host's lease at
// once; the next guest's join goes through the relay with no new NAT probe.
func TestAdaptiveRelaysTheHostAfterADirectFailure(t *testing.T) {
	logs := &logBuffer{}
	r := biatest.NewLogged(t, bia.Definition(), "adaptive", 3,
		slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	require.Equal(t, relay.ModeAdaptive, r.Mode, "adaptive mode")
	steps := recordSteps(r)
	host := r.Direct("DirectHost", "1")
	first := r.Direct("DirectGuest", "1")
	late := r.Direct("LateGuest", "1")
	titletest.RequireValues(t, []gs.Value{gs.S(biatest.ClientIP), gs.S(biatest.ClientIP), gs.B(first.Info)},
		biatest.Event(t, host.Lobby)[1].Items[3:6], "direct guest")
	biatest.Event(t, host.Lobby)  // LateGuest
	biatest.Event(t, first.Lobby) // LateGuest
	info := biatest.SessionInfo(host.NATEndpoint)
	host.Lobby.Send(0xd1, biatest.Create(bia.Info, "1", "", "2", info)...)
	rid := biatest.Event(t, host.Lobby)[1].Items[1].Items[0].Text
	for _, p := range []*biatest.Player{host, first, late} {
		listing := biatest.Event(t, p.Lobby)
		require.True(t, listing[0].Is("53"), "listing %s", servicetest.Show(listing))
		require.Equal(t, info, listing[1].Items[3].Items[0].Items[10].Bytes, "direct session info")
	}
	for _, p := range []*biatest.Player{first, late} {
		biatest.Event(t, p.Lobby) // the host in its room
	}
	host.Lobby.Send(0xd1, biatest.Join(bia.Info, rid, "")...)
	host.Lobby.Expect(0xd1, biatest.OK("24", gs.L(game.Strs(rid, "")...))...)
	biatest.Event(t, host.Lobby)

	// 1. The first guest joins direct and gives up without operation 34.
	first.Lobby.Send(0xd1, biatest.Join(bia.Info, rid, "")...)
	first.Lobby.Expect(0xd1, biatest.OK("24", gs.L(game.Strs(rid, "")...))...)
	require.Equal(t, info, biatest.Event(t, first.Lobby)[1].Items[2].Items[10].Bytes, "direct session info")
	titletest.RequireValues(t, []gs.Value{gs.S(biatest.ClientIP), gs.S(biatest.ClientIP), gs.B(host.Info)},
		biatest.Event(t, first.Lobby)[1].Items[3:6], "host in the room, direct")
	titletest.RequireValues(t, []gs.Value{gs.S(biatest.ClientIP), gs.S(biatest.ClientIP), gs.B(first.Info)},
		biatest.Event(t, host.Lobby)[1].Items[3:6], "guest in the room, direct")
	biatest.Event(t, late.Lobby) // the guest moved into the room
	first.Lobby.Send(0xd1, gs.S("8"), gs.L(gs.S(rid)))
	untilEvent(t, first.Lobby, "leave reply", func(e []gs.Value) bool { return e[0].Is("38") })
	require.Equal(t, "51", biatest.Event(t, host.Lobby)[0].Text, "guest left the room")
	require.Equal(t, "50", biatest.Event(t, host.Lobby)[0].Text, "guest back in the lobby")
	require.True(t, logs.has(map[string]string{"msg": "direct attempt failed", "reason": "left"}),
		"no recorded failure in\n%s", logs.String())
	require.True(t, logs.has(map[string]string{"msg": "room relayed", "reason": "direct-failure"}),
		"room not relayed in\n%s", logs.String())
	var room lobby.Room
	r.H.Locked(func() { room = *r.H.Title.Lobby.ActiveRoom(roomID(t, rid)) })
	require.True(t, room.Relayed(), "room relayed")
	hostRelay := netip.AddrPortFrom(netip.MustParseAddr(biatest.RelayAddress), uint16(atoi(t, room.GamePort)))
	require.Equal(t, hostRelay, biatest.Endpoint(room.Info, 4), "session endpoint")
	require.Contains(t, r.Ports, int(hostRelay.Port()), "host lease")

	// The lobby lists the relayed room again and re-announces its host.
	listing := biatest.Event(t, late.Lobby)
	require.True(t, listing[0].Is("53"), "relayed listing %s", servicetest.Show(listing))
	require.Equal(t, hostRelay, biatest.Endpoint(listing[1].Items[3].Items[0].Items[10].Bytes, 4), "listed session endpoint")
	announced := biatest.Event(t, late.Lobby)[1].Items
	titletest.RequireValues(t, game.Strs(biatest.RelayAddress, biatest.RelayAddress), announced[3:5], "host addresses")
	require.Equal(t, hostRelay, biatest.Endpoint(announced[5].Bytes, 0), "host record")
	for range 2 {
		biatest.Event(t, late.Lobby) // the first guest's moves
	}

	// 2. The next guest joins through the relay: its join reads the host's
	// relay endpoint, and each side sees the other at its lease.
	late.Lobby.Send(0xd1, biatest.Join(bia.Info, rid, "")...)
	late.Lobby.Expect(0xd1, biatest.OK("24", gs.L(game.Strs(rid, "")...))...)
	require.Equal(t, hostRelay, biatest.Endpoint(biatest.Event(t, late.Lobby)[1].Items[2].Items[10].Bytes, 4),
		"joined session endpoint")
	seenHost := biatest.Event(t, late.Lobby)[1].Items
	titletest.RequireValues(t, game.Strs(biatest.RelayAddress, biatest.RelayAddress), seenHost[3:5], "host addresses")
	require.Equal(t, hostRelay, biatest.Endpoint(seenHost[5].Bytes, 0), "host record")
	seenLate := biatest.Event(t, host.Lobby)[1].Items
	titletest.RequireValues(t, game.Strs(biatest.RelayAddress, biatest.RelayAddress), seenLate[3:5], "guest addresses")
	lateRelay := biatest.Endpoint(seenLate[5].Bytes, 0)
	require.Equal(t, biatest.RelayAddress, lateRelay.Addr().String(), "guest record")
	require.NotEqual(t, hostRelay.Port(), lateRelay.Port())

	// UDP both ways from the game sockets NAT observed at sign-in.
	biatest.SendUDP(t, late.Game, []byte("connect"), biatest.Loopback(int(hostRelay.Port())))
	biatest.ExpectNoUDP(t, host.Game)
	biatest.SendUDP(t, host.Game, []byte("PERMIT PING"), biatest.Loopback(int(lateRelay.Port())))
	packet, from := biatest.RecvUDP(t, late.Game)
	require.Equal(t, "PERMIT PING", string(packet))
	require.Equal(t, biatest.Loopback(int(hostRelay.Port())), from)
	packet, from = biatest.RecvUDP(t, host.Game)
	require.Equal(t, "connect", string(packet))
	require.Equal(t, biatest.Loopback(int(lateRelay.Port())), from)
	biatest.SendUDP(t, host.Game, []byte("state"), biatest.Loopback(int(lateRelay.Port())))
	packet, _ = biatest.RecvUDP(t, late.Game)
	require.Equal(t, "state", string(packet))

	late.Lobby.Send(0xd1, gs.S("34"), gs.L(gs.S(rid)))
	heartbeat(t, late.Lobby)
	require.Equal(t, []string{"DirectGuest", "LateGuest"}, guestNames(r, &steps.joined))
	require.Equal(t, []string{"LateGuest"}, guestNames(r, &steps.connected))
}

// untilEvent reads c's lobby events until one satisfies match.
func untilEvent(t *testing.T, c *servicetest.Client, what string, match func([]gs.Value) bool) []gs.Value {
	t.Helper()
	for range 20 {
		if e := biatest.Event(t, c); match(e) {
			return e
		}
	}
	require.FailNow(t, "no "+what)
	return nil
}

func atoi(t *testing.T, s string) int {
	t.Helper()
	n, err := strconv.Atoi(s)
	require.NoError(t, err, "number %q", s)
	return n
}

// Retail order: CNatService runs at sign-in (Tick 0x0051d510; retail runs
// 1-2, EiB run 2), before the lobby login and the parent join. The relay
// holds that proof for the signed-in account and address until operation 42.
func TestRelayAcceptsTheSignInNATProof(t *testing.T) {
	r := biatest.New(t, bia.Definition(), "relay", 2)
	p := r.SignIn("EarlyProof")
	endpoint, ok := r.NATLookup(p)
	require.True(t, ok, "sign-in NAT proof declined")
	require.Equal(t, biatest.ClientIP, endpoint.Addr().String(), "the client's own address")
	require.Contains(t, r.Ports, int(endpoint.Port()), "lease port")
	// The pending lease outlives the 30 s window of a proof made in the lobby.
	require.Less(t, relay.PendingDuration, relay.SignInDuration)
	r.EnterLobby(p, "1")
	r.Publish(p)
	watcher := r.Relayed("Watcher", "1")
	others := r.EnterLobby(r.SignIn("Late"), "1")
	require.Len(t, others, 2)
	requireRelayView(t, others[0], p, "1")
	requireRelayView(t, others[1], watcher, "1")
}

// 0x0052b2c0 replaces a member address equal to the player's own (+0x68c,
// the NAT result) with the member's LAN address on port 7777. Through the
// relay the NAT result is the player's real address with its lease port;
// members appear at the relay address.
func TestRelayedPlayersOwnAddressDiffersFromTheMembersItSees(t *testing.T) {
	r := biatest.New(t, bia.Definition(), "relay", 2)
	host := r.Relayed("OwnHost", "1")
	guest := r.Relayed("OwnGuest", "1")
	require.Equal(t, host.NATEndpoint, biatest.Endpoint(host.Info, 0), "the record publishes the NAT result")
	seen := biatest.Event(t, host.Lobby)
	requireRelayView(t, seen, guest, "1")
	require.NotEqual(t, host.NATEndpoint.Addr(), biatest.Endpoint(seen[1].Items[5].Bytes, 0).Addr(),
		"own address equals %s's", guest.Name)
	titletest.RequireValues(t, game.Strs(biatest.RelayAddress, biatest.RelayAddress), seen[1].Items[3:5],
		"member addresses")
}

// A player that signs out without ever publishing operation 42 releases the
// lease its sign-in proof was given.
func TestSignInLeaseIsReleasedWhenThePlayerSignsOut(t *testing.T) {
	logs := &logBuffer{}
	r := biatest.NewLogged(t, bia.Definition(), "relay", 2,
		slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	p := r.SignIn("Leaver")
	endpoint, ok := r.NATLookup(p)
	require.True(t, ok, "sign-in NAT proof declined")
	port := fmt.Sprint(endpoint.Port())
	require.True(t, logs.has(map[string]string{"msg": "relay lease opened", "user": "Leaver", "relay_port": port,
		"pending": "sign-in"}), "no pending lease in\n%s", logs.String())
	p.Wait.Close()
	require.Eventually(t, func() bool {
		var signed bool
		r.H.Locked(func() { signed = r.H.Title.Lobby.SignedIn(biatest.ClientIP, "Leaver") })
		return !signed
	}, 2*time.Second, 5*time.Millisecond, "the wait session did not close")
	// The next NAT proof sweeps the leases at once (the 5 s sweep would too).
	other := r.SignIn("Next")
	_, ok = r.NATLookup(other)
	require.True(t, ok, "second sign-in NAT proof declined")
	require.True(t, logs.has(map[string]string{"msg": "relay lease released", "user": "Leaver", "relay_port": port,
		"reason": "signed-out", "confirmed": "false"}), "lease not released in\n%s", logs.String())
}
