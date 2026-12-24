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

// ValidVersion reports whether v is a semver version, with or without the
// "v" prefix, as a manifest's version must be.
func ValidVersion(v string) bool { return semver.IsValid(semverOf(v)) }

// CanonicalVersion is v as semver spells it in full ("1.0" and "v1.0.0+build"
// are both "v1.0.0"), so two spellings of one version compare equal as
// strings; "" when v isn't semver.
func CanonicalVersion(v string) string { return semver.Canonical(semverOf(v)) }

// CompareVersions compares two versions as semver: -1, 0 or +1. A version
// that isn't semver compares less than any that is.
func CompareVersions(a, b string) int { return semver.Compare(semverOf(a), semverOf(b)) }

// Template is a loaded, validated template.
type Template struct {
	Manifest *Manifest
	// FS is rooted at the template directory (it contains feanor.yaml and
	// files/); nil for a template listed without its files (Source.List).
	FS fs.FS
	// Digest is a content digest over every file in the template, so a project
	// can record exactly what it was generated from. It depends only on the
	// files, never on the source that served them, so the same files have the
	// same digest wherever they come from.
	Digest string
	// Origin is the registry package the template came from, for audit
	// records; zero for a directory, which has no identity beyond its files.
	Origin Origin
}

// Origin identifies the registry package a template was loaded from.
type Origin struct {
	// Repository is registry/path, the repository the build was served
	// from: the same manifest in another repository is the same build,
	// loaded once, but named for each repository that serves it.
	Repository string
	// ManifestDigest is what a signature covers and what fetches the exact
	// package again, unlike the content digest.
	ManifestDigest string
	// Signer is the identity whose signature was verified; empty when
	// unsigned packages are allowed.
	Signer string
}

// Ref returns "name@version".
func (t *Template) Ref() string { return t.Manifest.Name + "@" + t.Manifest.Version }

// ErrTemplateNotFound is returned when no template matches a ref.
var ErrTemplateNotFound = errors.New("template not found")

// DigestPrefix starts every Template.Digest, and tells a digest ref apart
// from a version ref: semver versions can't contain a colon.
const DigestPrefix = "sha256:"

// Unloaded is a version a source lists but loads only when asked for (see
// oci.Package.Version): its name and version are known, its files not yet.
type Unloaded struct {
	Name, Version string
}

// Source lists and fetches templates: DirSource from a directory, oci.Source
// from OCI registries.
type Source interface {
	// List returns the templates served. A source may list them without
	// their files (FS nil), so render what Get returns.
	List(ctx context.Context) ([]*Template, error)
	// Get resolves "name" (latest, preferring stable releases), "name@version", or "name@sha256:…",
	// which matches only the template whose Digest is exactly that. Create uses
	// the digest form, so it gets the files that were previewed even when a
	// source serves several builds of one version.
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
	return DigestPrefix + hex.EncodeToString(h.Sum(nil)), nil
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
	Sort(out)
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

// Sort orders templates the way Find expects: name ascending, then stable
// before pre-release, then newest first, so a bare name finds the latest
// release. Stable: ties keep their order.
func Sort(ts []*Template) {
	sort.SliceStable(ts, func(i, j int) bool {
		a, b := ts[i].Manifest, ts[j].Manifest
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		va, vb := semverOf(a.Version), semverOf(b.Version)
		if pa, pb := semver.Prerelease(va) != "", semver.Prerelease(vb) != ""; pa != pb {
			return pb
		}
		return CompareVersions(a.Version, b.Version) > 0
	})
}

// matches reports whether t is what the part of a ref after "@" names: a
// digest must be exact, a version is compared as semver ("v1.0.0" = "1.0.0").
func (t *Template) matches(v string) bool {
	if strings.HasPrefix(v, DigestPrefix) {
		return t.Digest == v
	}
	return semver.Compare(semverOf(t.Manifest.Version), semverOf(v)) == 0
}

// Find resolves ref, as Source.Get documents it, among ts, which must be in
// Sort order. loadErrs are the templates the source failed to load.
func Find(ts []*Template, ref string, loadErrs []error) (*Template, error) {
	name, version, _ := strings.Cut(ref, "@")
	var available []string
	for _, t := range ts {
		if t.Manifest.Name != name {
			continue
		}
		if version != "" && !t.matches(version) {
			a := t.Ref()
			// A digest ref missed even if its version is listed; show what each holds.
			if strings.HasPrefix(version, DigestPrefix) {
				a += " (" + t.Digest + ")"
			}
			available = append(available, a)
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

func (s DirSource) Get(ctx context.Context, ref string) (*Template, error) {
	all, loadErrs, err := s.load()
	if err != nil {
		return nil, err
	}
	return Find(all, ref, loadErrs)
}
