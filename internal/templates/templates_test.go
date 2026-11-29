package templates

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/Masterminds/sprig/v3"
)

const manifest = `{
  "name": "svc",
  "version": "1.0.0",
  "inputs": [
    {"name": "name", "type": "string", "required": true, "pattern": "^[a-z][a-z0-9-]+$", "example": "demo"},
    {"name": "owner", "type": "string", "required": true, "example": "platform"},
    {"name": "port", "type": "int", "default": 8080},
    {"name": "with_docker", "type": "bool", "default": true},
    {"name": "tier", "type": "string", "default": "3", "enum": ["1", "2", "3"]}
  ],
  "repo": {"name": "{{ .name }}", "description": "{{ .name }} service", "topics": ["feanor", "{{ .tier | printf \"tier-%s\" }}"]},
  "conditions": {"Dockerfile.tmpl": "{{ .with_docker }}"}
}`

func testFS() fstest.MapFS {
	return fstest.MapFS{
		"feanor.json":                        {Data: []byte(manifest)},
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
		if a.Files[i].Path != b.Files[i].Path || !bytes.Equal(a.Files[i].Content, b.Files[i].Content) {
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

// Int inputs are bounded, so a template looping over one can't be made to
// build without end; JSON's floats and strings are held to the same range.
func TestIntInputBounds(t *testing.T) {
	m := mustLoad(t, testFS()).Manifest
	for _, ok := range []any{1_000_000, -1_000_000, float64(1_000_000), "999999"} {
		if _, err := m.ResolveInputs(map[string]any{"name": "ok", "owner": "o", "port": ok}); err != nil {
			t.Errorf("%v: %v", ok, err)
		}
	}
	for _, bad := range []any{1_000_001, int64(-1_000_001), float64(35184372088832), float64(1e300), "9223372036854775807", "99999999999999999999"} {
		// An integer out of range is told the range, however it was spelled.
		if _, err := m.ResolveInputs(map[string]any{"name": "ok", "owner": "o", "port": bad}); err == nil || !strings.Contains(err.Error(), "from -1000000 to 1000000") {
			t.Errorf("%v: %v", bad, err)
		}
	}
	if _, err := m.ResolveInputs(map[string]any{"name": "ok", "owner": "o", "port": 1.5}); err == nil {
		t.Error("1.5 accepted")
	}
	// The value is echoed in the error only in part.
	for _, long := range []string{strings.Repeat("9", 1<<20), strings.Repeat("x", 1<<20)} {
		_, err := m.ResolveInputs(map[string]any{"name": "ok", "owner": "o", "port": long})
		switch {
		case err == nil:
			t.Errorf("a 1 MiB string %.8q... accepted", long)
		case len(err.Error()) > 512 || !strings.Contains(err.Error(), strconv.Quote(long[:maxEcho])+"..."):
			t.Errorf("a 1 MiB string: %d bytes of error, want its first %d and a mark", len(err.Error()), maxEcho)
		}
	}
}

// A render stops at MaxRenderedBytes in all, however its loops are built.
func TestRenderOutputBounded(t *testing.T) {
	fsys := testFS()
	fsys["files/a.txt.tmpl"] = &fstest.MapFile{Data: []byte(`{{ range until 40 }}{{ repeat 1048576 "a" }}{{ end }}`)}
	fsys["files/b.txt.tmpl"] = &fstest.MapFile{Data: []byte(`{{ range until 40 }}{{ repeat 1048576 "b" }}{{ end }}`)}
	_, err := Render(mustLoad(t, fsys), map[string]any{"name": "ok", "owner": "o"}, Funcs())
	if !errors.Is(err, errRenderTooLarge) {
		t.Errorf("80 MiB across two files: %v", err)
	}
	delete(fsys, "files/b.txt.tmpl")
	if _, err := Render(mustLoad(t, fsys), map[string]any{"name": "ok", "owner": "o"}, Funcs()); err != nil {
		t.Errorf("40 MiB: %v", err)
	}
	// Files copied as they are count too.
	fsys["files/big.bin"] = &fstest.MapFile{Data: make([]byte, 30<<20)}
	if _, err := Render(mustLoad(t, fsys), map[string]any{"name": "ok", "owner": "o"}, Funcs()); !errors.Is(err, errRenderTooLarge) {
		t.Errorf("40 MiB rendered and 30 MiB copied: %v", err)
	}
	// A file whose path renders empty is not written, so it doesn't count.
	delete(fsys, "files/big.bin")
	fsys[`files/{{ if false }}big.bin{{ end }}`] = &fstest.MapFile{Data: make([]byte, 30<<20)}
	if _, err := Render(mustLoad(t, fsys), map[string]any{"name": "ok", "owner": "o"}, Funcs()); err != nil {
		t.Errorf("40 MiB rendered and 30 MiB skipped: %v", err)
	}
	fsys[`files/{{ if false }}big.txt{{ end }}.tmpl`] = &fstest.MapFile{Data: []byte(`{{ range until 30 }}{{ repeat 1048576 "c" }}{{ end }}`)}
	if _, err := Render(mustLoad(t, fsys), map[string]any{"name": "ok", "owner": "o"}, Funcs()); err != nil {
		t.Errorf("40 MiB rendered and a 30 MiB template skipped: %v", err)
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

func TestDirSourceGetByDigest(t *testing.T) {
	root := t.TempDir()
	for dir, mf := range map[string]string{
		"svc1":  `{"name":"svc","version":"1.0.0","repo":{"name":"x"}}`,
		"svc2":  `{"name":"svc","version":"2.0.0","repo":{"name":"x"}}`,
		"other": `{"name":"other","version":"1.0.0","repo":{"name":"x"}}`,
	} {
		if err := os.MkdirAll(filepath.Join(root, dir, FilesDir), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, dir, ManifestFile), []byte(mf), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	src := DirSource{Root: root}
	ctx := context.Background()
	old, err := src.Get(ctx, "svc@1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	other, err := src.Get(ctx, "other")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		ref, wantVersion string // wantVersion "" = not found
	}{
		{"svc@" + old.Digest, "1.0.0"}, // not the latest
		{"svc@sha256:" + strings.Repeat("0", 64), ""},
		{"svc@" + other.Digest, ""}, // a digest only matches under its own name
		{"svc@" + strings.TrimPrefix(old.Digest, "sha256:"), ""},
	} {
		tpl, err := src.Get(ctx, tc.ref)
		if tc.wantVersion == "" {
			if !errors.Is(err, ErrTemplateNotFound) {
				t.Errorf("%s: want not found, got %v %v", tc.ref, tpl, err)
			}
			continue
		}
		if err != nil || tpl.Manifest.Version != tc.wantVersion || tpl.Digest != old.Digest {
			t.Errorf("%s: want %s, got %v %v", tc.ref, tc.wantVersion, tpl, err)
		}
	}
	// A digest miss lists each build's digest, not just its version.
	_, err = src.Get(ctx, "svc@sha256:"+strings.Repeat("1", 64))
	if err == nil || !strings.Contains(err.Error(), "svc@1.0.0 ("+old.Digest+")") {
		t.Errorf("digest miss should list digests, got %v", err)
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
	for _, p := range []string{
		"files/.git/hooks/pre-commit", "files/sub/.git/config", "files/{{ \".git\" }}/config",
		"files/.GIT/hooks/pre-commit", "files/sub/.Git/config", "files/.git./config", "files/.git /config", "files/{{ \".GIT\" }}/config",
		"files/.g\u200cit/config", "files/{{ \".gi\u200dt\" }}/config", "files/.\ufeffgit/hooks/x",
		"files/GIT~1/hooks/pre-commit", "files/sub/git~1/config", "files/.git::$INDEX_ALLOCATION/config", "files/.Git. :stream/x",
	} {
		fsys := testFS()
		fsys[p] = &fstest.MapFile{Data: []byte("x")}
		if _, err := Render(mustLoad(t, fsys), map[string]any{"name": "ok", "owner": "o"}, nil); err == nil || !strings.Contains(err.Error(), "inside .git") {
			t.Errorf("%s: want .git error, got %v", p, err)
		}
	}
	fsys := testFS()
	fsys["files/.gitignore"] = &fstest.MapFile{Data: []byte("x")} // a prefix match is fine
	fsys["files/.github/workflows/ci.yml"] = &fstest.MapFile{Data: []byte("x")}
	fsys["files/.GITIGNORE.d/x"] = &fstest.MapFile{Data: []byte("x")}
	fsys["files/git/x"] = &fstest.MapFile{Data: []byte("x")}
	fsys["files/git~2/x"] = &fstest.MapFile{Data: []byte("x")}
	fsys["files/.gitx:y/x"] = &fstest.MapFile{Data: []byte("x")}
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

func TestParseManifestYAMLMatchesJSON(t *testing.T) {
	yamlManifest := `
name: svc
version: 1.0.0
inputs:
  - name: name
    required: true
    pattern: "^[a-z]+$"
  - {name: port, type: int, default: 8080}
  - {name: tier, enum: ["1", "2"], default: "2"}
repo:
  name: "{{ .name }}"
  topics: [feanor]
conditions:
  Dockerfile.tmpl: "true"
`
	jsonManifest := `{"name":"svc","version":"1.0.0","inputs":[{"name":"name","required":true,"pattern":"^[a-z]+$"},
		{"name":"port","type":"int","default":8080},{"name":"tier","enum":["1","2"],"default":"2"}],
		"repo":{"name":"{{ .name }}","topics":["feanor"]},"conditions":{"Dockerfile.tmpl":"true"}}`
	var got []string
	for _, src := range []string{yamlManifest, jsonManifest} {
		m, err := ParseManifest([]byte(src))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(m)
		got = append(got, string(b))
	}
	if got[0] != got[1] {
		t.Errorf("YAML and JSON parse differently:\n%s\n%s", got[0], got[1])
	}
}

func TestParseManifestErrors(t *testing.T) {
	for _, tc := range []struct{ src, want string }{
		{"name: x\nversion: 1.0.0\nrepo: {name: x}\ninptus: []\n", `unknown key "inptus"`},
		{"name: x\nversion: 1.0.0\nTitle: T\nrepo: {name: x}\n", `unknown key "Title"`},
		{"name: x\nversion: 1.0.0\nrepo: {name: x}\ninputs: [{name: p, Type: int}]\n", `unknown key "inputs.0.Type"`},
		{"name: x\nversion: 1.0.0\nname: y\nrepo: {name: x}\n", `mapping key "name" already defined at line 1`},
		{"name: x\nversion: 1.0.0\nrepo:\n  name: [x\n", "line 3"},
	} {
		if _, err := ParseManifest([]byte(tc.src)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: error %v, want %q", tc.src, err, tc.want)
		}
	}
}

func TestManifestFileNames(t *testing.T) {
	const m = `{"name":"svc","version":"1.0.0","repo":{"name":"x"}}`
	for _, tc := range []struct {
		files   []string
		wantErr string
	}{
		{[]string{ManifestFile}, ""},
		{[]string{LegacyManifestFile}, ""},
		{[]string{ManifestFile, LegacyManifestFile}, "keep one"},
		{nil, "no feanor.yaml"},
	} {
		fsys := fstest.MapFS{"files/README.md": {Data: []byte("x")}}
		for _, f := range tc.files {
			fsys[f] = &fstest.MapFile{Data: []byte(m)}
		}
		_, err := Load(fsys)
		if (tc.wantErr == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.wantErr)) {
			t.Errorf("%v: error %v, want %q", tc.files, err, tc.wantErr)
		}
	}
}

func TestCheck(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string // added to testFS
		want  []string          // substrings of the joined error; nil = passes
	}{
		{"valid template", nil, nil},
		{"misspelt input", map[string]string{"files/a.txt.tmpl": "{{ .naame }}"}, []string{`no entry for key "naame"`}},
		{"unknown function", map[string]string{"files/a.txt.tmpl": "{{ shout .name }}"}, []string{`function "shout" not defined`}},
		{"syntax error", map[string]string{"files/a.txt.tmpl": "{{ if .name }}"}, []string{"unexpected EOF"}},
		{"templated path", map[string]string{"files/{{ .nope }}/x": "x"}, []string{`path {{ .nope }}/x`}},
		{"non-tmpl files are not executed", map[string]string{"files/ci.yml": "${{ .naame }}"}, nil},
		{
			"every problem is reported",
			map[string]string{"files/a.tmpl": "{{ .one }}", "files/b.tmpl": "{{ .two }}"},
			[]string{`"one"`, `"two"`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fsys := testFS()
			for p, c := range tc.files {
				fsys[p] = &fstest.MapFile{Data: []byte(c)}
			}
			err := Check(mustLoad(t, fsys), nil)
			if tc.want == nil {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			for _, w := range tc.want {
				if err == nil || !strings.Contains(err.Error(), w) {
					t.Errorf("error %v, want it to contain %q", err, w)
				}
			}
		})
	}
}

// When every input has a default or enum, Check also runs the checks on the
// rendered result, so validate catches what preview_project would reject.
func TestCheckRendersWithAuthoredSamples(t *testing.T) {
	const manifest = `name: svc
version: 1.0.0
inputs:
  - {name: name, default: demo}
  - {name: tier, enum: ["1", "2", "3"], default: "3"}
repo: {name: "{{ .name }}"}
`
	for _, tc := range []struct {
		name  string
		files map[string]string
		extra string // appended to the manifest
		want  string
	}{
		{"reserved answers file", map[string]string{"files/.feanor/answers.json": "{}"}, "", "is reserved"},
		{"condition not a bool", map[string]string{"files/a": "x"}, "conditions: {a: \"{{ .tier }}\"}\n", "want true or false"},
		{"duplicate output path", map[string]string{"files/c": "x", "files/c.tmpl": "x"}, "", "duplicate output path"},
		{"invalid repo name", map[string]string{"files/a": "x"}, "", ""}, // placeholder replaced below
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := manifest + tc.extra
			if tc.name == "invalid repo name" {
				m = strings.Replace(manifest, `"{{ .name }}"`, `"{{ .name }} service"`, 1)
				tc.want = "not a valid repository name"
			}
			fsys := fstest.MapFS{ManifestFile: {Data: []byte(m)}}
			for p, c := range tc.files {
				fsys[p] = &fstest.MapFile{Data: []byte(c)}
			}
			if err := Check(mustLoad(t, fsys), nil); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %v, want %q", err, tc.want)
			}
		})
	}
}

func TestRenderRejectsInvalidRepoName(t *testing.T) {
	for _, name := range []string{"", "a/b", "a b", "..", strings.Repeat("a", 101)} {
		fsys := fstest.MapFS{
			ManifestFile: {Data: []byte("name: svc\nversion: 1.0.0\ninputs: [{name: repo_name}]\nrepo: {name: \"{{ .repo_name }}\"}\n")},
			"files/a":    {Data: []byte("x")},
		}
		if _, err := Render(mustLoad(t, fsys), map[string]any{"repo_name": name}, nil); err == nil || !strings.Contains(err.Error(), "not a valid repository name") {
			t.Errorf("%q: error %v", name, err)
		}
	}
}

func TestExamples(t *testing.T) {
	// Examples are checked like defaults when the manifest loads.
	for _, tc := range []struct{ input, want string }{
		{`{name: port, type: int, example: lots}`, `bad example`},
		{`{name: tier, enum: ["1", "2"], example: "3"}`, `example "3" is not one of 1, 2`},
		{`{name: slug, pattern: "^[a-z]+$", example: Nope}`, `example "Nope" does not match`},
	} {
		src := "name: x\nversion: 1.0.0\nrepo: {name: x}\ninputs:\n  - " + tc.input + "\n"
		if _, err := ParseManifest([]byte(src)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %v, want %q", tc.input, err, tc.want)
		}
	}

	// Check needs a default or example for required inputs, uses the
	// example as the sample, and then renders in full.
	const base = "name: svc\nversion: 1.0.0\nrepo: {name: \"{{ .name }}\"}\ninputs:\n  - {name: name, required: true%s}\n  - {name: replicas, type: int, required: true%s}\n"
	for _, tc := range []struct {
		nameExample, replicasExample string
		files                        map[string]string
		want                         string // "" = passes
	}{
		{"", ", example: 3", nil, `input "name": required with no default; add an example`},
		{", example: demo", ", example: 4", map[string]string{"files/a.tmpl": "{{ div 100 .replicas }}"}, ""},
		{", example: demo", ", example: 4", map[string]string{"files/.feanor/answers.json": "{}"}, "is reserved"},
	} {
		fsys := fstest.MapFS{ManifestFile: {Data: []byte(fmt.Sprintf(base, tc.nameExample, tc.replicasExample))}, "files/x": {Data: []byte("x")}}
		for p, c := range tc.files {
			fsys[p] = &fstest.MapFile{Data: []byte(c)}
		}
		err := Check(mustLoad(t, fsys), sprig.HermeticTxtFuncMap())
		if tc.want == "" && err != nil {
			t.Errorf("%v: unexpected error %v", tc.files, err)
		}
		if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%v: error %v, want %q", tc.files, err, tc.want)
		}
	}
}

func TestCheckSamplesAreRealInputs(t *testing.T) {
	for _, tc := range []struct {
		name   string
		inputs string // YAML list items
		conds  string
		files  map[string]string
		want   string // "" = passes
	}{
		{
			"int enum sample is converted",
			`{name: replicas, type: int, enum: ["1", "3"]}`, "",
			map[string]string{"files/a.tmpl": "{{ if gt .replicas 1 }}many{{ end }}"},
			"",
		},
		{
			"default with a newline is rejected like a real input",
			`{name: d, default: "a\nb"}`, "", nil, "control character",
		},
		{
			"empty default for a required input",
			`{name: d, required: true, default: ""}`, "", nil, "d: required",
		},
		{
			"excluded file is not executed",
			`{name: db}`, "conditions: {db.yaml.tmpl: '{{ ne .db \"\" }}'}\n",
			map[string]string{"files/db.yaml.tmpl": `{{ index (splitList "/" .db) 1 }}`},
			"",
		},
		{
			"excluded file is still parsed",
			`{name: db}`, "conditions: {db.yaml.tmpl: '{{ ne .db \"\" }}'}\n",
			map[string]string{"files/db.yaml.tmpl": "{{ if .db }}"},
			"unexpected EOF",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fsys := fstest.MapFS{
				ManifestFile: {Data: []byte("name: svc\nversion: 1.0.0\nrepo: {name: svc}\ninputs:\n  - " + tc.inputs + "\n" + tc.conds)},
				"files/x":    {Data: []byte("x")},
			}
			for p, c := range tc.files {
				fsys[p] = &fstest.MapFile{Data: []byte(c)}
			}
			err := Check(mustLoad(t, fsys), sprig.HermeticTxtFuncMap())
			if tc.want == "" && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("error %v, want %q", err, tc.want)
			}
		})
	}
}

func TestFeanorYmlIsReported(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "feanor.yml"), []byte("name: x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !HasManifest(dir) {
		t.Error("a directory with feanor.yml should be treated as a (broken) template")
	}
	if _, err := LoadDir(dir); err == nil || !strings.Contains(err.Error(), "name it feanor.yaml") {
		t.Errorf("error %v", err)
	}
	if HasManifest(filepath.Join(dir, "feanor.yml")) {
		t.Error("a file is not a template directory")
	}
}

