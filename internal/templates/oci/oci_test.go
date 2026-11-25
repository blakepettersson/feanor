package oci

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/content/file"
	"oras.land/oras-go/v2/content/memory"
	"oras.land/oras-go/v2/errdef"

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
func mustNew(t *testing.T, o Options) testSource {
	t.Helper()
	o.AllowUnsigned = true
	s, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	return testSource{s}
}

// testSource runs one refresh before each read, as Run does whenever a
// reference comes due, so a test decides when registry calls happen by
// moving its clock. The embedded Source's own Get and List never refresh.
type testSource struct{ *Source }

func (s testSource) Get(ctx context.Context, ref string) (*templates.Template, error) {
	s.refresh(ctx)
	return s.Source.Get(ctx, ref)
}

func (s testSource) List(ctx context.Context) ([]*templates.Template, error) {
	s.refresh(ctx)
	return s.Source.List(ctx)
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

// Pushing the same template again gives the same manifest digest, so a tag
// can be checked for "same content" by digest; a change gives a new one.
func TestPushIsReproducible(t *testing.T) {
	reg := &registryFake{}
	first := reg.push(t, repo, templateFS("1.0.0", "# {{ .name }}\n"), "1.0.0")
	target, _ := reg.open(repo)
	b, err := content.FetchAll(t.Context(), target, first)
	if err != nil {
		t.Fatal(err)
	}
	var m ocispec.Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if got := m.Annotations[ocispec.AnnotationCreated]; got != created {
		t.Errorf("created = %q, want the fixed %q", got, created)
	}
	if again := reg.push(t, repo, templateFS("1.0.0", "# {{ .name }}\n"), "1.0.0"); again.Digest != first.Digest {
		t.Errorf("second push = %s, want %s", again.Digest, first.Digest)
	}
	if changed := reg.push(t, repo, templateFS("1.0.0", "# {{ .name }}!\n"), "1.0.0"); changed.Digest == first.Digest {
		t.Error("a changed template pushed with the same digest")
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

// Reads never call a registry, so a caller's cancelled context doesn't
// matter once the source has loaded.
func TestReadsDoNotNeedTheCallersContext(t *testing.T) {
	reg := &registryFake{}
	reg.push(t, repo, templateFS("1.0.0", "x\n"), "1.0.0")
	src := mustNew(t, Options{Refs: []string{repo + ":1.0.0"}, Open: reg.open})
	src.refresh(t.Context())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := src.Source.Get(ctx, "svc"); err != nil {
		t.Errorf("Get with a cancelled context: %v", err)
	}
}

// Before the first refresh, a read waits; with a context that ends, it says
// the packages are still loading rather than "not found".
func TestReadsWaitForTheFirstRefresh(t *testing.T) {
	src := mustNew(t, Options{Refs: []string{repo + ":1.0.0"}, Open: (&registryFake{}).open})
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := src.Source.List(ctx); err == nil || !strings.Contains(err.Error(), "still loading") {
		t.Errorf("List before the first refresh: %v", err)
	}
}

// Run stops when its context ends, including in the middle of a fetch.
func TestRunStopsWithItsContext(t *testing.T) {
	reg := &registryFake{}
	reg.push(t, repo, templateFS("1.0.0", "x\n"), "1.0.0")
	open := func(repository string) (oras.Target, error) {
		target, err := reg.open(repository)
		return ctxTarget{target}, err
	}
	src := mustNew(t, Options{Refs: []string{repo + ":1.0.0"}, Open: open})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); src.Run(ctx) }()
	if _, err := src.Source.Get(t.Context(), "svc"); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after its context ended")
	}
}

