// Package classify recognizes Tubisoft's own traffic for a router or capture
// tool that shares ports with other games. docs/ports.md ("Telling Tubisoft's
// traffic apart") lists what each kind looks like on the wire.
//
// Two kinds can be recognized from their bytes: the first frame of a GS
// control stream (GSControl) and a reliable-UDP host-channel or NAT discovery
// datagram (HostChannel). Relayed gameplay is the game's own peer protocol,
// opaque to Tubisoft, and must be routed by port.
//
// The checks are deliberately strict: they accept what Tubisoft and the
// clients it serves are known to send, and reject other protocols even at the
// cost of missing unusual but valid traffic.
package classify

import (
	"encoding/binary"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/srp"
)

const (
	// maxControlFrame is the per-frame limit of the control listeners
	// (service.MaxFrame), which every supported title stays within.
	maxControlFrame = 65535
	// maxDatagram matches the host-channel and NAT receive limits.
	maxDatagram = 2048

	propertyXOR      = 0
	propertyBlowfish = 2

	// blowfishTrailer is the little-endian plaintext length after the
	// encrypted blocks (gs.EncryptPayload).
	blowfishTrailer = 2

	knownFlags = srp.IDENT | srp.SYN | srp.ACK | srp.FIN
	// noSequence fills a segment or ACK field that carries no number, as in a
	// bare ACK's segment or an unsolicited notification's ACK.
	noSequence = 0xffff
)

// GSControl reports whether the first bytes of a TCP stream look like a GS
// control frame. It needs at least the six-byte header; when prefix holds the
// whole first frame, an XOR body must also decode as a GS data list and a
// Blowfish body's length trailer must match its blocks.
func GSControl(prefix []byte) bool {
	if len(prefix) < gs.HeaderSize {
		return false
	}
	h, ok := header(prefix)
	if !ok {
		return false
	}
	if len(prefix) < h.Size {
		return true
	}
	return body(h, prefix[gs.HeaderSize:h.Size])
}

// HostChannel reports whether datagram is a well-formed reliable-UDP datagram
// as the host channel and NAT discovery exchange it: a 12-byte header with
// the IDENT flags and no unknown flags, segment and ACK numbers inside the
// sequence space, a size that fits the datagram, a SYN with exactly its
// window, and a data payload made of whole GS frames.
//
// The checksum is not verified: it covers the session's negotiated seed in
// place of the checksum field, so without the seed any checksum value is
// consistent with some seed. HostChannelWithSeed adds that check for a caller
// that tracks sessions.
func HostChannel(datagram []byte) bool {
	if len(datagram) < srp.HeaderSize || len(datagram) > maxDatagram {
		return false
	}
	h, err := srp.ParseHeader(datagram)
	if err != nil || h.Flags&srp.IDENT != srp.IDENT || h.Flags&^knownFlags != 0 ||
		!sequence(h.Segment) || !sequence(h.Ack) || int(h.Size) > len(datagram)-srp.HeaderSize {
		return false
	}
	if h.Flags&srp.SYN != 0 {
		// srp.SynReply serves only this layout.
		return h.Size == srp.WindowSize && len(datagram) == srp.HeaderSize+srp.WindowSize
	}
	return frames(datagram[srp.HeaderSize : srp.HeaderSize+int(h.Size)])
}

// HostChannelWithSeed reports whether datagram passes HostChannel and its
// checksum verifies with seed, the value the sender put in the checksum field
// before checksumming (srp.Build). The checksum covers the whole datagram,
// including any padding after the declared payload.
func HostChannelWithSeed(datagram []byte, seed uint16) bool {
	if !HostChannel(datagram) {
		return false
	}
	seeded := make([]byte, len(datagram))
	copy(seeded, datagram)
	binary.LittleEndian.PutUint16(seeded, seed)
	return srp.Checksum(seeded) == binary.LittleEndian.Uint16(datagram)
}

// header decodes and vets the GS header at the start of b.
func header(b []byte) (gs.Header, bool) {
	h, err := gs.DecodeHeader(b[:gs.HeaderSize])
	if err != nil || h.Size > maxControlFrame || h.Sender == 0 || h.Receiver == 0 || h.Sender == h.Receiver {
		return gs.Header{}, false
	}
	switch h.Property {
	case propertyXOR:
		return h, true
	case propertyBlowfish:
		n := h.Size - gs.HeaderSize - blowfishTrailer
		return h, n >= 0 && n%8 == 0
	}
	return gs.Header{}, false
}

// body vets a complete frame body against its header's property.
func body(h gs.Header, b []byte) bool {
	if h.Property == propertyBlowfish {
		size := int(binary.LittleEndian.Uint16(b[len(b)-blowfishTrailer:]))
		return len(b)-blowfishTrailer == (size+7)/8*8
	}
	plain, err := gs.XORDecrypt(b)
	if err != nil {
		return false
	}
	_, err = gs.Decode(plain)
	return err == nil
}

// frames reports whether b is a sequence of whole, valid GS frames. Empty b
// is an ACK, FIN or keepalive segment.
func frames(b []byte) bool {
	for len(b) > 0 {
		if len(b) < gs.HeaderSize {
			return false
		}
		h, ok := header(b)
		if !ok || h.Size > len(b) || !body(h, b[gs.HeaderSize:h.Size]) {
			return false
		}
		b = b[h.Size:]
	}
	return true
}

func sequence(n uint16) bool { return n < srp.SequenceModulus || n == noSequence }
