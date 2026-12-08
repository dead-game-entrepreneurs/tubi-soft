package classify_test

import (
	"encoding/binary"
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/classify"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/srp"
)

func header(t testing.TB, h gs.Header) []byte {
	t.Helper()
	b, err := h.Encode()
	require.NoError(t, err)
	return b
}

func xorFrame(t testing.TB, request gs.Header, fields ...gs.Value) []byte {
	t.Helper()
	frame, err := gs.MakeFrame(request, fields)
	require.NoError(t, err)
	return frame
}

func blowfishFrame(t testing.TB, h gs.Header, fields ...gs.Value) []byte {
	t.Helper()
	plain, err := gs.Encode(fields)
	require.NoError(t, err)
	body, err := gs.EncryptPayload([]byte("session-key"), plain)
	require.NoError(t, err)
	h.Size, h.Property = gs.HeaderSize+len(body), 2
	return append(header(t, h), body...)
}

var keyExchange = gs.Header{Size: gs.HeaderSize, Priority: 3, MessageType: 0xdb, Sender: 1, Receiver: 2}

func TestGSControlAcceptsFramesFromTheEncoders(t *testing.T) {
	login := xorFrame(t, gs.Header{Priority: 1, MessageType: 0x66, Sender: 2, Receiver: 8},
		gs.S("User"), gs.S("password"), gs.L(gs.S("1"), gs.B([]byte{1, 2, 3})))
	encrypted := blowfishFrame(t, gs.Header{Priority: 1, MessageType: 0xd1, Sender: 1, Receiver: 4},
		gs.S("55"), gs.L(gs.S("12")))
	for name, prefix := range map[string][]byte{
		"empty XOR frame":         xorFrame(t, keyExchange),
		"XOR frame":               login,
		"XOR frame and more data": append(append([]byte{}, login...), 0xde, 0xad),
		"truncated XOR frame":     login[:len(login)-3],
		"header only":             header(t, gs.Header{Size: 300, Priority: 1, MessageType: 0xdd, Sender: 8, Receiver: 2}),
		"maximum frame header":    header(t, gs.Header{Size: 65535, MessageType: 1, Sender: 1, Receiver: 2}),
		"Blowfish frame":          encrypted,
		"Blowfish header only":    encrypted[:gs.HeaderSize],
	} {
		assert.True(t, classify.GSControl(prefix), "%s: % x", name, prefix)
	}
}

func TestGSControlRejectsOtherProtocolsAndBadHeaders(t *testing.T) {
	login := xorFrame(t, keyExchange, gs.S("1"))
	badBody, err := gs.XOREncrypt([]byte("]"))
	require.NoError(t, err)
	encrypted := blowfishFrame(t, keyExchange, gs.S("1"))
	brokenTrailer := append([]byte{}, encrypted...)
	brokenTrailer[len(brokenTrailer)-2] = 0x7f

	for name, prefix := range map[string][]byte{
		"GSConnect HTTP":   []byte("GET /gsinit.php?dp=XIIIPS2US HTTP/1.1\r\nHOST: gsconnect.ubisoft.com\r\n\r\n"),
		"HTTP POST":        []byte("POST / HTTP/1.1\r\n"),
		"TLS ClientHello":  {0x16, 0x03, 0x01, 0x02, 0x00, 0x01, 0x00, 0x01, 0xfc, 0x03, 0x03},
		"SSLv2 hello":      {0x80, 0x2e, 0x01, 0x00, 0x02, 0x00},
		"IRC NICK":         []byte("NICK player\r\nUSER player 0 * :player\r\n"),
		"IRC PASS":         []byte("PASS secret\r\n"),
		"DemonWare":        {0x2c, 0x00, 0x00, 0x00, 0x01, 0x8a, 0x13, 0x77},
		"DemonWare 256":    {0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x05},
		"EA FESL":          append([]byte("fsys\xc0\x00\x00\x01\x00\x00\x00\x30"), "TXN=Hello\n"...),
		"EA FESL plain":    append([]byte("acct\x00\x00\x00\x00\x00\x00\x00\x30"), "TXN=Login\n"...),
		"EA TheaterTCP":    append([]byte("CONN\x40\x00\x00\x00\x00\x00\x00\x40"), "PROT=2\n"...),
		"EA theater USER":  append([]byte("USER\x40\x00\x00\x00\x00\x00\x00\x40"), "MAC=$0\n"...),
		"five bytes":       login[:gs.HeaderSize-1],
		"empty":            nil,
		"size under six":   {0x00, 0x00, 0x05, 0x01, 0x01, 0x12},
		"size over 65535":  {0x01, 0x00, 0x00, 0x01, 0x01, 0x12},
		"property 1":       header(t, gs.Header{Size: 40, Property: 1, Priority: 1, MessageType: 0x10, Sender: 1, Receiver: 2}),
		"property 3":       header(t, gs.Header{Size: 40, Property: 3, Priority: 1, MessageType: 0x10, Sender: 1, Receiver: 2}),
		"sender zero":      header(t, gs.Header{Size: 40, Priority: 1, MessageType: 0x10, Sender: 0, Receiver: 2}),
		"receiver zero":    header(t, gs.Header{Size: 40, Priority: 1, MessageType: 0x10, Sender: 1, Receiver: 0}),
		"self-addressed":   header(t, gs.Header{Size: 40, Priority: 1, MessageType: 0x10, Sender: 2, Receiver: 2}),
		"Blowfish size":    header(t, gs.Header{Size: 41, Property: 2, Priority: 1, MessageType: 0x10, Sender: 1, Receiver: 2}),
		"Blowfish trailer": brokenTrailer,
		"XOR body garbage": append(header(t, gs.Header{Size: gs.HeaderSize + len(badBody), MessageType: 1, Sender: 1, Receiver: 2}), badBody...),
		"XOR body random":  append(header(t, gs.Header{Size: gs.HeaderSize + 4, MessageType: 1, Sender: 1, Receiver: 2}), 0x01, 0x02, 0x03, 0x04),
	} {
		assert.False(t, classify.GSControl(prefix), "%s: % x", name, prefix)
	}
}

