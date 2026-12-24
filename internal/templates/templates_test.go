package templates

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
	require.NoError(t, err, "Load")
	return tpl
}

// assertErr asserts that err is nil when want is "" and contains want
// otherwise.
func assertErr(t *testing.T, err error, want string, msgAndArgs ...any) {
	t.Helper()
	if want == "" {
		assert.NoError(t, err, msgAndArgs...)
	} else {
		assert.ErrorContains(t, err, want, msgAndArgs...)
	}
}

func files(r *Rendered) map[string]File {
	m := map[string]File{}
	for _, f := range r.Files {
		m[f.Path] = f
	}
	return m
}

// A template listed without its files (Source.List) is refused, not
// rendered as if it had none.
func TestRenderNeedsFiles(t *testing.T) {
	tpl := mustLoad(t, testFS())
	tpl.FS = nil
	_, err := Render(tpl, map[string]any{"name": "billing", "owner": "team-pay"}, nil)
	require.ErrorContains(t, err, "has no files")
}

func TestRender(t *testing.T) {
	tpl := mustLoad(t, testFS())
	r, err := Render(tpl, map[string]any{"name": "billing", "owner": "team-pay"}, nil)
	require.NoError(t, err, "Render")
	got := files(r)

	assert.Equal(t, "# billing\nOwned by team-pay on port 8080.\n", string(got["README.md"].Content), "README")
	assert.Contains(t, string(got[".github/workflows/ci.yml"].Content), "${{ github.sha }}", "non-.tmpl file must be copied verbatim")
	assert.Contains(t, keys(got), "cmd/billing/main.go", "templated path not rendered")
	assert.Contains(t, keys(got), "Dockerfile", "Dockerfile should be included when with_docker defaults to true")
	assert.True(t, got["scripts/run.sh"].Executable, "executable bit lost")
	assert.Equal(t, "billing", r.Repo.Name, "repo")
	assert.True(t, r.Repo.Private, "repo private")
	if assert.Len(t, r.Repo.Topics, 2, "topics") {
		assert.Equal(t, "tier-3", r.Repo.Topics[1], "topics")
	}

	var a Answers
	require.NoError(t, json.Unmarshal(got[AnswersPath].Content, &a), "answers")
	assert.Equal(t, "svc", a.Template, "answers")
	assert.Equal(t, tpl.Digest, a.Digest, "answers")
	assert.Equal(t, "team-pay", a.Inputs["owner"], "answers")
}

func TestRenderCondition(t *testing.T) {
	tpl := mustLoad(t, testFS())
	r, err := Render(tpl, map[string]any{"name": "billing", "owner": "x", "with_docker": false}, nil)
	require.NoError(t, err)
	assert.NotContains(t, keys(files(r)), "Dockerfile", "Dockerfile should be skipped when with_docker=false")
}

func TestRenderDeterministic(t *testing.T) {
	tpl := mustLoad(t, testFS())
	in := map[string]any{"name": "billing", "owner": "x"}
	a, _ := Render(tpl, in, nil)
	b, _ := Render(tpl, in, nil)
	require.Len(t, b.Files, len(a.Files), "file count differs")
	for i := range a.Files {
		require.Equal(t, a.Files[i].Path, b.Files[i].Path, "render not deterministic at %s", a.Files[i].Path)
		require.Equal(t, a.Files[i].Content, b.Files[i].Content, "render not deterministic at %s", a.Files[i].Path)
	}
}

func TestResolveInputsReportsAllProblems(t *testing.T) {
	tpl := mustLoad(t, testFS())
	_, err := tpl.Manifest.ResolveInputs(map[string]any{
		"name": "Bad Name", "port": 1.5, "tier": "9", "nope": 1,
	})
	var ie *InputError
	require.ErrorAs(t, err, &ie)
	want := []string{"name:", "nope: unknown", "owner: required", "port:", "tier:"}
	for _, w := range want {
		found := slices.ContainsFunc(ie.Problems, func(p string) bool { return strings.HasPrefix(p, w) })
		assert.True(t, found, "missing problem %q in %v", w, ie.Problems)
	}
}

