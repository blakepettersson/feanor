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
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/errdef"
	"oras.land/oras-go/v2/registry/remote/errcode"

	"github.com/blakepettersson/feanor/internal/templates"
)

func newCache(t *testing.T) *DiskCache {
	t.Helper()
	c, err := OpenDiskCache(t.TempDir())
	require.NoError(t, err)
	return c
}

func TestOpenDiskCache(t *testing.T) {
	root := t.TempDir()
	// The root may be open to anyone (an emptyDir is 0777): only Feanor's
	// own subdirectory is checked.
	require.NoError(t, os.Chmod(root, 0o777)) //nolint:gosec // G302: the open root the test is about
	c, err := OpenDiskCache(root)
	require.NoError(t, err)
	fi, err := os.Stat(c.Dir())
	require.NoError(t, err)
	require.Equal(t, filepath.Join(root, "feanor"), c.Dir(), "cache dir")
	if runtime.GOOS == "windows" {
		return
	}
	assert.Equal(t, os.FileMode(0o700), fi.Mode().Perm(), "cache dir mode")
	require.NoError(t, os.Chmod(c.Dir(), 0o750)) //nolint:gosec // G302: the too-open directory the test is about
	_, err = OpenDiskCache(root)
	require.Error(t, err, "a cache directory open to the group was accepted")

	notDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(notDir, "feanor"), nil, 0o600))
	_, err = OpenDiskCache(notDir)
	require.Error(t, err, "a file named feanor was accepted as the cache directory")
	link := t.TempDir()
	require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(link, "feanor")))
	_, err = OpenDiskCache(link)
	require.Error(t, err, "a symlink was accepted as the cache directory")
	_, err = OpenDiskCache("")
	assert.Error(t, err, "an empty root was accepted")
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
	require.NoError(t, err)

	reg.down = true
	restarted := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open, Now: clk.now, Cache: cache})
	got, err := restarted.Get(t.Context(), "svc")
	require.NoError(t, err, "Get with the registry down")
	require.Equal(t, want.Digest, got.Digest, "Get with the registry down: want the cached build")
	require.Equal(t, want.Origin, got.Origin, "Get with the registry down: want the cached build")
	// It tries the registry again soon, not after a whole interval.
	e := restarted.current[repo+":1.0"]
	if assert.NotNil(t, e, "entry after serving from the cache") {
		assert.WithinDuration(t, clk.now().Add(errorRetry), e.next, 0, "entry after serving from the cache: want a retry in %s", errorRetry)
	}

	other := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open, Now: clk.now, Cache: cache})
	_, _ = other.List(t.Context())
	other.builds = map[digest.Digest]*build{} // nothing in memory: only the disk
	b, err := other.GetBuild(t.Context(), want.Origin)
	if assert.NoError(t, err, "GetBuild with the registry down") {
		assert.Equal(t, want.Digest, b.Digest, "GetBuild with the registry down: want the cached build")
	}

	// From a cache that keeps nothing between runs (--no-cache), nothing is
	// served.
	fresh := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open, Now: clk.now, Cache: newCache(t)})
	_, err = fresh.Get(t.Context(), "svc")
	assert.Error(t, err, "served with the registry down from an empty cache")
}

// A tampered entry fails like a tampered download: it is deleted and the
// package fetched again.
func TestDiskCacheRefetchesATamperedEntry(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	desc := reg.push(t, repo, templateFS("1.0.0", "honest\n"), "1.0")
	cache := newCache(t)
	first := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open, Now: clk.now, Cache: cache})
	want, err := first.Get(t.Context(), "svc")
	require.NoError(t, err)
	dir := filepath.Join(cache.Dir(), cache.entryDir(desc.Digest))
	blobs, err := filepath.Glob(filepath.Join(dir, "sha256-*"))
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(blobs), 2, "entry blobs %v: want the manifest and the layer", blobs)
	for _, b := range blobs {
		require.NoError(t, os.WriteFile(b, []byte("tampered"), 0o600))
	}
	_, err = cache.load(t.Context(), desc.Digest)
	require.Error(t, err, "a tampered entry loaded")
	_, err = os.Stat(dir)
	require.ErrorIs(t, err, os.ErrNotExist, "tampered entry not deleted")
	second := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open, Now: clk.now, Cache: cache})
	got, err := second.Get(t.Context(), "svc")
	require.NoError(t, err, "after the tampered entry")
	require.Equal(t, want.Digest, got.Digest, "after the tampered entry")
	_, err = os.Stat(filepath.Join(dir, entryFile))
	assert.NoError(t, err, "not cached again")
}

