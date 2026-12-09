package relay_test

// The adaptive fallback end to end with the title-neutral textCodec
// (generic_test.go) over loopback UDP: every player's NAT proof reports its
// observed endpoint and keeps a lease in reserve; a host's first room is
// direct and a connected join keeps it so; a guest's join fails, and the
// open room is advertised at the host's reserved lease at once, without a
// new NAT probe; the next guest's datagrams cross the relay while the failed
// guest's direct view is left alone.

import (
	"context"
	"net"
	"net/netip"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/rod"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/nat"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/relay"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/relaytest"
)

// freePool finds n consecutive free UDP ports on 127.0.0.1.
func freePool(t *testing.T, n int) int {
	t.Helper()
	for range 50 {
		probe, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		require.NoError(t, err)
		first := probe.LocalAddr().(*net.UDPAddr).Port
		probe.Close()
		if first+n-1 > 65535 {
			continue
		}
		var held []*net.UDPConn
		ok := true
		for p := first; p < first+n; p++ {
			conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: p})
			if err != nil {
				ok = false
				break
			}
			held = append(held, conn)
		}
		for _, conn := range held {
			conn.Close()
		}
		if ok {
			return first
		}
	}
	require.FailNow(t, "no free UDP pool")
	return 0
}

type udpPlayer struct {
	member *lobby.LobbyMember
	game   *net.UDPConn
}

func (p udpPlayer) endpoint() netip.AddrPort {
	return netip.AddrPortFrom(netip.MustParseAddr(p.member.Address), uint16(p.game.LocalAddr().(*net.UDPAddr).Port))
}

func (p udpPlayer) id() lobby.Member {
	return lobby.Member{IP: p.member.Address, User: storage.Fold(p.member.Name)}
}

func receive(t *testing.T, conn *net.UDPConn) (string, netip.AddrPort) {
	t.Helper()
	buf := make([]byte, 2048)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(2*time.Second)))
	n, from, err := conn.ReadFromUDPAddrPort(buf)
	require.NoError(t, err)
	return string(buf[:n]), from
}

