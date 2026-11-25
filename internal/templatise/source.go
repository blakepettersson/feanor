// Package templatise compares a template with the source tree it was made
// from: the round trip (rendering with the source's own values reproduces it)
// and the leak check (rendering with other values leaves none of the
// source's values behind). `feanor templates render --compare` runs both.
package templatise

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"slices"
	"strings"

	"github.com/blakepettersson/feanor/internal/bundle"
)

// The limits a template package and a delivered bundle share
// (internal/templates/oci, internal/bundle), so a source over them could never
// be served.
const (
	maxFiles      = bundle.MaxFiles
	maxTotalBytes = bundle.MaxBytes
)

// excluded are skipped wherever they appear when the source isn't a git
// repository: version control, dependencies and build output that a
// repository wouldn't track either.
var excluded = []string{".git", "node_modules", "dist", ".venv", "__pycache__", ".DS_Store"}

// metadataDir holds Feanor's own files; a template generates them anew.
const metadataDir = ".feanor"

// File is one source file.
type File struct {
	Content    []byte
	Executable bool
}

// Skip is a file left out of the comparison, and why.
type Skip struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// Source is the files of a source tree, as a template made from it should
// reproduce them.
type Source struct {
	// Git is true when the files are the repository's tracked files, and
	// false when every file was walked, minus the built-in excludes.
	Git     bool
	Files   map[string]File
	Skipped []Skip
}

// Select reads the files of the source tree at dir. In a git work tree that
// is the tracked files under dir, so ignored files and build output stay
// out; elsewhere, or when nothing under dir is tracked, every file, minus the
// built-in excludes. Symlinks, submodules, tracked files missing from the
// work tree and Feanor's own metadata are skipped, with the reason.
func Select(ctx context.Context, dir string) (*Source, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()

	src := &Source{Files: map[string]File{}}
	paths, err := tracked(ctx, dir)
	if err != nil {
		return nil, err
	}
	src.Git = len(paths) > 0
	if !src.Git {
		if paths, err = walk(root); err != nil {
			return nil, err
		}
	}

	var total int64
	for _, p := range paths {
		if reason := skipReason(root, p.path, p.mode); reason != "" {
			src.Skipped = append(src.Skipped, Skip{Path: p.path, Reason: reason})
			continue
		}
		if len(src.Files) == maxFiles {
			return nil, fmt.Errorf("%s has more than %d files, the most a template package may hold", dir, maxFiles)
		}
		info, err := root.Lstat(p.path)
		if err != nil {
			return nil, err
		}
		if total += info.Size(); total > maxTotalBytes {
			return nil, fmt.Errorf("%s holds more than %d MiB, the most a template package may hold", dir, maxTotalBytes/(1024*1024))
		}
		b, err := root.ReadFile(p.path)
		if err != nil {
			return nil, err
		}
		executable := info.Mode().Perm()&0o111 != 0
		if p.mode != "" {
			// The index is what a clone gets, whatever core.fileMode left on disk.
			executable = p.mode == modeExecutable
		}
		src.Files[p.path] = File{Content: b, Executable: executable}
	}
	return src, nil
}

// entry is a path from git or the walk; mode is git's index mode, or "" when walked.
type entry struct{ path, mode string }

// Git index modes: an executable file, and entries that aren't regular files.
const (
	modeExecutable = "100755"
	modeSymlink    = "120000"
	modeSubmodule  = "160000"
)

func skipReason(root *os.Root, p, mode string) string {
	switch {
	case p == metadataDir || strings.HasPrefix(p, metadataDir+"/"):
		return "Feanor's own metadata; a template writes it anew"
	case mode == modeSymlink:
		return "symlink; templates can't hold one"
	case mode == modeSubmodule:
		return "submodule; its files belong to another repository"
	}
	info, err := root.Lstat(p)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "tracked, but missing from the working tree"
	case err != nil:
		return err.Error()
	case info.Mode()&fs.ModeSymlink != 0:
		return "symlink; templates can't hold one"
	case !info.Mode().IsRegular():
		return "not a regular file"
	}
	return ""
}

// repoEnv are the variables that choose a repository's location, as
// `git rev-parse --local-env-vars` lists them (bar the config ones).
var repoEnv = []string{
	"GIT_DIR", "GIT_WORK_TREE", "GIT_IMPLICIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR",
	"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_PREFIX",
	"GIT_GRAFT_FILE", "GIT_SHALLOW_FILE", "GIT_NO_REPLACE_OBJECTS", "GIT_REPLACE_REF_BASE",
}

// withoutRepoEnv returns env minus the repoEnv variables. It modifies env.
func withoutRepoEnv(env []string) []string {
	return slices.DeleteFunc(env, func(kv string) bool {
		k, _, _ := strings.Cut(kv, "=")
		return slices.Contains(repoEnv, k)
	})
}

// tracked lists the tracked files under dir. It lists none when dir isn't in
// a git work tree, git isn't installed, or nothing under dir is tracked (a
// new project inside some other repository), and the caller walks instead.
// The source may be someone else's repository, so its config must not run
// anything: core.fsmonitor names a program git would otherwise start.
func tracked(ctx context.Context, dir string) ([]entry, error) {
	git := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.fsmonitor=false", "-C", dir}, args...)...) //nolint:gosec // G204: fixed subcommands; dir is passed to -C, never as an option
		// GIT_DIR and friends (set, say, when this runs from a git hook) would
		// point git at another repository, index or object store than dir's.
		cmd.Env = append(withoutRepoEnv(os.Environ()), "GIT_CONFIG_NOSYSTEM=1")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
		}
		return out, nil
	}
	// Any failure here means not a repository, or no git: walk instead.
	if out, err := git("rev-parse", "--is-inside-work-tree"); err != nil || strings.TrimSpace(string(out)) != "true" {
		return nil, nil
	}
	// -s gives each entry's mode, which marks symlinks and submodules; paths
	// are relative to dir and, with -z, never quoted.
	out, err := git("ls-files", "-z", "-s")
	if err != nil {
		return nil, err
	}
	var entries []entry
	for rec := range strings.SplitSeq(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		if rec == "" {
			continue
		}
		meta, p, ok := strings.Cut(rec, "\t")
		if !ok {
			return nil, fmt.Errorf("git ls-files: unexpected line %q", rec)
		}
		mode, _, _ := strings.Cut(meta, " ")
		// A path with a conflict is listed once per stage.
		if len(entries) > 0 && entries[len(entries)-1].path == p {
			continue
		}
		entries = append(entries, entry{path: p, mode: mode})
	}
	return entries, nil
}

func walk(root *os.Root) ([]entry, error) {
	var entries []entry
	err := fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p != "." && slices.Contains(excluded, path.Base(p)) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !d.IsDir() {
			entries = append(entries, entry{path: p})
		}
		return nil
	})
	return entries, err
}
