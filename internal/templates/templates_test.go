package templates

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"testing/fstest"
)

const manifest = `{
  "name": "svc",
  "version": "1.0.0",
  "inputs": [
    {"name": "name", "type": "string", "required": true, "pattern": "^[a-z][a-z0-9-]+$"},
    {"name": "owner", "type": "string", "required": true},
    {"name": "port", "type": "int", "default": 8080},
    {"name": "with_docker", "type": "bool", "default": true},
    {"name": "tier", "type": "string", "default": "3", "enum": ["1", "2", "3"]}
  ],
  "repo": {"name": "{{ .name }}", "description": "{{ .name }} service", "topics": ["forge", "{{ .tier | printf \"tier-%s\" }}"]},
  "conditions": {"Dockerfile.tmpl": "{{ .with_docker }}"}
}`

func testFS() fstest.MapFS {
	return fstest.MapFS{
		"forge.json":                         {Data: []byte(manifest)},
		"files/README.md.tmpl":               {Data: []byte("# {{ .name }}\nOwned by {{ .owner }} on port {{ .port }}.\n")},
		"files/Dockerfile.tmpl":              {Data: []byte("EXPOSE {{ .port }}\n")},
		"files/.github/workflows/ci.yml":     {Data: []byte("run: echo ${{ github.sha }}\n")},
		"files/scripts/run.sh":               {Data: []byte("#!/bin/sh\n"), Mode: 0o755},
		"files/cmd/{{ .name }}/main.go.tmpl": {Data: []byte("package main // {{ .name }}\n")},
	}
}

func mustLoad(t *testing.T, fsys fstest.MapFS) *Template {
	t.Helper()
	tpl, err := Load(fsys)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return tpl
}

func files(r *Rendered) map[string]File {
	m := map[string]File{}
	for _, f := range r.Files {
		m[f.Path] = f
	}
	return m
}

func TestRender(t *testing.T) {
	tpl := mustLoad(t, testFS())
	r, err := Render(tpl, map[string]any{"name": "billing", "owner": "team-pay"}, nil)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	got := files(r)

	if s := string(got["README.md"].Content); s != "# billing\nOwned by team-pay on port 8080.\n" {
		t.Errorf("README rendered as %q", s)
	}
	if s := string(got[".github/workflows/ci.yml"].Content); !strings.Contains(s, "${{ github.sha }}") {
		t.Errorf("non-.tmpl file must be copied verbatim, got %q", s)
	}
	if _, ok := got["cmd/billing/main.go"]; !ok {
		t.Errorf("templated path not rendered; files: %v", keys(got))
	}
	if _, ok := got["Dockerfile"]; !ok {
		t.Errorf("Dockerfile should be included when with_docker defaults to true")
	}
	if !got["scripts/run.sh"].Executable {
		t.Errorf("executable bit lost")
	}
	if r.Repo.Name != "billing" || !r.Repo.Private {
		t.Errorf("repo = %+v", r.Repo)
	}
	if len(r.Repo.Topics) != 2 || r.Repo.Topics[1] != "tier-3" {
		t.Errorf("topics = %v", r.Repo.Topics)
	}

	var a Answers
	if err := json.Unmarshal(got[AnswersPath].Content, &a); err != nil {
		t.Fatalf("answers: %v", err)
	}
	if a.Template != "svc" || a.Digest != tpl.Digest || a.Inputs["owner"] != "team-pay" {
		t.Errorf("answers = %+v", a)
	}
}

func TestRenderCondition(t *testing.T) {
	tpl := mustLoad(t, testFS())
	r, err := Render(tpl, map[string]any{"name": "billing", "owner": "x", "with_docker": false}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := files(r)["Dockerfile"]; ok {
		t.Errorf("Dockerfile should be skipped when with_docker=false")
	}
}

func TestRenderDeterministic(t *testing.T) {
	tpl := mustLoad(t, testFS())
	in := map[string]any{"name": "billing", "owner": "x"}
	a, _ := Render(tpl, in, nil)
	b, _ := Render(tpl, in, nil)
	if len(a.Files) != len(b.Files) {
		t.Fatal("file count differs")
	}
	for i := range a.Files {
		if a.Files[i].Path != b.Files[i].Path || string(a.Files[i].Content) != string(b.Files[i].Content) {
			t.Fatalf("render not deterministic at %s", a.Files[i].Path)
		}
	}
}

func TestResolveInputsReportsAllProblems(t *testing.T) {
	tpl := mustLoad(t, testFS())
	_, err := tpl.Manifest.ResolveInputs(map[string]any{
		"name": "Bad Name", "port": 1.5, "tier": "9", "nope": 1,
	})
	var ie *InputError
	if !errors.As(err, &ie) {
		t.Fatalf("want InputError, got %v", err)
	}
	want := []string{"name:", "nope: unknown", "owner: required", "port:", "tier:"}
	for _, w := range want {
		found := false
		for _, p := range ie.Problems {
			if strings.HasPrefix(p, w) {
				found = true
			}
		}
		if !found {
			t.Errorf("missing problem %q in %v", w, ie.Problems)
		}
	}
}

func TestCoercion(t *testing.T) {
	tpl := mustLoad(t, testFS())
	got, err := tpl.Manifest.ResolveInputs(map[string]any{
		"name": "ok-name", "owner": "o", "port": float64(9000), "with_docker": "false",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got["port"] != 9000 || got["with_docker"] != false {
		t.Errorf("coercion failed: %v", got)
	}
}

func TestPathEscapeRejected(t *testing.T) {
	fsys := testFS()
	fsys["files/{{ .name }}.tmpl"] = &fstest.MapFile{Data: []byte("x")}
	tpl := mustLoad(t, fsys)
	if _, err := Render(tpl, map[string]any{"name": "ok", "owner": "o"}, nil); err != nil {
		t.Fatalf("plain templated path should work: %v", err)
	}
	fsys["files/escape.tmpl"] = &fstest.MapFile{Data: []byte("x")}
	fsys["files/{{ \"..\" }}/evil"] = &fstest.MapFile{Data: []byte("x")}
	tpl = mustLoad(t, fsys)
	if _, err := Render(tpl, map[string]any{"name": "ok", "owner": "o"}, nil); err == nil {
		t.Fatal("expected error for a path escaping the project")
	}
}

func TestDigestChangesWithContent(t *testing.T) {
	a := mustLoad(t, testFS())
	fsys := testFS()
	fsys["files/README.md.tmpl"] = &fstest.MapFile{Data: []byte("changed")}
	b := mustLoad(t, fsys)
	if a.Digest == b.Digest {
		t.Fatal("digest should change when content changes")
	}
}

func TestManifestValidation(t *testing.T) {
	cases := map[string]string{
		"unknown field": `{"name":"x","version":"1","repo":{"name":"x"},"bogus":1}`,
		"bad name":      `{"name":"X Y","version":"1","repo":{"name":"x"}}`,
		"no repo name":  `{"name":"x","version":"1","repo":{}}`,
		"bad type":      `{"name":"x","version":"1","repo":{"name":"x"},"inputs":[{"name":"a","type":"float"}]}`,
		"bad default":   `{"name":"x","version":"1","repo":{"name":"x"},"inputs":[{"name":"a","type":"bool","default":"maybe"}]}`,
	}
	for name, m := range cases {
		if _, err := ParseManifest([]byte(m)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func keys(m map[string]File) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
