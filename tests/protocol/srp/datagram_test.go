package srp_test

import (
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/srp"
)

func hdr(h srp.Header) []byte { return h.Append(nil) }

func TestOutboundDatagramsKeepChecksumLoadsAlignedWithoutDeliveringPaddingAsData(t *testing.T) {
	for _, seed := range []uint16{0, 0x80, 0x8080, 0xffff} {
		for length := 1; length < 18; length++ {
			payload := make([]byte, length)
			for i := range payload {
				payload[i] = byte(i)
			}
			original := append(hdr(srp.Header{Checksum: seed, Signature: 0x1234, Size: uint16(length), Flags: srp.IDENT | srp.ACK, Segment: 1}), payload...)
			packet, err := srp.FinishDatagram(original)
			require.NoError(t, err)
			require.Zero(t, len(packet)%2, "seed %d length %d: %x", seed, length, packet)
			require.Equal(t, original[2:srp.HeaderSize], packet[2:srp.HeaderSize], "seed %d length %d: %x", seed, length, packet)
			declared, _ := srp.ParseHeader(packet)
			require.Equal(t, payload, packet[srp.HeaderSize:srp.HeaderSize+int(declared.Size)], "payload %x", packet)
			padding := packet[srp.HeaderSize+int(declared.Size):]
			want := length & 1
			require.Len(t, padding, want, "padding %x", padding)
			if want == 1 {
				require.Zero(t, padding[0], "padding %x", padding)
			}
			reseeded := append(binary.LittleEndian.AppendUint16(nil, seed), packet[2:]...)
			require.Equal(t, srp.Checksum(reseeded), declared.Checksum, "checksum %04x", declared.Checksum)
		}
	}
	_, err := srp.FinishDatagram([]byte("short"))
	require.Error(t, err, "short datagram finished")
}

func TestChecksumMatchesSignedByteAnd32BitFoldingInClient(t *testing.T) {
	// MIPS lb at 0x01d520d8 sign-extends the odd leading byte; addu then srl
	// implement 32-bit wrap and unsigned folding.
	for _, c := range []struct {
		data []byte
		want uint16
	}{{[]byte{0x80, 0, 1}, 0xff7f}, {[]byte{0x80}, 0x007f}, {[]byte{0x7f, 0, 1}, 0xfe80}, {nil, 0xffff}} {
		// assert: every case is reported, as the original t.Errorf did.
		assert.Equal(t, c.want, srp.Checksum(c.data), "Checksum(%x)", c.data)
	}
}

func syn(segment uint16) []byte {
	return srp.Window{10, 0x1234, 0, 536}.Append(hdr(srp.Header{Size: 8, Flags: srp.IDENT | srp.SYN, Segment: segment}))
}

func TestCandidateSynReplyHasExpectedWindowAndChecksum(t *testing.T) {
	reply, err := srp.SynReply(syn(7))
	require.NoError(t, err)
	h, _ := srp.ParseHeader(reply)
	require.Equal(t, uint16(0x1234), h.Signature)
	require.Equal(t, uint16(8), h.Size)
	require.Equal(t, uint16(srp.IDENT|srp.SYN|srp.ACK), h.Flags)
	require.Equal(t, uint16(0), h.Segment)
	require.Equal(t, uint16(7), h.Ack)
	w, _ := srp.ParseWindow(reply)
	require.Equal(t, srp.Window{10, 2, 0, 536}, w)
	require.NotZero(t, h.Checksum)
	require.Equal(t, uint16(0), srp.Checksum(reply), "checksum %04x", h.Checksum)
}

func TestRejectsTruncatedAndNonSynPackets(t *testing.T) {
	_, err := srp.SynReply([]byte("short"))
	require.Error(t, err, "short SYN accepted")
	packet := srp.Window{}.Append(hdr(srp.Header{Size: 8, Flags: srp.IDENT | srp.ACK}))
	_, err = srp.SynReply(packet)
	require.Error(t, err, "non-SYN accepted")
}
