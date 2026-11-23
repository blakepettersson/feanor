package oci

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/content/file"
	"oras.land/oras-go/v2/content/memory"

	"github.com/blakepettersson/feanor/internal/templates"
)

const repo = "registry.test/acme/svc"

// registryFake hands out one in-memory store per repository.
type registryFake struct {
	mu    sync.Mutex
	repos map[string]*memory.Store
	down  bool // every open fails, as if the registry were unreachable
	opens int
}

func (r *registryFake) open(repository string) (oras.Target, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.opens++
	if r.down {
		return nil, errors.New("registry unreachable")
	}
	if r.repos == nil {
		r.repos = map[string]*memory.Store{}
	}
	s := r.repos[repository]
	if s == nil {
		s = memory.New()
		r.repos[repository] = s
	}
	return s, nil
}

// push pushes a build of name to repository, tagged tag and also by its own
// digest, the way a registry resolves both.
func (r *registryFake) push(t *testing.T, repository string, fsys fstest.MapFS, tag string) ocispec.Descriptor {
	t.Helper()
	tpl, err := templates.Load(fsys)
	if err != nil {
		t.Fatal(err)
	}
	target, _ := r.open(repository)
	desc, err := Push(t.Context(), tpl, target, tag)
	if err != nil {
		t.Fatal(err)
	}
	if err := target.Tag(t.Context(), desc, desc.Digest.String()); err != nil {
		t.Fatal(err)
	}
	return desc
}

func templateFS(version, readme string) fstest.MapFS {
	return fstest.MapFS{
		"feanor.yaml":           {Data: []byte("name: svc\nversion: " + version + "\nrepo:\n  name: \"{{ .name }}\"\ninputs:\n  - name: name\n    type: string\n    required: true\n")},
		"files/README.md.tmpl":  {Data: []byte(readme)},
		"files/scripts/run.sh":  {Data: []byte("#!/bin/sh\n"), Mode: 0o755},
		"files/.github/x/y.yml": {Data: []byte("on: push\n")},
	}
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }
func newClock() *clock                   { return &clock{t: time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC)} }
func mustNew(t *testing.T, o Options) *Source {
	t.Helper()
	o.AllowUnsigned = true
	s, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestPushThenLoadKeepsContentDigest(t *testing.T) {
	reg := &registryFake{}
	fsys := templateFS("1.0.0", "# {{ .name }}\n")
	want, err := templates.Load(fsys)
	if err != nil {
		t.Fatal(err)
	}
	desc := reg.push(t, repo, fsys, "1.0.0")
	src := mustNew(t, Options{Refs: []string{repo + ":1.0.0"}, Open: reg.open})
	got, err := src.Get(t.Context(), "svc")
	if err != nil {
		t.Fatal(err)
	}
	// Unsigned mode: where it came from, but no signer.
	if want := (templates.Origin{Repository: repo, ManifestDigest: desc.Digest.String()}); got.Origin != want {
		t.Errorf("Origin = %+v, want %+v", got.Origin, want)
	}
	// Same digest means same paths, contents and executable bits.
	if got.Digest != want.Digest || got.Ref() != "svc@1.0.0" {
		t.Errorf("got %s %s, want %s %s", got.Ref(), got.Digest, want.Ref(), want.Digest)
	}
}

// The oras CLI packs a directory with oras-go's file store; a package pushed
// that way must load like one from Push.
func TestLoadsWhatOrasPushProduces(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "svc")
	fsys := templateFS("1.0.0", "hi\n")
	for p, f := range fsys {
		full := filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, f.Data, cmpMode(f.Mode)); err != nil {
			t.Fatal(err)
		}
	}
	want, err := templates.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}

	fstore, err := file.New(filepath.Dir(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fstore.Close() }()
	layer, err := fstore.Add(ctx, "svc", "", dir)
	if err != nil {
		t.Fatal(err)
	}
	man, err := oras.PackManifest(ctx, fstore, oras.PackManifestVersion1_1, ArtifactType, oras.PackManifestOptions{Layers: []ocispec.Descriptor{layer}})
	if err != nil {
		t.Fatal(err)
	}
	reg := &registryFake{}
	target, _ := reg.open(repo)
	if err := fstore.Tag(ctx, man, "1.0.0"); err != nil {
		t.Fatal(err)
	}
	if _, err := oras.Copy(ctx, fstore, "1.0.0", target, "1.0.0", oras.DefaultCopyOptions); err != nil {
		t.Fatal(err)
	}

	src := mustNew(t, Options{Refs: []string{repo + ":1.0.0"}, Open: reg.open})
	got, err := src.Get(ctx, "svc@1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if got.Digest != want.Digest {
		t.Errorf("digest %s, want %s (as loaded from the directory)", got.Digest, want.Digest)
	}
}

