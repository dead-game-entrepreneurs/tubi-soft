// Package biatest runs Brothers in Arms and Earned in Blood players over the
// real NAT discovery service and relay on loopback UDP, with the assembled
// title in process. The relay is wired as internal/server wires it.
package biatest

import (
	"context"
	"encoding/binary"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/games/bia"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/srp"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/nat"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/relay"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/title"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/servicetest"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/tests/support/titletest"
)

const (
	// RelayAddress is the advertised relay address (a documentation address).
	RelayAddress = "203.0.113.9"
	// ClientIP is every player's address: players share one public IP.
	ClientIP = "127.0.0.1"
	password = "fixture-only"
)

// Trailer is the opaque last four bytes of the players' records, which the
// relay must keep.
var Trailer = []byte{0xa1, 0xa2, 0xa3, 0xa4}

// PlayerInfo is a 12-byte player record naming endpoint.
func PlayerInfo(endpoint netip.AddrPort) []byte {
	info, err := bia.RelayCodec{}.WithPlayerEndpoint(append(make([]byte, 8), Trailer...), endpoint)
	if err != nil {
		panic(err)
	}
	return info
}

// Endpoint decodes a host-order address word and a little-endian port at
// offset (player record +0, session info +4).
func Endpoint(b []byte, offset int) netip.AddrPort {
	address := netip.AddrFrom4([4]byte{b[offset+3], b[offset+2], b[offset+1], b[offset]})
	return netip.AddrPortFrom(address, binary.LittleEndian.Uint16(b[offset+4:]))
}

// SessionInfo is 0x50 bytes of session info whose bytes 4-11 name endpoint,
// as CreateRoom fills them from the NAT service.
func SessionInfo(endpoint netip.AddrPort) []byte {
	info := make([]byte, bia.SessionInfoBytes)
	for i := range info {
		info[i] = byte(0x80 + i)
	}
	octets := endpoint.Addr().As4()
	info[4], info[5], info[6], info[7] = octets[3], octets[2], octets[1], octets[0]
	binary.LittleEndian.PutUint32(info[8:], uint32(endpoint.Port()))
	return info
}

// Create is operation 12 (sender 0x004f7b90) for a room in lobby parent.
func Create(info game.Info, parent, password, players string, session []byte) []gs.Value {
	return []gs.Value{gs.S("12"), gs.L(gs.S(parent), gs.S("Relay fixture"), gs.S(info.Product), gs.S("5"), gs.S(players),
		gs.S("0"), gs.B(session), gs.S(password), gs.S(info.SDKVersion), gs.S(info.GameVersion), gs.B(nil))}
}

// Join is operation 24 with the room's password.
func Join(info game.Info, rid, password string) []gs.Value {
	return []gs.Value{gs.S("24"), gs.L(game.Strs(rid, password, "0", "128", info.SDKVersion)...)}
}

// OK is a GSSUCCESS lobby reply.
func OK(subtype string, values ...gs.Value) []gs.Value {
	return []gs.Value{gs.S("38"), gs.L(append([]gs.Value{gs.S(subtype)}, values...)...)}
}

