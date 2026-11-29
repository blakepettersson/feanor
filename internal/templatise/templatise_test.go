package templatise

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blakepettersson/feanor/internal/templates"
)

func write(t *testing.T, dir, p, content string, mode os.FileMode) {
	t.Helper()
	full := filepath.Join(dir, p)
	require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
	require.NoError(t, os.WriteFile(full, []byte(content), mode))
}

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
	// Run from a git hook, the inherited GIT_DIR or GIT_INDEX_FILE would make
	// these commands init or stage into the hook's repository, not dir.
	cmd.Env = append(withoutRepoEnv(os.Environ()), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
}

func paths(src *Source) []string { return slices.Sorted(maps.Keys(src.Files)) }

func skipped(src *Source) map[string]string {
	m := map[string]string{}
	for _, s := range src.Skipped {
		m[s.Path] = s.Reason
	}
	return m
}

func TestSelectGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	write(t, dir, "main.go", "package main\n", 0o644)
	write(t, dir, "run.sh", "#!/bin/sh\n", 0o755)
	write(t, dir, "gone.txt", "x", 0o644)
	write(t, dir, ".gitignore", "bin/\n", 0o644)
	write(t, dir, "bin/app", "binary", 0o755)
	write(t, dir, "untracked.txt", "x", 0o644)
	write(t, dir, ".feanor/answers.json", "{}", 0o644)
	write(t, dir, "moved/x.txt", "x", 0o644)
	require.NoError(t, os.Symlink("main.go", filepath.Join(dir, "link.go")))
	gitIn(t, dir, "init", "-q")
	gitIn(t, dir, "add", "main.go", "run.sh", "gone.txt", ".gitignore", "link.go", ".feanor/answers.json", "moved/x.txt")
	require.NoError(t, os.Remove(filepath.Join(dir, "gone.txt")))
	// A tracked file whose directory is now a file can't be stat'ed: it is
	// skipped with the error, not a reason to give up on the whole source.
	require.NoError(t, os.RemoveAll(filepath.Join(dir, "moved")))
	write(t, dir, "moved", "now a file", 0o644)

	src, err := Select(t.Context(), dir, nil)
	require.NoError(t, err)
	assert.True(t, src.Git, "Git = false in a repository")
	// Ignored and untracked files stay out; tracked ones are read.
	assert.Equal(t, []string{".gitignore", "main.go", "run.sh"}, paths(src))
	assert.True(t, src.Files["run.sh"].Executable, "run.sh executable")
	assert.False(t, src.Files["main.go"].Executable, "main.go executable")
	sk := skipped(src)
	for p, want := range map[string]string{"gone.txt": "missing", "link.go": "symlink", ".feanor/answers.json": "metadata", "moved/x.txt": "not a directory"} {
		assert.Contains(t, sk[p], want, "skip %s", p)
	}

	// A subdirectory of a repository is its own source.
	write(t, dir, "svc/a.txt", "a", 0o644)
	gitIn(t, dir, "add", "svc/a.txt")
	sub, err := Select(t.Context(), filepath.Join(dir, "svc"), nil)
	require.NoError(t, err, "subdirectory")
	assert.Equal(t, []string{"a.txt"}, paths(sub), "subdirectory")

	// A project inside a repository that tracks none of it is walked.
	write(t, dir, "new/b.txt", "b", 0o644)
	fresh, err := Select(t.Context(), filepath.Join(dir, "new"), nil)
	require.NoError(t, err)
	assert.False(t, fresh.Git, "untracked subdirectory")
	assert.Equal(t, []string{"b.txt"}, paths(fresh), "untracked subdirectory")

	// The index's mode, not the disk's, says whether a file is executable.
	for p, mode := range map[string]os.FileMode{"run.sh": 0o644, "main.go": 0o755} {
		require.NoError(t, os.Remove(filepath.Join(dir, p)))
		write(t, dir, p, string(src.Files[p].Content), mode)
	}
	again, err := Select(t.Context(), dir, nil)
	require.NoError(t, err)
	assert.True(t, again.Files["run.sh"].Executable, "index modes: run.sh")
	assert.False(t, again.Files["main.go"].Executable, "index modes: main.go")
}