// Writing an entry another process already wrote is no error, and leaves
// one entry and no temporary directory.
func TestDiskCacheSharedDirectory(t *testing.T) {
	root := t.TempDir()
	a, err := OpenDiskCache(root)
	require.NoError(t, err)
	b, err := OpenDiskCache(root)
	require.NoError(t, err)
	data := []byte(`{"schemaVersion":2}`)
	desc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, data)
	blobs := map[digest.Digest]recorded{desc.Digest: {desc: desc, data: data}}
	for _, c := range []*DiskCache{a, b} {
		require.NoError(t, c.save(desc, blobs), "save")
	}
	entries, _ := os.ReadDir(filepath.Join(root, "feanor", "builds"))
	if assert.Len(t, entries, 1, "builds dir: want only the one entry") {
		assert.Equal(t, blobName(desc.Digest), entries[0].Name(), "builds dir: want only the one entry")
	}
	assert.Error(t, a.save(ocispec.Descriptor{Digest: digest.FromString("other")}, blobs), "an entry without its manifest was saved")
}

func TestLRUOverflow(t *testing.T) {
	t0 := time.Unix(0, 0)
	type it struct {
		n  string
		at time.Time
	}
	items := []it{{"c", t0.Add(3)}, {"a", t0.Add(1)}, {"d", t0.Add(4)}, {"b", t0.Add(2)}}
	at, name := func(i it) time.Time { return i.at }, func(i it) string { return i.n }
	assert.Nil(t, lruOverflow(slices.Clone(items), 4, at, name), "within the limit")
	assert.Equal(t, []string{"a", "b"}, lruOverflow(slices.Clone(items), 2, at, name), "over the limit by 2: want the two least recently used")
}

func TestTagRecords(t *testing.T) {
	c := newCache(t)
	_, ok := c.tag(repo, "1.0")
	assert.False(t, ok, "a tag nobody recorded was found")
	d := digest.FromString("one")
	require.NoError(t, c.recordTag(repo, "1.0", d))
	got, ok := c.tag(repo, "1.0")
	assert.True(t, ok, "tag")
	assert.Equal(t, d, got, "tag")
	_, ok = c.tag(repo, "1.1")
	assert.False(t, ok, "another tag shares the record")
	d2 := digest.FromString("two")
	require.NoError(t, c.recordTag(repo, "1.0", d2))
	got, _ = c.tag(repo, "1.0")
	assert.Equal(t, d2, got, "after the tag moved")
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
	_, err := first.Get(t.Context(), "svc")
	require.NoError(t, err)

	reg.down = true
	restarted := mustNewVerified(t, Options{Refs: []string{repo + ":1.0.0"}, Open: reg.open, Now: clk.now, Verifier: fs.verifier(trusted), Cache: cache})
	got, err := restarted.Get(t.Context(), "svc")
	require.NoError(t, err, "signed package from the cache")
	require.Equal(t, ciSubject, got.Origin.Signer, "signed package from the cache: want it verified")

	other := Signer{Issuer: ghIssuer, Subject: "https://github.com/someone/else/.github/workflows/a.yml@refs/heads/main"}
	stricter := mustNewVerified(t, Options{Refs: []string{repo + ":1.0.0"}, Open: reg.open, Now: clk.now, Verifier: fs.verifier(other), Cache: cache})
	served, err := stricter.Get(t.Context(), "svc")
	assert.Error(t, err, "served %v from the cache under a policy that doesn't trust its signer", served)
}