func quietLog() *slog.Logger {
	if testing.Verbose() {
		return slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// LoopbackUDP is a UDP socket on 127.0.0.1, closed at cleanup.
func LoopbackUDP(t *testing.T) *net.UDPConn {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	return conn
}

// Port is a socket's local port.
func Port(conn *net.UDPConn) int { return conn.LocalAddr().(*net.UDPAddr).Port }

// Loopback is 127.0.0.1:port, where a relay socket listens.
func Loopback(port int) netip.AddrPort {
	return netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(port))
}

// SendUDP sends packet from conn to to.
func SendUDP(t *testing.T, conn *net.UDPConn, packet []byte, to netip.AddrPort) {
	t.Helper()
	_, err := conn.WriteToUDPAddrPort(packet, to)
	require.NoError(t, err)
}

func recvUDP(conn *net.UDPConn, timeout time.Duration) ([]byte, netip.AddrPort, error) {
	buf := make([]byte, 4096)
	conn.SetReadDeadline(time.Now().Add(timeout))
	n, from, err := conn.ReadFromUDPAddrPort(buf)
	return buf[:n], from, err
}

// RecvUDP reads one datagram within two seconds.
func RecvUDP(t *testing.T, conn *net.UDPConn) ([]byte, netip.AddrPort) {
	t.Helper()
	packet, from, err := recvUDP(conn, 2*time.Second)
	require.NoError(t, err)
	return packet, from
}

// ExpectNoUDP asserts nothing arrives within 50 ms.
func ExpectNoUDP(t *testing.T, conn *net.UDPConn) {
	t.Helper()
	packet, _, err := recvUDP(conn, 50*time.Millisecond)
	require.Error(t, err, "unexpected datagram %q", packet)
	var ne net.Error
	require.ErrorAs(t, err, &ne)
	require.True(t, ne.Timeout(), "unexpected datagram %q (%v)", packet, err)
}

// Event reads one lobby push or reply: [subtype, [values]].
func Event(t *testing.T, c *servicetest.Client) []gs.Value {
	t.Helper()
	h, fields := c.Receive()
	require.Equal(t, 0xd1, h.MessageType, "event %s", servicetest.Show(fields))
	require.Len(t, fields, 2, "event %s", servicetest.Show(fields))
	require.True(t, fields[1].IsList(), "event %s", servicetest.Show(fields))
	return fields
}

// Harness is one title with NAT discovery and, unless direct, its relay.
type Harness struct {
	T     *testing.T
	H     *titletest.Harness
	Mode  relay.Mode
	NAT   netip.AddrPort
	Ports []int
	Relay *relay.Relay
}

// New assembles def and resolves its relay mode from requested (""
// for the title's default). A relay mode starts a relay on players
// consecutive loopback ports and attaches it; NAT discovery uses it as its
// Mapper.
func New(t *testing.T, def title.Definition, requested string, players int) *Harness {
	t.Helper()
	h := titletest.New(t, def, nil)
	conn := h.Title.Services.Connectivity
	mode, fallback, err := conn.Mode(def.Info.Slug, requested)
	require.NoError(t, err)
	require.False(t, fallback, "placeholder relay codec")
	return start(t, h, mode, conn.Adaptive, players)
}

// NewLogged is New with the runtime logging to log.
func NewLogged(t *testing.T, def title.Definition, requested string, players int, log *slog.Logger) *Harness {
	t.Helper()
	h := titletest.New(t, def, nil)
	h.RT.Log = log
	conn := h.Title.Services.Connectivity
	mode, fallback, err := conn.Mode(def.Info.Slug, requested)
	require.NoError(t, err)
	require.False(t, fallback, "placeholder relay codec")
	return start(t, h, mode, conn.Adaptive, players)
}

// NewAdaptive runs def's relay in adaptive mode with signal, whether or not
// the title declares one, logging to log.
func NewAdaptive(t *testing.T, def title.Definition, signal *relay.Adaptive, players int, log *slog.Logger) *Harness {
	t.Helper()
	h := titletest.New(t, def, nil)
	h.RT.Log = log
	return start(t, h, relay.ModeAdaptive, signal, players)
}

func start(t *testing.T, h *titletest.Harness, mode relay.Mode, signal *relay.Adaptive, players int) *Harness {
	t.Helper()
	conn := h.Title.Services.Connectivity
	r := &Harness{T: t, H: h, Mode: mode}
	var mapper nat.Mapper
	if mode != relay.ModeDirect {
		first := relayPorts(t, players)
		cfg := &relay.Config{Bind: netip.MustParseAddr("127.0.0.1"), Address: netip.MustParseAddr(RelayAddress),
			First: first, Last: first + players - 1}
		if mode == relay.ModeAdaptive {
			cfg.Adaptive = signal
		}
		require.NoError(t, cfg.Validate(), "relay config")
		for p := first; p <= cfg.Last; p++ {
			r.Ports = append(r.Ports, p)
		}
		r.Relay = relay.New(h.RT, cfg, h.Title.Lobby, conn.Relay)
		h.Locked(func() { h.Title.AttachRelay(r.Relay) })
		ctx, cancel := context.WithCancel(context.Background())
		if err := r.Relay.Start(ctx); err != nil {
			cancel()
			require.NoError(t, err)
		}
		t.Cleanup(func() {
			cancel()
			r.Relay.Close()
		})
		mapper = r.Relay.Observe
	}
	r.NAT = serveNAT(t, h, mapper)
	return r
}

// relayPorts finds n consecutive free loopback UDP ports.
func relayPorts(t *testing.T, n int) int {
	t.Helper()
	for range 50 {
		first := LoopbackUDP(t)
		p := Port(first)
		first.Close()
		if p+n-1 > 65535 {
			continue
		}
		var held []*net.UDPConn
		ok := true
		for next := p; next < p+n; next++ {
			c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: next})
			if err != nil {
				ok = false
				break
			}
			held = append(held, c)
		}
		for _, c := range held {
			c.Close()
		}
		if ok {
			return p
		}
	}
	require.FailNow(t, "no consecutive free UDP ports")
	return 0
}

