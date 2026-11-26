package templatise

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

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
	if err != nil {
		t.Fatal(err)
	}
	want := []Value{
		{Input: "name", Original: "billing-api", Sample: "zq-name-id"},
		{Input: "replicas", Original: "3", Sample: "4"},
		{Input: "port", Original: "8080", Sample: "8081"},
	}
	if !slices.Equal(sv.Values, want) {
		t.Errorf("values = %+v, want %+v", sv.Values, want)
	}

	// A made-up int steps past values it would contain: 8081 holds
	// replicas' 1, and 8082 doesn't.
	sv, err = Samples(m, map[string]any{"name": "billing-api", "replicas": "1", "port": "8080"}, nil, nil)
	if err != nil || sv.Values[2].Sample != "8082" || sv.Values[1].Sample != "2" {
		t.Errorf("stepping past a clash: %+v, %v", sv.Values, err)
	}

	// With a value per digit, every made-up int clashes: it gives up and
	// asks for --sample rather than search forever.
	digits := &templates.Manifest{Inputs: []templates.Input{{Name: "port", Type: templates.TypeInt}}}
	given := map[string]any{"port": "8080"}
	for d := range 10 {
		name := "d" + string(rune('a'+d))
		digits.Inputs = append(digits.Inputs, templates.Input{Name: name, Type: templates.TypeString})
		given[name] = strconv.Itoa(d)
	}
	if _, err := Samples(digits, given, nil, nil); err == nil || !strings.Contains(err.Error(), "pass --sample port=VALUE") {
		t.Errorf("no int fits: %v", err)
	}

	// An int sample is compared as the template prints it.
	sv, err = Samples(m, map[string]any{"name": "billing-api", "port": "8080"}, map[string]string{"port": "09090"}, nil)
	if err != nil || sv.Values[1].Sample != "9090" {
		t.Errorf("--sample port=09090: %+v, %v", sv.Values, err)
	}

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
		if _, err := Samples(m, tc.given, tc.overrides, nil); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v %v: error %v, want %q", tc.given, tc.overrides, err, tc.want)
		}
	}
}

// Check needs no file system or git: a Source and a template are values.
func TestCheck(t *testing.T) {
	tpl, err := templates.Load(fstest.MapFS{
		"feanor.yaml":          {Data: []byte("name: svc\nversion: 0.1.0\nrepo: {name: \"{{ .name }}\"}\ninputs:\n  - {name: name, type: string, required: true}\n")},
		"files/README.md.tmpl": {Data: []byte("# {{ .name }}\nBillingApi client\n")},
		"files/run.sh":         {Data: []byte("#!/bin/sh\n"), Mode: 0o755},
	})
	if err != nil {
		t.Fatal(err)
	}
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
	if err != nil {
		t.Fatal(err)
	}
	if !rep.RoundTrip.OK() || !rep.Git || len(rep.Skipped) != 1 {
		t.Errorf("round trip = %+v, git %v, skipped %v", rep.RoundTrip, rep.Git, rep.Skipped)
	}
	wantLeak := []Leak{{Path: "README.md", Input: "name", Value: "BillingApi", Form: FormCamel, Line: 2}}
	if !slices.Equal(rep.LeakCheck.Leaks, wantLeak) || rep.OK() {
		t.Errorf("leaks = %+v, OK %v; want %+v", rep.LeakCheck.Leaks, rep.OK(), wantLeak)
	}
	if want := []Value{{Input: "name", Original: "billing-api", Sample: "zq-name-id"}}; !slices.Equal(rep.Values, want) {
		t.Errorf("values = %+v", rep.Values)
	}

	rep, err = check(tpl, Options{Given: map[string]any{"name": "billing-api"}, Keeps: []Keep{{Value: "BillingApi", Path: "*.md"}}})
	if err != nil || !rep.OK() || rep.LeakCheck.Kept != 1 {
		t.Errorf("with --keep: %+v, %v", rep, err)
	}

	// A sample the template's pattern rejects says to pass --sample.
	strict, err := templates.Load(fstest.MapFS{
		"feanor.yaml":     {Data: []byte("name: svc\nversion: 0.1.0\nrepo: {name: x}\ninputs:\n  - {name: name, type: string, pattern: '^[a-z]+$'}\n")},
		"files/README.md": {Data: []byte("x")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Prepare(strict, Options{Given: map[string]any{"name": "billing"}}); err == nil || !strings.Contains(err.Error(), "pass --sample") {
		t.Errorf("pattern rejects the sample: %v", err)
	}
	// The source's own values are checked first, as rendering checks them.
	if _, err := Prepare(strict, Options{Given: map[string]any{"name": "Billing"}}); err == nil || strings.Contains(err.Error(), "sample") {
		t.Errorf("an invalid own value: %v", err)
	}
}
