package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/blakepettersson/feanor/internal/templates"
	"github.com/blakepettersson/feanor/internal/templatise"
)

// maxListed bounds each list in the compare report; the counts stay whole.
const maxListed = 20

type compareArgs struct {
	t        *templates.Template
	dir      string         // the template's directory, whose sidecar init may have written
	inputs   map[string]any // the --set values: SRC's own
	src      string
	samples  []string
	keeps    []string
	excludes []string
	literals []string
	json     bool
}

// runCompare is the shell around templatise: parse the flags, render, read
// the source, check, print. Everything but reading and printing is pure.
// Rendering comes before reading, so bad inputs or flags fail fast.
func runCompare(cmd *cobra.Command, a compareArgs) error {
	opts, err := compareOptions(a.inputs, a.samples, a.keeps)
	if err != nil {
		return err
	}
	// Before Prepare renders anything; Select checks them again.
	// Patterns match slash-separated SRC paths, as in the sidecar.
	for i, e := range a.excludes {
		a.excludes[i] = filepath.ToSlash(e)
	}
	if err := templatise.CheckExcludes(a.excludes); err != nil {
		return err
	}
	if err := templatise.CheckLiterals(a.literals); err != nil {
		return err
	}
	opts.Literals = a.literals
	exclude := a.excludes
	if b, err := os.ReadFile(templatise.SidecarPath(a.dir)); err == nil {
		var sc templatise.Sidecar
		if err := json.Unmarshal(b, &sc); err != nil {
			return fmt.Errorf("%s: %w", templatise.SidecarPath(a.dir), err)
		}
		if err := templatise.CheckExcludes(sc.Excludes); err != nil {
			return fmt.Errorf("%s: %w", templatise.SidecarPath(a.dir), err)
		}
		if err := templatise.CheckLiterals(sc.Literals); err != nil {
			return fmt.Errorf("%s: %w", templatise.SidecarPath(a.dir), err)
		}
		opts = withSidecar(opts, sc)
		exclude = append(slices.Clone(sc.Excludes), exclude...)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	prepared, err := templatise.Prepare(a.t, opts)
	if err != nil {
		return err
	}
	src, err := templatise.Select(cmd.Context(), a.src, exclude)
	if err != nil {
		return err
	}
	rep := prepared.Check(src)
	view := newCompareReport(a.src, rep)

	out := cmd.OutOrStdout()
	if a.json {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(view); err != nil {
			return err
		}
	} else if _, err := fmt.Fprint(out, formatCompare(view)); err != nil {
		return err
	}
	return compareFailure(view)
}

// compareOptions turns the flags into templatise.Options.
func compareOptions(given map[string]any, samples, keeps []string) (templatise.Options, error) {
	opts := templatise.Options{Given: given, Samples: map[string]string{}}
	for _, s := range samples {
		k, v, ok := strings.Cut(s, "=")
		if !ok || k == "" {
			return templatise.Options{}, fmt.Errorf("--sample %q: want key=value", s)
		}
		opts.Samples[k] = v
	}
	for _, s := range keeps {
		k, err := templatise.ParseKeep(s)
		if err != nil {
			return templatise.Options{}, err
		}
		opts.Keeps = append(opts.Keeps, k)
	}
	return opts, nil
}

// withSidecar fills in what init recorded and the flags don't say: the
// source's values when no --set gives any; samples and keeps, which the
// flags add to or override; and the --input inputs, which no flag names.
func withSidecar(opts templatise.Options, sc templatise.Sidecar) templatise.Options {
	if len(opts.Given) == 0 {
		opts.Given = map[string]any{}
		for k, v := range sc.Given {
			opts.Given[k] = v
		}
	}
	samples := maps.Clone(sc.Samples)
	if samples == nil {
		samples = map[string]string{}
	}
	maps.Copy(samples, opts.Samples)
	opts.Samples = samples
	opts.Keeps = append(slices.Clone(sc.Keeps), opts.Keeps...)
	opts.Fixed = sc.Fixed
	opts.Literals = append(slices.Clone(sc.Literals), opts.Literals...)
	return opts
}

// compareReport is `render --compare --json`'s output, and what the text
// output prints.
type compareReport struct {
	Source    string            `json:"source"`
	Git       bool              `json:"git"`
	Skipped   []templatise.Skip `json:"skipped"`
	RoundTrip roundTripReport   `json:"round_trip"`
	LeakCheck leakCheckReport   `json:"leak_check"`
	// Counts are whole; the lists above stop at maxListed entries.
	Counts map[string]int `json:"counts"`
	varied int
}

type roundTripReport struct {
	OK bool `json:"ok"`
	templatise.RoundTrip
}

type leakCheckReport struct {
	OK      bool              `json:"ok"`
	Samples map[string]string `json:"samples"`
	templatise.LeakCheck
}

func newCompareReport(source string, rep templatise.Report) compareReport {
	v := compareReport{Source: source, Git: rep.Git, Skipped: rep.Skipped, varied: len(rep.Values)}
	if v.Skipped == nil {
		v.Skipped = []templatise.Skip{}
	}
	v.RoundTrip = roundTripReport{OK: rep.RoundTrip.OK(), RoundTrip: rep.RoundTrip}
	v.LeakCheck = leakCheckReport{OK: len(rep.LeakCheck.Leaks) == 0, Samples: map[string]string{}, LeakCheck: rep.LeakCheck}
	for _, val := range rep.Values {
		v.LeakCheck.Samples[val.Input] = val.Sample
	}
	v.Counts = map[string]int{
		"lost": len(v.RoundTrip.Lost), "extra": len(v.RoundTrip.Extra), "changed": len(v.RoundTrip.Changed),
		"leaks": len(v.LeakCheck.Leaks), "kept": v.LeakCheck.Kept, "skipped": len(v.Skipped),
	}
	v.RoundTrip.Lost = capped(v.RoundTrip.Lost)
	v.RoundTrip.Extra = capped(v.RoundTrip.Extra)
	v.RoundTrip.Changed = capped(v.RoundTrip.Changed)
	v.LeakCheck.Leaks = capped(v.LeakCheck.Leaks)
	v.Skipped = capped(v.Skipped)
	return v
}

// compareFailure is the command's error: which checks failed, with counts.
func compareFailure(v compareReport) error {
	c := v.Counts
	var failed []string
	if !v.RoundTrip.OK {
		failed = append(failed, fmt.Sprintf("the round trip (%d lost, %d extra, %d changed)", c["lost"], c["extra"], c["changed"]))
	}
	if !v.LeakCheck.OK {
		failed = append(failed, fmt.Sprintf("the leak check (%s)", leaks(c["leaks"])))
	}
	if len(failed) == 0 {
		return nil
	}
	return errors.New(strings.Join(failed, " and ") + " failed")
}

func formatCompare(v compareReport) string {
	var b strings.Builder
	p := func(format string, a ...any) { fmt.Fprintf(&b, format, a...) }
	more := func(total int) {
		if total > maxListed {
			p("  … and %d more\n", total-maxListed)
		}
	}
	scope := "its tracked files (git)"
	if !v.Git {
		scope = "every file except the built-in excludes (not a git repository)"
	}
	p("compared with %s: %s\n", v.Source, scope)

	c := v.Counts
	if v.RoundTrip.OK {
		p("round trip: ok\n")
	} else {
		p("round trip: %d lost, %d extra, %d changed\n", c["lost"], c["extra"], c["changed"])
	}
	for _, f := range v.RoundTrip.Lost {
		p("  lost     %s\n", f)
	}
	more(c["lost"])
	for _, f := range v.RoundTrip.Extra {
		p("  extra    %s\n", f)
	}
	more(c["extra"])
	for _, ch := range v.RoundTrip.Changed {
		if ch.Executable {
			p("  changed  %s: executable bit\n", ch.Path)
			continue
		}
		p("  changed  %s: line %d\n", ch.Path, ch.Line)
		p("             source:   %q\n", ch.Source)
		p("             rendered: %q\n", ch.Render)
	}
	more(c["changed"])

	var used []string
	for _, k := range slices.Sorted(maps.Keys(v.LeakCheck.Samples)) {
		used = append(used, k+"="+v.LeakCheck.Samples[k])
	}
	samples := ""
	if len(used) > 0 {
		samples = " (with " + strings.Join(used, ", ") + ")"
	}
	switch {
	case v.varied == 0:
		p("leak check: nothing to check; give the string and int values in SRC with --set\n")
	case v.LeakCheck.OK:
		p("leak check%s: ok\n", samples)
	default:
		p("leak check%s: %s\n", samples, leaks(c["leaks"]))
	}
	for _, l := range v.LeakCheck.Leaks {
		where := l.Path
		if l.Line > 0 {
			where += ":" + strconv.Itoa(l.Line)
		} else {
			where += " (path)"
		}
		p("  %s  %q (%s)%s\n", where, l.Value, l.Input, leakHint(l))
	}
	more(c["leaks"])
	if c["kept"] > 0 {
		p("  %d kept with --keep\n", c["kept"])
	}
	if len(v.Skipped) > 0 {
		p("skipped:\n")
		for _, s := range v.Skipped {
			p("  %s  (%s)\n", s.Path, s.Reason)
		}
		more(c["skipped"])
	}
	return b.String()
}

// leakHint says how to template a leaked spelling other than the value
// itself: init writes it once --spelling names its form.
func leakHint(l templatise.Leak) string {
	if l.Form == "" || l.Form == templatise.FormPlain {
		return ""
	}
	return fmt.Sprintf("  -> --spelling %s, or --keep if it should stay", shellQuote(l.Value+"="+l.Input+":"+string(l.Form)))
}

func leaks(n int) string {
	if n == 1 {
		return "1 leak"
	}
	return strconv.Itoa(n) + " leaks"
}

func capped[T any](xs []T) []T {
	if len(xs) > maxListed {
		return xs[:maxListed]
	}
	return xs
}
