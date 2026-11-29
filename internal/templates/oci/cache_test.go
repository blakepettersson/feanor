package oci

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/errdef"
	"oras.land/oras-go/v2/registry/remote/errcode"
)

func newCache(t *testing.T) *DiskCache {
	t.Helper()
	c, err := OpenDiskCache(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestOpenDiskCache(t *testing.T) {
	root := t.TempDir()
	// The root may be open to anyone (an emptyDir is 0777): only Feanor's
	// own subdirectory is checked.
	if err := os.Chmod(root, 0o777); err != nil { //nolint:gosec // G302: the open root the test is about
		t.Fatal(err)
	}
	c, err := OpenDiskCache(root)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(c.Dir())
	if err != nil || c.Dir() != filepath.Join(root, "feanor") {
		t.Fatalf("cache dir %s: %v", c.Dir(), err)
	}
	if runtime.GOOS == "windows" {
		return
	}
	if fi.Mode().Perm() != 0o700 {
		t.Errorf("cache dir mode %o; want 0700", fi.Mode().Perm())
	}
	if err := os.Chmod(c.Dir(), 0o750); err != nil { //nolint:gosec // G302: the too-open directory the test is about
		t.Fatal(err)
	}
	if _, err := OpenDiskCache(root); err == nil {
		t.Error("a cache directory open to the group was accepted")
	}

	notDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(notDir, "feanor"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenDiskCache(notDir); err == nil {
		t.Error("a file named feanor was accepted as the cache directory")
	}
	link := t.TempDir()
	if err := os.Symlink(t.TempDir(), filepath.Join(link, "feanor")); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenDiskCache(link); err == nil {
		t.Error("a symlink was accepted as the cache directory")
	}
	if _, err := OpenDiskCache(""); err == nil {
		t.Error("an empty root was accepted")
	}
}

// A restarted process serves what the disk cache holds while the registry
// is unreachable: by the tag's recorded digest for List and Get, and by
// manifest digest for GetBuild.
func TestDiskCacheServesWhenTheRegistryIsDown(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	reg.push(t, repo, templateFS("1.0.0", "cached\n"), "1.0")
	cache := newCache(t)
	first := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open, Now: clk.now, Cache: cache})
	want, err := first.Get(t.Context(), "svc")
	if err != nil {
		t.Fatal(err)
	}

	reg.down = true
	restarted := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open, Now: clk.now, Cache: cache})
	got, err := restarted.Get(t.Context(), "svc")
	if err != nil || got.Digest != want.Digest || got.Origin != want.Origin {
		t.Fatalf("Get with the registry down = %+v, %v; want the cached %s", got, err, want.Digest)
	}
	// It tries the registry again soon, not after a whole interval.
	e := restarted.current[repo+":1.0"]
	if e == nil || !e.next.Equal(clk.now().Add(errorRetry)) {
		t.Errorf("entry after serving from the cache = %+v; want a retry in %s", e, errorRetry)
	}

	other := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open, Now: clk.now, Cache: cache})
	_, _ = other.List(t.Context())
	other.builds = map[digest.Digest]*build{} // nothing in memory: only the disk
	if b, err := other.GetBuild(t.Context(), want.Origin); err != nil || b.Digest != want.Digest {
		t.Errorf("GetBuild with the registry down = %v, %v; want the cached build", b, err)
	}

	// Without a cache, nothing is served.
	bare := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open, Now: clk.now})
	if _, err := bare.Get(t.Context(), "svc"); err == nil {
		t.Error("served with the registry down and no cache")
	}
}

