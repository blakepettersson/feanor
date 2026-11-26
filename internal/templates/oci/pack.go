package oci

import (
	"archive/tar"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"strings"
	"testing/fstest"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/content/memory"
	"oras.land/oras-go/v2/errdef"
	"oras.land/oras-go/v2/registry"

	"github.com/blakepettersson/feanor/internal/templates"
)

// A template package is an OCI 1.1 manifest with this artifactType and one
// gzipped tar layer holding the template directory under a top-level
// directory named in the layer's title annotation. That is what
// `oras push --artifact-type application/vnd.feanor.template.v1 REF NAME/`
// produces, so authors can publish with plain oras as well as Push.
const (
	ArtifactType   = "application/vnd.feanor.template.v1"
	layerMediaType = ocispec.MediaTypeImageLayerGzip

	// Annotation keys oras's file store sets on a pushed directory, and reads
	// back on `oras pull` to unpack it.
	annotationUnpack = "io.deis.oras.content.unpack"
	annotationDigest = "io.deis.oras.content.digest"
)

// Limits on what a package may contain. The bundled templates are a few KiB;
// these leave room for real scaffolds while keeping a hostile package from
// exhausting memory, since a package is unpacked in memory.
const (
	maxManifestBytes = 4 * 1024 * 1024 // oras-go's own default for manifests
	maxLayerBytes    = 16 * 1024 * 1024
	maxUnpackedBytes = 64 * 1024 * 1024
	maxFiles         = 10_000
)

// created is the manifest's creation time. Without it, oras stamps the
// current time, so pushing the same template twice gives two manifest
// digests; a fixed value keeps a push reproducible, like the layer itself.
const created = "1970-01-01T00:00:00Z"

// Push packs t and pushes it to target, tagged tag. Callers validate t first
// (templates.Check), as `feanor templates push` does.
func Push(ctx context.Context, t *templates.Template, target oras.Target, tag string) (ocispec.Descriptor, error) {
	p, err := pack(t)
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	layer := content.NewDescriptorFromBytes(layerMediaType, p.gz)
	layer.Annotations = map[string]string{
		ocispec.AnnotationTitle: t.Manifest.Name,
		annotationUnpack:        "true",
		annotationDigest:        p.tarDigest.String(),
	}
	if err := target.Push(ctx, layer, bytes.NewReader(p.gz)); err != nil && !errors.Is(err, errdef.ErrAlreadyExists) {
		return ocispec.Descriptor{}, fmt.Errorf("push layer: %w", err)
	}
	man, err := oras.PackManifest(ctx, target, oras.PackManifestVersion1_1, ArtifactType, oras.PackManifestOptions{
		Layers: []ocispec.Descriptor{layer},
		ManifestAnnotations: map[string]string{
			ocispec.AnnotationTitle:   t.Manifest.Name,
			ocispec.AnnotationVersion: t.Manifest.Version,
			ocispec.AnnotationCreated: created,
		},
	})
	if err != nil {
		return ocispec.Descriptor{}, fmt.Errorf("push manifest: %w", err)
	}
	if err := target.Tag(ctx, man, tag); err != nil {
		return ocispec.Descriptor{}, fmt.Errorf("tag %s: %w", tag, err)
	}
	return man, nil
}

// packed is a template layer.
type packed struct {
	gz        []byte        // the gzipped tar
	tarDigest digest.Digest // of the uncompressed tar, which oras records for unpacking
}

// pack tars t's files under a directory named after the template, in path
// order with zeroed times and owners, so the same files give the same layer.
func pack(t *templates.Template) (packed, error) {
	var gzBuf bytes.Buffer
	gzw := gzip.NewWriter(&gzBuf)
	tarDigester := digest.Canonical.Digester()
	tw := tar.NewWriter(io.MultiWriter(gzw, tarDigester.Hash()))
	prefix := t.Manifest.Name
	err := fs.WalkDir(t.FS, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := path.Join(prefix, p)
		if d.IsDir() {
			return tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: name + "/", Mode: 0o755})
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		b, err := fs.ReadFile(t.FS, p)
		if err != nil {
			return err
		}
		mode := fileMode(info.Mode().Perm()&0o111 != 0)
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: int64(mode), Size: int64(len(b))}); err != nil {
			return err
		}
		_, err = tw.Write(b)
		return err
	})
	if err == nil {
		err = tw.Close()
	}
	if err == nil {
		err = gzw.Close()
	}
	if err != nil {
		return packed{}, fmt.Errorf("pack %s: %w", t.Ref(), err)
	}
	return packed{gz: gzBuf.Bytes(), tarDigest: tarDigester.Digest()}, nil
}

