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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
	require.NoError(t, err)
	target, _ := r.open(repository)
	desc, err := Push(t.Context(), tpl, target, tag)
	require.NoError(t, err)
	require.NoError(t, target.Tag(t.Context(), desc, desc.Digest.String()))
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
	if o.Cache == nil {
		o.Cache = newCache(t)
	}
	s, err := New(o)
	require.NoError(t, err)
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
	require.NoError(t, err)
	desc := reg.push(t, repo, fsys, "1.0.0")
	src := mustNew(t, Options{Refs: []string{repo + ":1.0.0"}, Open: reg.open})
	got, err := src.Get(t.Context(), "svc")
	require.NoError(t, err)
	// Unsigned mode: where it came from, but no signer.
	assert.Equal(t, templates.Origin{Repository: repo, ManifestDigest: desc.Digest.String()}, got.Origin)
	// Same digest means same paths, contents and executable bits.
	assert.Equal(t, want.Digest, got.Digest)
	assert.Equal(t, "svc@1.0.0", got.Ref())
}

// Pushing the same template again gives the same manifest digest, so a tag
// can be checked for "same content" by digest; a change gives a new one.
func TestPushIsReproducible(t *testing.T) {
	reg := &registryFake{}
	first := reg.push(t, repo, templateFS("1.0.0", "# {{ .name }}\n"), "1.0.0")
	target, _ := reg.open(repo)
	b, err := content.FetchAll(t.Context(), target, first)
	require.NoError(t, err)
	var m ocispec.Manifest
	require.NoError(t, json.Unmarshal(b, &m))
	assert.Equal(t, created, m.Annotations[ocispec.AnnotationCreated], "created: want the fixed time")
	again := reg.push(t, repo, templateFS("1.0.0", "# {{ .name }}\n"), "1.0.0")
	assert.Equal(t, first.Digest, again.Digest, "second push")
	changed := reg.push(t, repo, templateFS("1.0.0", "# {{ .name }}!\n"), "1.0.0")
	assert.NotEqual(t, first.Digest, changed.Digest, "a changed template pushed with the same digest")
}

// The oras CLI packs a directory with oras-go's file store; a package pushed
// that way must load like one from Push.
func TestLoadsWhatOrasPushProduces(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "svc")
	fsys := templateFS("1.0.0", "hi\n")
	for p, f := range fsys {
		full := filepath.Join(dir, p)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, f.Data, cmpMode(f.Mode)))
	}
	want, err := templates.LoadDir(dir)
	require.NoError(t, err)

	fstore, err := file.New(filepath.Dir(dir))
	require.NoError(t, err)
	defer func() { _ = fstore.Close() }()
	layer, err := fstore.Add(ctx, "svc", "", dir)
	require.NoError(t, err)
	man, err := oras.PackManifest(ctx, fstore, oras.PackManifestVersion1_1, ArtifactType, oras.PackManifestOptions{Layers: []ocispec.Descriptor{layer}})
	require.NoError(t, err)
	reg := &registryFake{}
	target, _ := reg.open(repo)
	require.NoError(t, fstore.Tag(ctx, man, "1.0.0"))
	_, err = oras.Copy(ctx, fstore, "1.0.0", target, "1.0.0", oras.DefaultCopyOptions)
	require.NoError(t, err)

	src := mustNew(t, Options{Refs: []string{repo + ":1.0.0"}, Open: reg.open})
	got, err := src.Get(ctx, "svc@1.0.0")
	require.NoError(t, err)
	assert.Equal(t, want.Digest, got.Digest, "digest: want it as loaded from the directory")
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
	require.NoError(t, err)

	moved := reg.push(t, repo, templateFS("1.0.1", "new\n"), "1.0")
	before := reg.opens
	clk.advance(24 * time.Hour)
	// The same list again, as a packages file re-read unchanged.
	require.NoError(t, src.SetRefs([]string{repo + ":1.0"}))
	got, err := src.Get(ctx, "svc")
	require.NoError(t, err, "a day after the tag moved")
	require.Equal(t, old.Origin, got.Origin, "a day after the tag moved: want the build first resolved")
	assert.Equal(t, before, reg.opens, "a loaded tag went back to the registry")

	// Listed anew, pinned to the moved build.
	require.NoError(t, src.SetRefs([]string{repo + ":1.0@" + moved.Digest.String()}))
	cur, err := src.Get(ctx, "svc")
	require.NoError(t, err, "listed anew")
	require.Equal(t, "1.0.1", cur.Manifest.Version, "listed anew")
	// Get serves only what references point at now, by digest too, so
	// repeated previews can't keep a moved-off build alive.
	got, err = src.Get(ctx, "svc@"+old.Digest)
	require.ErrorIs(t, err, templates.ErrTemplateNotFound, "by old digest after the move: got %v", got)
	_, err = src.Get(ctx, "svc@1.0.0")
	require.ErrorIs(t, err, templates.ErrTemplateNotFound, "by old version")
	list, err := src.List(ctx)
	if assert.NoError(t, err) && assert.Len(t, list, 1, "want only the current build") {
		assert.Equal(t, cur.Origin, list[0].Origin, "want only the current build")
	}
}

func TestPinnedRefNeverReresolves(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	desc := reg.push(t, repo, templateFS("1.0.0", "old\n"), "1.0")
	src := mustNew(t, Options{Refs: []string{repo + ":1.0@" + desc.Digest.String()}, Open: reg.open, Now: clk.now})
	_, err := src.Get(t.Context(), "svc")
	require.NoError(t, err)
	reg.push(t, repo, templateFS("2.0.0", "new\n"), "1.0")
	before := reg.opens
	clk.advance(24 * time.Hour)
	got, err := src.Get(t.Context(), "svc")
	if assert.NoError(t, err) {
		assert.Equal(t, "1.0.0", got.Manifest.Version, "want the pinned 1.0.0")
	}
	assert.Equal(t, before, reg.opens, "a cached pinned build went back to the registry")
}

