// Package hostchanneltest holds the host-channel tests' fixtures: a fake
// lobby registry with the old rooms.Registry semantics, an XIII-style codec
// and SRP/GS packet builders. It does not import the hostchannel package,
// so the package's own tests can use it too.
package hostchanneltest

import (
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net/netip"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/game"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/srp"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/service/lobby"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

// XIIIInfo is the XIII title the fixtures model.
var XIIIInfo = game.Info{Slug: "xiii", Product: "XIIIPS2US", DisplayName: "XIII", GameVersion: "1.0",
	SDKVersion: "XIIIPS21.0", DefaultPorts: [3]int{30000, 30001, 30002}}

// HostPeer is the room owner's UDP endpoint.
var HostPeer = netip.MustParseAddrPort("192.0.2.2:1024")

// Quiet is a logger that discards everything.
func Quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// Hdr encodes an SRP header.
func Hdr(h srp.Header) []byte { return h.Append(nil) }

// SYN is a client SYN with XIII's window.
func SYN(segment uint16) []byte {
	return srp.Window{10, 0x1234, 0, 536}.Append(Hdr(srp.Header{Size: 8, Flags: srp.IDENT | srp.SYN, Segment: segment}))
}

// Rooms is the part of the lobby registry the host channel uses, with the
// old rooms.Registry semantics. Guarded by Runtime.Mu.
type Rooms struct {
	rt     *service.Runtime
	rooms  map[int]*lobby.Room
	nextID int
}

// NewRooms creates an empty registry on rt.
func NewRooms(rt *service.Runtime) *Rooms {
	return &Rooms{rt: rt, rooms: map[int]*lobby.Room{}, nextID: 1}
}

// Register records a pending room, as a launcher registration would.
func (f *Rooms) Register(owner, peerIP string, spec lobby.RoomSpec) *lobby.Room {
	room := &lobby.Room{RoomSpec: spec, ID: f.nextID, Owner: storage.Fold(owner), OwnerName: owner, PeerIP: peerIP,
		PendingUntil: f.rt.Now().Add(lobby.PendingRoomDuration), Members: map[lobby.Member]struct{}{},
		MemberInfo: map[lobby.Member][]byte{}, HostConnections: map[any]struct{}{}}
	f.nextID++
	f.rooms[room.ID] = room
	return room
}

func (f *Rooms) Activate(id int, owner, peerIP string) *lobby.Room {
	f.ExpirePending()
	room := f.rooms[id]
	if room == nil || room.Dedicated || room.Owner != owner || room.PeerIP != peerIP {
		return nil
	}
	room.Active = true
	return room
}

func (f *Rooms) Remove(id int, owner, peerIP string) {
	room := f.rooms[id]
	if room == nil || room.Owner != owner || room.PeerIP != peerIP {
		return
	}
	delete(f.rooms, id)
	room.Active = false
	room.HostConnections = map[any]struct{}{}
	service.Publish(f.rt, lobby.RoomRemoved, room)
}

func (f *Rooms) ActiveRoom(id int) *lobby.Room {
	if room := f.rooms[id]; room != nil && room.Active {
		return room
	}
	return nil
}

func (f *Rooms) ExpirePending() {
	now := f.rt.Now()
	for id, room := range f.rooms {
		if !room.Active && !room.PendingUntil.After(now) {
			delete(f.rooms, id)
		}
	}
}

// ActiveCount is the number of active rooms.
func (f *Rooms) ActiveCount() int {
	n := 0
	for _, room := range f.rooms {
		if room.Active {
			n++
		}
	}
	return n
}

// XIIICodec copies the XIII host-channel hooks from the Python service's
// games/xiii.py (the real codec lives with the title).
type XIIICodec struct{}

func (XIIICodec) PlayerPort(info []byte) (int, error) {
	if len(info) != 4 {
		return 0, errors.New("XIII player info requires one four-byte port")
	}
	port := binary.LittleEndian.Uint32(info)
	if port < 1 || port > 65535 {
		return 0, errors.New("invalid XIII player-info port")
	}
	return int(port), nil
}

func (XIIICodec) MemberEvents(room *lobby.Room, username, ip string, info []byte, isNew bool) ([][]gs.Value, error) {
	var events [][]gs.Value
	if isNew {
		events = append(events, []gs.Value{gs.S("50"), gs.L(gs.S(username), gs.S("0"), gs.S(strconv.Itoa(room.ID)),
			gs.S(ip), gs.S(""), gs.B(nil), gs.S("0"))})
	}
	return append(events, []gs.Value{gs.S("66"), gs.L(gs.S(username), gs.B(info))}), nil
}

func (XIIICodec) MemberLeft(username string) ([]gs.Value, error) {
	return []gs.Value{gs.S("51"), gs.L(gs.S(username))}, nil
}

func (XIIICodec) HostOperation(room *lobby.Room, fields []gs.Value) ([]gs.Value, error) {
	id := strconv.Itoa(room.ID)
	if !room.Active || len(fields) != 2 || !fields[0].IsString() || !fields[1].IsList() {
		return nil, nil
	}
	subtype, values := fields[0].Text, fields[1].Items
	if len(values) == 0 || !values[0].Is(id) {
		return nil, nil
	}
	switch {
	case subtype == "17" && len(values) == 2 && values[1].IsString():
		if !isDecimal(values[1].Text) {
			return nil, nil
		}
	case subtype == "45" && len(values) == 1:
	case subtype == "31" && len(values) == 3 && values[1].Is("1024") && values[2].IsBinary() &&
		len(values[2].Bytes) <= 16384:
		room.AdditionalInfo = values[2].Bytes
	default:
		return nil, nil
	}
	return []gs.Value{gs.S(subtype), gs.L(gs.S(id))}, nil
}

func isDecimal(text string) bool {
	if text == "" {
		return false
	}
	for _, c := range text {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// XIIISpec is an XIII room registration from 192.0.2.2 with info.
func XIIISpec(info string) lobby.RoomSpec {
	return lobby.RoomSpec{Name: "Example", Product: XIIIInfo.Product, GroupType: "6", ParentID: "1", Flags: "8208",
		MaxPlayers: "16", MaxSpectators: "0", Info: []byte(info), AdditionalInfo: nil, GamePort: "7777",
		GameVersion: "1.0", SDKVersion: "XIIIPS21.0", LocalIP: "192.0.2.2"}
}

// Request is a reliable SRP segment carrying one XOR-encoded GS message
// from the host (module 4) to the server (module 2).
func Request(segment uint16, messageType int, payload []gs.Value) []byte {
	encoded, _ := gs.Encode(payload)
	encrypted, _ := gs.XOREncrypt(encoded)
	gsHeader, _ := gs.Header{Size: gs.HeaderSize + len(encrypted), Priority: 1, MessageType: messageType,
		Sender: 4, Receiver: 2}.Encode()
	frame := append(gsHeader, encrypted...)
	return append(Hdr(srp.Header{Size: uint16(len(frame)), Flags: srp.IDENT, Segment: segment}), frame...)
}

// Response decodes the GS message in a server datagram.
func Response(t testing.TB, packet []byte) (gs.Header, []gs.Value) {
	t.Helper()
	h, err := gs.DecodeHeader(packet[srp.HeaderSize : srp.HeaderSize+gs.HeaderSize])
	require.NoError(t, err)
	plain, err := gs.XORDecrypt(packet[srp.HeaderSize+gs.HeaderSize : srp.HeaderSize+h.Size])
	require.NoError(t, err)
	fields, err := gs.Decode(plain)
	require.NoError(t, err)
	return h, fields
}