// fileMode keeps only what the template digest records: executable or not.
func fileMode(executable bool) fs.FileMode {
	if executable {
		return 0o755
	}
	return 0o644
}

// unpack reads a gzipped tar layer into memory. Entries live under prefix
// (the layer's title annotation; "" for none). Only directories and regular
// files are allowed, each path once, and sizes are bounded, so the result is
// exactly the bytes the digest covers and no more than the limits allow.
func unpack(r io.Reader, prefix string) (fstest.MapFS, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("layer is not gzip: %w", err)
	}
	tr := tar.NewReader(gz)
	fsys := fstest.MapFS{}
	var total int64
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read layer: %w", err)
		}
		name := strings.TrimSuffix(h.Name, "/")
		if prefix != "" {
			if name == prefix {
				continue
			}
			rest, ok := strings.CutPrefix(name, prefix+"/")
			if !ok {
				return nil, fmt.Errorf("%s: outside the package's %s/ directory", h.Name, prefix)
			}
			name = rest
		}
		if !fs.ValidPath(name) || name == "." {
			return nil, fmt.Errorf("%s: not a clean relative path", h.Name)
		}
		if _, dup := fsys[name]; dup {
			return nil, fmt.Errorf("%s: appears twice", h.Name)
		}
		if len(fsys) >= maxFiles {
			return nil, fmt.Errorf("more than %d entries", maxFiles)
		}
		switch h.Typeflag {
		case tar.TypeDir:
			fsys[name] = &fstest.MapFile{Mode: fs.ModeDir | 0o755}
		case tar.TypeReg:
			if h.Size < 0 || h.Size > maxUnpackedBytes-total {
				return nil, fmt.Errorf("unpacks to more than %d MiB", maxUnpackedBytes>>20)
			}
			total += h.Size
			b, err := io.ReadAll(io.LimitReader(tr, h.Size))
			if err != nil {
				return nil, fmt.Errorf("read %s: %w", h.Name, err)
			}
			fsys[name] = &fstest.MapFile{Data: b, Mode: fileMode(h.Mode&0o111 != 0)}
		default:
			return nil, fmt.Errorf("%s: only regular files and directories are allowed in templates", h.Name)
		}
	}
	return fsys, nil
}

// Pushed is where PushRef put a package.
type Pushed struct {
	Ref        string // registry/path/name:tag@sha256:…, ready for --template-ref
	Repository string // registry/path/name
	Tag        string
	Digest     string // the manifest digest
}

// PushOptions change how PushRef treats a tag that already exists.
type PushOptions struct {
	// Force moves the template's version tag even when it already names a
	// different build.
	Force bool
}

