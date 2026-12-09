package game

import (
	"errors"
	"strconv"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
)

// IsDecimal reports a non-empty ASCII decimal string (Python's
// isascii() and isdecimal()).
func IsDecimal(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// AllStrings reports whether every value is a string.
func AllStrings(values []gs.Value) bool {
	for _, v := range values {
		if !v.IsString() {
			return false
		}
	}
	return true
}

// StringsEqual reports whether values are exactly these strings.
func StringsEqual(values []gs.Value, want ...string) bool {
	if len(values) != len(want) {
		return false
	}
	for i, v := range values {
		if !v.Is(want[i]) {
			return false
		}
	}
	return true
}

// Strs builds string values.
func Strs(texts ...string) []gs.Value {
	out := make([]gs.Value, len(texts))
	for i, t := range texts {
		out[i] = gs.S(t)
	}
	return out
}

var errUnsigned = errors.New("invalid proxy integer")

// Unsigned parses a proxy integer: 1-10 ASCII digits below 1<<bits.
func Unsigned(v gs.Value, bits int) (uint64, error) {
	if !v.IsString() || len(v.Text) > 10 || !IsDecimal(v.Text) {
		return 0, errUnsigned
	}
	n, err := strconv.ParseUint(v.Text, 10, 64)
	if err != nil || n >= 1<<bits {
		return 0, errUnsigned
	}
	return n, nil
}

// RoomNumber parses a room ID as the games write it: decimal, optionally
// negative, at most 11 characters.
func RoomNumber(v gs.Value) (int, bool) {
	if !v.IsString() || len(v.Text) > 11 {
		return 0, false
	}
	digits := v.Text
	if len(digits) > 0 && digits[0] == '-' {
		digits = digits[1:]
	}
	if !IsDecimal(digits) {
		return 0, false
	}
	n, err := strconv.Atoi(v.Text)
	return n, err == nil
}
