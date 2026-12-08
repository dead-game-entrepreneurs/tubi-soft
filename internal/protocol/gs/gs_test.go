package gs

import (
	"bytes"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"strings"
	"testing"
)

func TestReadFrameRejectsOversizeBeforeBody(t *testing.T) {
	header, _ := Header{Size: 70000, MessageType: 1}.Encode()
	r := io.MultiReader(bytes.NewReader(header), failingReader{})
	if _, _, err := ReadFrame(r, 65535); err == nil || !strings.Contains(err.Error(), "resource limit") {
		t.Fatalf("got %v", err)
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("body must not be read") }

func TestReadFrameRoundTrip(t *testing.T) {
	request := Header{Size: HeaderSize, Priority: 3, MessageType: 0xdb, Sender: 1, Receiver: 2}
	frame, err := MakeFrame(request, []Value{S("1"), L(S("1"), B([]byte{1, 2, 3}))})
	if err != nil {
		t.Fatal(err)
	}
	header, body, err := ReadFrame(bytes.NewReader(frame), 65535)
	if err != nil {
		t.Fatal(err)
	}
	if header.Sender != 2 || header.Receiver != 1 || header.Priority != 3 || header.Size != len(frame) {
		t.Fatalf("header %+v", header)
	}
	plain, err := XORDecrypt(body)
	if err != nil {
		t.Fatal(err)
	}
	values, err := Decode(plain)
	if err != nil || len(values) != 2 || !values[0].Is("1") || !values[1].Items[1].IsBinary() {
		t.Fatalf("values %+v (%v)", values, err)
	}
	if _, _, err = ReadFrame(bytes.NewReader(frame[:len(frame)-1]), 65535); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated body: %v", err)
	}
}

func TestPayloadLimits(t *testing.T) {
	if _, err := Encode([]Value{B(make([]byte, MaxPayload+1))}); err == nil {
		t.Fatal("oversize binary accepted")
	}
	if _, err := Encode([]Value{B(make([]byte, 65530)), B(nil)}); err == nil {
		t.Fatal("oversize list accepted")
	}
	if _, err := Encode([]Value{B(make([]byte, 65530))}); err != nil {
		t.Fatalf("65535-byte encoding rejected: %v", err)
	}
	if _, err := Decode(make([]byte, MaxPayload+1)); err == nil {
		t.Fatal("oversize decode accepted")
	}
	exact := append([]byte{'b', 0, 0, 0xff, 0xfa}, make([]byte, 0xfffa)...)
	if values, err := Decode(exact); err != nil || len(values[0].Bytes) != 0xfffa {
		t.Fatalf("65535-byte decode: %v", err)
	}
	if _, err := XOREncrypt(make([]byte, MaxPayload+1)); err == nil {
		t.Fatal("oversize XOR accepted")
	}
	if _, err := EncryptPayload(make([]byte, 16), make([]byte, MaxPlaintext+1)); err == nil {
		t.Fatal("oversize Blowfish payload accepted")
	}
	if _, err := EncryptPayload(make([]byte, 3), nil); err == nil {
		t.Fatal("short Blowfish key accepted")
	}
}

func TestXORMaximumRoundTrip(t *testing.T) {
	plain := make([]byte, MaxPayload)
	rand.Read(plain)
	wire, err := XOREncrypt(plain)
	if err != nil {
		t.Fatal(err)
	}
	back, err := XORDecrypt(wire)
	if err != nil || !bytes.Equal(back, plain) {
		t.Fatalf("round trip failed: %v", err)
	}
}

func TestGeneratedKeyRoundTrip(t *testing.T) {
	key, err := GenerateKey(rand.Reader, RouterKeyBits)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := key.MarshalPKCS8PEM()
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParsePrivateKeyPEM(encoded)
	if err != nil || parsed.N.Cmp(key.N) != 0 || parsed.D.Cmp(key.D) != 0 || parsed.Bits != RouterKeyBits {
		t.Fatalf("PEM round trip failed: %v", err)
	}
	wire, err := key.PublicKey.Encode()
	if err != nil {
		t.Fatal(err)
	}
	public, err := DecodePublicKey(wire)
	if err != nil {
		t.Fatal(err)
	}
	for _, size := range []int{0, 16, 53} {
		message := make([]byte, size)
		rand.Read(message)
		ciphertext, err := public.EncryptPKCS1v15(rand.Reader, message)
		if err != nil {
			t.Fatal(err)
		}
		plain, err := parsed.DecryptPKCS1v15(ciphertext)
		if err != nil || !bytes.Equal(plain, message) {
			t.Fatalf("%d-byte message: %v", size, err)
		}
	}
	if _, err = public.EncryptPKCS1v15(rand.Reader, make([]byte, 54)); err == nil {
		t.Fatal("oversize RSA message accepted")
	}
}

func TestDecryptRejectsMalformedBlocks(t *testing.T) {
	key, err := GenerateKey(rand.Reader, RouterKeyBits)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = key.DecryptPKCS1v15(make([]byte, 63)); err == nil {
		t.Fatal("short ciphertext accepted")
	}
	// Raw (unpadded) RSA of an all-0x01 block fails the 0x00 0x02 prefix check.
	block := bytes.Repeat([]byte{1}, 64)
	block[0] = 0
	c := new(PublicKey)
	*c = key.PublicKey
	raw := rawEncrypt(c, block)
	if _, err = key.DecryptPKCS1v15(raw); err == nil {
		t.Fatal("bad padding accepted")
	}
	// A type-2 block whose padding is too short (separator at index 5).
	block = bytes.Repeat([]byte{7}, 64)
	block[0], block[1], block[5] = 0, 2, 0
	if _, err = key.DecryptPKCS1v15(rawEncrypt(c, block)); err == nil {
		t.Fatal("short padding accepted")
	}
}

func TestParseRejectsOtherKeys(t *testing.T) {
	if _, err := ParsePrivateKeyPEM([]byte("not a key")); err == nil {
		t.Fatal("garbage accepted")
	}
	if _, err := ParsePrivateKeyPEM(pem.EncodeToMemory(&pem.Block{Type: "EC " + "PRIVATE KEY", Bytes: []byte{0x30, 0}})); err == nil {
		t.Fatal("EC block accepted")
	}
}

func rawEncrypt(key *PublicKey, block []byte) []byte {
	c := new(big.Int).Exp(new(big.Int).SetBytes(block), key.E, key.N)
	return c.FillBytes(make([]byte, len(block)))
}