func TestCoercion(t *testing.T) {
	tpl := mustLoad(t, testFS())
	got, err := tpl.Manifest.ResolveInputs(map[string]any{
		"name": "ok-name", "owner": "o", "port": float64(9000), "with_docker": "false",
	})
	require.NoError(t, err)
	assert.Equal(t, 9000, got["port"], "coercion failed")
	assert.Equal(t, false, got["with_docker"], "coercion failed")
}

// Int inputs are bounded, so a template looping over one can't be made to
// build without end; JSON's floats and strings are held to the same range.
func TestIntInputBounds(t *testing.T) {
	m := mustLoad(t, testFS()).Manifest
	for _, ok := range []any{1_000_000, -1_000_000, float64(1_000_000), "999999"} {
		_, err := m.ResolveInputs(map[string]any{"name": "ok", "owner": "o", "port": ok})
		require.NoError(t, err, "%v", ok)
	}
	for _, bad := range []any{1_000_001, int64(-1_000_001), float64(35184372088832), float64(1e300), "9223372036854775807", "99999999999999999999"} {
		// An integer out of range is told the range, however it was spelled.
		_, err := m.ResolveInputs(map[string]any{"name": "ok", "owner": "o", "port": bad})
		require.ErrorContains(t, err, "from -1000000 to 1000000", "%v", bad)
	}
	_, err := m.ResolveInputs(map[string]any{"name": "ok", "owner": "o", "port": 1.5})
	require.Error(t, err, "1.5 accepted")
	// The value is echoed in the error only in part.
	for _, long := range []string{strings.Repeat("9", 1<<20), strings.Repeat("x", 1<<20)} {
		_, err := m.ResolveInputs(map[string]any{"name": "ok", "owner": "o", "port": long})
		require.Error(t, err, "a 1 MiB string %.8q... accepted", long)
		// Checked only once the message is short, so a failure doesn't
		// print the whole value.
		if assert.LessOrEqual(t, len(err.Error()), 512, "a 1 MiB string: bytes of error") {
			assert.Contains(t, err.Error(), strconv.Quote(long[:maxEcho])+"...", "a 1 MiB string: want its first %d and a mark", maxEcho)
		}
	}
}

// A render stops at MaxRenderedBytes in all, however its loops are built.
func TestRenderOutputBounded(t *testing.T) {
	fsys := testFS()
	fsys["files/a.txt.tmpl"] = &fstest.MapFile{Data: []byte(`{{ range until 40 }}{{ repeat 1048576 "a" }}{{ end }}`)}
	fsys["files/b.txt.tmpl"] = &fstest.MapFile{Data: []byte(`{{ range until 40 }}{{ repeat 1048576 "b" }}{{ end }}`)}
	_, err := Render(mustLoad(t, fsys), map[string]any{"name": "ok", "owner": "o"}, Funcs())
	require.ErrorIs(t, err, errRenderTooLarge, "80 MiB across two files")
	delete(fsys, "files/b.txt.tmpl")
	_, err = Render(mustLoad(t, fsys), map[string]any{"name": "ok", "owner": "o"}, Funcs())
	require.NoError(t, err, "40 MiB")
	// Files copied as they are count too.
	fsys["files/big.bin"] = &fstest.MapFile{Data: make([]byte, 30<<20)}
	_, err = Render(mustLoad(t, fsys), map[string]any{"name": "ok", "owner": "o"}, Funcs())
	require.ErrorIs(t, err, errRenderTooLarge, "40 MiB rendered and 30 MiB copied")
	// A file whose path renders empty is not written, so it doesn't count.
	delete(fsys, "files/big.bin")
	fsys[`files/{{ if false }}big.bin{{ end }}`] = &fstest.MapFile{Data: make([]byte, 30<<20)}
	_, err = Render(mustLoad(t, fsys), map[string]any{"name": "ok", "owner": "o"}, Funcs())
	require.NoError(t, err, "40 MiB rendered and 30 MiB skipped")
	fsys[`files/{{ if false }}big.txt{{ end }}.tmpl`] = &fstest.MapFile{Data: []byte(`{{ range until 30 }}{{ repeat 1048576 "c" }}{{ end }}`)}
	_, err = Render(mustLoad(t, fsys), map[string]any{"name": "ok", "owner": "o"}, Funcs())
	assert.NoError(t, err, "40 MiB rendered and a 30 MiB template skipped")
}

