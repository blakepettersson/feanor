package templatise

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blakepettersson/feanor/internal/templates"
)

func TestParseReplace(t *testing.T) {
	for in, want := range map[string]Replacement{
		"billing-api=name":                {Value: "billing-api", Input: "name", Type: templates.TypeString},
		"8081=port:int":                   {Value: "8081", Input: "port", Type: templates.TypeInt},
		"https://x.example/?a=b=endpoint": {Value: "https://x.example/?a=b", Input: "endpoint", Type: templates.TypeString},
		"db:5432=dsn:string":              {Value: "db:5432", Input: "dsn", Type: templates.TypeString},
	} {
		got, err := ParseReplace(in)
		require.NoError(t, err, "ParseReplace(%q)", in)
		assert.Equal(t, want, got, "ParseReplace(%q)", in)
	}
	for in, want := range map[string]string{
		"billing":           "want VALUE=INPUT",
		"=name":             "want VALUE=INPUT",
		"billing=":          "want VALUE=INPUT",
		"true=docker:bool":  "takes --input NAME:bool=VALUE",
		"eighty=port:int":   "not an int",
		"08081=port:int":    "leading zeros",
		"+8081=port:int":    "no sign",
		"billing=name:list": "not \"list\"",
		"billing=Service":   "input names are",
		"billing=my-name":   "input names are",
	} {
		_, err := ParseReplace(in)
		assert.ErrorContains(t, err, want, "ParseReplace(%q)", in)
	}
}

// A rewrite is right when rendering it with the original values gives the
// original text back, through the real template engine.
func TestRewriteRoundTrips(t *testing.T) {
	// Shortest first, so only sorting puts billing-api ahead of billing.
	reps := []Replacement{
		{Value: "billing", Input: "team", Type: templates.TypeString},
		{Value: "billing-api", Input: "name", Type: templates.TypeString},
		{Value: "8081", Input: "port", Type: templates.TypeInt},
	}
	rs, err := checkReplacements(append(reps, Replacement{Value: "x", Input: "unused"}), nil)
	sorted, given := rs.reps, rs.given
	require.NoError(t, err)
	for _, text := range []string{
		"service billing-api, team billing",
		"${billing-api}",                 // a lone brace right before a value
		"{{ .Values.billing }} and {{",   // Go or Helm template text already there
		"{{{billing-api}}}",              // both at once
		"{ billing-api }",                // a brace not right before it
		"port 8081, sha a8081f, 98081",   // digits inside a hex run stay
		"}}{{}}billing}}",                // closing braces need nothing
		"\"quoted\" `back` \\ billing\n", // nothing else is special
	} {
		out := rewrite(text, sorted, nil)
		got := renderString(t, out, given)
		assert.Equal(t, text, got, "rewrite(%q) = %q, which renders differently", text, out)
	}
	// Longest first: billing-api isn't billing plus "-api".
	assert.Equal(t, "{{ .name }}", rewrite("billing-api", sorted, nil), "longest first")
	// Digits inside a hex run are left; on their own they're replaced.
	assert.Equal(t, "@a8081f :{{ .port }}", rewrite("@a8081f :8081", sorted, nil), "hex run")
}

// count agrees with rewrite on what gets replaced: a "{{" in the text is
// escaped whole, so a value starting with "{" doesn't match inside it.
func TestCountAgreesWithRewrite(t *testing.T) {
	reps := []Replacement{{Value: "{name}", Input: "name"}}
	for text, want := range map[string]int{"{{name}": 0, "x{name}": 1, "{name}{name}": 2} {
		assert.Equal(t, want, count([]byte(text), reps, nil).values["{name}"], "count(%q)", text)
		assert.Equal(t, want, strings.Count(rewrite(text, reps, nil), "{{ .name }}"), "rewrite(%q) replaced", text)
	}
}

func TestSidecarPathIsAbsolute(t *testing.T) {
	wd, err := os.Getwd()
	require.NoError(t, err)
	assert.Equal(t, wd+".init.json", SidecarPath("."), `SidecarPath(".")`)
}

