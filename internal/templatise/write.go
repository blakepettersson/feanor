package templatise

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
)

// WritePlan writes a planned template to dir, and its sidecar beside it.
// dir must not exist, unless an earlier init wrote it (its sidecar says
// so): a rerun replaces it whole, so hand edits come after the last init.
// The template is built in a temporary directory beside dir and moved into
// place only once complete, so a failed write leaves the previous one (or
// nothing) rather than a partial directory a rerun would refuse.
// This, with Select, is the package's shell.
func WritePlan(dir string, p InitPlan, sc Sidecar) error {
	// Absolute, so the temporary directory goes beside dir, never inside it
	// as it would for ".", and RemoveAll, which refuses ".", can replace it.
	dir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	exists := false
	switch info, err := os.Lstat(dir); {
	case err == nil:
		if !info.IsDir() {
			return fmt.Errorf("%s already exists and is not a directory; pick a new directory", dir)
		}
		if _, err := os.Stat(SidecarPath(dir)); err != nil {
			return fmt.Errorf("%s already exists and no %s says init wrote it; pick a new directory, or remove it yourself", dir, SidecarPath(dir))
		}
		exists = true
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil { //nolint:gosec // G301: a template directory, readable like the source it came from
		return err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(dir), "."+filepath.Base(dir)+".init-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()     // a no-op once it is renamed
	if err := os.Chmod(tmp, 0o755); err != nil { //nolint:gosec // G302: as readable as the source it came from
		return err
	}
	if err := writeFiles(tmp, p.Files); err != nil {
		return err
	}
	b, err := json.MarshalIndent(sc, "", "  ")
	if err != nil {
		return err
	}
	// The sidecar goes first, so a directory init made is always marked.
	if err := os.WriteFile(SidecarPath(dir), append(b, '\n'), 0o644); err != nil { //nolint:gosec // G306: holds the source's input values, as readable as the source
		return err
	}
	if exists {
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
	}
	return os.Rename(tmp, dir)
}

func writeFiles(dir string, files []OutFile) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	for _, f := range files {
		if d := path.Dir(f.Path); d != "." {
			if err := root.MkdirAll(d, 0o755); err != nil {
				return err
			}
		}
		if err := root.WriteFile(f.Path, f.Content, FileMode(f.Executable)); err != nil {
			return err
		}
	}
	return nil
}
