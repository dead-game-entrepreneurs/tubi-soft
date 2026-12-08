package srp

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func hdr(h Header) []byte { return h.Append(nil) }

func TestOutboundDatagramsKeepChecksumLoadsAlignedWithoutDeliveringPaddingAsData(t *testing.T) {
	for _, seed := range []uint16{0, 0x80, 0x8080, 0xffff} {
		for length := 1; length < 18; length++ {
			payload := make([]byte, length)
			for i := range payload {
				payload[i] = byte(i)
			}
			original := append(hdr(Header{seed, 0x1234, uint16(length), IDENT | ACK, 1, 0}), payload...)
			packet, err := FinishDatagram(original)
			if err != nil {
				t.Fatal(err)
			}
			if len(packet)%2 != 0 || !bytes.Equal(packet[2:HeaderSize], original[2:HeaderSize]) {
				t.Fatalf("seed %d length %d: %x", seed, length, packet)
			}
			declared, _ := ParseHeader(packet)
			if !bytes.Equal(packet[HeaderSize:HeaderSize+int(declared.Size)], payload) {
				t.Fatalf("payload %x", packet)
			}
			padding := packet[HeaderSize+int(declared.Size):]
			if want := length & 1; len(padding) != want || want == 1 && padding[0] != 0 {
				t.Fatalf("padding %x", padding)
			}
			reseeded := append(binary.LittleEndian.AppendUint16(nil, seed), packet[2:]...)
			if declared.Checksum != Checksum(reseeded) {
				t.Fatalf("checksum %04x", declared.Checksum)
			}
		}
	}
	if _, err := FinishDatagram([]byte("short")); err == nil {
		t.Fatal("short datagram finished")
	}
}

func TestChecksumMatchesSignedByteAnd32BitFoldingInClient(t *testing.T) {
	// MIPS lb at 0x01d520d8 sign-extends the odd leading byte; addu then srl
	// implement 32-bit wrap and unsigned folding.
	for _, c := range []struct {
		data []byte
		want uint16
	}{{[]byte{0x80, 0, 1}, 0xff7f}, {[]byte{0x80}, 0x007f}, {[]byte{0x7f, 0, 1}, 0xfe80}, {nil, 0xffff}} {
		if got := Checksum(c.data); got != c.want {
			t.Errorf("Checksum(%x) = %04x, want %04x", c.data, got, c.want)
		}
	}
}

func syn(segment uint16) []byte {
	return Window{10, 0x1234, 0, 536}.Append(hdr(Header{0, 0, 8, IDENT | SYN, segment, 0}))
}

func TestCandidateSynReplyHasExpectedWindowAndChecksum(t *testing.T) {
	reply, err := SynReply(syn(7))
	if err != nil {
		t.Fatal(err)
	}
	h, _ := ParseHeader(reply)
	if h.Signature != 0x1234 || h.Size != 8 || h.Flags != IDENT|SYN|ACK || h.Segment != 0 || h.Ack != 7 {
		t.Fatalf("header %+v", h)
	}
	if w, _ := ParseWindow(reply); w != (Window{10, 2, 0, 536}) {
		t.Fatalf("window %v", w)
	}
	if h.Checksum == 0 || Checksum(reply) != 0 {
		t.Fatalf("checksum %04x", h.Checksum)
	}
}

func TestRejectsTruncatedAndNonSynPackets(t *testing.T) {
	if _, err := SynReply([]byte("short")); err == nil {
		t.Fatal("short SYN accepted")
	}
	packet := Window{}.Append(hdr(Header{0, 0, 8, IDENT | ACK, 0, 0}))
	if _, err := SynReply(packet); err == nil {
		t.Fatal("non-SYN accepted")
	}
}