func TestPathEscapeRejected(t *testing.T) {
	fsys := testFS()
	fsys["files/{{ .name }}.tmpl"] = &fstest.MapFile{Data: []byte("x")}
	tpl := mustLoad(t, fsys)
	_, err := Render(tpl, map[string]any{"name": "ok", "owner": "o"}, nil)
	require.NoError(t, err, "plain templated path should work")
	fsys["files/escape.tmpl"] = &fstest.MapFile{Data: []byte("x")}
	fsys["files/{{ \"..\" }}/evil"] = &fstest.MapFile{Data: []byte("x")}
	tpl = mustLoad(t, fsys)
	_, err = Render(tpl, map[string]any{"name": "ok", "owner": "o"}, nil)
	require.Error(t, err, "expected error for a path escaping the project")
}

func TestDigestChangesWithContent(t *testing.T) {
	a := mustLoad(t, testFS())
	fsys := testFS()
	fsys["files/README.md.tmpl"] = &fstest.MapFile{Data: []byte("changed")}
	b := mustLoad(t, fsys)
	require.NotEqual(t, a.Digest, b.Digest, "digest should change when content changes")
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
		_, err := ParseManifest([]byte(m))
		assert.Error(t, err, name)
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
	require.NoError(t, err)
	for _, tc := range []struct {
		given   map[string]any
		wantErr bool
	}{
		{nil, false},
		{map[string]any{"tier": "gold"}, false},
		{map[string]any{"tier": "bronze"}, true},
	} {
		_, err := m.ResolveInputs(tc.given)
		if tc.wantErr {
			assert.Error(t, err, "%v", tc.given)
		} else {
			assert.NoError(t, err, "%v", tc.given)
		}
	}
}

func TestSymlinkRejected(t *testing.T) {
	fsys := testFS()
	fsys["files/link"] = &fstest.MapFile{Data: []byte("../../secret"), Mode: fs.ModeSymlink}
	_, err := Load(fsys)
	assert.ErrorContains(t, err, "symlink")
}

func TestDirSourceMultipleVersions(t *testing.T) {
	root := t.TempDir()
	for dir, ver := range map[string]string{"a": "1.0.0", "b": "2.0.0", "c": "1.10.0", "d": "3.0.0-rc.1"} {
		files := filepath.Join(root, dir, FilesDir)
		require.NoError(t, os.MkdirAll(files, 0o755))
		mf := `{"name":"svc","version":"` + ver + `","repo":{"name":"x"}}`
		require.NoError(t, os.WriteFile(filepath.Join(root, dir, ManifestFile), []byte(mf), 0o644))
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
		t.Run(tc.ref, func(t *testing.T) {
			tpl, err := src.Get(t.Context(), tc.ref)
			if tc.wantVersion == "" {
				require.ErrorIs(t, err, ErrTemplateNotFound)
				return
			}
			if assert.NoError(t, err) {
				assert.Equal(t, tc.wantVersion, tpl.Manifest.Version)
			}
		})
	}
}