func TestGSControlRejectsRandomText(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for range 10_000 {
		line := make([]byte, 6+r.IntN(80))
		for i := range line {
			line[i] = byte(0x20 + r.IntN(0x5f))
		}
		require.False(t, classify.GSControl(line), "%q", line)
	}
}

// A header-only prefix carries about ten bits of evidence (a zero first byte,
// the property and the nibbles), so random binary passes about once in 1,000
// tries. Routers should give GS control its own ports, or pass the whole first
// frame (which GSControl then decodes) when the competing protocol is binary.
func TestGSControlRandomBinaryRateIsLow(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4))
	const tries = 100_000
	accepted := 0
	for range tries {
		prefix := make([]byte, 6+r.IntN(64))
		for i := range prefix {
			prefix[i] = byte(r.Uint32())
		}
		if classify.GSControl(prefix) {
			accepted++
		}
	}
	t.Logf("accepted %d of %d random binary prefixes", accepted, tries)
	assert.Less(t, accepted, tries/300, "accepted %d of %d", accepted, tries)
}

func synWindow(signature, seed uint16) srp.Window { return srp.Window{10, signature, seed, 536} }

func clientSyn(segment, seed uint16) []byte {
	return synWindow(0x1234, seed).Append(srp.Header{Size: srp.WindowSize, Flags: srp.IDENT | srp.SYN, Segment: segment}.Append(nil))
}

func gsRequest(t testing.TB) []byte {
	t.Helper()
	return xorFrame(t, gs.Header{Priority: 1, MessageType: 0xd2, Sender: 4, Receiver: 1}, gs.S("User"), gs.S("17"))
}

