package bundle

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Masterminds/sprig/v3"

	"github.com/blakepettersson/feanor/internal/templates"
)

func sample() []templates.File {
	return []templates.File{
		{Path: "README.md", Content: []byte("# demo\n")},
		{Path: "cmd/demo/main.go", Content: []byte("package main\n")},
		{Path: "scripts/run.sh", Content: []byte("#!/bin/sh\necho hi\n"), Executable: true},
		{Path: ".feanor/answers.json", Content: []byte("{}\n")},
	}
}

func TestReproducible(t *testing.T) {
	a, err := Build(sample())
	if err != nil {
		t.Fatal(err)
	}
	reversed := sample()
	slices.Reverse(reversed)
	b, err := Build(reversed)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a.Bytes, b.Bytes) || a.Digest != b.Digest {
		t.Errorf("input order changed the archive: %s vs %s", a.Digest, b.Digest)
	}
	changed := sample()
	changed[0].Content = []byte("# demo!\n")
	c, err := Build(changed)
	if err != nil {
		t.Fatal(err)
	}
	if c.Digest == a.Digest {
		t.Error("different content gave the same digest")
	}
	flipped := sample()
	flipped[0].Executable = true
	d, err := Build(flipped)
	if err != nil {
		t.Fatal(err)
	}
	if d.Digest == a.Digest {
		t.Error("an executable bit didn't change the digest")
	}
}

// TestDigestIsStable pins the bytes. If it fails after a Go upgrade, Go's
// tar or gzip output changed: digests then differ between old and new
// replicas during a rolling deploy, and a link made on one can fail its
// digest check when streamed by the other until every replica is upgraded.
// Update the constant once that is understood.
func TestDigestIsStable(t *testing.T) {
	const want = "sha256:859e9ab2146514f309de82d17be55f1ba019d34e6df6d4eef49d1aa0d87f1357"
	a, err := Build(sample())
	if err != nil {
		t.Fatal(err)
	}
	if a.Digest != want {
		t.Errorf("digest = %s, want %s", a.Digest, want)
	}
}

func TestEntries(t *testing.T) {
	a, err := Build(sample())
	if err != nil {
		t.Fatal(err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(a.Bytes))
	if err != nil {
		t.Fatal(err)
	}
	if zr.Name != "" || !zr.ModTime.IsZero() {
		t.Errorf("gzip header carries name %q, time %v", zr.Name, zr.ModTime)
	}
	tr := tar.NewReader(zr)
	type got struct {
		name    string
		mode    int64
		content string
	}
	var entries []got
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.ModTime.Unix() != 0 || h.Uid != 0 || h.Gid != 0 || h.Uname != "" || h.Gname != "" || len(h.PAXRecords) != 0 {
			t.Errorf("%s: time %v, owner %d:%d %q:%q, pax %v", h.Name, h.ModTime, h.Uid, h.Gid, h.Uname, h.Gname, h.PAXRecords)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, got{h.Name, h.Mode, string(body)})
	}
	want := []got{
		{".feanor/", 0o755, ""},
		{".feanor/answers.json", 0o644, "{}\n"},
		{"README.md", 0o644, "# demo\n"},
		{"cmd/", 0o755, ""},
		{"cmd/demo/", 0o755, ""},
		{"cmd/demo/main.go", 0o644, "package main\n"},
		{"scripts/", 0o755, ""},
		{"scripts/run.sh", 0o755, "#!/bin/sh\necho hi\n"},
	}
	if !slices.Equal(entries, want) {
		t.Errorf("entries:\n got %v\nwant %v", entries, want)
	}
}

