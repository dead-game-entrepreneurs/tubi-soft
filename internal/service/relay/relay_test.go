package relay_test

// Ports internal/games/rod/relay_test.go (tests/test_rod_relay.py
// RelayConfigTests and RelayAdmissionTests) to the generic relay with the
// 187 codec and a fake lobby.

import (
	"encoding/binary"
	"io"
	"log/slog"
	"net/netip"
	"strconv"
	"testing"
	"time"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/rod"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/nat"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/relay"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

func env(values map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		v, ok := values[name]
		return v, ok
	}
}

func TestRelayConfigDefaultOffAndExplicitBoundedNonoverlappingPool(t *testing.T) {
	reserved := []int{8080, 8081, 30000, 30001, 30002, 30040, 30041, 30042}
	load := func(values map[string]string, enabled bool) (*relay.Config, error) {
		return relay.LoadConfig(env(values), rod.RelayEnvPrefix, "192.0.2.1", enabled, reserved)
	}
	if cfg, err := load(nil, true); cfg != nil || err != nil {
		t.Fatalf("default %+v %v", cfg, err)
	}
	enabled := map[string]string{"TUBISOFT_ROD_RELAY_MODE": "relay"}
	cfg, err := load(enabled, true)
	if err != nil {
		t.Fatal(err)
	}
	want := relay.Config{Bind: netip.MustParseAddr("0.0.0.0"), Address: netip.MustParseAddr("192.0.2.1"), First: 30400, Last: 30431}
	if *cfg != want {
		t.Fatalf("config %+v", *cfg)
	}
	// The bind address falls back to TUBISOFT_BIND_IP.
	cfg, err = load(map[string]string{"TUBISOFT_ROD_RELAY_MODE": "relay", "TUBISOFT_BIND_IP": "192.0.2.5"}, true)
	if err != nil || cfg.Bind != netip.MustParseAddr("192.0.2.5") {
		t.Fatalf("bind fallback %+v %v", cfg, err)
	}
	for _, extra := range []map[string]string{
		{"TUBISOFT_ROD_RELAY_MODE": "adaptive"},
		{"TUBISOFT_ROD_RELAY_FIRST_PORT": "30040"},
		{"TUBISOFT_ROD_RELAY_LAST_PORT": "65536"},
		{"TUBISOFT_ROD_RELAY_LAST_PORT": "30528"},
		{"TUBISOFT_ROD_RELAY_ADVERTISE_IP": "0.0.0.0"},
		{"TUBISOFT_ROD_RELAY_ADVERTISE_IP": "127.0.0.1"},
		{"TUBISOFT_ROD_RELAY_ADVERTISE_IP": "224.0.0.1"},
		{"TUBISOFT_ROD_RELAY_ADVERTISE_IP": "255.255.255.255"},
		{"TUBISOFT_ROD_RELAY_ADVERTISE_IP": "::1"},
		{"TUBISOFT_ROD_RELAY_BIND_IP": ""},
		{"TUBISOFT_ROD_RELAY_FIRST_PORT": "1023"},
		{"TUBISOFT_ROD_RELAY_FIRST_PORT": "30431"},
		{"TUBISOFT_ROD_RELAY_FIRST_PORT": "x"},
	} {
		values := map[string]string{"TUBISOFT_ROD_RELAY_MODE": "relay"}
		for k, v := range extra {
			values[k] = v
		}
		if _, err := load(values, true); err == nil {
			t.Fatalf("accepted %v", extra)
		}
	}
	// TUBISOFT_GAMES without the title.
	if _, err := load(enabled, false); err == nil {
		t.Fatal("relay without its title accepted")
	}
	// Another title's prefix reads only its own variables.
	other, err := relay.LoadConfig(env(enabled), "TUBISOFT_OTHER_RELAY", "192.0.2.1", true, reserved)
	if other != nil || err != nil {
		t.Fatalf("other prefix %+v %v", other, err)
	}
}

// fakeLobby is the part of the lobby the relay reads.
type fakeLobby struct {
	members []*lobby.LobbyMember
	rooms   map[int]*lobby.Room
	nextID  int
}

func (f *fakeLobby) LobbyMembers() []*lobby.LobbyMember {
	return append([]*lobby.LobbyMember(nil), f.members...)
}

