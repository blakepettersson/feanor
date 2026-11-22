package templates

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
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
		"unknown field":         `{"name":"x","version":"1","repo":{"name":"x"},"bogus":1}`,
		"bad name":              `{"name":"X Y","version":"1","repo":{"name":"x"}}`,
		"no repo name":          `{"name":"x","version":"1","repo":{}}`,
		"bad version":           `{"name":"x","version":"latest","repo":{"name":"x"}}`,
		"default not in enum":   `{"name":"x","version":"1","repo":{"name":"x"},"inputs":[{"name":"a","enum":["b","c"],"default":"d"}]}`,
		"default fails pattern": `{"name":"x","version":"1","repo":{"name":"x"},"inputs":[{"name":"a","pattern":"^[a-z]+$","default":"D"}]}`,
		"bad type":              `{"name":"x","version":"1","repo":{"name":"x"},"inputs":[{"name":"a","type":"float"}]}`,
		"bad default":           `{"name":"x","version":"1","repo":{"name":"x"},"inputs":[{"name":"a","type":"bool","default":"maybe"}]}`,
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

func TestOptionalEnum(t *testing.T) {
	m, err := ParseManifest([]byte(`{"name":"x","version":"1","inputs":[{"name":"tier","type":"string","enum":["gold","silver"]}],"repo":{"name":"x"}}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		given   map[string]any
		wantErr bool
	}{
		{nil, false},
		{map[string]any{"tier": "gold"}, false},
		{map[string]any{"tier": "bronze"}, true},
	} {
		if _, err := m.ResolveInputs(tc.given); (err != nil) != tc.wantErr {
			t.Errorf("%v: err = %v, wantErr %v", tc.given, err, tc.wantErr)
		}
	}
}

func TestSymlinkRejected(t *testing.T) {
	fsys := testFS()
	fsys["files/link"] = &fstest.MapFile{Data: []byte("../../secret"), Mode: fs.ModeSymlink}
	if _, err := Load(fsys); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Errorf("want symlink error, got %v", err)
	}
}

func TestDirSourceMultipleVersions(t *testing.T) {
	root := t.TempDir()
	for dir, ver := range map[string]string{"a": "1.0.0", "b": "2.0.0", "c": "1.10.0", "d": "3.0.0-rc.1"} {
		files := filepath.Join(root, dir, FilesDir)
		if err := os.MkdirAll(files, 0o755); err != nil {
			t.Fatal(err)
		}
		mf := `{"name":"svc","version":"` + ver + `","repo":{"name":"x"}}`
		if err := os.WriteFile(filepath.Join(root, dir, ManifestFile), []byte(mf), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	src := DirSource{Root: root}
	for _, tc := range []struct {
		ref, wantVersion string // wantVersion "" = not found
	}{
		{"svc", "2.0.0"}, // latest stable, not the rc
		{"svc@1.0.0", "1.0.0"},
		{"svc@v1.0.0", "1.0.0"},
		{"svc@1.10.0", "1.10.0"},
		{"svc@3.0.0-rc.1", "3.0.0-rc.1"},
		{"svc@4.0.0", ""},
		{"nope", ""},
	} {
		tpl, err := src.Get(context.Background(), tc.ref)
		if tc.wantVersion == "" {
			if !errors.Is(err, ErrTemplateNotFound) {
				t.Errorf("%s: want not found, got %v", tc.ref, err)
			}
			continue
		}
		if err != nil || tpl.Manifest.Version != tc.wantVersion {
			t.Errorf("%s: want %s, got %v %v", tc.ref, tc.wantVersion, tpl, err)
		}
	}
}

func TestDirSourceReportsLoadErrors(t *testing.T) {
	root := t.TempDir()
	for dir, ver := range map[string]string{"good": "1.0.0", "bad": "2024.06"} {
		if err := os.MkdirAll(filepath.Join(root, dir, FilesDir), 0o755); err != nil {
			t.Fatal(err)
		}
		mf := `{"name":"` + dir + `","version":"` + ver + `","repo":{"name":"x"}}`
		if err := os.WriteFile(filepath.Join(root, dir, ManifestFile), []byte(mf), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	src := DirSource{Root: root}
	all, err := src.List(context.Background())
	if err != nil || len(all) != 1 {
		t.Fatalf("List: %d templates, %v", len(all), err)
	}
	for _, tc := range []struct {
		ref, want string
	}{
		{"bad", "must be semver"},
		{"good@9.9.9", "available: good@1.0.0"},
	} {
		_, err := src.Get(context.Background(), tc.ref)
		if !errors.Is(err, ErrTemplateNotFound) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want not found mentioning %q, got %v", tc.ref, tc.want, err)
		}
	}
}

func TestStringInputLimits(t *testing.T) {
	tpl := mustLoad(t, testFS())
	for _, tc := range []struct {
		owner   string
		wantErr string // "" = valid
	}{
		{"platform", ""},
		{"team with spaces and ünïcode", ""},
		{strings.Repeat("a", MaxStringInput), ""},
		{strings.Repeat("a", MaxStringInput+1), "at most 1024 allowed"},
		{"evil\nrequire evil.example/x v1", `control character '\n'`},
		{"a\rb", `control character '\r'`},
		{"a\tb", `control character '\t'`},
		{"a\x00b", `control character '\x00'`},
	} {
		_, err := Render(tpl, map[string]any{"name": "ok", "owner": tc.owner}, nil)
		switch {
		case tc.wantErr == "" && err != nil:
			t.Errorf("%q: unexpected error %v", tc.owner, err)
		case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
			t.Errorf("%q: error %v, want %q", tc.owner, err, tc.wantErr)
		}
	}
}

func TestGitPathRejected(t *testing.T) {
	for _, p := range []string{"files/.git/hooks/pre-commit", "files/sub/.git/config", "files/{{ \".git\" }}/config"} {
		fsys := testFS()
		fsys[p] = &fstest.MapFile{Data: []byte("x")}
		if _, err := Render(mustLoad(t, fsys), map[string]any{"name": "ok", "owner": "o"}, nil); err == nil || !strings.Contains(err.Error(), "inside .git") {
			t.Errorf("%s: want .git error, got %v", p, err)
		}
	}
	fsys := testFS()
	fsys["files/.gitignore"] = &fstest.MapFile{Data: []byte("x")} // a prefix match is fine
	if _, err := Render(mustLoad(t, fsys), map[string]any{"name": "ok", "owner": "o"}, nil); err != nil {
		t.Errorf(".gitignore: %v", err)
	}
}

// writeTemplate writes a minimal valid template into dir.
func writeTemplate(t *testing.T, dir, readme string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, FilesDir), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		ManifestFile:                         `{"name":"svc","version":"1.0.0","repo":{"name":"x"}}`,
		filepath.Join(FilesDir, "README.md"): readme,
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDirSourceRejectsSymlinks(t *testing.T) {
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("s3cr3t"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, link string // link is created at <template>/files/<name> pointing at tc.link
	}{
		{"leak.txt", filepath.Join(outside, "secret")},
		{"dir", outside},
	} {
		root := t.TempDir()
		dir := filepath.Join(root, "svc")
		writeTemplate(t, dir, "# x\n")
		if err := os.Symlink(tc.link, filepath.Join(dir, FilesDir, tc.name)); err != nil {
			t.Fatal(err)
		}
		_, err := DirSource{Root: root}.Get(context.Background(), "svc")
		if err == nil || !strings.Contains(err.Error(), "symlinks are not allowed") {
			t.Errorf("%s: want symlink error, got %v", tc.name, err)
		}
	}
}

// The digest must cover exactly what renders, even if the directory changes
// after loading.
func TestDirSourceSnapshot(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "svc")
	writeTemplate(t, dir, "original\n")
	tpl, err := DirSource{Root: root}.Get(context.Background(), "svc")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, FilesDir, "README.md"), []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := Render(tpl, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range r.Files {
		if f.Path == "README.md" && string(f.Content) != "original\n" {
			t.Errorf("rendered %q from disk, want the loaded snapshot", f.Content)
		}
	}
}