// TestUnpacksWithTar unpacks with the system tar, as the caller's one-liner
// will, and checks what lands on disk.
func TestUnpacksWithTar(t *testing.T) {
	tarBin, err := exec.LookPath("tar")
	if err != nil {
		t.Skip("no tar on this machine")
	}
	a, err := Build(sample())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	archive := filepath.Join(t.TempDir(), "p.tar.gz")
	if err := os.WriteFile(archive, a.Bytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(t.Context(), tarBin, "-xmzf", archive, "-C", dir).CombinedOutput(); err != nil {
		t.Fatalf("tar: %v: %s", err, out)
	}
	for _, f := range sample() {
		p := filepath.Join(dir, filepath.FromSlash(f.Path))
		body, err := os.ReadFile(p)
		if err != nil || !bytes.Equal(body, f.Content) {
			t.Errorf("%s: %q, %v", f.Path, body, err)
			continue
		}
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if isExec := fi.Mode()&0o100 != 0; isExec != f.Executable {
			t.Errorf("%s: executable %v, want %v", f.Path, isExec, f.Executable)
		}
		if fi.ModTime().Unix() == 0 {
			t.Errorf("%s: tar -m should leave the unpack time, got the epoch", f.Path)
		}
	}
}

// TestBundlesARealTemplate goes through the production path: a bundled
// template, rendered, then built twice.
func TestBundlesARealTemplate(t *testing.T) {
	tmpl, err := templates.LoadDir(filepath.Join("..", "..", "templates", "go-service"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := templates.Render(tmpl, map[string]any{"name": "billing-api", "owner": "payments"}, sprig.HermeticTxtFuncMap())
	if err != nil {
		t.Fatal(err)
	}
	a, err := Build(r.Files)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Build(r.Files)
	if err != nil {
		t.Fatal(err)
	}
	if a.Digest != b.Digest || !strings.HasPrefix(a.Digest, "sha256:") || len(a.Digest) != len("sha256:")+64 {
		t.Errorf("digests %s, %s", a.Digest, b.Digest)
	}
}

func TestRefuses(t *testing.T) {
	f := func(p string) templates.File { return templates.File{Path: p, Content: []byte("x")} }
	big := templates.File{Path: "big", Content: make([]byte, MaxBytes+1)}
	many := make([]templates.File, MaxFiles+1)
	for i := range many {
		many[i] = templates.File{Path: fmt.Sprintf("f%d", i)}
	}
	// Two directories per file, so few enough files imply too many directories.
	deep := make([]templates.File, MaxDirs/2+1)
	for i := range deep {
		deep[i] = templates.File{Path: fmt.Sprintf("d%d/e/x", i)}
	}
	long := templates.File{Path: strings.Repeat("a/", MaxPath/2) + "x"}
	for _, tc := range []struct {
		name  string
		files []templates.File
		want  string
	}{
		{"empty path", []templates.File{f("")}, "not a clean relative path"},
		{"absolute", []templates.File{f("/etc/passwd")}, "not a clean relative path"},
		{"climbing out", []templates.File{f("../x")}, "not a clean relative path"},
		{"climbing inside", []templates.File{f("a/../../x")}, "not a clean relative path"},
		{"double slash", []templates.File{f("a//b")}, "not a clean relative path"},
		{"trailing slash", []templates.File{f("a/")}, "not a clean relative path"},
		{"dot", []templates.File{f(".")}, "not a clean relative path"},
		{"backslash", []templates.File{f(`a\..\..\x`)}, "backslash"},
		{"control character", []templates.File{f("a\nb")}, "control character"},
		{"git", []templates.File{f("sub/.git/hooks/pre-commit")}, "inside .git"},
		{"git, by case", []templates.File{f("sub/.GIT/hooks/pre-commit")}, "inside .git"},
		{"git, trailing dot", []templates.File{f(".git./config")}, "inside .git"},
		{"git, trailing space", []templates.File{f(".git /config")}, "inside .git"},
		{"git, ignorable character", []templates.File{f(".g\u200cit/config")}, "inside .git"},
		{"git, short name", []templates.File{f("GIT~1/config")}, "inside .git"},
		{"git, NTFS stream", []templates.File{f(".git::$INDEX_ALLOCATION/config")}, "inside .git"},
		{"format character between letter and mark", []templates.File{f("caf\u00e9"), f("cafe\u200c\u0301")}, "the same file as \"caf\u00e9\""},
		{"name of only dots", []templates.File{f(".../x")}, "only of dots, spaces or invisible"},
		{"name of only a space", []templates.File{f("a/ ")}, "only of dots, spaces or invisible"},
		{"name of only a format character", []templates.File{f("\u200b/x")}, "only of dots, spaces or invisible"},
		{"normalization", []templates.File{f("caf\u00e9"), f("cafe\u0301")}, "the same file as \"caf\u00e9\""},
		{"case folding beyond lowercase", []templates.File{f("ma\u017f"), f("mas")}, "the same file as \"ma\u017f\""},
		{"trailing dot", []templates.File{f("notes"), f("notes.")}, `the same file as "notes"`},
		{"directory spelled two ways", []templates.File{f("Docs/a"), f("docs/b")}, `the same directory as "Docs"`},
		{"twice", []templates.File{f("a"), f("a")}, "appears twice"},
		{"case", []templates.File{f("README.md"), f("readme.md")}, `the same file as "README.md"`},
		{"file and directory", []templates.File{f("a"), f("a/b")}, `needs "a" to be a directory`},
		{"file and directory, by case", []templates.File{f("A"), f("a/b")}, `needs "A" to be a directory`},
		{"too big", []templates.File{big}, "bytes in all, more than"},
		{"too many", many, "files, more than"},
		{"too many directories", deep, fmt.Sprintf("more than %d directories", MaxDirs)},
		{"path too long", []templates.File{long}, "bytes long, more than"},
		{"name too long", []templates.File{f("docs/" + strings.Repeat("n", MaxName+1))}, "name longer than 255 bytes"},
		{"file and directory, deeper", []templates.File{f("a/b/c"), f("a/b")}, `needs "a/b" to be a directory`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Build(tc.files)
			if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want ErrInvalid with %q", err, tc.want)
			}
		})
	}
}

// Every file a clash affects is named, not only the first one found.
func TestNamesEveryClashingFile(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files []string
		want  []string
	}{
		{"directory spelled two ways, under a shared subdirectory", []string{"A/x", "a/b/y", "a/b/z", "a/b/c/w"}, []string{`"a/b/y"`, `"a/b/z"`, `"a/b/c/w"`}},
		{"file and directory, several files under it", []string{"a", "a/x", "a/y", "a/b/z"}, []string{`"a/x"`, `"a/y"`, `"a/b/z"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var files []templates.File
			for _, p := range tc.files {
				files = append(files, templates.File{Path: p})
			}
			_, err := Build(files)
			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("err = %v, want ErrInvalid", err)
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w+":") {
					t.Errorf("err = %v, want it to name %s", err, w)
				}
			}
		})
	}
}

func TestListsEveryProblem(t *testing.T) {
	_, err := Build([]templates.File{{Path: "/abs"}, {Path: "x/.git/config"}, {Path: "ok"}})
	if err == nil || !strings.Contains(err.Error(), "/abs") || !strings.Contains(err.Error(), ".git") {
		t.Errorf("err = %v, want both problems", err)
	}
}
