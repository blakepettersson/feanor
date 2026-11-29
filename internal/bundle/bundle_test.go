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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
	require.NoError(t, err)
	reversed := sample()
	slices.Reverse(reversed)
	b, err := Build(reversed)
	require.NoError(t, err)
	assert.Equal(t, a.Bytes, b.Bytes, "input order changed the archive")
	assert.Equal(t, a.Digest, b.Digest, "input order changed the digest")
	changed := sample()
	changed[0].Content = []byte("# demo!\n")
	c, err := Build(changed)
	require.NoError(t, err)
	assert.NotEqual(t, a.Digest, c.Digest, "different content gave the same digest")
	flipped := sample()
	flipped[0].Executable = true
	d, err := Build(flipped)
	require.NoError(t, err)
	assert.NotEqual(t, a.Digest, d.Digest, "an executable bit didn't change the digest")
}

// TestDigestIsStable pins the bytes. If it fails after a Go upgrade, Go's
// tar or gzip output changed: digests then differ between old and new
// replicas during a rolling deploy, and a link made on one can fail its
// digest check when streamed by the other until every replica is upgraded.
// Update the constant once that is understood.
func TestDigestIsStable(t *testing.T) {
	const want = "sha256:859e9ab2146514f309de82d17be55f1ba019d34e6df6d4eef49d1aa0d87f1357"
	a, err := Build(sample())
	require.NoError(t, err)
	assert.Equal(t, want, a.Digest)
}

func TestEntries(t *testing.T) {
	a, err := Build(sample())
	require.NoError(t, err)
	zr, err := gzip.NewReader(bytes.NewReader(a.Bytes))
	require.NoError(t, err)
	assert.Empty(t, zr.Name, "gzip header name")
	assert.True(t, zr.ModTime.IsZero(), "gzip header time %v", zr.ModTime)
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
		require.NoError(t, err)
		assert.Zero(t, h.ModTime.Unix(), "%s: time", h.Name)
		assert.Zero(t, h.Uid, "%s: uid", h.Name)
		assert.Zero(t, h.Gid, "%s: gid", h.Name)
		assert.Empty(t, h.Uname, "%s: uname", h.Name)
		assert.Empty(t, h.Gname, "%s: gname", h.Name)
		assert.Empty(t, h.PAXRecords, "%s: pax", h.Name)
		body, err := io.ReadAll(tr)
		require.NoError(t, err)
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
	assert.Equal(t, want, entries)
}

// TestUnpacksWithTar unpacks with the system tar, as the caller's one-liner
// will, and checks what lands on disk.
func TestUnpacksWithTar(t *testing.T) {
	tarBin, err := exec.LookPath("tar")
	if err != nil {
		t.Skip("no tar on this machine")
	}
	a, err := Build(sample())
	require.NoError(t, err)
	dir := t.TempDir()
	archive := filepath.Join(t.TempDir(), "p.tar.gz")
	require.NoError(t, os.WriteFile(archive, a.Bytes, 0o600))
	out, err := exec.CommandContext(t.Context(), tarBin, "-xmzf", archive, "-C", dir).CombinedOutput()
	require.NoError(t, err, "tar: %s", out)
	for _, f := range sample() {
		p := filepath.Join(dir, filepath.FromSlash(f.Path))
		body, err := os.ReadFile(p)
		require.NoError(t, err, f.Path)
		if !assert.Equal(t, f.Content, body, f.Path) {
			continue
		}
		fi, err := os.Stat(p)
		require.NoError(t, err)
		assert.Equal(t, f.Executable, fi.Mode()&0o100 != 0, "%s: executable", f.Path)
		assert.NotZero(t, fi.ModTime().Unix(), "%s: tar -m should leave the unpack time, got the epoch", f.Path)
	}
}

// TestBundlesARealTemplate goes through the production path: a bundled
// template, rendered, then built twice.
func TestBundlesARealTemplate(t *testing.T) {
	tmpl, err := templates.LoadDir(filepath.Join("..", "..", "templates", "go-service"))
	require.NoError(t, err)
	r, err := templates.Render(tmpl, map[string]any{"name": "billing-api", "owner": "payments"}, sprig.HermeticTxtFuncMap())
	require.NoError(t, err)
	a, err := Build(r.Files)
	require.NoError(t, err)
	b, err := Build(r.Files)
	require.NoError(t, err)
	assert.Equal(t, a.Digest, b.Digest)
	assert.True(t, strings.HasPrefix(a.Digest, "sha256:"), "digest %s", a.Digest)
	assert.Len(t, a.Digest, len("sha256:")+64)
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
			require.ErrorIs(t, err, ErrInvalid)
			assert.ErrorContains(t, err, tc.want)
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
			require.ErrorIs(t, err, ErrInvalid)
			for _, w := range tc.want {
				assert.ErrorContains(t, err, w+":")
			}
		})
	}
}

func TestListsEveryProblem(t *testing.T) {
	_, err := Build([]templates.File{{Path: "/abs"}, {Path: "x/.git/config"}, {Path: "ok"}})
	require.Error(t, err)
	require.ErrorContains(t, err, "/abs")
	assert.ErrorContains(t, err, ".git")
}