// PushRef pushes t to raw (registry/path/name, optionally :tag; the tag
// defaults to the template's version). The last path segment must be the
// template's name, as the Source requires when it loads the package.
//
// A released version is never replaced: if the tag is the template's
// version, or the version of the build it names now, and it already names
// a different build, PushRef refuses unless
// opts.Force. Packing is reproducible, so pushing the same template again
// is fine; other tags (dev, latest) move as usual. The check is
// best-effort: registries can't move a tag only if it still names what
// was looked up, so two pushes racing for an unused version can both pass.
func PushRef(ctx context.Context, t *templates.Template, raw string, open Opener, opts PushOptions) (Pushed, error) {
	ref, err := registry.ParseReference(raw)
	if err != nil {
		return Pushed{}, err
	}
	if _, err := ref.Digest(); err == nil {
		return Pushed{}, fmt.Errorf("%s: push to a tag, not a digest", raw)
	}
	if name := path.Base(ref.Repository); name != t.Manifest.Name {
		return Pushed{}, fmt.Errorf("%s: the repository is named %q but the template is %q; they must match", raw, name, t.Manifest.Name)
	}
	if ref.Reference == "" && strings.Contains(t.Manifest.Version, "+") {
		// OCI tags can't contain "+", so semver build metadata can't be a tag.
		return Pushed{}, fmt.Errorf("%s: version %q has build metadata, which can't be an OCI tag; add a tag to the reference, e.g. %s:%s", raw, t.Manifest.Version, raw, strings.ReplaceAll(t.Manifest.Version, "+", "_"))
	}
	tag := cmp.Or(ref.Reference, t.Manifest.Version)
	repository := ref.Registry + "/" + ref.Repository

	// The package is built in memory first: what the tag names now is
	// compared with it before anything is sent, and then it is copied.
	staged := memory.New()
	local, err := Push(ctx, t, staged, tag)
	if err != nil {
		return Pushed{}, err
	}
	target, err := open(repository)
	if err != nil {
		return Pushed{}, err
	}
	// Force skips the lookup too, so a registry that won't answer one (some
	// refuse a lookup in a repository that doesn't exist yet) can't block a
	// push the author has decided on.
	if !opts.Force {
		var current tagged
		switch desc, err := target.Resolve(ctx, tag); {
		case err == nil:
			current.digest = desc.Digest
			if desc.Digest != local.Digest {
				// What version that build is: a tag spelling its own build's
				// version is a release, whatever this template's version is.
				if current.version, err = manifestVersion(ctx, target, desc); err != nil {
					return Pushed{}, fmt.Errorf("read what %s:%s names: %w (PushOptions.Force, feanor templates push --force, pushes without the check)", repository, tag, err)
				}
			}
		case !errors.Is(err, errdef.ErrNotFound):
			return Pushed{}, fmt.Errorf("look up what %s:%s names, to keep a released version from being replaced: %w (PushOptions.Force, feanor templates push --force, pushes without the check)", repository, tag, err)
		}
		if err := checkTagMove(repository, tag, t.Manifest.Version, current, local.Digest); err != nil {
			return Pushed{}, err
		}
	}

	// Copy uploads the manifest under its tag in one request where the
	// registry supports it, rather than by digest and then tagging it, which
	// means reading it back: a registry may not serve a manifest just pushed
	// to a new repository yet (GHCR answered "not found").
	desc, err := oras.Copy(ctx, staged, tag, target, tag, oras.DefaultCopyOptions)
	if err != nil {
		return Pushed{}, fmt.Errorf("push %s:%s: %w", repository, tag, err)
	}
	return Pushed{Ref: repository + ":" + tag + "@" + desc.Digest.String(), Repository: repository, Tag: tag, Digest: desc.Digest.String()}, nil
}

// tagged is what a tag names now: a build, and the version that build
// records (its manifest's version annotation; "" if it has none).
type tagged struct {
	digest  digest.Digest
	version string
}

// manifestVersion reads the version a pushed build records.
func manifestVersion(ctx context.Context, target oras.ReadOnlyTarget, desc ocispec.Descriptor) (string, error) {
	if desc.Size > maxManifestBytes {
		return "", fmt.Errorf("manifest is %d bytes, over the %d allowed", desc.Size, maxManifestBytes)
	}
	b, err := content.FetchAll(ctx, target, desc)
	if err != nil {
		return "", err
	}
	var m ocispec.Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return "", err
	}
	return m.Annotations[ocispec.AnnotationVersion], nil
}

// checkTagMove refuses to point a released version's tag at a different
// build: a version names one build, and the packages files and previews
// that pinned it would otherwise disagree with the tag. A tag is a version's
// when it spells this template's version, or the version of the build it
// names now (so 1.0.1 can't be pushed over 1.0.0 by naming the tag).
// current.digest is "" when the tag is new.
func checkTagMove(repository, tag, version string, current tagged, next digest.Digest) error {
	if current.digest == "" || current.digest == next {
		return nil
	}
	var released, fix string
	switch {
	case spellsVersion(tag, version):
		released, fix = version, "bump version in feanor.yaml and push that"
	case spellsVersion(tag, current.version):
		released, fix = current.version, fmt.Sprintf("push version %s to its own tag (leave the tag out of the reference)", version)
	default:
		return nil // not a version's tag: dev, latest, a CI tag
	}
	return fmt.Errorf("%s:%s already names another build of version %s (%s, not %s); a released version is never replaced, so %s (or, to move the tag anyway, PushOptions.Force: feanor templates push --force)", repository, tag, released, current.digest, next, fix)
}

// spellsVersion reports whether tag is version as a tag: a leading v is
// optional, and build metadata's "+" is spelt "_", since OCI tags can't
// contain "+".
func spellsVersion(tag, version string) bool {
	if version == "" {
		return false
	}
	v, t := strings.TrimPrefix(version, "v"), strings.TrimPrefix(tag, "v")
	return t == v || t == strings.ReplaceAll(v, "+", "_")
}
