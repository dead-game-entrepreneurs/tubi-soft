package storage

import (
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/scrypt"
	"golang.org/x/text/cases"
)

// Limits shared by every Accounts implementation, as in the Python service
// (the Python service's accounts.py). Lengths count Unicode code points, not bytes.
const (
	MaxFriends = 100
	MaxIgnored = 100

	maxNewUsername = 16  // CreateAccount
	maxUsername    = 128 // lookups and logins (accounts predating the 16 limit)
	maxPassword    = 256
	maxGroup       = 32
	maxSearch      = 128
	maxCountry     = 15
	saltSize       = 16
	hashSize       = 32
)

// ErrInvalidAccount is returned by CreateAccount for fields CreationProblem
// rejects. Callers are expected to check CreationProblem first.
var ErrInvalidAccount = errors.New("storage: invalid account fields")

// CreationProblem names the field CreateAccount would refuse ("username" or
// "password"), or returns "" when both are acceptable.
func CreationProblem(username, password string) string {
	if !validCredentials(username, "x", true) {
		return "username"
	}
	if !validCredentials("x", password, true) {
		return "password"
	}
	return ""
}

// ValidCountry reports whether code is storable: at most 15 printable ASCII
// characters (a code from a game's profile screen, nothing personal). The empty
// code is valid and clears the stored country.
func ValidCountry(code string) bool {
	if len(code) > maxCountry {
		return false
	}
	for i := 0; i < len(code); i++ {
		if code[i] < ' ' || code[i] > '~' {
			return false
		}
	}
	return true
}

// fold is Fold: x/text full case folding per code point, except keepCase's,
// where CPython 3.13's casefold differs (tests/storage/fold_test.go).
func fold(s string) string {
	if !strings.ContainsFunc(s, keepCase) {
		return cases.Fold().String(s)
	}
	var b strings.Builder
	start := 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if keepCase(r) {
			b.WriteString(cases.Fold().String(s[start:i]))
			b.WriteString(s[i : i+size])
			start = i + size
		}
		i += size
	}
	b.WriteString(cases.Fold().String(s[start:]))
	return b.String()
}

// keepCase: Cherokee capitals, which Python leaves as is but x/text lowercases,
// and cased letters added in Unicode 16 and 17, unassigned in Python 3.13.
func keepCase(r rune) bool {
	switch {
	case r >= 0x13A0 && r <= 0x13F5, r >= 0x10D50 && r <= 0x10D65, r >= 0x16EA0 && r <= 0x16EB8:
		return true
	}
	switch r {
	case 0x1C89, 0xA7CB, 0xA7CC, 0xA7CE, 0xA7D2, 0xA7D4, 0xA7DA, 0xA7DC:
		return true
	}
	return false
}

func runeLen(s string) int { return utf8.RuneCountInString(s) }

// hasControl reports C0 controls and DEL, which no stored field may contain.
func hasControl(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 32 || s[i] == 127 {
			return true
		}
	}
	return false
}

// validCredentials ports _valid. Python decodes wire strings with
// surrogateescape and refuses anything that does not re-encode as UTF-8; the Go
// equivalent is refusing invalid UTF-8.
func validCredentials(username, password string, creating bool) bool {
	limit := maxUsername
	if creating {
		limit = maxNewUsername
	}
	if username == "" || password == "" || runeLen(username) > limit || runeLen(password) > maxPassword {
		return false
	}
	if !utf8.ValidString(username) || !utf8.ValidString(password) {
		return false
	}
	return !hasControl(username) && !hasControl(password)
}

// key returns the stored name_key for a looked-up name. ok is false for text
// that no account can have and that PostgreSQL cannot bind (invalid UTF-8 or
// NUL), which Python would have failed to find or raised on.
func key(name string) (string, bool) {
	if !utf8.ValidString(name) || strings.IndexByte(name, 0) >= 0 {
		return "", false
	}
	return Fold(name), true
}

func validGroup(group string) bool {
	return runeLen(group) <= maxGroup && utf8.ValidString(group) && !hasControl(group)
}

// searchPattern returns the escaped LIKE pattern for SearchAccounts, or false
// for text Python rejects.
func searchPattern(text string) (string, bool) {
	if text == "" || runeLen(text) > maxSearch || hasControl(text) || !utf8.ValidString(text) {
		return "", false
	}
	escaped := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(Fold(text))
	return "%" + escaped + "%", true
}

// hashPassword is the Python service's scrypt(N=16384, r=8, p=1, dklen=32)
// over the UTF-8 password.
func hashPassword(password string, salt []byte) []byte {
	sum, err := scrypt.Key([]byte(password), salt, 16384, 8, 1, hashSize)
	if err != nil {
		panic("storage: scrypt: " + err.Error()) // fixed, valid parameters
	}
	return sum
}

func newCredentials(password string) (salt, hash []byte) {
	salt = make([]byte, saltSize)
	rand.Read(salt)
	return salt, hashPassword(password, salt)
}

// checkPassword always computes a hash, even for an unknown account (nil salt),
// so a login takes as long whether or not the name exists.
func checkPassword(password string, salt, stored []byte, found bool) bool {
	if !found {
		salt = make([]byte, saltSize)
	}
	candidate := hashPassword(password, salt)
	return found && subtle.ConstantTimeCompare(candidate, stored) == 1
}
