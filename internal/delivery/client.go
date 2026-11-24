package delivery

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/blakepettersson/feanor/internal/bundle"
	"github.com/blakepettersson/feanor/internal/gitprovider"
	"github.com/blakepettersson/feanor/internal/templates"
)

// ErrTooManyDeliveries is returned when the cap on links is reached; a
// link is never evicted to make room, since it may be someone else's.
var ErrTooManyDeliveries = errors.New("too many download links were made within their lifetime")

// ErrBadDirectory is returned for a directory the caller's machine can't
// be told to use.
var ErrBadDirectory = errors.New("directory must be an absolute path or ~/... on your machine")

// Client is the client provider: it creates nothing itself, and instead
// returns a single-use link to the project's archive and a command that
// fetches, checks and unpacks it into a directory on the caller's machine.
type Client struct {
	Store Store
	// PublicURL is where callers reach this server; links are
	// PublicURL/deliveries/<handle>.
	PublicURL string
	TTL       time.Duration
	// MaxUnexpired caps the links not yet expired, used or not, across every
	// caller: a used link stays stored until it expires, so counting only
	// unused ones would let a create-and-download loop grow the store
	// without bound. Replicas count and store separately, so it is
	// approximate by a create or two.
	MaxUnexpired int
	Now          func() time.Time
}

func (c Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now().UTC()
}

func (c Client) Describe() gitprovider.Description {
	return gitprovider.Description{Kind: "client", Where: "your own machine: a single-use download link and a command that unpacks the project into a new <repo name> folder inside a directory you name"}
}

// checkDirectory accepts an absolute POSIX path or one under ~. It is a
// path on the caller's machine, so nothing here can check that it exists;
// what it may hold is bounded because it goes into a shell command.
func checkDirectory(dir string) error {
	switch {
	case dir == "":
		return fmt.Errorf("%w: pass directory, the parent folder on your machine; the project goes in a <repo name> subdirectory of it (for example your current working directory)", ErrBadDirectory)
	case strings.ContainsFunc(dir, unicode.IsControl):
		return fmt.Errorf("%w: it holds a control character", ErrBadDirectory)
	case dir != "~" && !strings.HasPrefix(dir, "~/") && !strings.HasPrefix(dir, "/"):
		return fmt.Errorf("%w: got %q", ErrBadDirectory, dir)
	}
	return nil
}

func teamsWarning(spec templates.RepoSpec) []string {
	if len(spec.Teams) == 0 {
		return nil
	}
	return []string{"team access (" + templates.TeamList(spec.Teams) + ") is not applied: the project is unpacked on your machine, not in a hosted repository"}
}

func (c Client) Plan(_ context.Context, spec templates.RepoSpec, files []templates.File, opts gitprovider.Options) (gitprovider.Destination, error) {
	if err := checkDirectory(opts.Directory); err != nil {
		return gitprovider.Destination{}, err
	}
	a, err := bundle.Build(files)
	if err != nil {
		return gitprovider.Destination{}, err
	}
	return gitprovider.Destination{
		Location:      strings.TrimSuffix(opts.Directory, "/") + "/" + spec.Name + " on your machine",
		Warnings:      teamsWarning(spec),
		ArchiveDigest: a.Digest,
	}, nil
}

func (c Client) CreateRepository(ctx context.Context, spec templates.RepoSpec, files []templates.File, opts gitprovider.Options) (gitprovider.Repository, error) {
	if err := checkDirectory(opts.Directory); err != nil {
		return gitprovider.Repository{}, err
	}
	if opts.Preview == "" {
		return gitprovider.Repository{}, errors.New("client provider: no preview to render the archive from")
	}
	a, err := bundle.Build(files)
	if err != nil {
		return gitprovider.Repository{}, err
	}
	now := c.now()
	n, err := c.Store.CountUnexpired(ctx, now)
	if err != nil {
		return gitprovider.Repository{}, err
	}
	if n >= c.MaxUnexpired {
		return gitprovider.Repository{}, fmt.Errorf("%w (%d); try again once some expire, within %s", ErrTooManyDeliveries, n, c.TTL)
	}
	handle := newHandle()
	d := Delivery{
		HandleHash: HashHandle(handle), PreviewID: opts.Preview, Name: spec.Name, Digest: a.Digest, CreatedBy: opts.CreatedBy,
		CreatedAt: now, ExpiresAt: now.Add(c.TTL),
	}
	if err := c.Store.PutDelivery(ctx, d); err != nil {
		return gitprovider.Repository{}, err
	}
	url := strings.TrimSuffix(c.PublicURL, "/") + "/deliveries/" + handle
	return gitprovider.Repository{
		Warnings: teamsWarning(spec),
		Download: &gitprovider.Download{
			URL: url, Digest: a.Digest, ExpiresAt: d.ExpiresAt,
			Command: Command(url, a.Digest, opts.Directory, spec.Name),
		},
	}, nil
}

// quote makes s one shell word: single quotes keep everything literal,
// and a single quote inside is closed, escaped and reopened.
func quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// quoteDir is quote, except that a leading ~ becomes "$HOME", the one
// expansion a directory may use.
func quoteDir(dir string) string {
	switch {
	case dir == "~":
		return `"$HOME"`
	case strings.HasPrefix(dir, "~/"):
		return `"$HOME"/` + quote(dir[2:])
	}
	return quote(dir)
}

// Command is the one-liner the caller runs: download to a temporary file,
// check its digest, create the project directory (mkdir without -p for the
// last step, so an existing project stops it), unpack, and commit. It runs
// in a subshell so set -e and the trap don't touch the caller's shell, and
// uses only curl (7.76 or later, for --fail-with-body), sha256sum or
// shasum, tar and git. The commit uses the
// caller's own git identity; without one, git's error stops the command
// with the files already in place.
func Command(url, digest, dir, name string) string {
	hexDigest := strings.TrimPrefix(digest, "sha256:")
	project := quoteDir(strings.TrimSuffix(dir, "/")) + "/" + quote(name)
	if dir == "/" {
		project = "/" + quote(name)
	}
	steps := []string{
		"set -eu",
		`t="$(mktemp)"`,
		`trap 'rm -f "$t"' EXIT`,
		// With -o the error body goes to the file, so show it on failure.
		`curl --fail-with-body -sS -o "$t" ` + quote(url) + ` || { cat "$t" >&2; echo >&2; exit 1; }`,
		`printf '%s  %s\n' ` + quote(hexDigest) + ` "$t" | if command -v sha256sum >/dev/null 2>&1; then sha256sum -c -; else shasum -a 256 -c -; fi`,
		"mkdir -p -- " + quoteDir(dir),
		"mkdir -- " + project,
		`tar -xmzf "$t" -C ` + project,
		"cd " + project,
		"git init -q",
		// --force: every file is committed, as the other providers do, even
		// one the template's own .gitignore would skip.
		"git add -A --force",
		"git commit -q -m 'Initial commit from Feanor'",
		`echo "Created $(pwd)"`,
	}
	return "( " + strings.Join(steps, "; ") + " )"
}