// renderString renders text as a one-file template with the given values.
func renderString(t *testing.T, text string, given map[string]any) string {
	t.Helper()
	var inputs strings.Builder
	for k := range given {
		inputs.WriteString("  - {name: " + k + ", type: string}\n")
	}
	p := InitPlan{Files: []OutFile{
		{Path: "feanor.yaml", Content: []byte("name: t\nversion: 0.1.0\nrepo: {name: x}\ninputs:\n" + inputs.String())},
		{Path: "files/out.txt.tmpl", Content: []byte(text)},
	}}
	tpl, err := p.Load()
	require.NoError(t, err)
	r, err := templates.Render(tpl, given, funcs)
	require.NoError(t, err, "render %q", text)
	for _, f := range r.Files {
		if f.Path == "out.txt" {
			return string(f.Content)
		}
	}
	t.Fatalf("no out.txt in %v", r.Files)
	return ""
}

func source(files map[string]string) *Source {
	src := &Source{Git: true, Files: map[string]File{}}
	for p, c := range files {
		src.Files[p] = File{Content: []byte(c), Executable: strings.HasSuffix(p, ".sh")}
	}
	return src
}

func TestPlanInit(t *testing.T) {
	src := source(map[string]string{
		"README.md":                  "# billing-api\nOwned by payments.\n",
		"billing-api/main.go":        "package main // billing-api\n",
		"run.sh":                     "#!/bin/sh\nexec billing-api\n",
		"LICENSE":                    "MIT\n",
		"go.sum":                     "example.com/billing-api v1.0.0 h1:abc=\n",
		"logo.png":                   "\x89PNG\x00billing-api",
		"chart/values.yaml.tmpl":     "image: {{ .Values.image }}\n",
		"{{cookiecutter.x}}/keep.md": "kept\n",
		"icon.tmpl":                  "\x00binary named .tmpl",
		"deploy/eu-west/notes.txt":   "plain\n",
	})
	plan, err := PlanInit(src, InitOptions{Name: "billing", Replacements: []Replacement{
		{Value: "billing-api", Input: "name", Type: templates.TypeString},
		{Value: "payments", Input: "owner", Type: templates.TypeString},
		{Value: "nowhere", Input: "region", Type: templates.TypeString},
		{Value: "eu-west", Input: "region2", Type: templates.TypeString},
	}})
	require.NoError(t, err)
	// Only paths a replacement changed: the escaped {{cookiecutter.x}} isn't.
	assert.Equal(t, []Rename{
		{From: "billing-api/main.go", To: "{{ .name }}/main.go"},
		{From: "deploy/eu-west/notes.txt", To: "deploy/{{ .region2 }}/notes.txt"},
	}, plan.Renamed)
	files := map[string]OutFile{}
	for _, f := range plan.Files {
		files[f.Path] = f
	}
	for path, want := range map[string]string{
		"files/README.md.tmpl":                     "# {{ .name }}\nOwned by {{ .owner }}.\n",
		"files/{{ .name }}/main.go.tmpl":           "package main // {{ .name }}\n",
		"files/LICENSE":                            "MIT\n",                                    // nothing to replace: copied
		"files/go.sum":                             "example.com/billing-api v1.0.0 h1:abc=\n", // a lockfile: copied
		"files/logo.png":                           "\x89PNG\x00billing-api",                   // binary: copied
		"files/chart/values.yaml.tmpl.tmpl":        `image: {{ "{{" }} .Values.image }}` + "\n",
		`files/{{ "{{" }}cookiecutter.x}}/keep.md`: "kept\n",
		`files/icon.tmpl{{ "" }}`:                  "\x00binary named .tmpl", // copied, and not rendered
	} {
		assert.Contains(t, files, path)
		assert.Equal(t, want, string(files[path].Content), path)
	}
	assert.True(t, files["files/run.sh.tmpl"].Executable, "run.sh executable")
	assert.False(t, files["files/LICENSE"].Executable, "LICENSE executable")
	assert.Equal(t, []string{"go.sum"}, plan.Lockfiles)
	assert.Contains(t, plan.Rewritten, "chart/values.yaml.tmpl")
	assert.NotContains(t, plan.Rewritten, "LICENSE")
	// README, main.go and run.sh contents; paths aren't counted.
	assert.Equal(t, 3, hitCount(plan.Hits, "billing-api"), "billing-api hits: %+v", plan.Hits)
	assert.True(t, slices.ContainsFunc(plan.Warnings, func(w string) bool { return strings.Contains(w, `"nowhere" (region) appears in no rewritten file`) }), "warnings = %v", plan.Warnings)
	// A value replaced only in a path is reported as such, and was used: no
	// warning.
	require.Len(t, plan.PathsOnly, 1)
	assert.Equal(t, "eu-west", plan.PathsOnly[0].Value)
	assert.False(t, slices.ContainsFunc(plan.Warnings, func(w string) bool { return strings.Contains(w, `"eu-west"`) }), "warnings = %v", plan.Warnings)
	// Nor is a directory's name counted once per file under it.
	many := map[string]string{"README.md": "billing-api\n"}
	for i := range frequentValue + 1 {
		many[fmt.Sprintf("eu-west/%d.txt", i)] = "plain\n"
	}
	manyPlan, err := PlanInit(source(many), InitOptions{Name: "billing", Replacements: []Replacement{
		{Value: "billing-api", Input: "name", Type: templates.TypeString},
		{Value: "eu-west", Input: "region", Type: templates.TypeString},
	}})
	require.NoError(t, err)
	assert.False(t, slices.ContainsFunc(manyPlan.Warnings, func(w string) bool { return strings.Contains(w, `"eu-west"`) }), "one directory warned as frequent: %v", manyPlan.Warnings)

	// The plan loads, and reproduces its source.
	rep, err := CheckPlan(plan, src, nil, nil)
	require.NoError(t, err)
	assert.True(t, rep.RoundTrip.OK(), "round trip = %+v", rep.RoundTrip)
	// The binary still holds the name, and the leak check says so; the
	// lockfile does too, by design, so it isn't a leak (it is listed above).
	var leaked []string
	for _, l := range rep.LeakCheck.Leaks {
		leaked = append(leaked, l.Path)
	}
	assert.Equal(t, []string{"logo.png"}, leaked, "leaks")
}