func serveNAT(t *testing.T, h *titletest.Harness, mapper nat.Mapper) netip.AddrPort {
	t.Helper()
	conn := LoopbackUDP(t)
	d := nat.New(nat.Options{Allowed: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")},
		BigEndian: h.Title.Services.NATBigEndian, Mapper: mapper}, quietLog())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.Serve(ctx, conn)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return Loopback(Port(conn))
}

// Player is one signed-in client: its wait and lobby connections, and the
// NAT control and game UDP sockets of its CNatService.
type Player struct {
	Name    string
	Wait    *servicetest.Client
	Lobby   *servicetest.Client
	Control *net.UDPConn
	Game    *net.UDPConn
	// NATEndpoint is what the NAT service reported (through the relay, the
	// client's own address with its lease port); Info is the player record
	// the client published (nil before operation 42).
	NATEndpoint netip.AddrPort
	Info        []byte
}

// SignIn creates the account and opens the wait-module session; the game
// runs NAT discovery at this point (Tick 0x0051d510, retail runs).
func (r *Harness) SignIn(name string) *Player {
	t := r.T
	t.Helper()
	r.H.CreateAccount(name, password)
	return &Player{Name: name, Wait: r.H.WaitLogin(ClientIP, name), Control: LoopbackUDP(t), Game: LoopbackUDP(t)}
}

// EnterLobby logs p in to the lobby server and joins parent lobby: the
// success, the parent listing, the existing members' events (returned) and
// finally p's own event, which carries no player data.
func (r *Harness) EnterLobby(p *Player, lobby string) [][]gs.Value {
	t := r.T
	t.Helper()
	p.Wait.Send(0xd1, gs.S("3"), gs.L(gs.S("1")))
	p.Wait.Receive()
	c := r.H.Connect(ClientIP, servicetest.WaitPort)
	c.Handshake()
	c.Send(0xd2, game.Strs(p.Name, "1", "192.0.2.5", "0.0.0.0", "0")...)
	c.Expect(0x26, gs.S("210"), gs.L(gs.S("1")))
	c.Send(0xd1, gs.S("23"), gs.L(game.Strs(lobby, "", "256")...))
	c.Expect(0xd1, OK("23", gs.L(game.Strs(lobby, "")...))...)
	listing := Event(t, c)
	require.True(t, listing[0].Is("53") && listing[1].Items[0].Is(lobby), "parent listing %s", servicetest.Show(listing))
	var others [][]gs.Value
	for {
		e := Event(t, c)
		require.True(t, e[0].Is("50"), "member event %s", servicetest.Show(e))
		if e[1].Items[0].Is(p.Name) {
			titletest.RequireValues(t, []gs.Value{gs.S(ClientIP), gs.S(ClientIP), gs.B(nil)}, e[1].Items[3:6], "own event")
			break
		}
		others = append(others, e)
	}
	p.Lobby = c
	return others
}

