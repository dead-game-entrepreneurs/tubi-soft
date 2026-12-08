package gs_test

import (
	"bytes"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
)

func TestReadFrameRejectsOversizeBeforeBody(t *testing.T) {
	header, _ := gs.Header{Size: 70000, MessageType: 1}.Encode()
	r := io.MultiReader(bytes.NewReader(header), failingReader{})
	_, _, err := gs.ReadFrame(r, 65535)
	require.ErrorContains(t, err, "resource limit")
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("body must not be read") }

func TestReadFrameRoundTrip(t *testing.T) {
	request := gs.Header{Size: gs.HeaderSize, Priority: 3, MessageType: 0xdb, Sender: 1, Receiver: 2}
	frame, err := gs.MakeFrame(request, []gs.Value{gs.S("1"), gs.L(gs.S("1"), gs.B([]byte{1, 2, 3}))})
	require.NoError(t, err)
	header, body, err := gs.ReadFrame(bytes.NewReader(frame), 65535)
	require.NoError(t, err)
	require.Equal(t, 2, header.Sender)
	require.Equal(t, 1, header.Receiver)
	require.Equal(t, 3, header.Priority)
	require.Equal(t, len(frame), header.Size)
	plain, err := gs.XORDecrypt(body)
	require.NoError(t, err)
	values, err := gs.Decode(plain)
	require.NoError(t, err)
	require.Len(t, values, 2)
	require.True(t, values[0].Is("1"), "values %+v", values)
	require.True(t, values[1].Items[1].IsBinary(), "values %+v", values)
	_, _, err = gs.ReadFrame(bytes.NewReader(frame[:len(frame)-1]), 65535)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF, "truncated body")
}

func TestPayloadLimits(t *testing.T) {
	_, err := gs.Encode([]gs.Value{gs.B(make([]byte, gs.MaxPayload+1))})
	require.Error(t, err, "oversize binary accepted")
	_, err = gs.Encode([]gs.Value{gs.B(make([]byte, 65530)), gs.B(nil)})
	require.Error(t, err, "oversize list accepted")
	_, err = gs.Encode([]gs.Value{gs.B(make([]byte, 65530))})
	require.NoError(t, err, "65535-byte encoding rejected")
	_, err = gs.Decode(make([]byte, gs.MaxPayload+1))
	require.Error(t, err, "oversize decode accepted")
	exact := append([]byte{'b', 0, 0, 0xff, 0xfa}, make([]byte, 0xfffa)...)
	values, err := gs.Decode(exact)
	require.NoError(t, err, "65535-byte decode")
	require.Len(t, values[0].Bytes, 0xfffa)
	_, err = gs.XOREncrypt(make([]byte, gs.MaxPayload+1))
	require.Error(t, err, "oversize XOR accepted")
	_, err = gs.EncryptPayload(make([]byte, 16), make([]byte, gs.MaxPlaintext+1))
	require.Error(t, err, "oversize Blowfish payload accepted")
	_, err = gs.EncryptPayload(make([]byte, 3), nil)
	require.Error(t, err, "short Blowfish key accepted")
}

func TestXORMaximumRoundTrip(t *testing.T) {
	plain := make([]byte, gs.MaxPayload)
	rand.Read(plain)
	wire, err := gs.XOREncrypt(plain)
	require.NoError(t, err)
	back, err := gs.XORDecrypt(wire)
	require.NoError(t, err)
	require.Equal(t, plain, back, "round trip failed")
}

func TestGeneratedKeyRoundTrip(t *testing.T) {
	key, err := gs.GenerateKey(rand.Reader, gs.RouterKeyBits)
	require.NoError(t, err)
	encoded, err := key.MarshalPKCS8PEM()
	require.NoError(t, err)
	parsed, err := gs.ParsePrivateKeyPEM(encoded)
	require.NoError(t, err, "PEM round trip failed")
	require.Zero(t, parsed.N.Cmp(key.N), "PEM round trip changed N")
	require.Zero(t, parsed.D.Cmp(key.D), "PEM round trip changed D")
	require.Equal(t, gs.RouterKeyBits, parsed.Bits)
	wire, err := key.PublicKey.Encode()
	require.NoError(t, err)
	public, err := gs.DecodePublicKey(wire)
	require.NoError(t, err)
	for _, size := range []int{0, 16, 53} {
		message := make([]byte, size)
		rand.Read(message)
		ciphertext, err := public.EncryptPKCS1v15(rand.Reader, message)
		require.NoError(t, err)
		plain, err := parsed.DecryptPKCS1v15(ciphertext)
		require.NoError(t, err, "%d-byte message", size)
		requireBytes(t, message, plain, "%d-byte message", size)
	}
	_, err = public.EncryptPKCS1v15(rand.Reader, make([]byte, 54))
	require.Error(t, err, "oversize RSA message accepted")
}

func TestDecryptRejectsMalformedBlocks(t *testing.T) {
	key, err := gs.GenerateKey(rand.Reader, gs.RouterKeyBits)
	require.NoError(t, err)
	_, err = key.DecryptPKCS1v15(make([]byte, 63))
	require.Error(t, err, "short ciphertext accepted")
	// Raw (unpadded) RSA of an all-0x01 block fails the 0x00 0x02 prefix check.
	block := bytes.Repeat([]byte{1}, 64)
	block[0] = 0
	c := new(gs.PublicKey)
	*c = key.PublicKey
	raw := rawEncrypt(c, block)
	_, err = key.DecryptPKCS1v15(raw)
	require.Error(t, err, "bad padding accepted")
	// A type-2 block whose padding is too short (separator at index 5).
	block = bytes.Repeat([]byte{7}, 64)
	block[0], block[1], block[5] = 0, 2, 0
	_, err = key.DecryptPKCS1v15(rawEncrypt(c, block))
	require.Error(t, err, "short padding accepted")
}

func TestParseRejectsOtherKeys(t *testing.T) {
	_, err := gs.ParsePrivateKeyPEM([]byte("not a key"))
	require.Error(t, err, "garbage accepted")
	_, err = gs.ParsePrivateKeyPEM(pem.EncodeToMemory(&pem.Block{Type: "EC " + "PRIVATE KEY", Bytes: []byte{0x30, 0}}))
	require.Error(t, err, "EC block accepted")
}

func rawEncrypt(key *gs.PublicKey, block []byte) []byte {
	c := new(big.Int).Exp(new(big.Int).SetBytes(block), key.E, key.N)
	return c.FillBytes(make([]byte, len(block)))
}
