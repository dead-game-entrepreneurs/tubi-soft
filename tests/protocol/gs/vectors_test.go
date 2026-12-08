package gs_test

import (
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
)

// Fixtures recorded from the Python implementation by tools/record_go_fixtures.py.

type jsonValue struct {
	S *string     `json:"s"`
	B *string     `json:"b"`
	L []jsonValue `json:"l"`
}

type vectors struct {
	Headers []struct {
		Wire        string `json:"wire"`
		Size        int    `json:"size"`
		Property    int    `json:"property"`
		Priority    int    `json:"priority"`
		MessageType int    `json:"message_type"`
		Sender      int    `json:"sender"`
		Receiver    int    `json:"receiver"`
	} `json:"headers"`
	BadHeaders []string `json:"bad_headers"`
	Data       []struct {
		Wire   string      `json:"wire"`
		Values []jsonValue `json:"values"`
	} `json:"data"`
	DataErrors   []string      `json:"data_errors"`
	EncodeErrors [][]jsonValue `json:"encode_errors"`
	XOR          []struct {
		Plain string `json:"plain"`
		Wire  string `json:"wire"`
	} `json:"xor"`
	Blowfish []struct {
		Key   string `json:"key"`
		Plain string `json:"plain"`
		Wire  string `json:"wire"`
	} `json:"blowfish"`
	BlowfishErrors []struct {
		Key  string `json:"key"`
		Wire string `json:"wire"`
	} `json:"blowfish_errors"`
	MakeFrame []struct {
		Request string      `json:"request"`
		Fields  []jsonValue `json:"fields"`
		Frame   string      `json:"frame"`
	} `json:"make_frame"`
	RSA struct {
		PKCS8       string `json:"pkcs8"`
		N           string `json:"n"`
		E           string `json:"e"`
		D           string `json:"d"`
		P           string `json:"p"`
		Q           string `json:"q"`
		GSPublic    string `json:"gs_public"`
		Ciphertexts []struct {
			Plain      string `json:"plain"`
			Ciphertext string `json:"ciphertext"`
		} `json:"ciphertexts"`
	} `json:"rsa"`
	PublicKeys      []string `json:"public_keys"`
	PublicKeyErrors []string `json:"public_key_errors"`
}

func loadVectors(t *testing.T) vectors {
	t.Helper()
	raw, err := os.ReadFile("testdata/vectors.json")
	require.NoError(t, err)
	var v vectors
	require.NoError(t, json.Unmarshal(raw, &v))
	return v
}

func unhex(t *testing.T, text string) []byte {
	t.Helper()
	b, err := hex.DecodeString(text)
	require.NoError(t, err)
	return b
}

func bigHex(t *testing.T, text string) *big.Int {
	t.Helper()
	n, ok := new(big.Int).SetString(text, 16)
	require.True(t, ok, "bad hex integer %q", text)
	return n
}

func toValues(t *testing.T, items []jsonValue) []gs.Value {
	t.Helper()
	out := make([]gs.Value, len(items))
	for i, item := range items {
		switch {
		case item.S != nil:
			out[i] = gs.S(string(unhex(t, *item.S)))
		case item.B != nil:
			out[i] = gs.B(unhex(t, *item.B))
		default:
			out[i] = gs.L(toValues(t, item.L)...)
		}
	}
	return out
}

func TestHeaderVectors(t *testing.T) {
	v := loadVectors(t)
	for _, item := range v.Headers {
		h, err := gs.DecodeHeader(unhex(t, item.Wire))
		require.NoError(t, err, item.Wire)
		want := gs.Header{Size: item.Size, Property: item.Property, Priority: item.Priority, MessageType: item.MessageType, Sender: item.Sender, Receiver: item.Receiver}
		require.Equal(t, want, h, item.Wire)
		encoded, err := h.Encode()
		require.NoError(t, err, item.Wire)
		require.Equal(t, item.Wire, hex.EncodeToString(encoded), "re-encoded")
	}
	for _, wire := range v.BadHeaders {
		_, err := gs.DecodeHeader(unhex(t, wire))
		require.Error(t, err, "%s: accepted", wire)
	}
}

func TestDataVectors(t *testing.T) {
	v := loadVectors(t)
	for i, item := range v.Data {
		wire, values := unhex(t, item.Wire), toValues(t, item.Values)
		decoded, err := gs.Decode(wire)
		require.NoError(t, err, "data %d", i)
		require.True(t, gs.EqualValues(decoded, values), "data %d: decode mismatch", i)
		encoded, err := gs.Encode(values)
		require.NoError(t, err, "data %d", i)
		requireBytes(t, wire, encoded, "data %d: encode mismatch", i)
	}
	for _, wire := range v.DataErrors {
		_, err := gs.Decode(unhex(t, wire))
		require.Error(t, err, "decode accepted %.40s", wire)
	}
	for i, values := range v.EncodeErrors {
		_, err := gs.Encode(toValues(t, values))
		require.Error(t, err, "encode error %d accepted", i)
	}
}