func TestAdaptiveRelaysAHostAfterAFailedDirectJoin(t *testing.T) {
	first := freePool(t, 6)
	cfg := &relay.Config{Bind: netip.MustParseAddr("127.0.0.1"), Address: netip.MustParseAddr(textRelay),
		First: first, Last: first + 5, Adaptive: &relay.Adaptive{ConnectTimeout: 10 * time.Second}}
	require.NoError(t, cfg.Validate())
	rt := relaytest.NewRuntime()
	lob := &relaytest.Lobby{Rooms: map[int]*lobby.Room{}}
	r := relay.New(rt, cfg, lob, textCodec{})
	clock := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC) // guarded by rt.Mu
	r.SetClock(func() time.Time { return clock })
	require.NoError(t, r.Start(context.Background()))
	t.Cleanup(r.Close)
	locked := func(f func()) {
		rt.Mu.Lock()
		defer rt.Mu.Unlock()
		f()
	}

	// Distinct loopback addresses stand for the players' public IPs.
	player := func(name, address string) udpPlayer {
		t.Helper()
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP(address)})
		require.NoError(t, err)
		t.Cleanup(func() { conn.Close() })
		m := &lobby.LobbyMember{Name: name, Product: rod.Info.Product, Address: address, Send: func([]gs.Value) {},
			Group: "1", Lobby: "1"}
		locked(func() { lob.Members = append(lob.Members, m) })
		return udpPlayer{member: m, game: conn}
	}
	// prove runs the NAT proof (once, as at sign-in) and publishes what NAT
	// reported: the observed endpoint, unchanged.
	prove := func(p udpPlayer) {
		t.Helper()
		mapped, ok := r.Observe(nat.Request{Username: p.member.Name, Product: rod.Info.Product,
			SDK: rod.Info.SDKVersion}, p.endpoint())
		require.True(t, ok)
		require.Equal(t, p.endpoint(), mapped, "NAT reply")
		locked(func() {
			published := textInfo(true, mapped.String())
			info, err := r.Confirm(relaytest.Peer(p.member), published)
			require.NoError(t, err)
			require.Equal(t, published, info, "direct data rewritten")
			p.member.Info = info
		})
	}
	join := func(room *lobby.Room, p udpPlayer) {
		locked(func() {
			p.member.Group = room.IDString()
			room.Members[p.id()] = struct{}{}
			r.MembershipChanged(p.member)
			service.Publish(rt, lobby.GuestJoined, lobby.RoomGuest{Room: room, Member: p.id(), Name: p.member.Name})
		})
	}
	// seen is p's member event as viewer sees it, and the endpoint it names.
	seen := func(p udpPlayer, viewer string) netip.AddrPort {
		t.Helper()
		var endpoint netip.AddrPort
		locked(func() {
			event := r.MemberEvent([]gs.Value{gs.S("50"), gs.L(gs.S(p.member.Name), gs.S(p.member.Address),
				gs.B(p.member.Info))}, viewer)
			parsed, err := textCodec{}.PlayerEndpoint(event[1].Items[2].Bytes)
			require.NoError(t, err)
			endpoint = netip.AddrPortFrom(parsed.Address, uint16(parsed.Port))
			require.Equal(t, endpoint.Addr().String(), event[1].Items[1].Text, "address field")
		})
		return endpoint
	}
	host := player("Host", "127.0.0.1")
	working := player("Working", "127.0.0.4")
	early := player("Early", "127.0.0.2")
	late := player("Late", "127.0.0.3")
	for _, p := range []udpPlayer{host, working, early, late} {
		prove(p)
	}
	require.Equal(t, 4, r.Leases(), "reserve leases")

	// 1. Nothing recorded: the host's room advertises its direct endpoint.
	room := &lobby.Room{RoomSpec: lobby.RoomSpec{Product: rod.Info.Product, Info: []byte("host=direct"), GamePort: "7777"},
		ID: 5, Owner: "host", OwnerName: "Host", PeerIP: host.member.Address, Active: true,
		Members: map[lobby.Member]struct{}{host.id(): {}}}
	locked(func() {
		host.member.Group = "5"
		lob.Rooms[room.ID] = room
		require.NoError(t, r.Room(room))
		require.False(t, room.Relayed())
	})

	// A guest that reports its connection in time keeps the host direct.
	join(room, working)
	locked(func() {
		clock = clock.Add(5 * time.Second)
		service.Publish(rt, lobby.GameConnected, lobby.RoomGuest{Room: room, Member: working.id(), Name: working.member.Name})
		clock = clock.Add(time.Minute)
		r.Sweep()
		require.False(t, room.Relayed())
	})
	require.Equal(t, host.endpoint(), seen(host, "Working"), "host shown direct")

	// 2. The next guest joins direct and never reports a connection: the
	// sweep records the failure and advertises the open room at the host's
	// reserved lease, with no new NAT probe.
	join(room, early)
	var hostLease netip.AddrPort
	locked(func() {
		clock = clock.Add(10 * time.Second)
		r.Sweep()
		require.True(t, room.Relayed(), "room not relayed after the failure")
		port, err := strconv.Atoi(room.GamePort)
		require.NoError(t, err)
		hostLease = netip.AddrPortFrom(netip.MustParseAddr(textRelay), uint16(port))
		require.Equal(t, "host="+hostLease.String(), string(room.Info))
		require.Equal(t, host.member.Address, room.PeerIP, "ownership changed")
		require.Equal(t, []*lobby.Room{room}, lob.Relayed, "the lobby announces the relayed room")
	})
	// The guests that joined while it was direct keep seeing, and being
	// seen, directly.
	require.Equal(t, host.endpoint(), seen(host, "Early"))
	require.Equal(t, early.endpoint(), seen(early, "Host"))
	require.Equal(t, working.endpoint(), seen(working, "Host"))

	// 3. The next guest joins the relayed room: it and the host see each
	// other at their reserved leases, and datagrams cross the relay from
	// the endpoints their sign-in proofs observed.
	join(room, late)
	require.Equal(t, hostLease, seen(host, "Late"))
	lateLease := seen(late, "Host")
	require.Equal(t, textRelay, lateLease.Addr().String())
	require.NotEqual(t, hostLease.Port(), lateLease.Port())
	require.Equal(t, early.endpoint(), seen(early, "Late"), "a direct guest is shown directly")
	relayAt := func(lease netip.AddrPort) netip.AddrPort {
		return netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), lease.Port())
	}
	_, err := late.game.WriteToUDPAddrPort([]byte("join"), relayAt(hostLease))
	require.NoError(t, err)
	_, err = host.game.WriteToUDPAddrPort([]byte("permit"), relayAt(lateLease))
	require.NoError(t, err)
	packet, from := receive(t, late.game)
	require.Equal(t, "permit", packet)
	require.Equal(t, relayAt(hostLease), from)
	packet, from = receive(t, host.game)
	require.Equal(t, "join", packet)
	require.Equal(t, relayAt(lateLease), from)
	_, err = late.game.WriteToUDPAddrPort([]byte("state"), relayAt(hostLease))
	require.NoError(t, err)
	packet, _ = receive(t, host.game)
	require.Equal(t, "state", packet)

	locked(func() {
		service.Publish(rt, lobby.GameConnected, lobby.RoomGuest{Room: room, Member: late.id(), Name: late.member.Name})
		// The host's next room is relayed from creation.
		next := &lobby.Room{RoomSpec: lobby.RoomSpec{Product: rod.Info.Product, Info: []byte("host=direct"), GamePort: "7777"},
			ID: 6, Owner: "host", OwnerName: "Host", PeerIP: host.member.Address, Active: true,
			Members: map[lobby.Member]struct{}{}}
		require.NoError(t, r.Room(next))
		require.True(t, next.Relayed())
	})
}

