package templatise

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"slices"
	"strings"

	"github.com/blakepettersson/feanor/internal/templates"
)

// This file is the package's shell: the only code that runs git or touches
// the file system. Each step gathers facts for, or carries out, a decision
// made by a pure function in source.go.

// Select reads the files of the source tree at dir. In a git work tree that
// is the tracked files under dir, so ignored files and build output stay out;
// elsewhere, or when nothing under dir is tracked, every file, minus the
// built-in excludes. Paths matching an exclude pattern (CheckExcludes),
// symlinks, submodules, tracked files missing from the work tree and Feanor's
// own metadata are skipped, with the reason.
func Select(ctx context.Context, dir string, exclude []string) (*Source, error) {
	if err := CheckExcludes(exclude); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()

	entries, err := tracked(ctx, dir)
	if err != nil {
		return nil, err
	}
	src := &Source{Git: len(entries) > 0, Files: map[string]File{}}
	if !src.Git {
		if entries, err = walk(root, exclude); err != nil {
			return nil, err
		}
	}
	for i := range entries {
		entries[i].stat = lstat(root, entries[i].path)
	}

	p, err := plan(entries, exclude)
	if err != nil {
		return nil, fmt.Errorf("%s %w", dir, err)
	}
	src.Skipped = p.skipped
	// Answers only feed suggestions; one too big to be Feanor's, or one the
	// author excluded, is ignored.
	if excludedBy(exclude, templates.AnswersPath) == "" && slices.ContainsFunc(entries, func(e entry) bool {
		return e.path == templates.AnswersPath && e.stat.regular && e.stat.size <= maxAnswersBytes
	}) {
		if src.Answers, err = root.ReadFile(templates.AnswersPath); err != nil {
			return nil, err
		}
	}
	for _, e := range p.read {
		b, err := root.ReadFile(e.path)
		if err != nil {
			return nil, err
		}
		src.Files[e.path] = File{Content: b, Executable: e.stat.executable}
	}
	return src, nil
}

// lstat never fails: a path it can't stat (a parent replaced by a file, or
// by a symlink out of the root) is skipped with the error as the reason.
func lstat(root *os.Root, p string) stat {
	info, err := root.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return stat{missing: true}
	}
	if err != nil {
		return stat{err: err.Error()}
	}
	return stat{
		symlink:    info.Mode()&fs.ModeSymlink != 0,
		regular:    info.Mode().IsRegular(),
		executable: info.Mode().Perm()&0o111 != 0,
		size:       info.Size(),
	}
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
	if !insideWorkTree(git("rev-parse", "--is-inside-work-tree")) {
		return nil, nil
	}
	// -s gives each entry's mode, which marks symlinks and submodules; paths
	// are relative to dir and, with -z, never quoted.
	out, err := git("ls-files", "-z", "-s")
	if err != nil {
		return nil, err
	}
	return parseLsFiles(out)
}

// walk lists the files under root. An excluded directory is listed itself,
// for plan to skip with its reason, but not entered: what is under it may be
// large or unreadable, and none of it is wanted.
func walk(root *os.Root, exclude []string) ([]entry, error) {
	var entries []entry
	err := fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case p != "." && d.IsDir() && excludedBy(exclude, p) != "":
			entries = append(entries, entry{path: p})
			return fs.SkipDir
		case p != "." && excludedName(d.Name()) && d.IsDir():
			return fs.SkipDir
		case p != "." && excludedName(d.Name()), d.IsDir():
			return nil
		}
		entries = append(entries, entry{path: p})
		return nil
	})
	return entries, err
}