func TestParseManifestFormats(t *testing.T) {
	for _, tc := range []struct {
		name, src, wantErr string // wantErr "" = loads
	}{
		{"JSON with an escaped slash", `{"name":"x","version":"1.0.0","description":"CI\/CD","repo":{"name":"x"}}`, ""},
		{"JSON duplicate keys", `{"name":"x","name":"y","version":"1.0.0","repo":{"name":"x"}}`, `duplicate object member name "name"`},
		{"JSON keys are case-sensitive", `{"Name":"x","version":"1.0.0","repo":{"name":"x"}}`, `unknown key "Name"`},
		{"leading document marker", "---\nname: x\nversion: 1.0.0\nrepo: {name: x}\n", ""},
		{"second YAML document", "name: x\nversion: 1.0.0\nrepo: {name: x}\n---\ninputs: []\n", "more than one YAML document"},
		{"number where text belongs", "name: x\nversion: 1.10\nrepo: {name: x}\n", "version: want string, got number; quote the value"},
		{"true where text belongs", "name: x\nversion: 1.0.0\nrepo: {name: x}\ninputs: [{name: a, enum: [true]}]\n", "inputs.0.enum.0: want string, got boolean; quote"},
		{"on/off/yes/no are text (YAML 1.2)", "name: x\nversion: 1.0.0\nrepo: {name: x}\ninputs: [{name: a, enum: [on, off, yes, no, y, n]}]\n", ""},
		{"trailing document marker", "name: x\nversion: 1.0.0\nrepo: {name: x}\n---\n", ""},
		{"trailing marker and comment", "name: x\nversion: 1.0.0\nrepo: {name: x}\n---\n# old section\n", ""},
		{"no quoting hint for a bool", "name: x\nversion: 1.0.0\nrepo: {name: x, private: \"yes\"}\n", "repo.private: want bool, got string"},
		{"wrong shape for the whole manifest", "- a\n- b\n", "the manifest: want templates.Manifest, got array"},
	} {
		_, err := ParseManifest([]byte(tc.src))
		if (tc.wantErr == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.wantErr)) {
			t.Errorf("%s: error %v, want %q", tc.name, err, tc.wantErr)
		}
	}
}