func (f *fakeLobby) ActiveRoom(id int) *lobby.Room {
	if room := f.rooms[id]; room != nil && room.Active {
		return room
	}
	return nil
}

func (f *fakeLobby) leave(m *lobby.LobbyMember) {
	for i, v := range f.members {
		if v == m {
			f.members = append(f.members[:i:i], f.members[i+1:]...)
			return
		}
	}
}

type sent struct {
	packet []byte
	peer   netip.AddrPort
}

type sink struct{ sent []sent }

func (s *sink) WriteToUDPAddrPort(b []byte, addr netip.AddrPort) (int, error) {
	s.sent = append(s.sent, sent{append([]byte(nil), b...), addr})
	return len(b), nil
}

type admission struct {
	t           *testing.T
	rt          *service.Runtime
	lobby       *fakeLobby
	relay       *relay.Relay
	clock       time.Time
	sinks       map[int]*sink
	host, guest *lobby.LobbyMember
}

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func newRuntime() *service.Runtime {
	info := rod.Info
	return service.NewRuntime(&info, nil, quietLog())
}

func newAdmission(t *testing.T) *admission {
	a := &admission{t: t, clock: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC), sinks: map[int]*sink{},
		lobby: &fakeLobby{rooms: map[int]*lobby.Room{}, nextID: 1}}
	a.rt = newRuntime()
	cfg := &relay.Config{Bind: netip.MustParseAddr("127.0.0.1"), Address: netip.MustParseAddr("203.0.113.9"), First: 30400, Last: 30403}
	a.relay = relay.New(a.rt, cfg, a.lobby, rod.RelayCodec{})
	a.relay.SetClock(func() time.Time { return a.clock })
	for port := 30400; port <= 30403; port++ {
		a.sinks[port] = &sink{}
		a.relay.SetWriter(port, a.sinks[port])
	}
	a.host = a.member("Host", "192.0.2.10")
	a.guest = a.member("Guest", "192.0.2.20")
	return a
}

func (a *admission) member(name, address string) *lobby.LobbyMember {
	m := &lobby.LobbyMember{Name: name, Product: rod.Info.Product, Address: address, Send: func([]gs.Value) {}, Group: "1", Lobby: "1"}
	a.lobby.members = append(a.lobby.members, m)
	return m
}

func endpoint(address string, port int) netip.AddrPort {
	return netip.AddrPortFrom(netip.MustParseAddr(address), uint16(port))
}

func (a *admission) proof(m *lobby.LobbyMember, port int) (netip.AddrPort, bool) {
	return a.relay.Observe(nat.Request{Username: m.Name, Product: rod.Info.Product, SDK: rod.Info.SDKVersion}, endpoint(m.Address, port))
}

func (a *admission) admitted(m *lobby.LobbyMember, port int) int {
	a.t.Helper()
	mapped, ok := a.proof(m, port)
	if !ok {
		a.t.Fatalf("no mapping for %s", m.Name)
	}
	m.Info = relayPlayerInfo(mapped.Addr().String(), int(mapped.Port()))
	if _, err := a.relay.Confirm(m, m.Info); err != nil {
		a.t.Fatal(err)
	}
	return int(mapped.Port())
}

func relayPlayerInfo(address string, port int) []byte {
	info := make([]byte, rod.PlayerInfoBytes)
	info[1] = 1
	info = rod.RelayCodec{}.WithPlayerAddress(info, netip.MustParseAddr(address))
	binary.LittleEndian.PutUint16(info[8:], uint16(port))
	return info
}

func relaySessionInfo(port int) []byte {
	info := make([]byte, rod.SessionInfoBytes)
	binary.LittleEndian.PutUint32(info[0:], 1)
	binary.LittleEndian.PutUint16(info[28:], 4)
	binary.LittleEndian.PutUint16(info[32:], uint16(port))
	return info
}

// memberEvent is 187's lobby member event 50 (rod's LobbyMemberEvent).
func memberEvent(m *lobby.LobbyMember) []gs.Value {
	local := m.LocalAddress
	if local == "" {
		local = m.Address
	}
	return []gs.Value{gs.S("50"), gs.L(gs.S(m.Name), gs.S("0"), gs.S(m.Group), gs.S(m.Address), gs.S(local),
		gs.B(m.Info), gs.S("0"))}
}