func TestDirSourceGetByDigest(t *testing.T) {
	root := t.TempDir()
	for dir, mf := range map[string]string{
		"svc1":  `{"name":"svc","version":"1.0.0","repo":{"name":"x"}}`,
		"svc2":  `{"name":"svc","version":"2.0.0","repo":{"name":"x"}}`,
		"other": `{"name":"other","version":"1.0.0","repo":{"name":"x"}}`,
	} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, dir, FilesDir), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, dir, ManifestFile), []byte(mf), 0o644))
	}
	src := DirSource{Root: root}
	ctx := t.Context()
	old, err := src.Get(ctx, "svc@1.0.0")
	require.NoError(t, err)
	other, err := src.Get(ctx, "other")
	require.NoError(t, err)
	for _, tc := range []struct {
		ref, wantVersion string // wantVersion "" = not found
	}{
		{"svc@" + old.Digest, "1.0.0"}, // not the latest
		{"svc@sha256:" + strings.Repeat("0", 64), ""},
		{"svc@" + other.Digest, ""}, // a digest only matches under its own name
		{"svc@" + strings.TrimPrefix(old.Digest, "sha256:"), ""},
	} {
		t.Run(tc.ref, func(t *testing.T) {
			tpl, err := src.Get(ctx, tc.ref)
			if tc.wantVersion == "" {
				require.ErrorIs(t, err, ErrTemplateNotFound, "%s: got %v", tc.ref, tpl)
				return
			}
			if assert.NoError(t, err) {
				assert.Equal(t, tc.wantVersion, tpl.Manifest.Version)
				assert.Equal(t, old.Digest, tpl.Digest)
			}
		})
	}
	// A digest miss lists each build's digest, not just its version.
	_, err = src.Get(ctx, "svc@sha256:"+strings.Repeat("1", 64))
	assert.ErrorContains(t, err, "svc@1.0.0 ("+old.Digest+")", "digest miss should list digests")
}

func TestDirSourceReportsLoadErrors(t *testing.T) {
	root := t.TempDir()
	for dir, ver := range map[string]string{"good": "1.0.0", "bad": "2024.06"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, dir, FilesDir), 0o755))
		mf := `{"name":"` + dir + `","version":"` + ver + `","repo":{"name":"x"}}`
		require.NoError(t, os.WriteFile(filepath.Join(root, dir, ManifestFile), []byte(mf), 0o644))
	}
	src := DirSource{Root: root}
	all, err := src.List(t.Context())
	require.NoError(t, err, "List")
	require.Len(t, all, 1, "List")
	for _, tc := range []struct {
		ref, want string
	}{
		{"bad", "must be semver"},
		{"good@9.9.9", "available: good@1.0.0"},
	} {
		t.Run(tc.ref, func(t *testing.T) {
			_, err := src.Get(t.Context(), tc.ref)
			require.ErrorIs(t, err, ErrTemplateNotFound)
			assert.ErrorContains(t, err, tc.want)
		})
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
		assertErr(t, err, tc.wantErr, "%q", tc.owner)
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
		_, err := Render(mustLoad(t, fsys), map[string]any{"name": "ok", "owner": "o"}, nil)
		require.ErrorContains(t, err, "inside .git", p)
	}
	fsys := testFS()
	fsys["files/.gitignore"] = &fstest.MapFile{Data: []byte("x")} // a prefix match is fine
	fsys["files/.github/workflows/ci.yml"] = &fstest.MapFile{Data: []byte("x")}
	fsys["files/.GITIGNORE.d/x"] = &fstest.MapFile{Data: []byte("x")}
	fsys["files/git/x"] = &fstest.MapFile{Data: []byte("x")}
	fsys["files/git~2/x"] = &fstest.MapFile{Data: []byte("x")}
	fsys["files/.gitx:y/x"] = &fstest.MapFile{Data: []byte("x")}
	_, err := Render(mustLoad(t, fsys), map[string]any{"name": "ok", "owner": "o"}, nil)
	assert.NoError(t, err, ".gitignore")
}

// writeTemplate writes a minimal valid template into dir.
func writeTemplate(t *testing.T, dir, readme string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, FilesDir), 0o755))
	files := map[string]string{
		ManifestFile:                         `{"name":"svc","version":"1.0.0","repo":{"name":"x"}}`,
		filepath.Join(FilesDir, "README.md"): readme,
	}
	for name, content := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
	}
}

func TestDirSourceRejectsSymlinks(t *testing.T) {
	outside := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(outside, "secret"), []byte("s3cr3t"), 0o600))
	for _, tc := range []struct {
		name, link string // link is created at <template>/files/<name> pointing at tc.link
	}{
		{"leak.txt", filepath.Join(outside, "secret")},
		{"dir", outside},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "svc")
			writeTemplate(t, dir, "# x\n")
			require.NoError(t, os.Symlink(tc.link, filepath.Join(dir, FilesDir, tc.name)))
			_, err := DirSource{Root: root}.Get(t.Context(), "svc")
			assert.ErrorContains(t, err, "symlinks are not allowed")
		})
	}
}

