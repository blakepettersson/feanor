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
	"syscall"
	"time"

	"github.com/blakepettersson/feanor/internal/templates"
)

// ErrRepoExists is returned when the target repository already exists.
var ErrRepoExists = errors.New("repository already exists")

// ErrDirectoryNotAllowed is returned when a caller asks the local provider
// for a directory outside the roots it may write to.
var ErrDirectoryNotAllowed = errors.New("directory not allowed")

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
	// Download is set by a provider that creates nothing itself but hands
	// the project to the caller to unpack on their own machine; FullName
	// and URL are then empty, and nothing is registered.
	Download *Download `json:"download,omitempty"`
}

// Download is how the caller fetches a project made by a client provider.
type Download struct {
	URL string
	// Digest is "sha256:<hex>" of the archive, as shown at preview.
	Digest string
	// Command fetches, checks and unpacks the archive and makes the git
	// repository, for the agent to run on the caller's machine.
	Command   string
	ExpiresAt time.Time
}

// Options are the caller's choices for one repository, beyond the template.
type Options struct {
	// Directory is where the project goes, as Directory/<name>: on this
	// machine for a local provider (empty means its default), on the
	// caller's for a client provider (required). Other providers refuse it.
	Directory string
	// Preview is the preview ID the create came from, for a provider that
	// renders again later (a client provider streams the archive at
	// download).
	Preview string
	// CreatedBy is who asked, for a provider that records it.
	CreatedBy string
}

// Destination is where a repository would be created, and what of its spec
// wouldn't be applied there, as known before creating anything.
type Destination struct {
	Location string   `json:"location"` // a path, or owner/name
	Warnings []string `json:"warnings"`
	// ArchiveDigest is the digest of the archive a client provider will
	// serve; empty for others.
	ArchiveDigest string `json:"archive_digest,omitempty"`
}

// Provider creates a repository and pushes the initial commit.
type Provider interface {
	// Plan checks where spec would be created and what wouldn't be applied,
	// without creating anything, so a preview can say so.
	Plan(ctx context.Context, spec templates.RepoSpec, files []templates.File, opts Options) (Destination, error)
	CreateRepository(ctx context.Context, spec templates.RepoSpec, files []templates.File, opts Options) (Repository, error)
	// Describe is what a caller choosing a provider sees.
	Describe() Description
}

// ErrNotReadable is returned by RepoReader.ReadFile when the repository
// itself can't be seen with this provider's credentials (private to
// someone else, or missing), as opposed to a file missing from a
// repository it can read.
var ErrNotReadable = errors.New("repository not readable with this provider's credentials")

// RepoReader is a provider that can read files from repositories it
// reaches, so a repository someone claims can be checked against what was
// created.
type RepoReader interface {
	// Owns reports whether repoURL is on a host this provider reaches.
	Owns(repoURL string) bool
	ReadFile(ctx context.Context, repoURL, path string) ([]byte, error)
}

// Description describes a provider for list_providers.
type Description struct {
	Kind  string // "local", "github" or "client"
	Where string // where it creates repositories, in a few words
}

// Local writes projects into Root/<name>, or into a directory the caller
// chooses under Root or one of Roots. It is the default for local
// development: no tokens, nothing leaves the machine.
type Local struct {
	Root string
	// Roots are further directories a caller may choose to create projects
	// under (Options.Directory); Root is always allowed. Nothing outside
	// them is written, so the unauthenticated endpoint can't write anywhere.
	Roots []string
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

// location is where a project goes: the allowed root it's under, and its
// parent directory relative to that root.
type location struct {
	root, parent string
}

// target resolves a caller's directory to a location (see resolveTarget),
// with the roots made absolute and the home directory of the user feanor
// runs as.
func (l Local) target(directory string) (location, error) {
	roots := make([]string, 0, len(l.Roots)+1)
	for _, r := range append([]string{l.Root}, l.Roots...) {
		abs, err := filepath.Abs(r)
		if err != nil {
			return location{}, err
		}
		roots = append(roots, abs)
	}
	var home string
	if strings.HasPrefix(directory, "~/") {
		var err error
		if home, err = os.UserHomeDir(); err != nil {
			return location{}, err
		}
	}
	return resolveTarget(directory, home, roots)
}

// resolveTarget is where directory puts a project, given home and roots
// (absolute; the first is the default, for an empty directory). A
// directory is absolute, or starts with ~/ for home, and lies lexically
// under a root; os.Root then refuses anything that leaves it on disk,
// through .. or a symlink.
func resolveTarget(directory, home string, roots []string) (location, error) {
	if directory == "" {
		return location{root: roots[0], parent: "."}, nil
	}
	if rest, ok := strings.CutPrefix(directory, "~/"); ok {
		directory = filepath.Join(home, rest)
	}
	if !filepath.IsAbs(directory) {
		return location{}, fmt.Errorf("directory %q must be an absolute path (or start with ~/)", directory)
	}
	directory = filepath.Clean(directory)
	for _, r := range roots {
		if rel, err := filepath.Rel(r, directory); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return location{root: r, parent: rel}, nil
		}
	}
	return location{}, fmt.Errorf("%w: %s is outside the directories feanor may write to (%s); start it with --local-root to allow another", ErrDirectoryNotAllowed, directory, strings.Join(roots, ", "))
}

