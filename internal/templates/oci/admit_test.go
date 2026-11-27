package oci

import (
	"strings"
	"testing"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/blakepettersson/feanor/internal/templates"
)

func TestAdmit(t *testing.T) {
	svc := &templates.Template{Manifest: &templates.Manifest{Name: "svc", Version: "1.1.0"}}
	tag := func(raw string) reference {
		t.Helper()
		r := parseRef(raw)
		if r.parseErr != nil {
			t.Fatal(r.parseErr)
		}
		return r
	}
	pinned := tag(repo + "@sha256:" + strings.Repeat("a", 64))
	for _, tc := range []struct {
		name      string
		r         reference
		verifying bool
		cache     bool
		wantErr   string
	}{
		{"its version's tag, verified", tag(repo + ":1.1.0"), true, true, ""},
		{"another version's tag, verified: cached, not served", tag(repo + ":1.0.0"), true, true, `tag "1.0.0" names a package of version "1.1.0"`},
		{"a tag that isn't a version, verified", tag(repo + ":stable"), true, true, `tag "stable" isn't a version`},
		{"pinned, verified", pinned, true, true, ""},
		{"any tag, unsigned allowed", tag(repo + ":stable"), false, true, ""},
		{"another repository's name: neither", tag("registry.test/acme/impostor:1.1.0"), false, false, `declares template "svc", but its repository is named "impostor"`},
		{"another repository's name, pinned and verified", tag("registry.test/acme/impostor@sha256:" + strings.Repeat("a", 64)), true, false, "they must match"},
	} {
		cache, err := admit(tc.r, svc, tc.verifying)
		if cache != tc.cache || (err == nil) != (tc.wantErr == "") || err != nil && !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("%s: cache %v, err %v; want cache %v, err containing %q", tc.name, cache, err, tc.cache, tc.wantErr)
		}
	}
}

func TestManifestShapes(t *testing.T) {
	layer := func(mediaType string, size int64) ocispec.Descriptor {
		return ocispec.Descriptor{MediaType: mediaType, Size: size}
	}
	good := layer(layerMediaType, 100)

	if err := checkManifest(ocispec.Descriptor{MediaType: ocispec.MediaTypeImageManifest, Size: maxManifestBytes}); err != nil {
		t.Errorf("a manifest at the limit: %v", err)
	}
	for _, d := range []ocispec.Descriptor{
		{MediaType: ocispec.MediaTypeImageIndex, Size: 10},
		{MediaType: ocispec.MediaTypeImageManifest, Size: maxManifestBytes + 1},
	} {
		if err := checkManifest(d); err == nil {
			t.Errorf("checkManifest accepted %+v", d)
		}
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
		got, err := templateLayer(tc.m)
		switch {
		case tc.wantErr == "" && (err != nil || got.Size != good.Size):
			t.Errorf("%s: %+v, %v", tc.name, got, err)
		case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
			t.Errorf("%s: %v, want %q", tc.name, err, tc.wantErr)
		}
	}

	if err := checkReferrer(ocispec.Descriptor{Size: maxManifestBytes + 1}); err == nil {
		t.Error("checkReferrer accepted an oversized referrer")
	}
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
		if _, err := bundleLayer(tc.m); (err == nil) != tc.ok {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}
