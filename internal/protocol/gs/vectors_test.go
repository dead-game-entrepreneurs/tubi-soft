package gs

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"os"
	"testing"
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
	if err != nil {
		t.Fatal(err)
	}
	var v vectors
	if err = json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func unhex(t *testing.T, text string) []byte {
	t.Helper()
	b, err := hex.DecodeString(text)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func bigHex(t *testing.T, text string) *big.Int {
	t.Helper()
	n, ok := new(big.Int).SetString(text, 16)
	if !ok {
		t.Fatalf("bad hex integer %q", text)
	}
	return n
}

func toValues(t *testing.T, items []jsonValue) []Value {
	t.Helper()
	out := make([]Value, len(items))
	for i, item := range items {
		switch {
		case item.S != nil:
			out[i] = S(string(unhex(t, *item.S)))
		case item.B != nil:
			out[i] = B(unhex(t, *item.B))
		default:
			out[i] = L(toValues(t, item.L)...)
		}
	}
	return out
}

func TestHeaderVectors(t *testing.T) {
	v := loadVectors(t)
	for _, item := range v.Headers {
		h, err := DecodeHeader(unhex(t, item.Wire))
		if err != nil {
			t.Fatalf("%s: %v", item.Wire, err)
		}
		want := Header{item.Size, item.Property, item.Priority, item.MessageType, item.Sender, item.Receiver}
		if h != want {
			t.Fatalf("%s: got %+v want %+v", item.Wire, h, want)
		}
		encoded, err := h.Encode()
		if err != nil || hex.EncodeToString(encoded) != item.Wire {
			t.Fatalf("%s: re-encoded %x, %v", item.Wire, encoded, err)
		}
	}
	for _, wire := range v.BadHeaders {
		if _, err := DecodeHeader(unhex(t, wire)); err == nil {
			t.Fatalf("%s: accepted", wire)
		}
	}
}

func TestDataVectors(t *testing.T) {
	v := loadVectors(t)
	for i, item := range v.Data {
		wire, values := unhex(t, item.Wire), toValues(t, item.Values)
		decoded, err := Decode(wire)
		if err != nil || !EqualValues(decoded, values) {
			t.Fatalf("data %d: decode mismatch (%v)", i, err)
		}
		encoded, err := Encode(values)
		if err != nil || !bytes.Equal(encoded, wire) {
			t.Fatalf("data %d: encode mismatch (%v)", i, err)
		}
	}
	for _, wire := range v.DataErrors {
		if _, err := Decode(unhex(t, wire)); err == nil {
			t.Fatalf("decode accepted %.40s", wire)
		}
	}
	for i, values := range v.EncodeErrors {
		if _, err := Encode(toValues(t, values)); err == nil {
			t.Fatalf("encode error %d accepted", i)
		}
	}
}

func TestXORVectors(t *testing.T) {
	for _, item := range loadVectors(t).XOR {
		plain, wire := unhex(t, item.Plain), unhex(t, item.Wire)
		if got, err := XOREncrypt(plain); err != nil || !bytes.Equal(got, wire) {
			t.Fatalf("encrypt length %d: %v", len(plain), err)
		}
		if got, err := XORDecrypt(wire); err != nil || !bytes.Equal(got, plain) {
			t.Fatalf("decrypt length %d: %v", len(plain), err)
		}
	}
}

func TestBlowfishVectors(t *testing.T) {
	v := loadVectors(t)
	for _, item := range v.Blowfish {
		key, plain, wire := unhex(t, item.Key), unhex(t, item.Plain), unhex(t, item.Wire)
		if got, err := EncryptPayload(key, plain); err != nil || !bytes.Equal(got, wire) {
			t.Fatalf("encrypt key %d plain %d: %v", len(key), len(plain), err)
		}
		if got, err := DecryptPayload(key, wire); err != nil || !bytes.Equal(got, plain) {
			t.Fatalf("decrypt key %d plain %d: %v", len(key), len(plain), err)
		}
	}
	for _, item := range v.BlowfishErrors {
		if _, err := DecryptPayload(unhex(t, item.Key), unhex(t, item.Wire)); err == nil {
			t.Fatalf("accepted %s", item.Wire)
		}
	}
}

func TestMakeFrameVectors(t *testing.T) {
	for _, item := range loadVectors(t).MakeFrame {
		request, err := DecodeHeader(unhex(t, item.Request))
		if err != nil {
			t.Fatal(err)
		}
		frame, err := MakeFrame(request, toValues(t, item.Fields))
		if err != nil || hex.EncodeToString(frame) != item.Frame {
			t.Fatalf("request %s: got %x (%v)", item.Request, frame, err)
		}
	}
}

func TestRSAVectors(t *testing.T) {
	v := loadVectors(t).RSA
	der := unhex(t, v.PKCS8)
	key, err := ParsePrivateKeyPEM(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	if err != nil {
		t.Fatal(err)
	}
	for name, pair := range map[string][2]*big.Int{
		"n": {key.N, bigHex(t, v.N)}, "e": {key.E, bigHex(t, v.E)}, "d": {key.D, bigHex(t, v.D)},
		"p": {key.P, bigHex(t, v.P)}, "q": {key.Q, bigHex(t, v.Q)},
	} {
		if pair[0].Cmp(pair[1]) != 0 {
			t.Fatalf("%s differs", name)
		}
	}
	if key.Bits != RouterKeyBits {
		t.Fatalf("bits %d", key.Bits)
	}
	marshaled, err := key.MarshalPKCS8()
	if err != nil || !bytes.Equal(marshaled, der) {
		t.Fatalf("PKCS #8 encoding differs from Python's (%v)", err)
	}
	public, err := key.PublicKey.Encode()
	if err != nil || hex.EncodeToString(public) != v.GSPublic {
		t.Fatalf("GS public key differs (%v)", err)
	}
	for _, item := range v.Ciphertexts {
		plain, err := key.DecryptPKCS1v15(unhex(t, item.Ciphertext))
		if err != nil || hex.EncodeToString(plain) != item.Plain {
			t.Fatalf("decrypt %d-byte plaintext: %v", len(item.Plain)/2, err)
		}
	}
}

func TestPublicKeyVectors(t *testing.T) {
	v := loadVectors(t)
	for _, wire := range v.PublicKeys {
		key, err := DecodePublicKey(unhex(t, wire))
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := key.Encode()
		if err != nil || hex.EncodeToString(encoded) != wire {
			t.Fatalf("re-encode mismatch (%v)", err)
		}
	}
	for i, wire := range v.PublicKeyErrors {
		if _, err := DecodePublicKey(unhex(t, wire)); err == nil {
			t.Fatalf("public key error %d accepted", i)
		}
	}
}