// A tampered entry fails like a tampered download: it is deleted and the
// package fetched again.
func TestDiskCacheRefetchesATamperedEntry(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	desc := reg.push(t, repo, templateFS("1.0.0", "honest\n"), "1.0")
	cache := newCache(t)
	first := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open, Now: clk.now, Cache: cache})
	want, err := first.Get(t.Context(), "svc")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(cache.Dir(), cache.entryDir(desc.Digest))
	blobs, err := filepath.Glob(filepath.Join(dir, "sha256-*"))
	if err != nil || len(blobs) < 2 {
		t.Fatalf("entry blobs %v, %v; want the manifest and the layer", blobs, err)
	}
	for _, b := range blobs {
		if err := os.WriteFile(b, []byte("tampered"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := cache.load(t.Context(), desc.Digest); err == nil {
		t.Fatal("a tampered entry loaded")
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("tampered entry not deleted: %v", err)
	}
	second := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open, Now: clk.now, Cache: cache})
	got, err := second.Get(t.Context(), "svc")
	if err != nil || got.Digest != want.Digest {
		t.Fatalf("after the tampered entry: %v, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(dir, entryFile)); err != nil {
		t.Errorf("not cached again: %v", err)
	}
}

// Writing an entry another process already wrote is no error, and leaves
// one entry and no temporary directory.
func TestDiskCacheSharedDirectory(t *testing.T) {
	root := t.TempDir()
	a, err := OpenDiskCache(root)
	if err != nil {
		t.Fatal(err)
	}
	b, err := OpenDiskCache(root)
	if err != nil {
		t.Fatal(err)
	}
	data := []byte(`{"schemaVersion":2}`)
	desc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, data)
	blobs := map[digest.Digest]recorded{desc.Digest: {desc: desc, data: data}}
	for _, c := range []*DiskCache{a, b} {
		if err := c.save(desc, blobs); err != nil {
			t.Fatalf("save: %v", err)
		}
	}
	entries, _ := os.ReadDir(filepath.Join(root, "feanor", "builds"))
	if len(entries) != 1 || entries[0].Name() != blobName(desc.Digest) {
		t.Errorf("builds dir holds %v; want only the one entry", entries)
	}
	if err := a.save(ocispec.Descriptor{Digest: digest.FromString("other")}, blobs); err == nil {
		t.Error("an entry without its manifest was saved")
	}
}

func TestLRUOverflow(t *testing.T) {
	t0 := time.Unix(0, 0)
	type it struct {
		n  string
		at time.Time
	}
	items := []it{{"c", t0.Add(3)}, {"a", t0.Add(1)}, {"d", t0.Add(4)}, {"b", t0.Add(2)}}
	at, name := func(i it) time.Time { return i.at }, func(i it) string { return i.n }
	if got := lruOverflow(slices.Clone(items), 4, at, name); got != nil {
		t.Errorf("within the limit: %v", got)
	}
	if got := lruOverflow(slices.Clone(items), 2, at, name); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("over the limit by 2: %v; want the two least recently used", got)
	}
}

func TestTagRecords(t *testing.T) {
	c := newCache(t)
	if _, ok := c.tag(repo, "1.0"); ok {
		t.Error("a tag nobody recorded was found")
	}
	d := digest.FromString("one")
	if err := c.recordTag(repo, "1.0", d); err != nil {
		t.Fatal(err)
	}
	if got, ok := c.tag(repo, "1.0"); !ok || got != d {
		t.Errorf("tag = %s, %v; want %s", got, ok, d)
	}
	if _, ok := c.tag(repo, "1.1"); ok {
		t.Error("another tag shares the record")
	}
	d2 := digest.FromString("two")
	if err := c.recordTag(repo, "1.0", d2); err != nil {
		t.Fatal(err)
	}
	if got, _ := c.tag(repo, "1.0"); got != d2 {
		t.Errorf("after the tag moved: %s; want %s", got, d2)
	}
}

// A signed package is cached with its signature, re-verified from disk
// against the trust policy in force now: it serves with the registry down,
// and not once the policy no longer trusts its signer.
func TestDiskCacheReverifiesSignedPackages(t *testing.T) {
	fs := newFakeSigstore(t)
	reg, clk := &registryFake{}, newClock()
	desc := reg.push(t, repo, templateFS("1.0.0", "signed\n"), "1.0.0")
	target, _ := reg.open(repo)
	fs.sign(target, desc, signature{subject: ciSubject, issuer: ghIssuer})
	trusted := Signer{Issuer: ghIssuer, SubjectRegExp: `^https://github\.com/acme/feanor-templates/`}
	cache := newCache(t)
	first := mustNewVerified(t, Options{Refs: []string{repo + ":1.0.0"}, Open: reg.open, Now: clk.now, Verifier: fs.verifier(trusted), Cache: cache})
	if _, err := first.Get(t.Context(), "svc"); err != nil {
		t.Fatal(err)
	}

	reg.down = true
	restarted := mustNewVerified(t, Options{Refs: []string{repo + ":1.0.0"}, Open: reg.open, Now: clk.now, Verifier: fs.verifier(trusted), Cache: cache})
	got, err := restarted.Get(t.Context(), "svc")
	if err != nil || got.Origin.Signer != ciSubject {
		t.Fatalf("signed package from the cache = %+v, %v; want it verified, signed by %s", got, err, ciSubject)
	}

	other := Signer{Issuer: ghIssuer, Subject: "https://github.com/someone/else/.github/workflows/a.yml@refs/heads/main"}
	stricter := mustNewVerified(t, Options{Refs: []string{repo + ":1.0.0"}, Open: reg.open, Now: clk.now, Verifier: fs.verifier(other), Cache: cache})
	if got, err := stricter.Get(t.Context(), "svc"); err == nil {
		t.Errorf("served %v from the cache under a policy that doesn't trust its signer", got)
	}
}