// The digest must cover exactly what renders, even if the directory changes
// after loading.
func TestDirSourceSnapshot(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "svc")
	writeTemplate(t, dir, "original\n")
	tpl, err := DirSource{Root: root}.Get(t.Context(), "svc")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, FilesDir, "README.md"), []byte("changed\n"), 0o644))
	r, err := Render(tpl, nil, nil)
	require.NoError(t, err)
	for _, f := range r.Files {
		if f.Path == "README.md" {
			assert.Equal(t, "original\n", string(f.Content), "rendered from disk, want the loaded snapshot")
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
		require.NoError(t, err)
		b, _ := json.Marshal(m)
		got = append(got, string(b))
	}
	assert.Equal(t, got[1], got[0], "YAML and JSON parse differently")
}

func TestParseManifestErrors(t *testing.T) {
	for _, tc := range []struct{ src, want string }{
		{"name: x\nversion: 1.0.0\nrepo: {name: x}\ninptus: []\n", `unknown key "inptus"`},
		{"name: x\nversion: 1.0.0\nTitle: T\nrepo: {name: x}\n", `unknown key "Title"`},
		{"name: x\nversion: 1.0.0\nrepo: {name: x}\ninputs: [{name: p, Type: int}]\n", `unknown key "inputs.0.Type"`},
		{"name: x\nversion: 1.0.0\nname: y\nrepo: {name: x}\n", `mapping key "name" already defined at line 1`},
		{"name: x\nversion: 1.0.0\nrepo:\n  name: [x\n", "line 3"},
	} {
		_, err := ParseManifest([]byte(tc.src))
		assert.ErrorContains(t, err, tc.want, "%q", tc.src)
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
		assertErr(t, err, tc.wantErr, "%v", tc.files)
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
				require.NoError(t, err, "unexpected error")
				return
			}
			for _, w := range tc.want {
				assert.ErrorContains(t, err, w)
			}
		})
	}
}