func playerPort(t *testing.T, info []byte) int {
	t.Helper()
	parsed, err := rod.DecodePlayerInfo(info)
	if err != nil {
		t.Fatal(err)
	}
	return parsed.Port
}

// roomFor creates an active 187 room (negative IDs) with members in it.
func (a *admission) roomFor(owner *lobby.LobbyMember, members ...*lobby.LobbyMember) *lobby.Room {
	room := &lobby.Room{
		RoomSpec: lobby.RoomSpec{Name: "Fixture room", Product: rod.Info.Product, GroupType: "5", ParentID: "1",
			MaxPlayers: "4", MaxSpectators: "0", Info: relaySessionInfo(7777), GamePort: "7777",
			GameVersion: "1.0", SDKVersion: rod.Info.SDKVersion, LocalIP: owner.Address},
		ID: -a.lobby.nextID, Owner: storage.Fold(owner.Name), OwnerName: owner.Name, PeerIP: owner.Address,
		Active: true, Members: map[lobby.Member]struct{}{}, MemberInfo: map[lobby.Member][]byte{},
		HostConnections: map[any]struct{}{},
	}
	a.lobby.nextID++
	a.lobby.rooms[room.ID] = room
	for _, m := range members {
		m.Group = strconv.Itoa(room.ID)
		room.Members[lobby.Member{IP: m.Address, User: storage.Fold(m.Name)}] = struct{}{}
	}
	return room
}

func (a *admission) forward(port int, packet string, from *lobby.LobbyMember, fromPort int) {
	a.relay.Forward(port, []byte(packet), endpoint(from.Address, fromPort))
}

func (a *admission) nothingSent() bool {
	for _, s := range a.sinks {
		if len(s.sent) > 0 {
			return false
		}
	}
	return true
}

func TestTCPConfirmationAndSameRoomRequiredThenOpaqueBidirectional(t *testing.T) {
	a := newAdmission(t)
	hp := a.admitted(a.host, 41000)
	mapped, _ := a.proof(a.guest, 42000)
	gp := int(mapped.Port())
	a.forward(hp, "unconfirmed", a.guest, 42000)
	if len(a.sinks[gp].sent) != 0 {
		t.Fatal("unconfirmed source forwarded")
	}
	a.guest.Info = relayPlayerInfo(mapped.Addr().String(), gp)
	if _, err := a.relay.Confirm(a.guest, a.guest.Info); err != nil {
		t.Fatal(err)
	}
	a.forward(hp, "parent only", a.guest, 42000)
	if len(a.sinks[gp].sent) != 0 {
		t.Fatal("parent-lobby members forwarded")
	}
	room := a.roomFor(a.host, a.host, a.guest)
	if err := a.relay.Room(room); err != nil {
		t.Fatal(err)
	}
	if room.PeerIP != a.host.Address {
		t.Fatal("ownership changed") // ownership remains real
	}
	if room.PublicAddress != "203.0.113.9" || room.LocalIP != "203.0.113.9" {
		t.Fatalf("advertised %s %s", room.PublicAddress, room.LocalIP)
	}
	if port := binary.LittleEndian.Uint16(room.Info[32:]); int(port) != hp || room.GamePort != strconv.Itoa(hp) {
		t.Fatalf("room port %d %s", port, room.GamePort)
	}
	packet := make([]byte, 0, 2048)
	for i := 0; i < 8; i++ {
		for b := 0; b < 256; b++ {
			packet = append(packet, byte(b))
		}
	}
	a.relay.Forward(hp, packet, endpoint(a.guest.Address, 42000))
	// The host has not opened a socket path to the guest's relay yet.
	if len(a.sinks[gp].sent) != 0 {
		t.Fatal("forwarded before the reverse path opened")
	}
	a.forward(gp, "", a.host, 41000)
	if s := a.sinks[gp].sent; len(s) != 1 || string(s[0].packet) != string(packet) || s[0].peer != endpoint(a.host.Address, 41000) {
		t.Fatalf("guest socket sent %v", s)
	}
	if s := a.sinks[hp].sent; len(s) != 1 || len(s[0].packet) != 0 || s[0].peer != endpoint(a.guest.Address, 42000) {
		t.Fatalf("host socket sent %v", s)
	}
	a.guest.Group = "1"
	a.forward(hp, "after leave", a.guest, 42000)
	if len(a.sinks[gp].sent) != 1 {
		t.Fatal("forwarded after leaving the room")
	}
}

