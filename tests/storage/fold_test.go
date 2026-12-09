package storage_test

import (
	"bufio"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dead-game-entrepreneurs/tubisoft-game-service/internal/storage"
)

// foldVectors match CPython 3.13 (Unicode 15.1) str.casefold(), the deployed
// Python service's account keys.
var foldVectors = []struct{ in, want string }{
	{"ExampleOne", "exampleone"},         // ExampleOne
	{"MiXeD_Case-123", "mixed_case-123"}, // MiXeD_Case-123
	{"plain ascii", "plain ascii"},       // plain ascii
	{"Stra\u00dfe", "strasse"},           // Straße
	{"STRASSE", "strasse"},               // STRASSE
	{"\u1e9e", "ss"},                     // ẞ
	{"\u03a3\u038a\u03a3\u03a5\u03a6\u039f\u03a3", "\u03c3\u03af\u03c3\u03c5\u03c6\u03bf\u03c3"},             // ΣΊΣΥΦΟΣ
	{"\u03c3\u03af\u03c3\u03c5\u03c6\u03bf\u03c2", "\u03c3\u03af\u03c3\u03c5\u03c6\u03bf\u03c3"},             // σίσυφος
	{"\u1f48\u0394\u03a5\u03a3\u03a3\u0395\u038e\u03a3", "\u1f40\u03b4\u03c5\u03c3\u03c3\u03b5\u03cd\u03c3"}, // ὈΔΥΣΣΕΎΣ
	{"\u03c2", "\u03c3"},                         // ς
	{"\ufb01nal", "final"},                       // ﬁnal
	{"\ufb00", "ff"},                             // ﬀ
	{"\ufb03x", "ffix"},                          // ﬃx
	{"\u0130stanbul", "i\u0307stanbul"},          // İstanbul
	{"ISTANBUL", "istanbul"},                     // ISTANBUL
	{"\u0131i", "\u0131i"},                       // ıi
	{"\u01c5emal", "\u01c6emal"},                 // ǅemal
	{"\u01c7ubljana", "\u01c9ubljana"},           // Ǉubljana
	{"\u13e3\u13b3\u13a9", "\u13e3\u13b3\u13a9"}, // ᏣᎳᎩ
	{"\uabb3\uab83\uab70", "\u13e3\u13b3\u13a0"}, // ꮳꮃꭰ
	{"\u13f8", "\u13f0"},                         // ᏸ
	{"\u13f0A", "\u13f0a"},                       // ᏰA
	{"\u0390", "\u03b9\u0308\u0301"},             // ΐ
	{"\u01f0", "j\u030c"},                        // ǰ
	{"\u0149", "\u02bcn"},                        // ŉ
	{"\u1f88", "\u1f00\u03b9"},                   // ᾈ
	{"\u1fbc", "\u03b1\u03b9"},                   // ᾼ
	{"\ufb13", "\u0574\u0576"},                   // ﬓ
	{"\u00b5", "\u03bc"},                         // µ
	{"\u017f", "s"},                              // ſ
	{"\u03a9", "\u03c9"},                         // Ω
	{"\u212a", "k"},                              // Kelvin sign
	{"\u212b", "\u00e5"},                         // Angstrom sign
	{"\u1e9b", "\u1e61"},                         // long s with dot
	{"\u00c5", "\u00e5"},                         // Å
	{"\u216b", "\u217b"},                         // Ⅻ
	{"\u24b6bc", "\u24d0bc"},                     // Ⓐbc
	{"\uff21\uff22\uff23", "\uff41\uff42\uff43"}, // ＡＢＣ
	{"\U00010400", "\U00010428"},                 // 𐐀
	{"\U0001e900", "\U0001e922"},                 // 𞤀
	{"\u10a0", "\u2d00"},                         // Ⴀ
	{"\u1c80", "\u0432"},                         // ᲀ
	{"\u03d0", "\u03b2"},                         // ϐ
	{"\u0345", "\u03b9"},                         // ͅ
	{"\u210c", "\u210c"},                         // ℌ
	{"\u20acuro", "\u20acuro"},                   // €uro
	{"\u65e5\u672c\u8a9e", "\u65e5\u672c\u8a9e"}, // 日本語
	{"\u00dcn\u00efc\u00f6d\u00e9", "\u00fcn\u00efc\u00f6d\u00e9"}, // Ünïcödé
	{"\uff21\u0301", "\uff41\u0301"},                               // Ａ́
	{"\ua7b4", "\ua7b5"},                                           // Ꞵ
	{"\ua7b5", "\ua7b5"},                                           // ꞵ
	{"\U00016e40", "\U00016e60"},                                   // 𖹀
	{"\u1c89", "\u1c89"},                                           // Unicode 16; Python 3.14 folds it to U+1C8A
}

func TestFoldMatchesPythonCasefold(t *testing.T) {
	for _, v := range foldVectors {
		assert.Equal(t, v.want, storage.Fold(v.in), "Fold(%+q): Python casefold", v.in)
	}
}

// Mixed strings: Cherokee capitals and Unicode 16 and 17 letters, which Fold
// keeps as Python 3.13 does, next to text that folds normally.
var mixedFoldVectors = []struct{ in, want string }{
	{"\u13e3\uab83\uab70 Stra\u00dfe", "\u13e3\u13b3\u13a0 strasse"},
	{"\u13e3\u13b3\u13a9_\u03a3\u0391\u03a3", "\u13e3\u13b3\u13a9_\u03c3\u03b1\u03c3"},
	{"\uab70\u13f8\u0130", "\u13a0\u13f0i\u0307"},
	{"x\ua7ceY\U00016ea0Z", "x\ua7cey\U00016ea0z"},
	{"\u1c89A\ua7cbB\ua7dc\U00010d50", "\u1c89a\ua7cbb\ua7dc\U00010d50"},
}

func TestFoldMixedScripts(t *testing.T) {
	for _, v := range mixedFoldVectors {
		assert.Equal(t, v.want, storage.Fold(v.in), "Fold(%+q): Python casefold", v.in)
	}
}

// TestFoldEveryCodePoint compares Fold with Python over every code point when
// TUBISOFT_CASEFOLD_TABLE names a table made by Python 3.13 (Unicode 15.1):
//
//	python3 -c 'import sys
//	for cp in range(0x110000):
//	    if not 0xD800 <= cp <= 0xDFFF:
//	        print("%x %s" % (cp, ",".join("%x" % ord(c) for c in chr(cp).casefold())))' > casefold.txt
//
// Rerun it after upgrading golang.org/x/text.
func TestFoldEveryCodePoint(t *testing.T) {
	path := os.Getenv("TUBISOFT_CASEFOLD_TABLE")
	if path == "" {
		t.Skip("TUBISOFT_CASEFOLD_TABLE not set")
	}
	f, err := os.Open(path)
	require.NoError(t, err)
	defer f.Close()
	lines := bufio.NewScanner(f)
	count := 0
	for lines.Scan() {
		cp, folded, _ := strings.Cut(lines.Text(), " ")
		r, err := strconv.ParseUint(cp, 16, 32)
		require.NoError(t, err)
		var want strings.Builder
		for _, h := range strings.Split(folded, ",") {
			c, err := strconv.ParseUint(h, 16, 32)
			require.NoError(t, err)
			want.WriteRune(rune(c))
		}
		assert.Equal(t, want.String(), storage.Fold(string(rune(r))), "Fold(%U): Python", rune(r))
		count++
	}
	require.GreaterOrEqual(t, count, 0x10F800, "code points in the table")
}