// Text agents read from the manifest must be what the user sees, and fit
// what list_templates shows.
func TestCheckText(t *testing.T) {
	rlo := string(rune(0x202E))  // right-to-left override
	tag := string(rune(0xE0041)) // tag character: a hidden "A"
	zwsp := string(rune(0x200B)) // zero-width space
	vs := string(rune(0xE0100))  // supplementary variation selector
	manifest := func(title, desc, input string) string {
		return fmt.Sprintf("name: svc\nversion: 1.0.0\ntitle: %q\ndescription: %q\ninputs:\n  - %s\nrepo: {name: svc}\n", title, desc, input)
	}
	plain := `{name: tier, description: "Service tier.", enum: ["1", "2"], default: "1"}`
	for _, tc := range []struct {
		name     string
		manifest string
		path     string
		want     []string
	}{
		{"plain text passes", manifest("Svc", "A service.", plain), "", nil},
		{"text at its limits passes", manifest(strings.Repeat("t", MaxTitle), strings.Repeat("d", MaxDescription), plain), "", nil},
		{"hidden character in the title", manifest("Svc"+rlo, "A service.", plain), "", []string{"title has 1 invisible"}},
		{"tag characters in the description", manifest("Svc", "A service."+tag+tag, plain), "", []string{"description has 2 invisible"}},
		{
			"hidden characters in an input",
			manifest("Svc", "A service.", `{name: tier, description: "Tier`+zwsp+`", enum: ["1`+vs+`", "2`+rlo+`"], default: "2`+rlo+`"}`+
				"\n  - "+`{name: zone, pattern: "^.*`+zwsp+`?$", example: "x`+tag+`"}`),
			"",
			[]string{`input "tier" description has 1`, `input "tier" enum value has 1`, `input "tier" default has 1`, `input "zone" pattern has 1`, `input "zone" example has 1`},
		},
		{"title too long", manifest(strings.Repeat("t", MaxTitle+1), "A service.", plain), "", []string{"title is 201 bytes, over 200"}},
		{"description too long", manifest("Svc", strings.Repeat("d", MaxDescription+1), plain), "", []string{"description is 2049 bytes, over 2048"}},
		{
			"input description too long",
			manifest("Svc", "A service.", `{name: tier, description: "`+strings.Repeat("d", MaxInputDescription+1)+`"}`),
			"",
			[]string{`input "tier" description is 1025 bytes`},
		},
		{
			"rules list_templates couldn't show as they are",
			manifest("Svc", "A service.", `{name: tier, enum: ["a`+string(rune(0x2028))+`b", "`+strings.Repeat("e", MaxStringInput+1)+`"], pattern: "^.*`+string(rune(0x2029))+`?$"}`+
				"\n  - "+`{name: zone, default: "`+zwsp+string(rune(0x2028))+`"}`),
			"",
			[]string{
				`input "tier" enum value has a line or paragraph separator`, `input "tier" enum value is 1025 bytes, over 1024: list_templates leaves it out`,
				`input "tier" pattern has a line or paragraph separator`, `input "zone" default has 1 invisible`, `input "zone" default has a line or paragraph separator`,
			},
		},
		{"hidden character in a file path", manifest("Svc", "A service.", plain), "files/readme" + rlo + "txt.sh", []string{"has 1 invisible or control character(s): rename it"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fsys := fstest.MapFS{ManifestFile: {Data: []byte(tc.manifest)}, "files/README.md": {Data: []byte("x")}}
			if tc.path != "" {
				fsys[tc.path] = &fstest.MapFile{Data: []byte("x")}
			}
			err := Check(mustLoad(t, fsys), nil)
			if tc.want == nil {
				require.NoError(t, err)
				return
			}
			for _, w := range tc.want {
				assert.ErrorContains(t, err, w)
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
			assert.ErrorContains(t, Check(mustLoad(t, fsys), nil), tc.want)
		})
	}
}

func TestRenderRejectsInvalidRepoName(t *testing.T) {
	for _, name := range []string{"", "a/b", "a b", "..", strings.Repeat("a", 101)} {
		fsys := fstest.MapFS{
			ManifestFile: {Data: []byte("name: svc\nversion: 1.0.0\ninputs: [{name: repo_name}]\nrepo: {name: \"{{ .repo_name }}\"}\n")},
			"files/a":    {Data: []byte("x")},
		}
		_, err := Render(mustLoad(t, fsys), map[string]any{"repo_name": name}, nil)
		assert.ErrorContains(t, err, "not a valid repository name", "%q", name)
	}
}

func TestExamples(t *testing.T) {
	// Examples are checked like defaults when the manifest loads.
	for _, tc := range []struct{ input, want string }{
		{`{name: port, type: int, example: lots}`, `bad example`},
		{`{name: tier, enum: ["1", "2"], example: "3"}`, `example "3" is not one of 1, 2`},
		{`{name: slug, pattern: "^[a-z]+$", example: Nope}`, `example "Nope" does not match`},
	} {
		t.Run(tc.input, func(t *testing.T) {
			src := "name: x\nversion: 1.0.0\nrepo: {name: x}\ninputs:\n  - " + tc.input + "\n"
			_, err := ParseManifest([]byte(src))
			require.ErrorContains(t, err, tc.want)
		})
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
		assertErr(t, err, tc.want, "%v", tc.files)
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
			if tc.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.want)
			}
		})
	}
}

func TestFeanorYmlIsReported(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "feanor.yml"), []byte("name: x\n"), 0o644))
	assert.True(t, HasManifest(dir), "a directory with feanor.yml should be treated as a (broken) template")
	_, err := LoadDir(dir)
	require.ErrorContains(t, err, "name it feanor.yaml")
	assert.False(t, HasManifest(filepath.Join(dir, "feanor.yml")), "a file is not a template directory")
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
		assertErr(t, err, tc.wantErr, tc.name)
	}
}

func TestStrayFeanorYmlBesideFeanorJSON(t *testing.T) {
	fsys := fstest.MapFS{
		LegacyManifestFile: {Data: []byte(`{"name":"x","version":"1.0.0","repo":{"name":"x"}}`)},
		"feanor.yml":       {Data: []byte("unrelated: true\n")},
		"files/a":          {Data: []byte("x")},
	}
	_, err := Load(fsys)
	assert.NoError(t, err, "feanor.json template with a stray feanor.yml")
}