func TestStrayFeanorYmlBesideFeanorJSON(t *testing.T) {
	fsys := fstest.MapFS{
		LegacyManifestFile: {Data: []byte(`{"name":"x","version":"1.0.0","repo":{"name":"x"}}`)},
		"feanor.yml":       {Data: []byte("unrelated: true\n")},
		"files/a":          {Data: []byte("x")},
	}
	if _, err := Load(fsys); err != nil {
		t.Errorf("feanor.json template with a stray feanor.yml: %v", err)
	}
}

// A template whose path renders empty is skipped by the render, so Check
// only parses it: its code may need values only set when it is included.
func TestCheckSkipsTemplateWithEmptyPath(t *testing.T) {
	fsys := fstest.MapFS{
		ManifestFile: {Data: []byte("name: svc\nversion: 1.0.0\nrepo: {name: svc}\ninputs: [{name: db, default: \"\"}]\n")},
		"files/a":    {Data: []byte("x")},
		"files/{{ if .db }}db.yaml{{ end }}.tmpl": {Data: []byte("{{ .db.host }}")},
	}
	if err := Check(mustLoad(t, fsys), nil); err != nil {
		t.Errorf("skipped template executed: %v", err)
	}
	fsys["files/{{ if .db }}db.yaml{{ end }}.tmpl"] = &fstest.MapFile{Data: []byte("{{ if .db }}")}
	if err := Check(mustLoad(t, fsys), nil); err == nil || !strings.Contains(err.Error(), "unexpected EOF") {
		t.Errorf("skipped template not parsed: %v", err)
	}
}