func hitCount(hits []Hit, value string) int {
	n := 0
	for _, h := range hits {
		if h.Value == value {
			n += h.Count
		}
	}
	return n
}

func TestPlanInitRefuses(t *testing.T) {
	src := source(map[string]string{"README.md": "billing-api"})
	for _, tc := range []struct {
		reps []Replacement
		want string
	}{
		{[]Replacement{{Value: "payments", Input: "owner"}}, "for the input name"},
		{[]Replacement{{Value: "billing-api", Input: "name"}, {Value: "billing", Input: "name"}}, "declared twice"},
		{[]Replacement{{Value: "billing-api", Input: "name"}, {Value: "billing-api", Input: "other"}}, "given twice"},
		{[]Replacement{{Value: "", Input: "name"}}, "empty"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			_, err := PlanInit(src, InitOptions{Name: "x", Replacements: tc.reps})
			require.ErrorContains(t, err, tc.want, "%+v", tc.reps)
		})
	}
	// An input name that isn't one is quoted in feanor.yaml, so the loader
	// names it rather than reading a YAML comment.
	plan, err := PlanInit(src, InitOptions{Name: "x", Replacements: []Replacement{
		{Value: "billing-api", Input: "name", Type: templates.TypeString},
		{Value: "billing", Input: "a#b", Type: templates.TypeString},
	}})
	require.NoError(t, err)
	_, err = CheckPlan(plan, src, nil, nil)
	require.ErrorContains(t, err, `"a#b"`, "bad input name")
	// A template name the loader refuses fails the check, not the plan.
	plan, err = PlanInit(src, InitOptions{Name: "Bad Name", Replacements: []Replacement{{Value: "billing-api", Input: "name", Type: templates.TypeString}}})
	require.NoError(t, err)
	_, err = CheckPlan(plan, src, nil, nil)
	assert.ErrorContains(t, err, "doesn't load", "bad name")
}

