package oci

import (
	"archive/tar"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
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
	Ref    string // registry/path/name:tag@sha256:…, ready for --template-ref
	Digest string // the manifest digest
}

// PushRef pushes t to raw (registry/path/name, optionally :tag; the tag
// defaults to the template's version). The last path segment must be the
// template's name, as the Source requires when it loads the package.
func PushRef(ctx context.Context, t *templates.Template, raw string, open Opener) (Pushed, error) {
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
	target, err := open(repository)
	if err != nil {
		return Pushed{}, err
	}
	desc, err := Push(ctx, t, target, tag)
	if err != nil {
		return Pushed{}, err
	}
	return Pushed{Ref: repository + ":" + tag + "@" + desc.Digest.String(), Digest: desc.Digest.String()}, nil
}