func TestCheckWithoutSamples(t *testing.T) {
	// A missing example is reported, and every file is still parsed.
	fsys := fstest.MapFS{
		ManifestFile:   {Data: []byte("name: svc\nversion: 1.0.0\nrepo: {name: svc}\ninputs: [{name: name, required: true}]\n")},
		"files/a.tmpl": {Data: []byte("{{ if .name }}")},
	}
	err := Check(mustLoad(t, fsys), nil)
	for _, want := range []string{"add an example", "unexpected EOF"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error %v, want it to contain %q", err, want)
		}
	}
}

// Optional inputs are checked the way they are most often sent: left out.
func TestCheckLeavesOptionalInputsOut(t *testing.T) {
	fsys := fstest.MapFS{
		ManifestFile:   {Data: []byte("name: svc\nversion: 1.0.0\nrepo: {name: svc}\ninputs: [{name: db, example: pg/main}]\n")},
		"files/a.tmpl": {Data: []byte(`{{ index (splitList "/" .db) 1 }}`)},
	}
	if err := Check(mustLoad(t, fsys), sprig.HermeticTxtFuncMap()); err == nil || !strings.Contains(err.Error(), "index out of range") {
		t.Errorf("error %v, want the failure a preview without db would hit", err)
	}
}

func TestQuoteHintOnlyForText(t *testing.T) {
	_, err := ParseManifest([]byte("name: x\nversion: 1.0.0\nrepo: {name: x, private: \"yes\"}\n"))
	if err == nil || strings.Contains(err.Error(), "quote") {
		t.Errorf("error %v: a bool field must not get the quoting hint", err)
	}
}