func cmpMode(m os.FileMode) os.FileMode {
	if m == 0 {
		return 0o644
	}
	return m
}

func TestTagMovesAfterResolveInterval(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	reg.push(t, repo, templateFS("1.0.0", "old\n"), "1.0")
	src := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open, Now: clk.now, ResolveInterval: time.Minute})
	ctx := t.Context()
	old, err := src.Get(ctx, "svc")
	if err != nil {
		t.Fatal(err)
	}

	reg.push(t, repo, templateFS("1.0.1", "new\n"), "1.0")
	if got, _ := src.Get(ctx, "svc"); got != old {
		t.Fatalf("re-resolved before the interval: got %v", got)
	}
	clk.advance(time.Minute)
	cur, err := src.Get(ctx, "svc")
	if err != nil || cur.Manifest.Version != "1.0.1" {
		t.Fatalf("after the interval: got %v, %v; want 1.0.1", cur, err)
	}
	// The old build is still served by digest (create after a preview), but
	// not by name or version.
	if got, err := src.Get(ctx, "svc@"+old.Digest); err != nil || got != old {
		t.Errorf("by old digest: %v, %v", got, err)
	}
	if _, err := src.Get(ctx, "svc@1.0.0"); !errors.Is(err, templates.ErrTemplateNotFound) {
		t.Errorf("by old version: want not found, got %v", err)
	}
	list, err := src.List(ctx)
	if err != nil || len(list) != 1 || list[0] != cur {
		t.Errorf("List = %v, %v; want only the current build", list, err)
	}
}

func TestPinnedRefNeverReresolves(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	desc := reg.push(t, repo, templateFS("1.0.0", "old\n"), "1.0")
	src := mustNew(t, Options{Refs: []string{repo + ":1.0@" + desc.Digest.String()}, Open: reg.open, Now: clk.now})
	if _, err := src.Get(t.Context(), "svc"); err != nil {
		t.Fatal(err)
	}
	reg.push(t, repo, templateFS("2.0.0", "new\n"), "1.0")
	before := reg.opens
	clk.advance(24 * time.Hour)
	got, err := src.Get(t.Context(), "svc")
	if err != nil || got.Manifest.Version != "1.0.0" {
		t.Errorf("got %v, %v; want the pinned 1.0.0", got, err)
	}
	if reg.opens != before {
		t.Errorf("a cached pinned build went back to the registry %d times", reg.opens-before)
	}
}

func TestServesLastGoodBuildWhileRegistryIsDown(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	reg.push(t, repo, templateFS("1.0.0", "x\n"), "1.0.0")
	src := mustNew(t, Options{Refs: []string{repo + ":1.0.0"}, Open: reg.open, Now: clk.now, ResolveInterval: time.Minute})
	if _, err := src.Get(t.Context(), "svc"); err != nil {
		t.Fatal(err)
	}
	reg.down = true
	clk.advance(time.Hour)
	if got, err := src.Get(t.Context(), "svc"); err != nil || got.Ref() != "svc@1.0.0" {
		t.Errorf("got %v, %v; want the cached build", got, err)
	}
}

func TestBrokenRefIsSkippedAndExplained(t *testing.T) {
	reg := &registryFake{}
	reg.push(t, repo, templateFS("1.0.0", "x\n"), "1.0.0")
	reg.push(t, "registry.test/acme/impostor", templateFS("9.0.0", "x\n"), "1")
	src := mustNew(t, Options{Refs: []string{
		repo + ":1.0.0",
		"registry.test/acme/missing:1",
		"registry.test/acme/impostor:1",
	}, Open: reg.open})
	list, err := src.List(t.Context())
	if err != nil || len(list) != 1 || list[0].Ref() != "svc@1.0.0" {
		t.Fatalf("List = %v, %v; want only svc@1.0.0", list, err)
	}
	_, err = src.Get(t.Context(), "missing")
	for _, want := range []string{"registry.test/acme/missing:1", "not found", `declares template "svc"`, `named "impostor"`} {
		if !errors.Is(err, templates.ErrTemplateNotFound) || !strings.Contains(err.Error(), want) {
			t.Errorf("Get error %v does not mention %q", err, want)
		}
	}
}