// A loaded build keeps serving while the registry is down, and a package
// listed meanwhile fails alone.
func TestServesLoadedBuildsWhileRegistryIsDown(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	reg.push(t, repo, templateFS("1.0.0", "x\n"), "1.0.0")
	reg.push(t, "registry.test/acme/other", otherFS(), "2.0.0")
	src := mustNew(t, Options{Refs: []string{repo + ":1.0.0"}, Open: reg.open, Now: clk.now})
	_, err := src.Get(t.Context(), "svc")
	require.NoError(t, err)
	reg.down = true
	require.NoError(t, src.SetRefs([]string{repo + ":1.0.0", "registry.test/acme/other:2.0.0"}))
	clk.advance(time.Hour)
	got, err := src.Get(t.Context(), "svc")
	if assert.NoError(t, err) {
		assert.Equal(t, "svc@1.0.0", got.Ref(), "want the loaded build")
	}
	_, err = src.Get(t.Context(), "other")
	assert.Error(t, err, "a package listed while the registry is down was served")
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
	require.NoError(t, err)
	require.Len(t, list, 1, "want only svc@1.0.0")
	require.Equal(t, "svc@1.0.0", list[0].Ref(), "want only svc@1.0.0")
	_, err = src.Get(t.Context(), "missing")
	require.ErrorIs(t, err, templates.ErrTemplateNotFound)
	for _, want := range []string{"registry.test/acme/missing:1", "not found", `declares template "svc"`, `named "impostor"`} {
		assert.ErrorContains(t, err, want)
	}
}

func TestRejectsWhatIsNotATemplatePackage(t *testing.T) {
	ctx := t.Context()
	p, err := pack(mustLoad(t, templateFS("1.0.0", "x\n")))
	require.NoError(t, err)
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
			require.NoError(t, err)
			// The layer is never pushed, so a load that fetched it before
			// checking the manifest would fail with "not found" instead.
			man, err := oras.PackManifest(ctx, target, oras.PackManifestVersion1_1, tc.artifactType, oras.PackManifestOptions{Layers: tc.layers(t, target)})
			require.NoError(t, err)
			require.NoError(t, target.Tag(ctx, man, "1"))
			src := mustNew(t, Options{Refs: []string{repo + ":1"}, Open: reg.open})
			_, err = src.List(ctx)
			assert.ErrorContains(t, err, tc.want)
		})
	}
}

func mustLoad(t *testing.T, fsys fstest.MapFS) *templates.Template {
	t.Helper()
	tpl, err := templates.Load(fsys)
	require.NoError(t, err)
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
	require.NoError(t, gz.Close())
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
			assert.ErrorContains(t, err, tc.want)
		})
	}
}

func TestNewRequiresAllowUnsigned(t *testing.T) {
	_, err := New(Options{Cache: newCache(t), Refs: []string{repo + ":1"}, Open: (&registryFake{}).open})
	assert.ErrorContains(t, err, "unsigned", "want an error about unsigned packages")
}

func TestNewRejectsRefsWithoutTagOrDigest(t *testing.T) {
	_, err := New(Options{Cache: newCache(t), Refs: []string{repo, "not a ref"}, AllowUnsigned: true, Open: (&registryFake{}).open})
	for _, want := range []string{"add a tag or digest", `"not a ref"`} {
		assert.ErrorContains(t, err, want)
	}
}

func TestEvictionKeepsCurrentBuilds(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	src := mustNew(t, Options{Open: reg.open, Now: clk.now})
	var first, last *templates.Template
	for i := range maxCachedBuilds + 5 {
		// Each build listed in turn, pinned, as a database revision names it.
		desc := reg.push(t, repo, templateFS(fmt.Sprintf("1.0.%d", i), "x\n"), "1")
		require.NoError(t, src.SetRefs([]string{repo + ":1@" + desc.Digest.String()}))
		clk.advance(time.Second)
		var err error
		last, err = src.Get(t.Context(), "svc")
		require.NoError(t, err)
		if first == nil {
			first = last
		}
	}
	assert.Len(t, src.builds, maxCachedBuilds, "cache holds builds")
	got, err := src.Get(t.Context(), "svc@"+last.Digest)
	if assert.NoError(t, err, "current build evicted") {
		assert.Equal(t, last.Origin, got.Origin, "current build evicted")
	}
	_, err = src.Get(t.Context(), "svc@"+first.Digest)
	assert.ErrorIs(t, err, templates.ErrTemplateNotFound, "least recently used build should be evicted")
}

func TestIsLoopback(t *testing.T) {
	for host, want := range map[string]bool{
		"localhost:5000": true, "127.0.0.1:5000": true, "[::1]:5000": true, "127.0.0.1": true,
		"ghcr.io": false, "10.0.0.1:5000": false, "localhost.example.com": false,
	} {
		assert.Equal(t, want, isLoopback(host), "isLoopback(%q)", host)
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
	_, err := oras.Copy(t.Context(), from, desc.Digest.String(), to, "1", oras.DefaultCopyOptions)
	require.NoError(t, err)
	src := mustNew(t, Options{Refs: []string{repo + ":1.0.0", impostor + ":1"}, Open: reg.open})
	list, err := src.List(t.Context())
	if assert.NoError(t, err) {
		assert.Len(t, list, 1, "want only svc from %s", repo)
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
	_, err := src.Source.Get(ctx, "svc")
	assert.NoError(t, err, "Get with a cancelled context")
}

// Before the first refresh, a read waits; with a context that ends, it says
// the packages are still loading rather than "not found".
func TestReadsWaitForTheFirstRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := mustNew(t, Options{Refs: []string{repo + ":1.0.0"}, Open: (&registryFake{}).open})
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := src.Source.List(ctx)
		require.ErrorContains(t, err, "still loading", "List before the first refresh")
		assert.Equal(t, 50*time.Millisecond, time.Since(start), "waited: want the context's 50ms")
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
		_, err := src.Source.Get(t.Context(), "svc")
		require.NoError(t, err)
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
		s, err := New(Options{Cache: newCache(t), AllowUnsigned: true, Open: reg.open})
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go s.Run(ctx)

		names := func() string {
			t.Helper()
			// Once Run has nothing left to do: it waits only on its kick
			// and context, as no loaded package is fetched again.
			synctest.Wait()
			ts, err := s.List(t.Context())
			require.NoError(t, err)
			var out []string
			for _, tpl := range ts {
				out = append(out, tpl.Ref())
			}
			return strings.Join(out, ",")
		}
		require.NoError(t, s.SetRefs([]string{repo + ":1.0.0", "registry.test/acme/other:2.0.0"}))
		assert.Equal(t, "other@2.0.0,svc@1.0.0", names(), "after adding")
		require.NoError(t, s.SetRefs([]string{"registry.test/acme/other:2.0.0"}))
		assert.Equal(t, "other@2.0.0", names(), "after removing")
	})
}

