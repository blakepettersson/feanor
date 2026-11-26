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
// last (what was read before). A file that can't be read or doesn't parse is
// logged, once per distinct problem, and the references set last stay in
// place: a bad edit doesn't take every template away.
func FollowPackages(ctx context.Context, path string, last []byte, every time.Duration, set func([]string) error) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	var problem string // the last problem logged, so it isn't repeated each tick
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		b, err := readBounded(path)
		if err == nil && bytes.Equal(b, last) {
			if problem != "" {
				slog.Info("packages file is back as it was", "path", path)
				problem = ""
			}
			continue
		}
		var refs []string
		if err == nil {
			if refs, err = ParsePackages(b); err != nil {
				err = fmt.Errorf("packages file %s: %w", path, err)
			}
		}
		if err != nil {
			if err.Error() != problem {
				slog.Error("packages file unusable; still serving the packages it listed before", "path", path, "err", err)
				problem = err.Error()
			}
			continue
		}
		problem, last = "", b
		slog.Info("packages file changed", "path", path, "packages", len(refs))
		if err := set(refs); err != nil {
			slog.Warn("packages file has unusable references", "path", path, "err", err)
		}
	}
}
