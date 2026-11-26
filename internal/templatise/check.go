package templatise

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/blakepettersson/feanor/internal/templates"
)

// maxIntTries bounds the search for a made-up int sample that clashes with
// no value; past it, the author picks one with --sample.
const maxIntTries = 1000

// Options are what the author says about the source.
type Options struct {
	// Given are the source's own input values (`--set`).
	Given map[string]any
	// Samples override the leak check's made-up values (`--sample`).
	Samples map[string]string
	// Keeps acknowledge values left in on purpose (`--keep`).
	Keeps []Keep
	// Fixed are inputs the leak check keeps at their values: those init
	// declared with --input, which replace nothing, so every occurrence of
	// the value in the source, a "3" or a word, would count as a leak.
	Fixed []string
	// Literals are texts the source keeps as they are (`--literal`): a
	// value inside one is no leak.
	Literals []string
}

// Report is the outcome of both checks.
type Report struct {
	Git       bool
	Skipped   []Skip
	RoundTrip RoundTrip
	LeakCheck LeakCheck
	// Values are what the leak check varied, and the samples it used.
	Values []Value
}

// OK reports whether both checks passed.
func (r Report) OK() bool { return r.RoundTrip.OK() && len(r.LeakCheck.Leaks) == 0 }

// Prepared is everything the checks need from the template and the author's
// options, worked out before the source tree is read, so a mistake in the
// inputs or flags is reported without reading it.
type Prepared struct {
	rendered, sampled *templates.Rendered
	values            []Value
	keeps             []Keep
	literals          []string
}

// Prepare renders t with the source's own values and with the leak check's
// samples. It is pure.
func Prepare(t *templates.Template, opts Options) (*Prepared, error) {
	rendered, err := templates.Render(t, opts.Given, funcs)
	if err != nil {
		return nil, err
	}
	s, err := Samples(t.Manifest, opts.Given, opts.Samples, opts.Fixed)
	if err != nil {
		return nil, err
	}
	sampled, err := templates.Render(t, s.Inputs, funcs)
	if err != nil {
		return nil, fmt.Errorf("render with the leak check's sample values: %w (pass --sample NAME=VALUE with values that fit)", err)
	}
	return &Prepared{rendered: rendered, sampled: sampled, values: s.Values, keeps: opts.Keeps, literals: sortLiterals(opts.Literals)}, nil
}

// Check runs the round trip and the leak check against src. It is pure: src
// is everything it knows about the source tree.
func (p *Prepared) Check(src *Source) Report {
	return Report{
		Git:       src.Git,
		Skipped:   src.Skipped,
		RoundTrip: Compare(src, p.rendered.Files),
		LeakCheck: Leaks(p.sampled.Files, p.values, p.keeps, p.literals),
		Values:    p.values,
	}
}

// Sampled is the leak check's values, and the inputs to render it with.
type Sampled struct {
	Values []Value
	Inputs map[string]any
}

// Samples picks, for each string and int input in given, a different value
// for the leak check, unless overrides names one. Bool and enum inputs keep
// their values: others would switch files on or off, or aren't allowed; so
// do the fixed inputs (Options.Fixed). No
// sample may hold a spelling of any value being varied, or the leak check
// would report that value wherever the input is used.
func Samples(m *templates.Manifest, given map[string]any, overrides map[string]string, fixed []string) (Sampled, error) {
	// Sorted, so the first bad override reported is the same every run.
	for _, k := range slices.Sorted(maps.Keys(overrides)) {
		if _, ok := given[k]; !ok {
			return Sampled{}, fmt.Errorf("--sample %s: only inputs given with --set have a value to replace", k)
		}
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
		if !ok || original == "" || in.Type == templates.TypeBool || len(in.Enum) > 0 || slices.Contains(fixed, in.Name) {
			if _, asked := overrides[in.Name]; asked {
				return Sampled{}, fmt.Errorf("--sample %s: the leak check doesn't vary bool, enum or empty inputs, or those declared with --input", in.Name)
			}
			continue
		}
		v := varied{in: in, isInt: in.Type == templates.TypeInt}
		if v.isInt {
			var err error
			if v.n, err = strconv.Atoi(original); err != nil {
				continue // rendering reports it
			}
			// As the template prints it: --set port=08081 renders 8081.
			original = strconv.Itoa(v.n)
		}
		v.original = original
		v.sample, v.asked = overrides[in.Name]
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

	// Then a sample for each. Made-up ints step past clashes (port 8080 with
	// replicas 1 skips 8081); made-up strings are distinctive and digit-free,
	// and end in an initialism so their camel and go-initialisms spellings
	// differ: the paths they render map back to one source spelling each.
	s := Sampled{Inputs: maps.Clone(given)}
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
			v.sample = "zq-" + strings.ReplaceAll(v.in.Name, "_", "-") + "-id"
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
			return Sampled{}, fmt.Errorf("%s contains %q, a spelling of %s, so the leak check would find it wherever %s is used; pass --sample %s=VALUE with a value that doesn't", what, spelling, whose, v.in.Name, v.in.Name)
		}
		s.Inputs[v.in.Name] = v.sample
		s.Values = append(s.Values, Value{Input: v.in.Name, Original: v.original, Sample: v.sample})
	}
	return s, nil
}

// overlap reports a spelling of original inside a spelling of sample: a
// template writes the sample in any of them, so the leak check would find
// that one wherever the input is used.
func overlap(sample, original string) (string, bool) {
	for _, s := range Variants(sample) {
		for _, o := range Variants(original) {
			if strings.Contains(s, o) {
				return o, true
			}
		}
	}
	return "", false
}