func otherFS() fstest.MapFS {
	fsys := templateFS("2.0.0", "o\n")
	fsys["feanor.yaml"] = &fstest.MapFile{Data: []byte(strings.Replace(string(fsys["feanor.yaml"].Data), "name: svc", "name: other", 1))}
	return fsys
}

// A reference that doesn't parse is reported by reads, not dropped silently.
func TestSetRefsKeepsBadRefsAsErrors(t *testing.T) {
	s, err := New(Options{Cache: newCache(t), AllowUnsigned: true, Open: (&registryFake{}).open})
	require.NoError(t, err)
	require.Error(t, s.SetRefs([]string{"registry.test/acme/svc"}), "SetRefs accepted a reference without a tag or digest")
	_, err = testSource{s}.Get(t.Context(), "svc")
	assert.ErrorContains(t, err, "add a tag or digest", "Get")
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
	require.NoError(t, err)
	reg.down = true
	clk.advance(time.Hour)
	before := reg.opens
	got, err := src.Source.Get(t.Context(), "svc@"+cur.Digest)
	if assert.NoError(t, err, "by digest") {
		assert.Equal(t, cur.Origin, got.Origin, "by digest")
	}
	assert.Equal(t, before, reg.opens, "a cached digest went to the registry")
	_, err = src.Get(t.Context(), "svc@sha256:"+strings.Repeat("0", 64))
	assert.ErrorIs(t, err, templates.ErrTemplateNotFound, "unknown digest")
}

func TestPushRefRejectsBuildMetadataAsTag(t *testing.T) {
	reg := &registryFake{}
	tpl := mustLoad(t, templateFS("1.0.0+build.7", "x\n"))
	_, err := PushRef(t.Context(), tpl, repo, reg.open, PushOptions{})
	require.ErrorContains(t, err, "build metadata")
	assert.Zero(t, reg.opens, "opened the registry before refusing")
	_, err = PushRef(t.Context(), tpl, repo+":1.0.0_build.7", reg.open, PushOptions{})
	assert.NoError(t, err, "with an explicit tag")
}

// A tag and its pinned digest, one ref given twice, or another manifest
// packing the same files, are one template.
func TestRefsToTheSameBuildListOnce(t *testing.T) {
	reg := &registryFake{}
	desc := reg.push(t, repo, templateFS("1.0.0", "x\n"), "1.0.0")
	repacked := repack(t, reg, desc)
	require.NotEqual(t, desc.Digest, repacked.Digest, "the repacked manifest has the original digest")
	refs := []string{repo + ":1.0.0", repo + "@" + desc.Digest.String(), repo + ":1.0.0", repo + "@" + repacked.Digest.String()}
	src := mustNew(t, Options{Refs: refs, Open: reg.open})
	list, err := src.List(t.Context())
	if assert.NoError(t, err) {
		assert.Len(t, list, 1, "want one template")
	}
}