// A tag is recorded only once its build is served, so a release that
// doesn't load leaves the record on the last good build; and a registry
// that answers the tag is gone was reached, so the cache doesn't serve it.
func TestDiskCacheTagRecordFollowsServedBuilds(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	good := reg.push(t, repo, templateFS("1.0.0", "good\n"), "1.0")
	cache := newCache(t)
	src := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open, Now: clk.now, Cache: cache})
	_, err := src.Get(t.Context(), "svc")
	require.NoError(t, err)
	// Another template pushed over the tag is refused for its name, by a
	// server that resolves the tag afresh.
	bad := reg.push(t, repo, otherFS(), "1.0")
	_, _ = mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open, Now: clk.now, Cache: cache}).Get(t.Context(), "svc")
	recorded, ok := cache.tag(repo, "1.0")
	assert.True(t, ok, "tag record")
	assert.Equal(t, good.Digest, recorded, "tag record: want the served build, not the refused %s", bad.Digest)

	// A registry that has the repository but not the tag.
	empty := &registryFake{}
	gone := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: empty.open, Now: clk.now, Cache: cache})
	served, err := gone.Get(t.Context(), "svc")
	assert.Error(t, err, "served %v from the cache for a tag the registry says is gone", served)
}

// An index naming a blob by an invalid digest is broken, before the digest
// names a file.
func TestDiskCacheRefusesInvalidBlobDigests(t *testing.T) {
	c := newCache(t)
	data := []byte(`{"schemaVersion":2}`)
	desc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, data)
	require.NoError(t, c.save(desc, map[digest.Digest]recorded{desc.Digest: {desc: desc, data: data}}))
	idx := `{"manifest":{"mediaType":"` + desc.MediaType + `","digest":"` + desc.Digest.String() + `","size":` + strconv.FormatInt(desc.Size, 10) + `},` +
		`"blobs":[{"mediaType":"` + desc.MediaType + `","digest":"` + desc.Digest.String() + `","size":` + strconv.FormatInt(desc.Size, 10) + `},{"digest":"sha256:../../tags/x","size":1}]}`
	dir := filepath.Join(c.Dir(), c.entryDir(desc.Digest))
	require.NoError(t, os.WriteFile(filepath.Join(dir, entryFile), []byte(idx), 0o600))
	_, err := c.load(t.Context(), desc.Digest)
	assert.True(t, errors.Is(err, digest.ErrDigestInvalidFormat) || errors.Is(err, digest.ErrDigestInvalidLength), "load = %v; want an invalid digest", err)
	_, err = os.Stat(dir)
	assert.ErrorIs(t, err, os.ErrNotExist, "broken entry not deleted")
}

// A build loaded from disk is marked used there, so eviction keeps the
// builds being served even when they never leave memory.
func TestDiskCacheTouchesServedBuilds(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	desc := reg.push(t, repo, templateFS("1.0.0", "served\n"), "1.0")
	cache := newCache(t)
	cache.now = clk.now
	_, err := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open, Now: clk.now, Cache: cache}).Get(t.Context(), "svc")
	require.NoError(t, err)
	// A restarted server, an hour on, loads it from disk.
	clk.advance(time.Hour)
	_, err = mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open, Now: clk.now, Cache: cache}).Get(t.Context(), "svc")
	require.NoError(t, err)
	fi, err := cache.root.Stat(cache.entryDir(desc.Digest))
	if assert.NoError(t, err) {
		assert.WithinDuration(t, clk.now(), fi.ModTime(), 0, "entry used: want the restarted server's load")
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
	_, err := src.Get(t.Context(), "svc")
	require.NoError(t, err)
	used := func() time.Time {
		t.Helper()
		fi, err := cache.root.Stat(cache.entryDir(desc.Digest))
		require.NoError(t, err)
		return fi.ModTime()
	}
	loaded := clk.now()
	clk.advance(touchEvery / 2)
	_, err = src.Source.Get(t.Context(), "svc")
	require.NoError(t, err)
	assert.WithinDuration(t, loaded, used(), 0, "touched again within touchEvery")
	clk.advance(touchEvery)
	_, err = src.Source.List(t.Context())
	require.NoError(t, err)
	assert.WithinDuration(t, clk.now(), used(), 0, "used: want the read")
}