// A template whose path renders empty is skipped by the render, so Check
// only parses it: its code may need values only set when it is included.
func TestCheckSkipsTemplateWithEmptyPath(t *testing.T) {
	fsys := fstest.MapFS{
		ManifestFile: {Data: []byte("name: svc\nversion: 1.0.0\nrepo: {name: svc}\ninputs: [{name: db, default: \"\"}]\n")},
		"files/a":    {Data: []byte("x")},
		"files/{{ if .db }}db.yaml{{ end }}.tmpl": {Data: []byte("{{ .db.host }}")},
	}
	require.NoError(t, Check(mustLoad(t, fsys), nil), "skipped template executed")
	fsys["files/{{ if .db }}db.yaml{{ end }}.tmpl"] = &fstest.MapFile{Data: []byte("{{ if .db }}")}
	assert.ErrorContains(t, Check(mustLoad(t, fsys), nil), "unexpected EOF", "skipped template not parsed")
}

func TestCheckWithoutSamples(t *testing.T) {
	// A missing example is reported, and every file is still parsed.
	fsys := fstest.MapFS{
		ManifestFile:   {Data: []byte("name: svc\nversion: 1.0.0\nrepo: {name: svc}\ninputs: [{name: name, required: true}]\n")},
		"files/a.tmpl": {Data: []byte("{{ if .name }}")},
	}
	err := Check(mustLoad(t, fsys), nil)
	for _, want := range []string{"add an example", "unexpected EOF"} {
		assert.ErrorContains(t, err, want)
	}
}

// Optional inputs are checked the way they are most often sent: left out.
func TestCheckLeavesOptionalInputsOut(t *testing.T) {
	fsys := fstest.MapFS{
		ManifestFile:   {Data: []byte("name: svc\nversion: 1.0.0\nrepo: {name: svc}\ninputs: [{name: db, example: pg/main}]\n")},
		"files/a.tmpl": {Data: []byte(`{{ index (splitList "/" .db) 1 }}`)},
	}
	assert.ErrorContains(t, Check(mustLoad(t, fsys), sprig.HermeticTxtFuncMap()), "index out of range", "want the failure a preview without db would hit")
}

func TestQuoteHintOnlyForText(t *testing.T) {
	_, err := ParseManifest([]byte("name: x\nversion: 1.0.0\nrepo: {name: x, private: \"yes\"}\n"))
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "quote", "a bool field must not get the quoting hint")
}

func TestPreRenameManifestsAreReported(t *testing.T) {
	for _, name := range []string{"forge.yaml", "forge.json", "forge.yml"} {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("name: x\n"), 0o644))
		assert.True(t, HasManifest(dir), "%s: should be treated as a (broken) template, so its error is shown", name)
		_, err := LoadDir(dir)
		require.ErrorContains(t, err, "found "+name+": Forge is now called Feanor; rename it feanor.yaml", name)
	}
	// A current manifest wins over a stray old one.
	dir := t.TempDir()
	for name, body := range map[string]string{"forge.yaml": "unrelated: true\n", "feanor.json": `{"name":"x","version":"1.0.0","repo":{"name":"x"}}`} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644))
	}
	require.NoError(t, os.MkdirAll(filepath.Join(dir, FilesDir), 0o755))
	_, err := LoadDir(dir)
	assert.NoError(t, err, "feanor.json beside a stray forge.yaml")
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
		t.Run(tc.name, func(t *testing.T) {
			tpl, err := Load(manifest(tc.teams))
			require.NoError(t, err)
			r, err := Render(tpl, tc.inputs, nil)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			if assert.NoError(t, err) {
				assert.Equal(t, tc.want, r.Repo.Teams, "teams")
			}
		})
	}
	// A bad permission fails at load, naming the allowed roles.
	_, err := Load(manifest(`[{name: sre, permission: write}]`))
	require.ErrorContains(t, err, "pull, triage, push, maintain, admin", "bad permission")
	// templates validate (Check) catches a team that renders to a bad slug.
	tpl, err := Load(fstest.MapFS{
		"feanor.yaml": {Data: []byte("name: svc\nversion: 1.0.0\ninputs:\n  - {name: owner, required: true, example: payments}\nrepo:\n  name: x\n  teams: [{name: \"{{ .owner }} team\", permission: push}]\n")},
		"files/a.txt": {Data: []byte("a")},
	})
	require.NoError(t, err)
	assert.ErrorContains(t, Check(tpl, nil), "not a GitHub team slug", "Check")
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
			assert.Equal(t, tt.want, TeamList(tt.teams))
		})
	}
}