// NATLookup runs the native SYN/token/probe flow from p's sockets and
// returns the endpoint the NAT service reported, or ok=false when it sent
// no address reply.
func (r *Harness) NATLookup(p *Player) (netip.AddrPort, bool) {
	t := r.T
	t.Helper()
	info := r.H.RT.Info
	finish := func(packet []byte) []byte {
		out, err := srp.FinishDatagram(packet)
		require.NoError(t, err)
		return out
	}
	syn := srp.Window{10, 0x1234, 0, 536}.Append(srp.Header{Size: 8, Flags: srp.IDENT | srp.SYN}.Append(nil))
	SendUDP(t, p.Control, finish(syn), r.NAT)
	RecvUDP(t, p.Control)
	// The retail lookup ends with the game version ("1.0"), not the SDK version.
	encoded, _ := gs.Encode([]gs.Value{gs.S("1"), gs.L(game.Strs("7", p.Name, info.Product, info.GameVersion)...)})
	payload, _ := gs.XOREncrypt(encoded)
	header, _ := gs.Header{Size: gs.HeaderSize + len(payload), Priority: 1, MessageType: 0xdd, Sender: 8, Receiver: 2}.Encode()
	frame := append(header, payload...)
	request := append(srp.Header{Signature: 0x1234, Size: uint16(len(frame)), Flags: srp.IDENT}.Append(nil), frame...)
	SendUDP(t, p.Control, finish(request), r.NAT)
	packet, _ := RecvUDP(t, p.Control)
	reply := natFields(t, packet)
	require.True(t, reply[0].Is("2") && reply[1].Items[0].Is("7"), "token reply %s", servicetest.Show(reply))
	word, err := strconv.ParseUint(reply[1].Items[1].Text, 10, 32)
	require.NoError(t, err)
	token := binary.BigEndian.AppendUint32(nil, uint32(word))
	SendUDP(t, p.Control, finish(srp.Header{Signature: 0x1234, Flags: srp.IDENT | srp.ACK, Segment: 0xffff, Ack: 1}.Append(nil)), r.NAT)
	SendUDP(t, p.Game, token, r.NAT)
	echoed, _ := RecvUDP(t, p.Game)
	require.Equal(t, token, echoed, "echo")
	packet, _, err = recvUDP(p.Control, 500*time.Millisecond)
	if err != nil {
		return netip.AddrPort{}, false
	}
	reply = natFields(t, packet)
	require.True(t, reply[0].Is("3") && reply[1].Items[0].Is("7"), "address reply %s", servicetest.Show(reply))
	address, err := strconv.ParseUint(reply[1].Items[1].Text, 10, 32)
	require.NoError(t, err, "address reply %s", servicetest.Show(reply))
	port, err := strconv.ParseUint(reply[1].Items[2].Text, 10, 16)
	require.NoError(t, err, "address reply %s", servicetest.Show(reply))
	// CNatService keeps the host-order word (+0x98) and the port (+0x9c).
	var octets [4]byte
	binary.BigEndian.PutUint32(octets[:], uint32(address))
	p.NATEndpoint = netip.AddrPortFrom(netip.AddrFrom4(octets), uint16(port))
	SendUDP(t, p.Control, finish(srp.Header{Signature: 0x1234, Flags: srp.IDENT | srp.FIN, Segment: 1, Ack: 2}.Append(nil)), r.NAT)
	return p.NATEndpoint, true
}

func natFields(t *testing.T, packet []byte) []gs.Value {
	t.Helper()
	h, err := gs.DecodeHeader(packet[srp.HeaderSize : srp.HeaderSize+gs.HeaderSize])
	require.NoError(t, err)
	plain, err := gs.XORDecrypt(packet[srp.HeaderSize+gs.HeaderSize : srp.HeaderSize+h.Size])
	require.NoError(t, err)
	fields, err := gs.Decode(plain)
	require.NoError(t, err)
	return fields
}

// Publish sends operation 42 with p's NAT endpoint, as 0x00528cb0 does on
// seeing its own member event, and expects the success.
func (r *Harness) Publish(p *Player) {
	t := r.T
	t.Helper()
	p.Info = PlayerInfo(p.NATEndpoint)
	p.Lobby.Send(0xd1, gs.S("42"), gs.L(gs.B(p.Info)))
	p.Lobby.Expect(0xd1, OK("42")...)
}

// Relayed signs name in, proves its game socket through NAT at sign-in (the
// retail order, before the lobby login and the parent join), joins lobby and
// publishes the endpoint it was given. Players already in the lobby receive
// its event.
func (r *Harness) Relayed(name, lobby string) *Player {
	t := r.T
	t.Helper()
	p := r.SignIn(name)
	endpoint, ok := r.NATLookup(p)
	require.True(t, ok, "no NAT address reply")
	require.Equal(t, ClientIP, endpoint.Addr().String(), "NAT address: the client's own")
	require.Contains(t, r.Ports, int(endpoint.Port()), "NAT port")
	require.NotEqual(t, Port(p.Game), int(endpoint.Port()), "NAT port")
	r.EnterLobby(p, lobby)
	r.Publish(p)
	return p
}

// Direct is Relayed in adaptive mode: NAT reports the observed game
// endpoint (the relay keeps a lease in reserve) and p publishes it.
func (r *Harness) Direct(name, lobby string) *Player {
	t := r.T
	t.Helper()
	p := r.SignIn(name)
	endpoint, ok := r.NATLookup(p)
	require.True(t, ok, "no NAT address reply")
	require.Equal(t, Loopback(Port(p.Game)), endpoint, "NAT reply: the observed endpoint")
	r.EnterLobby(p, lobby)
	r.Publish(p)
	return p
}

// RelayPort is p's relay lease port.
func (p *Player) RelayPort() int { return int(p.NATEndpoint.Port()) }

// RelayEndpoint is p's relay address and lease port, as other players see it.
func (p *Player) RelayEndpoint() netip.AddrPort {
	return netip.AddrPortFrom(netip.MustParseAddr(RelayAddress), uint16(p.RelayPort()))
}