// repack pushes a second manifest for desc's layer with another creation
// time, as pushing the same files again with the oras CLI does, and tags it
// by its digest.
func repack(t *testing.T, reg *registryFake, desc ocispec.Descriptor) ocispec.Descriptor {
	t.Helper()
	target, err := reg.open(repo)
	require.NoError(t, err)
	b, err := content.FetchAll(t.Context(), target, desc)
	require.NoError(t, err)
	var m ocispec.Manifest
	require.NoError(t, json.Unmarshal(b, &m))
	m.Annotations[ocispec.AnnotationCreated] = "2000-01-01T00:00:00Z"
	man, err := oras.PackManifest(t.Context(), target, oras.PackManifestVersion1_1, ArtifactType, oras.PackManifestOptions{Layers: m.Layers, ManifestAnnotations: m.Annotations})
	require.NoError(t, err)
	require.NoError(t, target.Tag(t.Context(), man, man.Digest.String()))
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
	require.NoError(t, err)
	// A second package listed: the next refresh fetches it, and blocks.
	reg.push(t, "registry.test/acme/other", otherFS(), "2.0.0")
	require.NoError(t, src.SetRefs([]string{repo + ":1.0.0", "registry.test/acme/other:2.0.0"}))
	blocking.Store(true)
	done := make(chan struct{})
	go func() { defer close(done); src.refresh(t.Context()) }()
	<-entered // the refresh is now inside a registry call
	defer func() { close(release); <-done }()

	got := make(chan error, 3)
	go func() {
		t, err := src.Source.Get(t.Context(), "svc@"+cur.Digest)
		if err == nil && t.Origin != cur.Origin {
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
			require.NoError(t, err)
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
	s, err := New(Options{Cache: newCache(t), AllowUnsigned: true, Open: reg.open})
	require.NoError(t, err)
	src := testSource{s}
	require.NoError(t, s.SetRefs([]string{repo + ":1.0.0", "registry.test/acme/other:2.0.0"}))
	svc, err := src.Get(t.Context(), "svc")
	require.NoError(t, err)
	got, err := src.Get(t.Context(), "svc@"+svc.Digest)
	require.NoError(t, err, "by digest while configured")
	require.Equal(t, svc.Origin, got.Origin, "by digest while configured")
	require.NoError(t, s.SetRefs([]string{"registry.test/acme/other:2.0.0"}))
	_, err = src.Get(t.Context(), "svc@"+svc.Digest)
	require.Error(t, err, "by digest after removal")
	_, err = src.Get(t.Context(), "other")
	assert.NoError(t, err, "the remaining package")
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
	s, err := New(Options{Cache: newCache(t), AllowUnsigned: true, Open: open, Refs: []string{repo + ":1.0.0", "registry.test/acme/other:2.0.0"}})
	require.NoError(t, err)
	s.readyWait = 100 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	defer func() { cancel(); close(release); <-done }()
	go func() { defer close(done); s.Run(ctx) }()

	list, err := s.List(t.Context())
	require.NoError(t, err, "List during a slow first refresh")
	require.Len(t, list, 1, "List during a slow first refresh")
	require.Equal(t, "svc@1.0.0", list[0].Ref(), "List during a slow first refresh")
	_, err = s.Get(t.Context(), "other")
	assert.ErrorContains(t, err, "still loading", "Get of the slow package")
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
	s, err := New(Options{Cache: newCache(t), AllowUnsigned: true, Open: open})
	require.NoError(t, err)
	s.readyWait = 100 * time.Millisecond
	s.refresh(t.Context()) // Run's first pass, before the watch has listed anything
	require.NoError(t, s.SetRefs([]string{repo + ":1.0.0"}))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	defer func() { cancel(); close(release); <-done }()
	go func() { defer close(done); s.Run(ctx) }()

	list, err := s.List(t.Context())
	assert.ErrorContains(t, err, "still loading", "List while the first fetch hangs = %v", list)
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
	_, err := oras.Copy(t.Context(), from, "1.0.0", to, "1.0.0", oras.DefaultCopyOptions)
	require.NoError(t, err)
	s, err := New(Options{Cache: newCache(t), AllowUnsigned: true, Open: reg.open, Refs: []string{repo + ":1.0.0"}})
	require.NoError(t, err)
	src := testSource{s}
	svc, err := src.Get(t.Context(), "svc")
	require.NoError(t, err)
	require.NoError(t, s.SetRefs([]string{moved + ":1.0.0"}))
	got, err := src.Get(t.Context(), "svc@"+svc.Digest)
	require.NoError(t, err, "by digest after the move")
	assert.Equal(t, desc.Digest.String(), got.Origin.ManifestDigest, "manifest digest")
}

// Removing a package revokes its builds; listing the template again,
// pointing elsewhere, doesn't bring the old builds back for old previews.
func TestRelistedTemplateDoesNotRestoreRevokedBuilds(t *testing.T) {
	reg := &registryFake{}
	reg.push(t, repo, templateFS("1.0.0", "bad\n"), "1.0.0")
	reg.push(t, "registry.test/fixed/svc", templateFS("1.0.1", "good\n"), "1.0.1")
	s, err := New(Options{Cache: newCache(t), AllowUnsigned: true, Open: reg.open})
	require.NoError(t, err)
	src := testSource{s}
	set := func(refs ...string) {
		t.Helper()
		require.NoError(t, s.SetRefs(refs))
		s.refresh(t.Context())
	}
	set(repo + ":1.0.0")
	bad, err := src.Source.Get(t.Context(), "svc")
	require.NoError(t, err)
	set() // the package is removed
	set("registry.test/fixed/svc:1.0.1")
	got, err := src.Source.Get(t.Context(), "svc@"+bad.Digest)
	require.ErrorIs(t, err, templates.ErrTemplateNotFound, "revoked build by digest after listing the template again: got %v", got)
	got, err = src.Source.Get(t.Context(), "svc")
	if assert.NoError(t, err, "the listed-again template") {
		assert.Equal(t, "1.0.1", got.Manifest.Version, "the listed-again template")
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
	s, err = New(Options{Cache: newCache(t), AllowUnsigned: true, Open: open})
	require.NoError(t, err)
	require.NoError(t, s.SetRefs([]string{repo + ":1.0.0"}))
	s.refresh(t.Context())
	require.NoError(t, s.SetRefs([]string{repo + ":1.1.0"}))
	fetching.Store(true)
	s.refresh(t.Context())
	fetching.Store(false)
	assert.Equal(t, []string{"1.0.0"}, during, "Get during the new tag's fetch")
	got, err := s.Get(t.Context(), "svc")
	if assert.NoError(t, err, "after the fetch") {
		assert.Equal(t, "1.1.0", got.Manifest.Version, "after the fetch")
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
	s, err = New(Options{Cache: newCache(t), AllowUnsigned: true, Open: open, Now: clk.now})
	require.NoError(t, err)
	other := "registry.test/acme/other:2.0.0"
	_ = s.SetRefs([]string{other, repo + ":1.0.0"})
	s.refresh(t.Context())

	// SetRefs publishes the new list before the refresh fetches svc's ref.
	_ = s.SetRefs([]string{other, "registry.test/moved/svc:1.0.1"})
	s.refresh(t.Context())
	assert.Equal(t, []string{"1.0.0"}, during, "svc while its new ref was fetched")
	got, err := s.Get(t.Context(), "svc")
	if assert.NoError(t, err, "after the fetch") {
		assert.Equal(t, "1.0.1", got.Manifest.Version, "after the fetch")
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
	s, err = New(Options{Cache: newCache(t), AllowUnsigned: true, Open: open, Now: clk.now})
	require.NoError(t, err)
	other := "registry.test/acme/other:2.0.0"
	set := func(ref string) {
		t.Helper()
		// SetRefs publishes the new list before svc's new ref is fetched.
		_ = s.SetRefs([]string{other, ref})
		s.refresh(t.Context())
	}
	set(repo + ":1.0.0")
	set(repo + ":9.9.9") // no such tag: the promotion fails
	_, err = s.Get(t.Context(), "svc")
	require.Error(t, err, "a failed promotion still serves the old build")
	set("registry.test/next/svc:1.2.0")
	assert.Equal(t, []string{"error"}, during, "svc while the next ref was fetched: no fallback to 1.0.0")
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
	require.NoError(t, err)
	assert.Equal(t, repo+":1.0.0@"+first.Digest, first.Ref, "pushed")
	assert.Equal(t, repo, first.Repository, "pushed")
	assert.Equal(t, "1.0.0", first.Tag, "pushed")
	// The same template again: reproducible, so the same digest, accepted.
	again, err := push(templateFS("1.0.0", "# one\n"), repo, false)
	if assert.NoError(t, err, "same content again") {
		assert.Equal(t, first.Digest, again.Digest, "same content again")
	}
	// Other content under the released version is refused, and the tag
	// still names the first build.
	_, err = push(templateFS("1.0.0", "# two\n"), repo, false)
	require.ErrorContains(t, err, "a released version is never replaced", "other content, same version")
	require.ErrorContains(t, err, first.Digest, "other content, same version")
	target, _ := reg.open(repo)
	desc, err := target.Resolve(t.Context(), "1.0.0")
	if assert.NoError(t, err, "the refused push moved the tag") {
		assert.Equal(t, first.Digest, desc.Digest.String(), "the refused push moved the tag")
	}
	// A newer version pushed to the released version's tag is refused too.
	_, err = push(templateFS("1.0.1", "# three\n"), repo+":1.0.0", false)
	require.ErrorContains(t, err, "another build of version 1.0.0", "1.0.1 over 1.0.0")
	require.ErrorContains(t, err, "push version 1.0.1 to its own tag", "1.0.1 over 1.0.0")
	// --force moves it.
	forced, err := push(templateFS("1.0.0", "# two\n"), repo, true)
	if assert.NoError(t, err, "--force") {
		assert.NotEqual(t, first.Digest, forced.Digest, "--force")
	}
	// A tag that isn't the version (dev) moves freely.
	for _, readme := range []string{"# a\n", "# b\n"} {
		_, err := push(templateFS("1.0.0", readme), repo+":dev", false)
		require.NoError(t, err, "dev tag")
	}
	// A registry that can't say what the tag names stops the push, rather
	// than risk moving a released version.
	broken := func(string) (oras.Target, error) { return resolveFails{memory.New()}, nil }
	_, err = PushRef(t.Context(), mustLoad(t, templateFS("1.0.1", "# c\n")), repo, broken, PushOptions{})
	require.ErrorContains(t, err, "look up", "a failed lookup")
	require.ErrorContains(t, err, "--force", "a failed lookup")
	// --force doesn't look, so such a registry can't block it.
	_, err = PushRef(t.Context(), mustLoad(t, templateFS("1.0.1", "# c\n")), repo, broken, PushOptions{Force: true})
	assert.NoError(t, err, "--force with a failed lookup")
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
	_, err := manifestVersion(t.Context(), memory.New(), desc)
	assert.ErrorContains(t, err, "over the", "want the size cap")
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
		if tc.refused {
			assert.Error(t, err, "%+v", tc)
		} else {
			assert.NoError(t, err, "%+v", tc)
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
	require.NoError(t, err, "push to a registry that lags")
	desc, err := store.Resolve(t.Context(), "1.0.0")
	if assert.NoError(t, err, "tag 1.0.0") {
		assert.Equal(t, pushed.Digest, desc.Digest.String(), "tag 1.0.0")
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
	_, err := oras.Copy(t.Context(), from, "1.0", to, "1.0", oras.DefaultCopyOptions)
	require.NoError(t, err)
	src := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open})
	ctx := t.Context()
	first, err := src.Get(ctx, "svc")
	require.NoError(t, err)
	require.Equal(t, repo, first.Origin.Repository)
	require.NoError(t, src.SetRefs([]string{mirror + ":1.0"}))
	got, err := src.Get(ctx, "svc")
	require.NoError(t, err, "Get from the copy")
	require.Equal(t, mirror, got.Origin.Repository, "Get from the copy: want the build named for the mirror")
	require.Equal(t, desc.Digest.String(), got.Origin.ManifestDigest, "Get from the copy")
	require.Equal(t, repo, first.Origin.Repository, "Get from the copy changed the first build")
	_, err = src.GetBuild(ctx, got.Origin)
	require.NoError(t, err, "GetBuild of the origin Get gave")
	// The entry holds a copy of the cached build; it still pins it.
	src.mu.Lock()
	drop := evictions(src.builds, src.current, 0)
	src.mu.Unlock()
	assert.Empty(t, drop, "evictions: the build a reference serves was dropped")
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
	_, err := src.List(t.Context())
	require.NoError(t, err)
	src.open = open
	_, err = src.GetBuild(t.Context(), templates.Origin{Repository: repo, ManifestDigest: lost.Digest.String()})
	assert.ErrorIs(t, err, templates.ErrTemplateNotFound, "GetBuild with its layer gone")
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
	require.NoError(t, err)
	moved := reg.push(t, repo, templateFS("1.0.1", "new\n"), "1.0")
	require.NoError(t, src.SetRefs([]string{repo + ":1.0@" + moved.Digest.String()}))
	cur, err := src.Get(ctx, "svc")
	require.NoError(t, err, "after the move")
	require.Equal(t, "1.0.1", cur.Manifest.Version, "after the move")
	opens := reg.opens
	cached, err := src.GetBuild(ctx, old.Origin)
	if assert.NoError(t, err, "GetBuild(old)") {
		assert.Equal(t, old.Origin, cached.Origin, "GetBuild(old): want the cached old build")
	}
	assert.Equal(t, opens, reg.opens, "GetBuild of a cached build called the registry")

	// Another replica, which only ever saw the new build, fetches the old one.
	other := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open, Now: clk.now})
	_, err = other.List(ctx)
	require.NoError(t, err)
	got, err := other.GetBuild(ctx, old.Origin)
	require.NoError(t, err, "GetBuild on another replica")
	require.Equal(t, old.Digest, got.Digest, "GetBuild on another replica")
	require.Equal(t, old.Origin.ManifestDigest, got.Origin.ManifestDigest, "GetBuild on another replica")
	opens = reg.opens
	again, err := other.GetBuild(ctx, old.Origin)
	if assert.NoError(t, err, "GetBuild again") {
		assert.Equal(t, got.Origin, again.Origin, "GetBuild again")
	}
	assert.Equal(t, opens, reg.opens, "a fetched build wasn't cached")

	// The same manifest copied into another configured repository is the
	// cached build, named for the repository the preview recorded.
	copied := old.Origin
	copied.Repository = "registry.test/mirror/svc"
	require.NoError(t, src.SetRefs([]string{repo + ":1.0", copied.Repository + ":1.0"}))
	_, _ = src.List(ctx)
	mirrored, err := src.GetBuild(ctx, copied)
	if assert.NoError(t, err, "GetBuild from the mirror") {
		assert.Equal(t, old.Digest, mirrored.Digest, "GetBuild from the mirror: want the cached build")
		assert.Equal(t, copied.Repository, mirrored.Origin.Repository, "GetBuild from the mirror: want it named for the mirror")
	}
	assert.Equal(t, repo, old.Origin.Repository, "GetBuild from the mirror changed the cached build")
	require.NoError(t, src.SetRefs([]string{repo + ":1.0"}))
	_, _ = src.List(ctx)
	// A build of a template that isn't served, never.
	foreign := templates.Origin{Repository: "registry.test/acme/other", ManifestDigest: old.Origin.ManifestDigest}
	_, err = other.GetBuild(ctx, foreign)
	require.ErrorIs(t, err, templates.ErrTemplateNotFound, "GetBuild of an unserved template")
	_, err = other.GetBuild(ctx, templates.Origin{Repository: repo, ManifestDigest: "md5:x"})
	require.ErrorIs(t, err, templates.ErrTemplateNotFound, "GetBuild of a malformed digest")
	// A build deleted from the registry is not found, so the caller previews
	// again rather than retrying.
	_, err = other.GetBuild(ctx, templates.Origin{Repository: repo, ManifestDigest: digest.FromString("deleted").String()})
	require.ErrorIs(t, err, templates.ErrTemplateNotFound, "GetBuild of a build the registry doesn't have")
	// Moving the template to another repository revokes builds from the
	// old one, cached or not.
	require.NoError(t, src.SetRefs([]string{"registry.test/elsewhere/svc:1.0"}))
	_, _ = src.List(ctx)
	_, err = src.GetBuild(ctx, old.Origin)
	require.ErrorIs(t, err, templates.ErrTemplateNotFound, "GetBuild after the template moved repository")
	// Removing the package revokes it at once.
	require.NoError(t, src.SetRefs([]string{"registry.test/acme/other:2.0.0"}))
	_, _ = src.List(ctx)
	_, err = src.GetBuild(ctx, old.Origin)
	assert.ErrorIs(t, err, templates.ErrTemplateNotFound, "GetBuild after the package was removed")
}

// With several versions listed, a bare name gets the listed default, not the
// latest; another version is still requestable by version.
func TestSetPackagesDefaults(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	reg.push(t, repo, templateFS("1.0.0", "one\n"), "1.0.0")
	reg.push(t, repo, templateFS("2.0.0", "two\n"), "2.0.0")
	src := mustNew(t, Options{Open: reg.open, Now: clk.now})
	require.NoError(t, src.SetPackages([]Package{{Ref: repo + ":1.0.0", Default: true}, {Ref: repo + ":2.0.0"}}))
	ctx := t.Context()
	got, err := src.Get(ctx, "svc")
	require.NoError(t, err, "Get(svc)")
	require.Equal(t, "1.0.0", got.Manifest.Version, "Get(svc): want the default")
	require.True(t, src.IsDefault(got), "Get(svc): want the default")
	newer, err := src.Get(ctx, "svc@2.0.0")
	if assert.NoError(t, err, "Get(svc@2.0.0)") {
		assert.False(t, src.IsDefault(newer), "Get(svc@2.0.0): want 2.0.0, not the default")
	}
	list, err := src.List(ctx)
	if assert.NoError(t, err) {
		assert.Len(t, list, 2, "want both versions")
	}
	// The default moves.
	require.NoError(t, src.SetPackages([]Package{{Ref: repo + ":1.0.0"}, {Ref: repo + ":2.0.0", Default: true}}))
	got, err = src.Get(ctx, "svc")
	if assert.NoError(t, err, "after the default moved") {
		assert.Equal(t, "2.0.0", got.Manifest.Version, "after the default moved")
	}
}

// A change of references is published at once when no refresh is running:
// a removed package is gone from the very next read, before Run refreshes.
func TestSetPackagesPublishesAtOnce(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	reg.push(t, repo, templateFS("1.0.0", "one\n"), "1.0.0")
	src := mustNew(t, Options{Refs: []string{repo + ":1.0.0", "registry.test/acme/other:1.0.0"}, Open: reg.open, Now: clk.now})
	_, err := src.List(t.Context()) // the first refresh
	require.NoError(t, err)
	require.NoError(t, src.SetRefs([]string{"registry.test/acme/other:1.0.0"}))
	// The embedded Source's List: no refresh in between.
	got, err := src.Source.Get(t.Context(), "svc")
	assert.Error(t, err, "Get(svc) right after its package was removed = %v; want not found", got)
}

// --template-ref repeated with two versions of one template: a bare name
// gets the latest, whatever the order they were given in.
func TestSetRefsSeveralVersionsGetsLatest(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	reg.push(t, repo, templateFS("1.0.0", "one\n"), "1.0.0")
	reg.push(t, repo, templateFS("2.0.0", "two\n"), "2.0.0")
	src := mustNew(t, Options{Refs: []string{repo + ":2.0.0", repo + ":1.0.0"}, Open: reg.open, Now: clk.now})
	got, err := src.Get(t.Context(), "svc")
	require.NoError(t, err, "Get(svc)")
	require.Equal(t, "2.0.0", got.Manifest.Version, "Get(svc): want the latest as the default")
	require.True(t, src.IsDefault(got), "Get(svc): want the latest as the default")
	older, err := src.Get(t.Context(), "svc@1.0.0")
	if assert.NoError(t, err, "Get(svc@1.0.0)") {
		assert.False(t, src.IsDefault(older), "Get(svc@1.0.0): want 1.0.0, not the default")
	}
}

// PublishedRevision is the revision of the list reads are served from.
func TestPublishedRevision(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	reg.push(t, repo, templateFS("1.0.0", "one\n"), "1.0.0")
	src := mustNew(t, Options{Open: reg.open, Now: clk.now})
	require.NoError(t, src.SetPackagesAt(5, []Package{{Ref: repo + ":1.0.0", Default: true}}))
	_, err := src.List(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int64(5), src.PublishedRevision(), "PublishedRevision")
}

// A default that failed to load says so and what to do, never to wait.
func TestFailedDefaultSaysToNameAnotherVersion(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	reg.push(t, repo, templateFS("1.0.0", "one\n"), "1.0.0")
	src := mustNew(t, Options{Open: reg.open, Now: clk.now})
	require.NoError(t, src.SetPackages([]Package{{Ref: repo + ":1.0.0"}, {Ref: repo + ":9.9.9", Default: true}}))
	_, err := src.Get(t.Context(), "svc")
	require.ErrorIs(t, err, templates.ErrTemplateNotFound, "Get(svc) with a failed default")
	if assert.ErrorContains(t, err, "default version failed to load; name another version", "Get(svc) with a failed default") {
		assert.NotContains(t, err.Error(), "still loading", "Get(svc) with a failed default")
	}
	got, err := src.Get(t.Context(), "svc@1.0.0")
	if assert.NoError(t, err, "Get(svc@1.0.0)") {
		assert.Equal(t, "1.0.0", got.Manifest.Version, "Get(svc@1.0.0)")
	}
}

// A failed default with no other version listed doesn't send the agent to
// look for one.
func TestFailedOnlyDefaultHasNoVersionHint(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	src := mustNew(t, Options{Open: reg.open, Now: clk.now})
	require.NoError(t, src.SetPackages([]Package{{Ref: repo + ":9.9.9", Default: true}}))
	_, err := src.Get(t.Context(), "svc")
	if assert.ErrorContains(t, err, "default version failed to load", "Get(svc) with its only version failing") {
		assert.NotContains(t, err.Error(), "name another version", "Get(svc) with its only version failing")
	}
}

// A default moved off a failed version is loading, not failed, while a
// refresh holds back the new list's publish: in file mode too, where every
// list has revision 0.
func TestMovedDefaultIsLoadingUntilPublished(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	reg.push(t, repo, templateFS("1.0.0", "one\n"), "1.0.0")
	src := mustNew(t, Options{Open: reg.open, Now: clk.now})
	require.NoError(t, src.SetRefs([]string{repo + ":9.9.9"}))
	_, err := src.Get(t.Context(), "svc")
	require.ErrorContains(t, err, "default version failed to load", "Get(svc) with its default failing")
	src.refreshMu.Lock() // a refresh running, so the new list waits for it
	err = src.SetRefs([]string{repo + ":1.0.0"})
	src.refreshMu.Unlock()
	require.NoError(t, err)
	_, err = src.Source.Get(t.Context(), "svc")
	assert.ErrorContains(t, err, "still loading", "Get(svc) before the new list is published")
}

// A list that changes only other packages leaves a failed default failed,
// even before a refresh publishes it: the agent is told to name another
// version, not to wait.
func TestUnmovedDefaultStaysFailedUntilPublished(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	reg.push(t, repo, templateFS("1.0.0", "one\n"), "1.0.0")
	src := mustNew(t, Options{Open: reg.open, Now: clk.now})
	require.NoError(t, src.SetPackagesAt(1, []Package{{Ref: repo + ":9.9.9", Default: true}}))
	_, err := src.Get(t.Context(), "svc")
	require.ErrorContains(t, err, "default version failed to load", "Get(svc) with its default failing")
	src.refreshMu.Lock() // a refresh running, so the new list waits for it
	err = src.SetPackagesAt(2, []Package{{Ref: repo + ":9.9.9", Default: true}, {Ref: repo + ":1.0.0"}})
	src.refreshMu.Unlock()
	require.NoError(t, err)
	_, err = src.Source.Get(t.Context(), "svc")
	assert.ErrorContains(t, err, "default version failed to load", "Get(svc) with the same default before the new list is published: want its default failed")
}

func TestInspect(t *testing.T) {
	reg := &registryFake{}
	desc := reg.push(t, repo, templateFS("1.2.0", "x\n"), "1.2")
	got, err := Inspect(t.Context(), repo+":1.2", reg.open)
	require.NoError(t, err, "Inspect")
	require.Equal(t, "svc", got.Template, "Inspect")
	require.Equal(t, "1.2.0", got.Version, "Inspect")
	require.Equal(t, desc.Digest, got.Digest, "Inspect")
	require.Equal(t, repo+":1.2", got.Ref, "Inspect")
	reg.push(t, "registry.test/acme/impostor", templateFS("1.0.0", "x\n"), "1")
	_, err = Inspect(t.Context(), "registry.test/acme/impostor:1", reg.open)
	require.ErrorContains(t, err, `declares template "svc"`, "Inspect of a misnamed package")
	_, err = Inspect(t.Context(), repo+":9.9", reg.open)
	require.Error(t, err, "Inspect of a missing tag succeeded")
	b, err := FormatPackages([]string{repo + ":1.2"})
	require.NoError(t, err)
	refs, err := ParsePackages(b)
	if assert.NoError(t, err, "FormatPackages doesn't round-trip: %q", b) {
		assert.Equal(t, []string{repo + ":1.2"}, refs, "FormatPackages doesn't round-trip: %q", b)
	}
}

// A version that isn't its template's default, with the version the list
// records, loads only when asked for by it: listed as unloaded until then,
// fetched by the request, which waits for it.
func TestLoadsVersionsOnRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reg := &registryFake{}
		reg.push(t, repo, templateFS("1.0.0", "one\n"), "1.0.0")
		reg.push(t, repo, templateFS("2.0.0", "two\n"), "2.0.0")
		s, err := New(Options{Cache: newCache(t), AllowUnsigned: true, Open: reg.open})
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go s.Run(ctx)
		pushes := reg.opens
		require.NoError(t, s.SetPackages([]Package{
			{Ref: repo + ":1.0.0", Default: true, Version: "1.0.0"},
			{Ref: repo + ":2.0.0", Version: "2.0.0"},
			{Ref: repo + ":3.0.0", Version: "3.0.0"}, // never pushed
		}))
		synctest.Wait()

		list, err := s.List(t.Context())
		require.NoError(t, err)
		require.Len(t, list, 1, "before any request")
		assert.Equal(t, "1.0.0", list[0].Manifest.Version)
		assert.Equal(t, []templates.Unloaded{{Name: "svc", Version: "2.0.0"}, {Name: "svc", Version: "3.0.0"}}, s.Unloaded())
		assert.Equal(t, 1, reg.opens-pushes, "only the default was fetched")

		start := time.Now()
		got, err := s.Get(t.Context(), "svc@2.0.0")
		require.NoError(t, err, "on request")
		assert.Equal(t, "2.0.0", got.Manifest.Version)
		assert.Equal(t, []templates.Unloaded{{Name: "svc", Version: "3.0.0"}}, s.Unloaded(), "after the request")
		list, err = s.List(t.Context())
		require.NoError(t, err)
		assert.Len(t, list, 2, "after the request")

		// A version that fails to load says why, once its fetch has failed.
		_, err = s.Get(t.Context(), "svc@3.0.0")
		require.ErrorContains(t, err, "svc@3.0.0 failed to load")
		require.NotErrorIs(t, err, templates.ErrTemplateNotFound, "listed, so failed rather than not found")
		assert.NotContains(t, err.Error(), "still loading")
		assert.Empty(t, s.Unloaded(), "a failed version is no longer unloaded")
		_, err = s.Get(t.Context(), "svc@3.0.0")
		require.ErrorContains(t, err, "svc@3.0.0 failed to load", "asked again")
		// One not listed at all is refused at once, without waiting.
		_, err = s.Get(t.Context(), "svc@9.9.9")
		require.ErrorIs(t, err, templates.ErrTemplateNotFound)
		assert.Equal(t, time.Duration(0), time.Since(start), "no request waited on the clock")
	})
}

