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

	"github.com/blakepettersson/feanor/internal/templates"
)

func TestParseReplace(t *testing.T) {
	for in, want := range map[string]Replacement{
		"billing-api=name":                {Value: "billing-api", Input: "name", Type: templates.TypeString},
		"8081=port:int":                   {Value: "8081", Input: "port", Type: templates.TypeInt},
		"https://x.example/?a=b=endpoint": {Value: "https://x.example/?a=b", Input: "endpoint", Type: templates.TypeString},
		"db:5432=dsn:string":              {Value: "db:5432", Input: "dsn", Type: templates.TypeString},
	} {
		if got, err := ParseReplace(in); err != nil || got != want {
			t.Errorf("ParseReplace(%q) = %+v, %v; want %+v", in, got, err, want)
		}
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
		if _, err := ParseReplace(in); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("ParseReplace(%q) = %v, want %q", in, err, want)
		}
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
	if err != nil {
		t.Fatal(err)
	}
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
		if got != text {
			t.Errorf("rewrite(%q) = %q, which renders %q", text, out, got)
		}
	}
	// Longest first: billing-api isn't billing plus "-api".
	if out := rewrite("billing-api", sorted, nil); out != "{{ .name }}" {
		t.Errorf("longest first: %q", out)
	}
	// Digits inside a hex run are left; on their own they're replaced.
	if out := rewrite("@a8081f :8081", sorted, nil); out != "@a8081f :{{ .port }}" {
		t.Errorf("hex run: %q", out)
	}
}

// count agrees with rewrite on what gets replaced: a "{{" in the text is
// escaped whole, so a value starting with "{" doesn't match inside it.
func TestCountAgreesWithRewrite(t *testing.T) {
	reps := []Replacement{{Value: "{name}", Input: "name"}}
	for text, want := range map[string]int{"{{name}": 0, "x{name}": 1, "{name}{name}": 2} {
		if got := count([]byte(text), reps, nil).values["{name}"]; got != want {
			t.Errorf("count(%q) = %d, want %d", text, got, want)
		}
		if got := strings.Count(rewrite(text, reps, nil), "{{ .name }}"); got != want {
			t.Errorf("rewrite(%q) replaced %d, want %d", text, got, want)
		}
	}
}