func TestSpoofedClaimSameNATCannotReplaceConfirmedMapping(t *testing.T) {
	a := newAdmission(t)
	hp := a.admitted(a.host, 41000)
	// Another token request can claim the same name/IP, but only the owner's
	// authenticated TCP publication can confirm that candidate.
	mapped, _ := a.proof(a.host, 49999)
	pending := int(mapped.Port())
	if _, err := a.relay.Confirm(a.guest, relayPlayerInfo("203.0.113.9", pending)); err == nil {
		t.Fatal("another member confirmed the claim")
	}
	if _, confirmed := a.relay.Lease(hp); !confirmed {
		t.Fatal("confirmed lease lost")
	}
	if leased, confirmed := a.relay.Lease(pending); !leased || confirmed {
		t.Fatal("pending lease state")
	}
	a.admitted(a.guest, 42000)
	a.roomFor(a.host, a.host, a.guest)
	a.forward(hp, "spoofed port", a.guest, 42001)
	a.forward(hp, "unconfirmed claim", a.host, 49999)
	if !a.nothingSent() {
		t.Fatal("spoofed datagram forwarded")
	}
}

func TestSharedNATDistinctPortsAndPerViewerMemberAddresses(t *testing.T) {
	a := newAdmission(t)
	a.guest.Address = a.host.Address
	hp, gp := a.admitted(a.host, 41000), a.admitted(a.guest, 42000)
	a.roomFor(a.host, a.host, a.guest)
	a.forward(gp, "permit", a.host, 41000)
	a.forward(hp, "shared NAT", a.guest, 42000)
	if s := a.sinks[gp].sent; len(s) != 1 || string(s[0].packet) != "shared NAT" || s[0].peer != endpoint(a.host.Address, 41000) {
		t.Fatalf("sent %v", s)
	}
	event := memberEvent(a.host)
	viewed := a.relay.MemberEvent(event, a.guest.Name)
	if !gs.EqualValues(viewed[1].Items[3:5], []gs.Value{gs.S("203.0.113.9"), gs.S("203.0.113.9")}) {
		t.Fatalf("other view %v", viewed[1].Items[3:5])
	}
	self := a.relay.MemberEvent(event, "HOST")
	if port := playerPort(t, self[1].Items[5].Bytes); port != hp {
		t.Fatalf("self view port %d", port)
	}
	if got := self[1].Items[5].Bytes[4:8]; string(got) != string([]byte{10, 2, 0, 192}) {
		t.Fatalf("self view address %v", got)
	}
	// The shared event is never modified.
	if string(event[1].Items[5].Bytes) != string(a.host.Info) || a.host.Address != "192.0.2.10" ||
		!gs.EqualValues(event[1].Items[3:5], []gs.Value{gs.S(a.host.Address), gs.S(a.host.Address)}) {
		t.Fatal("event mutated")
	}
	// Other events pass through unchanged.
	left := []gs.Value{gs.S("51"), gs.L(gs.S(a.host.Name), gs.S("1"))}
	if got := a.relay.MemberEvent(left, a.guest.Name); !gs.EqualValues(got, left) {
		t.Fatalf("other event %v", got)
	}
}

func TestSelfNATViewPreventsFalseSameNATAndRoundTripsCanonically(t *testing.T) {
	a := newAdmission(t)
	hp, _ := a.admitted(a.host, 41000), a.admitted(a.guest, 42000)
	own := a.relay.MemberEvent(memberEvent(a.host), a.host.Name)
	other := a.relay.MemberEvent(memberEvent(a.guest), a.host.Name)
	ownInfo, otherInfo := own[1].Items[5].Bytes, other[1].Items[5].Bytes
	for _, info := range [][]byte{ownInfo, otherInfo} {
		if _, err := rod.DecodePlayerInfo(info); err != nil {
			t.Fatal(err)
		}
	}
	// An equal pair triggers native 0x00463560's local-address/3658
	// announcement, overriding a successfully negotiated relay endpoint.
	if string(ownInfo[4:8]) == string(otherInfo[4:8]) || string(otherInfo) != string(a.guest.Info) {
		t.Fatal("self view")
	}
	published := append([]byte(nil), ownInfo...)
	published[0] = 2
	canonical, err := a.relay.Confirm(a.host, published)
	if err != nil {
		t.Fatal(err)
	}
	if want := append([]byte{2}, a.host.Info[1:]...); string(canonical) != string(want) {
		t.Fatalf("canonical %v", canonical)
	}
	if string(published[1:]) != string(ownInfo[1:]) {
		t.Fatal("published data modified in place")
	}
	if _, err := a.relay.Confirm(a.host, relayPlayerInfo(a.guest.Address, hp)); err == nil {
		t.Fatal("foreign address confirmed")
	}
	mapped, _ := a.proof(a.host, 49999)
	if _, err := a.relay.Confirm(a.host, relayPlayerInfo(a.host.Address, int(mapped.Port()))); err == nil {
		t.Fatal("self view of an unconfirmed lease confirmed")
	}
}