// A tag is recorded only once its build is served, so a release that
// doesn't load leaves the record on the last good build; and a registry
// that answers the tag is gone was reached, so the cache doesn't serve it.
func TestDiskCacheTagRecordFollowsServedBuilds(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	good := reg.push(t, repo, templateFS("1.0.0", "good\n"), "1.0")
	cache := newCache(t)
	src := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open, Now: clk.now, Cache: cache})
	if _, err := src.Get(t.Context(), "svc"); err != nil {
		t.Fatal(err)
	}
	// Another template pushed over the tag is refused for its name, by a
	// server that resolves the tag afresh.
	bad := reg.push(t, repo, otherFS(), "1.0")
	_, _ = mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open, Now: clk.now, Cache: cache}).Get(t.Context(), "svc")
	if got, ok := cache.tag(repo, "1.0"); !ok || got != good.Digest {
		t.Errorf("tag record = %s, %v; want the served %s, not the refused %s", got, ok, good.Digest, bad.Digest)
	}

	// A registry that has the repository but not the tag.
	empty := &registryFake{}
	gone := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: empty.open, Now: clk.now, Cache: cache})
	if got, err := gone.Get(t.Context(), "svc"); err == nil {
		t.Errorf("served %v from the cache for a tag the registry says is gone", got)
	}
}

// An index naming a blob by an invalid digest is broken, before the digest
// names a file.
func TestDiskCacheRefusesInvalidBlobDigests(t *testing.T) {
	c := newCache(t)
	data := []byte(`{"schemaVersion":2}`)
	desc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, data)
	if err := c.save(desc, map[digest.Digest]recorded{desc.Digest: {desc: desc, data: data}}); err != nil {
		t.Fatal(err)
	}
	idx := `{"manifest":{"mediaType":"` + desc.MediaType + `","digest":"` + desc.Digest.String() + `","size":` + strconv.FormatInt(desc.Size, 10) + `},` +
		`"blobs":[{"mediaType":"` + desc.MediaType + `","digest":"` + desc.Digest.String() + `","size":` + strconv.FormatInt(desc.Size, 10) + `},{"digest":"sha256:../../tags/x","size":1}]}`
	dir := filepath.Join(c.Dir(), c.entryDir(desc.Digest))
	if err := os.WriteFile(filepath.Join(dir, entryFile), []byte(idx), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.load(t.Context(), desc.Digest); !errors.Is(err, digest.ErrDigestInvalidFormat) && !errors.Is(err, digest.ErrDigestInvalidLength) {
		t.Errorf("load = %v; want an invalid digest", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("broken entry not deleted: %v", err)
	}
}

// A build loaded from disk is marked used there, so eviction keeps the
// builds being served even when they never leave memory.
func TestDiskCacheTouchesServedBuilds(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	desc := reg.push(t, repo, templateFS("1.0.0", "served\n"), "1.0")
	cache := newCache(t)
	cache.now = clk.now
	if _, err := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open, Now: clk.now, Cache: cache}).Get(t.Context(), "svc"); err != nil {
		t.Fatal(err)
	}
	// A restarted server, an hour on, loads it from disk.
	clk.advance(time.Hour)
	if _, err := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open, Now: clk.now, Cache: cache}).Get(t.Context(), "svc"); err != nil {
		t.Fatal(err)
	}
	fi, err := cache.root.Stat(cache.entryDir(desc.Digest))
	if err != nil || !fi.ModTime().Equal(clk.now()) {
		t.Errorf("entry used at %v, %v; want the restarted server's load at %v", fi.ModTime(), err, clk.now())
	}
}

// A long-running server marks the builds it serves as used on disk, at most
// every touchEvery, though it never fetches them again.
func TestDiskCacheKeepsServedBuildsWarm(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	desc := reg.push(t, repo, templateFS("1.0.0", "served\n"), "1.0")
	cache := newCache(t)
	cache.now = clk.now
	src := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open, Now: clk.now, Cache: cache})
	if _, err := src.Get(t.Context(), "svc"); err != nil {
		t.Fatal(err)
	}
	used := func() time.Time {
		t.Helper()
		fi, err := cache.root.Stat(cache.entryDir(desc.Digest))
		if err != nil {
			t.Fatal(err)
		}
		return fi.ModTime()
	}
	loaded := clk.now()
	clk.advance(touchEvery / 2)
	if _, err := src.Source.Get(t.Context(), "svc"); err != nil {
		t.Fatal(err)
	}
	if got := used(); !got.Equal(loaded) {
		t.Errorf("touched again within touchEvery: used at %v, want %v", got, loaded)
	}
	clk.advance(touchEvery)
	if _, err := src.Source.List(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := used(); !got.Equal(clk.now()) {
		t.Errorf("used at %v; want the read at %v", got, clk.now())
	}
}

