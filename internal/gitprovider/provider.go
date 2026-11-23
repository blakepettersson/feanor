// Package gitprovider creates repositories from rendered files.
package gitprovider

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/blakepettersson/feanor/internal/templates"
)

// ErrRepoExists is returned when the target repository already exists.
var ErrRepoExists = errors.New("repository already exists")

// ErrTeamNotFound is returned, before anything is created, when a team the
// template gives access to doesn't exist.
var ErrTeamNotFound = errors.New("no such GitHub team")

// Repository is a created repository.
type Repository struct {
	FullName string `json:"full_name"`
	URL      string `json:"url"`
	// Warnings are parts of the spec that weren't applied, for the agent
	// to pass on (teams for a repository in a user account, say).
	Warnings []string `json:"warnings,omitempty"`
}

// Provider creates a repository and pushes the initial commit.
type Provider interface {
	CreateRepository(ctx context.Context, spec templates.RepoSpec, files []templates.File) (Repository, error)
}

// Local writes projects into Root/<name>. It is the default for local
// development: no tokens, nothing leaves the machine.
type Local struct {
	Root string
	// Git is the git binary that makes the project a repository; empty
	// means "git" on PATH. Without git, only the files are written.
	Git string
}

// localCommitter is the author of the initial commit, like GitHub's.
const localCommitter = "Feanor <feanor@localhost>"

// localGitTimeout bounds making the local repository: init, add and commit
// of a template's files take well under a second, so this only runs out if
// git hangs (a credential helper or fsmonitor waiting on input).
const localGitTimeout = 30 * time.Second

// maxGitOutput bounds how much of a failed git command's output is reported.
const maxGitOutput = 1024

// emptyTree is the ID of git's empty tree, which every repository knows
// without storing it.
const emptyTree = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

func (l Local) CreateRepository(ctx context.Context, spec templates.RepoSpec, files []templates.File) (Repository, error) {
	if err := os.MkdirAll(l.Root, 0o755); err != nil { //nolint:gosec // the output folder holds source checkouts, readable like any clone
		return Repository{}, err
	}
	abs, err := filepath.Abs(l.Root)
	if err != nil {
		return Repository{}, err
	}
	// os.Root refuses any path (including through symlinks) that leaves Root.
	root, err := os.OpenRoot(abs)
	if err != nil {
		return Repository{}, err
	}
	defer func() { _ = root.Close() }()

	dir := filepath.Join(abs, spec.Name)
	// Mkdir fails if the directory exists, so check and create can't race.
	if err := root.Mkdir(spec.Name, 0o755); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return Repository{}, fmt.Errorf("%w: %s", ErrRepoExists, dir)
		}
		return Repository{}, err
	}
	// From here on dir exists, so errors return repo to report a half-written project.
	repo := Repository{FullName: spec.Name, URL: "file://" + filepath.ToSlash(dir)}
	if len(spec.Teams) > 0 {
		repo.Warnings = append(repo.Warnings, "team access ("+templates.TeamList(spec.Teams)+") is not applied by the local provider; it only makes a repository on disk")
	}
	project, err := root.OpenRoot(spec.Name)
	if err != nil {
		return repo, err
	}
	defer func() { _ = project.Close() }()
	for _, f := range files {
		name := filepath.FromSlash(f.Path)
		if err := project.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			return repo, err
		}
		mode := os.FileMode(0o644)
		if f.Executable {
			mode = 0o755
		}
		if err := project.WriteFile(name, f.Content, mode); err != nil {
			return repo, fmt.Errorf("write %s: %w", f.Path, err)
		}
	}
	// A repository with one commit, as the GitHub provider makes. Every file
	// is on disk by now, so a git failure doesn't fail the create: the
	// half-made .git is removed and the project kept as plain files, as when
	// git isn't installed, and the warning says why.
	warning, err := l.initRepo(ctx, dir)
	if err != nil {
		warning = "the project was written as plain files, not a git repository: " + err.Error()
		if rmErr := project.RemoveAll(".git"); rmErr != nil {
			warning += "; delete its half-made .git by hand: " + rmErr.Error()
		}
	}
	if warning != "" {
		repo.Warnings = append(repo.Warnings, warning)
	}
	return repo, nil
}

// initRepo makes dir a git repository whose one commit holds its files,
// byte for byte as rendered, as the GitHub provider pushes them. Nothing of
// the user's git setup may change that commit or stop it, so git runs with
// no global or system config and no inherited GIT_* variables (signing,
// hooks, ignore rules, line endings, filters, fsmonitor, credential helpers,
// GIT_DIR and the rest), and without attributes. Full isolation needs git
// 2.40 or later (GIT_ATTR_SOURCE); older git still applies a .gitattributes
// the template ships, using git's built-in conversions only. With no git binary it
// returns a warning instead, and the files stay as written; any other
// failure is returned for CreateRepository to turn into a warning.
func (l Local) initRepo(ctx context.Context, dir string) (warning string, err error) {
	bin := cmp.Or(l.Git, "git")
	git, err := exec.LookPath(bin)
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
		return "the project was written as plain files, not a git repository: " + bin + " was not found", nil
	}
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, localGitTimeout)
	defer cancel()
	name, email, _ := strings.Cut(strings.TrimSuffix(localCommitter, ">"), " <")
	// Inherited GIT_* variables can point git at another repository
	// (GIT_DIR, set inside a git hook), inject config (GIT_CONFIG_PARAMETERS)
	// or hand it another install's helpers (a hook's GIT_EXEC_PATH belongs to
	// the git that ran the hook, which may not be this one); none is wanted.
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "GIT_") })
	env = append(env,
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME="+name, "GIT_AUTHOR_EMAIL="+email,
		"GIT_COMMITTER_NAME="+name, "GIT_COMMITTER_EMAIL="+email,
		// No attributes at all, so no eol conversion or clean filter (LFS,
		// say) changes the commit: none from the system-wide file, none from
		// the user's (core.attributesFile, set in run), and none
		// from a .gitattributes the template ships, which git would
		// otherwise read from the work tree (GIT_ATTR_SOURCE, git 2.40+, reads
		// them from the empty tree instead).
		"GIT_ATTR_NOSYSTEM=1",
		"GIT_ATTR_SOURCE="+emptyTree,
	)
	run := func(sub ...string) error {
		// Without config git would name the branch master; GitHub uses main.
		// core.attributesFile: with no config git still reads the user's
		// $XDG_CONFIG_HOME/git/attributes (or ~/.config/git/attributes), whose
		// built-in text and eol attributes would rewrite line endings.
		args := append([]string{"-C", dir, "-c", "init.defaultBranch=main", "-c", "core.attributesFile=" + os.DevNull}, sub...)
		cmd := exec.CommandContext(ctx, git, args...) //nolint:gosec // G204: git with fixed arguments; dir is the project Local just created
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			// The message ends up in a tool warning and the audit log, so keep
			// only git's last words, where its fatal error is.
			out = bytes.TrimSpace(out)
			out = out[len(out)-min(len(out), maxGitOutput):]
			// The cut may split a multi-byte character.
			return fmt.Errorf("git %s: %w: %s", sub[0], err, bytes.ToValidUTF8(out, nil))
		}
		return nil
	}
	for _, args := range [][]string{
		{"init", "--quiet"},
		// --force: every rendered file is committed, as GitHub receives
		// them all, even ones the template's own .gitignore matches.
		{"add", "--all", "--force"},
		{"commit", "--quiet", "--no-verify", "-m", "Initial commit from Feanor"},
	} {
		if err := run(args...); err != nil {
			return "", err
		}
	}
	return "", nil
}