func TestRejectsWhatIsNotATemplatePackage(t *testing.T) {
	ctx := t.Context()
	p, err := pack(mustLoad(t, templateFS("1.0.0", "x\n")))
	if err != nil {
		t.Fatal(err)
	}
	gz := p.gz
	goodLayer := content.NewDescriptorFromBytes(layerMediaType, gz)
	for _, tc := range []struct {
		name         string
		artifactType string
		layers       func(*testing.T, oras.Target) []ocispec.Descriptor
		want         string
	}{
		{"wrong artifact type", "application/vnd.example.other", func(*testing.T, oras.Target) []ocispec.Descriptor { return []ocispec.Descriptor{goodLayer} }, "not a template package"},
		{"two layers", ArtifactType, func(*testing.T, oras.Target) []ocispec.Descriptor { return []ocispec.Descriptor{goodLayer, goodLayer} }, "exactly one"},
		{"uncompressed layer", ArtifactType, func(t *testing.T, target oras.Target) []ocispec.Descriptor {
			t.Helper()
			d := content.NewDescriptorFromBytes(ocispec.MediaTypeImageLayer, []byte("tar"))
			if err := target.Push(ctx, d, bytes.NewReader([]byte("tar"))); err != nil {
				t.Fatal(err)
			}
			return []ocispec.Descriptor{d}
		}, "exactly one"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := &registryFake{}
			target, _ := reg.open(repo)
			if err := target.Push(ctx, goodLayer, bytes.NewReader(gz)); err != nil {
				t.Fatal(err)
			}
			man, err := oras.PackManifest(ctx, target, oras.PackManifestVersion1_1, tc.artifactType, oras.PackManifestOptions{Layers: tc.layers(t, target)})
			if err != nil {
				t.Fatal(err)
			}
			if err := target.Tag(ctx, man, "1"); err != nil {
				t.Fatal(err)
			}
			src := mustNew(t, Options{Refs: []string{repo + ":1"}, Open: reg.open})
			if _, err := src.List(ctx); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("want error mentioning %q, got %v", tc.want, err)
			}
		})
	}
}

func mustLoad(t *testing.T, fsys fstest.MapFS) *templates.Template {
	t.Helper()
	tpl, err := templates.Load(fsys)
	if err != nil {
		t.Fatal(err)
	}
	return tpl
}

// layerOf gzips a tar written by write, which may leave it truncated.
func layerOf(t *testing.T, write func(*tar.Writer)) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	write(tw)
	_ = tw.Flush()
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func file1(tw *tar.Writer, name string, body string) {
	_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o644, Size: int64(len(body))})
	_, _ = tw.Write([]byte(body))
}

func TestUnpackRejects(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write func(*tar.Writer)
		want  string
	}{
		{"symlink", func(tw *tar.Writer) {
			_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeSymlink, Name: "svc/files/l", Linkname: "/etc/passwd"})
		}, "only regular files"},
		{"hardlink", func(tw *tar.Writer) {
			_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeLink, Name: "svc/files/l", Linkname: "svc/feanor.yaml"})
		}, "only regular files"},
		{"device", func(tw *tar.Writer) {
			_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeChar, Name: "svc/files/d"})
		}, "only regular files"},
		{"parent traversal", func(tw *tar.Writer) { file1(tw, "svc/../../etc/x", "x") }, "not a clean relative path"},
		{"absolute", func(tw *tar.Writer) { file1(tw, "/etc/x", "x") }, "outside the package"},
		{"outside the prefix", func(tw *tar.Writer) { file1(tw, "other/feanor.yaml", "x") }, "outside the package"},
		{"duplicate", func(tw *tar.Writer) { file1(tw, "svc/a", "1"); file1(tw, "svc/a", "2") }, "appears twice"},
		{"too large", func(tw *tar.Writer) {
			_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "svc/big", Mode: 0o644, Size: maxUnpackedBytes + 1})
		}, "more than 64 MiB"},
		{"too many files", func(tw *tar.Writer) {
			for i := range maxFiles + 1 {
				file1(tw, fmt.Sprintf("svc/f%d", i), "")
			}
		}, "more than 10000 entries"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := unpack(bytes.NewReader(layerOf(t, tc.write)), "svc")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("want error mentioning %q, got %v", tc.want, err)
			}
		})
	}
}

func TestNewRequiresAllowUnsigned(t *testing.T) {
	if _, err := New(Options{Refs: []string{repo + ":1"}, Open: (&registryFake{}).open}); err == nil || !strings.Contains(err.Error(), "unsigned") {
		t.Errorf("want an error about unsigned packages, got %v", err)
	}
}