func TestManifest(t *testing.T) {
	opts := InitOptions{Name: "svc", Title: "Svc", Replacements: []Replacement{
		{Value: "Billing_API", Input: "name", Type: templates.TypeString}, // GitHub allows it; the standard pattern doesn't
		{Value: "Payments Team", Input: "owner", Type: templates.TypeString},
		{Value: "8081", Input: "port", Type: templates.TypeInt},
	}}
	rs, err := checkReplacements(opts.Replacements, nil)
	given := rs.given
	require.NoError(t, err)
	b, warnings := manifestFor(opts, given)
	m, err := templates.ParseManifest(b)
	require.NoError(t, err, "%s", b)
	assert.Equal(t, "svc", m.Name)
	assert.Equal(t, "Svc", m.Title)
	assert.Equal(t, "0.1.0", m.Version)
	require.Len(t, m.Inputs, 3)
	assert.Empty(t, m.Inputs[0].Pattern)
	assert.Empty(t, m.Repo.Teams)
	assert.Equal(t, templates.TypeInt, m.Inputs[2].Type, "port")
	assert.Equal(t, "8081", fmt.Sprint(m.Inputs[2].Example), "port")
	require.Len(t, warnings, 3)
	assert.Contains(t, warnings[0], "no pattern")
	assert.Contains(t, warnings[2], "repo.teams left out")

	// Values that fit get the standard patterns and the team.
	opts.Replacements[0].Value, opts.Replacements[1].Value = "billing-api", "payments"
	rs, _ = checkReplacements(opts.Replacements, nil)
	given = rs.given
	b, warnings = manifestFor(opts, given)
	m, err = templates.ParseManifest(b)
	require.NoError(t, err)
	assert.NotEmpty(t, m.Inputs[0].Pattern, "name's pattern")
	assert.NotEmpty(t, m.Inputs[1].Pattern, "owner's pattern")
	assert.Len(t, m.Repo.Teams, 1)
	assert.Empty(t, warnings)
}

func TestWritePlan(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tpl")
	plan := InitPlan{Files: []OutFile{
		{Path: "feanor.yaml", Content: []byte("name: x\n")},
		{Path: "files/bin/run.sh", Content: []byte("#!/bin/sh\n"), Executable: true},
	}}
	sc := Sidecar{Source: "/src", Given: map[string]string{"name": "x"}, Keeps: []Keep{{Value: "a", Path: "b"}}}
	require.NoError(t, WritePlan(dir, plan, sc))
	info, err := os.Stat(filepath.Join(dir, "files/bin/run.sh"))
	require.NoError(t, err)
	assert.NotZero(t, info.Mode().Perm()&0o111, "run.sh isn't executable")
	var got Sidecar
	b, _ := os.ReadFile(dir + ".init.json")
	require.NoError(t, json.Unmarshal(b, &got))
	assert.Equal(t, "/src", got.Source)
	assert.Equal(t, "x", got.Given["name"])
	require.NotEmpty(t, got.Keeps)
	assert.Equal(t, sc.Keeps[0], got.Keeps[0])

	// A rerun replaces it whole: a file the new plan lacks is gone.
	require.NoError(t, WritePlan(dir, InitPlan{Files: plan.Files[:1]}, sc))
	_, err = os.Stat(filepath.Join(dir, "files"))
	require.ErrorIs(t, err, os.ErrNotExist, "rerun kept an old file")

	// A write that fails leaves the previous template in place, and no
	// temporary directory behind.
	bad := InitPlan{Files: []OutFile{plan.Files[0], {Path: "feanor.yaml/x", Content: []byte("x")}}}
	require.Error(t, WritePlan(dir, bad, sc), "a write that can't succeed succeeded")
	_, err = os.Stat(filepath.Join(dir, "feanor.yaml"))
	require.NoError(t, err, "the previous template is gone")
	left, _ := filepath.Glob(filepath.Join(filepath.Dir(dir), ".tpl.init-*"))
	assert.Empty(t, left, "left behind")

	// A rerun from inside the template, as ".", replaces it too.
	t.Chdir(dir)
	require.NoError(t, WritePlan(".", plan, sc), "rerun as .")
	_, err = os.Stat(filepath.Join(dir, "files/bin/run.sh"))
	require.NoError(t, err, "rerun as . didn't write")

	// A file in OUT's place is never removed.
	file := filepath.Join(t.TempDir(), "f")
	write(t, filepath.Dir(file), "f", "mine", 0o644)
	write(t, filepath.Dir(file), "f.init.json", "{}", 0o644)
	require.ErrorContains(t, WritePlan(file, plan, sc), "not a directory", "a file")

	// A directory init didn't make is left alone.
	other := t.TempDir()
	write(t, other, "mine.txt", "keep me", 0o644)
	require.ErrorContains(t, WritePlan(other, plan, sc), "already exists", "an existing directory")
	b, err = os.ReadFile(filepath.Join(other, "mine.txt"))
	require.NoError(t, err)
	assert.Equal(t, "keep me", string(b), "mine.txt")
}

