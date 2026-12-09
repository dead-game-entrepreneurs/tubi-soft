package gs

import (
	"crypto/rand"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
)

// RouterKeyBits is the only router key size the retail clients accept.
const RouterKeyBits = 512

var (
	oidRSAEncryption = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 1, 1}
	bigOne           = big.NewInt(1)
)

type pkcs1PrivateKey struct {
	Version                   int
	N, E, D, P, Q, Dp, Dq, Q1 *big.Int
}

type pkcs8 struct {
	Version    int
	Algorithm  pkixAlgorithm
	PrivateKey []byte
}

type pkixAlgorithm struct {
	Algorithm  asn1.ObjectIdentifier
	Parameters asn1.RawValue `asn1:"optional"`
}

// GenerateKey creates a two-prime RSA key with exponent 65537. It exists
// because crypto/rsa refuses to generate keys below 1024 bits.
func GenerateKey(random io.Reader, bits int) (*PrivateKey, error) {
	if bits < 508 || bits > 1024 || bits%2 != 0 {
		return nil, errors.New("gs: unsupported RSA key size")
	}
	e := big.NewInt(65537)
	for {
		p, err := rand.Prime(random, bits/2)
		if err != nil {
			return nil, err
		}
		q, err := rand.Prime(random, bits/2)
		if err != nil {
			return nil, err
		}
		if p.Cmp(q) == 0 {
			continue
		}
		n := new(big.Int).Mul(p, q)
		if n.BitLen() != bits {
			continue
		}
		pm, qm := new(big.Int).Sub(p, bigOne), new(big.Int).Sub(q, bigOne)
		phi := new(big.Int).Mul(pm, qm)
		d := new(big.Int).ModInverse(e, phi)
		if d == nil {
			continue
		}
		if p.Cmp(q) < 0 {
			p, q = q, p
		}
		return &PrivateKey{PublicKey: PublicKey{Bits: bits, N: n, E: e}, D: d, P: p, Q: q}, nil
	}
}

func (k *PrivateKey) check() error {
	if k.N == nil || k.E == nil || k.D == nil || k.P == nil || k.Q == nil {
		return errors.New("gs: incomplete RSA private key")
	}
	if k.P.Cmp(bigOne) <= 0 || k.Q.Cmp(bigOne) <= 0 || new(big.Int).Mul(k.P, k.Q).Cmp(k.N) != 0 {
		return errors.New("gs: RSA primes do not match the modulus")
	}
	for _, prime := range []*big.Int{k.P, k.Q} {
		pm := new(big.Int).Sub(prime, bigOne)
		ed := new(big.Int).Mul(k.E, k.D)
		if ed.Mod(ed, pm).Cmp(bigOne) != 0 {
			return errors.New("gs: RSA private exponent does not match")
		}
	}
	return k.PublicKey.validate()
}

// ParsePrivateKeyPEM reads an unencrypted PKCS #8 ("PRIVATE KEY", as written by
// openssl genpkey) or PKCS #1 ("RSA PRIVATE KEY") RSA key.
func ParsePrivateKeyPEM(data []byte) (*PrivateKey, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("gs: no PEM block in key file")
	}
	der := block.Bytes
	switch block.Type {
	case "PRIVATE KEY":
		var info pkcs8
		if rest, err := asn1.Unmarshal(der, &info); err != nil || len(rest) != 0 {
			return nil, fmt.Errorf("gs: malformed PKCS #8 key")
		}
		if !info.Algorithm.Algorithm.Equal(oidRSAEncryption) {
			return nil, errors.New("gs: key is not RSA")
		}
		der = info.PrivateKey
	case "RSA PRIVATE KEY":
	default:
		return nil, fmt.Errorf("gs: unsupported PEM block %q", block.Type)
	}
	var raw pkcs1PrivateKey
	if rest, err := asn1.Unmarshal(der, &raw); err != nil || len(rest) != 0 || raw.Version != 0 {
		return nil, errors.New("gs: malformed PKCS #1 key")
	}
	key := &PrivateKey{PublicKey: PublicKey{Bits: raw.N.BitLen(), N: raw.N, E: raw.E}, D: raw.D, P: raw.P, Q: raw.Q}
	if err := key.check(); err != nil {
		return nil, err
	}
	return key, nil
}

// MarshalPKCS8 returns the key's PKCS #8 DER encoding, which openssl and the
// Python service both read.
func (k *PrivateKey) MarshalPKCS8() ([]byte, error) {
	if err := k.check(); err != nil {
		return nil, err
	}
	pm, qm := new(big.Int).Sub(k.P, bigOne), new(big.Int).Sub(k.Q, bigOne)
	inner, err := asn1.Marshal(pkcs1PrivateKey{
		N: k.N, E: k.E, D: k.D, P: k.P, Q: k.Q,
		Dp: new(big.Int).Mod(k.D, pm),
		Dq: new(big.Int).Mod(k.D, qm),
		Q1: new(big.Int).ModInverse(k.Q, k.P),
	})
	if err != nil {
		return nil, err
	}
	return asn1.Marshal(pkcs8{
		Algorithm:  pkixAlgorithm{Algorithm: oidRSAEncryption, Parameters: asn1.NullRawValue},
		PrivateKey: inner,
	})
}

func (k *PrivateKey) MarshalPKCS8PEM() ([]byte, error) {
	der, err := k.MarshalPKCS8()
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}