func TestNewRejectsRefsWithoutTagOrDigest(t *testing.T) {
	_, err := New(Options{Refs: []string{repo, "not a ref"}, AllowUnsigned: true, Open: (&registryFake{}).open})
	for _, want := range []string{"add a tag or digest", `"not a ref"`} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want error mentioning %q, got %v", want, err)
		}
	}
}

func TestEvictionKeepsCurrentBuilds(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	src := mustNew(t, Options{Refs: []string{repo + ":1"}, Open: reg.open, Now: clk.now, ResolveInterval: time.Second})
	var first, last *templates.Template
	for i := range maxCachedBuilds + 5 {
		reg.push(t, repo, templateFS(fmt.Sprintf("1.0.%d", i), "x\n"), "1")
		clk.advance(time.Second)
		var err error
		if last, err = src.Get(t.Context(), "svc"); err != nil {
			t.Fatal(err)
		}
		if first == nil {
			first = last
		}
	}
	if n := len(src.builds); n != maxCachedBuilds {
		t.Errorf("cache holds %d builds, want %d", n, maxCachedBuilds)
	}
	if got, err := src.Get(t.Context(), "svc@"+last.Digest); err != nil || got != last {
		t.Errorf("current build evicted: %v, %v", got, err)
	}
	if _, err := src.Get(t.Context(), "svc@"+first.Digest); !errors.Is(err, templates.ErrTemplateNotFound) {
		t.Errorf("least recently used build should be evicted, got %v", err)
	}
}

func TestIsLoopback(t *testing.T) {
	for host, want := range map[string]bool{
		"localhost:5000": true, "127.0.0.1:5000": true, "[::1]:5000": true, "127.0.0.1": true,
		"ghcr.io": false, "10.0.0.1:5000": false, "localhost.example.com": false,
	} {
		if got := isLoopback(host); got != want {
			t.Errorf("isLoopback(%q) = %v, want %v", host, got, want)
		}
	}
}

// A manifest already cached under one repository, copied byte for byte into
// another, must still fail the name check there.
func TestCachedBuildStillChecksRepositoryName(t *testing.T) {
	reg := &registryFake{}
	desc := reg.push(t, repo, templateFS("1.0.0", "x\n"), "1.0.0")
	from, _ := reg.open(repo)
	impostor := "registry.test/acme/impostor"
	to, _ := reg.open(impostor)
	if _, err := oras.Copy(t.Context(), from, desc.Digest.String(), to, "1", oras.DefaultCopyOptions); err != nil {
		t.Fatal(err)
	}
	src := mustNew(t, Options{Refs: []string{repo + ":1.0.0", impostor + ":1"}, Open: reg.open})
	list, err := src.List(t.Context())
	if err != nil || len(list) != 1 {
		t.Errorf("List = %v, %v; want only svc from %s", list, err, repo)
	}
}

// A cancelled caller must not fail the fetch, since its failure would be
// cached for errorRetry and seen by every other caller.
func TestCancelledCallerDoesNotFailFetch(t *testing.T) {
	reg := &registryFake{}
	reg.push(t, repo, templateFS("1.0.0", "x\n"), "1.0.0")
	// The in-memory store ignores ctx; a real registry client does not.
	open := func(repository string) (oras.Target, error) {
		target, err := reg.open(repository)
		return ctxTarget{target}, err
	}
	src := mustNew(t, Options{Refs: []string{repo + ":1.0.0"}, Open: open})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := src.Get(ctx, "svc"); err != nil {
		t.Errorf("Get with a cancelled context: %v", err)
	}
}

type ctxTarget struct{ oras.Target }

func (c ctxTarget) Resolve(ctx context.Context, ref string) (ocispec.Descriptor, error) {
	if err := ctx.Err(); err != nil {
		return ocispec.Descriptor{}, err
	}
	return c.Target.Resolve(ctx, ref)
}

// Create looks templates up by digest; a cached build answers without the
// registry, even when a tag is due to be re-resolved and the registry is down.
func TestGetByDigestUsesCacheWithoutRegistry(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	reg.push(t, repo, templateFS("1.0.0", "x\n"), "1.0.0")
	src := mustNew(t, Options{Refs: []string{repo + ":1.0.0"}, Open: reg.open, Now: clk.now, ResolveInterval: time.Minute})
	cur, err := src.Get(t.Context(), "svc")
	if err != nil {
		t.Fatal(err)
	}
	reg.down = true
	clk.advance(time.Hour)
	before := reg.opens
	if got, err := src.Get(t.Context(), "svc@"+cur.Digest); err != nil || got != cur {
		t.Errorf("by digest: %v, %v", got, err)
	}
	if reg.opens != before {
		t.Errorf("a cached digest went to the registry %d times", reg.opens-before)
	}
	if _, err := src.Get(t.Context(), "svc@sha256:"+strings.Repeat("0", 64)); !errors.Is(err, templates.ErrTemplateNotFound) {
		t.Errorf("unknown digest: want not found, got %v", err)
	}
}