func TestHostChannelAcceptsDatagramsFromTheEncoders(t *testing.T) {
	const seed = 0x8080
	syn := clientSyn(7, seed)
	synAck, err := srp.SynReply(syn)
	require.NoError(t, err)
	frame := gsRequest(t)
	reply := xorFrame(t, gs.Header{Priority: 1, MessageType: 0x26, Sender: 1, Receiver: 4}, gs.S("210"), gs.L(gs.S("1"), gs.S("17")))
	notice := xorFrame(t, gs.Header{Priority: 1, MessageType: 0xd1, Sender: 4, Receiver: 2}, gs.S("55"))
	clientData := append(srp.Header{Size: uint16(len(frame)), Flags: srp.IDENT, Segment: 1}.Append(nil), frame...)

	built := map[string][]byte{
		"SYN reply":         synAck,
		"data reply":        srp.Build(srp.Header{Checksum: seed, Signature: 0x1234, Size: uint16(len(reply)), Flags: srp.IDENT | srp.ACK, Segment: 1, Ack: 1}, reply),
		"odd-length data":   srp.Build(srp.Header{Checksum: seed, Signature: 0x1234, Size: uint16(len(frame)), Flags: srp.IDENT | srp.ACK, Segment: 19, Ack: 0}, frame),
		"notifications":     srp.Build(srp.Header{Checksum: seed, Signature: 0x1234, Size: uint16(len(notice) * 2), Flags: srp.IDENT, Segment: 2, Ack: 0xffff}, append(append([]byte{}, notice...), notice...)),
		"ACK":               srp.Build(srp.Header{Checksum: seed, Signature: 0x1234, Flags: srp.IDENT | srp.ACK, Segment: 0xffff, Ack: 3}, nil),
		"empty segment ACK": srp.Build(srp.Header{Checksum: seed, Signature: 0x1234, Flags: srp.IDENT | srp.ACK, Segment: 0xffff, Ack: 19}, nil),
		"FIN":               srp.Build(srp.Header{Checksum: seed, Signature: 0x1234, Flags: srp.IDENT | srp.FIN, Segment: 1, Ack: 2}, nil),
	}
	for name, datagram := range built {
		assert.True(t, classify.HostChannel(datagram), "%s: % x", name, datagram)
		assert.True(t, classify.HostChannelWithSeed(datagram, seed), "%s: % x", name, datagram)
		assert.False(t, classify.HostChannelWithSeed(datagram, seed+1), "%s verified with the wrong seed", name)
	}

	// Client datagrams as the service tests send them: unchecksummed, and the
	// host login padded to 548 bytes.
	for name, datagram := range map[string][]byte{
		"client SYN":         syn,
		"finished SYN":       srp.Build(srp.Header{Checksum: seed, Size: srp.WindowSize, Flags: srp.IDENT | srp.SYN}, synWindow(0x1234, seed).Append(nil)),
		"client data":        clientData,
		"padded host login":  append(clientData, make([]byte, 548-len(clientData))...),
		"client ACK":         srp.Header{Signature: 0x1234, Flags: srp.IDENT | srp.ACK, Segment: 0xffff, Ack: 1}.Append(nil),
		"client FIN":         srp.Header{Signature: 0x1234, Flags: srp.IDENT | srp.FIN, Segment: 1}.Append(nil),
		"client empty probe": srp.Header{Flags: srp.IDENT, Segment: 4}.Append(nil),
	} {
		assert.True(t, classify.HostChannel(datagram), "%s: % x", name, datagram)
	}
}

func TestHostChannelRejectsMalformedSRP(t *testing.T) {
	frame := gsRequest(t)
	data := func(h srp.Header, body []byte) []byte {
		h.Signature, h.Flags = 0x1234, h.Flags|srp.IDENT
		return srp.Build(h, body)
	}
	long := data(srp.Header{Size: uint16(len(frame))}, frame)
	long = append(long, make([]byte, 2049-len(long))...)
	for name, datagram := range map[string][]byte{
		"empty":                  nil,
		"short":                  clientSyn(0, 0)[:srp.HeaderSize-1],
		"over 2048 bytes":        long,
		"SYN without IDENT":      srp.Window{}.Append(srp.Header{Size: 8, Flags: srp.SYN}.Append(nil)),
		"partial IDENT":          srp.Header{Flags: 0x3000 | srp.ACK, Segment: 0xffff}.Append(nil),
		"unknown flag":           srp.Header{Flags: srp.IDENT | 0x0100, Segment: 1}.Append(nil),
		"padded SYN":             append(clientSyn(0, 0), 0),
		"SYN without window":     srp.Header{Flags: srp.IDENT | srp.SYN}.Append(nil),
		"SYN size 1":             srp.Window{}.Append(srp.Header{Size: 1, Flags: srp.IDENT | srp.SYN}.Append(nil)),
		"size past the end":      data(srp.Header{Size: uint16(len(frame) + 2), Segment: 1}, frame),
		"segment 20":             data(srp.Header{Segment: srp.SequenceModulus, Ack: 0xffff}, nil),
		"ACK 0x8000":             data(srp.Header{Flags: srp.ACK, Segment: 0xffff, Ack: 0x8000}, nil),
		"payload not GS":         data(srp.Header{Size: 8, Segment: 1}, []byte("not a GS")),
		"payload under a header": data(srp.Header{Size: 4, Segment: 1}, frame[:4]),
		"truncated GS frame":     data(srp.Header{Size: uint16(len(frame) - 1), Segment: 1}, frame[:len(frame)-1]),
		"GS frame and junk":      data(srp.Header{Size: uint16(len(frame) + 3), Segment: 1}, append(append([]byte{}, frame...), 1, 2, 3)),
	} {
		assert.False(t, classify.HostChannel(datagram), "%s: % x", name, datagram)
	}
}