// Describe gives absolute paths: a caller choosing a directory must send
// one, and a relative Root means nothing outside the server's process.
func (l Local) Describe() Description {
	where := absOrSelf(l.Root)
	if len(l.Roots) > 0 {
		roots := make([]string, len(l.Roots))
		for i, r := range l.Roots {
			roots[i] = absOrSelf(r)
		}
		where += "; or a directory under " + strings.Join(roots, ", ")
	}
	return Description{Kind: "local", Where: "git repositories on this machine, under " + where}
}

func absOrSelf(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

// localTeamsWarning says that team access isn't applied, if spec has any.
func localTeamsWarning(spec templates.RepoSpec) []string {
	if len(spec.Teams) == 0 {
		return nil
	}
	return []string{"team access (" + templates.TeamList(spec.Teams) + ") is not applied by the local provider; it only makes a repository on disk"}
}

func (l Local) Plan(_ context.Context, spec templates.RepoSpec, _ []templates.File, opts Options) (Destination, error) {
	loc, err := l.target(opts.Directory)
	if err != nil {
		return Destination{}, err
	}
	dir := filepath.Join(loc.root, loc.parent, spec.Name)
	// Only a check: Create's Mkdir is what guards against a race. It goes
	// through os.Root like Create, so a directory that leads out of the root
	// through a symlink is refused here, before the user confirms.
	if err := checkFree(loc.root, filepath.Join(loc.parent, spec.Name)); err != nil {
		return Destination{}, err
	}
	warnings := localTeamsWarning(spec)
	if warnings == nil {
		warnings = []string{}
	}
	return Destination{Location: dir, Warnings: warnings}, nil
}

// checkFree reports ErrRepoExists if name exists under rootDir, and
// ErrDirectoryNotAllowed if it can't be reached without leaving rootDir.
// Directories that don't exist yet are fine: Create makes them.
func checkFree(rootDir, name string) error {
	root, err := os.OpenRoot(rootDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	_, err = root.Lstat(name)
	switch {
	case err == nil:
		return fmt.Errorf("%w: %s", ErrRepoExists, filepath.Join(rootDir, name))
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.ENOTDIR) ||
		errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENAMETOOLONG):
		// Inside the root but unusable: a file where a directory should be,
		// no access, a symlink loop or an over-long path. Not
		// ErrDirectoryNotAllowed, which means outside the roots.
		return fmt.Errorf("%s can't be created (%w); choose another directory, or fix what is in the way", filepath.Join(rootDir, name), err)
	}
	return fmt.Errorf("%w: %s can't be written inside %s (%w)", ErrDirectoryNotAllowed, filepath.Join(rootDir, name), rootDir, err)
}

func (l Local) CreateRepository(ctx context.Context, spec templates.RepoSpec, files []templates.File, opts Options) (Repository, error) {
	loc, err := l.target(opts.Directory)
	if err != nil {
		return Repository{}, err
	}
	rootDir, parent := loc.root, loc.parent
	if err := os.MkdirAll(rootDir, 0o755); err != nil { //nolint:gosec // the output folder holds source checkouts, readable like any clone
		return Repository{}, err
	}
	// os.Root refuses any path (including through symlinks) that leaves the root.
	top, err := os.OpenRoot(rootDir)
	if err != nil {
		return Repository{}, err
	}
	defer func() { _ = top.Close() }()
	if err := top.MkdirAll(parent, 0o755); err != nil {
		return Repository{}, err
	}
	root, err := top.OpenRoot(parent)
	if err != nil {
		return Repository{}, err
	}
	defer func() { _ = root.Close() }()

	dir := filepath.Join(rootDir, parent, spec.Name)
	// Mkdir fails if the directory exists, so check and create can't race.
	if err := root.Mkdir(spec.Name, 0o755); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return Repository{}, fmt.Errorf("%w: %s", ErrRepoExists, dir)
		}
		return Repository{}, err
	}
	// From here on dir exists, so errors return repo to report a half-written project.
	repo := Repository{FullName: spec.Name, URL: "file://" + filepath.ToSlash(dir), Warnings: localTeamsWarning(spec)}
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
	env := localGitEnv(os.Environ())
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

// localGitEnv is the environment initRepo runs git in, from the server's
// own: without any inherited GIT_* variable, which can point git at another
// repository (GIT_DIR, set inside a git hook), inject config
// (GIT_CONFIG_PARAMETERS) or hand it another install's helpers (a hook's
// GIT_EXEC_PATH belongs to the git that ran the hook, which may not be this
// one); with no global or system config; committing as localCommitter; and
// reading no attributes at all, so no eol conversion or clean filter (LFS,
// say) changes the commit: none from the system-wide file, none from the
// user's (core.attributesFile, set in initRepo), and none from a
// .gitattributes the template ships, which git would otherwise read from
// the work tree (GIT_ATTR_SOURCE, git 2.40+, reads them from the empty tree
// instead).
func localGitEnv(environ []string) []string {
	name, email, _ := strings.Cut(strings.TrimSuffix(localCommitter, ">"), " <")
	env := slices.DeleteFunc(slices.Clone(environ), func(kv string) bool { return strings.HasPrefix(kv, "GIT_") })
	return append(env,
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME="+name, "GIT_AUTHOR_EMAIL="+email,
		"GIT_COMMITTER_NAME="+name, "GIT_COMMITTER_EMAIL="+email,
		"GIT_ATTR_NOSYSTEM=1",
		"GIT_ATTR_SOURCE="+emptyTree,
	)
}