// A request for a version still loading gives up after loadWait, saying to
// try again, and the load carries on.
func TestLoadOnRequestWaitsAtMostLoadWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reg := &registryFake{}
		reg.push(t, repo, templateFS("1.0.0", "one\n"), "1.0.0")
		reg.push(t, "registry.test/slow/svc", templateFS("2.0.0", "two\n"), "2.0.0")
		release := make(chan struct{})
		open := func(repository string) (oras.Target, error) {
			if repository == "registry.test/slow/svc" {
				<-release
			}
			return reg.open(repository)
		}
		s, err := New(Options{Cache: newCache(t), AllowUnsigned: true, Open: open})
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go s.Run(ctx)
		require.NoError(t, s.SetPackages([]Package{
			{Ref: repo + ":1.0.0", Default: true, Version: "1.0.0"},
			{Ref: "registry.test/slow/svc:2.0.0", Version: "2.0.0"},
		}))
		synctest.Wait()

		start := time.Now()
		_, err = s.Get(t.Context(), "svc@2.0.0")
		require.ErrorContains(t, err, "svc@2.0.0 is still loading; try again shortly")
		assert.Equal(t, loadWait, time.Since(start))

		close(release)
		synctest.Wait()
		got, err := s.Get(t.Context(), "svc@2.0.0")
		require.NoError(t, err, "once loaded")
		assert.Equal(t, "2.0.0", got.Manifest.Version)
	})
}