func TestAnotherRoomCannotUseAConfirmedEndpoint(t *testing.T) {
	a := newAdmission(t)
	hp := a.admitted(a.host, 41000)
	a.admitted(a.guest, 42000)
	a.roomFor(a.host, a.host, a.guest)
	other := a.member("Other", "192.0.2.30")
	op := a.admitted(other, 43000)
	a.roomFor(other, other)
	a.forward(op, "foreign room", a.host, 41000)
	a.forward(hp, "foreign room", other, 43000)
	if !a.nothingSent() {
		t.Fatal("cross-room datagram forwarded")
	}
}

func TestRoomRemovalSizeRateExpiryAndDisconnectCleanup(t *testing.T) {
	a := newAdmission(t)
	hp, gp := a.admitted(a.host, 41000), a.admitted(a.guest, 42000)
	room := a.roomFor(a.host, a.host, a.guest)
	a.forward(gp, "permit", a.host, 41000)
	a.relay.Forward(hp, make([]byte, relay.MaxPacket+1), endpoint(a.guest.Address, 42000))
	for i := 0; i < relay.PacketsPerSecond+5; i++ {
		a.forward(hp, "game", a.guest, 42000)
	}
	if n := len(a.sinks[gp].sent); n != relay.PacketsPerSecond {
		t.Fatalf("sent %d", n)
	}
	a.clock = a.clock.Add(time.Second)
	a.forward(hp, "refilled", a.guest, 42000)
	if n := len(a.sinks[gp].sent); n != relay.PacketsPerSecond+1 {
		t.Fatalf("sent %d after refill", n)
	}
	delete(a.lobby.rooms, room.ID)
	room.Active = false
	a.forward(hp, "room removed", a.guest, 42000)
	if n := len(a.sinks[gp].sent); n != relay.PacketsPerSecond+1 {
		t.Fatal("forwarded after room removal")
	}
	stranger := a.member("Pending", "192.0.2.30")
	mapped, _ := a.proof(stranger, 43000)
	a.clock = a.clock.Add(31 * time.Second)
	a.relay.Sweep()
	if leased, _ := a.relay.Lease(int(mapped.Port())); leased {
		t.Fatal("unconfirmed lease survived")
	}
	// The live owner's waiting room mapping outlives a NAT-control FIN.
	if leased, _ := a.relay.Lease(hp); !leased {
		t.Fatal("live lease expired")
	}
	a.lobby.leave(a.guest)
	a.relay.Sweep()
	if leased, _ := a.relay.Lease(gp); leased {
		t.Fatal("departed member's lease survived")
	}
	if !a.relay.ReuseAfter(gp).After(a.clock) {
		t.Fatal("released port is immediately reusable")
	}
}

