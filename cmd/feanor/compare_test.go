package main

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
	assert.Len(t, v.RoundTrip.Lost, maxListed, "capping")
	assert.Equal(t, maxListed+3, v.Counts["lost"], "capping")
	assert.NotNil(t, v.Skipped, "capping")
	text := formatCompare(v)
	for _, want := range []string{"not a git repository", "round trip: 23 lost, 0 extra, 0 changed", "  … and 3 more", "leak check (with name=zq-name): 1 leak", `a.go (path)  "BillingApi" (name)`} {
		assert.Contains(t, text, want)
	}
	require.EqualError(t, compareFailure(v), "the round trip (23 lost, 0 extra, 0 changed) and the leak check (1 leak) failed")
	assert.NoError(t, compareFailure(newCompareReport("src", templatise.Report{})), "a clean report")
}

func TestWithSidecar(t *testing.T) {
	sc := templatise.Sidecar{
		Given:   map[string]string{"name": "billing-api", "port": "8081"},
		Samples: map[string]string{"name": "svc-a", "port": "9000"},
		Keeps:   []templatise.Keep{{Value: "payments", Path: "*.md"}},
	}
	// No --set: the sidecar's values; flags add to or override the rest.
	opts := withSidecar(templatise.Options{Samples: map[string]string{"port": "9001"}, Keeps: []templatise.Keep{{Value: "x", Path: "y"}}}, sc)
	assert.Equal(t, "billing-api", opts.Given["name"])
	assert.Equal(t, "svc-a", opts.Samples["name"])
	assert.Equal(t, "9001", opts.Samples["port"])
	assert.Len(t, opts.Keeps, 2)
	// --set wins whole: a different source's values.
	opts = withSidecar(templatise.Options{Given: map[string]any{"name": "other"}}, sc)
	assert.Equal(t, map[string]any{"name": "other"}, opts.Given)
	assert.Equal(t, "9000", sc.Samples["port"], "withSidecar changed the sidecar")
}

func TestLeakHint(t *testing.T) {
	assert.Equal(t, "  -> --spelling BillingAPI=name:go-initialisms, or --keep if it should stay", leakHint(templatise.Leak{Value: "BillingAPI", Input: "name", Form: templatise.FormGo}))
	assert.Equal(t, "  -> --spelling 'BILLING API=name:upper-snake', or --keep if it should stay", leakHint(templatise.Leak{Value: "BILLING API", Input: "name", Form: templatise.FormUpperSnake}), "hint with a space")
	assert.Empty(t, leakHint(templatise.Leak{Value: "billing-api", Input: "name", Form: templatise.FormPlain}), "the value itself")
	for in, want := range map[string]string{"ledger=name": "ledger=name", "Keeps the books=description": "'Keeps the books=description'", "it's=x": `'it'\''s=x'`} {
		assert.Equal(t, want, shellQuote(in), "shellQuote(%q)", in)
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
		assert.Equal(t, tc.want, suggestionText(tc.s), "suggestionText(%+v)", tc.s)
	}
}
