package templates

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing/fstest"

	"golang.org/x/mod/semver"
)

// semverOf adds the "v" prefix x/mod/semver requires; manifests may omit it.
func semverOf(v string) string {
	if strings.HasPrefix(v, "v") {
		return v
	}
	return "v" + v
}

// Template is a loaded, validated template.
type Template struct {
	Manifest *Manifest
	// FS is rooted at the template directory (it contains forge.yaml and files/).
	FS fs.FS
	// Digest is a content digest over every file in the template, so a project
	// can record exactly what it was generated from. When templates come from
	// OCI this becomes the artifact's manifest digest.
	Digest string
}

// Ref returns "name@version".
func (t *Template) Ref() string { return t.Manifest.Name + "@" + t.Manifest.Version }

// ErrTemplateNotFound is returned when no template matches a ref.
var ErrTemplateNotFound = errors.New("template not found")

// Source lists and fetches templates. DirSource is the MVP implementation;
// an OCI source (oras-go, cosign verification) is the next one.
type Source interface {
	List(ctx context.Context) ([]*Template, error)
	// Get resolves "name" (latest available) or "name@version".
	Get(ctx context.Context, ref string) (*Template, error)
}

// Load reads and validates a template from fsys.
func Load(fsys fs.FS) (*Template, error) {
	name, err := manifestPath(fsys)
	if err != nil {
		return nil, err
	}
	b, err := fs.ReadFile(fsys, name)
	if err != nil {
		return nil, err
	}
	m, err := ParseManifest(b)
	if err != nil {
		return nil, err
	}
	if fi, err := fs.Stat(fsys, FilesDir); err != nil || !fi.IsDir() {
		return nil, fmt.Errorf("template %s: missing %s/ directory", m.Name, FilesDir)
	}
	for p := range m.Conditions {
		if _, err := fs.Stat(fsys, FilesDir+"/"+p); err != nil {
			return nil, fmt.Errorf("template %s: condition for missing file %q", m.Name, p)
		}
	}
	d, err := digest(fsys)
	if err != nil {
		return nil, err
	}
	return &Template{Manifest: m, FS: fsys, Digest: d}, nil
}

// digest hashes every regular file's path, mode and content in path order.
func digest(fsys fs.FS) (string, error) {
	var paths []string
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&fs.ModeSymlink != 0 {
			// Render follows links but the digest can't pin their targets.
			return fmt.Errorf("%s: symlinks are not allowed in templates", p)
		}
		if d.Type().IsRegular() {
			paths = append(paths, p)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(paths)
	h := sha256.New()
	for _, p := range paths {
		b, err := fs.ReadFile(fsys, p)
		if err != nil {
			return "", err
		}
		exec := "0"
		if fi, err := fs.Stat(fsys, p); err == nil && fi.Mode().Perm()&0o111 != 0 {
			exec = "1"
		}
		_, _ = fmt.Fprintf(h, "%s\x00%s\x00%d\x00", p, exec, len(b))
		h.Write(b)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

// DirSource serves templates from subdirectories of Root, one template per
// directory. It reloads on every call, which keeps local authoring simple.
type DirSource struct {
	Root string
}

func (s DirSource) List(ctx context.Context) ([]*Template, error) {
	out, errs, err := s.load()
	if err != nil {
		return nil, err
	}
	for _, e := range errs {
		slog.Warn("skipping template", "err", e)
	}
	if len(out) == 0 && len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return out, nil
}

// load returns the templates that loaded, sorted, and an error for each
// directory that did not.
func (s DirSource) load() ([]*Template, []error, error) {
	entries, err := os.ReadDir(s.Root)
	if err != nil {
		return nil, nil, err
	}
	var out []*Template
	var errs []error
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(s.Root, e.Name())
		if !HasManifest(dir) {
			continue
		}
		t, err := LoadDir(dir)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", e.Name(), err))
			continue
		}
		out = append(out, t)
	}
	// Name ascending, then stable before pre-release, then newest first, so
	// Get("name") finds the latest release. Stable: ties keep directory order.
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i].Manifest, out[j].Manifest
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		va, vb := semverOf(a.Version), semverOf(b.Version)
		if pa, pb := semver.Prerelease(va) != "", semver.Prerelease(vb) != ""; pa != pb {
			return pb
		}
		return semver.Compare(va, vb) > 0
	})
	return out, errs, nil
}

// LoadDir reads a template directory once, through an os.Root so nothing
// outside dir can be reached, into memory. The digest and every later render
// then see the same bytes, even if the directory changes in between.
func LoadDir(dir string) (*Template, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	rfs := root.FS()
	snap := fstest.MapFS{}
	err = fs.WalkDir(rfs, ".", func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case p == ".":
			return nil
		case d.Type()&fs.ModeSymlink != 0:
			return fmt.Errorf("%s: symlinks are not allowed in templates", p)
		case d.IsDir():
			snap[p] = &fstest.MapFile{Mode: fs.ModeDir | 0o755}
			return nil
		case !d.Type().IsRegular():
			return fmt.Errorf("%s: only regular files are allowed in templates", p)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		b, err := fs.ReadFile(rfs, p)
		if err != nil {
			return err
		}
		snap[p] = &fstest.MapFile{Data: b, Mode: info.Mode()}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return Load(snap)
}

func (s DirSource) Get(ctx context.Context, ref string) (*Template, error) {
	name, version, _ := strings.Cut(ref, "@")
	all, loadErrs, err := s.load()
	if err != nil {
		return nil, err
	}
	var available []string
	for _, t := range all {
		if t.Manifest.Name != name {
			continue
		}
		if version != "" && semver.Compare(semverOf(t.Manifest.Version), semverOf(version)) != 0 {
			available = append(available, t.Ref())
			continue
		}
		return t, nil
	}
	msg := ref
	if len(available) > 0 {
		msg += " (available: " + strings.Join(available, ", ") + ")"
	}
	// A broken template is invisible otherwise; say why it failed to load.
	if len(loadErrs) > 0 {
		msg += "; templates that failed to load: " + errors.Join(loadErrs...).Error()
	}
	return nil, fmt.Errorf("%w: %s", ErrTemplateNotFound, strings.ReplaceAll(msg, "\n", "; "))
}
