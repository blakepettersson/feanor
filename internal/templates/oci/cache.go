package oci

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/content/memory"
	"oras.land/oras-go/v2/registry"
)

// A DiskCache keeps template packages on disk, so a restarted process
// starts warm and a registry outage on its first load still serves what it
// served before.
//
// An entry, named by manifest digest, keeps every blob the fetch that loaded
// it read: the manifest, the layer and, when signed, the signature
// referrers and bundles. Loading one pushes those blobs into an in-memory
// store, which checks each against its digest, and then verifies and loads
// the package from there exactly as a fetch does, against the trust policy
// in force now. So nothing on disk is trusted: a tampered entry fails like a
// tampered download, and is deleted and fetched again, and a policy that
// changed applies to cached packages too.
//
// Entries are written to a temporary directory and renamed into place, so
// processes sharing the directory (one stdio server per session) never read
// half an entry. The cache also records the digest each tag last resolved
// to, served when the registry can't be reached. A Source reads its
// builds' files from here for every request, holding none in memory.
type DiskCache struct {
	dir  string
	root *os.Root // dir, through which every file is reached
	now  func() time.Time
	mu   sync.Mutex // serializes eviction within this process
	// inUse is the builds this process holds and may serve, which evict
	// keeps whatever their age: their files are read from here for each
	// request, so evicting one would make every request fetch it again and
	// a registry outage fail them. Set once, by New, before any save.
	inUse func() map[digest.Digest]bool
}

const (
	// cacheSubdir is Feanor's own directory inside the cache root, created
	// with mode 0700 and checked, so the root itself (an emptyDir is 0777,
	// owned by root) can be anything.
	cacheSubdir = "feanor"
	// maxCacheEntries bounds the entries on disk, as maxCachedBuilds bounds
	// them in memory.
	maxCacheEntries = maxCachedBuilds
	// maxEntryBlobs bounds the blobs one entry may name: a manifest and a
	// layer, and a manifest and a bundle per referrer verify reads.
	maxEntryBlobs = 2 + 2*(maxReferrers+1)
	// maxEntryFile bounds an entry's index file.
	maxEntryFile = 1 << 20
	// staleTemp is when a temporary directory left by a process that died
	// mid-write is deleted.
	staleTemp  = time.Hour
	entryFile  = "entry.json"
	tempPrefix = ".tmp-"
	buildsDir  = "builds"
	tagsDir    = "tags"
)

// DefaultCacheRoot is where the cache goes unless --cache-dir says: the
// user's cache directory, or the temporary directory where there is none
// (a container with no home directory).
func DefaultCacheRoot() string {
	if d, err := os.UserCacheDir(); err == nil && d != "" {
		return d
	}
	return os.TempDir()
}