func TestXORVectors(t *testing.T) {
	for _, item := range loadVectors(t).XOR {
		plain, wire := unhex(t, item.Plain), unhex(t, item.Wire)
		got, err := gs.XOREncrypt(plain)
		require.NoError(t, err, "encrypt length %d", len(plain))
		requireBytes(t, wire, got, "encrypt length %d", len(plain))
		got, err = gs.XORDecrypt(wire)
		require.NoError(t, err, "decrypt length %d", len(plain))
		requireBytes(t, plain, got, "decrypt length %d", len(plain))
	}
}

func TestBlowfishVectors(t *testing.T) {
	v := loadVectors(t)
	for _, item := range v.Blowfish {
		key, plain, wire := unhex(t, item.Key), unhex(t, item.Plain), unhex(t, item.Wire)
		got, err := gs.EncryptPayload(key, plain)
		require.NoError(t, err, "encrypt key %d plain %d", len(key), len(plain))
		requireBytes(t, wire, got, "encrypt key %d plain %d", len(key), len(plain))
		got, err = gs.DecryptPayload(key, wire)
		require.NoError(t, err, "decrypt key %d plain %d", len(key), len(plain))
		requireBytes(t, plain, got, "decrypt key %d plain %d", len(key), len(plain))
	}
	for _, item := range v.BlowfishErrors {
		_, err := gs.DecryptPayload(unhex(t, item.Key), unhex(t, item.Wire))
		require.Error(t, err, "accepted %s", item.Wire)
	}
}

func TestMakeFrameVectors(t *testing.T) {
	for _, item := range loadVectors(t).MakeFrame {
		request, err := gs.DecodeHeader(unhex(t, item.Request))
		require.NoError(t, err)
		frame, err := gs.MakeFrame(request, toValues(t, item.Fields))
		require.NoError(t, err, "request %s", item.Request)
		require.Equal(t, item.Frame, hex.EncodeToString(frame), "request %s", item.Request)
	}
}

func TestRSAVectors(t *testing.T) {
	v := loadVectors(t).RSA
	der := unhex(t, v.PKCS8)
	key, err := gs.ParsePrivateKeyPEM(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	require.NoError(t, err)
	for name, pair := range map[string][2]*big.Int{
		"n": {key.N, bigHex(t, v.N)}, "e": {key.E, bigHex(t, v.E)}, "d": {key.D, bigHex(t, v.D)},
		"p": {key.P, bigHex(t, v.P)}, "q": {key.Q, bigHex(t, v.Q)},
	} {
		require.Zero(t, pair[0].Cmp(pair[1]), "%s differs", name)
	}
	require.Equal(t, gs.RouterKeyBits, key.Bits)
	marshaled, err := key.MarshalPKCS8()
	require.NoError(t, err)
	requireBytes(t, der, marshaled, "PKCS #8 encoding differs from Python's")
	public, err := key.PublicKey.Encode()
	require.NoError(t, err)
	require.Equal(t, v.GSPublic, hex.EncodeToString(public), "GS public key differs")
	for _, item := range v.Ciphertexts {
		plain, err := key.DecryptPKCS1v15(unhex(t, item.Ciphertext))
		require.NoError(t, err, "decrypt %d-byte plaintext", len(item.Plain)/2)
		require.Equal(t, item.Plain, hex.EncodeToString(plain), "decrypt %d-byte plaintext", len(item.Plain)/2)
	}
}

func TestPublicKeyVectors(t *testing.T) {
	v := loadVectors(t)
	for _, wire := range v.PublicKeys {
		key, err := gs.DecodePublicKey(unhex(t, wire))
		require.NoError(t, err)
		encoded, err := key.Encode()
		require.NoError(t, err)
		require.Equal(t, wire, hex.EncodeToString(encoded), "re-encode mismatch")
	}
	for i, wire := range v.PublicKeyErrors {
		_, err := gs.DecodePublicKey(unhex(t, wire))
		require.Error(t, err, "public key error %d accepted", i)
	}
}

// requireBytes compares byte slices as hex, so nil and empty slices are equal
// (as bytes.Equal treats them) while mismatches still show a readable diff.
func requireBytes(t *testing.T, want, got []byte, msgAndArgs ...any) {
	t.Helper()
	require.Equal(t, hex.EncodeToString(want), hex.EncodeToString(got), msgAndArgs...)
}