func TestPreRenameManifestsAreReported(t *testing.T) {
	for _, name := range []string{"forge.yaml", "forge.json", "forge.yml"} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, name), []byte("name: x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if !HasManifest(dir) {
			t.Errorf("%s: should be treated as a (broken) template, so its error is shown", name)
		}
		if _, err := LoadDir(dir); err == nil || !strings.Contains(err.Error(), "found "+name+": Forge is now called Feanor; rename it feanor.yaml") {
			t.Errorf("%s: want a rename error, got %v", name, err)
		}
	}
	// A current manifest wins over a stray old one.
	dir := t.TempDir()
	for name, body := range map[string]string{"forge.yaml": "unrelated: true\n", "feanor.json": `{"name":"x","version":"1.0.0","repo":{"name":"x"}}`} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, FilesDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadDir(dir); err != nil {
		t.Errorf("feanor.json beside a stray forge.yaml: %v", err)
	}
}

func TestRepoTeams(t *testing.T) {
	manifest := func(teams string) fstest.MapFS {
		return fstest.MapFS{
			"feanor.yaml": {Data: []byte("name: svc\nversion: 1.0.0\ninputs:\n  - {name: owner, example: payments}\n  - {name: reviewers}\nrepo:\n  name: x\n  teams: " + teams + "\n")},
			"files/a.txt": {Data: []byte("a")},
		}
	}
	for _, tc := range []struct {
		name, teams string
		inputs      map[string]any
		want        []TeamAccess
		wantErr     string
	}{
		{
			"from inputs", `[{name: "{{ .owner }}", permission: maintain}, {name: sre, permission: pull}]`,
			map[string]any{"owner": "payments"},
			[]TeamAccess{{"payments", "maintain"}, {"sre", "pull"}},
			"",
		},
		{
			"empty name dropped", `[{name: "{{ .reviewers }}", permission: push}, {name: sre, permission: pull}]`,
			map[string]any{},
			[]TeamAccess{{"sre", "pull"}},
			"",
		},
		{
			"not a slug", `[{name: "{{ .owner }}", permission: push}]`,
			map[string]any{"owner": "Payments Team"},
			nil, "not a GitHub team slug",
		},
		{
			"listed twice", `[{name: "{{ .owner }}", permission: push}, {name: payments, permission: admin}]`,
			map[string]any{"owner": "payments"},
			nil, "listed twice",
		},
	} {
		tpl, err := Load(manifest(tc.teams))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		r, err := Render(tpl, tc.inputs, nil)
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%s: want error %q, got %v", tc.name, tc.wantErr, err)
			}
			continue
		}
		if err != nil || !slices.Equal(r.Repo.Teams, tc.want) {
			t.Errorf("%s: teams = %v, %v; want %v", tc.name, r.Repo.Teams, err, tc.want)
		}
	}
	// A bad permission fails at load, naming the allowed roles.
	if _, err := Load(manifest(`[{name: sre, permission: write}]`)); err == nil || !strings.Contains(err.Error(), "pull, triage, push, maintain, admin") {
		t.Errorf("bad permission: %v", err)
	}
	// templates validate (Check) catches a team that renders to a bad slug.
	tpl, err := Load(fstest.MapFS{
		"feanor.yaml": {Data: []byte("name: svc\nversion: 1.0.0\ninputs:\n  - {name: owner, required: true, example: payments}\nrepo:\n  name: x\n  teams: [{name: \"{{ .owner }} team\", permission: push}]\n")},
		"files/a.txt": {Data: []byte("a")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := Check(tpl, nil); err == nil || !strings.Contains(err.Error(), "not a GitHub team slug") {
		t.Errorf("Check: %v", err)
	}
}

func TestTeamList(t *testing.T) {
	tests := []struct {
		name  string
		teams []TeamAccess
		want  string
	}{
		{"none", nil, ""},
		{"one", []TeamAccess{{Name: "payments", Permission: "maintain"}}, "payments:maintain"},
		{"several keep order", []TeamAccess{{Name: "sre", Permission: "push"}, {Name: "payments", Permission: "admin"}}, "sre:push, payments:admin"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := TeamList(tt.teams); got != tt.want {
				t.Errorf("TeamList = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestIsTeamSlug(t *testing.T) {
	for s, want := range map[string]bool{
		"payments": true, "sre-oncall": true, "team_2": true, "0ps": true, strings.Repeat("a", 100): true,
		"": false, "Payments": false, "-sre": false, "_sre": false, "pay ments": false, "acme/payments": false, strings.Repeat("a", 101): false,
	} {
		if got := IsTeamSlug(s); got != want {
			t.Errorf("IsTeamSlug(%q) = %v, want %v", s, got, want)
		}
	}
}

func TestGoInitialisms(t *testing.T) {
	for in, want := range map[string]string{
		"billing-api": "BillingAPI", "user_id": "UserID", "http-server": "HTTPServer", "payments": "Payments",
		"json api v2": "JSONAPIV2", "Billing-Api": "BillingAPI", "": "", "a": "A", "utf8-reader": "UTF8Reader",
	} {
		if got := GoInitialisms(in); got != want {
			t.Errorf("GoInitialisms(%q) = %q, want %q", in, got, want)
		}
	}
}

// Funcs is what every template may call: Sprig's hermetic set plus
// goinitialisms, and never anything that reads the clock, randomness or
// the environment.
func TestFuncs(t *testing.T) {
	fm := Funcs()
	for _, name := range []string{"snakecase", "camelcase", "goinitialisms"} {
		if fm[name] == nil {
			t.Errorf("%s missing", name)
		}
	}
	for _, name := range []string{"now", "date", "randAlpha", "env", "expandenv", "uuidv4"} {
		if fm[name] != nil {
			t.Errorf("%s is not hermetic", name)
		}
	}
	fm["goinitialisms"] = nil
	if Funcs()["goinitialisms"] == nil {
		t.Error("Funcs shares its map between calls")
	}
}

// go-service writes module_prefix into CODEOWNERS, so its pattern keeps out
// what would add an owner there.
func TestGoServiceModulePrefix(t *testing.T) {
	tpl, err := LoadDir(filepath.Join("..", "..", "templates", "go-service"))
	if err != nil {
		t.Fatal(err)
	}
	in := func(prefix string) map[string]any {
		return map[string]any{"name": "billing-api", "owner": "payments", "module_prefix": prefix}
	}
	for _, ok := range []string{"github.com/acme", "github.com/acme/", "gitlab.example.com/group/sub", "example.com"} {
		if _, err := tpl.Manifest.ResolveInputs(in(ok)); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"mallory @acme", "github.com/acme @mallory", "@acme", "github.com/../x y", "github.com/acme\n* @evil", "github.com/acme/..", "github.com/./x"} {
		if _, err := tpl.Manifest.ResolveInputs(in(bad)); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// Warnings names each unpatterned string input used in a path once, at its
// first path, however it's read there; patterned, enum, int and bool inputs,
// inputs used only in contents, and paths that don't parse give none.
func TestWarnings(t *testing.T) {
	if got := Warnings(mustLoad(t, testFS()), Funcs()); len(got) != 0 {
		t.Errorf("without unpatterned path inputs: %q", got)
	}
	for _, c := range []struct {
		paths []string
		want  string // the warned path; empty for no warning
	}{
		{[]string{"files/{{ .owner }}/x.txt"}, "{{ .owner }}"}, // the directory, first
		{[]string{"files/t/{{ $.owner | lower }}.txt"}, "t/{{ $.owner | lower }}.txt"},
		{[]string{"files/t/{{ if .owner }}x{{ end }}.txt"}, "t/{{ if .owner }}x{{ end }}.txt"},
		{[]string{"files/t/{{ with $x := 1 }}{{ printf \"%s\" $.owner }}{{ end }}.txt"}, "t/{{ with $x := 1 }}{{ printf \"%s\" $.owner }}{{ end }}.txt"},
		{[]string{"files/t/{{ range $i, $e := list 1 }}{{ $.owner }}{{ end }}.txt"}, "t/{{ range $i, $e := list 1 }}{{ $.owner }}{{ end }}.txt"},
		{[]string{"files/a/{{ .owner }}/x.txt", "files/a/{{ .owner }}/y.txt"}, "a/{{ .owner }}"},
		{[]string{"files/{{ .name }}-{{ .tier }}-{{ .port }}-{{ .with_docker }}.txt"}, ""},
		{[]string{"files/{{ .owner.txt"}, ""},
		// Inside with and range, dot is something else: .owner isn't the input.
		{[]string{"files/t/{{ with .name }}{{ .owner }}{{ end }}.txt"}, ""},
		{[]string{"files/t/{{ range list 1 }}{{ .owner }}{{ end }}.txt"}, ""},
		{[]string{"files/t/{{ with .tier }}x{{ else }}{{ .owner }}{{ end }}.txt"}, "t/{{ with .tier }}x{{ else }}{{ .owner }}{{ end }}.txt"},
		// with . and with $ leave dot as the inputs.
		{[]string{"files/t/{{ with $ }}{{ .owner }}{{ end }}.txt"}, "t/{{ with $ }}{{ .owner }}{{ end }}.txt"},
		{[]string{"files/t/{{ with . }}{{ .owner }}{{ end }}.txt"}, "t/{{ with . }}{{ .owner }}{{ end }}.txt"},
		{[]string{"files/t/{{ with $v := $ }}{{ .owner }}{{ end }}.txt"}, "t/{{ with $v := $ }}{{ .owner }}{{ end }}.txt"},
		{[]string{"files/t/{{ with $v := . }}{{ .owner }}{{ end }}.txt"}, "t/{{ with $v := . }}{{ .owner }}{{ end }}.txt"},
		{[]string{"files/t/{{ range list 1 }}{{ with . }}{{ .owner }}{{ end }}{{ end }}.txt"}, ""},
	} {
		fsys := testFS()
		for _, p := range c.paths {
			fsys[p] = &fstest.MapFile{Data: []byte("x")}
		}
		got := Warnings(mustLoad(t, fsys), Funcs())
		switch {
		case c.want == "" && len(got) != 0:
			t.Errorf("%q: Warnings = %q, want none", c.paths, got)
		case c.want != "" && (len(got) != 1 || !strings.Contains(got[0], `input "owner" is used in the path `+c.want+" but")):
			t.Errorf("%q: Warnings = %q, want one for owner at %s", c.paths, got, c.want)
		}
	}
}

func TestCanonicalVersion(t *testing.T) {
	tests := []struct{ in, want string }{
		{"1.0.0", "v1.0.0"},
		{"v1.0.0", "v1.0.0"},
		{"1.0", "v1.0.0"},
		{"v2", "v2.0.0"},
		{"1.0.0+build.7", "v1.0.0"},
		{"1.2.3-rc.1", "v1.2.3-rc.1"},
		{"latest", ""},
		{"", ""},
	}
	for _, tt := range tests {
		if got := CanonicalVersion(tt.in); got != tt.want {
			t.Errorf("CanonicalVersion(%q) = %q; want %q", tt.in, got, tt.want)
		}
	}
}
