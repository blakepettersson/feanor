package templatise

import (
	"strconv"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blakepettersson/feanor/internal/templates"
)

func TestSamples(t *testing.T) {
	m := &templates.Manifest{Inputs: []templates.Input{
		{Name: "name", Type: templates.TypeString},
		{Name: "replicas", Type: templates.TypeInt},
		{Name: "port", Type: templates.TypeInt},
	}}

	// A made-up string sample holds no digits, so a small int stays checkable.
	sv, err := Samples(m, map[string]any{"name": "billing-api", "replicas": "3", "port": "8080"}, nil, nil)
	require.NoError(t, err)
	want := []Value{
		{Input: "name", Original: "billing-api", Sample: "zq-name-id"},
		{Input: "replicas", Original: "3", Sample: "4"},
		{Input: "port", Original: "8080", Sample: "8081"},
	}
	assert.Equal(t, want, sv.Values)

	// A made-up int steps past values it would contain: 8081 holds
	// replicas' 1, and 8082 doesn't.
	sv, err = Samples(m, map[string]any{"name": "billing-api", "replicas": "1", "port": "8080"}, nil, nil)
	require.NoError(t, err, "stepping past a clash")
	assert.Equal(t, "8082", sv.Values[2].Sample, "stepping past a clash")
	assert.Equal(t, "2", sv.Values[1].Sample, "stepping past a clash")

	// With a value per digit, every made-up int clashes: it gives up and
	// asks for --sample rather than search forever.
	digits := &templates.Manifest{Inputs: []templates.Input{{Name: "port", Type: templates.TypeInt}}}
	given := map[string]any{"port": "8080"}
	for d := range 10 {
		name := "d" + string(rune('a'+d))
		digits.Inputs = append(digits.Inputs, templates.Input{Name: name, Type: templates.TypeString})
		given[name] = strconv.Itoa(d)
	}
	_, err = Samples(digits, given, nil, nil)
	require.ErrorContains(t, err, "pass --sample port=VALUE", "no int fits")

	// An int sample is compared as the template prints it.
	sv, err = Samples(m, map[string]any{"name": "billing-api", "port": "8080"}, map[string]string{"port": "09090"}, nil)
	require.NoError(t, err, "--sample port=09090")
	assert.Equal(t, "9090", sv.Values[1].Sample, "--sample port=09090")

	for _, tc := range []struct {
		given     map[string]any
		overrides map[string]string
		want      string
	}{
		// replicas' value 2 is inside name's sample svc-2.
		{map[string]any{"name": "billing", "replicas": "2"}, map[string]string{"name": "svc-2"}, "a spelling of replicas's value"},
		// A made-up string can still hold a value; then the user picks one.
		{map[string]any{"name": "zq", "replicas": "2"}, nil, "pass --sample name=VALUE"},
	} {
		_, err := Samples(m, tc.given, tc.overrides, nil)
		assert.ErrorContains(t, err, tc.want, "%v %v", tc.given, tc.overrides)
	}
}

// Check needs no file system or git: a Source and a template are values.
func TestCheck(t *testing.T) {
	tpl, err := templates.Load(fstest.MapFS{
		"feanor.yaml":          {Data: []byte("name: svc\nversion: 0.1.0\nrepo: {name: \"{{ .name }}\"}\ninputs:\n  - {name: name, type: string, required: true}\n")},
		"files/README.md.tmpl": {Data: []byte("# {{ .name }}\nBillingApi client\n")},
		"files/run.sh":         {Data: []byte("#!/bin/sh\n"), Mode: 0o755},
	})
	require.NoError(t, err)
	src := &Source{Git: true, Files: map[string]File{
		"README.md": {Content: []byte("# billing-api\nBillingApi client\n")},
		"run.sh":    {Content: []byte("#!/bin/sh\n"), Executable: true},
	}, Skipped: []Skip{{Path: "link", Reason: "symlink"}}}

	check := func(tp *templates.Template, opts Options) (Report, error) {
		p, err := Prepare(tp, opts)
		if err != nil {
			return Report{}, err
		}
		return p.Check(src), nil
	}
	rep, err := check(tpl, Options{Given: map[string]any{"name": "billing-api"}})
	require.NoError(t, err)
	assert.True(t, rep.RoundTrip.OK(), "round trip = %+v", rep.RoundTrip)
	assert.True(t, rep.Git, "git")
	assert.Len(t, rep.Skipped, 1)
	wantLeak := []Leak{{Path: "README.md", Input: "name", Value: "BillingApi", Form: FormCamel, Line: 2}}
	assert.Equal(t, wantLeak, rep.LeakCheck.Leaks)
	assert.False(t, rep.OK(), "a leak fails the check")
	assert.Equal(t, []Value{{Input: "name", Original: "billing-api", Sample: "zq-name-id"}}, rep.Values)

	rep, err = check(tpl, Options{Given: map[string]any{"name": "billing-api"}, Keeps: []Keep{{Value: "BillingApi", Path: "*.md"}}})
	require.NoError(t, err, "with --keep")
	assert.True(t, rep.OK(), "with --keep: %+v", rep)
	assert.Equal(t, 1, rep.LeakCheck.Kept, "with --keep")

	// A sample the template's pattern rejects says to pass --sample.
	strict, err := templates.Load(fstest.MapFS{
		"feanor.yaml":     {Data: []byte("name: svc\nversion: 0.1.0\nrepo: {name: x}\ninputs:\n  - {name: name, type: string, pattern: '^[a-z]+$'}\n")},
		"files/README.md": {Data: []byte("x")},
	})
	require.NoError(t, err)
	_, err = Prepare(strict, Options{Given: map[string]any{"name": "billing"}})
	require.ErrorContains(t, err, "pass --sample", "pattern rejects the sample")
	// The source's own values are checked first, as rendering checks them.
	_, err = Prepare(strict, Options{Given: map[string]any{"name": "Billing"}})
	require.Error(t, err, "an invalid own value")
	assert.NotContains(t, err.Error(), "sample", "an invalid own value")
}