// SetRefs takes effect at the next refresh: added packages appear, removed
// ones go, and Run is woken rather than waiting for the resolve interval.
func TestSetRefsAddsAndRemoves(t *testing.T) {
	reg := &registryFake{}
	reg.push(t, repo, templateFS("1.0.0", "x\n"), "1.0.0")
	reg.push(t, "registry.test/acme/other", otherFS(), "2.0.0")
	s, err := New(Options{AllowUnsigned: true, Open: reg.open, ResolveInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer func() { cancel(); <-done }()
	go func() { defer close(done); s.Run(ctx) }()

	names := func() []string {
		t.Helper()
		var out []string
		ts, err := s.List(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, tpl := range ts {
			out = append(out, tpl.Ref())
		}
		return out
	}
	waitFor := func(want string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for strings.Join(names(), ",") != want {
			if time.Now().After(deadline) {
				t.Fatalf("templates %v, want %s", names(), want)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	if err := s.SetRefs([]Ref{{Ref: repo + ":1.0.0"}, {Ref: "registry.test/acme/other:2.0.0"}}); err != nil {
		t.Fatal(err)
	}
	waitFor("other@2.0.0,svc@1.0.0")
	if err := s.SetRefs([]Ref{{Ref: "registry.test/acme/other:2.0.0"}}); err != nil {
		t.Fatal(err)
	}
	waitFor("other@2.0.0")
}

func otherFS() fstest.MapFS {
	fsys := templateFS("2.0.0", "o\n")
	fsys["feanor.yaml"] = &fstest.MapFile{Data: []byte(strings.Replace(string(fsys["feanor.yaml"].Data), "name: svc", "name: other", 1))}
	return fsys
}

// A Package resource names the template its package must declare, whatever
// the repository is called.
func TestRefNameOverridesRepository(t *testing.T) {
	reg := &registryFake{}
	reg.push(t, "registry.test/acme/templates", templateFS("1.0.0", "x\n"), "1")
	s, err := New(Options{AllowUnsigned: true, Open: reg.open})
	if err != nil {
		t.Fatal(err)
	}
	src := testSource{s}
	for _, tc := range []struct {
		name, want string // want "" = loads
	}{
		{"svc", ""},
		{"billing", `its Package is named "billing"`},
	} {
		if err := s.SetRefs([]Ref{{Ref: "registry.test/acme/templates:1", Name: tc.name}}); err != nil {
			t.Fatal(err)
		}
		_, err := src.Get(t.Context(), "svc")
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("Package %q: err = %v, want %q", tc.name, err, tc.want)
		}
	}
}

// A reference that doesn't parse is reported by reads, not dropped silently.
func TestSetRefsKeepsBadRefsAsErrors(t *testing.T) {
	s, err := New(Options{AllowUnsigned: true, Open: (&registryFake{}).open})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetRefs([]Ref{{Ref: "registry.test/acme/svc", Name: "svc"}}); err == nil {
		t.Error("SetRefs accepted a reference without a tag or digest")
	}
	_, err = testSource{s}.Get(t.Context(), "svc")
	if err == nil || !strings.Contains(err.Error(), "add a tag or digest") {
		t.Errorf("Get: %v", err)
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
	if got, err := src.Source.Get(t.Context(), "svc@"+cur.Digest); err != nil || got != cur {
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
	if _, err := PushRef(t.Context(), tpl, repo, reg.open, PushOptions{}); err == nil || !strings.Contains(err.Error(), "build metadata") {
		t.Errorf("err = %v, want a build metadata error", err)
	}
	if reg.opens != 0 {
		t.Errorf("opened the registry %d times before refusing", reg.opens)
	}
	if _, err := PushRef(t.Context(), tpl, repo+":1.0.0_build.7", reg.open, PushOptions{}); err != nil {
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
// time, as pushing the same files again with the oras CLI does, and tags it
// by its digest.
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

// Reads never wait on registry calls, even while a refresh is stuck in one.
func TestReadsDoNotWaitOnARefresh(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	reg.push(t, repo, templateFS("1.0.0", "x\n"), "1.0.0")
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	var blocking atomic.Bool
	open := func(repository string) (oras.Target, error) {
		if blocking.Load() {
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
	blocking.Store(true)
	clk.advance(time.Hour)
	done := make(chan struct{})
	go func() { defer close(done); src.refresh(context.Background()) }()
	<-entered // the refresh is now inside a registry call
	defer func() { close(release); <-done }()

	got := make(chan error, 3)
	go func() {
		t, err := src.Source.Get(context.Background(), "svc@"+cur.Digest)
		if err == nil && t != cur {
			err = fmt.Errorf("by digest: got %s", t.Ref())
		}
		got <- err
	}()
	go func() {
		_, err := src.Source.Get(context.Background(), "svc")
		got <- err
	}()
	go func() {
		_, err := src.Source.List(context.Background())
		got <- err
	}()
	for range 3 {
		select {
		case err := <-got:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("a read waited on the registry call of a refresh")
		}
	}
}

// Removing a reference uninstalls its template: a digest from a preview made
// before no longer finds the cached build.
func TestRemovedRefIsNotServedByDigest(t *testing.T) {
	reg := &registryFake{}
	reg.push(t, repo, templateFS("1.0.0", "x\n"), "1.0.0")
	reg.push(t, "registry.test/acme/other", otherFS(), "2.0.0")
	s, err := New(Options{AllowUnsigned: true, Open: reg.open})
	if err != nil {
		t.Fatal(err)
	}
	src := testSource{s}
	if err := s.SetRefs([]Ref{{Ref: repo + ":1.0.0"}, {Ref: "registry.test/acme/other:2.0.0"}}); err != nil {
		t.Fatal(err)
	}
	svc, err := src.Get(t.Context(), "svc")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := src.Get(t.Context(), "svc@"+svc.Digest); err != nil || got != svc {
		t.Fatalf("by digest while configured: %v, %v", got, err)
	}
	if err := s.SetRefs([]Ref{{Ref: "registry.test/acme/other:2.0.0"}}); err != nil {
		t.Fatal(err)
	}
	if got, err := src.Get(t.Context(), "svc@"+svc.Digest); err == nil {
		t.Errorf("by digest after removal: got %s, want an error", got.Ref())
	}
	if _, err := src.Get(t.Context(), "other"); err != nil {
		t.Errorf("the remaining package: %v", err)
	}
}

// A registry that hangs during the first refresh doesn't hold back the
// templates that already loaded: after the ready wait, reads answer with
// those and name the rest as still loading.
func TestSlowFirstRefreshServesWhatLoaded(t *testing.T) {
	reg := &registryFake{}
	reg.push(t, repo, templateFS("1.0.0", "x\n"), "1.0.0")
	reg.push(t, "registry.test/acme/other", otherFS(), "2.0.0")
	release := make(chan struct{})
	open := func(repository string) (oras.Target, error) {
		if repository == "registry.test/acme/other" {
			<-release
		}
		return reg.open(repository)
	}
	s, err := New(Options{AllowUnsigned: true, Open: open, Refs: []string{repo + ":1.0.0", "registry.test/acme/other:2.0.0"}})
	if err != nil {
		t.Fatal(err)
	}
	s.readyWait = 100 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	defer func() { cancel(); close(release); <-done }()
	go func() { defer close(done); s.Run(ctx) }()

	list, err := s.List(t.Context())
	if err != nil || len(list) != 1 || list[0].Ref() != "svc@1.0.0" {
		t.Fatalf("List during a slow first refresh = %v, %v; want svc@1.0.0", list, err)
	}
	if _, err := s.Get(t.Context(), "other"); err == nil || !strings.Contains(err.Error(), "still loading") {
		t.Errorf("Get of the slow package: %v", err)
	}
}

// A source watching Package resources has no refs until the first SetRefs.
// The refresh Run makes before then must not count as loaded, or a slow
// first fetch would let reads answer "no templates" as if that were complete.
func TestRefreshBeforeRefsKnownIsNotReady(t *testing.T) {
	reg := &registryFake{}
	reg.push(t, repo, templateFS("1.0.0", "x\n"), "1.0.0")
	release := make(chan struct{})
	open := func(repository string) (oras.Target, error) {
		<-release
		return reg.open(repository)
	}
	s, err := New(Options{AllowUnsigned: true, Open: open})
	if err != nil {
		t.Fatal(err)
	}
	s.readyWait = 100 * time.Millisecond
	s.refresh(t.Context()) // Run's first pass, before the watch has listed anything
	if err := s.SetRefs([]Ref{{Ref: repo + ":1.0.0"}}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	defer func() { cancel(); close(release); <-done }()
	go func() { defer close(done); s.Run(ctx) }()

	if list, err := s.List(t.Context()); err == nil || !strings.Contains(err.Error(), "still loading") {
		t.Errorf("List while the first fetch hangs = %v, %v; want a still-loading error", list, err)
	}
}

// Promoting a package by copying it to another repository keeps the same
// manifest digest, so the cached build (which keeps its first repository)
// must still serve previews made before the move.
func TestMovedRepositoryStillServesByDigest(t *testing.T) {
	reg := &registryFake{}
	desc := reg.push(t, repo, templateFS("1.0.0", "x\n"), "1.0.0")
	const moved = "registry.test/promoted/svc"
	from, _ := reg.open(repo)
	to, _ := reg.open(moved)
	if _, err := oras.Copy(t.Context(), from, "1.0.0", to, "1.0.0", oras.DefaultCopyOptions); err != nil {
		t.Fatal(err)
	}
	s, err := New(Options{AllowUnsigned: true, Open: reg.open, Refs: []string{repo + ":1.0.0"}})
	if err != nil {
		t.Fatal(err)
	}
	src := testSource{s}
	svc, err := src.Get(t.Context(), "svc")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetRefs([]Ref{{Ref: moved + ":1.0.0"}}); err != nil {
		t.Fatal(err)
	}
	got, err := src.Get(t.Context(), "svc@"+svc.Digest)
	if err != nil {
		t.Fatalf("by digest after the move: %v", err)
	}
	if got.Origin.ManifestDigest != desc.Digest.String() {
		t.Errorf("manifest digest %s, want %s", got.Origin.ManifestDigest, desc.Digest)
	}
}

// Deleting a Package revokes its builds; recreating one of the same name,
// pointing elsewhere, doesn't bring the old builds back for old previews.
func TestRecreatedPackageDoesNotRestoreRevokedBuilds(t *testing.T) {
	reg := &registryFake{}
	reg.push(t, repo, templateFS("1.0.0", "bad\n"), "1.0.0")
	reg.push(t, "registry.test/fixed/svc", templateFS("1.0.1", "good\n"), "1.0.1")
	s, err := New(Options{AllowUnsigned: true, Open: reg.open})
	if err != nil {
		t.Fatal(err)
	}
	src := testSource{s}
	set := func(refs ...Ref) {
		t.Helper()
		if err := s.SetRefs(refs); err != nil {
			t.Fatal(err)
		}
		s.refresh(t.Context())
	}
	set(Ref{Ref: repo + ":1.0.0", Name: "svc"})
	bad, err := src.Source.Get(t.Context(), "svc")
	if err != nil {
		t.Fatal(err)
	}
	set() // the Package is deleted
	set(Ref{Ref: "registry.test/fixed/svc:1.0.1", Name: "svc"})
	if got, err := src.Source.Get(t.Context(), "svc@"+bad.Digest); !errors.Is(err, templates.ErrTemplateNotFound) {
		t.Errorf("revoked build by digest after recreating the Package: %v, %v", got, err)
	}
	if got, err := src.Source.Get(t.Context(), "svc"); err != nil || got.Manifest.Version != "1.0.1" {
		t.Errorf("the recreated Package: %v, %v", got, err)
	}
}

// A Package whose ref is briefly unusable hides its builds but keeps them:
// once the ref is fixed, previews made before still find theirs by digest.
func TestUnparsableRefKeepsCachedBuilds(t *testing.T) {
	reg := &registryFake{}
	reg.push(t, repo, templateFS("1.0.0", "old\n"), "stable")
	s, err := New(Options{AllowUnsigned: true, Open: reg.open})
	if err != nil {
		t.Fatal(err)
	}
	src := testSource{s}
	set := func(refs ...Ref) {
		t.Helper()
		_ = s.SetRefs(refs) // the unparsable ref is reported here, and kept
		s.refresh(t.Context())
	}
	set(Ref{Ref: repo + ":stable", Name: "svc"})
	old, err := src.Source.Get(t.Context(), "svc")
	if err != nil {
		t.Fatal(err)
	}
	set(Ref{Ref: repo, Name: "svc"}) // no tag: doesn't parse
	if got, err := src.Source.Get(t.Context(), "svc@"+old.Digest); err == nil {
		t.Errorf("by digest while the ref is unusable: got %s, want an error", got.Ref())
	}
	reg.push(t, repo, templateFS("1.0.1", "new\n"), "stable")
	set(Ref{Ref: repo + ":stable", Name: "svc"})
	if got, err := src.Source.Get(t.Context(), "svc@"+old.Digest); err != nil || got.Manifest.Version != "1.0.0" {
		t.Errorf("by digest after fixing the ref: %v, %v", got, err)
	}
	if got, err := src.Source.Get(t.Context(), "svc"); err != nil || got.Manifest.Version != "1.0.1" {
		t.Errorf("the fixed ref: %v, %v", got, err)
	}
}

// A Package deleted and recreated between two refreshes is seen only as a
// new ID under the same name; that alone revokes the old installation's
// builds, while the new one's still load.
func TestNewInstallationIDRevokesOldBuilds(t *testing.T) {
	reg := &registryFake{}
	reg.push(t, repo, templateFS("1.0.0", "bad\n"), "1.0.0")
	reg.push(t, "registry.test/fixed/svc", templateFS("1.0.1", "good\n"), "1.0.1")
	s, err := New(Options{AllowUnsigned: true, Open: reg.open})
	if err != nil {
		t.Fatal(err)
	}
	set := func(refs ...Ref) {
		t.Helper()
		if err := s.SetRefs(refs); err != nil {
			t.Fatal(err)
		}
		s.refresh(t.Context())
	}
	set(Ref{Ref: repo + ":1.0.0", Name: "svc", ID: "uid-1"})
	bad, err := s.Get(t.Context(), "svc")
	if err != nil {
		t.Fatal(err)
	}
	set(Ref{Ref: "registry.test/fixed/svc:1.0.1", Name: "svc", ID: "uid-2"}) // no refresh saw it gone
	if got, err := s.Get(t.Context(), "svc@"+bad.Digest); !errors.Is(err, templates.ErrTemplateNotFound) {
		t.Errorf("the old installation's build by digest: %v, %v", got, err)
	}
	good, err := s.Get(t.Context(), "svc")
	if err != nil || good.Manifest.Version != "1.0.1" {
		t.Fatalf("the new installation: %v, %v", good, err)
	}
	if got, err := s.Get(t.Context(), "svc@"+good.Digest); err != nil || got != good {
		t.Errorf("the new installation's build by digest: %v, %v", got, err)
	}
	// Same ID, same ref: nothing is revoked.
	set(Ref{Ref: "registry.test/fixed/svc:1.0.1", Name: "svc", ID: "uid-2"})
	if _, err := s.Get(t.Context(), "svc@"+good.Digest); err != nil {
		t.Errorf("an unchanged installation lost its build: %v", err)
	}
}

// While the new installation is still being fetched, the old one's build is
// no longer served by name either.
func TestNewInstallationHidesOldBuildDuringFetch(t *testing.T) {
	reg := &registryFake{}
	reg.push(t, repo, templateFS("1.0.0", "bad\n"), "1.0.0")
	reg.push(t, "registry.test/fixed/svc", templateFS("1.0.1", "good\n"), "1.0.1")
	var s *Source
	var during []string // what Get "svc" returned while each fetch was under way
	open := func(repository string) (oras.Target, error) {
		got, err := s.Get(t.Context(), "svc")
		switch {
		case err == nil:
			during = append(during, got.Manifest.Version)
		case strings.Contains(err.Error(), "still loading"):
			during = append(during, "still loading")
		default:
			during = append(during, err.Error())
		}
		return reg.open(repository)
	}
	s, err := New(Options{AllowUnsigned: true, Open: open})
	if err != nil {
		t.Fatal(err)
	}
	s.readyWait = time.Millisecond // the first fetch's Get has nothing to wait for
	if err := s.SetRefs([]Ref{{Ref: repo + ":1.0.0", Name: "svc", ID: "uid-1"}}); err != nil {
		t.Fatal(err)
	}
	s.refresh(t.Context())
	during = nil
	if err := s.SetRefs([]Ref{{Ref: "registry.test/fixed/svc:1.0.1", Name: "svc", ID: "uid-2"}}); err != nil {
		t.Fatal(err)
	}
	s.refresh(t.Context())
	if want := []string{"still loading"}; !slices.Equal(during, want) {
		t.Errorf("Get svc during the new installation's fetch = %v, want %v", during, want)
	}
	if got, err := s.Get(t.Context(), "svc"); err != nil || got.Manifest.Version != "1.0.1" {
		t.Errorf("Get svc after the fetch = %v, %v; want the 1.0.1 build", got, err)
	}
}

// A Package that only moves to a new tag (same installation) keeps serving
// its current build while the new one is fetched; promotions don't make the
// template disappear.
func TestRefChangeKeepsServingDuringFetch(t *testing.T) {
	reg := &registryFake{}
	reg.push(t, repo, templateFS("1.0.0", "a\n"), "1.0.0")
	reg.push(t, repo, templateFS("1.1.0", "b\n"), "1.1.0")
	var s *Source
	var during []string
	var fetching atomic.Bool
	open := func(repository string) (oras.Target, error) {
		if fetching.Load() {
			if got, err := s.Get(context.Background(), "svc"); err != nil {
				during = append(during, err.Error())
			} else {
				during = append(during, got.Manifest.Version)
			}
		}
		return reg.open(repository)
	}
	var err error
	if s, err = New(Options{AllowUnsigned: true, Open: open}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRefs([]Ref{{Ref: repo + ":1.0.0", Name: "svc", ID: "uid-1"}}); err != nil {
		t.Fatal(err)
	}
	s.refresh(t.Context())
	if err := s.SetRefs([]Ref{{Ref: repo + ":1.1.0", Name: "svc", ID: "uid-1"}}); err != nil {
		t.Fatal(err)
	}
	fetching.Store(true)
	s.refresh(t.Context())
	fetching.Store(false)
	if !slices.Equal(during, []string{"1.0.0"}) {
		t.Errorf("Get during the new tag's fetch = %v, want [1.0.0]", during)
	}
	if got, err := s.Get(t.Context(), "svc"); err != nil || got.Manifest.Version != "1.1.0" {
		t.Errorf("after the fetch: %v, %v", got, err)
	}
}

// OnPublish reports each reference's state: loading, then the build, then
// the build with the latest error when the registry fails, and a bad ref as
// an error from the start.
func TestOnPublishReportsEachRef(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	reg.push(t, repo, templateFS("1.0.0", "x\n"), "1.0.0")
	var got [][]RefStatus
	s, err := New(Options{AllowUnsigned: true, Open: reg.open, Now: clk.now, ResolveInterval: time.Minute,
		OnPublish: func(st []RefStatus) { got = append(got, st) }})
	if err != nil {
		t.Fatal(err)
	}
	good, bad := Ref{Ref: repo + ":1.0.0", Name: "svc", ID: "u1"}, Ref{Ref: "registry.test/acme/x", Name: "x", ID: "u2"}
	_ = s.SetRefs([]Ref{good, bad})
	s.refresh(t.Context())
	last := got[len(got)-1]
	if len(last) != 2 || last[0].Ref != good || last[0].Template == nil || last[0].Err != nil {
		t.Fatalf("after loading: %+v", last)
	}
	if last[1].Ref != bad || last[1].Template != nil || last[1].Err == nil {
		t.Errorf("bad ref: %+v", last[1])
	}

	reg.down = true
	clk.advance(time.Hour)
	s.refresh(t.Context())
	last = got[len(got)-1]
	if last[0].Template == nil || last[0].Err == nil {
		t.Errorf("registry down: want the last good build and the error, got %+v", last[0])
	}
}

// With several packages, an earlier one's publish in the same refresh must
// not drop a package whose ref just changed: until the new ref's first fetch
// finishes, the installation's previous build is served, and reported as
// pending.
func TestRefChangeAmongOthersKeepsServing(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	reg.push(t, "registry.test/acme/other", otherFS(), "2.0.0")
	reg.push(t, repo, templateFS("1.0.0", "a\n"), "1.0.0")
	reg.push(t, "registry.test/moved/svc", templateFS("1.0.1", "b\n"), "1.0.1")
	var s *Source
	var during []string
	var pending []bool
	open := func(repository string) (oras.Target, error) {
		if repository == "registry.test/moved/svc" {
			if got, err := s.Get(context.Background(), "svc"); err != nil {
				during = append(during, err.Error())
			} else {
				during = append(during, got.Manifest.Version)
			}
		}
		return reg.open(repository)
	}
	var last []RefStatus
	var err error
	s, err = New(Options{AllowUnsigned: true, Open: open, Now: clk.now, ResolveInterval: time.Minute,
		OnPublish: func(st []RefStatus) {
			last = st
			for _, r := range st {
				if r.Ref.Name == "svc" {
					pending = append(pending, r.Pending)
				}
			}
		}})
	if err != nil {
		t.Fatal(err)
	}
	other := Ref{Ref: "registry.test/acme/other:2.0.0", Name: "other", ID: "u-other"}
	_ = s.SetRefs([]Ref{other, {Ref: repo + ":1.0.0", Name: "svc", ID: "u-svc"}})
	s.refresh(t.Context())

	clk.advance(time.Hour) // other is due again, so it's fetched (and published) first
	_ = s.SetRefs([]Ref{other, {Ref: "registry.test/moved/svc:1.0.1", Name: "svc", ID: "u-svc"}})
	pending = nil
	s.refresh(t.Context())
	if !slices.Equal(during, []string{"1.0.0"}) {
		t.Errorf("svc while its new ref was fetched = %v, want [1.0.0]", during)
	}
	if len(pending) < 2 || !pending[0] || pending[len(pending)-1] {
		t.Errorf("svc pending across publishes = %v, want true then false", pending)
	}
	if got, err := s.Get(t.Context(), "svc"); err != nil || got.Manifest.Version != "1.0.1" {
		t.Errorf("after the fetch: %v, %v", got, err)
	}
	for _, r := range last {
		if r.Ref.Name == "svc" && (r.Pending || r.Template == nil || r.Template.Manifest.Version != "1.0.1") {
			t.Errorf("final status for svc: %+v", r)
		}
	}
}

// A promotion whose new ref fails reports the failure, and a later move of
// the ref doesn't fall back to the build from before the failure.
func TestFailedPromotionDropsTheFallback(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	reg.push(t, "registry.test/acme/other", otherFS(), "2.0.0")
	reg.push(t, repo, templateFS("1.0.0", "a\n"), "1.0.0")
	reg.push(t, "registry.test/next/svc", templateFS("1.2.0", "c\n"), "1.2.0")
	var s *Source
	var during []string
	open := func(repository string) (oras.Target, error) {
		if repository == "registry.test/next/svc" {
			if got, err := s.Get(context.Background(), "svc"); err != nil {
				during = append(during, "error")
			} else {
				during = append(during, got.Manifest.Version)
			}
		}
		return reg.open(repository)
	}
	var err error
	if s, err = New(Options{AllowUnsigned: true, Open: open, Now: clk.now, ResolveInterval: time.Minute}); err != nil {
		t.Fatal(err)
	}
	other := Ref{Ref: "registry.test/acme/other:2.0.0", Name: "other", ID: "u-other"}
	set := func(ref string) {
		t.Helper()
		// other comes first and is due each time, so a publish happens
		// before svc's new ref is fetched.
		clk.advance(time.Hour)
		_ = s.SetRefs([]Ref{other, {Ref: ref, Name: "svc", ID: "u"}})
		s.refresh(t.Context())
	}
	set(repo + ":1.0.0")
	set(repo + ":9.9.9") // no such tag: the promotion fails
	if _, err := s.Get(t.Context(), "svc"); err == nil {
		t.Error("a failed promotion still serves the old build")
	}
	set("registry.test/next/svc:1.2.0")
	if !slices.Equal(during, []string{"error"}) {
		t.Errorf("svc while the next ref was fetched = %v, want [error]: no fallback to 1.0.0", during)
	}
}

// A released version names one build: pushing it again with other content
// is refused, the same content is fine, and other tags move.
func TestPushRefKeepsVersionTags(t *testing.T) {
	reg := &registryFake{}
	push := func(fsys fstest.MapFS, ref string, force bool) (Pushed, error) {
		t.Helper()
		return PushRef(t.Context(), mustLoad(t, fsys), ref, reg.open, PushOptions{Force: force})
	}
	first, err := push(templateFS("1.0.0", "# one\n"), repo, false)
	if err != nil {
		t.Fatal(err)
	}
	if first.Ref != repo+":1.0.0@"+first.Digest || first.Repository != repo || first.Tag != "1.0.0" {
		t.Errorf("pushed = %+v", first)
	}
	// The same template again: reproducible, so the same digest, accepted.
	if again, err := push(templateFS("1.0.0", "# one\n"), repo, false); err != nil || again.Digest != first.Digest {
		t.Errorf("same content again: %+v, %v", again, err)
	}
	// Other content under the released version is refused, and the tag
	// still names the first build.
	_, err = push(templateFS("1.0.0", "# two\n"), repo, false)
	if err == nil || !strings.Contains(err.Error(), "a released version is never replaced") || !strings.Contains(err.Error(), first.Digest) {
		t.Errorf("other content, same version: %v", err)
	}
	target, _ := reg.open(repo)
	if desc, err := target.Resolve(t.Context(), "1.0.0"); err != nil || desc.Digest.String() != first.Digest {
		t.Errorf("the refused push moved the tag: %v, %v", desc.Digest, err)
	}
	// A newer version pushed to the released version's tag is refused too.
	if _, err := push(templateFS("1.0.1", "# three\n"), repo+":1.0.0", false); err == nil || !strings.Contains(err.Error(), "another build of version 1.0.0") || !strings.Contains(err.Error(), "push version 1.0.1 to its own tag") {
		t.Errorf("1.0.1 over 1.0.0: %v", err)
	}
	// --force moves it.
	forced, err := push(templateFS("1.0.0", "# two\n"), repo, true)
	if err != nil || forced.Digest == first.Digest {
		t.Errorf("--force: %+v, %v", forced, err)
	}
	// A tag that isn't the version (dev) moves freely.
	for _, readme := range []string{"# a\n", "# b\n"} {
		if _, err := push(templateFS("1.0.0", readme), repo+":dev", false); err != nil {
			t.Errorf("dev tag: %v", err)
		}
	}
	// A registry that can't say what the tag names stops the push, rather
	// than risk moving a released version.
	broken := func(string) (oras.Target, error) { return resolveFails{memory.New()}, nil }
	if _, err := PushRef(t.Context(), mustLoad(t, templateFS("1.0.1", "# c\n")), repo, broken, PushOptions{}); err == nil || !strings.Contains(err.Error(), "look up") || !strings.Contains(err.Error(), "--force") {
		t.Errorf("a failed lookup: %v", err)
	}
	// --force doesn't look, so such a registry can't block it.
	if _, err := PushRef(t.Context(), mustLoad(t, templateFS("1.0.1", "# c\n")), repo, broken, PushOptions{Force: true}); err != nil {
		t.Errorf("--force with a failed lookup: %v", err)
	}
}

// resolveFails is a registry that answers every tag lookup with an error
// other than not found.
type resolveFails struct{ *memory.Store }

func (resolveFails) Resolve(context.Context, string) (ocispec.Descriptor, error) {
	return ocispec.Descriptor{}, errors.New("registry: 500")
}

// A manifest over the cap is refused before it is fetched.
func TestManifestVersionCapsSize(t *testing.T) {
	desc := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageManifest, Digest: digest.FromString("big"), Size: maxManifestBytes + 1}
	if _, err := manifestVersion(t.Context(), memory.New(), desc); err == nil || !strings.Contains(err.Error(), "over the") {
		t.Errorf("err = %v, want the size cap", err)
	}
}

func TestCheckTagMove(t *testing.T) {
	a, b := digest.FromString("a"), digest.FromString("b")
	at := func(d digest.Digest, version string) tagged { return tagged{digest: d, version: version} }
	for _, tc := range []struct {
		tag, version string
		current      tagged
		refused      bool
	}{
		{"1.0.0", "1.0.0", tagged{}, false},                 // a new tag
		{"1.0.0", "1.0.0", at(b, "1.0.0"), false},           // the same build
		{"1.0.0", "1.0.0", at(a, "1.0.0"), true},            // another build of the version
		{"v1.0.0", "1.0.0", at(a, "1.0.0"), true},           // a v prefix is the same version
		{"1.0.0", "v1.0.0", at(a, ""), true},                // even without an annotation
		{"1.0.0", "1.0.1", at(a, "1.0.0"), true},            // 1.0.1 pushed over released 1.0.0
		{"1.0.0", "1.0.1", at(a, ""), false},                // unknown builds are no release of 1.0.0
		{"dev", "1.0.0", at(a, "1.0.0"), false},             // other tags move
		{"dev", "1.0.0", at(a, "dev"), true},                // unless dev was itself a version
		{"1.0", "1.0.0", at(a, "1.0.0"), false},             // another tag, even if close
		{"1.0.0_build.7", "1.0.0+build.7", at(a, ""), true}, // build metadata spelled as a tag
		{"1.0.0_build.8", "1.0.0+build.7", at(a, "1.0.0+build.7"), false},
	} {
		err := checkTagMove(repo, tc.tag, tc.version, tc.current, b)
		if (err != nil) != tc.refused {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}

// laggingRegistry serves a manifest only some time after it is pushed, as
// GHCR did for a new repository: tagging what was just pushed by digest
// reads it back and fails, while pushing it under the tag directly works.
type laggingRegistry struct{ *memory.Store }

func (laggingRegistry) Tag(context.Context, ocispec.Descriptor, string) error {
	return fmt.Errorf("manifest not served yet: %w", errdef.ErrNotFound)
}

func (l laggingRegistry) PushReference(ctx context.Context, expected ocispec.Descriptor, r io.Reader, reference string) error {
	if err := l.Push(ctx, expected, r); err != nil && !errors.Is(err, errdef.ErrAlreadyExists) {
		return err
	}
	return l.Store.Tag(ctx, expected, reference)
}

func TestPushRefPushesUnderTheTag(t *testing.T) {
	store := memory.New()
	open := func(string) (oras.Target, error) { return laggingRegistry{store}, nil }
	pushed, err := PushRef(t.Context(), mustLoad(t, templateFS("1.0.0", "# one\n")), repo, open, PushOptions{})
	if err != nil {
		t.Fatalf("push to a registry that lags: %v", err)
	}
	if desc, err := store.Resolve(t.Context(), "1.0.0"); err != nil || desc.Digest.String() != pushed.Digest {
		t.Errorf("tag 1.0.0 = %v, %v; pushed %s", desc.Digest, err, pushed.Digest)
	}
}