// A server that started in an outage serves the disk's build for its tag and
// keeps retrying the registry; a retry still in the outage keeps that build,
// even when the disk's record has since moved to another.
func TestDiskCacheKeepsTheLastGoodBuildInAnOutage(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	cache := newCache(t)
	v1 := reg.push(t, repo, templateFS("1.0.0", "one\n"), "1.0")
	if _, err := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open, Now: clk.now, Cache: cache}).Get(t.Context(), "svc"); err != nil {
		t.Fatal(err)
	}
	reg.push(t, repo, templateFS("1.0.1", "two\n"), "1.0")
	if _, err := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open, Now: clk.now, Cache: cache}).Get(t.Context(), "svc"); err != nil {
		t.Fatal(err)
	}
	reg.down = true
	src := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open, Now: clk.now, Cache: cache})
	if got, err := src.Get(t.Context(), "svc"); err != nil || got.Manifest.Version != "1.0.1" {
		t.Fatalf("started in the outage: %v, %v; want the recorded 1.0.1", got, err)
	}
	// The record names v1 again (another process, or a failed write).
	if err := cache.recordTag(repo, "1.0", v1.Digest); err != nil {
		t.Fatal(err)
	}
	before := reg.opens
	clk.advance(errorRetry)
	if got, err := src.Get(t.Context(), "svc"); err != nil || got.Manifest.Version != "1.0.1" {
		t.Errorf("retried in the outage: %v, %v; want the last good 1.0.1", got, err)
	}
	if reg.opens == before {
		t.Error("a build served from the disk cache didn't retry the registry")
	}
}

func TestRegistryAnswered(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{errdef.ErrNotFound, true},
		{fmt.Errorf("resolve: %w", &errcode.ErrorResponse{StatusCode: http.StatusForbidden}), true},
		{&errcode.ErrorResponse{StatusCode: http.StatusUnauthorized}, true},
		{&errcode.ErrorResponse{StatusCode: http.StatusServiceUnavailable}, false},
		{&errcode.ErrorResponse{StatusCode: http.StatusTooManyRequests}, false},
		{&errcode.ErrorResponse{StatusCode: http.StatusRequestTimeout}, false},
		{fmt.Errorf("resolve: %w", errdef.ErrNotFound), true},
		{errors.New("dial tcp: connection refused"), false},
		{context.DeadlineExceeded, false},
	} {
		if got := registryAnswered(tc.err); got != tc.want {
			t.Errorf("registryAnswered(%v) = %v; want %v", tc.err, got, tc.want)
		}
	}
}

// An entry left without its index is deleted, so the build can be cached
// again.
func TestDiskCacheReplacesAnEntryWithoutIndex(t *testing.T) {
	c := newCache(t)
	data := []byte(`{"schemaVersion":2}`)
	desc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, data)
	if err := c.root.Mkdir(c.entryDir(desc.Digest), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := c.load(t.Context(), desc.Digest); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Errorf("load of an entry without index: %v; want it reported broken", err)
	}
	// Not empty: a rename replaces an empty directory by itself, so only a
	// leftover file makes save delete what is there.
	if err := c.root.Mkdir(c.entryDir(desc.Digest), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := c.root.WriteFile(filepath.Join(c.entryDir(desc.Digest), "leftover"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.save(desc, map[digest.Digest]recorded{desc.Digest: {desc: desc, data: data}}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.root.Stat(filepath.Join(c.entryDir(desc.Digest), entryFile)); err != nil {
		t.Errorf("save over an entry without index didn't write one: %v", err)
	}
}

// A tag record whose build is no longer cached is deleted on eviction; one
// whose build is cached is kept.
func TestDiskCacheEvictsOrphanTagRecords(t *testing.T) {
	c := newCache(t)
	data := []byte(`{"schemaVersion":2}`)
	desc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, data)
	if err := c.save(desc, map[digest.Digest]recorded{desc.Digest: {desc: desc, data: data}}); err != nil {
		t.Fatal(err)
	}
	if err := c.recordTag(repo, "1.0", digest.FromString("gone")); err != nil {
		t.Fatal(err)
	}
	if err := c.recordTag(repo, "2.0", desc.Digest); err != nil {
		t.Fatal(err)
	}
	c.evict()
	if _, ok := c.tag(repo, "1.0"); ok {
		t.Error("a tag record naming an uncached build survived eviction")
	}
	if got, ok := c.tag(repo, "2.0"); !ok || got != desc.Digest {
		t.Errorf("tag record of a cached build = %s, %v; want %s kept", got, ok, desc.Digest)
	}
}