func TestIsTeamSlug(t *testing.T) {
	for s, want := range map[string]bool{
		"payments": true, "sre-oncall": true, "team_2": true, "0ps": true, strings.Repeat("a", 100): true,
		"": false, "Payments": false, "-sre": false, "_sre": false, "pay ments": false, "acme/payments": false, strings.Repeat("a", 101): false,
	} {
		assert.Equal(t, want, IsTeamSlug(s), "IsTeamSlug(%q)", s)
	}
}

func TestGoInitialisms(t *testing.T) {
	for in, want := range map[string]string{
		"billing-api": "BillingAPI", "user_id": "UserID", "http-server": "HTTPServer", "payments": "Payments",
		"json api v2": "JSONAPIV2", "Billing-Api": "BillingAPI", "": "", "a": "A", "utf8-reader": "UTF8Reader",
	} {
		assert.Equal(t, want, GoInitialisms(in), "GoInitialisms(%q)", in)
	}
}

// Funcs is what every template may call: Sprig's hermetic set plus
// goinitialisms, and never anything that reads the clock, randomness or
// the environment.
func TestFuncs(t *testing.T) {
	fm := Funcs()
	for _, name := range []string{"snakecase", "camelcase", "goinitialisms"} {
		assert.NotNil(t, fm[name], "%s missing", name)
	}
	for _, name := range []string{"now", "date", "randAlpha", "env", "expandenv", "uuidv4"} {
		assert.Nil(t, fm[name], "%s is not hermetic", name)
	}
	fm["goinitialisms"] = nil
	assert.NotNil(t, Funcs()["goinitialisms"], "Funcs shares its map between calls")
}

// go-service writes module_prefix into CODEOWNERS, so its pattern keeps out
// what would add an owner there.
func TestGoServiceModulePrefix(t *testing.T) {
	tpl, err := LoadDir(filepath.Join("..", "..", "templates", "go-service"))
	require.NoError(t, err)
	in := func(prefix string) map[string]any {
		return map[string]any{"name": "billing-api", "owner": "payments", "module_prefix": prefix}
	}
	for _, ok := range []string{"github.com/acme", "github.com/acme/", "gitlab.example.com/group/sub", "example.com"} {
		_, err := tpl.Manifest.ResolveInputs(in(ok))
		require.NoError(t, err, "%q", ok)
	}
	for _, bad := range []string{"mallory @acme", "github.com/acme @mallory", "@acme", "github.com/../x y", "github.com/acme\n* @evil", "github.com/acme/..", "github.com/./x"} {
		_, err := tpl.Manifest.ResolveInputs(in(bad))
		assert.Error(t, err, "%q accepted", bad)
	}
}

// Warnings names each unpatterned string input used in a path once, at its
// first path, however it's read there; patterned, enum, int and bool inputs,
// inputs used only in contents, and paths that don't parse give none.
func TestWarnings(t *testing.T) {
	assert.Empty(t, Warnings(mustLoad(t, testFS()), Funcs()), "without unpatterned path inputs")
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
		if c.want == "" {
			assert.Empty(t, got, "%q: want no warnings", c.paths)
		} else if assert.Len(t, got, 1, "%q: want one warning", c.paths) {
			assert.Contains(t, got[0], `input "owner" is used in the path `+c.want+" but", "%q", c.paths)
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
		assert.Equal(t, tt.want, CanonicalVersion(tt.in), "CanonicalVersion(%q)", tt.in)
	}
}