func TestSidecarPathIsAbsolute(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := SidecarPath("."), wd+".init.json"; got != want {
		t.Errorf(`SidecarPath(".") = %q, want %q`, got, want)
	}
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
	if err != nil {
		t.Fatal(err)
	}
	r, err := templates.Render(tpl, given, funcs)
	if err != nil {
		t.Fatalf("render %q: %v", text, err)
	}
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
	if err != nil {
		t.Fatal(err)
	}
	// Only paths a replacement changed: the escaped {{cookiecutter.x}} isn't.
	if want := []Rename{
		{From: "billing-api/main.go", To: "{{ .name }}/main.go"},
		{From: "deploy/eu-west/notes.txt", To: "deploy/{{ .region2 }}/notes.txt"},
	}; !slices.Equal(plan.Renamed, want) {
		t.Errorf("renamed = %v, want %v", plan.Renamed, want)
	}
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
		if got, ok := files[path]; !ok || string(got.Content) != want {
			t.Errorf("%s = %q (present %v), want %q", path, got.Content, ok, want)
		}
	}
	if f := files["files/run.sh.tmpl"]; !f.Executable || files["files/LICENSE"].Executable {
		t.Errorf("executable bits: run.sh %v, LICENSE %v", f.Executable, files["files/LICENSE"].Executable)
	}
	if !slices.Equal(plan.Lockfiles, []string{"go.sum"}) {
		t.Errorf("lockfiles = %v", plan.Lockfiles)
	}
	if !slices.Contains(plan.Rewritten, "chart/values.yaml.tmpl") || slices.Contains(plan.Rewritten, "LICENSE") {
		t.Errorf("rewritten = %v", plan.Rewritten)
	}
	if got := hitCount(plan.Hits, "billing-api"); got != 3 { // README, main.go and run.sh contents; paths aren't counted
		t.Errorf("billing-api hits = %d (%+v)", got, plan.Hits)
	}
	if !slices.ContainsFunc(plan.Warnings, func(w string) bool { return strings.Contains(w, `"nowhere" (region) appears in no rewritten file`) }) {
		t.Errorf("warnings = %v", plan.Warnings)
	}
	// A value replaced only in a path is reported as such, and was used: no
	// warning.
	if len(plan.PathsOnly) != 1 || plan.PathsOnly[0].Value != "eu-west" {
		t.Errorf("paths only = %+v", plan.PathsOnly)
	}
	if slices.ContainsFunc(plan.Warnings, func(w string) bool { return strings.Contains(w, `"eu-west"`) }) {
		t.Errorf("warnings = %v", plan.Warnings)
	}
	// Nor is a directory's name counted once per file under it.
	many := map[string]string{"README.md": "billing-api\n"}
	for i := range frequentValue + 1 {
		many[fmt.Sprintf("eu-west/%d.txt", i)] = "plain\n"
	}
	manyPlan, err := PlanInit(source(many), InitOptions{Name: "billing", Replacements: []Replacement{
		{Value: "billing-api", Input: "name", Type: templates.TypeString},
		{Value: "eu-west", Input: "region", Type: templates.TypeString},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(manyPlan.Warnings, func(w string) bool { return strings.Contains(w, `"eu-west"`) }) {
		t.Errorf("one directory warned as frequent: %v", manyPlan.Warnings)
	}

	// The plan loads, and reproduces its source.
	rep, err := CheckPlan(plan, src, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.RoundTrip.OK() {
		t.Errorf("round trip = %+v", rep.RoundTrip)
	}
	// The binary still holds the name, and the leak check says so; the
	// lockfile does too, by design, so it isn't a leak (it is listed above).
	var leaked []string
	for _, l := range rep.LeakCheck.Leaks {
		leaked = append(leaked, l.Path)
	}
	if want := []string{"logo.png"}; !slices.Equal(leaked, want) {
		t.Errorf("leaks in %v, want %v", leaked, want)
	}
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
		if _, err := PlanInit(src, InitOptions{Name: "x", Replacements: tc.reps}); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: %v, want %q", tc.reps, err, tc.want)
		}
	}
	// An input name that isn't one is quoted in feanor.yaml, so the loader
	// names it rather than reading a YAML comment.
	plan, err := PlanInit(src, InitOptions{Name: "x", Replacements: []Replacement{
		{Value: "billing-api", Input: "name", Type: templates.TypeString},
		{Value: "billing", Input: "a#b", Type: templates.TypeString},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := CheckPlan(plan, src, nil, nil); err == nil || !strings.Contains(err.Error(), `"a#b"`) {
		t.Errorf("bad input name: %v", err)
	}
	// A template name the loader refuses fails the check, not the plan.
	plan, err = PlanInit(src, InitOptions{Name: "Bad Name", Replacements: []Replacement{{Value: "billing-api", Input: "name", Type: templates.TypeString}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := CheckPlan(plan, src, nil, nil); err == nil || !strings.Contains(err.Error(), "doesn't load") {
		t.Errorf("bad name: %v", err)
	}
}

func TestManifest(t *testing.T) {
	opts := InitOptions{Name: "svc", Title: "Svc", Replacements: []Replacement{
		{Value: "Billing_API", Input: "name", Type: templates.TypeString}, // GitHub allows it; the standard pattern doesn't
		{Value: "Payments Team", Input: "owner", Type: templates.TypeString},
		{Value: "8081", Input: "port", Type: templates.TypeInt},
	}}
	rs, err := checkReplacements(opts.Replacements, nil)
	given := rs.given
	if err != nil {
		t.Fatal(err)
	}
	b, warnings := manifestFor(opts, given)
	m, err := templates.ParseManifest(b)
	if err != nil {
		t.Fatalf("%v\n%s", err, b)
	}
	if m.Name != "svc" || m.Title != "Svc" || m.Version != "0.1.0" || len(m.Inputs) != 3 || m.Inputs[0].Pattern != "" || len(m.Repo.Teams) != 0 {
		t.Errorf("manifest = %+v", m)
	}
	if m.Inputs[2].Type != templates.TypeInt || fmt.Sprint(m.Inputs[2].Example) != "8081" {
		t.Errorf("port = %+v", m.Inputs[2])
	}
	if len(warnings) != 3 || !strings.Contains(warnings[0], "no pattern") || !strings.Contains(warnings[2], "repo.teams left out") {
		t.Errorf("warnings = %v", warnings)
	}

	// Values that fit get the standard patterns and the team.
	opts.Replacements[0].Value, opts.Replacements[1].Value = "billing-api", "payments"
	rs, _ = checkReplacements(opts.Replacements, nil)
	given = rs.given
	b, warnings = manifestFor(opts, given)
	m, err = templates.ParseManifest(b)
	if err != nil || m.Inputs[0].Pattern == "" || m.Inputs[1].Pattern == "" || len(m.Repo.Teams) != 1 || len(warnings) != 0 {
		t.Errorf("manifest = %+v, %v, warnings %v", m, err, warnings)
	}
}

func TestWritePlan(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tpl")
	plan := InitPlan{Files: []OutFile{
		{Path: "feanor.yaml", Content: []byte("name: x\n")},
		{Path: "files/bin/run.sh", Content: []byte("#!/bin/sh\n"), Executable: true},
	}}
	sc := Sidecar{Source: "/src", Given: map[string]string{"name": "x"}, Keeps: []Keep{{Value: "a", Path: "b"}}}
	if err := WritePlan(dir, plan, sc); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dir, "files/bin/run.sh"))
	if err != nil || info.Mode().Perm()&0o111 == 0 {
		t.Errorf("run.sh: %v, %v", info, err)
	}
	var got Sidecar
	b, _ := os.ReadFile(dir + ".init.json")
	if err := json.Unmarshal(b, &got); err != nil || got.Source != "/src" || got.Given["name"] != "x" || got.Keeps[0] != sc.Keeps[0] {
		t.Errorf("sidecar = %+v, %v", got, err)
	}

	// A rerun replaces it whole: a file the new plan lacks is gone.
	if err := WritePlan(dir, InitPlan{Files: plan.Files[:1]}, sc); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "files")); !os.IsNotExist(err) {
		t.Errorf("rerun kept an old file: %v", err)
	}

	// A write that fails leaves the previous template in place, and no
	// temporary directory behind.
	bad := InitPlan{Files: []OutFile{plan.Files[0], {Path: "feanor.yaml/x", Content: []byte("x")}}}
	if err := WritePlan(dir, bad, sc); err == nil {
		t.Error("a write that can't succeed succeeded")
	}
	if _, err := os.Stat(filepath.Join(dir, "feanor.yaml")); err != nil {
		t.Errorf("the previous template is gone: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(dir), ".tpl.init-*")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}

	// A rerun from inside the template, as ".", replaces it too.
	t.Chdir(dir)
	if err := WritePlan(".", plan, sc); err != nil {
		t.Errorf("rerun as .: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "files/bin/run.sh")); err != nil {
		t.Errorf("rerun as . didn't write: %v", err)
	}

	// A file in OUT's place is never removed.
	file := filepath.Join(t.TempDir(), "f")
	write(t, filepath.Dir(file), "f", "mine", 0o644)
	write(t, filepath.Dir(file), "f.init.json", "{}", 0o644)
	if err := WritePlan(file, plan, sc); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Errorf("a file: %v", err)
	}

	// A directory init didn't make is left alone.
	other := t.TempDir()
	write(t, other, "mine.txt", "keep me", 0o644)
	if err := WritePlan(other, plan, sc); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("an existing directory: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(other, "mine.txt")); err != nil || string(b) != "keep me" {
		t.Errorf("mine.txt = %q, %v", b, err)
	}
}

func TestParseInput(t *testing.T) {
	for in, want := range map[string]Replacement{
		"owner=platform-team":             {Value: "platform-team", Input: "owner", Type: templates.TypeString},
		"replicas:int=3":                  {Value: "3", Input: "replicas", Type: templates.TypeInt},
		"with_docker:bool=false":          {Value: "false", Input: "with_docker", Type: templates.TypeBool},
		"endpoint=https://x.example/?a=b": {Value: "https://x.example/?a=b", Input: "endpoint", Type: templates.TypeString},
	} {
		got, err := ParseInput(in)
		if err != nil || got != want {
			t.Errorf("%s: %+v, %v; want %+v", in, got, err, want)
		}
	}
	for _, bad := range []string{"owner", "=x", "owner=", "replicas:int=03", "flag:bool=yes", "x:float=1", "my flag=x", "Owner=x", "with-docker:bool=true"} {
		if _, err := ParseInput(bad); err == nil || !strings.Contains(err.Error(), "--input") {
			t.Errorf("%s: %v", bad, err)
		}
	}
}

func TestParseInputName(t *testing.T) {
	if _, err := ParseInput("name=ledger"); err == nil || !strings.Contains(err.Error(), "comes from --replace") {
		t.Errorf("--input name: %v", err)
	}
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
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]any{"name": "guestbook", "owner": "platform-team", "with_docker": "true", "replicas": "3"}; fmt.Sprint(plan.Given) != fmt.Sprint(want) {
		t.Errorf("given = %v, want %v", plan.Given, want)
	}
	tpl, err := plan.Load()
	if err != nil {
		t.Fatal(err)
	}
	inputs := map[string]templates.Input{}
	for _, in := range tpl.Manifest.Inputs {
		inputs[in.Name] = in
	}
	if in := inputs["owner"]; !in.Required || in.Pattern != ownerPattern || in.Example != "platform-team" {
		t.Errorf("owner = %+v", in)
	}
	if in := inputs["with_docker"]; in.Type != templates.TypeBool || in.Example != true {
		t.Errorf("with_docker = %+v", in)
	}
	if in := inputs["replicas"]; in.Type != templates.TypeInt || fmt.Sprint(in.Example) != "3" {
		t.Errorf("replicas = %+v", in)
	}
	if len(tpl.Manifest.Repo.Teams) != 1 {
		t.Errorf("an --input owner that is a team slug gets team access: %+v", tpl.Manifest.Repo)
	}
	if !slices.Equal(plan.Rewritten, []string{"README.md"}) || len(plan.Warnings) != 0 {
		t.Errorf("rewritten %v, warnings %v", plan.Rewritten, plan.Warnings)
	}
	if rep, err := CheckPlan(plan, src, nil, nil); err != nil || !rep.OK() {
		t.Errorf("checks: %+v, %v", rep, err)
	}
	// The leak check keeps --input values fixed, so a "3" or a word in the
	// source is no leak; a string value long enough to mean something is a
	// warning, since it may be a use the template should print.
	leaky := &Source{Files: map[string]File{
		"README.md":  {Content: []byte("# guestbook, by platform-team\n")},
		"deploy.yml": {Content: []byte("replicas: 3\nversion: 3\n")},
		"env.sh":     {Content: []byte("TEAM=PLATFORM_TEAM\n")},
	}}
	plan, err = PlanInit(leaky, opts)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(plan.Fixed, []string{"owner", "with_docker", "replicas"}) {
		t.Errorf("fixed = %v", plan.Fixed)
	}
	if rep, err := CheckPlan(plan, leaky, nil, nil); err != nil || !rep.OK() {
		t.Errorf("--input values in the source failed the checks: %+v, %v", rep.LeakCheck, err)
	}
	if want := `--input owner=platform-team: "platform-team", in some spelling, is left in 2 SRC file(s) (first README.md); if those are uses of owner, make it --replace platform-team=owner`; !slices.Equal(plan.Warnings, []string{want}) {
		t.Errorf("warnings = %q, want only %q", plan.Warnings, want)
	}
	// An --input can't share a value, in any spelling, with a --replace.
	for _, v := range []string{"guestbook", "Guestbook", "GUESTBOOK"} {
		shared := opts
		shared.Inputs = []Replacement{{Value: v, Input: "owner", Type: templates.TypeString}}
		if _, err := PlanInit(src, shared); err == nil || !strings.Contains(err.Error(), "by hand") {
			t.Errorf("an --input sharing name's value %q: %v", v, err)
		}
	}
	for _, tc := range []struct {
		inputs []Replacement
		want   string
	}{
		{[]Replacement{{Value: "x", Input: "name"}}, "comes from --replace"},
		{[]Replacement{{Value: "x", Input: "owner"}, {Value: "y", Input: "owner"}}, "declared twice"},
		{[]Replacement{{Value: "true", Input: "flag", Type: templates.TypeBool}, {Value: "false", Input: "flag", Type: templates.TypeBool}}, "--input flag:bool=false: input flag is declared twice"},
	} {
		o := opts
		o.Inputs = tc.inputs
		if _, err := PlanInit(src, o); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: %v, want %q", tc.inputs, err, tc.want)
		}
	}
	o := opts
	o.Replacements = append(slices.Clone(o.Replacements), Replacement{Value: "guestbook-team", Input: "owner", Type: templates.TypeString})
	if _, err := PlanInit(src, o); err == nil || !strings.Contains(err.Error(), "declared twice") {
		t.Errorf("an --input a --replace declares: %v", err)
	}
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
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, f := range plan.Files {
		files[f.Path] = string(f.Content)
	}
	if got, want := files["files/kargo/stage.yaml.tmpl"], "apiVersion: kargo.akuity.io/v1alpha1\nrepoURL: https://github.com/{{ .github_org }}/{{ .name }}\nimage: ghcr.io/{{ .github_org }}/guestbook\n"; got != want {
		t.Errorf("stage.yaml:\n%s\nwant\n%s", got, want)
	}
	// A path keeps the literal too; a "{{" in a literal is still escaped.
	if _, ok := files["files/kargo/kargo.akuity.io.md"]; !ok {
		t.Errorf("the literal in a path was replaced: %v", slices.Collect(maps.Keys(files)))
	}
	if got, want := files["files/braces.txt.tmpl"], "x {{ \"{{\" }}akuity}} y, {{ .github_org }}\n"; got != want {
		t.Errorf("braces.txt = %q, want %q", got, want)
	}
	if want := []LiteralUse{{Text: "kargo.akuity.io", Count: 2}, {Text: "{{akuity}}", Count: 1}}; !slices.Equal(plan.Literals, want) {
		t.Errorf("literals = %+v, want %+v", plan.Literals, want)
	}
	if n := plan.Hits; len(n) != 3 {
		t.Errorf("hits = %+v: akuity in stage.yaml (2) and braces.txt (1), kargo-simple once", n)
	}
	if rep, err := CheckPlan(plan, src, nil, nil); err != nil || !rep.OK() {
		t.Errorf("checks: %+v, %v", rep, err)
	}
	if len(plan.Warnings) != 0 {
		t.Errorf("warnings = %q", plan.Warnings)
	}
	// A literal kept nowhere, or holding no value, is a warning.
	opts.Literals = []string{"absent.akuity.io", "guestbook"}
	plan, err = PlanInit(src, opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Warnings) != 2 || !strings.Contains(plan.Warnings[0], "kept nowhere") || !strings.Contains(plan.Warnings[1], "protects nothing") {
		t.Errorf("warnings = %q", plan.Warnings)
	}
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
	if err != nil {
		t.Fatal(err)
	}
	if want := []LiteralUse{{Text: "kargo.akuity.io", Count: 3}, {Text: "{{kargo.akuity}}", Count: 1}}; !slices.Equal(plan.Literals, want) {
		t.Errorf("literals = %+v, want %+v", plan.Literals, want)
	}
	if len(plan.Warnings) != 0 {
		t.Errorf("warnings = %q", plan.Warnings)
	}
	// A literal holding only an --input's value protects it, from that
	// warning, so it isn't one that protects nothing.
	opts.Literals = []string{"owner: payments-team"}
	opts.Inputs = []Replacement{{Value: "payments-team", Input: "owner", Type: templates.TypeString}}
	plan, err = PlanInit(&Source{Files: map[string]File{"e.txt": {Content: []byte("owner: payments-team\n")}}}, opts)
	if err != nil || slices.ContainsFunc(plan.Warnings, func(w string) bool { return strings.Contains(w, "--literal") || strings.Contains(w, "--input") }) {
		t.Errorf("an --input's value in a literal: %q, %v", plan.Warnings, err)
	}
	// Only the literal is blanked: the same value after it, in a file
	// rewritten for akuity, is still left in the template.
	plan, err = PlanInit(&Source{Files: map[string]File{"f.txt": {Content: []byte("owner: payments-team, then payments-team at akuity\n")}}}, opts)
	if err != nil || !slices.ContainsFunc(plan.Warnings, func(w string) bool {
		return strings.Contains(w, "--input owner=payments-team") && strings.Contains(w, "first f.txt")
	}) {
		t.Errorf("an --input's value beside a literal: %q, %v", plan.Warnings, err)
	}
	opts.Inputs = nil
	for _, bad := range []string{"", "a\nb", strings.Repeat("x", maxLiteral+1)} {
		opts.Literals = []string{bad}
		if _, err := PlanInit(src, opts); err == nil || !strings.Contains(err.Error(), "--literal") {
			t.Errorf("literal %.20q: %v", bad, err)
		}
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
		if c.values["akuity"] != want.values || kept != want.kept {
			t.Errorf("count(%q) = %v, want %d values, %d kept", text, c, want.values, want.kept)
		}
		if got := strings.Count(rewrite(text, reps, lits), "{{ .org }}"); got != want.values {
			t.Errorf("rewrite(%q) replaced %d, want %d", text, got, want.values)
		}
	}
}
