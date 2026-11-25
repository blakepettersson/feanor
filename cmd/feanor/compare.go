package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/Masterminds/sprig/v3"
	"github.com/spf13/cobra"

	"github.com/blakepettersson/feanor/internal/templates"
	"github.com/blakepettersson/feanor/internal/templatise"
)

// maxIntTries bounds the search for a made-up int sample that clashes with
// no value; past it, the user picks one with --sample.
const maxIntTries = 1000

// maxListed bounds each list in the compare report; the counts stay whole.
const maxListed = 20

type compareArgs struct {
	t        *templates.Template
	rendered *templates.Rendered
	inputs   map[string]any // the --set values: SRC's own
	src      string
	samples  []string
	keeps    []string
	json     bool
}

// compareReport is `render --compare --json`'s output.
type compareReport struct {
	Source    string            `json:"source"`
	Git       bool              `json:"git"`
	Skipped   []templatise.Skip `json:"skipped"`
	RoundTrip roundTripReport   `json:"round_trip"`
	LeakCheck leakCheckReport   `json:"leak_check"`
	// Counts are whole; the lists above stop at maxListed entries.
	Counts  map[string]int `json:"counts"`
	samples map[string]string
	values  []templatise.Value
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

func runCompare(cmd *cobra.Command, a compareArgs) error {
	var keeps []templatise.Keep
	for _, s := range a.keeps {
		k, err := templatise.ParseKeep(s)
		if err != nil {
			return err
		}
		keeps = append(keeps, k)
	}
	sv, err := sampleValues(a.t.Manifest, a.inputs, a.samples)
	if err != nil {
		return err
	}
	values := sv.values
	src, err := templatise.Select(cmd.Context(), a.src)
	if err != nil {
		return err
	}
	rs, err := templates.Render(a.t, sv.inputs, sprig.HermeticTxtFuncMap())
	if err != nil {
		return fmt.Errorf("render with the leak check's sample values: %w (pass --sample NAME=VALUE with values that fit)", err)
	}

	rep := compareReport{Source: a.src, Git: src.Git, Skipped: src.Skipped, values: values, samples: map[string]string{}}
	if rep.Skipped == nil {
		rep.Skipped = []templatise.Skip{}
	}
	for _, v := range values {
		rep.samples[v.Input] = v.Sample
	}
	rep.RoundTrip.RoundTrip = templatise.Compare(src, a.rendered.Files)
	rep.RoundTrip.OK = rep.RoundTrip.RoundTrip.OK()
	rep.LeakCheck.LeakCheck = templatise.Leaks(rs.Files, values, keeps)
	rep.LeakCheck.OK = len(rep.LeakCheck.Leaks) == 0
	rep.LeakCheck.Samples = rep.samples
	rep.Counts = map[string]int{
		"lost": len(rep.RoundTrip.Lost), "extra": len(rep.RoundTrip.Extra), "changed": len(rep.RoundTrip.Changed),
		"leaks": len(rep.LeakCheck.Leaks), "kept": rep.LeakCheck.Kept, "skipped": len(rep.Skipped),
	}
	rep.RoundTrip.Lost = capped(rep.RoundTrip.Lost)
	rep.RoundTrip.Extra = capped(rep.RoundTrip.Extra)
	rep.RoundTrip.Changed = capped(rep.RoundTrip.Changed)
	rep.LeakCheck.Leaks = capped(rep.LeakCheck.Leaks)
	rep.Skipped = capped(rep.Skipped)

	out := cmd.OutOrStdout()
	if a.json {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rep); err != nil {
			return err
		}
	} else {
		writeCompare(out, rep)
	}

	var failed []string
	if !rep.RoundTrip.OK {
		failed = append(failed, fmt.Sprintf("the round trip (%d lost, %d extra, %d changed)", rep.Counts["lost"], rep.Counts["extra"], rep.Counts["changed"]))
	}
	if !rep.LeakCheck.OK {
		failed = append(failed, fmt.Sprintf("the leak check (%s)", leaks(rep.Counts["leaks"])))
	}
	if len(failed) > 0 {
		return errors.New(strings.Join(failed, " and ") + " failed")
	}
	return nil
}

// sampled is the leak check's values, and the inputs to render it with.
type sampled struct {
	values []templatise.Value
	inputs map[string]any
}

