// Package srp is the datagram layer of the GS reliable-UDP transport (the
// Python service's srp_probe.py), shared by the host channel
// (internal/service/hostchannel) and NAT discovery (internal/service/nat).
//
// The 12-byte header and SYN response are comparison-based candidates, not a
// verified implementation of XIII's complete reliable datagram transport.
// See https://github.com/michal-kapala/ubi-gs/blob/master/srp.py.
package srp

import (
	"encoding/binary"
	"errors"
)

const (
	// HeaderSize is the SRP header: checksum, signature, size, flags,
	// segment and ACK, each a little-endian uint16.
	HeaderSize = 12
	// WindowSize is the SYN body: four little-endian uint16 values.
	WindowSize = 8

	FIN   = 1
	SYN   = 2
	ACK   = 4
	IDENT = 0x3040

	// SequenceModulus: 0x01d52ee0 doubles the advertised ten-packet window.
	SequenceModulus = 20
)

// Header is a decoded SRP header.
type Header struct {
	Checksum, Signature, Size, Flags, Segment, Ack uint16
}

// ParseHeader decodes the first HeaderSize bytes of packet.
func ParseHeader(packet []byte) (Header, error) {
	if len(packet) < HeaderSize {
		return Header{}, errors.New("srp: datagram is shorter than its header")
	}
	u := func(i int) uint16 { return binary.LittleEndian.Uint16(packet[2*i:]) }
	return Header{u(0), u(1), u(2), u(3), u(4), u(5)}, nil
}

// Append appends the encoded header to b.
func (h Header) Append(b []byte) []byte {
	for _, v := range [6]uint16{h.Checksum, h.Signature, h.Size, h.Flags, h.Segment, h.Ack} {
		b = binary.LittleEndian.AppendUint16(b, v)
	}
	return b
}

// Window is a decoded SYN body.
type Window [4]uint16

// ParseWindow decodes the WindowSize bytes after the header.
func ParseWindow(packet []byte) (Window, error) {
	if len(packet) < HeaderSize+WindowSize {
		return Window{}, errors.New("srp: datagram has no window")
	}
	var w Window
	for i := range w {
		w[i] = binary.LittleEndian.Uint16(packet[HeaderSize+2*i:])
	}
	return w, nil
}

func (w Window) Append(b []byte) []byte {
	for _, v := range w {
		b = binary.LittleEndian.AppendUint16(b, v)
	}
	return b
}

// Checksum matches 0x01d520a0, including its signed first byte on odd
// packets.
func Checksum(packet []byte) uint16 {
	var total uint32
	start := len(packet) & 1
	if start == 1 {
		total = uint32(int32(int8(packet[0])))
	}
	for i := start; i < len(packet); i += 2 {
		if i+1 < len(packet) {
			total += uint32(binary.LittleEndian.Uint16(packet[i:]))
		} else {
			total += uint32(packet[i])
		}
	}
	total = total&0xffff + total>>16
	total += total >> 16
	return ^uint16(total)
}

// FinishDatagram pads outside the declared payload before checksumming for
// the PS2 EE, and returns a new slice.
//
// The retail checksum's odd-length branch advances its pointer by one, then
// executes LHU at 0x01d520f4. With an aligned receive buffer this is an
// unaligned load. The receiver copies only the header's declared data length
// (0x01d52dd0), so an external zero byte preserves the GS message.
func FinishDatagram(packet []byte) ([]byte, error) {
	if len(packet) < HeaderSize {
		return nil, errors.New("srp: datagram is shorter than its header")
	}
	out := make([]byte, len(packet), len(packet)+1)
	copy(out, packet)
	if len(out)&1 == 1 {
		out = append(out, 0)
	}
	binary.LittleEndian.PutUint16(out, Checksum(out))
	return out, nil
}

// Build returns a finished datagram with header h and body. h.Checksum
// carries the negotiated seed, which the checksum covers before replacing it.
func Build(h Header, body []byte) []byte {
	packet, _ := FinishDatagram(append(h.Append(make([]byte, 0, HeaderSize+len(body)+1)), body...))
	return packet
}

// SynReply answers a SYN with the candidate window.
func SynReply(packet []byte) ([]byte, error) {
	if len(packet) != HeaderSize+WindowSize {
		return nil, errors.New("srp: unsupported SYN size")
	}
	h, _ := ParseHeader(packet)
	if h.Size != WindowSize || h.Flags&(SYN|IDENT) != SYN|IDENT {
		return nil, errors.New("srp: not a supported SYN")
	}
	w, _ := ParseWindow(packet)
	senderSignature, seed := w[1], w[2]
	body := Window{10, 2, 0, 0x218}.Append(nil)
	return Build(Header{Checksum: seed, Signature: senderSignature, Size: uint16(len(body)),
		Flags: IDENT | SYN | ACK, Segment: 0, Ack: h.Segment}, body), nil
}
