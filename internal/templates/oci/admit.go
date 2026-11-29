package oci

import (
	"cmp"
	"fmt"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/blakepettersson/feanor/internal/templates"
)

// What a package must be to be served, as pure functions over what the
// registry returned: fetch, load and verifyOne are the shell that fetches
// each piece and asks these before fetching the next.

// admit decides what a fetch does with the verified build t it reached
// through reference r, on a cache hit too, since the same manifest can be
// copied into another repository or a moved tag land on a build already
// cached. A build is cached only when its name is its repository's last
// segment, so a cached build's Origin is a repository named for it; and
// served through r only when, besides, the tag r names is the package's
// version under a trust policy (verifying), as a signature doesn't cover
// the tag. A build refused for its tag alone stays cached, so retrying r
// doesn't verify it again.
func admit(r reference, t *templates.Template, verifying bool) (cache bool, err error) {
	if t.Manifest.Name != r.name {
		// Otherwise a package in one repository could stand in for another
		// template, past the allow-list.
		return false, fmt.Errorf("the package declares template %q, but its repository is named %q; they must match", t.Manifest.Name, r.name)
	}
	switch {
	case !verifying:
	case !r.pinned:
		return true, followedTag(r.ref, t.Manifest.Version, "pin the reference by digest (@sha256:...)")
	case r.listedTag != "":
		// Pinned by the list's own follower, not by whoever wrote the
		// list: the tag they named is held to the same rule. The reference
		// served already looks pinned, so the advice names the list entry.
		return true, followedTag(r.listedTag, t.Manifest.Version, "write the package list's entry pinned by digest (@sha256:...)")
	}
	return true, nil
}

// checkManifest checks a template package's manifest descriptor before its
// manifest is fetched.
func checkManifest(desc ocispec.Descriptor) error {
	if desc.MediaType != ocispec.MediaTypeImageManifest {
		return fmt.Errorf("not an OCI image manifest (media type %q)", desc.MediaType)
	}
	if desc.Size > maxManifestBytes {
		return fmt.Errorf("manifest is %d bytes; the limit is %d", desc.Size, maxManifestBytes)
	}
	return nil
}

// templateLayer is a template package manifest's one layer, to fetch, or
// why m isn't a template package.
func templateLayer(m ocispec.Manifest) (ocispec.Descriptor, error) {
	// oras writes the type to the config media type for pre-1.1 manifests.
	if m.ArtifactType != ArtifactType && m.Config.MediaType != ArtifactType {
		return ocispec.Descriptor{}, fmt.Errorf("not a template package: artifactType is %q, want %q", cmp.Or(m.ArtifactType, m.Config.MediaType), ArtifactType)
	}
	if len(m.Layers) != 1 || m.Layers[0].MediaType != layerMediaType {
		return ocispec.Descriptor{}, fmt.Errorf("a template package has exactly one %s layer", layerMediaType)
	}
	if l := m.Layers[0]; l.Size > maxLayerBytes {
		return ocispec.Descriptor{}, fmt.Errorf("layer is %d bytes; the limit is %d MiB", l.Size, maxLayerBytes>>20)
	}
	return m.Layers[0], nil
}

// checkReferrer checks a referrer's descriptor before its manifest is
// fetched.
func checkReferrer(desc ocispec.Descriptor) error {
	if desc.Size > maxManifestBytes {
		return fmt.Errorf("referrer manifest is %d bytes", desc.Size)
	}
	return nil
}

// bundleLayer is a signature referrer's one Sigstore bundle layer, to fetch,
// or why m isn't one.
func bundleLayer(m ocispec.Manifest) (ocispec.Descriptor, error) {
	if len(m.Layers) != 1 || m.Layers[0].MediaType != bundleArtifactType {
		return ocispec.Descriptor{}, fmt.Errorf("want one %s layer", bundleArtifactType)
	}
	if l := m.Layers[0]; l.Size > maxBundleBytes {
		return ocispec.Descriptor{}, fmt.Errorf("bundle is %d bytes; the limit is %d", l.Size, maxBundleBytes)
	}
	return m.Layers[0], nil
}
