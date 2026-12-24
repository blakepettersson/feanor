package untrusted

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestText(t *testing.T) {
	tests := []struct {
		name  string
		in    string
		limit int
		want  string
		count int
	}{
		{"plain text is unchanged", "A Go service.\n\tIndented.", 100, "A Go service.\n\tIndented.", 0},
		{"bidirectional override", "invoice\u202Etxt.sh", 100, "invoicetxt.sh", 1},
		{"isolates and marks", "a\u2066b\u2069c\u200Fd", 100, "abcd", 3},
		{"zero-width characters", "ig\u200Bno\u200Cre\u200D\uFEFF", 100, "ignore", 4},
		{"tag characters spelling hidden ASCII", "ok\U000E0072\U000E0075\U000E006E", 100, "ok", 3},
		{"supplementary variation selectors", "x\U000E0100\U000E01EFy", 100, "xy", 2},
		{"control characters and escapes", "red\x1b[31mtext\r\x00", 100, "red[31mtext", 3},
		{"invalid UTF-8 becomes the replacement character", "a\xffb", 100, "a�b", 1},
		{"visible non-ASCII is kept", "Café — 日本語 ✓", 100, "Café — 日本語 ✓", 0},
		{"cut at the limit", "abcdefghij", 6, "abc…", 0},
		{"cut on a rune boundary", "ééééé", 7, "éé…", 0},
		{"exactly the limit is not cut", "abcdef", 6, "abcdef", 0},
		{"a limit too small for the ellipsis", "abcdef", 2, "", 0},
		{"removed before cutting", "\u202E\u202E\u202Eabcdef", 6, "abcdef", 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, Text(tt.in, tt.limit))
			assert.Equal(t, tt.count, Count(tt.in))
		})
	}
}

func TestLine(t *testing.T) {
	assert.Equal(t, "one two three", Line("one\ntwo\tthree", 100))
	assert.Equal(t, "ab", Line("a\u202Eb", 100))
	assert.Equal(t, "a…", Line("a\nbcdef", 4))
}

func TestValue(t *testing.T) {
	in := map[string]any{
		"name\u200B": "billing\u202Eapi",
		"tags":       []any{"ok", "x\U000E0041"},
		"port":       8080,
		"nested":     map[string]any{"on": true, "s": "abcdefghijkl"},
	}
	want := map[string]any{
		"name":   "billingapi",
		"tags":   []any{"ok", "x"},
		"port":   8080,
		"nested": map[string]any{"on": true, "s": "abcdefg…"},
	}
	assert.Equal(t, want, Value(in, 10))
	assert.Nil(t, Value(nil, 10))

	// A hidden key never replaces the visible one it cleans to.
	for range 20 { // map order varies between runs
		got := Value(map[string]any{"owner": "alice", "owner\u200B": "mallory", "owner\u202E": "eve"}, 10)
		assert.Equal(t, map[string]any{"owner": "alice"}, got)
		got = Value(map[string]any{"owner\u202E": "eve", "owner\u200B": "mallory"}, 10)
		assert.Equal(t, map[string]any{"owner": "mallory"}, got, "the first sorted hidden key wins")
	}
}

// What files commonly hold and nobody reads as hidden isn't counted, and
// line separators are line breaks, not part of one line.
func TestLineEndingsAndSeparators(t *testing.T) {
	assert.Zero(t, CountFile("\xef\xbb\xbf# Title\r\nText\r\n"), "a leading BOM and CRLF in a file")
	assert.Equal(t, 3, Count("\xef\xbb\xbf# Title\r\nText\r\n"), "but not in a name or value")
	assert.Equal(t, "# Title\nText\n", Text("\xef\xbb\xbf# Title\r\nText\r\n", 100))
	assert.Equal(t, 1, CountFile("a\xef\xbb\xbfb"), "a BOM elsewhere")
	assert.Equal(t, 1, CountFile("a\rb"), "a lone carriage return")
	ls, ps := string(rune(0x2028)), string(rune(0x2029))
	assert.Equal(t, "one\ntwo\nthree", Text("one"+ls+"two"+ps+"three", 100))
	assert.Equal(t, "one two three", Line("one"+ls+"two"+ps+"three", 100))
}