// A failure before the owner's lease is confirmed leaves the room direct;
// the owner's first usable lease then relays it.
func TestFailedRoomIsRelayedOnceTheOwnersLeaseIsConfirmed(t *testing.T) {
	first := freePool(t, 2)
	cfg := &relay.Config{Bind: netip.MustParseAddr("127.0.0.1"), Address: netip.MustParseAddr(textRelay),
		First: first, Last: first + 1, Adaptive: &relay.Adaptive{ConnectTimeout: 10 * time.Second}}
	rt := relaytest.NewRuntime()
	host := &lobby.LobbyMember{Name: "Host", Product: rod.Info.Product, Address: "192.0.2.10", Group: "5", Lobby: "1"}
	lob := &relaytest.Lobby{Rooms: map[int]*lobby.Room{}, Members: []*lobby.LobbyMember{host}}
	r := relay.New(rt, cfg, lob, textCodec{})
	require.NoError(t, r.Start(context.Background()))
	t.Cleanup(r.Close)
	mapped, ok := r.Observe(nat.Request{Username: "Host", Product: rod.Info.Product, SDK: rod.Info.SDKVersion},
		netip.MustParseAddrPort("192.0.2.10:41000"))
	require.True(t, ok)
	rt.Mu.Lock()
	defer rt.Mu.Unlock()
	owner := lobby.Member{IP: host.Address, User: "host"}
	room := &lobby.Room{RoomSpec: lobby.RoomSpec{Product: rod.Info.Product, Info: []byte("host=direct"), GamePort: "7777"},
		ID: 5, Owner: "host", OwnerName: "Host", PeerIP: host.Address, Active: true,
		Members: map[lobby.Member]struct{}{owner: {}}}
	lob.Rooms[room.ID] = room
	require.NoError(t, r.Room(room))
	g := lobby.RoomGuest{Room: room, Member: lobby.Member{IP: "198.51.100.20", User: "guest"}, Name: "Guest"}
	service.Publish(rt, lobby.GuestJoined, g)
	g.Reason = "left"
	service.Publish(rt, lobby.GuestLeft, g)
	require.False(t, room.Relayed(), "relayed without an owner lease")
	require.Empty(t, lob.Relayed)

	info, err := r.Confirm(relaytest.Peer(host), textInfo(true, mapped.String()))
	require.NoError(t, err)
	require.Equal(t, textInfo(true, mapped.String()), info)
	require.True(t, room.Relayed(), "the failed room stayed direct")
	require.Equal(t, "host="+textRelay+":"+room.GamePort, string(room.Info))
	require.Equal(t, []*lobby.Room{room}, lob.Relayed)
}