// OpenDiskCache opens the cache in root's feanor subdirectory, creating it
// with mode 0700. It refuses a subdirectory that isn't a plain directory,
// is open to other users, or (on Unix) is owned by another user: whoever
// could write it could make this process load their files, which, though
// verified, would still be read.
func OpenDiskCache(root string) (*DiskCache, error) {
	if root == "" {
		return nil, errors.New("no cache directory")
	}
	dir := filepath.Join(root, cacheSubdir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if err := checkCacheDir(dir, fi); err != nil {
		return nil, err
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	for _, sub := range []string{buildsDir, tagsDir} {
		if err := r.Mkdir(sub, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			_ = r.Close()
			return nil, err
		}
	}
	return &DiskCache{dir: dir, root: r, now: time.Now}, nil
}

// OpenTempDiskCache opens a cache in a new temporary directory, for a server
// that keeps no packages between runs (--no-cache) or whose cache directory
// can't be used: packages are always served from a disk cache. remove
// deletes the directory.
func OpenTempDiskCache() (c *DiskCache, remove func(), err error) {
	dir, err := os.MkdirTemp("", "feanor-cache-")
	if err != nil {
		return nil, nil, err
	}
	if c, err = OpenDiskCache(dir); err != nil {
		_ = os.RemoveAll(dir)
		return nil, nil, err
	}
	return c, func() {
		_ = c.root.Close()
		_ = os.RemoveAll(dir)
	}, nil
}

// checkCacheDir is OpenDiskCache's check of its directory.
func checkCacheDir(dir string, fi os.FileInfo) error {
	if !fi.IsDir() {
		return fmt.Errorf("%s isn't a directory", dir)
	}
	return private(dir, fi)
}

// Dir is the directory the cache keeps its files in.
func (c *DiskCache) Dir() string { return c.dir }

// cacheIndex is what an entry's index file says.
type cacheIndex struct {
	Manifest ocispec.Descriptor   `json:"manifest"`
	Blobs    []ocispec.Descriptor `json:"blobs"`
}

// entryDir is d's entry, relative to the cache's root.
func (c *DiskCache) entryDir(d digest.Digest) string {
	return filepath.Join(buildsDir, blobName(d))
}

func blobName(d digest.Digest) string { return d.Algorithm().String() + "-" + d.Encoded() }

// cached is a cache entry ready to verify and load: its blobs in an
// in-memory store, and the manifest's descriptor.
type cached struct {
	target   oras.ReadOnlyTarget
	manifest ocispec.Descriptor
}

// load is read, marking the entry used: for a build being loaded or fetched.
func (c *DiskCache) load(ctx context.Context, d digest.Digest) (cached, error) {
	e, err := c.read(ctx, d)
	if err == nil {
		c.touch(d)
	}
	return e, err
}

// read is the cached entry for manifest digest d, or an error wrapping
// fs.ErrNotExist when there is none. One that is broken in any other way is
// deleted, so it can be written again. Each blob is checked against its
// digest as it is pushed, so nothing read here is trusted. It doesn't mark
// the entry used: a served build's files are read for every request, and
// Source.keepWarm marks those at most every touchEvery.
func (c *DiskCache) read(ctx context.Context, d digest.Digest) (cached, error) {
	dir := c.entryDir(d)
	// What dir names when the read starts: a blob missing from an entry
	// since moved aside or replaced is that entry gone, not a broken one.
	before, _ := c.root.Stat(dir)
	b, err := c.readFileBounded(filepath.Join(dir, entryFile), maxEntryFile)
	if err != nil {
		// The Stat's error, not the read's: a read that failed some other
		// way before an eviction must still say there is no entry.
		if _, serr := c.root.Stat(dir); errors.Is(serr, fs.ErrNotExist) {
			return cached{}, serr
		}
		// Read again before deleting: another process may have renamed a
		// whole entry into place between the read and the Stat.
		if b, err = c.readFileBounded(filepath.Join(dir, entryFile), maxEntryFile); err != nil {
			// Or evicted it since: nothing to delete, and nothing to warn about.
			if _, serr := c.root.Stat(dir); errors.Is(serr, fs.ErrNotExist) {
				return cached{}, serr
			}
			return cached{}, c.broken(d, fmt.Errorf("index: %v", err)) //nolint:errorlint // %v: a missing index is a broken entry, not a missing one, so it mustn't read as fs.ErrNotExist
		}
	}
	var e cacheIndex
	if err := json.Unmarshal(b, &e); err != nil {
		return cached{}, c.broken(d, fmt.Errorf("parse: %w", err))
	}
	if e.Manifest.Digest != d || len(e.Blobs) > maxEntryBlobs || !slices.ContainsFunc(e.Blobs, func(x ocispec.Descriptor) bool { return x.Digest == d }) {
		return cached{}, c.broken(d, errors.New("index doesn't match its name"))
	}
	store := memory.New()
	for _, blob := range e.Blobs {
		// Validated before it names a file: the index is read from disk, so
		// it is no more trusted than the blobs.
		if err := blob.Digest.Validate(); err != nil {
			return cached{}, c.broken(d, err)
		}
		if blob.Size < 0 || blob.Size > maxLayerBytes {
			return cached{}, c.broken(d, fmt.Errorf("blob %s is %d bytes", blob.Digest, blob.Size))
		}
		data, err := c.readFileBounded(filepath.Join(dir, blobName(blob.Digest)), blob.Size)
		var pe *fs.PathError
		if errors.As(err, &pe) && !errors.Is(err, fs.ErrNotExist) {
			// The file system failing (too many open files, an I/O error),
			// not the entry: a served build's files are read for every
			// request, so deleting it on a passing failure would lose the
			// only copy a registry outage could serve.
			return cached{}, fmt.Errorf("cached %s: %w", d, err)
		}
		if err != nil {
			if after, serr := c.root.Stat(dir); before == nil || serr != nil || !os.SameFile(before, after) {
				// Deleting now could delete the copy that took its place.
				return cached{}, fmt.Errorf("cached %s was removed or replaced while read: %w", d, fs.ErrNotExist)
			}
			return cached{}, c.broken(d, err)
		}
		if err := store.Push(ctx, blob, bytes.NewReader(data)); err != nil {
			return cached{}, c.broken(d, err)
		}
	}
	return cached{target: store, manifest: e.Manifest}, nil
}

// touch marks d's entry most recently used, for evict: called when it is
// loaded or fetched, and by Source.keepWarm for the builds being served, so
// those are the last evicted even if they never leave memory.
func (c *DiskCache) touch(d digest.Digest) {
	now := c.now()
	_ = c.root.Chtimes(c.entryDir(d), now, now)
}

// broken deletes d's entry and says why it was unusable.
func (c *DiskCache) broken(d digest.Digest, why error) error {
	c.remove(d)
	return fmt.Errorf("cached %s is unusable, so it was deleted: %w", d, why)
}

// remove deletes d's entry.
func (c *DiskCache) remove(d digest.Digest) {
	old, err := c.moveAside(c.entryDir(d))
	if err != nil {
		old = c.entryDir(d)
	}
	if old != "" {
		_ = c.root.RemoveAll(old)
	}
}

// moveAside renames dir to a new temporary name, returned for its caller to
// delete; "" when dir doesn't exist. Moved aside whole, not deleted in
// place: a reader meeting a half-deleted entry calls it broken and deletes
// it, by then perhaps a fresh copy renamed in under the same name.
func (c *DiskCache) moveAside(dir string) (string, error) {
	old := tempName(buildsDir)
	if err := c.root.Rename(dir, old); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		return "", err
	}
	return old, nil
}

// tempName is a new name for a temporary file or directory in dir, under
// the cache's root (os.MkdirTemp and os.CreateTemp take no os.Root).
func tempName(dir string) string {
	return filepath.Join(dir, tempPrefix+rand.Text())
}

// save writes an entry for manifest, holding blobs (which must include the
// manifest's), then trims the cache to maxCacheEntries.
func (c *DiskCache) save(manifest ocispec.Descriptor, blobs map[digest.Digest]recorded) error {
	if _, ok := blobs[manifest.Digest]; !ok {
		return errors.New("the manifest wasn't read")
	}
	if len(blobs) > maxEntryBlobs {
		return fmt.Errorf("%d blobs; the limit is %d", len(blobs), maxEntryBlobs)
	}
	tmp := tempName(buildsDir)
	if err := c.root.Mkdir(tmp, 0o700); err != nil {
		return err
	}
	defer func() { _ = c.root.RemoveAll(tmp) }() // a no-op once renamed
	e := cacheIndex{Manifest: manifest}
	for _, k := range slices.Sorted(maps.Keys(blobs)) {
		r := blobs[k]
		if err := c.root.WriteFile(filepath.Join(tmp, blobName(k)), r.data, 0o600); err != nil {
			return err
		}
		e.Blobs = append(e.Blobs, r.desc)
	}
	idx, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if err := c.root.WriteFile(filepath.Join(tmp, entryFile), idx, 0o600); err != nil {
		return err
	}
	final := c.entryDir(manifest.Digest)
	if err := c.root.Rename(tmp, final); err != nil {
		// Another process wrote it first, the same content: unless what is
		// there can't be read (left broken, or kept by read on a file-system
		// error), which is replaced by the verified copy in hand, or every
		// request would fetch it again only to fail reading it.
		if _, rerr := c.read(context.Background(), manifest.Digest); rerr == nil {
			return nil
		}
		old, err := c.moveAside(final)
		if err != nil {
			return err
		}
		if old != "" {
			defer func() { _ = c.root.RemoveAll(old) }()
		}
		if err := c.root.Rename(tmp, final); err != nil {
			return err
		}
	}
	// Not the entry just saved, which its caller is about to read.
	c.evict(manifest.Digest)
	return nil
}

// evict deletes the least recently used entries past maxCacheEntries, and
// temporary directories a process left mid-write. It keeps the entries in
// use (see inUse) and those named in also, which count against the bound.
func (c *DiskCache) evict(also ...digest.Digest) {
	keep := map[string]bool{}
	for _, d := range also {
		keep[blobName(d)] = true
	}
	if c.inUse != nil {
		for d := range c.inUse() {
			keep[blobName(d)] = true
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	des, err := fs.ReadDir(c.root.FS(), buildsDir)
	if err != nil {
		return
	}
	type used struct {
		name string
		at   time.Time
	}
	var entries []used
	kept := 0
	now := c.now()
	for _, de := range des {
		fi, err := de.Info()
		if err != nil || !de.IsDir() {
			continue
		}
		if strings.HasPrefix(de.Name(), tempPrefix) {
			if now.Sub(fi.ModTime()) > staleTemp {
				_ = c.root.RemoveAll(filepath.Join(buildsDir, de.Name()))
			}
			continue
		}
		if keep[de.Name()] {
			kept++
			continue
		}
		entries = append(entries, used{de.Name(), fi.ModTime()})
	}
	for _, name := range lruOverflow(entries, max(maxCacheEntries-kept, 0), func(u used) time.Time { return u.at }, func(u used) string { return u.name }) {
		_ = c.root.RemoveAll(filepath.Join(buildsDir, name))
	}
	c.evictTags(now)
}

// evictTags deletes temporary tag files a process left mid-write, and the
// records of tags whose build is no longer cached, which could serve
// nothing.
func (c *DiskCache) evictTags(now time.Time) {
	des, err := fs.ReadDir(c.root.FS(), tagsDir)
	if err != nil {
		return
	}
	for _, de := range des {
		path := filepath.Join(tagsDir, de.Name())
		if strings.HasPrefix(de.Name(), tempPrefix) {
			if fi, err := de.Info(); err == nil && now.Sub(fi.ModTime()) > staleTemp {
				_ = c.root.Remove(path)
			}
			continue
		}
		b, err := c.readFileBounded(path, maxEntryFile)
		var r tagRecord
		if err != nil || json.Unmarshal(b, &r) != nil || r.Digest.Validate() != nil {
			_ = c.root.Remove(path)
			continue
		}
		if _, err := c.root.Stat(c.entryDir(r.Digest)); errors.Is(err, fs.ErrNotExist) {
			_ = c.root.Remove(path)
		}
	}
}

// lruOverflow is the names of the least recently used items past limit.
func lruOverflow[T any](items []T, limit int, at func(T) time.Time, name func(T) string) []string {
	if len(items) <= limit {
		return nil
	}
	slices.SortFunc(items, func(a, b T) int { return at(a).Compare(at(b)) })
	var out []string
	for _, it := range items[:len(items)-limit] {
		out = append(out, name(it))
	}
	return out
}

// tagRecord is what the cache remembers of a tag.
type tagRecord struct {
	Repository string        `json:"repository"`
	Tag        string        `json:"tag"`
	Digest     digest.Digest `json:"digest"`
}

func (c *DiskCache) tagFile(repository, tag string) string {
	sum := sha256.Sum256([]byte(repository + ":" + tag))
	return filepath.Join(tagsDir, hex.EncodeToString(sum[:])+".json")
}

// recordTag remembers that repository:tag resolved to d.
func (c *DiskCache) recordTag(repository, tag string, d digest.Digest) error {
	if got, ok := c.tag(repository, tag); ok && got == d {
		return nil
	}
	b, err := json.Marshal(tagRecord{Repository: repository, Tag: tag, Digest: d})
	if err != nil {
		return err
	}
	tmp := tempName(tagsDir)
	f, err := c.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = c.root.Remove(tmp) }() // a no-op once renamed
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return c.root.Rename(tmp, c.tagFile(repository, tag))
}

// tag is the digest repository:tag last resolved to, if recorded.
func (c *DiskCache) tag(repository, tag string) (digest.Digest, bool) {
	b, err := c.readFileBounded(c.tagFile(repository, tag), maxEntryFile)
	if err != nil {
		return "", false
	}
	var r tagRecord
	if json.Unmarshal(b, &r) != nil || r.Repository != repository || r.Tag != tag || r.Digest.Validate() != nil {
		return "", false
	}
	return r.Digest, true
}

// readFileBounded reads path, under the cache's root, refusing more than
// limit bytes.
func (c *DiskCache) readFileBounded(path string, limit int64) ([]byte, error) {
	f, err := c.root.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s is over %d bytes", path, limit)
	}
	return b, nil
}

// recorded is one blob a fetch read.
type recorded struct {
	desc ocispec.Descriptor
	data []byte
}

// recorder is a target that keeps a copy of every blob read through it
// whose bytes match its descriptor, so a successful load can be cached
// with exactly what it read. Referrer listing passes through to the
// registry.
type recorder struct {
	inner oras.ReadOnlyTarget
	mu    sync.Mutex
	blobs map[digest.Digest]recorded
}

var (
	_ content.ReadOnlyGraphStorage = (*recorder)(nil)
	_ registry.ReferrerLister      = (*recorder)(nil)
)

func newRecorder(inner oras.ReadOnlyTarget) *recorder {
	return &recorder{inner: inner, blobs: map[digest.Digest]recorded{}}
}

func (r *recorder) Exists(ctx context.Context, desc ocispec.Descriptor) (bool, error) {
	return r.inner.Exists(ctx, desc)
}

func (r *recorder) Resolve(ctx context.Context, ref string) (ocispec.Descriptor, error) {
	return r.inner.Resolve(ctx, ref)
}

func (r *recorder) Fetch(ctx context.Context, desc ocispec.Descriptor) (io.ReadCloser, error) {
	rc, err := r.inner.Fetch(ctx, desc)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	data, err := io.ReadAll(io.LimitReader(rc, desc.Size+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) == desc.Size && desc.Digest.Validate() == nil && desc.Digest.Algorithm().FromBytes(data) == desc.Digest {
		r.mu.Lock()
		// desc's own digest, whatever its algorithm: the entry's files are
		// named by it, and load checks the index against those names.
		r.blobs[desc.Digest] = recorded{desc: ocispec.Descriptor{MediaType: desc.MediaType, Digest: desc.Digest, Size: int64(len(data))}, data: data}
		r.mu.Unlock()
	}
	// The caller checks size and digest itself (content.FetchAll).
	return io.NopCloser(bytes.NewReader(data)), nil
}

func (r *recorder) Predecessors(ctx context.Context, node ocispec.Descriptor) ([]ocispec.Descriptor, error) {
	g, ok := r.inner.(content.ReadOnlyGraphStorage)
	if !ok {
		return nil, errors.New("the registry client can't list referrers")
	}
	return g.Predecessors(ctx, node)
}

func (r *recorder) Referrers(ctx context.Context, desc ocispec.Descriptor, artifactType string, fn func([]ocispec.Descriptor) error) error {
	if rl, ok := r.inner.(registry.ReferrerLister); ok {
		return rl.Referrers(ctx, desc, artifactType, fn)
	}
	// Through graphOnly: registry.Referrers would otherwise see r is a
	// ReferrerLister and call back here.
	refs, err := registry.Referrers(ctx, graphOnly{r}, desc, artifactType)
	if err != nil {
		return err
	}
	return fn(refs)
}

// graphOnly is a recorder as a plain graph, with no Referrers method.
type graphOnly struct{ r *recorder }

func (g graphOnly) Exists(ctx context.Context, desc ocispec.Descriptor) (bool, error) {
	return g.r.Exists(ctx, desc)
}

func (g graphOnly) Fetch(ctx context.Context, desc ocispec.Descriptor) (io.ReadCloser, error) {
	return g.r.Fetch(ctx, desc)
}

func (g graphOnly) Predecessors(ctx context.Context, node ocispec.Descriptor) ([]ocispec.Descriptor, error) {
	return g.r.Predecessors(ctx, node)
}

// recordedBlobs is what r recorded, for DiskCache.save.
func (r *recorder) recordedBlobs() map[digest.Digest]recorded {
	r.mu.Lock()
	defer r.mu.Unlock()
	return maps.Clone(r.blobs)
}
