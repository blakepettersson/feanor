package templatise

import (
	"bytes"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/blakepettersson/feanor/internal/templates"
)

// Value is one input's value in the source, and the different value the leak
// check renders with in its place.
type Value struct {
	Input    string
	Original string
	Sample   string
}

// Keep acknowledges a value the author leaves literal on purpose: Value as
// spelled, in source paths matching the glob Path.
type Keep struct {
	Value string `json:"value"`
	Path  string `json:"path"`
}

// ParseKeep reads VALUE:PATH. It splits at the last colon, so a value may
// contain colons (URLs, host:port); a path can't.
func ParseKeep(s string) (Keep, error) {
	i := strings.LastIndexByte(s, ':')
	if i <= 0 || i == len(s)-1 {
		return Keep{}, fmt.Errorf("--keep %q: want VALUE:PATH", s)
	}
	// Globs match slash-separated SRC paths, whatever the OS.
	k := Keep{Value: s[:i], Path: filepath.ToSlash(s[i+1:])}
	if _, err := path.Match(k.Path, ""); err != nil {
		return Keep{}, fmt.Errorf("--keep %q: bad path pattern: %w", s, err)
	}
	return k, nil
}

// Leak is a source value still present in a render with other values: a
// spelling the template didn't replace.
type Leak struct {
	// Path is the file's path in the source (sample values mapped back).
	Path  string `json:"path"`
	Input string `json:"input"`
	// Value is the spelling found, the original or one of its Variants,
	// and Form the form that spells it so: --spelling VALUE=INPUT:FORM
	// templates it, when it should be.
	Value string `json:"value"`
	Form  Form   `json:"form"`
	// Line is where in the file (1-based), or 0 when it is in the path.
	Line int `json:"line"`
}

// LeakCheck is the result of the leak check.
type LeakCheck struct {
	Leaks []Leak `json:"leaks"`
	// Kept counts occurrences acknowledged with Keep.
	Kept int `json:"kept"`
}

var funcs = templates.Funcs()

// Leaks looks for the source's values, in every spelling, in files rendered
// with the sample values instead. A hex value with a digit in it, found
// inside a longer run of hex digits, is part of a digest or SHA pin, not a
// use of the value, so it doesn't count. Letter-only values such as "feed"
// still count inside words like "feedback".
func Leaks(rendered []templates.File, values []Value, keeps []Keep, literals []string) LeakCheck {
	lc := LeakCheck{Leaks: []Leak{}}
	back := backMapper(values)
	for _, f := range rendered {
		src := back.Replace(f.Path)
		// A lockfile is copied, never rewritten, so it still holds the
		// source's values by design; init lists it for regenerating.
		if f.Path == templates.AnswersPath || isLockfile(src) {
			continue
		}
		// Masked once per file: the same length as the original, so lines
		// and offsets line up.
		maskedPath := mask([]byte(f.Path), literals)
		lines := bytes.Split(f.Content, []byte("\n"))
		maskedLines := bytes.Split(mask(f.Content, literals), []byte("\n"))
		for _, v := range values {
			for _, sp := range Spellings(v.Original) {
				spelling := sp.Text
				report := func(line int) {
					if kept(keeps, spelling, src) {
						lc.Kept++
						return
					}
					lc.Leaks = append(lc.Leaks, Leak{Path: src, Input: v.Input, Value: spelling, Form: sp.Form, Line: line})
				}
				if occurs([]byte(f.Path), maskedPath, spelling) {
					report(0)
				}
				for i, line := range lines {
					if occurs(line, maskedLines[i], spelling) {
						report(i + 1)
					}
				}
			}
		}
	}
	return lc
}

// backMapper turns paths rendered with the sample values into the source's
// paths, so Keep globs and reports use the paths the author knows. Longer
// samples go first, so one sample that contains another maps whole.
func backMapper(values []Value) *strings.Replacer {
	type pair struct{ sample, original string }
	var pairs []pair
	for _, v := range values {
		for _, f := range Forms {
			if s := f.Apply(v.Sample); s != "" {
				pairs = append(pairs, pair{s, f.Apply(v.Original)})
			}
		}
	}
	slices.SortStableFunc(pairs, func(a, b pair) int { return len(b.sample) - len(a.sample) })
	var args []string
	for _, p := range pairs {
		args = append(args, p.sample, p.original)
	}
	return strings.NewReplacer(args...)
}

func kept(keeps []Keep, spelling, p string) bool {
	for _, k := range keeps {
		if ok, _ := path.Match(k.Path, p); ok && k.Value == spelling {
			return true
		}
	}
	return false
}

// mask blanks out every literal in b (longest first, as rewrite keeps them),
// so a value inside one isn't found. The blanks are NULs, never part of a
// value, and keep the length, so line numbers and offsets hold.
func mask(b []byte, literals []string) []byte {
	if len(literals) == 0 {
		return b
	}
	out := slices.Clone(b)
	text := string(b)
	for i := 0; i < len(text); {
		if n := literalAt(text, i, literals); n > 0 {
			for j := i; j < i+n; j++ {
				out[j] = 0
			}
			i += n
			continue
		}
		i++
	}
	return out
}

// occurs reports whether s appears in masked (b with its literals blanked,
// the same length) other than, when s is hex with a digit, inside a longer
// run of hex digits. Runs are judged on b itself: a literal beside a value
// doesn't end the run rewrite saw, so it can't make a digit rewrite left in
// a digest a leak.
func occurs(b, masked []byte, s string) bool {
	if s == "" {
		return false
	}
	for off := 0; ; {
		i := bytes.Index(masked[off:], []byte(s))
		if i < 0 {
			return false
		}
		start := off + i
		if !inHexRun(b, start, start+len(s), s) {
			return true
		}
		off = start + 1
	}
}

// inHexRun reports whether value, found at b[start:end], is part of a
// longer run of hex digits: a SHA pin or a digest, not a use of the value.
// Only a value with a digit can be: a word like "feed" is still a word.
func inHexRun[T string | []byte](b T, start, end int, value string) bool {
	if !allHex(value) || !strings.ContainsAny(value, "0123456789") {
		return false
	}
	return (start > 0 && isHex(b[start-1])) || (end < len(b) && isHex(b[end]))
}

func allHex(s string) bool {
	for i := range len(s) {
		if !isHex(s[i]) {
			return false
		}
	}
	return true
}

func isHex(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F'
}
