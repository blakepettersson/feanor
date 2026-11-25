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
