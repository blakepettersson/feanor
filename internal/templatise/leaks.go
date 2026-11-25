package templatise

import (
	"bytes"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/Masterminds/sprig/v3"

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
	k := Keep{Value: s[:i], Path: s[i+1:]}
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
	// Value is the spelling found, the original or one of its Variants.
	Value string `json:"value"`
	// Line is where in the file (1-based), or 0 when it is in the path.
	Line int `json:"line"`
}

// LeakCheck is the result of the leak check.
type LeakCheck struct {
	Leaks []Leak `json:"leaks"`
	// Kept counts occurrences acknowledged with Keep.
	Kept int `json:"kept"`
}

var funcs = sprig.HermeticTxtFuncMap()

// variant is one of the spellings init writes for a value, named as the
// template functions that make it.
func variant(name string) func(string) string { return funcs[name].(func(string) string) }

var (
	snake = variant("snakecase")
	camel = variant("camelcase")
	lower = variant("untitle")
	upper = variant("upper")
)

// forms are the spellings of v a template might need, as the template
// functions write them: v itself, then snake_case, CamelCase, camelCase and
// UPPER_SNAKE. Some may be equal.
func forms(v string) []string {
	return []string{v, snake(v), camel(v), lower(camel(v)), upper(snake(v))}
}

// Variants are v's distinct, non-empty forms, v first.
func Variants(v string) []string {
	var out []string
	for _, s := range forms(v) {
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// Leaks looks for the source's values, in every spelling, in files rendered
// with the sample values instead. A hex value with a digit in it, found
// inside a longer run of hex digits, is part of a digest or SHA pin, not a
// use of the value, so it doesn't count. Letter-only values such as "feed"
// still count inside words like "feedback".
func Leaks(rendered []templates.File, values []Value, keeps []Keep) LeakCheck {
	lc := LeakCheck{Leaks: []Leak{}}
	back := backMapper(values)
	for _, f := range rendered {
		src := back.Replace(f.Path)
		// A lockfile is copied, never rewritten, so it still holds the
		// source's values by design; init lists it for regenerating.
		if f.Path == templates.AnswersPath || isLockfile(src) {
			continue
		}
		for _, v := range values {
			for _, spelling := range Variants(v.Original) {
				report := func(line int) {
					if kept(keeps, spelling, src) {
						lc.Kept++
						return
					}
					lc.Leaks = append(lc.Leaks, Leak{Path: src, Input: v.Input, Value: spelling, Line: line})
				}
				if occurs([]byte(f.Path), spelling) {
					report(0)
				}
				for i, line := range bytes.Split(f.Content, []byte("\n")) {
					if occurs(line, spelling) {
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
		o := forms(v.Original)
		for i, s := range forms(v.Sample) {
			if s != "" {
				pairs = append(pairs, pair{s, o[i]})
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

// occurs reports whether s appears in b other than, when s is hex with a
// digit, inside a longer run of hex digits.
func occurs(b []byte, s string) bool {
	if s == "" {
		return false
	}
	for off := 0; ; {
		i := bytes.Index(b[off:], []byte(s))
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