// Payloads of the other protocols game-udp-router detects on shared ports.
func otherUDP(t testing.TB) map[string][]byte {
	outrun := make([]byte, 32)
	copy(outrun, "AOR1")
	binary.LittleEndian.PutUint32(outrun[4:], 1)
	outrunData := append(append([]byte{}, outrun...), 1, 2, 3)
	binary.LittleEndian.PutUint32(outrunData[4:], 2)
	binary.LittleEndian.PutUint32(outrunData[28:], 3)
	demonware := make([]byte, 29)
	demonware[0], demonware[1] = 0x0a, 2
	ue2 := make([]byte, 96)
	r := rand.New(rand.NewPCG(5, 6))
	for i := range ue2 {
		ue2[i] = byte(r.Uint32())
	}
	ue2[len(ue2)-1] |= 0x80
	return map[string][]byte{
		"NASCAR 0x10":          {0x10},
		"NASCAR opener 0x11":   {0x11},
		"OutRun hello":         outrun,
		"OutRun data":          outrunData,
		"DemonWare 0x1e v2":    {0x1e, 2, 0},
		"DemonWare 0x1e v1":    {0x1e, 0, 1, 0},
		"DemonWare 0x14 v2":    {0x14, 2, 0, 1},
		"DemonWare 0x14 v1":    {0x14, 0, 1, 0, 2, 0, 0, 0},
		"DemonWare 0x0a":       demonware,
		"proto mangle":         []byte("sourceIP=203.0.113.7\nsourcePort=7777\ntag=0123456789abcdef01234567\n"),
		"proto mangle tag":     []byte("tag=0123456789abcdef01234567\n"),
		"UE2 bunch":            ue2,
		"UE2 HELLO-ish":        append([]byte{0x01, 0x40, 0x88, 0x02}, "HELLO MINVER=2110 VER=2226 PKFVER=1\x00\x80"...),
		"GS frame without SRP": gsRequest(t),
	}
}

func TestHostChannelRejectsOtherUDPProtocols(t *testing.T) {
	for name, payload := range otherUDP(t) {
		assert.False(t, classify.HostChannel(payload), "%s: % x", name, payload)
		assert.False(t, classify.HostChannelWithSeed(payload, 0), "%s: % x", name, payload)
	}
}

func TestHostChannelRejectsRandomDatagrams(t *testing.T) {
	r := rand.New(rand.NewPCG(7, 8))
	for range 100_000 {
		datagram := make([]byte, r.IntN(600))
		for i := range datagram {
			datagram[i] = byte(r.Uint32())
		}
		require.False(t, classify.HostChannel(datagram), "% x", datagram)
	}
}

func FuzzHostChannel(f *testing.F) {
	syn := clientSyn(0, 0x8080)
	synAck, _ := srp.SynReply(syn)
	frame := gsRequest(f)
	f.Add(syn)
	f.Add(synAck)
	f.Add(srp.Build(srp.Header{Size: uint16(len(frame)), Flags: srp.IDENT | srp.ACK, Segment: 1}, frame))
	f.Add(srp.Build(srp.Header{Flags: srp.IDENT | srp.ACK, Segment: 0xffff, Ack: 1}, nil))
	for _, payload := range otherUDP(f) {
		f.Add(payload)
	}
	f.Fuzz(func(t *testing.T, datagram []byte) {
		if classify.HostChannelWithSeed(datagram, 0) && !classify.HostChannel(datagram) {
			t.Fatal("seeded check accepted what the stateless check rejected")
		}
	})
}