// A server that started in an outage serves the disk's build for its tag and
// keeps retrying the registry; a retry still in the outage keeps that build,
// even when the disk's record has since moved to another.
func TestDiskCacheKeepsTheLastGoodBuildInAnOutage(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	cache := newCache(t)
	v1 := reg.push(t, repo, templateFS("1.0.0", "one\n"), "1.0")
	_, err := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open, Now: clk.now, Cache: cache}).Get(t.Context(), "svc")
	require.NoError(t, err)
	reg.push(t, repo, templateFS("1.0.1", "two\n"), "1.0")
	_, err = mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open, Now: clk.now, Cache: cache}).Get(t.Context(), "svc")
	require.NoError(t, err)
	reg.down = true
	src := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open, Now: clk.now, Cache: cache})
	got, err := src.Get(t.Context(), "svc")
	require.NoError(t, err, "started in the outage")
	require.Equal(t, "1.0.1", got.Manifest.Version, "started in the outage: want the recorded 1.0.1")
	// The record names v1 again (another process, or a failed write).
	require.NoError(t, cache.recordTag(repo, "1.0", v1.Digest))
	before := reg.opens
	clk.advance(errorRetry)
	got, err = src.Get(t.Context(), "svc")
	if assert.NoError(t, err, "retried in the outage") {
		assert.Equal(t, "1.0.1", got.Manifest.Version, "retried in the outage: want the last good 1.0.1")
	}
	assert.NotEqual(t, before, reg.opens, "a build served from the disk cache didn't retry the registry")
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
		assert.Equal(t, tc.want, registryAnswered(tc.err), "registryAnswered(%v)", tc.err)
	}
}

// An entry left without its index is deleted, so the build can be cached
// again.
func TestDiskCacheReplacesAnEntryWithoutIndex(t *testing.T) {
	c := newCache(t)
	data := []byte(`{"schemaVersion":2}`)
	desc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, data)
	require.NoError(t, c.root.Mkdir(c.entryDir(desc.Digest), 0o700))
	_, err := c.load(t.Context(), desc.Digest)
	if assert.Error(t, err, "load of an entry without index: want it reported broken") {
		assert.NotErrorIs(t, err, fs.ErrNotExist, "load of an entry without index: want it reported broken")
	}
	// Not empty: a rename replaces an empty directory by itself, so only a
	// leftover file makes save delete what is there.
	require.NoError(t, c.root.Mkdir(c.entryDir(desc.Digest), 0o700))
	require.NoError(t, c.root.WriteFile(filepath.Join(c.entryDir(desc.Digest), "leftover"), []byte("x"), 0o600))
	require.NoError(t, c.save(desc, map[digest.Digest]recorded{desc.Digest: {desc: desc, data: data}}))
	_, err = c.root.Stat(filepath.Join(c.entryDir(desc.Digest), entryFile))
	assert.NoError(t, err, "save over an entry without index didn't write one")
}

// A tag record whose build is no longer cached is deleted on eviction; one
// whose build is cached is kept.
func TestDiskCacheEvictsOrphanTagRecords(t *testing.T) {
	c := newCache(t)
	data := []byte(`{"schemaVersion":2}`)
	desc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, data)
	require.NoError(t, c.save(desc, map[digest.Digest]recorded{desc.Digest: {desc: desc, data: data}}))
	require.NoError(t, c.recordTag(repo, "1.0", digest.FromString("gone")))
	require.NoError(t, c.recordTag(repo, "2.0", desc.Digest))
	c.evict()
	_, ok := c.tag(repo, "1.0")
	assert.False(t, ok, "a tag record naming an uncached build survived eviction")
	got, ok := c.tag(repo, "2.0")
	assert.True(t, ok, "tag record of a cached build: want it kept")
	assert.Equal(t, desc.Digest, got, "tag record of a cached build: want it kept")
}

// A build's files aren't held in memory: List's templates and the cached
// builds have none, and each Get reads them from the disk cache, checked
// against the build's content digest.
func TestBuildFilesAreReadFromDisk(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	desc := reg.push(t, repo, templateFS("1.0.0", "from disk\n"), "1.0")
	cache := newCache(t)
	src := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open, Now: clk.now, Cache: cache})
	list, err := src.List(t.Context())
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Nil(t, list[0].FS, "List's template holds its files")
	for d, b := range src.builds {
		assert.Nil(t, b.tpl.FS, "cached build %s holds its files", d)
	}
	got, err := src.Get(t.Context(), "svc")
	require.NoError(t, err)
	readme, err := fs.ReadFile(got.FS, "files/README.md.tmpl")
	require.NoError(t, err, "Get's files")
	assert.Equal(t, "from disk\n", string(readme), "Get's files")
	assert.True(t, cache.inUse()[desc.Digest], "a served build isn't kept from eviction")

	// Files that don't match the build's content digest are refused, and
	// the entry deleted.
	_, err = src.readFiles(t.Context(), desc.Digest, "sha256:"+digest.FromString("another build").Encoded())
	require.ErrorContains(t, err, "its files have digest")
	_, err = os.Stat(filepath.Join(cache.Dir(), cache.entryDir(desc.Digest)))
	require.ErrorIs(t, err, fs.ErrNotExist, "mismatched entry not deleted")

	// With the entry gone, no request holding the files and the registry
	// down, nothing in memory stands in.
	forgetFiles(src.Source)
	reg.down = true
	_, err = src.Source.Get(t.Context(), "svc")
	require.Error(t, err, "Get with its files neither on disk nor in the registry")
	list, err = src.Source.List(t.Context())
	require.NoError(t, err)
	assert.Len(t, list, 1, "a build whose files are lost is still listed")
}

