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
	"testing/synctest"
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
	down  bool // every call fails, as if the registry were unreachable
	opens int
}

func (r *registryFake) open(repository string) (oras.Target, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.opens++
	if r.down {
		// Opening succeeds, as remote.NewRepository connects to nothing;
		// the first call fails.
		return downTarget{}, nil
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

// downTarget is a repository on a registry that can't be reached.
type downTarget struct{ oras.Target }

var errUnreachable = errors.New("registry unreachable")

func (downTarget) Resolve(context.Context, string) (ocispec.Descriptor, error) {
	return ocispec.Descriptor{}, errUnreachable
}

func (downTarget) Fetch(context.Context, ocispec.Descriptor) (io.ReadCloser, error) {
	return nil, errUnreachable
}

func (downTarget) Exists(context.Context, ocispec.Descriptor) (bool, error) {
	return false, errUnreachable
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

// A tag is resolved once, when listed: a moved tag changes nothing, however
// long it waits, until the list names the package anew.
func TestTagIsResolvedOnce(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	reg.push(t, repo, templateFS("1.0.0", "old\n"), "1.0")
	src := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open, Now: clk.now})
	ctx := t.Context()
	old, err := src.Get(ctx, "svc")
	if err != nil {
		t.Fatal(err)
	}

	moved := reg.push(t, repo, templateFS("1.0.1", "new\n"), "1.0")
	before := reg.opens
	clk.advance(24 * time.Hour)
	// The same list again, as a packages file re-read unchanged.
	if err := src.SetRefs([]string{repo + ":1.0"}); err != nil {
		t.Fatal(err)
	}
	if got, err := src.Get(ctx, "svc"); err != nil || got != old {
		t.Fatalf("a day after the tag moved: got %v, %v; want the build first resolved", got, err)
	}
	if reg.opens != before {
		t.Errorf("a loaded tag went back to the registry %d times", reg.opens-before)
	}

	// Listed anew, pinned to the moved build.
	if err := src.SetRefs([]string{repo + ":1.0@" + moved.Digest.String()}); err != nil {
		t.Fatal(err)
	}
	cur, err := src.Get(ctx, "svc")
	if err != nil || cur.Manifest.Version != "1.0.1" {
		t.Fatalf("listed anew: got %v, %v; want 1.0.1", cur, err)
	}
	// Get serves only what references point at now, by digest too, so
	// repeated previews can't keep a moved-off build alive.
	if got, err := src.Get(ctx, "svc@"+old.Digest); !errors.Is(err, templates.ErrTemplateNotFound) {
		t.Errorf("by old digest after the move: got %v, %v; want not found", got, err)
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

// A loaded build keeps serving while the registry is down, and a package
// listed meanwhile fails alone.
func TestServesLoadedBuildsWhileRegistryIsDown(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	reg.push(t, repo, templateFS("1.0.0", "x\n"), "1.0.0")
	reg.push(t, "registry.test/acme/other", otherFS(), "2.0.0")
	src := mustNew(t, Options{Refs: []string{repo + ":1.0.0"}, Open: reg.open, Now: clk.now})
	if _, err := src.Get(t.Context(), "svc"); err != nil {
		t.Fatal(err)
	}
	reg.down = true
	if err := src.SetRefs([]string{repo + ":1.0.0", "registry.test/acme/other:2.0.0"}); err != nil {
		t.Fatal(err)
	}
	clk.advance(time.Hour)
	if got, err := src.Get(t.Context(), "svc"); err != nil || got.Ref() != "svc@1.0.0" {
		t.Errorf("got %v, %v; want the loaded build", got, err)
	}
	if _, err := src.Get(t.Context(), "other"); err == nil {
		t.Error("a package listed while the registry is down was served")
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
	goodLayer := content.NewDescriptorFromBytes(layerMediaType, p.gz)
	for _, tc := range []struct {
		name         string
		artifactType string
		layers       func(*testing.T, oras.Target) []ocispec.Descriptor
		want         string
	}{
		// The shapes themselves are TestManifestShapes'; here, that loading
		// asks before fetching the layer.
		{"wrong artifact type", "application/vnd.example.other", func(*testing.T, oras.Target) []ocispec.Descriptor { return []ocispec.Descriptor{goodLayer} }, "not a template package"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := &registryFake{}
			target, err := reg.open(repo)
			if err != nil {
				t.Fatal(err)
			}
			// The layer is never pushed, so a load that fetched it before
			// checking the manifest would fail with "not found" instead.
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
	src := mustNew(t, Options{Open: reg.open, Now: clk.now})
	var first, last *templates.Template
	for i := range maxCachedBuilds + 5 {
		// Each build listed in turn, pinned, as a database revision names it.
		desc := reg.push(t, repo, templateFS(fmt.Sprintf("1.0.%d", i), "x\n"), "1")
		if err := src.SetRefs([]string{repo + ":1@" + desc.Digest.String()}); err != nil {
			t.Fatal(err)
		}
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
	synctest.Test(t, func(t *testing.T) {
		src := mustNew(t, Options{Refs: []string{repo + ":1.0.0"}, Open: (&registryFake{}).open})
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		start := time.Now()
		if _, err := src.Source.List(ctx); err == nil || !strings.Contains(err.Error(), "still loading") {
			t.Errorf("List before the first refresh: %v", err)
		}
		if waited := time.Since(start); waited != 50*time.Millisecond {
			t.Errorf("waited %v; want the context's 50ms", waited)
		}
	})
}

// Run stops when its context ends, including in the middle of a fetch.
func TestRunStopsWithItsContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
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
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("Run did not return after its context ended")
		}
	})
}

// SetRefs takes effect at once: Run is woken, added packages appear and
// removed ones go.
func TestSetRefsAddsAndRemoves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reg := &registryFake{}
		reg.push(t, repo, templateFS("1.0.0", "x\n"), "1.0.0")
		reg.push(t, "registry.test/acme/other", otherFS(), "2.0.0")
		s, err := New(Options{AllowUnsigned: true, Open: reg.open})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go s.Run(ctx)

		names := func() string {
			t.Helper()
			// Once Run has nothing left to do: it waits only on its kick
			// and context, as no loaded package is fetched again.
			synctest.Wait()
			ts, err := s.List(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			var out []string
			for _, tpl := range ts {
				out = append(out, tpl.Ref())
			}
			return strings.Join(out, ",")
		}
		if err := s.SetRefs([]string{repo + ":1.0.0", "registry.test/acme/other:2.0.0"}); err != nil {
			t.Fatal(err)
		}
		if got := names(); got != "other@2.0.0,svc@1.0.0" {
			t.Errorf("after adding: %s", got)
		}
		if err := s.SetRefs([]string{"registry.test/acme/other:2.0.0"}); err != nil {
			t.Fatal(err)
		}
		if got := names(); got != "other@2.0.0" {
			t.Errorf("after removing: %s", got)
		}
	})
}

func otherFS() fstest.MapFS {
	fsys := templateFS("2.0.0", "o\n")
	fsys["feanor.yaml"] = &fstest.MapFile{Data: []byte(strings.Replace(string(fsys["feanor.yaml"].Data), "name: svc", "name: other", 1))}
	return fsys
}

// A reference that doesn't parse is reported by reads, not dropped silently.
func TestSetRefsKeepsBadRefsAsErrors(t *testing.T) {
	s, err := New(Options{AllowUnsigned: true, Open: (&registryFake{}).open})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetRefs([]string{"registry.test/acme/svc"}); err == nil {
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
// registry, even when it is down.
func TestGetByDigestUsesCacheWithoutRegistry(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	reg.push(t, repo, templateFS("1.0.0", "x\n"), "1.0.0")
	src := mustNew(t, Options{Refs: []string{repo + ":1.0.0"}, Open: reg.open, Now: clk.now})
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
	src := mustNew(t, Options{Refs: []string{repo + ":1.0.0"}, Open: open, Now: clk.now})
	cur, err := src.Get(t.Context(), "svc")
	if err != nil {
		t.Fatal(err)
	}
	// A second package listed: the next refresh fetches it, and blocks.
	reg.push(t, "registry.test/acme/other", otherFS(), "2.0.0")
	if err := src.SetRefs([]string{repo + ":1.0.0", "registry.test/acme/other:2.0.0"}); err != nil {
		t.Fatal(err)
	}
	blocking.Store(true)
	done := make(chan struct{})
	go func() { defer close(done); src.refresh(t.Context()) }()
	<-entered // the refresh is now inside a registry call
	defer func() { close(release); <-done }()

	got := make(chan error, 3)
	go func() {
		t, err := src.Source.Get(t.Context(), "svc@"+cur.Digest)
		if err == nil && t != cur {
			err = fmt.Errorf("by digest: got %s", t.Ref())
		}
		got <- err
	}()
	go func() {
		_, err := src.Source.Get(t.Context(), "svc")
		got <- err
	}()
	go func() {
		_, err := src.Source.List(t.Context())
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
	if err := s.SetRefs([]string{repo + ":1.0.0", "registry.test/acme/other:2.0.0"}); err != nil {
		t.Fatal(err)
	}
	svc, err := src.Get(t.Context(), "svc")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := src.Get(t.Context(), "svc@"+svc.Digest); err != nil || got != svc {
		t.Fatalf("by digest while configured: %v, %v", got, err)
	}
	if err := s.SetRefs([]string{"registry.test/acme/other:2.0.0"}); err != nil {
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

// A source given its refs after New has none until the first SetRefs.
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
	if err := s.SetRefs([]string{repo + ":1.0.0"}); err != nil {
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
	if err := s.SetRefs([]string{moved + ":1.0.0"}); err != nil {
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

// Removing a package revokes its builds; listing the template again,
// pointing elsewhere, doesn't bring the old builds back for old previews.
func TestRelistedTemplateDoesNotRestoreRevokedBuilds(t *testing.T) {
	reg := &registryFake{}
	reg.push(t, repo, templateFS("1.0.0", "bad\n"), "1.0.0")
	reg.push(t, "registry.test/fixed/svc", templateFS("1.0.1", "good\n"), "1.0.1")
	s, err := New(Options{AllowUnsigned: true, Open: reg.open})
	if err != nil {
		t.Fatal(err)
	}
	src := testSource{s}
	set := func(refs ...string) {
		t.Helper()
		if err := s.SetRefs(refs); err != nil {
			t.Fatal(err)
		}
		s.refresh(t.Context())
	}
	set(repo + ":1.0.0")
	bad, err := src.Source.Get(t.Context(), "svc")
	if err != nil {
		t.Fatal(err)
	}
	set() // the package is removed
	set("registry.test/fixed/svc:1.0.1")
	if got, err := src.Source.Get(t.Context(), "svc@"+bad.Digest); !errors.Is(err, templates.ErrTemplateNotFound) {
		t.Errorf("revoked build by digest after listing the template again: %v, %v", got, err)
	}
	if got, err := src.Source.Get(t.Context(), "svc"); err != nil || got.Manifest.Version != "1.0.1" {
		t.Errorf("the listed-again template: %v, %v", got, err)
	}
}

// A package that only moves to a new tag keeps serving its current build
// while the new one is fetched; promotions don't make the template disappear.
func TestRefChangeKeepsServingDuringFetch(t *testing.T) {
	reg := &registryFake{}
	reg.push(t, repo, templateFS("1.0.0", "a\n"), "1.0.0")
	reg.push(t, repo, templateFS("1.1.0", "b\n"), "1.1.0")
	var s *Source
	var during []string
	var fetching atomic.Bool
	open := func(repository string) (oras.Target, error) {
		if fetching.Load() {
			if got, err := s.Get(t.Context(), "svc"); err != nil {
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
	if err := s.SetRefs([]string{repo + ":1.0.0"}); err != nil {
		t.Fatal(err)
	}
	s.refresh(t.Context())
	if err := s.SetRefs([]string{repo + ":1.1.0"}); err != nil {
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

// With several packages, an earlier one's publish in the same refresh must
// not drop a package whose ref just changed: until the new ref's first fetch
// finishes, the template's previous build is served.
func TestRefChangeAmongOthersKeepsServing(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	reg.push(t, "registry.test/acme/other", otherFS(), "2.0.0")
	reg.push(t, repo, templateFS("1.0.0", "a\n"), "1.0.0")
	reg.push(t, "registry.test/moved/svc", templateFS("1.0.1", "b\n"), "1.0.1")
	var s *Source
	var during []string
	open := func(repository string) (oras.Target, error) {
		if repository == "registry.test/moved/svc" {
			if got, err := s.Get(t.Context(), "svc"); err != nil {
				during = append(during, err.Error())
			} else {
				during = append(during, got.Manifest.Version)
			}
		}
		return reg.open(repository)
	}
	var err error
	s, err = New(Options{AllowUnsigned: true, Open: open, Now: clk.now})
	if err != nil {
		t.Fatal(err)
	}
	other := "registry.test/acme/other:2.0.0"
	_ = s.SetRefs([]string{other, repo + ":1.0.0"})
	s.refresh(t.Context())

	// SetRefs publishes the new list before the refresh fetches svc's ref.
	_ = s.SetRefs([]string{other, "registry.test/moved/svc:1.0.1"})
	s.refresh(t.Context())
	if !slices.Equal(during, []string{"1.0.0"}) {
		t.Errorf("svc while its new ref was fetched = %v, want [1.0.0]", during)
	}
	if got, err := s.Get(t.Context(), "svc"); err != nil || got.Manifest.Version != "1.0.1" {
		t.Errorf("after the fetch: %v, %v", got, err)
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
			if got, err := s.Get(t.Context(), "svc"); err != nil {
				during = append(during, "error")
			} else {
				during = append(during, got.Manifest.Version)
			}
		}
		return reg.open(repository)
	}
	var err error
	if s, err = New(Options{AllowUnsigned: true, Open: open, Now: clk.now}); err != nil {
		t.Fatal(err)
	}
	other := "registry.test/acme/other:2.0.0"
	set := func(ref string) {
		t.Helper()
		// SetRefs publishes the new list before svc's new ref is fetched.
		_ = s.SetRefs([]string{other, ref})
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

// A build first loaded from one repository and then served from a copy in
// another is named for the copy, so a preview made of it records a
// repository that is still configured, and create can fetch it.
func TestCopiedBuildNamesItsRepository(t *testing.T) {
	reg := &registryFake{}
	desc := reg.push(t, repo, templateFS("1.0.0", "x\n"), "1.0")
	const mirror = "registry.test/mirror/svc"
	from, _ := reg.open(repo)
	to, _ := reg.open(mirror)
	if _, err := oras.Copy(t.Context(), from, "1.0", to, "1.0", oras.DefaultCopyOptions); err != nil {
		t.Fatal(err)
	}
	src := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open})
	ctx := t.Context()
	first, err := src.Get(ctx, "svc")
	if err != nil || first.Origin.Repository != repo {
		t.Fatalf("Get = %+v, %v", first, err)
	}
	if err := src.SetRefs([]string{mirror + ":1.0"}); err != nil {
		t.Fatal(err)
	}
	got, err := src.Get(ctx, "svc")
	if err != nil || got.Origin.Repository != mirror || got.Origin.ManifestDigest != desc.Digest.String() || first.Origin.Repository != repo {
		t.Fatalf("Get from the copy = %+v, %v; want the build named for %s", got, err, mirror)
	}
	if _, err := src.GetBuild(ctx, got.Origin); err != nil {
		t.Errorf("GetBuild of the origin Get gave: %v", err)
	}
	// The entry holds a copy of the cached build; it still pins it.
	src.mu.Lock()
	drop := evictions(src.builds, src.current, 0)
	src.mu.Unlock()
	if len(drop) != 0 {
		t.Errorf("evictions = %v; the build a reference serves was dropped", drop)
	}
}

// layerless is a repository whose layer blobs were deleted (garbage
// collected, say) while its manifests remain.
type layerless struct{ oras.Target }

func (l layerless) Fetch(ctx context.Context, d ocispec.Descriptor) (io.ReadCloser, error) {
	if d.MediaType != ocispec.MediaTypeImageManifest {
		return nil, fmt.Errorf("%s: %w", d.Digest, errdef.ErrNotFound)
	}
	return l.Target.Fetch(ctx, d)
}

// A build whose blobs the registry lost is not found, so create says to
// preview again rather than to retry.
func TestGetBuildOfLostBlobs(t *testing.T) {
	reg := &registryFake{}
	reg.push(t, repo, templateFS("1.0.0", "a\n"), "1.0")
	lost := reg.push(t, repo, templateFS("1.0.1", "b\n"), "lost")
	open := func(r string) (oras.Target, error) {
		target, err := reg.open(r)
		return layerless{target}, err
	}
	src := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open})
	if _, err := src.List(t.Context()); err != nil {
		t.Fatal(err)
	}
	src.open = open
	_, err := src.GetBuild(t.Context(), templates.Origin{Repository: repo, ManifestDigest: lost.Digest.String()})
	if !errors.Is(err, templates.ErrTemplateNotFound) {
		t.Errorf("GetBuild with its layer gone: %v; want not found", err)
	}
}

// GetBuild fetches the exact build a stored preview names: from the cache
// after a tag moved off it, from the registry on a replica that never loaded
// it, and not once its template is no longer served.
func TestGetBuild(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	reg.push(t, repo, templateFS("1.0.0", "old\n"), "1.0")
	src := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open, Now: clk.now})
	ctx := t.Context()
	old, err := src.Get(ctx, "svc")
	if err != nil {
		t.Fatal(err)
	}
	moved := reg.push(t, repo, templateFS("1.0.1", "new\n"), "1.0")
	if err := src.SetRefs([]string{repo + ":1.0@" + moved.Digest.String()}); err != nil {
		t.Fatal(err)
	}
	if cur, err := src.Get(ctx, "svc"); err != nil || cur.Manifest.Version != "1.0.1" {
		t.Fatalf("after the move: %v, %v", cur, err)
	}
	opens := reg.opens
	if got, err := src.GetBuild(ctx, old.Origin); err != nil || got != old {
		t.Errorf("GetBuild(old) = %v, %v; want the cached old build", got, err)
	}
	if reg.opens != opens {
		t.Error("GetBuild of a cached build called the registry")
	}

	// Another replica, which only ever saw the new build, fetches the old one.
	other := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open, Now: clk.now})
	if _, err := other.List(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := other.GetBuild(ctx, old.Origin)
	if err != nil || got.Digest != old.Digest || got.Origin.ManifestDigest != old.Origin.ManifestDigest {
		t.Fatalf("GetBuild on another replica = %v, %v; want build %s", got, err, old.Digest)
	}
	if again, _ := other.GetBuild(ctx, old.Origin); again != got {
		t.Error("a fetched build wasn't cached")
	}

	// The same manifest copied into another configured repository is the
	// cached build, named for the repository the preview recorded.
	copied := old.Origin
	copied.Repository = "registry.test/mirror/svc"
	if err := src.SetRefs([]string{repo + ":1.0", copied.Repository + ":1.0"}); err != nil {
		t.Fatal(err)
	}
	_, _ = src.List(ctx)
	if got, err := src.GetBuild(ctx, copied); err != nil || got.Digest != old.Digest || got.Origin.Repository != copied.Repository || old.Origin.Repository != repo {
		t.Errorf("GetBuild from the mirror = %+v, %v; want the cached build named for the mirror", got, err)
	}
	if err := src.SetRefs([]string{repo + ":1.0"}); err != nil {
		t.Fatal(err)
	}
	_, _ = src.List(ctx)
	// A build of a template that isn't served, never.
	foreign := templates.Origin{Repository: "registry.test/acme/other", ManifestDigest: old.Origin.ManifestDigest}
	if _, err := other.GetBuild(ctx, foreign); !errors.Is(err, templates.ErrTemplateNotFound) {
		t.Errorf("GetBuild of an unserved template: %v; want not found", err)
	}
	if _, err := other.GetBuild(ctx, templates.Origin{Repository: repo, ManifestDigest: "md5:x"}); !errors.Is(err, templates.ErrTemplateNotFound) {
		t.Errorf("GetBuild of a malformed digest: %v; want not found", err)
	}
	// A build deleted from the registry is not found, so the caller previews
	// again rather than retrying.
	if _, err := other.GetBuild(ctx, templates.Origin{Repository: repo, ManifestDigest: digest.FromString("deleted").String()}); !errors.Is(err, templates.ErrTemplateNotFound) {
		t.Errorf("GetBuild of a build the registry doesn't have: %v; want not found", err)
	}
	// Moving the template to another repository revokes builds from the
	// old one, cached or not.
	if err := src.SetRefs([]string{"registry.test/elsewhere/svc:1.0"}); err != nil {
		t.Fatal(err)
	}
	_, _ = src.List(ctx)
	if _, err := src.GetBuild(ctx, old.Origin); !errors.Is(err, templates.ErrTemplateNotFound) {
		t.Errorf("GetBuild after the template moved repository: %v; want not found", err)
	}
	// Removing the package revokes it at once.
	if err := src.SetRefs([]string{"registry.test/acme/other:2.0.0"}); err != nil {
		t.Fatal(err)
	}
	_, _ = src.List(ctx)
	if _, err := src.GetBuild(ctx, old.Origin); !errors.Is(err, templates.ErrTemplateNotFound) {
		t.Errorf("GetBuild after the package was removed: %v; want not found", err)
	}
}

// With several versions listed, a bare name gets the listed default, not the
// latest; another version is still requestable by version.
func TestSetPackagesDefaults(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	reg.push(t, repo, templateFS("1.0.0", "one\n"), "1.0.0")
	reg.push(t, repo, templateFS("2.0.0", "two\n"), "2.0.0")
	src := mustNew(t, Options{Open: reg.open, Now: clk.now})
	if err := src.SetPackages([]Package{{Ref: repo + ":1.0.0", Default: true}, {Ref: repo + ":2.0.0"}}); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	got, err := src.Get(ctx, "svc")
	if err != nil || got.Manifest.Version != "1.0.0" || !src.IsDefault(got) {
		t.Fatalf("Get(svc) = %v, %v; want the default 1.0.0", got, err)
	}
	newer, err := src.Get(ctx, "svc@2.0.0")
	if err != nil || src.IsDefault(newer) {
		t.Errorf("Get(svc@2.0.0) = %v, %v; want 2.0.0, not the default", newer, err)
	}
	if list, err := src.List(ctx); err != nil || len(list) != 2 {
		t.Errorf("List = %v, %v; want both versions", list, err)
	}
	// The default moves.
	if err := src.SetPackages([]Package{{Ref: repo + ":1.0.0"}, {Ref: repo + ":2.0.0", Default: true}}); err != nil {
		t.Fatal(err)
	}
	if got, err := src.Get(ctx, "svc"); err != nil || got.Manifest.Version != "2.0.0" {
		t.Errorf("after the default moved: %v, %v; want 2.0.0", got, err)
	}
}

// A change of references is published at once when no refresh is running:
// a removed package is gone from the very next read, before Run refreshes.
func TestSetPackagesPublishesAtOnce(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	reg.push(t, repo, templateFS("1.0.0", "one\n"), "1.0.0")
	src := mustNew(t, Options{Refs: []string{repo + ":1.0.0", "registry.test/acme/other:1.0.0"}, Open: reg.open, Now: clk.now})
	if _, err := src.List(t.Context()); err != nil { // the first refresh
		t.Fatal(err)
	}
	if err := src.SetRefs([]string{"registry.test/acme/other:1.0.0"}); err != nil {
		t.Fatal(err)
	}
	// The embedded Source's List: no refresh in between.
	if got, err := src.Source.Get(t.Context(), "svc"); err == nil {
		t.Errorf("Get(svc) right after its package was removed = %v; want not found", got)
	}
}

// --template-ref repeated with two versions of one template: a bare name
// gets the latest, whatever the order they were given in.
func TestSetRefsSeveralVersionsGetsLatest(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	reg.push(t, repo, templateFS("1.0.0", "one\n"), "1.0.0")
	reg.push(t, repo, templateFS("2.0.0", "two\n"), "2.0.0")
	src := mustNew(t, Options{Refs: []string{repo + ":2.0.0", repo + ":1.0.0"}, Open: reg.open, Now: clk.now})
	got, err := src.Get(t.Context(), "svc")
	if err != nil || got.Manifest.Version != "2.0.0" || !src.IsDefault(got) {
		t.Fatalf("Get(svc) = %v, %v; want the latest, 2.0.0, as the default", got, err)
	}
	older, err := src.Get(t.Context(), "svc@1.0.0")
	if err != nil || src.IsDefault(older) {
		t.Errorf("Get(svc@1.0.0) = %v, %v; want 1.0.0, not the default", older, err)
	}
}

// PublishedRevision is the revision of the list reads are served from.
func TestPublishedRevision(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	reg.push(t, repo, templateFS("1.0.0", "one\n"), "1.0.0")
	src := mustNew(t, Options{Open: reg.open, Now: clk.now})
	if err := src.SetPackagesAt(5, []Package{{Ref: repo + ":1.0.0", Default: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := src.List(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := src.PublishedRevision(); got != 5 {
		t.Errorf("PublishedRevision = %d; want 5", got)
	}
}

// A default that failed to load says so and what to do, never to wait.
func TestFailedDefaultSaysToNameAnotherVersion(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	reg.push(t, repo, templateFS("1.0.0", "one\n"), "1.0.0")
	src := mustNew(t, Options{Open: reg.open, Now: clk.now})
	if err := src.SetPackages([]Package{{Ref: repo + ":1.0.0"}, {Ref: repo + ":9.9.9", Default: true}}); err != nil {
		t.Fatal(err)
	}
	_, err := src.Get(t.Context(), "svc")
	if !errors.Is(err, templates.ErrTemplateNotFound) || !strings.Contains(err.Error(), "default version failed to load; name another version") || strings.Contains(err.Error(), "still loading") {
		t.Errorf("Get(svc) with a failed default: %v", err)
	}
	if got, err := src.Get(t.Context(), "svc@1.0.0"); err != nil || got.Manifest.Version != "1.0.0" {
		t.Errorf("Get(svc@1.0.0) = %v, %v", got, err)
	}
}

// A failed default with no other version listed doesn't send the agent to
// look for one.
func TestFailedOnlyDefaultHasNoVersionHint(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	src := mustNew(t, Options{Open: reg.open, Now: clk.now})
	if err := src.SetPackages([]Package{{Ref: repo + ":9.9.9", Default: true}}); err != nil {
		t.Fatal(err)
	}
	_, err := src.Get(t.Context(), "svc")
	if err == nil || !strings.Contains(err.Error(), "default version failed to load") || strings.Contains(err.Error(), "name another version") {
		t.Errorf("Get(svc) with its only version failing: %v", err)
	}
}

// A default moved off a failed version is loading, not failed, while a
// refresh holds back the new list's publish: in file mode too, where every
// list has revision 0.
func TestMovedDefaultIsLoadingUntilPublished(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	reg.push(t, repo, templateFS("1.0.0", "one\n"), "1.0.0")
	src := mustNew(t, Options{Open: reg.open, Now: clk.now})
	if err := src.SetRefs([]string{repo + ":9.9.9"}); err != nil {
		t.Fatal(err)
	}
	if _, err := src.Get(t.Context(), "svc"); err == nil || !strings.Contains(err.Error(), "default version failed to load") {
		t.Fatalf("Get(svc) with its default failing: %v", err)
	}
	src.refreshMu.Lock() // a refresh running, so the new list waits for it
	err := src.SetRefs([]string{repo + ":1.0.0"})
	src.refreshMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.Source.Get(t.Context(), "svc"); err == nil || !strings.Contains(err.Error(), "still loading") {
		t.Errorf("Get(svc) before the new list is published: %v; want still loading", err)
	}
}

// A list that changes only other packages leaves a failed default failed,
// even before a refresh publishes it: the agent is told to name another
// version, not to wait.
func TestUnmovedDefaultStaysFailedUntilPublished(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	reg.push(t, repo, templateFS("1.0.0", "one\n"), "1.0.0")
	src := mustNew(t, Options{Open: reg.open, Now: clk.now})
	if err := src.SetPackagesAt(1, []Package{{Ref: repo + ":9.9.9", Default: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := src.Get(t.Context(), "svc"); err == nil || !strings.Contains(err.Error(), "default version failed to load") {
		t.Fatalf("Get(svc) with its default failing: %v", err)
	}
	src.refreshMu.Lock() // a refresh running, so the new list waits for it
	err := src.SetPackagesAt(2, []Package{{Ref: repo + ":9.9.9", Default: true}, {Ref: repo + ":1.0.0"}})
	src.refreshMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.Source.Get(t.Context(), "svc"); err == nil || !strings.Contains(err.Error(), "default version failed to load") {
		t.Errorf("Get(svc) with the same default before the new list is published: %v; want its default failed", err)
	}
}

func TestInspect(t *testing.T) {
	reg := &registryFake{}
	desc := reg.push(t, repo, templateFS("1.2.0", "x\n"), "1.2")
	got, err := Inspect(t.Context(), repo+":1.2", reg.open)
	if err != nil || got.Template != "svc" || got.Version != "1.2.0" || got.Digest != desc.Digest || got.Ref != repo+":1.2" {
		t.Fatalf("Inspect = %+v, %v", got, err)
	}
	reg.push(t, "registry.test/acme/impostor", templateFS("1.0.0", "x\n"), "1")
	if _, err := Inspect(t.Context(), "registry.test/acme/impostor:1", reg.open); err == nil || !strings.Contains(err.Error(), `declares template "svc"`) {
		t.Errorf("Inspect of a misnamed package: %v", err)
	}
	if _, err := Inspect(t.Context(), repo+":9.9", reg.open); err == nil {
		t.Error("Inspect of a missing tag succeeded")
	}
	b, err := FormatPackages([]string{repo + ":1.2"})
	if err != nil {
		t.Fatal(err)
	}
	if refs, err := ParsePackages(b); err != nil || len(refs) != 1 || refs[0] != repo+":1.2" {
		t.Errorf("FormatPackages doesn't round-trip: %q → %v, %v", b, refs, err)
	}
}
