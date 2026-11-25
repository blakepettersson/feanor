package main

import (
	"strconv"
	"strings"
	"testing"

	"github.com/blakepettersson/feanor/internal/templatise"
)

// The report and its text are pure: built from a templatise.Report value.
func TestCompareReport(t *testing.T) {
	var rep templatise.Report
	rep.RoundTrip = templatise.RoundTrip{Lost: []string{}, Extra: []string{}, Changed: []templatise.Change{}}
	for i := range maxListed + 3 {
		rep.RoundTrip.Lost = append(rep.RoundTrip.Lost, "f"+strconv.Itoa(i))
	}
	rep.LeakCheck = templatise.LeakCheck{Leaks: []templatise.Leak{{Path: "a.go", Input: "name", Value: "BillingApi", Line: 0}}}
	rep.Values = []templatise.Value{{Input: "name", Original: "billing-api", Sample: "zq-name"}}

	v := newCompareReport("src", rep)
	if len(v.RoundTrip.Lost) != maxListed || v.Counts["lost"] != maxListed+3 || v.Skipped == nil {
		t.Errorf("capping: %d listed, count %d, skipped %v", len(v.RoundTrip.Lost), v.Counts["lost"], v.Skipped)
	}
	text := formatCompare(v)
	for _, want := range []string{"not a git repository", "round trip: 23 lost, 0 extra, 0 changed", "  … and 3 more", "leak check (with name=zq-name): 1 leak", `a.go (path)  "BillingApi" (name)`} {
		if !strings.Contains(text, want) {
			t.Errorf("text lacks %q:\n%s", want, text)
		}
	}
	if err := compareFailure(v); err == nil || err.Error() != "the round trip (23 lost, 0 extra, 0 changed) and the leak check (1 leak) failed" {
		t.Errorf("failure = %v", err)
	}
	if err := compareFailure(newCompareReport("src", templatise.Report{})); err != nil {
		t.Errorf("a clean report failed: %v", err)
	}
}

func TestWithSidecar(t *testing.T) {
	sc := templatise.Sidecar{
		Given:   map[string]string{"name": "billing-api", "port": "8081"},
		Samples: map[string]string{"name": "svc-a", "port": "9000"},
		Keeps:   []templatise.Keep{{Value: "payments", Path: "*.md"}},
	}
	// No --set: the sidecar's values; flags add to or override the rest.
	opts := withSidecar(templatise.Options{Samples: map[string]string{"port": "9001"}, Keeps: []templatise.Keep{{Value: "x", Path: "y"}}}, sc)
	if opts.Given["name"] != "billing-api" || opts.Samples["name"] != "svc-a" || opts.Samples["port"] != "9001" || len(opts.Keeps) != 2 {
		t.Errorf("opts = %+v", opts)
	}
	// --set wins whole: a different source's values.
	opts = withSidecar(templatise.Options{Given: map[string]any{"name": "other"}}, sc)
	if len(opts.Given) != 1 || opts.Given["name"] != "other" {
		t.Errorf("given = %v", opts.Given)
	}
	if sc.Samples["port"] != "9000" {
		t.Error("withSidecar changed the sidecar")
	}
}

func TestLeakHint(t *testing.T) {
	if h := leakHint(templatise.Leak{Value: "BillingAPI", Input: "name", Form: templatise.FormGo}); h != "  -> --spelling BillingAPI=name:go-initialisms, or --keep if it should stay" {
		t.Errorf("hint = %q", h)
	}
	if h := leakHint(templatise.Leak{Value: "BILLING API", Input: "name", Form: templatise.FormUpperSnake}); h != "  -> --spelling 'BILLING API=name:upper-snake', or --keep if it should stay" {
		t.Errorf("hint with a space = %q", h)
	}
	if h := leakHint(templatise.Leak{Value: "billing-api", Input: "name", Form: templatise.FormPlain}); h != "" {
		t.Errorf("the value itself: %q", h)
	}
	for in, want := range map[string]string{"ledger=name": "ledger=name", "Keeps the books=description": "'Keeps the books=description'", "it's=x": `'it'\''s=x'`} {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestSuggestionText(t *testing.T) {
	for _, tc := range []struct {
		s    templatise.Suggestions
		want string
	}{
		{templatise.Suggestions{Replace: []string{"ledger=name"}, ByHand: []string{"with_docker"}}, " --replace ledger=name (add with_docker to feanor.yaml by hand)"},
		{templatise.Suggestions{Replace: []string{}, ByHand: []string{"with_docker", "ratio"}}, " adding with_docker, ratio to feanor.yaml by hand"},
		{templatise.Suggestions{Replace: []string{"ledger=name"}, ByHand: []string{}}, " --replace ledger=name"},
	} {
		if got := suggestionText(tc.s); got != tc.want {
			t.Errorf("suggestionText(%+v) = %q, want %q", tc.s, got, tc.want)
		}
	}
}