// A request made while a refresh that read the earlier list runs survives
// that refresh's cleanup, so the next refresh loads the version.
func TestLoadOnRequestDuringARefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const slow = "registry.test/slow/other"
		reg := &registryFake{}
		reg.push(t, repo, templateFS("1.0.0", "one\n"), "1.0.0")
		reg.push(t, repo, templateFS("2.0.0", "two\n"), "2.0.0")
		reg.push(t, slow, otherFS(), "2.0.0")
		release := make(chan struct{})
		open := func(repository string) (oras.Target, error) {
			if repository == slow {
				<-release
			}
			return reg.open(repository)
		}
		s, err := New(Options{Cache: newCache(t), AllowUnsigned: true, Open: open})
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go s.Run(ctx)
		svc := Package{Ref: repo + ":1.0.0", Default: true, Version: "1.0.0"}
		require.NoError(t, s.SetPackages([]Package{svc}))
		synctest.Wait()
		// A refresh blocked fetching other, with a list without svc 2.0.0.
		other := Package{Ref: slow + ":2.0.0", Default: true, Version: "2.0.0"}
		require.NoError(t, s.SetPackages([]Package{svc, other}))
		synctest.Wait()
		require.NoError(t, s.SetPackages([]Package{svc, other, {Ref: repo + ":2.0.0", Version: "2.0.0"}}))
		done := make(chan error, 1)
		go func() {
			got, err := s.Get(t.Context(), "svc@2.0.0")
			if err == nil && got.Manifest.Version != "2.0.0" {
				err = fmt.Errorf("got %s", got.Manifest.Version)
			}
			done <- err
		}()
		synctest.Wait()
		close(release)
		require.NoError(t, <-done)
	})
}

