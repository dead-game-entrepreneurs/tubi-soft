package lobby

import (
	"crypto/subtle"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/protocol/gs"
)

// isDecimal reports a non-empty string of ASCII digits.
func isDecimal(s string) bool {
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

func allStrings(values []gs.Value) bool {
	for _, v := range values {
		if !v.IsString() {
			return false
		}
	}
	return true
}

// stringsEqual reports values that are exactly the given strings.
func stringsEqual(values []gs.Value, want ...string) bool {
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
	if !isDecimal(digits) {
		return 0, false
	}
	n, err := strconv.Atoi(v.Text)
	return n, err == nil
}

func contains(list []string, v string) bool {
	for _, item := range list {
		if item == v {
			return true
		}
	}
	return false
}

func equalSecret(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// Success is the lobby success envelope ["38", [subtype, values...]].
func Success(subtype string, values ...gs.Value) []gs.Value {
	return []gs.Value{gs.S("38"), gs.L(append([]gs.Value{gs.S(subtype)}, values...)...)}
}

// ValueShape describes the structure of a GS value for debug logs: decimal
// strings are shown, other strings and binary values only by length. It is
// for payloads whose layout matters, not for logging their contents (which
// can hold passwords or message text); log names as fields instead.
func ValueShape(v gs.Value, depth, limit int) string {
	switch v.Kind {
	case gs.List:
		if depth >= 4 {
			return "list" + strconv.Itoa(len(v.Items))
		}
		parts := make([]string, 0, len(v.Items))
		for i, item := range v.Items {
			if i >= limit {
				break
			}
			parts = append(parts, ValueShape(item, depth+1, limit))
		}
		more := ""
		if len(v.Items) > limit {
			more = ",..."
		}
		return "[" + strings.Join(parts, ",") + more + "]"
	case gs.Binary:
		return "bin" + strconv.Itoa(len(v.Bytes))
	case gs.String:
		text := strings.TrimPrefix(v.Text, "-")
		if isDecimal(text) && len(text) <= 10 {
			return v.Text
		}
		return "str" + strconv.Itoa(utf8.RuneCountInString(v.Text))
	}
	return "none"
}

// Shapes is ValueShape for a list of values.
func Shapes(values []gs.Value, limit int) string { return ValueShape(gs.L(values...), 0, limit) }

func kinds(values []gs.Value) []string {
	out := make([]string, len(values))
	for i, v := range values {
		switch v.Kind {
		case gs.String:
			out[i] = "str"
		case gs.Binary:
			out[i] = "bytes"
		case gs.List:
			out[i] = "list"
		}
	}
	return out
}