// GIT_DIR and friends, set when this runs from a git hook, must not point
// git at another repository than the source's.
func TestSelectIgnoresRepoEnv(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir, other := t.TempDir(), t.TempDir()
	write(t, dir, "main.go", "package main\n", 0o644)
	write(t, other, "elsewhere.txt", "x", 0o644)
	gitIn(t, dir, "init", "-q")
	gitIn(t, dir, "add", "main.go")
	gitIn(t, other, "init", "-q")
	gitIn(t, other, "add", "elsewhere.txt")
	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
	t.Setenv("GIT_WORK_TREE", other)
	t.Setenv("GIT_INDEX_FILE", filepath.Join(other, ".git", "index"))

	src, err := Select(t.Context(), dir, nil)
	require.NoError(t, err)
	assert.True(t, src.Git)
	assert.Equal(t, []string{"main.go"}, paths(src), "want dir's own main.go")
}

func TestSelectWalk(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "main.go", "package main\n", 0o644)
	write(t, dir, "node_modules/x/index.js", "x", 0o644)
	write(t, dir, "web/dist/app.js", "x", 0o644)
	write(t, dir, "web/src/app.ts", "x", 0o644)
	write(t, dir, ".DS_Store", "x", 0o644)
	write(t, dir, ".feanor/answers.json", "{}", 0o644)
	src, err := Select(t.Context(), dir, nil)
	require.NoError(t, err)
	assert.False(t, src.Git, "Git = true outside a repository")
	assert.Equal(t, []string{"main.go", "web/src/app.ts"}, paths(src))
	assert.Contains(t, skipped(src), ".feanor/answers.json", "want the answers file skipped")
	// Skipped from the files, but read for init's suggestions.
	assert.Equal(t, "{}", string(src.Answers))
}

func TestCompare(t *testing.T) {
	src := &Source{
		Files: map[string]File{
			"same.txt":   {Content: []byte("a\nb\n")},
			"edited.txt": {Content: []byte("a\nsource line\nc\n")},
			"mode.sh":    {Content: []byte("x"), Executable: true},
			"lost.txt":   {Content: []byte("x")},
		},
		Skipped: []Skip{{Path: "deleted.txt", Reason: "missing"}},
	}
	rt := Compare(src, []templates.File{
		{Path: "same.txt", Content: []byte("a\nb\n")},
		{Path: "edited.txt", Content: []byte("a\nrendered line\nc\n")},
		{Path: "mode.sh", Content: []byte("x")},
		{Path: "extra.txt", Content: []byte("x")},
		{Path: "deleted.txt", Content: []byte("x")},
		{Path: templates.AnswersPath, Content: []byte("{}")},
	})
	assert.Equal(t, []string{"lost.txt"}, rt.Lost)
	assert.Equal(t, []string{"extra.txt"}, rt.Extra)
	want := []Change{
		{Path: "edited.txt", Line: 2, Source: "source line\n", Render: "rendered line\n"},
		{Path: "mode.sh", Executable: true},
	}
	assert.Equal(t, want, rt.Changed)
	assert.False(t, rt.OK(), "OK with differences")
	assert.True(t, Compare(&Source{Files: map[string]File{"a": {Content: []byte("x")}}}, []templates.File{{Path: "a", Content: []byte("x")}}).OK(), "identical files not OK")

	long := strings.Repeat("é", maxLine) // two bytes each: the cut lands mid-rune
	ch := Compare(&Source{Files: map[string]File{"a": {Content: []byte(long)}}}, []templates.File{{Path: "a", Content: []byte("x")}}).Changed[0]
	assert.True(t, strings.HasSuffix(ch.Source, "…"), "cut line = %q", ch.Source)
	assert.LessOrEqual(t, len(ch.Source), maxLine+len("…"), "cut line length")
	assert.Contains(t, ch.Source, "é")
	assert.NotContains(t, ch.Source, "�", "a rune cut in half")
}

