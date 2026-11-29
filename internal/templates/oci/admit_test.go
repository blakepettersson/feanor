package oci

import (
	"strings"
	"testing"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blakepettersson/feanor/internal/templates"
)

func TestAdmit(t *testing.T) {
	svc := &templates.Template{Manifest: &templates.Manifest{Name: "svc", Version: "1.1.0"}}
	tag := func(raw string) reference {
		t.Helper()
		r := parseRef(raw)
		require.NoError(t, r.parseErr)
		return r
	}
	pinned := tag(repo + "@sha256:" + strings.Repeat("a", 64))
	// Pinned by the database list's follower, which names the tag listed.
	listed := func(tagName string) reference {
		r := tag(repo + ":" + tagName + "@sha256:" + strings.Repeat("a", 64))
		r.listedTag = tagName
		return r
	}
	for _, tc := range []struct {
		name      string
		r         reference
		verifying bool
		cache     bool
		wantErr   string
	}{
		{"its version's tag, verified", tag(repo + ":1.1.0"), true, true, ""},
		{"another version's tag, verified: cached, not served", tag(repo + ":1.0.0"), true, true, `tag "1.0.0" names a package of version "1.1.0"; with a trust policy, a version tag must name that version's build (to serve this build anyway, pin the reference by digest`},
		{"a tag that isn't a version, verified", tag(repo + ":stable"), true, true, `tag "stable" isn't a version (such as 1.2.0); with a trust policy, follow the package's version tag or pin the reference by digest`},
		{"pinned, verified", pinned, true, true, ""},
		{"pinned by the list, its version's tag, verified", listed("1.1.0"), true, true, ""},
		{"pinned by the list, another version's tag, verified", listed("1.0.0"), true, true, `tag "1.0.0" names a package of version "1.1.0"; with a trust policy, a version tag must name that version's build (to serve this build anyway, write the package list's entry pinned by digest`},
		{"pinned by the list, a tag that isn't a version, verified", listed("stable"), true, true, `tag "stable" isn't a version (such as 1.2.0); with a trust policy, follow the package's version tag or write the package list's entry pinned by digest`},
		{"pinned by the list, any tag, unsigned allowed", listed("stable"), false, true, ""},
		{"any tag, unsigned allowed", tag(repo + ":stable"), false, true, ""},
		{"another repository's name: neither", tag("registry.test/acme/impostor:1.1.0"), false, false, `declares template "svc", but its repository is named "impostor"`},
		{"another repository's name, pinned and verified", tag("registry.test/acme/impostor@sha256:" + strings.Repeat("a", 64)), true, false, "they must match"},
	} {
		cache, err := admit(tc.r, svc, tc.verifying)
		assert.Equal(t, tc.cache, cache, "%s: cache", tc.name)
		if tc.wantErr == "" {
			assert.NoError(t, err, "%s", tc.name)
		} else {
			assert.ErrorContains(t, err, tc.wantErr, "%s", tc.name)
		}
	}
}

func TestManifestShapes(t *testing.T) {
	layer := func(mediaType string, size int64) ocispec.Descriptor {
		return ocispec.Descriptor{MediaType: mediaType, Size: size}
	}
	good := layer(layerMediaType, 100)

	require.NoError(t, checkManifest(ocispec.Descriptor{MediaType: ocispec.MediaTypeImageManifest, Size: maxManifestBytes}), "a manifest at the limit")
	for _, d := range []ocispec.Descriptor{
		{MediaType: ocispec.MediaTypeImageIndex, Size: 10},
		{MediaType: ocispec.MediaTypeImageManifest, Size: maxManifestBytes + 1},
	} {
		require.Error(t, checkManifest(d), "checkManifest accepted %+v", d)
	}

	for _, tc := range []struct {
		name    string
		m       ocispec.Manifest
		wantErr string
	}{
		{"a template package", ocispec.Manifest{ArtifactType: ArtifactType, Layers: []ocispec.Descriptor{good}}, ""},
		{"pre-1.1, typed by its config", ocispec.Manifest{Config: ocispec.Descriptor{MediaType: ArtifactType}, Layers: []ocispec.Descriptor{good}}, ""},
		{"wrong artifact type", ocispec.Manifest{ArtifactType: "application/vnd.example.other", Layers: []ocispec.Descriptor{good}}, "not a template package"},
		{"two layers", ocispec.Manifest{ArtifactType: ArtifactType, Layers: []ocispec.Descriptor{good, good}}, "exactly one"},
		{"no layers", ocispec.Manifest{ArtifactType: ArtifactType}, "exactly one"},
		{"uncompressed layer", ocispec.Manifest{ArtifactType: ArtifactType, Layers: []ocispec.Descriptor{layer(ocispec.MediaTypeImageLayer, 3)}}, "exactly one"},
		{"layer over the limit", ocispec.Manifest{ArtifactType: ArtifactType, Layers: []ocispec.Descriptor{layer(layerMediaType, maxLayerBytes+1)}}, "the limit is 16 MiB"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := templateLayer(tc.m)
			if tc.wantErr == "" {
				if assert.NoError(t, err) {
					assert.Equal(t, good.Size, got.Size)
				}
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
		})
	}

	require.Error(t, checkReferrer(ocispec.Descriptor{Size: maxManifestBytes + 1}), "checkReferrer accepted an oversized referrer")
	bundle := layer(bundleArtifactType, 2048)
	for _, tc := range []struct {
		name string
		m    ocispec.Manifest
		ok   bool
	}{
		{"a bundle", ocispec.Manifest{Layers: []ocispec.Descriptor{bundle}}, true},
		{"two bundles", ocispec.Manifest{Layers: []ocispec.Descriptor{bundle, bundle}}, false},
		{"another media type", ocispec.Manifest{Layers: []ocispec.Descriptor{good}}, false},
		{"over the limit", ocispec.Manifest{Layers: []ocispec.Descriptor{layer(bundleArtifactType, maxBundleBytes+1)}}, false},
	} {
		_, err := bundleLayer(tc.m)
		if tc.ok {
			assert.NoError(t, err, "%s", tc.name)
		} else {
			assert.Error(t, err, "%s", tc.name)
		}
	}
}
