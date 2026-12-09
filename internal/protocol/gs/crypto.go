package gs

import (
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"io"
	"math/big"

	"golang.org/x/crypto/blowfish"
)

// The GS public key is the client library's native layout: a little-endian
// 32-bit bit count followed by the modulus and exponent as 128-byte big-endian
// integers.
const (
	RSAFieldBytes = 128
	RSAPublicSize = 4 + 2*RSAFieldBytes
	MaxPlaintext  = 0xffff
)

// PublicKey is a GS RSA public key. Bits is the declared size, which the
// client sends separately from the modulus.
type PublicKey struct {
	Bits int
	N, E *big.Int
}

func DecodePublicKey(data []byte) (*PublicKey, error) {
	if len(data) != RSAPublicSize {
		return nil, errors.New("gs: public key must be 260 bytes")
	}
	key := &PublicKey{
		Bits: int(binary.LittleEndian.Uint32(data[:4])),
		N:    new(big.Int).SetBytes(data[4 : 4+RSAFieldBytes]),
		E:    new(big.Int).SetBytes(data[4+RSAFieldBytes:]),
	}
	if err := key.validate(); err != nil {
		return nil, err
	}
	return key, nil
}

func (k *PublicKey) validate() error {
	if k.Bits < 508 || k.Bits > 1024 {
		return errors.New("gs: unsupported RSA key size")
	}
	if k.N == nil || k.N.Sign() <= 0 || k.N.BitLen() > k.Bits {
		return errors.New("gs: RSA modulus does not fit the declared size")
	}
	if k.E == nil || k.E.Cmp(big.NewInt(3)) < 0 || k.E.Bit(0) == 0 || k.E.Cmp(k.N) >= 0 {
		return errors.New("gs: invalid RSA public exponent")
	}
	return nil
}

func (k *PublicKey) Encode() ([]byte, error) {
	if err := k.validate(); err != nil {
		return nil, err
	}
	out := make([]byte, RSAPublicSize)
	binary.LittleEndian.PutUint32(out, uint32(k.Bits))
	k.N.FillBytes(out[4 : 4+RSAFieldBytes])
	k.E.FillBytes(out[4+RSAFieldBytes:])
	return out, nil
}

// EncryptPKCS1v15 encrypts key material with PKCS #1 v1.5 type-2 padding.
// crypto/rsa is not used because it refuses the sub-1024-bit keys these
// clients require.
func (k *PublicKey) EncryptPKCS1v15(random io.Reader, message []byte) ([]byte, error) {
	if err := k.validate(); err != nil {
		return nil, err
	}
	size := (k.N.BitLen() + 7) / 8
	if len(message) > size-11 {
		return nil, errors.New("gs: message too long for RSA key size")
	}
	block := make([]byte, size)
	block[1] = 2
	padding := block[2 : size-len(message)-1]
	if _, err := io.ReadFull(random, padding); err != nil {
		return nil, err
	}
	for i := range padding {
		for padding[i] == 0 {
			if _, err := io.ReadFull(random, padding[i:i+1]); err != nil {
				return nil, err
			}
		}
	}
	copy(block[size-len(message):], message)
	c := new(big.Int).Exp(new(big.Int).SetBytes(block), k.E, k.N)
	return c.FillBytes(make([]byte, size)), nil
}

// PrivateKey is the server's legacy router key. The protocol fixes it at 512
// bits, which offers no meaningful secrecy today; it is kept only because
// retail clients require it.
type PrivateKey struct {
	PublicKey
	D, P, Q *big.Int
}

// DecryptPKCS1v15 decrypts a PKCS #1 v1.5 type-2 block. The ciphertext must
// have the modulus's byte length.
func (k *PrivateKey) DecryptPKCS1v15(ciphertext []byte) ([]byte, error) {
	size := (k.N.BitLen() + 7) / 8
	if len(ciphertext) != size {
		return nil, errors.New("gs: ciphertext length must equal the RSA key size")
	}
	c := new(big.Int).SetBytes(ciphertext)
	if c.Cmp(k.N) >= 0 {
		return nil, errors.New("gs: ciphertext out of range")
	}
	block := new(big.Int).Exp(c, k.D, k.N).FillBytes(make([]byte, size))
	// Find the separator without branching on secret bytes.
	valid := subtle.ConstantTimeByteEq(block[0], 0) & subtle.ConstantTimeByteEq(block[1], 2)
	index, found := 0, 0
	for i := 2; i < size; i++ {
		zero := subtle.ConstantTimeByteEq(block[i], 0)
		index = subtle.ConstantTimeSelect(zero&^found, i, index)
		found |= zero
	}
	valid &= found & subtle.ConstantTimeLessOrEq(10, index)
	if valid != 1 {
		return nil, errors.New("gs: invalid PKCS #1 v1.5 padding")
	}
	return block[index+1:], nil
}

func reverseWords(data []byte) []byte {
	out := make([]byte, len(data))
	for i := 0; i+4 <= len(data); i += 4 {
		out[i], out[i+1], out[i+2], out[i+3] = data[i+3], data[i+2], data[i+1], data[i]
	}
	return out
}

// cryptBlocks runs Blowfish ECB over the client's little-endian 32-bit words.
func cryptBlocks(key, data []byte, decrypt bool) ([]byte, error) {
	if len(key) < 4 || len(key) > 56 {
		return nil, errors.New("gs: Blowfish key must contain 4 to 56 bytes")
	}
	if len(data)%8 != 0 {
		return nil, errors.New("gs: Blowfish data must be a multiple of eight bytes")
	}
	cipher, err := blowfish.NewCipher(key)
	if err != nil {
		return nil, err
	}
	blocks := reverseWords(data)
	for i := 0; i < len(blocks); i += 8 {
		if decrypt {
			cipher.Decrypt(blocks[i:i+8], blocks[i:i+8])
		} else {
			cipher.Encrypt(blocks[i:i+8], blocks[i:i+8])
		}
	}
	return reverseWords(blocks), nil
}

// EncryptPayload zero-pads to eight bytes, encrypts, and appends the original
// length as a little-endian uint16.
func EncryptPayload(key, plaintext []byte) ([]byte, error) {
	if len(plaintext) > MaxPlaintext {
		return nil, errors.New("gs: encrypted payload exceeds 65535 bytes")
	}
	padded := make([]byte, (len(plaintext)+7)/8*8)
	copy(padded, plaintext)
	out, err := cryptBlocks(key, padded, false)
	if err != nil {
		return nil, err
	}
	return binary.LittleEndian.AppendUint16(out, uint16(len(plaintext))), nil
}

// DecryptPayload reverses EncryptPayload, checking the length trailer.
func DecryptPayload(key, payload []byte) ([]byte, error) {
	if len(payload) < 2 || (len(payload)-2)%8 != 0 {
		return nil, errors.New("gs: invalid encrypted payload length")
	}
	size := int(binary.LittleEndian.Uint16(payload[len(payload)-2:]))
	if len(payload)-2 != (size+7)/8*8 {
		return nil, errors.New("gs: length trailer does not match encrypted blocks")
	}
	out, err := cryptBlocks(key, payload[:len(payload)-2], true)
	if err != nil {
		return nil, err
	}
	return out[:size], nil
}