func TestVariants(t *testing.T) {
	for v, want := range map[string][]string{
		"billing-api": {"billing-api", "billing_api", "BillingApi", "billingApi", "BILLING_API", "BillingAPI"},
		"payments":    {"payments", "Payments", "PAYMENTS"},
		"8081":        {"8081"},
	} {
		assert.Equal(t, want, Variants(v), "Variants(%q)", v)
	}
}

func TestLeaks(t *testing.T) {
	values := []Value{
		{Input: "name", Original: "billing-api", Sample: "zq-name-1"},
		{Input: "port", Original: "8081", Sample: "8082"},
	}
	rendered := []templates.File{
		{Path: "zq-name-1/main.go", Content: []byte("package main\n// BillingApi client\nconst port = 8082\n")},
		{Path: "billing_api/x.go", Content: []byte("x")},
		{Path: ".github/workflows/ci.yml", Content: []byte("uses: actions/checkout@a8081f\nimage: x@sha256:98081\nport: 8081\n")},
		{Path: "README.md", Content: []byte("no leaks\n")},
		{Path: templates.AnswersPath, Content: []byte(`{"name":"billing-api"}`)},
	}
	got := Leaks(rendered, values, nil, nil)
	want := []Leak{
		// Reported at the source path, sample values mapped back.
		{Path: "billing-api/main.go", Input: "name", Value: "BillingApi", Form: FormCamel, Line: 2},
		{Path: "billing_api/x.go", Input: "name", Value: "billing_api", Form: FormSnake, Line: 0},
		// Inside a SHA or digest it doesn't count; on its own it does.
		{Path: ".github/workflows/ci.yml", Input: "port", Value: "8081", Form: FormPlain, Line: 3},
	}
	assert.Equal(t, want, got.Leaks)
	assert.Zero(t, got.Kept)

	keeps := []Keep{{Value: "BillingApi", Path: "billing-api/*.go"}, {Value: "8081", Path: "*.md"}}
	got = Leaks(rendered, values, keeps, nil)
	assert.Len(t, got.Leaks, 2, "with keeps")
	assert.Equal(t, 1, got.Kept, "with keeps")
}

func TestParseKeep(t *testing.T) {
	for in, want := range map[string]Keep{
		"payments:README.md":                 {Value: "payments", Path: "README.md"},
		"https://pay.example:8443:docs/*.md": {Value: "https://pay.example:8443", Path: "docs/*.md"},
	} {
		got, err := ParseKeep(in)
		require.NoError(t, err, "ParseKeep(%q)", in)
		assert.Equal(t, want, got, "ParseKeep(%q)", in)
	}
	for _, bad := range []string{"payments", ":README.md", "payments:", "payments:[x"} {
		_, err := ParseKeep(bad)
		assert.Error(t, err, "ParseKeep(%q) accepted", bad)
	}
}

func TestLeaksHexRun(t *testing.T) {
	values := []Value{{Input: "owner", Original: "feed", Sample: "zq-owner"}, {Input: "port", Original: "8081", Sample: "8082"}}
	rendered := []templates.File{{Path: "a.txt", Content: []byte("feedback\nsha256:a8081f\n")}}
	want := []Leak{{Path: "a.txt", Input: "owner", Value: "feed", Form: FormPlain, Line: 1}}
	assert.Equal(t, want, Leaks(rendered, values, nil, nil).Leaks)
}