// sampleValues picks, for each string and int input given with --set, a
// different value for the leak check. Bool and enum inputs keep their
// values: other values would switch files on or off, or aren't allowed.
func sampleValues(m *templates.Manifest, given map[string]any, overrides []string) (sampled, error) {
	want := map[string]string{}
	for _, s := range overrides {
		k, v, ok := strings.Cut(s, "=")
		if !ok || k == "" {
			return sampled{}, fmt.Errorf("--sample %q: want key=value", s)
		}
		if _, ok := given[k]; !ok {
			return sampled{}, fmt.Errorf("--sample %s: only inputs given with --set have a value to replace", k)
		}
		want[k] = v
	}
	// First the values to vary, as the template prints them.
	type varied struct {
		in           templates.Input
		original     string
		n            int // an int input's value
		sample       string
		asked, isInt bool
	}
	var vs []varied
	for _, in := range m.Inputs {
		raw, ok := given[in.Name]
		original := fmt.Sprint(raw)
		if !ok || original == "" || in.Type == templates.TypeBool || len(in.Enum) > 0 {
			if _, asked := want[in.Name]; asked {
				return sampled{}, fmt.Errorf("--sample %s: the leak check doesn't vary bool, enum or empty inputs", in.Name)
			}
			continue
		}
		v := varied{in: in, isInt: in.Type == templates.TypeInt}
		if v.isInt {
			var err error
			if v.n, err = strconv.Atoi(original); err != nil {
				continue // Render already reported it
			}
			// As the template prints it: --set port=08081 renders 8081.
			original = strconv.Itoa(v.n)
		}
		v.original = original
		v.sample, v.asked = want[in.Name]
		if n, err := strconv.Atoi(v.sample); v.asked && v.isInt && err == nil {
			v.sample = strconv.Itoa(n)
		}
		vs = append(vs, v)
	}
	clash := func(sample string) (string, string, bool) {
		for _, o := range vs {
			if spelling, ok := overlap(sample, o.original); ok {
				return o.in.Name, spelling, true
			}
		}
		return "", "", false
	}

	// Then a sample for each that holds no spelling of any value being
	// varied, or the leak check would report that value wherever the input
	// is used. Made-up ints step past clashes (port 8080 with replicas 1
	// skips 8081); made-up strings are distinctive and digit-free.
	sv := sampled{inputs: maps.Clone(given)}
	for _, v := range vs {
		switch {
		case v.asked:
		case v.isInt:
			for k := 1; ; k++ {
				v.sample = strconv.Itoa(v.n + k)
				if _, _, bad := clash(v.sample); !bad || k == maxIntTries {
					break
				}
			}
		default:
			v.sample = "zq-" + strings.ReplaceAll(v.in.Name, "_", "-")
		}
		if other, spelling, bad := clash(v.sample); bad {
			what := fmt.Sprintf("--sample %s=%s", v.in.Name, v.sample)
			if !v.asked {
				what = fmt.Sprintf("input %s: the leak check's made-up value %q", v.in.Name, v.sample)
			}
			whose := other + "'s value"
			if other == v.in.Name {
				whose = "the original value"
			}
			return sampled{}, fmt.Errorf("%s contains %q, a spelling of %s, so the leak check would find it wherever %s is used; pass --sample %s=VALUE with a value that doesn't", what, spelling, whose, v.in.Name, v.in.Name)
		}
		sv.inputs[v.in.Name] = v.sample
		sv.values = append(sv.values, templatise.Value{Input: v.in.Name, Original: v.original, Sample: v.sample})
	}
	return sv, nil
}

// overlap reports a spelling of original inside a spelling of sample: a
// template writes the sample in any of them, so the leak check would find
// that one wherever the input is used.
func overlap(sample, original string) (string, bool) {
	for _, s := range templatise.Variants(sample) {
		for _, o := range templatise.Variants(original) {
			if strings.Contains(s, o) {
				return o, true
			}
		}
	}
	return "", false
}

func writeCompare(w io.Writer, rep compareReport) {
	p := func(format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }
	scope := "its tracked files (git)"
	if !rep.Git {
		scope = "every file except the built-in excludes (not a git repository)"
	}
	p("compared with %s: %s\n", rep.Source, scope)

	c := rep.Counts
	if rep.RoundTrip.OK {
		p("round trip: ok\n")
	} else {
		p("round trip: %d lost, %d extra, %d changed\n", c["lost"], c["extra"], c["changed"])
	}
	for _, f := range rep.RoundTrip.Lost {
		p("  lost     %s\n", f)
	}
	more(w, c["lost"])
	for _, f := range rep.RoundTrip.Extra {
		p("  extra    %s\n", f)
	}
	more(w, c["extra"])
	for _, ch := range rep.RoundTrip.Changed {
		if ch.Executable {
			p("  changed  %s: executable bit\n", ch.Path)
			continue
		}
		p("  changed  %s: line %d\n", ch.Path, ch.Line)
		p("             source:   %q\n", ch.Source)
		p("             rendered: %q\n", ch.Render)
	}
	more(w, c["changed"])

	var used []string
	for _, k := range slices.Sorted(maps.Keys(rep.samples)) {
		used = append(used, k+"="+rep.samples[k])
	}
	samples := ""
	if len(used) > 0 {
		samples = " (with " + strings.Join(used, ", ") + ")"
	}
	switch {
	case len(rep.values) == 0:
		p("leak check: nothing to check; give the string and int values in SRC with --set\n")
	case rep.LeakCheck.OK:
		p("leak check%s: ok\n", samples)
	default:
		p("leak check%s: %s\n", samples, leaks(c["leaks"]))
	}
	for _, l := range rep.LeakCheck.Leaks {
		where := l.Path
		if l.Line > 0 {
			where += ":" + strconv.Itoa(l.Line)
		} else {
			where += " (path)"
		}
		p("  %s  %q (%s)\n", where, l.Value, l.Input)
	}
	more(w, c["leaks"])
	if c["kept"] > 0 {
		p("  %d kept with --keep\n", c["kept"])
	}
	if len(rep.Skipped) > 0 {
		p("skipped:\n")
		for _, s := range rep.Skipped {
			p("  %s  (%s)\n", s.Path, s.Reason)
		}
		more(w, c["skipped"])
	}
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

func more(w io.Writer, total int) {
	if total > maxListed {
		_, _ = fmt.Fprintf(w, "  … and %d more\n", total-maxListed)
	}
}
