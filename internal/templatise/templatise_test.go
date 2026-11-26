package templatise

import (
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/blakepettersson/feanor/internal/templates"
)

func write(t *testing.T, dir, p, content string, mode os.FileMode) {
	t.Helper()
	full := filepath.Join(dir, p)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
	// Run from a git hook, the inherited GIT_DIR or GIT_INDEX_FILE would make
	// these commands init or stage into the hook's repository, not dir.
	cmd.Env = append(withoutRepoEnv(os.Environ()), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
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
	if err := os.Symlink("main.go", filepath.Join(dir, "link.go")); err != nil {
		t.Fatal(err)
	}
	gitIn(t, dir, "init", "-q")
	gitIn(t, dir, "add", "main.go", "run.sh", "gone.txt", ".gitignore", "link.go", ".feanor/answers.json", "moved/x.txt")
	if err := os.Remove(filepath.Join(dir, "gone.txt")); err != nil {
		t.Fatal(err)
	}
	// A tracked file whose directory is now a file can't be stat'ed: it is
	// skipped with the error, not a reason to give up on the whole source.
	if err := os.RemoveAll(filepath.Join(dir, "moved")); err != nil {
		t.Fatal(err)
	}
	write(t, dir, "moved", "now a file", 0o644)

	src, err := Select(t.Context(), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !src.Git {
		t.Error("Git = false in a repository")
	}
	// Ignored and untracked files stay out; tracked ones are read.
	if got, want := paths(src), []string{".gitignore", "main.go", "run.sh"}; !slices.Equal(got, want) {
		t.Errorf("files = %v, want %v", got, want)
	}
	if !src.Files["run.sh"].Executable || src.Files["main.go"].Executable {
		t.Errorf("executable bits: run.sh %v, main.go %v", src.Files["run.sh"].Executable, src.Files["main.go"].Executable)
	}
	sk := skipped(src)
	for p, want := range map[string]string{"gone.txt": "missing", "link.go": "symlink", ".feanor/answers.json": "metadata", "moved/x.txt": "not a directory"} {
		if !strings.Contains(sk[p], want) {
			t.Errorf("skip %s = %q, want it to mention %q", p, sk[p], want)
		}
	}

	// A subdirectory of a repository is its own source.
	write(t, dir, "svc/a.txt", "a", 0o644)
	gitIn(t, dir, "add", "svc/a.txt")
	sub, err := Select(t.Context(), filepath.Join(dir, "svc"), nil)
	if err != nil || !slices.Equal(paths(sub), []string{"a.txt"}) {
		t.Errorf("subdirectory: %v, %v", paths(sub), err)
	}

	// A project inside a repository that tracks none of it is walked.
	write(t, dir, "new/b.txt", "b", 0o644)
	fresh, err := Select(t.Context(), filepath.Join(dir, "new"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.Git || !slices.Equal(paths(fresh), []string{"b.txt"}) {
		t.Errorf("untracked subdirectory: git %v, %v", fresh.Git, paths(fresh))
	}

	// The index's mode, not the disk's, says whether a file is executable.
	for p, mode := range map[string]os.FileMode{"run.sh": 0o644, "main.go": 0o755} {
		if err := os.Remove(filepath.Join(dir, p)); err != nil {
			t.Fatal(err)
		}
		write(t, dir, p, string(src.Files[p].Content), mode)
	}
	again, err := Select(t.Context(), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !again.Files["run.sh"].Executable || again.Files["main.go"].Executable {
		t.Errorf("index modes: run.sh %v, main.go %v", again.Files["run.sh"].Executable, again.Files["main.go"].Executable)
	}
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
	if err != nil {
		t.Fatal(err)
	}
	if !src.Git || !slices.Equal(paths(src), []string{"main.go"}) {
		t.Errorf("git %v, files %v; want dir's own main.go", src.Git, paths(src))
	}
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
	if err != nil {
		t.Fatal(err)
	}
	if src.Git {
		t.Error("Git = true outside a repository")
	}
	if got, want := paths(src), []string{"main.go", "web/src/app.ts"}; !slices.Equal(got, want) {
		t.Errorf("files = %v, want %v", got, want)
	}
	if _, ok := skipped(src)[".feanor/answers.json"]; !ok {
		t.Errorf("skipped = %v, want the answers file", src.Skipped)
	}
	// Skipped from the files, but read for init's suggestions.
	if string(src.Answers) != "{}" {
		t.Errorf("answers = %q", src.Answers)
	}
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
	if !slices.Equal(rt.Lost, []string{"lost.txt"}) || !slices.Equal(rt.Extra, []string{"extra.txt"}) {
		t.Errorf("lost %v, extra %v", rt.Lost, rt.Extra)
	}
	want := []Change{
		{Path: "edited.txt", Line: 2, Source: "source line\n", Render: "rendered line\n"},
		{Path: "mode.sh", Executable: true},
	}
	if !slices.Equal(rt.Changed, want) {
		t.Errorf("changed = %+v, want %+v", rt.Changed, want)
	}
	if rt.OK() {
		t.Error("OK with differences")
	}
	if !(Compare(&Source{Files: map[string]File{"a": {Content: []byte("x")}}}, []templates.File{{Path: "a", Content: []byte("x")}})).OK() {
		t.Error("identical files not OK")
	}

	long := strings.Repeat("é", maxLine) // two bytes each: the cut lands mid-rune
	ch := Compare(&Source{Files: map[string]File{"a": {Content: []byte(long)}}}, []templates.File{{Path: "a", Content: []byte("x")}}).Changed[0]
	if !strings.HasSuffix(ch.Source, "…") || len(ch.Source) > maxLine+len("…") || !strings.ContainsRune(ch.Source, 'é') || strings.ContainsRune(ch.Source, '�') {
		t.Errorf("cut line = %q", ch.Source)
	}
}

func TestVariants(t *testing.T) {
	for v, want := range map[string][]string{
		"billing-api": {"billing-api", "billing_api", "BillingApi", "billingApi", "BILLING_API", "BillingAPI"},
		"payments":    {"payments", "Payments", "PAYMENTS"},
		"8081":        {"8081"},
	} {
		if got := Variants(v); !slices.Equal(got, want) {
			t.Errorf("Variants(%q) = %v, want %v", v, got, want)
		}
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
	if !slices.Equal(got.Leaks, want) || got.Kept != 0 {
		t.Errorf("leaks = %+v (kept %d), want %+v", got.Leaks, got.Kept, want)
	}

	keeps := []Keep{{Value: "BillingApi", Path: "billing-api/*.go"}, {Value: "8081", Path: "*.md"}}
	got = Leaks(rendered, values, keeps, nil)
	if len(got.Leaks) != 2 || got.Kept != 1 {
		t.Errorf("with keeps: %+v, kept %d; want 2 leaks and 1 kept", got.Leaks, got.Kept)
	}
}

func TestParseKeep(t *testing.T) {
	for in, want := range map[string]Keep{
		"payments:README.md":                 {Value: "payments", Path: "README.md"},
		"https://pay.example:8443:docs/*.md": {Value: "https://pay.example:8443", Path: "docs/*.md"},
	} {
		if got, err := ParseKeep(in); err != nil || got != want {
			t.Errorf("ParseKeep(%q) = %+v, %v; want %+v", in, got, err, want)
		}
	}
	for _, bad := range []string{"payments", ":README.md", "payments:", "payments:[x"} {
		if _, err := ParseKeep(bad); err == nil {
			t.Errorf("ParseKeep(%q) accepted", bad)
		}
	}
}

func TestLeaksHexRun(t *testing.T) {
	values := []Value{{Input: "owner", Original: "feed", Sample: "zq-owner"}, {Input: "port", Original: "8081", Sample: "8082"}}
	rendered := []templates.File{{Path: "a.txt", Content: []byte("feedback\nsha256:a8081f\n")}}
	want := []Leak{{Path: "a.txt", Input: "owner", Value: "feed", Form: FormPlain, Line: 1}}
	if got := Leaks(rendered, values, nil, nil); !slices.Equal(got.Leaks, want) {
		t.Errorf("leaks = %+v, want %+v", got.Leaks, want)
	}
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
	if got := Leaks(rendered, values, nil, lits); !slices.Equal(got.Leaks, want) {
		t.Errorf("leaks = %+v, want %+v", got.Leaks, want)
	}
	// Without the literals, each "akuity" in them is a leak too.
	if got := Leaks(rendered, values, nil, nil); len(got.Leaks) != 3 {
		t.Errorf("without literals: %+v, want 3 leaks", got.Leaks)
	}
}

func TestParseLsFiles(t *testing.T) {
	out := "100644 aaa 0\tmain.go\x00100755 bbb 0\trun.sh\x00100644 ccc 1\tconflict.txt\x00100644 ddd 2\tconflict.txt\x00120000 eee 0\tlink\x00"
	got, err := parseLsFiles([]byte(out))
	want := []entry{{path: "main.go", mode: "100644"}, {path: "run.sh", mode: "100755"}, {path: "conflict.txt", mode: "100644"}, {path: "link", mode: modeSymlink}}
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("parseLsFiles = %+v, %v; want %+v", got, err, want)
	}
	if _, err := parseLsFiles([]byte("garbage\x00")); err == nil {
		t.Error("a record without a tab was accepted")
	}
	if got, err := parseLsFiles(nil); err != nil || len(got) != 0 {
		t.Errorf("empty output = %v, %v", got, err)
	}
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
	if err != nil {
		t.Fatal(err)
	}
	var read []string
	for _, e := range p.read {
		read = append(read, e.path+":"+strconv.FormatBool(e.stat.executable))
	}
	if want := []string{"main.go:false", "run.sh:true", "build.sh:false", "walked.sh:true"}; !slices.Equal(read, want) {
		t.Errorf("read = %v, want %v", read, want)
	}
	reasons := map[string]string{}
	for _, s := range p.skipped {
		reasons[s.Path] = s.Reason
	}
	for path, want := range map[string]string{".feanor/answers.json": "metadata", "link": "symlink", "walked-link": "symlink", "vendor/lib": "submodule", "gone.txt": "missing", "fifo": "not a regular file", "under-a-file/x": "not a directory"} {
		if !strings.Contains(reasons[path], want) {
			t.Errorf("skip %s = %q, want it to mention %q", path, reasons[path], want)
		}
	}

	// The package limits, without making 10,000 files.
	many := make([]entry, maxFiles+1)
	for i := range many {
		many[i] = entry{path: strconv.Itoa(i), stat: stat{regular: true}}
	}
	if _, err := plan(many, nil); err == nil || !strings.Contains(err.Error(), "files") {
		t.Errorf("too many files: %v", err)
	}
	if _, err := plan(many[:maxFiles], nil); err != nil {
		t.Errorf("exactly the limit: %v", err)
	}
	big := []entry{{path: "a", stat: stat{regular: true, size: maxTotalBytes}}, {path: "b", stat: stat{regular: true, size: 1}}}
	if _, err := plan(big, nil); err == nil || !strings.Contains(err.Error(), "MiB") {
		t.Errorf("too many bytes: %v", err)
	}
	// Skipped files don't count towards either.
	if _, err := plan(append(many[:maxFiles:maxFiles], entry{path: "link", mode: modeSymlink}), nil); err != nil {
		t.Errorf("a skipped file over the limit: %v", err)
	}
}

func TestInsideWorkTree(t *testing.T) {
	if !insideWorkTree([]byte("true\n"), nil) {
		t.Error("true was not a work tree")
	}
	if insideWorkTree([]byte("false\n"), nil) || insideWorkTree([]byte("true\n"), errors.New("exit status 128")) {
		t.Error("false, or an error, was a work tree")
	}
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
	if err != nil {
		t.Fatal(err)
	}
	var read []string
	for _, e := range p.read {
		read = append(read, e.path)
	}
	// A pattern matches a path or a directory above it, never a prefix of
	// a name; docs/*.png matches only directly under docs/.
	if want := []string{"main.go", "docs/guide.md", "logo.png", "scriptsfoo/keep.sh"}; !slices.Equal(read, want) {
		t.Errorf("read %v, want %v", read, want)
	}
	reasons := map[string]string{}
	for _, s := range p.skipped {
		reasons[s.Path] = s.Reason
	}
	for p, pat := range map[string]string{"personalize.sh": "personalize.sh", "docs/img/shot.png": "docs/img", "scripts/download-cli.sh": "scripts"} {
		if want := "excluded (--exclude " + pat + ")"; reasons[p] != want {
			t.Errorf("%s: reason %q, want %q", p, reasons[p], want)
		}
	}
	// Excluded files count towards no limit.
	many := make([]entry, maxFiles+1)
	for i := range many {
		many[i] = entry{path: "gen/" + strconv.Itoa(i), stat: file}
	}
	if _, err := plan(many, []string{"gen"}); err != nil {
		t.Errorf("excluded files over the limit: %v", err)
	}
	for _, bad := range []string{"[", "", "scripts/", "./scripts", "/scripts", "docs//x", "**/*.png", ".", "..", "../scripts"} {
		if err := CheckExcludes([]string{bad}); err == nil {
			t.Errorf("CheckExcludes(%q) accepted", bad)
		}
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
	if err != nil {
		t.Fatal(err)
	}
	if got, want := paths(src), []string{"general.txt", "main.go"}; !slices.Equal(got, want) {
		t.Errorf("files = %v, want %v", got, want)
	}
	if want := []Skip{{Path: "gen", Reason: "excluded (--exclude gen)"}}; !slices.Equal(src.Skipped, want) {
		t.Errorf("skipped = %v, want %v", src.Skipped, want)
	}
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
		src, err := Select(t.Context(), dir, tc.exclude)
		if err != nil {
			t.Fatal(err)
		}
		if got := len(src.Answers) > 0; got != tc.want {
			t.Errorf("exclude %v: answers read = %v, want %v", tc.exclude, got, tc.want)
		}
	}
}
