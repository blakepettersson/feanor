package oci

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/blakepettersson/feanor/internal/preview"
)

// DefaultCheckEvery is how long a check of the package list (a packages
// file, or the latest revision in a database) is reused: requests in a burst
// read it once, and a change reaches every replica within this.
const DefaultCheckEvery = 3 * time.Second

// ReadPackages reads and parses the packages file at path, returning its
// bytes too, so a FileFollower can tell when it changes.
func ReadPackages(path string) ([]string, []byte, error) {
	b, err := readBounded(path)
	if err != nil {
		return nil, nil, err
	}
	refs, err := ParsePackages(b)
	if err != nil {
		return nil, nil, fmt.Errorf("packages file %s: %w", path, err)
	}
	return refs, b, nil
}

func readBounded(path string) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // G304: the path is the operator's own --packages flag
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, MaxPackagesFile+1))
	if err != nil {
		return nil, fmt.Errorf("packages file %s: %w", path, err)
	}
	if len(b) > MaxPackagesFile {
		return nil, fmt.Errorf("packages file %s is over the %d byte limit", path, MaxPackagesFile)
	}
	return b, nil
}

// FileFollower keeps a Source serving what a packages file lists, reading
// the file when a request needs templates (Sync) rather than on a timer: a
// mounted ConfigMap changes by swapping a symlink, which file notifications
// miss, and an idle server has nothing to keep current. What each read
// means is follow.next; this is the shell that reads, logs and sets.
type FileFollower struct {
	Path   string
	Source *Source
	// Every is how long a read is reused; 0 means DefaultCheckEvery.
	Every time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time

	mu      sync.Mutex
	st      follow
	checked time.Time
}

// NewFileFollower follows path, whose contents last and their refs (as
// ReadPackages returned them) the Source already serves.
func NewFileFollower(path string, src *Source, refs []string, last []byte) *FileFollower {
	return &FileFollower{Path: path, Source: src, st: follow{path: path, last: last, listed: len(refs)}}
}

// Revision is 0: a packages file has no revisions (its history is in git).
func (*FileFollower) Revision() int64 { return 0 }

// Latest is 0, as Revision.
func (*FileFollower) Latest() int64 { return 0 }

// Readable reports whether the last read of the file was usable: when not,
// the packages it listed before are still served.
func (f *FileFollower) Readable() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.st.problem == ""
}

// Packages is how many packages the file served lists.
func (f *FileFollower) Packages() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.st.listed
}

// Describe says where the list is kept and how a package is added to it.
func (*FileFollower) Describe() (where, add string) {
	return "its packages file", "a reference added to the packages file (or the ConfigMap it is mounted from)"
}

// CheckPreview refuses nothing: a file has no history to judge a remove
// from. GetBuild refuses a build once its repository is no longer listed;
// a version dropped while its repository stays listed remains creatable.
func (*FileFollower) CheckPreview(context.Context, preview.Record) error { return nil }

// Sync reads the file, unless it was read within Every, and sets the
// Source's references when its contents changed. A file that can't be read
// or doesn't parse is logged and leaves the last good set serving, so it
// never fails the request.
func (f *FileFollower) Sync(context.Context) {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now()
	if f.Now != nil {
		now = f.Now()
	}
	if !f.checked.IsZero() && now.Sub(f.checked) < cmp.Or(f.Every, DefaultCheckEvery) {
		return
	}
	f.checked = now
	b, err := readBounded(f.Path)
	var step followStep
	f.st, step = f.st.next(b, err)
	switch {
	case step.recovered:
		slog.Info("packages file is back as it was", "path", f.Path)
	case step.problem != nil:
		slog.Error("packages file unusable; still serving the packages it listed before", "path", f.Path, "err", step.problem)
	case step.set:
		slog.Info("packages file changed", "path", f.Path, "packages", len(step.refs))
		if err := f.Source.SetRefs(step.refs); err != nil {
			slog.Warn("packages file has unusable references", "path", f.Path, "err", err)
		}
	}
}

// follow is what a FileFollower remembers between reads: the contents last
// set and how many packages they list, and the problem last logged, so it
// isn't repeated each tick.
type follow struct {
	path    string
	last    []byte
	listed  int
	problem string
}

// followStep is what one check does: set refs, log a new problem, or log
// that the file is back to the contents last set; or nothing.
type followStep struct {
	set       bool
	refs      []string
	problem   error
	recovered bool
}

// next is what reading the file (b, or readErr) means. Unchanged contents
// do nothing, unless a problem was logged since, which they end. A file
// that can't be read or doesn't parse is a problem, logged once per
// distinct one, and the references set last stay in place: a bad edit
// doesn't take every template away. Anything else is set.
func (st follow) next(b []byte, readErr error) (follow, followStep) {
	if readErr == nil && bytes.Equal(b, st.last) {
		recovered := st.problem != ""
		st.problem = ""
		return st, followStep{recovered: recovered}
	}
	var refs []string
	err := readErr
	if err == nil {
		if refs, err = ParsePackages(b); err != nil {
			err = fmt.Errorf("packages file %s: %w", st.path, err)
		}
	}
	if err != nil {
		if err.Error() == st.problem {
			return st, followStep{}
		}
		st.problem = err.Error()
		return st, followStep{problem: err}
	}
	st.last, st.listed, st.problem = b, len(refs), ""
	return st, followStep{set: true, refs: refs}
}
