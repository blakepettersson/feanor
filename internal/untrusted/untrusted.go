// Package untrusted prepares text other people wrote (a template's author,
// anyone who can edit a repository) for an agent and its user to read.
//
// Such text can carry characters a person reviewing it can't see but a model
// reads: bidirectional overrides that reorder what is shown, zero-width
// characters, and Unicode tag characters that spell out hidden ASCII. Text
// removes them and bounds the length, so what the user is shown is what the
// agent reads, and a long text can't crowd out the rest of a result.
package untrusted

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ellipsis marks text cut at its limit.
const ellipsis = "…"

// Hidden reports whether r is invisible or changes how text around it is
// shown: a control character other than tab and newline, a format character
// (category Cf: bidirectional controls, zero-width characters, tags), or a
// supplementary variation selector, which renders as nothing and can encode
// arbitrary bytes.
func Hidden(r rune) bool {
	switch {
	case r == '\n' || r == '\t':
		return false
	case unicode.Is(unicode.Cc, r), unicode.Is(unicode.Cf, r):
		return true
	case r >= 0xE0100 && r <= 0xE01EF: // Variation Selectors Supplement
		return true
	}
	return false
}

// bom is the UTF-8 byte order mark, U+FEFF.
const bom = "\xef\xbb\xbf"

// Line and paragraph separators, which readers and models take as line
// breaks though they are neither Cc nor Cf.
const (
	lineSeparator      = 0x2028
	paragraphSeparator = 0x2029
)

// Count is how many hidden characters (see Hidden) and invalid UTF-8
// sequences s holds. A byte order mark or carriage return counts: in a name,
// a path or a value, it is as unseen as any other.
func Count(s string) int {
	n := 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if (r == utf8.RuneError && size <= 1) || Hidden(r) {
			n++
		}
		i += size
	}
	return n
}

// CountFile is Count for a file's content, less what files commonly hold and
// nobody reads as hidden: a leading byte order mark and the carriage return
// of a CRLF line ending. Text drops both, as it does any hidden character.
func CountFile(s string) int {
	return Count(strings.ReplaceAll(strings.TrimPrefix(s, bom), "\r\n", "\n"))
}

// Text is s without hidden characters (invalid UTF-8 becomes U+FFFD), cut to
// at most limit bytes, marked with an ellipsis when cut. Newlines and tabs
// are kept; line and paragraph separators become newlines, and CRLF one.
func Text(s string, limit int) string {
	s = strings.ToValidUTF8(s, string(utf8.RuneError))
	s = strings.Map(func(r rune) rune {
		switch {
		case r == lineSeparator || r == paragraphSeparator:
			return '\n'
		case Hidden(r):
			return -1
		}
		return r
	}, s)
	return truncate(s, limit)
}

// Line is Text on one line: line breaks and tabs become spaces, for a field
// shown as a single line (a title, a description, a topic).
func Line(s string, limit int) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return ' '
		}
		return r
	}, Text(s, limit))
}

// Value is v with Text applied to every string in it, through the maps and
// slices JSON decodes to. Other values are returned as they are.
func Value(v any, limit int) any {
	switch x := v.(type) {
	case string:
		return Text(x, limit)
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = Value(e, limit)
		}
		return out
	case map[string]any:
		// A key that cleans to another's ("owner\u200B" and "owner") never
		// replaces the one the user can see; among hidden ones, the first
		// sorted wins, so the result doesn't depend on map order.
		out := make(map[string]any, len(x))
		var dirty []string
		for k, e := range x {
			if c := Text(k, limit); c == k {
				out[k] = Value(e, limit)
			} else {
				dirty = append(dirty, k)
			}
		}
		slices.Sort(dirty)
		for _, k := range dirty {
			if c := Text(k, limit); !hasKey(out, c) {
				out[c] = Value(x[k], limit)
			}
		}
		return out
	}
	return v
}

func hasKey(m map[string]any, k string) bool {
	_, ok := m[k]
	return ok
}

// truncate cuts s to at most limit bytes, on a rune boundary, ending in an
// ellipsis when it cuts.
func truncate(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	if limit < len(ellipsis) {
		return ""
	}
	cut := limit - len(ellipsis)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + ellipsis
}