// A served build the disk cache has lost, evicted by another process
// sharing it or tampered with, is fetched again by digest, cached again,
// and served with its own files.
func TestBuildFilesLostFromDiskAreFetchedAgain(t *testing.T) {
	for _, tc := range []struct {
		name string
		lose func(t *testing.T, entry string)
	}{
		{"evicted", func(t *testing.T, entry string) {
			t.Helper()
			require.NoError(t, os.RemoveAll(entry))
		}},
		{"tampered", func(t *testing.T, entry string) {
			t.Helper()
			blobs, err := filepath.Glob(filepath.Join(entry, "sha256-*"))
			require.NoError(t, err)
			require.NotEmpty(t, blobs)
			for _, b := range blobs {
				require.NoError(t, os.WriteFile(b, []byte("tampered"), 0o600))
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg, clk := &registryFake{}, newClock()
			desc := reg.push(t, repo, templateFS("1.0.0", "honest\n"), "1.0")
			cache := newCache(t)
			src := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open, Now: clk.now, Cache: cache})
			_, err := src.Get(t.Context(), "svc")
			require.NoError(t, err)
			entry := filepath.Join(cache.Dir(), cache.entryDir(desc.Digest))
			tc.lose(t, entry)
			forgetFiles(src.Source)

			opens := reg.opens
			got, err := src.Source.Get(t.Context(), "svc")
			require.NoError(t, err)
			readme, err := fs.ReadFile(got.FS, "files/README.md.tmpl")
			require.NoError(t, err)
			assert.Equal(t, "honest\n", string(readme))
			assert.Greater(t, reg.opens, opens, "not fetched again")
			_, err = os.Stat(filepath.Join(entry, entryFile))
			assert.NoError(t, err, "not cached again")
		})
	}
}

// A package that can't be cached isn't served: its files would have nowhere
// to be read from.
func TestUncacheablePackageIsNotServed(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory this user can't write")
	}
	reg, clk := &registryFake{}, newClock()
	reg.push(t, repo, templateFS("1.0.0", "x\n"), "1.0")
	cache := newCache(t)
	builds := filepath.Join(cache.Dir(), buildsDir)
	require.NoError(t, os.Chmod(builds, 0o500))       //nolint:gosec // a directory: read and search, no write
	t.Cleanup(func() { _ = os.Chmod(builds, 0o700) }) //nolint:gosec // a directory, as OpenDiskCache makes it
	src := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open, Now: clk.now, Cache: cache})
	_, err := src.Get(t.Context(), "svc")
	require.ErrorContains(t, err, "caching on disk")
}

func TestOpenTempDiskCache(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	c, remove, err := OpenTempDiskCache()
	require.NoError(t, err)
	fi, err := os.Stat(c.Dir())
	require.NoError(t, err)
	assert.True(t, fi.IsDir(), "cache directory")
	remove()
	_, err = os.Stat(filepath.Dir(c.Dir()))
	assert.ErrorIs(t, err, fs.ErrNotExist, "temporary directory not removed")
}