func TestParseInput(t *testing.T) {
	for in, want := range map[string]Replacement{
		"owner=platform-team":             {Value: "platform-team", Input: "owner", Type: templates.TypeString},
		"replicas:int=3":                  {Value: "3", Input: "replicas", Type: templates.TypeInt},
		"with_docker:bool=false":          {Value: "false", Input: "with_docker", Type: templates.TypeBool},
		"endpoint=https://x.example/?a=b": {Value: "https://x.example/?a=b", Input: "endpoint", Type: templates.TypeString},
	} {
		got, err := ParseInput(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	for _, bad := range []string{"owner", "=x", "owner=", "replicas:int=03", "flag:bool=yes", "x:float=1", "my flag=x", "Owner=x", "with-docker:bool=true"} {
		_, err := ParseInput(bad)
		assert.ErrorContains(t, err, "--input", bad)
	}
}

func TestParseInputName(t *testing.T) {
	_, err := ParseInput("name=ledger")
	assert.ErrorContains(t, err, "comes from --replace", "--input name")
}

// An --input declares an input whose value isn't in the source: the
// manifest has it, the checks render with its value, nothing is replaced.
func TestPlanInitInputs(t *testing.T) {
	src := &Source{Files: map[string]File{"README.md": {Content: []byte("# guestbook\n")}}}
	opts := InitOptions{
		Name:         "guestbook",
		Replacements: []Replacement{{Value: "guestbook", Input: "name", Type: templates.TypeString}},
		Inputs: []Replacement{
			{Value: "platform-team", Input: "owner", Type: templates.TypeString},
			{Value: "true", Input: "with_docker", Type: templates.TypeBool},
			{Value: "3", Input: "replicas", Type: templates.TypeInt},
		},
	}
	plan, err := PlanInit(src, opts)
	require.NoError(t, err)
	want := map[string]any{"name": "guestbook", "owner": "platform-team", "with_docker": "true", "replicas": "3"}
	assert.Equal(t, fmt.Sprint(want), fmt.Sprint(plan.Given), "given")
	tpl, err := plan.Load()
	require.NoError(t, err)
	inputs := map[string]templates.Input{}
	for _, in := range tpl.Manifest.Inputs {
		inputs[in.Name] = in
	}
	owner := inputs["owner"]
	assert.True(t, owner.Required, "owner required")
	assert.Equal(t, ownerPattern, owner.Pattern, "owner")
	assert.Equal(t, any("platform-team"), owner.Example, "owner")
	assert.Equal(t, templates.TypeBool, inputs["with_docker"].Type, "with_docker")
	assert.Equal(t, any(true), inputs["with_docker"].Example, "with_docker")
	assert.Equal(t, templates.TypeInt, inputs["replicas"].Type, "replicas")
	assert.Equal(t, "3", fmt.Sprint(inputs["replicas"].Example), "replicas")
	assert.Len(t, tpl.Manifest.Repo.Teams, 1, "an --input owner that is a team slug gets team access")
	assert.Equal(t, []string{"README.md"}, plan.Rewritten)
	assert.Empty(t, plan.Warnings)
	rep, err := CheckPlan(plan, src, nil, nil)
	require.NoError(t, err, "checks")
	assert.True(t, rep.OK(), "checks: %+v", rep)
	// The leak check keeps --input values fixed, so a "3" or a word in the
	// source is no leak; a string value long enough to mean something is a
	// warning, since it may be a use the template should print.
	leaky := &Source{Files: map[string]File{
		"README.md":  {Content: []byte("# guestbook, by platform-team\n")},
		"deploy.yml": {Content: []byte("replicas: 3\nversion: 3\n")},
		"env.sh":     {Content: []byte("TEAM=PLATFORM_TEAM\n")},
	}}
	plan, err = PlanInit(leaky, opts)
	require.NoError(t, err)
	assert.Equal(t, []string{"owner", "with_docker", "replicas"}, plan.Fixed)
	rep, err = CheckPlan(plan, leaky, nil, nil)
	require.NoError(t, err, "--input values in the source")
	assert.True(t, rep.OK(), "--input values in the source failed the checks: %+v", rep.LeakCheck)
	assert.Equal(t, []string{`--input owner=platform-team: "platform-team", in some spelling, is left in 2 SRC file(s) (first README.md); if those are uses of owner, make it --replace platform-team=owner`}, plan.Warnings)
	// An --input can't share a value, in any spelling, with a --replace.
	for _, v := range []string{"guestbook", "Guestbook", "GUESTBOOK"} {
		shared := opts
		shared.Inputs = []Replacement{{Value: v, Input: "owner", Type: templates.TypeString}}
		_, err := PlanInit(src, shared)
		require.ErrorContains(t, err, "by hand", "an --input sharing name's value %q", v)
	}
	for _, tc := range []struct {
		inputs []Replacement
		want   string
	}{
		{[]Replacement{{Value: "x", Input: "name"}}, "comes from --replace"},
		{[]Replacement{{Value: "x", Input: "owner"}, {Value: "y", Input: "owner"}}, "declared twice"},
		{[]Replacement{{Value: "true", Input: "flag", Type: templates.TypeBool}, {Value: "false", Input: "flag", Type: templates.TypeBool}}, "--input flag:bool=false: input flag is declared twice"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			o := opts
			o.Inputs = tc.inputs
			_, err := PlanInit(src, o)
			require.ErrorContains(t, err, tc.want, "%v", tc.inputs)
		})
	}
	o := opts
	o.Replacements = append(slices.Clone(o.Replacements), Replacement{Value: "guestbook-team", Input: "owner", Type: templates.TypeString})
	_, err = PlanInit(src, o)
	assert.ErrorContains(t, err, "declared twice", "an --input a --replace declares")
}

// A literal is copied as it is, values and all, in contents and paths, and
// the leak check doesn't count the values inside it: kargo-simple's CRD
// group keeps "akuity" while its GitHub org becomes an input.
func TestPlanInitLiterals(t *testing.T) {
	src := &Source{Files: map[string]File{
		"kargo/stage.yaml":         {Content: []byte("apiVersion: kargo.akuity.io/v1alpha1\nrepoURL: https://github.com/akuity/kargo-simple\nimage: ghcr.io/akuity/guestbook\n")},
		"kargo/kargo.akuity.io.md": {Content: []byte("# docs\n")},
		"braces.txt":               {Content: []byte("x {{akuity}} y, akuity\n")},
	}}
	opts := InitOptions{
		Name: "kargo-simple",
		Replacements: []Replacement{
			{Value: "kargo-simple", Input: "name", Type: templates.TypeString},
			{Value: "akuity", Input: "github_org", Type: templates.TypeString},
		},
		Literals: []string{"kargo.akuity.io", "{{akuity}}"},
	}
	plan, err := PlanInit(src, opts)
	require.NoError(t, err)
	files := map[string]string{}
	for _, f := range plan.Files {
		files[f.Path] = string(f.Content)
	}
	assert.Equal(t, "apiVersion: kargo.akuity.io/v1alpha1\nrepoURL: https://github.com/{{ .github_org }}/{{ .name }}\nimage: ghcr.io/{{ .github_org }}/guestbook\n", files["files/kargo/stage.yaml.tmpl"], "stage.yaml")
	// A path keeps the literal too; a "{{" in a literal is still escaped.
	assert.Contains(t, files, "files/kargo/kargo.akuity.io.md", "the literal in a path was replaced: %v", slices.Collect(maps.Keys(files)))
	assert.Equal(t, "x {{ \"{{\" }}akuity}} y, {{ .github_org }}\n", files["files/braces.txt.tmpl"], "braces.txt")
	assert.Equal(t, []LiteralUse{{Text: "kargo.akuity.io", Count: 2}, {Text: "{{akuity}}", Count: 1}}, plan.Literals)
	assert.Len(t, plan.Hits, 3, "akuity in stage.yaml (2) and braces.txt (1), kargo-simple once")
	rep, err := CheckPlan(plan, src, nil, nil)
	require.NoError(t, err, "checks")
	assert.True(t, rep.OK(), "checks: %+v", rep)
	assert.Empty(t, plan.Warnings)
	// A literal kept nowhere, or holding no value, is a warning.
	opts.Literals = []string{"absent.akuity.io", "guestbook"}
	plan, err = PlanInit(src, opts)
	require.NoError(t, err)
	require.Len(t, plan.Warnings, 2)
	assert.Contains(t, plan.Warnings[0], "kept nowhere")
	assert.Contains(t, plan.Warnings[1], "protects nothing")
	// A literal in a directory counts once, not per file under it, and in a
	// binary file, which the leak check also reads; one given twice is
	// listed once; an --input's value inside a literal is no reason to
	// warn, even in a literal whose "{{" rewrite escapes.
	dirs := &Source{Files: map[string]File{
		"kargo.akuity.io/a.txt": {Content: []byte("akuity\n")},
		"kargo.akuity.io/b.txt": {Content: []byte("kargo-simple\n")},
		"c.txt":                 {Content: []byte("see kargo.akuity.io, {{kargo.akuity}} and akuity\n")},
		"d.bin":                 {Content: []byte("\x00kargo.akuity.io\n")},
	}}
	opts.Literals = []string{"kargo.akuity.io", "kargo.akuity.io", "{{kargo.akuity}}"}
	opts.Inputs = []Replacement{{Value: "kargo.akuity", Input: "group", Type: templates.TypeString}}
	plan, err = PlanInit(dirs, opts)
	require.NoError(t, err)
	assert.Equal(t, []LiteralUse{{Text: "kargo.akuity.io", Count: 3}, {Text: "{{kargo.akuity}}", Count: 1}}, plan.Literals)
	assert.Empty(t, plan.Warnings)
	// A literal holding only an --input's value protects it, from that
	// warning, so it isn't one that protects nothing.
	opts.Literals = []string{"owner: payments-team"}
	opts.Inputs = []Replacement{{Value: "payments-team", Input: "owner", Type: templates.TypeString}}
	plan, err = PlanInit(&Source{Files: map[string]File{"e.txt": {Content: []byte("owner: payments-team\n")}}}, opts)
	require.NoError(t, err, "an --input's value in a literal")
	assert.False(t, slices.ContainsFunc(plan.Warnings, func(w string) bool { return strings.Contains(w, "--literal") || strings.Contains(w, "--input") }), "an --input's value in a literal: %q", plan.Warnings)
	// Only the literal is blanked: the same value after it, in a file
	// rewritten for akuity, is still left in the template.
	plan, err = PlanInit(&Source{Files: map[string]File{"f.txt": {Content: []byte("owner: payments-team, then payments-team at akuity\n")}}}, opts)
	require.NoError(t, err, "an --input's value beside a literal")
	assert.True(t, slices.ContainsFunc(plan.Warnings, func(w string) bool {
		return strings.Contains(w, "--input owner=payments-team") && strings.Contains(w, "first f.txt")
	}), "an --input's value beside a literal: %q", plan.Warnings)
	opts.Inputs = nil
	for _, bad := range []string{"", "a\nb", strings.Repeat("x", maxLiteral+1)} {
		opts.Literals = []string{bad}
		_, err := PlanInit(src, opts)
		assert.ErrorContains(t, err, "--literal", "literal %.20q", bad)
	}
}

// count agrees with rewrite on literals: what count says is kept, rewrite
// leaves alone, and the longest literal at a spot wins.
func TestCountAgreesWithRewriteLiterals(t *testing.T) {
	reps := []Replacement{{Value: "akuity", Input: "org"}}
	lits := sortLiterals([]string{"akuity.io", "kargo.akuity.io"})
	for text, want := range map[string]struct{ values, kept int }{
		"kargo.akuity.io akuity": {1, 1},
		"akuity.io, akuity.io":   {0, 2},
		"xakuity.io":             {0, 1},
		"akuity":                 {1, 0},
	} {
		c := count([]byte(text), reps, lits)
		kept := 0
		for _, n := range c.literals {
			kept += n
		}
		assert.Equal(t, want.values, c.values["akuity"], "count(%q) values", text)
		assert.Equal(t, want.kept, kept, "count(%q) kept", text)
		assert.Equal(t, want.values, strings.Count(rewrite(text, reps, lits), "{{ .org }}"), "rewrite(%q) replaced", text)
	}
}