func TestNewRejectsNegativeInterval(t *testing.T) {
	_, err := New(Options{Refs: []string{repo + ":1"}, AllowUnsigned: true, ResolveInterval: -time.Second, Open: (&registryFake{}).open})
	if err == nil || !strings.Contains(err.Error(), "negative") {
		t.Errorf("err = %v, want a negative interval error", err)
	}
}

func TestPushRefRejectsBuildMetadataAsTag(t *testing.T) {
	reg := &registryFake{}
	tpl := mustLoad(t, templateFS("1.0.0+build.7", "x\n"))
	if _, err := PushRef(t.Context(), tpl, repo, reg.open); err == nil || !strings.Contains(err.Error(), "build metadata") {
		t.Errorf("err = %v, want a build metadata error", err)
	}
	if reg.opens != 0 {
		t.Errorf("opened the registry %d times before refusing", reg.opens)
	}
	if _, err := PushRef(t.Context(), tpl, repo+":1.0.0_build.7", reg.open); err != nil {
		t.Errorf("with an explicit tag: %v", err)
	}
}

// A tag and its pinned digest, one ref given twice, or another manifest
// packing the same files, are one template.
func TestRefsToTheSameBuildListOnce(t *testing.T) {
	reg := &registryFake{}
	desc := reg.push(t, repo, templateFS("1.0.0", "x\n"), "1.0.0")
	repacked := repack(t, reg, desc)
	if repacked.Digest == desc.Digest {
		t.Fatal("the repacked manifest has the original digest")
	}
	refs := []string{repo + ":1.0.0", repo + "@" + desc.Digest.String(), repo + ":1.0.0", repo + "@" + repacked.Digest.String()}
	src := mustNew(t, Options{Refs: refs, Open: reg.open})
	list, err := src.List(t.Context())
	if err != nil || len(list) != 1 {
		t.Errorf("List = %v, %v; want one template", list, err)
	}
}

// repack pushes a second manifest for desc's layer with another creation
// time, as pushing the same files again does, and tags it by its digest.
func repack(t *testing.T, reg *registryFake, desc ocispec.Descriptor) ocispec.Descriptor {
	t.Helper()
	target, err := reg.open(repo)
	if err != nil {
		t.Fatal(err)
	}
	b, err := content.FetchAll(t.Context(), target, desc)
	if err != nil {
		t.Fatal(err)
	}
	var m ocispec.Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	m.Annotations[ocispec.AnnotationCreated] = "2000-01-01T00:00:00Z"
	man, err := oras.PackManifest(t.Context(), target, oras.PackManifestVersion1_1, ArtifactType, oras.PackManifestOptions{Layers: m.Layers, ManifestAnnotations: m.Annotations})
	if err != nil {
		t.Fatal(err)
	}
	if err := target.Tag(t.Context(), man, man.Digest.String()); err != nil {
		t.Fatal(err)
	}
	return man
}

// A digest lookup of a cached build must not wait behind a refresh that is
// stuck on the registry for another reference.
func TestGetByDigestDoesNotWaitOnARefresh(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	reg.push(t, repo, templateFS("1.0.0", "x\n"), "1.0.0")
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	var blocking bool
	open := func(repository string) (oras.Target, error) {
		if blocking {
			entered <- struct{}{}
			<-release
		}
		return reg.open(repository)
	}
	src := mustNew(t, Options{Refs: []string{repo + ":1.0.0"}, Open: open, Now: clk.now, ResolveInterval: time.Minute})
	cur, err := src.Get(t.Context(), "svc")
	if err != nil {
		t.Fatal(err)
	}
	blocking = true
	clk.advance(time.Hour)
	done := make(chan struct{})
	go func() { defer close(done); _, _ = src.List(context.Background()) }()
	<-entered // the refresh is now inside a registry call
	defer func() { close(release); <-done }()

	got := make(chan error, 1)
	go func() {
		t, err := src.Get(context.Background(), "svc@"+cur.Digest)
		if err == nil && t != cur {
			err = fmt.Errorf("got %s", t.Ref())
		}
		got <- err
	}()
	select {
	case err := <-got:
		if err != nil {
			t.Errorf("by digest: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Get by digest waited on the registry call of a refresh")
	}
}