// Eviction keeps the builds a Source holds, however long since they were
// marked used: their files are read from the cache for each request.
func TestDiskCacheEvictionKeepsBuildsInUse(t *testing.T) {
	for _, tc := range []struct {
		name string
		kept bool
	}{
		{"in use", true},
		{"not in use", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCache(t)
			save := func(s string) digest.Digest {
				data := []byte(`{"schemaVersion":2,"n":"` + s + `"}`)
				desc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, data)
				require.NoError(t, c.save(desc, map[digest.Digest]recorded{desc.Digest: {desc: desc, data: data}}))
				return desc.Digest
			}
			served := save("served")
			old := time.Now().Add(-24 * time.Hour)
			require.NoError(t, c.root.Chtimes(c.entryDir(served), old, old))
			if tc.kept {
				c.inUse = func() map[digest.Digest]bool { return map[digest.Digest]bool{served: true} }
			}
			for i := range maxCacheEntries {
				save(fmt.Sprint(i))
			}
			_, err := c.root.Stat(c.entryDir(served))
			if tc.kept {
				require.NoError(t, err, "a build in use was evicted")
			} else {
				require.ErrorIs(t, err, fs.ErrNotExist, "the least recently used build wasn't evicted")
			}
			entries, err := os.ReadDir(filepath.Join(c.Dir(), buildsDir))
			require.NoError(t, err)
			assert.Len(t, entries, maxCacheEntries, "entries on disk")
		})
	}
}

// Concurrent requests for a build the disk cache lost share one download.
func TestBuildFilesLostFromDiskAreFetchedOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reg, clk := &registryFake{}, newClock()
		desc := reg.push(t, repo, templateFS("1.0.0", "honest\n"), "1.0")
		var (
			mu      sync.Mutex
			release chan struct{}
		)
		open := func(repository string) (oras.Target, error) {
			mu.Lock()
			wait := release
			mu.Unlock()
			if wait != nil {
				<-wait
			}
			return reg.open(repository)
		}
		cache := newCache(t)
		src := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: open, Now: clk.now, Cache: cache})
		_, err := src.Get(t.Context(), "svc")
		require.NoError(t, err)
		require.NoError(t, os.RemoveAll(filepath.Join(cache.Dir(), cache.entryDir(desc.Digest))))
		forgetFiles(src.Source)

		mu.Lock()
		release = make(chan struct{})
		mu.Unlock()
		opens := reg.opens
		const n = 4
		errs := make(chan error, n)
		for range n {
			go func() {
				_, err := src.Source.Get(t.Context(), "svc")
				errs <- err
			}()
		}
		synctest.Wait()
		close(release)
		for range n {
			require.NoError(t, <-errs)
		}
		assert.Equal(t, opens+1, reg.opens, "registry opens for %d concurrent requests", n)
	})
}

// A request cancelled while waiting for a lost build's download returns at
// once, though the download goes on for others; and a download from one
// repository isn't shared with a request for another.
func TestFetchAgainReturnsOnCancelAndKeysByRepository(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reg, clk := &registryFake{}, newClock()
		desc := reg.push(t, repo, templateFS("1.0.0", "honest\n"), "1.0")
		var (
			mu      sync.Mutex
			release chan struct{}
		)
		open := func(repository string) (oras.Target, error) {
			mu.Lock()
			wait := release
			mu.Unlock()
			if wait != nil && repository == repo {
				<-wait
			}
			return reg.open(repository)
		}
		cache := newCache(t)
		src := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: open, Now: clk.now, Cache: cache})
		_, err := src.Get(t.Context(), "svc")
		require.NoError(t, err)
		require.NoError(t, os.RemoveAll(filepath.Join(cache.Dir(), cache.entryDir(desc.Digest))))
		forgetFiles(src.Source)

		mu.Lock()
		release = make(chan struct{})
		mu.Unlock()
		ctx, cancel := context.WithCancel(t.Context())
		errs := make(chan error, 1)
		go func() { errs <- src.fetchAgain(ctx, parseRef(repo+"@"+desc.Digest.String()), desc.Digest) }()
		synctest.Wait()
		cancel()
		synctest.Wait()
		select {
		case err := <-errs:
			require.ErrorIs(t, err, context.Canceled, "cancelled leader")
		default:
			t.Fatal("a cancelled request waited for the download")
		}

		// Another repository, not blocked, gets its own download: its
		// error, not the blocked one's wait.
		err = src.fetchAgain(t.Context(), parseRef("registry.test/acme/elsewhere/svc@"+desc.Digest.String()), desc.Digest)
		require.ErrorIs(t, err, templates.ErrTemplateNotFound, "another repository's download")

		close(release)
		synctest.Wait()
		_, err = os.Stat(filepath.Join(cache.Dir(), cache.entryDir(desc.Digest), entryFile))
		require.NoError(t, err, "the download didn't finish for others")
	})
}

