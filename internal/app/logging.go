package app

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"strings"
)

// PrivacyHandler replaces IPv4 addresses in log messages and attribute values
// with ephemeral peer identifiers (PrivacyFormatter in the Python service):
// "peer-" and the first 12 hex digits of HMAC-SHA256 under a random key that
// is never stored. The same address maps to the same identifier for the
// handler's lifetime and to a different one in every new handler.
//
// String attributes, including those inside groups, are rewritten. Other
// non-scalar values (errors, net.Addr and other Stringers, structs) are
// logged as their rewritten string form so that no address can escape inside
// them; numbers, booleans, times and durations pass through.
type PrivacyHandler struct {
	inner slog.Handler
	key   []byte
}

func NewPrivacyHandler(inner slog.Handler) *PrivacyHandler {
	key := make([]byte, 32)
	rand.Read(key)
	return &PrivacyHandler{inner: inner, key: key}
}

// NewLogger writes JSON records at level and above to w, with addresses
// pseudonymized.
func NewLogger(w io.Writer, level slog.Leveler) *slog.Logger {
	return slog.New(NewPrivacyHandler(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level})))
}

func (h *PrivacyHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

func (h *PrivacyHandler) Handle(ctx context.Context, r slog.Record) error {
	out := slog.NewRecord(r.Time, r.Level, h.Pseudonymize(r.Message), r.PC)
	r.Attrs(func(a slog.Attr) bool {
		out.AddAttrs(h.attr(a))
		return true
	})
	return h.inner.Handle(ctx, out)
}

func (h *PrivacyHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	rewritten := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		rewritten[i] = h.attr(a)
	}
	return &PrivacyHandler{inner: h.inner.WithAttrs(rewritten), key: h.key}
}

func (h *PrivacyHandler) WithGroup(name string) slog.Handler {
	return &PrivacyHandler{inner: h.inner.WithGroup(name), key: h.key}
}

func (h *PrivacyHandler) attr(a slog.Attr) slog.Attr {
	v := a.Value.Resolve()
	switch v.Kind() {
	case slog.KindString:
		a.Value = slog.StringValue(h.Pseudonymize(v.String()))
	case slog.KindGroup:
		group := v.Group()
		rewritten := make([]slog.Attr, len(group))
		for i, member := range group {
			rewritten[i] = h.attr(member)
		}
		a.Value = slog.GroupValue(rewritten...)
	case slog.KindAny:
		a.Value = slog.StringValue(h.Pseudonymize(stringForm(v.Any())))
	default:
		a.Value = v
	}
	return a
}

func stringForm(x any) (s string) {
	defer func() {
		if r := recover(); r != nil {
			s = fmt.Sprintf("!PANIC: %v", r)
		}
	}()
	switch x := x.(type) {
	case error:
		return x.Error()
	case fmt.Stringer:
		return x.String()
	case encoding.TextMarshaler:
		if text, err := x.MarshalText(); err == nil {
			return string(text)
		}
	}
	return fmt.Sprintf("%+v", x)
}

// Pseudonymize replaces every valid dotted-quad IPv4 address in s (including
// one followed by ":port") with its peer identifier. A candidate is four runs
// of one to three digits joined by dots, not preceded or followed by another
// digit. This is stricter than the Python formatter's \b-bounded pattern: an
// address touching a letter or underscore ("v192.0.2.1") is replaced too.
func (h *PrivacyHandler) Pseudonymize(s string) string {
	if strings.Count(s, ".") < 3 {
		return s
	}
	var b strings.Builder
	last := 0
	for i := 0; i < len(s); i++ {
		if !isDigit(s[i]) || (i > 0 && isDigit(s[i-1])) {
			continue
		}
		end := dottedQuadAt(s, i)
		if end < 0 {
			continue
		}
		if addr, err := netip.ParseAddr(s[i:end]); err != nil || !addr.Is4() {
			continue
		}
		b.WriteString(s[last:i])
		b.WriteString(h.token(s[i:end]))
		last = end
		i = end - 1
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

func (h *PrivacyHandler) token(address string) string {
	mac := hmac.New(sha256.New, h.key)
	mac.Write([]byte(address))
	return "peer-" + hex.EncodeToString(mac.Sum(nil))[:12]
}

// dottedQuadAt returns the end of the four dot-separated digit runs starting
// at i, or -1. Each run must be one to three digits long.
func dottedQuadAt(s string, i int) int {
	for part := 0; part < 4; part++ {
		if part > 0 {
			if i >= len(s) || s[i] != '.' {
				return -1
			}
			i++
		}
		start := i
		for i < len(s) && isDigit(s[i]) {
			i++
		}
		if n := i - start; n < 1 || n > 3 {
			return -1
		}
	}
	return i
}

func isDigit(c byte) bool { return '0' <= c && c <= '9' }
