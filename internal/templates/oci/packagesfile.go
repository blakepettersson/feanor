package oci

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"
)

// DefaultPackagesPoll is how often a packages file is checked for changes.
// Polling rather than file notifications: a mounted ConfigMap changes by
// swapping a symlink, which notifications on the file itself miss, and the
// kubelet takes up to a minute to propagate it anyway.
const DefaultPackagesPoll = 10 * time.Second

// ReadPackages reads and parses the packages file at path, returning its
// bytes too, so FollowPackages can tell when it changes.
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

// FollowPackages checks the packages file at path every interval until ctx
// ends, and calls set with its references whenever its contents differ from
// last (what was read before). What each check means is follow.next; this
// is the shell that reads, logs and sets.
func FollowPackages(ctx context.Context, path string, last []byte, every time.Duration, set func([]string) error) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	st := follow{path: path, last: last}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		b, err := readBounded(path)
		var step followStep
		st, step = st.next(b, err)
		switch {
		case step.recovered:
			slog.Info("packages file is back as it was", "path", path)
		case step.problem != nil:
			slog.Error("packages file unusable; still serving the packages it listed before", "path", path, "err", step.problem)
		case step.set:
			slog.Info("packages file changed", "path", path, "packages", len(step.refs))
			if err := set(step.refs); err != nil {
				slog.Warn("packages file has unusable references", "path", path, "err", err)
			}
		}
	}
}

// follow is what FollowPackages remembers between checks: the contents last
// set, and the problem last logged, so it isn't repeated each tick.
type follow struct {
	path    string
	last    []byte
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
	st.last, st.problem = b, ""
	return st, followStep{set: true, refs: refs}
}