// A value inside a literal is no leak, a value beside it on the same line
// still is, at its line and source path, and a literal next to a digest
// doesn't end the hex run that kept the digest's digits from counting.
func TestLeaksLiterals(t *testing.T) {
	values := []Value{{Input: "org", Original: "akuity", Sample: "zq-org"}, {Input: "port", Original: "8081", Sample: "8082"}}
	rendered := []templates.File{
		{Path: "kargo.akuity.io/zq-org.md", Content: []byte("x\napiVersion: kargo.akuity.io/v1 # akuity\nkargo.akuity.io\n")},
		{Path: "pin.txt", Content: []byte("sha:8081def\n")},
	}
	lits := sortLiterals([]string{"kargo.akuity.io", "def"})
	want := []Leak{{Path: "kargo.akuity.io/akuity.md", Input: "org", Value: "akuity", Form: FormPlain, Line: 2}}
	assert.Equal(t, want, Leaks(rendered, values, nil, lits).Leaks)
	// Without the literals, each "akuity" in them is a leak too.
	assert.Len(t, Leaks(rendered, values, nil, nil).Leaks, 3, "without literals")
}

func TestParseLsFiles(t *testing.T) {
	out := "100644 aaa 0\tmain.go\x00100755 bbb 0\trun.sh\x00100644 ccc 1\tconflict.txt\x00100644 ddd 2\tconflict.txt\x00120000 eee 0\tlink\x00"
	got, err := parseLsFiles([]byte(out))
	want := []entry{{path: "main.go", mode: "100644"}, {path: "run.sh", mode: "100755"}, {path: "conflict.txt", mode: "100644"}, {path: "link", mode: modeSymlink}}
	require.NoError(t, err)
	assert.Equal(t, want, got)
	_, err = parseLsFiles([]byte("garbage\x00"))
	require.Error(t, err, "a record without a tab was accepted")
	got, err = parseLsFiles(nil)
	require.NoError(t, err, "empty output")
	assert.Empty(t, got, "empty output")
}

// plan decides from facts alone; no file system is involved.
func TestPlan(t *testing.T) {
	file := stat{regular: true, size: 10}
	exe := stat{regular: true, executable: true, size: 10}
	p, err := plan([]entry{
		{path: "main.go", stat: file},
		{path: "run.sh", mode: modeExecutable, stat: file}, // the index says executable, the disk doesn't
		{path: "build.sh", mode: "100644", stat: exe},      // and the other way round
		{path: "walked.sh", stat: exe},                     // no index: the disk decides
		{path: ".feanor/answers.json", stat: file},
		{path: "link", mode: modeSymlink},
		{path: "walked-link", stat: stat{symlink: true}},
		{path: "vendor/lib", mode: modeSubmodule},
		{path: "gone.txt", mode: "100644", stat: stat{missing: true}},
		{path: "fifo", stat: stat{}},
		{path: "under-a-file/x", mode: "100644", stat: stat{err: "lstat under-a-file/x: not a directory"}},
	}, nil)
	require.NoError(t, err)
	var read []string
	for _, e := range p.read {
		read = append(read, e.path+":"+strconv.FormatBool(e.stat.executable))
	}
	assert.Equal(t, []string{"main.go:false", "run.sh:true", "build.sh:false", "walked.sh:true"}, read)
	reasons := map[string]string{}
	for _, s := range p.skipped {
		reasons[s.Path] = s.Reason
	}
	for path, want := range map[string]string{".feanor/answers.json": "metadata", "link": "symlink", "walked-link": "symlink", "vendor/lib": "submodule", "gone.txt": "missing", "fifo": "not a regular file", "under-a-file/x": "not a directory"} {
		assert.Contains(t, reasons[path], want, "skip %s", path)
	}

	// The package limits, without making 10,000 files.
	many := make([]entry, maxFiles+1)
	for i := range many {
		many[i] = entry{path: strconv.Itoa(i), stat: stat{regular: true}}
	}
	_, err = plan(many, nil)
	require.ErrorContains(t, err, "files", "too many files")
	_, err = plan(many[:maxFiles], nil)
	require.NoError(t, err, "exactly the limit")
	big := []entry{{path: "a", stat: stat{regular: true, size: maxTotalBytes}}, {path: "b", stat: stat{regular: true, size: 1}}}
	_, err = plan(big, nil)
	require.ErrorContains(t, err, "MiB", "too many bytes")
	// Skipped files don't count towards either.
	_, err = plan(append(many[:maxFiles:maxFiles], entry{path: "link", mode: modeSymlink}), nil)
	assert.NoError(t, err, "a skipped file over the limit")
}