func TestStartupQueueIsBoundedExpiresAndDoesNotSurviveRoomChanges(t *testing.T) {
	a := newAdmission(t)
	hp, gp := a.admitted(a.host, 41000), a.admitted(a.guest, 42000)
	a.roomFor(a.host, a.host, a.guest)
	for i := 0; i < 20; i++ {
		a.relay.Forward(hp, []byte{byte(i)}, endpoint(a.guest.Address, 42000))
	}
	if len(a.sinks[gp].sent) != 0 {
		t.Fatal("forwarded before the reverse path opened")
	}
	a.forward(gp, "permit", a.host, 41000)
	var got []byte
	for _, s := range a.sinks[gp].sent {
		got = append(got, s.packet...)
	}
	if string(got) != string([]byte{0, 1, 2, 3, 4, 5, 6, 7}) {
		t.Fatalf("flushed %v", got)
	}
	a.relay.MembershipChanged(a.guest)
	a.sinks[gp].sent = nil
	a.forward(hp, "expired", a.guest, 42000)
	a.clock = a.clock.Add(6 * time.Second)
	a.forward(gp, "permit", a.host, 41000)
	if len(a.sinks[gp].sent) != 0 {
		t.Fatal("expired packet flushed")
	}
	a.forward(hp, "fresh", a.guest, 42000)
	if s := a.sinks[gp].sent; len(s) != 1 || string(s[0].packet) != "fresh" || s[0].peer != endpoint(a.host.Address, 41000) {
		t.Fatalf("sent %v", s)
	}
	a.relay.MembershipChanged(a.guest)
	a.forward(hp, "left room", a.guest, 42000)
	a.relay.MembershipChanged(a.guest)
	a.forward(gp, "new room permit", a.host, 41000)
	if len(a.sinks[gp].sent) != 1 {
		t.Fatal("held packet survived a membership change")
	}
}

func TestPoolBoundWrongProductUnknownMemberAndSameAddress(t *testing.T) {
	a := newAdmission(t)
	if _, ok := a.relay.Observe(nat.Request{Username: "missing", Product: rod.Info.Product, SDK: rod.Info.SDKVersion}, endpoint(a.host.Address, 1)); ok {
		t.Fatal("unknown member mapped")
	}
	if _, ok := a.relay.Observe(nat.Request{Username: a.host.Name, Product: "OTHER", SDK: rod.Info.SDKVersion}, endpoint(a.host.Address, 1)); ok {
		t.Fatal("other product mapped")
	}
	if _, ok := a.relay.Observe(nat.Request{Username: a.host.Name, Product: rod.Info.Product, SDK: "OTHER"}, endpoint(a.host.Address, 1)); ok {
		t.Fatal("other SDK mapped")
	}
	same := a.member("Local", "203.0.113.9")
	if _, ok := a.proof(same, 41000); ok {
		t.Fatal("relay-address member mapped")
	}
	for port := 41000; port < 41004; port++ {
		if _, ok := a.proof(a.host, port); !ok {
			t.Fatalf("pool port for %d", port)
		}
	}
	if _, ok := a.proof(a.host, 41005); ok {
		t.Fatal("mapped beyond the pool")
	}
	// A repeated proof from the same endpoint reuses its lease.
	first, _ := a.proof(a.host, 41000)
	if again, ok := a.proof(a.host, 41000); !ok || again != first {
		t.Fatal("repeated proof")
	}
}

func TestConfirmAndRoomFailClosedThroughTheLobbyInterface(t *testing.T) {
	a := newAdmission(t)
	// No NAT proof: the lobby interface rejects the player data and the room.
	if got, err := a.relay.Confirm(a.guest, relayPlayerInfo("203.0.113.9", 30400)); got != nil || err != relay.ErrNoProof {
		t.Fatalf("confirm %v %v", got, err)
	}
	room := a.roomFor(a.host, a.host)
	if err := a.relay.Room(room); err != relay.ErrNoOwnerEndpoint {
		t.Fatalf("room %v", err)
	}
	if room.PeerIP != a.host.Address {
		t.Fatalf("ownership changed to %s", room.PeerIP)
	}
	// Invalid player data and session settings are codec errors.
	if _, err := a.relay.Confirm(a.guest, []byte("short")); err == nil {
		t.Fatal("invalid player data confirmed")
	}
	a.admitted(a.host, 41000)
	room.Info = make([]byte, 33)
	if err := a.relay.Room(room); err == nil || err == relay.ErrNoOwnerEndpoint {
		t.Fatalf("short session info %v", err)
	}
}

func TestCloseForgetsLeasesAndDeclinesProofs(t *testing.T) {
	a := newAdmission(t)
	a.admitted(a.host, 41000)
	a.relay.Close()
	if a.relay.Leases() != 0 {
		t.Fatal("leases survived close")
	}
	if _, ok := a.proof(a.guest, 42000); ok {
		t.Fatal("closed relay mapped")
	}
}