// When a template's default failed, its versions loaded on request are
// still listed, and the error names them as the way out.
func TestFailedDefaultKeepsUnloadedVersionsListed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reg := &registryFake{}
		reg.push(t, repo, templateFS("2.0.0", "two\n"), "2.0.0")
		s, err := New(Options{Cache: newCache(t), AllowUnsigned: true, Open: reg.open})
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go s.Run(ctx)
		require.NoError(t, s.SetPackages([]Package{
			{Ref: repo + ":1.0.0", Default: true, Version: "1.0.0"}, // never pushed
			{Ref: repo + ":2.0.0", Version: "2.0.0"},
		}))
		synctest.Wait()

		list, err := s.List(t.Context())
		require.NoError(t, err, "a version is still to load on request")
		assert.Empty(t, list)
		assert.Equal(t, []templates.Unloaded{{Name: "svc", Version: "2.0.0"}}, s.Unloaded())
		_, err = s.Get(t.Context(), "svc")
		require.ErrorContains(t, err, "name another version")
	})
}

// A version loaded on request is found however the request spells it, as
// a loaded one is.
func TestLoadOnRequestMatchesVersionSpelling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reg := &registryFake{}
		reg.push(t, repo, templateFS("1.0.0", "one\n"), "1.0.0")
		reg.push(t, repo, templateFS("2.0.0", "two\n"), "2.0.0")
		s, err := New(Options{Cache: newCache(t), AllowUnsigned: true, Open: reg.open})
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go s.Run(ctx)
		require.NoError(t, s.SetPackages([]Package{
			{Ref: repo + ":1.0.0", Default: true, Version: "1.0.0"},
			{Ref: repo + ":2.0.0", Version: "2.0.0"},
		}))
		synctest.Wait()

		got, err := s.Get(t.Context(), "svc@v2.0.0")
		require.NoError(t, err, "requested as v2.0.0")
		assert.Equal(t, "2.0.0", got.Manifest.Version)
		assert.Empty(t, s.Unloaded())
	})
}