func TestInsideWorkTree(t *testing.T) {
	assert.True(t, insideWorkTree([]byte("true\n"), nil), "true was not a work tree")
	assert.False(t, insideWorkTree([]byte("false\n"), nil), "false was a work tree")
	assert.False(t, insideWorkTree([]byte("true\n"), errors.New("exit status 128")), "an error was a work tree")
}

func TestPlanExclude(t *testing.T) {
	file := stat{regular: true, size: 10}
	p, err := plan([]entry{
		{path: "main.go", stat: file},
		{path: "personalize.sh", stat: file},
		{path: "docs/guide.md", stat: file},
		{path: "docs/img/shot.png", stat: file},
		{path: "logo.png", stat: file},
		{path: "scripts/download-cli.sh", stat: file},
		{path: "scriptsfoo/keep.sh", stat: file},
	}, []string{"personalize.sh", "docs/*.png", "docs/img", "scripts"})
	require.NoError(t, err)
	var read []string
	for _, e := range p.read {
		read = append(read, e.path)
	}
	// A pattern matches a path or a directory above it, never a prefix of
	// a name; docs/*.png matches only directly under docs/.
	assert.Equal(t, []string{"main.go", "docs/guide.md", "logo.png", "scriptsfoo/keep.sh"}, read)
	reasons := map[string]string{}
	for _, s := range p.skipped {
		reasons[s.Path] = s.Reason
	}
	for p, pat := range map[string]string{"personalize.sh": "personalize.sh", "docs/img/shot.png": "docs/img", "scripts/download-cli.sh": "scripts"} {
		assert.Equal(t, "excluded (--exclude "+pat+")", reasons[p], "%s: reason", p)
	}
	// Excluded files count towards no limit.
	many := make([]entry, maxFiles+1)
	for i := range many {
		many[i] = entry{path: "gen/" + strconv.Itoa(i), stat: file}
	}
	_, err = plan(many, []string{"gen"})
	require.NoError(t, err, "excluded files over the limit")
	for _, bad := range []string{"[", "", "scripts/", "./scripts", "/scripts", "docs//x", "**/*.png", ".", "..", "../scripts"} {
		assert.Error(t, CheckExcludes([]string{bad}), "CheckExcludes(%q) accepted", bad)
	}
}

// A walk lists an excluded directory once, unentered, and the files beside
// it as usual.
func TestSelectWalkExcludedDir(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "main.go", "package main\n", 0o644)
	write(t, dir, "gen/a.txt", "a", 0o644)
	write(t, dir, "gen/deep/b.txt", "b", 0o644)
	write(t, dir, "general.txt", "g", 0o644)
	src, err := Select(t.Context(), dir, []string{"gen"})
	require.NoError(t, err)
	assert.Equal(t, []string{"general.txt", "main.go"}, paths(src))
	assert.Equal(t, []Skip{{Path: "gen", Reason: "excluded (--exclude gen)"}}, src.Skipped)
}

// An excluded .feanor/answers.json is not read for suggestions.
func TestSelectExcludedAnswers(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "a.txt", "a", 0o644)
	write(t, dir, ".feanor/answers.json", `{"template":"go-service"}`, 0o644)
	for _, tc := range []struct {
		exclude []string
		want    bool
	}{{nil, true}, {[]string{".feanor"}, false}} {
		t.Run(fmt.Sprint(tc.exclude), func(t *testing.T) {
			src, err := Select(t.Context(), dir, tc.exclude)
			require.NoError(t, err)
			got := len(src.Answers) > 0
			assert.Equal(t, tc.want, got, "exclude %v: answers read", tc.exclude)
		})
	}
}