// A blob the file system fails to read (here, permission denied) leaves
// the entry in place: a passing failure mustn't delete the only copy.
func TestDiskCacheKeepsEntryOnReadFailure(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a file this user can't read")
	}
	reg, clk := &registryFake{}, newClock()
	desc := reg.push(t, repo, templateFS("1.0.0", "x\n"), "1.0")
	cache := newCache(t)
	_, err := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open, Now: clk.now, Cache: cache}).Get(t.Context(), "svc")
	require.NoError(t, err)
	entry := filepath.Join(cache.Dir(), cache.entryDir(desc.Digest))
	blob := filepath.Join(entry, blobName(desc.Digest))
	require.NoError(t, os.Chmod(blob, 0o000))
	t.Cleanup(func() { _ = os.Chmod(blob, 0o600) })
	_, err = cache.read(t.Context(), desc.Digest)
	require.Error(t, err)
	require.NotErrorIs(t, err, fs.ErrNotExist, "an unreadable entry read as missing")
	require.NoError(t, os.Chmod(blob, 0o600))
	_, err = cache.read(t.Context(), desc.Digest)
	assert.NoError(t, err, "entry deleted on a read failure")
}

// Saving over an entry the file system can't read replaces it: read keeps
// such an entry, so without this a fetch would never repair it.
func TestDiskCacheSaveReplacesUnreadableEntry(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a file this user can't read")
	}
	c := newCache(t)
	data := []byte(`{"schemaVersion":2}`)
	desc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, data)
	blobs := map[digest.Digest]recorded{desc.Digest: {desc: desc, data: data}}
	require.NoError(t, c.save(desc, blobs), "first save")
	blob := filepath.Join(c.Dir(), c.entryDir(desc.Digest), blobName(desc.Digest))
	require.NoError(t, os.Chmod(blob, 0o000))
	t.Cleanup(func() { _ = os.Chmod(blob, 0o600) })
	_, err := c.read(t.Context(), desc.Digest)
	require.Error(t, err, "read of an unreadable blob")
	require.NoError(t, c.save(desc, blobs), "second save")
	_, err = c.read(t.Context(), desc.Digest)
	assert.NoError(t, err, "unreadable entry not replaced")
}

// Requests rendering a build at the same time share one copy of its files,
// and it goes once no request holds it.
func TestBuildFilesAreShared(t *testing.T) {
	reg, clk := &registryFake{}, newClock()
	desc := reg.push(t, repo, templateFS("1.0.0", "shared\n"), "1.0")
	src := mustNew(t, Options{Refs: []string{repo + ":1.0"}, Open: reg.open, Now: clk.now})
	_, err := src.List(t.Context())
	require.NoError(t, err)

	const n = 8
	files := make([]fs.FS, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			got, err := src.Source.Get(t.Context(), "svc")
			if errs[i] = err; err == nil {
				files[i] = got.FS
			}
		})
	}
	wg.Wait()
	for i := range n {
		require.NoError(t, errs[i], "request %d", i)
		assert.Same(t, files[0], files[i], "request %d: its own copy of the files", i)
	}
	later, err := src.Source.Get(t.Context(), "svc")
	require.NoError(t, err)
	assert.Same(t, files[0], later.FS, "a request while others hold the files: its own copy")

	files, later = nil, nil
	runtime.GC()
	src.mu.Lock()
	held := src.shared[desc.Digest].Value()
	src.mu.Unlock()
	assert.Nil(t, held, "files kept once no request holds them")
	again, err := src.Source.Get(t.Context(), "svc")
	require.NoError(t, err, "after the files were collected")
	readme, err := fs.ReadFile(again.FS, "files/README.md.tmpl")
	require.NoError(t, err)
	assert.Equal(t, "shared\n", string(readme), "after the files were collected")
}

// forgetFiles drops the files s shares between requests, as if none held
// them any more, so the next Get reads them from the disk cache: without it
// a test depends on when the garbage collector runs.
func forgetFiles(s *Source) {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.shared)
}
