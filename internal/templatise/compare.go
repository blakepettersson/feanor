package templatise

import (
	"bytes"
	"maps"
	"slices"
	"strings"

	"github.com/blakepettersson/feanor/internal/templates"
)

// Change is a file the template renders differently from the source.
type Change struct {
	Path string `json:"path"`
	// Executable is set when only the executable bit differs.
	Executable bool `json:"executable,omitempty"`
	// Line is the first line that differs (1-based), with both versions of
	// it, cut to maxLine bytes; 0 when only the executable bit differs.
	Line   int    `json:"line,omitempty"`
	Source string `json:"source,omitempty"`
	Render string `json:"rendered,omitempty"`
}

// RoundTrip is how a render with the source's own values differs from the
// source. It is empty when the template reproduces the source exactly.
type RoundTrip struct {
	Lost    []string `json:"lost"`    // in the source, not rendered
	Extra   []string `json:"extra"`   // rendered, not in the source
	Changed []Change `json:"changed"` // rendered differently
}

// OK reports whether the render reproduced the source.
func (r RoundTrip) OK() bool { return len(r.Lost)+len(r.Extra)+len(r.Changed) == 0 }

// maxLine bounds the lines a Change quotes: enough to spot the difference
// without pasting a minified file into the report.
const maxLine = 200

// Compare checks files rendered with the source's own values against the
// source: same paths, contents and executable bits. Files the source skipped
// can't be compared, and the answers file every render adds has no
// counterpart in a source, so both are left out.
func Compare(src *Source, rendered []templates.File) RoundTrip {
	skipped := map[string]bool{templates.AnswersPath: true}
	for _, s := range src.Skipped {
		skipped[s.Path] = true
	}
	got := map[string]templates.File{}
	for _, f := range rendered {
		if !skipped[f.Path] {
			got[f.Path] = f
		}
	}
	rt := RoundTrip{Lost: []string{}, Extra: []string{}, Changed: []Change{}}
	for _, p := range slices.Sorted(maps.Keys(src.Files)) {
		want := src.Files[p]
		f, ok := got[p]
		switch {
		case !ok:
			rt.Lost = append(rt.Lost, p)
		case !bytes.Equal(f.Content, want.Content):
			rt.Changed = append(rt.Changed, firstDifference(p, want.Content, f.Content))
		case f.Executable != want.Executable:
			rt.Changed = append(rt.Changed, Change{Path: p, Executable: true})
		}
	}
	for _, p := range slices.Sorted(maps.Keys(got)) {
		if _, ok := src.Files[p]; !ok {
			rt.Extra = append(rt.Extra, p)
		}
	}
	return rt
}

func firstDifference(p string, want, got []byte) Change {
	wl, gl := bytes.SplitAfter(want, []byte("\n")), bytes.SplitAfter(got, []byte("\n"))
	i := 0
	for i < len(wl) && i < len(gl) && bytes.Equal(wl[i], gl[i]) {
		i++
	}
	line := func(ls [][]byte) string {
		if i >= len(ls) {
			return "" // the other side has more lines
		}
		return cut(string(ls[i]))
	}
	return Change{Path: p, Line: i + 1, Source: line(wl), Render: line(gl)}
}

func cut(s string) string {
	if len(s) > maxLine {
		return strings.ToValidUTF8(s[:maxLine], "") + "…"
	}
	return s
}
