// Package oci serves templates from OCI registries.
//
// Each configured reference names one template package. A tag is resolved
// to a manifest digest, and that same digest is then fetched, so the content
// can't change between resolving and reading. A reference is resolved once,
// when it is listed, never again while it stays listed: a package moves
// only when its list says so, by naming it anew (the database's list pins
// each reference to the digest recorded when it was written). Builds are
// cached by manifest digest, so moving back to one costs no download.
// List and Get serve only the builds references currently point at.
// GetBuild fetches one exact build, by manifest digest, for a stored preview
// made of it: on another replica, before a tag moved, or since evicted.
//
// Only a build's manifest and digests are held in memory, and its files only
// while a request holds them: Get and GetBuild read them from the disk cache
// (Options.Cache) otherwise, every blob checked against its digest and the
// files against the build's content digest, so what renders is the build
// that was verified. Requests at the same time share one copy. A build the
// cache has lost is fetched again by its manifest digest.
//
// With a Verifier, a package is used only once a Sigstore bundle attached
// to its manifest digest verifies against the trust policy, and a tag it
// follows must be the package's version (see followedTag); otherwise
// unsigned packages must be allowed explicitly.
//
// Registry calls happen in Run, in the background: List and Get read what
// the last refresh loaded, so a preview waits on a registry only when the
// disk cache has lost a build's files. GetBuild, for a create, fetches a
// build it doesn't have, and Get waits for a version listed to load only on
// request (Package.Version).
// The set of references can change while running (SetRefs), as a packages
// file is edited.
//
// A refresh's scheduling and serving decisions (what is due, what a fetch's
// outcome means, what to revoke, publish and evict, when to wake) are pure
// functions in state.go; the Source around them holds the locks, calls
// registries and logs.
package oci

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"path"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"weak"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/errdef"
	"oras.land/oras-go/v2/registry"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/credentials"
	"oras.land/oras-go/v2/registry/remote/errcode"
	"oras.land/oras-go/v2/registry/remote/retry"

	"github.com/blakepettersson/feanor/internal/templates"
)

const (
	// errorRetry is how soon a failed reference is tried again, so a
	// registry blip heals quickly.
	errorRetry = 30 * time.Second
	// registryTimeout bounds one reference's resolve and fetch.
	registryTimeout = 30 * time.Second
	// maxCachedBuilds bounds the cache. Builds no reference points at any
	// more are evicted first, least recently used; they aren't served, and
	// only save a download if a reference moves back.
	maxCachedBuilds = 64
	// touchEvery is how often reads mark the builds being served as used in
	// the disk cache: a disk write per hour at most on the read path, while
	// keeping served builds ahead of anything another process sharing the
	// cache last used more than an hour ago. Only reads touch, so a server
	// nobody asks for templates lets its builds age like any other.
	touchEvery = time.Hour
	// loadWait bounds how long Get waits for a version loaded only on
	// request: long enough for one package's fetch, short enough for a
	// tool call, which then says to try again.
	loadWait = 10 * time.Second
	// maxReadyWait bounds how long a read waits for the first refresh: long
	// enough for a first pass over a few packages, short enough for a tool call.
	maxReadyWait = 20 * time.Second
)

// Opener returns the repository ("registry/path") a package lives in.
type Opener func(repository string) (oras.Target, error)

// Options configures a Source.
type Options struct {
	// Refs are package references: registry/path/name:tag, optionally
	// pinned as :tag@sha256:… or @sha256:…. The last path segment must be
	// the template's name.
	Refs []string
	// Verifier checks each package's signature before it is used. Exactly
	// one of Verifier and AllowUnsigned must be set: signing is optional,
	// but serving unverified packages must be chosen, never a default.
	Verifier *Verifier
	// AllowUnsigned serves packages without any signature check.
	AllowUnsigned bool
	// Cache holds the packages, whose files are read from it for each Get
	// and GetBuild. Required: OpenTempDiskCache makes one that keeps
	// nothing between runs. A lasting one lets a restart start warm, and a
	// registry outage on the first load serve what was cached.
	Cache *DiskCache
	// Open opens repositories; nil means Remote.
	Open Opener
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

type reference struct {
	raw        string // as configured, for messages
	repository string // registry/path
	ref        string // the tag or digest to resolve
	pinned     bool
	name       string // the template name the package must declare: the repository's last segment
	parseErr   error  // set if raw isn't a usable reference
	// def marks the version agents get for a bare template name. Every
	// reference is its template's default when templates are listed once
	// (a packages file, --template-ref).
	def bool
	// listedTag is the tag the list named before it was pinned (Package.Tag).
	listedTag string
	// version is the version the list records (Package.Version), and lazy
	// marks a reference loaded only when asked for by it.
	version string
	lazy    bool
}

// key identifies a reference's entry. The name comes from raw, so raw alone
// says which package, and which template, an entry is for.
func (r reference) key() string { return r.raw }

// entry is what one reference currently resolves to.
type entry struct {
	tpl  *templates.Template // last good build; nil if there never was one
	err  error               // the last attempt's error, if it failed
	next time.Time           // when to try again, while there is reason to (see due)
	// stale marks a build served from the disk cache because the registry
	// couldn't be reached; the registry is tried again.
	stale bool
}

type build struct {
	tpl  *templates.Template
	used time.Time
}

// Source is a templates.Source backed by OCI registries. It is safe for
// concurrent use; registry calls are made one reference at a time, by Run.
type Source struct {
	open     Opener
	verifier *Verifier  // nil: unsigned packages are allowed
	disk     *DiskCache // nil: no disk cache
	now      func() time.Time

	// refreshMu serializes refreshes, and so registry calls, and guards current.
	refreshMu sync.Mutex
	current   map[string]*entry // by reference.key
	// previous is the build each template name last served, so a ref
	// change keeps serving it until the new ref's first fetch finishes: a
	// promotion doesn't hide the template while it loads. If that fetch
	// fails, the template is reported as failed instead.
	previous map[string]*templates.Template

	// mu guards everything below and is never held across a registry call,
	// so reads never wait on a refresh.
	mu        sync.Mutex
	refs      []reference              // what to serve, as last set
	refsKnown bool                     // refs were given, even if empty
	builds    map[digest.Digest]*build // by manifest digest
	view      []*templates.Template    // the last refresh's builds, sorted
	viewErrs  []error                  // the last refresh's refs with no build
	// defaults is each template's default build, for a bare name, and
	// defaultErrs why a default failed to load.
	defaults    map[string]*templates.Template
	defaultErrs map[string]error
	// refsRevision is the revision of refs (SetPackagesAt), and
	// publishedRevision that of the list view was made from.
	refsRevision      int64
	publishedRevision int64
	// publishedDefaults is each template's default reference (its key) in
	// the list view was made from, so Get can tell whether defaultErrs
	// describes the default listed now. Per template, not per list: a list
	// that changes only other packages leaves a failed default failed.
	publishedDefaults map[string]string
	published         bool // view has been set at least once
	// installed is the configured template names as of the last refresh,
	// for revoke and GetBuild.
	installed map[string]bool
	// repositories is the configured references' repositories as of the
	// last refresh, for GetBuild: a template moved to another repository
	// no longer serves builds from the old one.
	repositories map[string]bool

	// nextTouch is when keepWarm next marks served builds used on disk.
	nextTouch time.Time
	// unloaded is the published list's versions loaded only on request
	// that haven't loaded (see view), and requested the keys of those Get
	// has asked for, which the next refresh fetches.
	unloaded  []templates.Unloaded
	requested map[string]bool
	// lazyErrs is why each such version that failed to load did, by key.
	lazyErrs map[string]error
	// publishedKeys is the keys of the references the last publish read.
	publishedKeys map[string]bool
	// changed is closed, and replaced, by each publish, so a Get waiting
	// for a requested version wakes to look again.
	changed chan struct{}
	// refetching is the builds files is fetching again, by repository and
	// manifest digest, so concurrent requests for a build the disk cache
	// lost share one download.
	refetching map[string]*refetch
	// shared is each build's files while a request holds them, by manifest
	// digest, so concurrent requests render one copy; weak, so the files
	// go once the last request is done. reading is the reads under way,
	// shared by requests that miss at the same moment.
	shared  map[digest.Digest]weak.Pointer[sharedFS]
	reading map[digest.Digest]*readingFiles

	ready     chan struct{} // closed after the first refresh with refs known
	readyOnce sync.Once
	kick      chan struct{} // wakes Run when refs change
	readyWait time.Duration // maxReadyWait; shorter in tests
}

var _ templates.Source = (*Source)(nil)

// New checks the options and parses the references. It contacts no registry:
// Run fetches. With no Refs, reads wait until SetRefs has been called and
// refreshed, so a server given its refs after New doesn't start out empty.
func New(o Options) (*Source, error) {
	if (o.Verifier == nil) == !o.AllowUnsigned {
		return nil, errors.New("choose one: a trust policy to verify template packages, or allow unsigned packages")
	}
	if o.Cache == nil {
		return nil, errors.New("template packages are served from a disk cache, and none was given")
	}
	s := &Source{
		open:       o.Open,
		verifier:   o.Verifier,
		disk:       o.Cache,
		now:        o.Now,
		current:    map[string]*entry{},
		previous:   map[string]*templates.Template{},
		requested:  map[string]bool{},
		changed:    make(chan struct{}),
		builds:     map[digest.Digest]*build{},
		ready:      make(chan struct{}),
		refetching: map[string]*refetch{},
		shared:     map[digest.Digest]weak.Pointer[sharedFS]{},
		reading:    map[digest.Digest]*readingFiles{},
		kick:       make(chan struct{}, 1),
		readyWait:  maxReadyWait,
	}
	if s.open == nil {
		var err error
		if s.open, err = Remote(); err != nil {
			return nil, err
		}
	}
	if s.now == nil {
		s.now = time.Now
	}
	s.disk.inUse = s.inUse
	if len(o.Refs) > 0 {
		// Configured by hand, so a bad reference is a startup error.
		if err := s.SetRefs(o.Refs); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// SetRefs replaces the references to serve and wakes Run. A reference is
// its template's default when it is the template's only one; of several
// (--template-ref repeated with two versions), a bare name gets the latest,
// as templates.Find picks, rather than whichever was listed last. A
// reference that doesn't parse is kept, as an error that List and Get
// report, and also returned; the others take effect either way.
func (s *Source) SetRefs(refs []string) error {
	count := map[string]int{}
	for _, r := range refs {
		count[parseRef(r).name]++
	}
	pkgs := make([]Package, len(refs))
	for i, r := range refs {
		pkgs[i] = Package{Ref: r, Default: count[parseRef(r).name] == 1}
	}
	return s.SetPackages(pkgs)
}

// Package is one version of a template to serve.
type Package struct {
	Ref string
	// Default marks the version a bare template name gets.
	Default bool
	// Version is the version the list records for Ref, when it does (the
	// database's list). A package that isn't its template's default and
	// has one loads only when it is asked for by that version (Get
	// "name@version"), not up front: a template may list several versions,
	// and most requests want its default.
	Version string
	// Tag is the tag a list named before its caller pinned Ref to the digest
	// it recorded (the database's list): under a trust policy it must still
	// be the package's version, as an unpinned tag must. Empty when the
	// list's own reference was pinned, or named no tag.
	Tag string
}

// SetPackages replaces the packages to serve and wakes Run, as SetRefs
// does, with which version of each template is its default: a template may
// list several (the package list in a database).
func (s *Source) SetPackages(pkgs []Package) error { return s.SetPackagesAt(0, pkgs) }

// SetPackagesAt is SetPackages for the list its caller numbers revision,
// which PublishedRevision reports once List and Get serve it.
func (s *Source) SetPackagesAt(revision int64, pkgs []Package) error {
	parsed := make([]reference, 0, len(pkgs))
	var errs []error
	for _, p := range pkgs {
		pr := parseRef(p.Ref)
		pr.def, pr.listedTag, pr.version = p.Default, p.Tag, p.Version
		pr.lazy = !p.Default && p.Version != ""
		if pr.parseErr != nil {
			errs = append(errs, pr.parseErr)
		}
		parsed = append(parsed, pr)
	}
	s.mu.Lock()
	s.refs, s.refsKnown, s.refsRevision = parsed, true, revision
	s.mu.Unlock()
	s.publishNow()
	select {
	case s.kick <- struct{}{}:
	default: // a wake-up is already pending
	}
	return errors.Join(errs...)
}

// publishNow makes a change of references visible at once, as far as it can
// without a registry: a removed package stops being served, and its builds
// revoked, before the request that changed the list reads it. Only when no
// refresh is running, so a request never waits on one that is calling a
// registry; that refresh reads the new references when it next runs, which
// the kick makes immediate. Not before the first refresh, which waitReady
// waits for. It publishes the latest list, read under refreshMu, so a set
// that raced a newer one can't publish over it.
func (s *Source) publishNow() {
	select {
	case <-s.ready:
	default:
		return
	}
	if !s.refreshMu.TryLock() {
		return
	}
	defer s.refreshMu.Unlock()
	s.mu.Lock()
	refs, revision := slices.Clone(s.refs), s.refsRevision
	s.mu.Unlock()
	s.revoke(refs)
	s.publish(refs, revision)
}

// PublishedRevision is the revision (as SetPackagesAt numbered it) of the
// list List and Get serve now, which can lag the latest set while a refresh
// that started before it runs: what a preview made now was made under.
func (s *Source) PublishedRevision() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.publishedRevision
}

// RefTemplate is the template a package reference names, its repository's
// last path segment, or why the reference can't be served.
func RefTemplate(raw string) (string, error) {
	r := parseRef(raw)
	return r.name, r.parseErr
}

// RefTag is the tag an unpinned package reference names, or "" when it is
// pinned by digest or doesn't parse.
func RefTag(raw string) string {
	r := parseRef(raw)
	if r.parseErr != nil || r.pinned {
		return ""
	}
	return r.ref
}

// RefPin is the digest a package reference is pinned by, or "" when it names
// a tag or doesn't parse.
func RefPin(raw string) string {
	r := parseRef(raw)
	if r.parseErr != nil || !r.pinned {
		return ""
	}
	return r.ref
}

func parseRef(raw string) reference {
	out := reference{raw: raw}
	r, err := registry.ParseReference(raw)
	switch {
	case err != nil:
		out.parseErr = fmt.Errorf("template package %q: %w", raw, err)
		return out
	case r.Reference == "":
		out.parseErr = fmt.Errorf("template package %q: add a tag or digest, e.g. %s:1.0.0", raw, raw)
		return out
	}
	_, digestErr := r.Digest()
	out.repository, out.ref, out.pinned = r.Registry+"/"+r.Repository, r.Reference, digestErr == nil
	out.name = path.Base(r.Repository)
	return out
}

// Run refreshes references as they come due, and at once when SetRefs
// changes them, until ctx ends.
func (s *Source) Run(ctx context.Context) {
	for {
		next := s.refresh(ctx)
		var wake <-chan time.Time
		var timer *time.Timer
		if !next.IsZero() {
			timer = time.NewTimer(max(next.Sub(s.now()), 0))
			wake = timer.C
		}
		select {
		case <-ctx.Done():
		case <-wake:
		case <-s.kick:
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return
		}
	}
}

// keepWarm marks the builds being served as used in the disk cache, at most
// every touchEvery: reading a build's files doesn't, so without this another
// process's saves could evict it from under a long-running server, which
// then fetches it again for each request until it is cached again.
func (s *Source) keepWarm() {
	now := s.now()
	s.mu.Lock()
	if now.Before(s.nextTouch) {
		s.mu.Unlock()
		return
	}
	s.nextTouch = now.Add(touchEvery)
	ds := make([]digest.Digest, 0, len(s.view))
	for _, t := range s.view {
		ds = append(ds, digest.Digest(t.Origin.ManifestDigest))
	}
	s.mu.Unlock()
	for _, d := range ds {
		s.disk.touch(d)
	}
}

// waitReady blocks until the first refresh has loaded what was configured,
// so a server that has just started doesn't answer "no templates".
func (s *Source) waitReady(ctx context.Context) error {
	// Checked first: select chooses at random when both are ready, and a
	// loaded source must answer even a caller that has already gone.
	select {
	case <-s.ready:
		return nil
	default:
	}
	// Bounded even for a caller with no deadline. Once the first refresh has
	// published a view (after its first fetch), a slow first pass doesn't
	// fail the call: it answers from what has loaded, and names the rest as
	// still loading.
	ctx, cancel := context.WithTimeout(ctx, s.readyWait)
	defer cancel()
	select {
	case <-s.ready:
		return nil
	case <-ctx.Done():
	}
	s.mu.Lock()
	partial := s.refsKnown && s.published
	s.mu.Unlock()
	if partial && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil
	}
	return fmt.Errorf("template packages are still loading; try again shortly: %w", ctx.Err())
}

// List returns the build each reference resolved to in the last refresh. A
// reference with no build is skipped (Run logs why), unless none loaded
// and none waits to load on request.
func (s *Source) List(ctx context.Context) ([]*templates.Template, error) {
	if err := s.waitReady(ctx); err != nil {
		return nil, err
	}
	s.keepWarm()
	s.mu.Lock()
	current, errs, unloaded := slices.Clone(s.view), slices.Clone(s.viewErrs), len(s.unloaded)
	s.mu.Unlock()
	// Versions still to load on request are listed (Unloaded) beside an
	// empty list, so they stay discoverable when every loaded one failed.
	if len(current) == 0 && len(errs) > 0 && unloaded == 0 {
		return nil, errors.Join(errs...)
	}
	return current, nil
}

// Get resolves ref as templates.Source documents, among the builds
// references currently point at: a digest ref too, so repeated previews by
// digest can't keep a build a reference moved off (a bad release) alive. A
// stored preview reaches such a build through GetBuild instead. The build
// comes with its files, read from the disk cache (see files).
func (s *Source) Get(ctx context.Context, ref string) (*templates.Template, error) {
	t, err := s.get(ctx, ref)
	if err != nil {
		return nil, err
	}
	return s.files(ctx, t)
}

// get is Get's build, without its files.
func (s *Source) get(ctx context.Context, ref string) (*templates.Template, error) {
	if err := s.waitReady(ctx); err != nil {
		return nil, err
	}
	s.keepWarm()
	s.mu.Lock()
	current, errs, unloaded := slices.Clone(s.view), slices.Clone(s.viewErrs), slices.Clone(s.unloaded)
	name, _, versioned := strings.Cut(ref, "@")
	def, hasDef := s.defaults[name]
	// The published failure only describes the default listed now when
	// the published list had that same default; otherwise the default has
	// moved to a version still loading.
	listed, listedDefault := defaultKey(s.refs, name)
	var defErr error
	if p, ok := s.publishedDefaults[name]; ok && p == listed {
		defErr = s.defaultErrs[name]
	}
	s.mu.Unlock()
	if !versioned && listedDefault {
		// The listed default, never the latest version instead: until it
		// loads, the template isn't served by a bare name.
		if hasDef {
			return def, nil
		}
		if defErr != nil {
			// errs holds why; this says what to do, rather than to wait.
			hint := fmt.Errorf("%s's default version failed to load", name)
			if slices.ContainsFunc(current, func(t *templates.Template) bool { return t.Manifest.Name == name }) ||
				slices.ContainsFunc(unloaded, func(u templates.Unloaded) bool { return u.Name == name }) {
				hint = fmt.Errorf("%s's default version failed to load; name another version (list_templates lists them)", name)
			}
			return templates.Find(nil, ref, append(errs, hint))
		}
		return templates.Find(nil, ref, append(errs, fmt.Errorf("%s: its default version is still loading; try again shortly", name)))
	}
	if t, err := templates.Find(current, ref, errs); err == nil || !versioned {
		return t, err
	}
	return s.load(ctx, ref)
}

// load requests ref ("name@version") when the list names that version but
// loads it only on request, and waits up to loadWait for it: the build, why
// it failed, or that it is still loading. Otherwise, or once loaded, it
// answers as Get does from what is published.
func (s *Source) load(ctx context.Context, ref string) (*templates.Template, error) {
	name, version, _ := strings.Cut(ref, "@")
	// However the version is spelt (v1.0.0, 1.0.0), as templates.Find matches.
	listedLazy := func(r reference) bool {
		return r.lazy && r.name == name && !strings.HasPrefix(version, templates.DigestPrefix) && templates.CompareVersions(r.version, version) == 0
	}
	s.mu.Lock()
	i := slices.IndexFunc(s.refs, listedLazy)
	// Run is woken only by a new request: once requested, a version is
	// fetched, and a failed one retried, as Run's own schedule says.
	fresh := i >= 0 && !s.requested[s.refs[i].key()]
	if fresh {
		s.requested[s.refs[i].key()] = true
	}
	s.mu.Unlock()
	if fresh {
		select {
		case s.kick <- struct{}{}:
		default: // a wake-up is already pending
		}
	}
	timer := time.NewTimer(loadWait)
	defer timer.Stop()
	for {
		s.mu.Lock()
		current, errs, changed := slices.Clone(s.view), slices.Clone(s.viewErrs), s.changed
		// Still listed, and either not yet published (a refresh that read
		// the list before it was set is running) or published as unloaded.
		j := slices.IndexFunc(s.refs, listedLazy)
		var waiting bool
		var failed error
		if j >= 0 {
			k := s.refs[j].key()
			waiting = !s.publishedKeys[k] || slices.Contains(s.unloaded, templates.Unloaded{Name: name, Version: s.refs[j].version})
			if s.publishedKeys[k] {
				failed = s.lazyErrs[k]
			}
		}
		s.mu.Unlock()
		t, err := templates.Find(current, ref, errs)
		switch {
		case err == nil || i < 0:
			return t, err
		case failed != nil:
			// Not ErrTemplateNotFound: the version is listed, and Run
			// retries it, so a caller says why rather than that it's gone.
			return nil, fmt.Errorf("%s failed to load: %w", ref, failed)
		case !waiting:
			return t, err
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, fmt.Errorf("%s is still loading; try again shortly: %w", ref, ctx.Err())
		case <-timer.C:
			return nil, fmt.Errorf("%s is still loading; try again shortly", ref)
		}
	}
}

// Unloaded is the versions listed but loaded only on request (see
// Package.Version) that haven't loaded yet: list_templates names them
// without their files.
func (s *Source) Unloaded() []templates.Unloaded {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.unloaded)
}

// defaultKey is the key of the reference refs list as name's default, if
// one does.
func defaultKey(refs []reference, name string) (string, bool) {
	i := slices.IndexFunc(refs, func(r reference) bool { return r.def && r.parseErr == nil && r.name == name })
	if i < 0 {
		return "", false
	}
	return refs[i].key(), true
}

// IsDefault reports whether t is the build a bare name of its template gets.
func (s *Source) IsDefault(t *templates.Template) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	name := t.Manifest.Name
	if d := s.defaults[name]; d != nil {
		return d.Digest == t.Digest
	}
	if _, ok := defaultKey(s.refs, name); ok {
		return false // its listed default is still loading
	}
	// No listed default: a bare name gets what Get gives it.
	d, err := templates.Find(s.view, name, nil)
	return err == nil && d.Digest == t.Digest
}

// GetBuild returns the build o names, the exact package a stored preview
// rendered, from the cache or else fetched by its manifest digest and
// verified as a refresh would. It is refused once o's template is no longer
// configured from o's repository: removing a package, or moving it to
// another repository, revokes the previews made of it at once.
func (s *Source) GetBuild(ctx context.Context, o templates.Origin) (*templates.Template, error) {
	if err := s.waitReady(ctx); err != nil {
		return nil, err
	}
	d, err := digest.Parse(o.ManifestDigest)
	if err != nil {
		return nil, fmt.Errorf("%w: build %q: %w", templates.ErrTemplateNotFound, o.ManifestDigest, err)
	}
	r := parseRef(o.Repository + "@" + d.String())
	if r.parseErr != nil {
		return nil, fmt.Errorf("%w: %w", templates.ErrTemplateNotFound, r.parseErr)
	}
	now := s.now()
	s.mu.Lock()
	served := s.serves(r)
	b := s.builds[d]
	if served && b != nil {
		b.used = now
	}
	s.mu.Unlock()
	if !served {
		return nil, fmt.Errorf("%w: template %q is no longer served", templates.ErrTemplateNotFound, r.name)
	}
	if b != nil {
		return s.files(ctx, fromRepository(b.tpl, r.repository))
	}
	lctx, cancel := context.WithTimeout(ctx, registryTimeout)
	defer cancel()
	// A digest names the same build wherever it is kept, so the disk cache
	// answers without the registry.
	if b = s.fromDisk(lctx, d, r); b == nil {
		if b, err = s.download(lctx, r, d); err != nil {
			return nil, err
		}
	}
	if _, err := admit(r, b.tpl, s.verifier != nil); err != nil {
		return nil, fmt.Errorf("%s: %w", r.raw, err)
	}
	s.mu.Lock()
	// Removed while it loaded: revoked all the same.
	if !s.serves(r) {
		s.mu.Unlock()
		return nil, fmt.Errorf("%w: template %q is no longer served", templates.ErrTemplateNotFound, r.name)
	}
	// Left for the next refresh to evict, which holds the locks eviction
	// needs; until then the cache can be over its bound by the builds
	// creates fetched, which are builds the server served.
	b.used = now
	s.builds[d] = b
	s.mu.Unlock()
	return s.files(ctx, b.tpl)
}

// download fetches the build manifest digest d names from r's repository,
// verified and cached on disk as a refresh would. A build the registry no
// longer has is templates.ErrTemplateNotFound: no retry brings it back, so
// the caller is told to preview again.
func (s *Source) download(ctx context.Context, r reference, d digest.Digest) (*build, error) {
	target, err := s.open(r.repository)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", r.raw, err)
	}
	desc, err := target.Resolve(ctx, d.String())
	if errors.Is(err, errdef.ErrNotFound) {
		return nil, fmt.Errorf("%w: %s: %w", templates.ErrTemplateNotFound, r.raw, err)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: resolve: %w", r.raw, err)
	}
	if desc.Digest != d {
		return nil, fmt.Errorf("%s: the registry returned %s", r.raw, desc.Digest)
	}
	b, err := s.obtain(ctx, target, desc, r)
	if errors.Is(err, errdef.ErrNotFound) {
		// Its blobs deleted from the registry: as above.
		return nil, fmt.Errorf("%w: %w", templates.ErrTemplateNotFound, err)
	}
	return b, err
}

// files is t, a build this source serves, with its files: those another
// request holds, else read from the disk cache, every blob checked against
// its digest and the files against t's content digest, so what renders is
// the build that was verified (see sharedFiles). A build the cache no longer has (evicted by another process
// sharing it, or deleted as broken) is fetched again and verified.
func (s *Source) files(ctx context.Context, t *templates.Template) (*templates.Template, error) {
	d, err := digest.Parse(t.Origin.ManifestDigest)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", t.Manifest.Name, err)
	}
	fsys, err := s.sharedFiles(ctx, d, t.Digest)
	if err != nil && ctx.Err() == nil {
		r := parseRef(t.Origin.Repository + "@" + d.String())
		if !errors.Is(err, fs.ErrNotExist) {
			slog.Warn("cached template package unusable; fetching it again", "ref", r.raw, "err", err)
		}
		if err = s.fetchAgain(ctx, r, d); err == nil {
			fsys, err = s.sharedFiles(ctx, d, t.Digest)
		}
	}
	if err != nil {
		return nil, err
	}
	c := *t
	c.FS = fsys
	return &c, nil
}

// sharedFS is one build's files, read and verified once and shared by the
// requests rendering it at the same time. Templates hold it as their FS,
// which keeps it alive while any of them is in use.
type sharedFS struct{ fs.FS }

// readingFiles is one read sharedFiles has under way: done closes when it
// ends, with fsys or err its outcome.
type readingFiles struct {
	done chan struct{}
	fsys *sharedFS
	err  error
}

// sharedFiles is the files of the build manifest digest d names, which must
// have content digest want: those another request holds, else read from the
// disk cache (readFiles), once for all requests that ask at the same time.
func (s *Source) sharedFiles(ctx context.Context, d digest.Digest, want string) (*sharedFS, error) {
	s.mu.Lock()
	if f := s.shared[d].Value(); f != nil {
		s.mu.Unlock()
		return f, nil
	}
	r, busy := s.reading[d]
	if !busy {
		r = &readingFiles{done: make(chan struct{})}
		s.reading[d] = r
	}
	s.mu.Unlock()
	if !busy {
		// Not cut short by this request's cancellation: others may be
		// waiting on it, and it only reads the local disk.
		fsys, err := s.readFiles(context.WithoutCancel(ctx), d, want)
		s.mu.Lock()
		delete(s.reading, d)
		if err == nil {
			r.fsys = &sharedFS{fsys}
			wp := weak.Make(r.fsys)
			s.shared[d] = wp
			// Drop the entry once its files are collected, unless a newer
			// read has replaced it.
			runtime.AddCleanup(r.fsys, func(d digest.Digest) {
				s.mu.Lock()
				defer s.mu.Unlock()
				if s.shared[d] == wp {
					delete(s.shared, d)
				}
			}, d)
		}
		s.mu.Unlock()
		r.err = err
		close(r.done)
	}
	// Checked first: select chooses at random when both are ready, and a
	// read that has finished must answer even a caller that has gone.
	select {
	case <-r.done:
		return r.fsys, r.err
	default:
	}
	select {
	case <-r.done:
		return r.fsys, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// refetch is one download fetchAgain has under way: done closes when it
// ends, with err its outcome.
type refetch struct {
	done chan struct{}
	err  error
}

// fetchAgain downloads the build d names from r's repository into the disk
// cache, once however many requests ask for it at the same time. The
// download runs on its own, bounded by registryTimeout, so it outlives the
// request that started it, which others may be waiting on, while that
// request still returns as soon as it is cancelled. Keyed by repository too:
// a download from one repository says nothing of another's.
func (s *Source) fetchAgain(ctx context.Context, r reference, d digest.Digest) error {
	key := r.repository + "@" + d.String()
	s.mu.Lock()
	f, busy := s.refetching[key]
	if !busy {
		f = &refetch{done: make(chan struct{})}
		s.refetching[key] = f
	}
	s.mu.Unlock()
	if !busy {
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), registryTimeout)
		go func() {
			defer cancel()
			_, err := s.download(dctx, r, d)
			s.mu.Lock()
			delete(s.refetching, key)
			s.mu.Unlock()
			f.err = err
			close(f.done)
		}()
	}
	select {
	case <-f.done:
		return f.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// inUse is the builds this source holds, which may be served (DiskCache.inUse).
func (s *Source) inUse() map[digest.Digest]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[digest.Digest]bool, len(s.builds)+len(s.view))
	for d := range s.builds {
		out[d] = true
	}
	for _, t := range s.view {
		out[digest.Digest(t.Origin.ManifestDigest)] = true
	}
	return out
}

// readFiles is the files of the build the disk cache holds for manifest
// digest d, which must have content digest want, or an error wrapping
// fs.ErrNotExist when the cache has none. An entry whose files don't load
// or match is deleted.
func (s *Source) readFiles(ctx context.Context, d digest.Digest, want string) (fs.FS, error) {
	c, err := s.disk.read(ctx, d)
	if err != nil {
		return nil, err
	}
	tpl, err := load(ctx, c.target, c.manifest)
	if err == nil && tpl.Digest != want {
		err = fmt.Errorf("its files have digest %s, not %s", tpl.Digest, want)
	}
	if err != nil {
		if ctx.Err() == nil {
			s.disk.remove(d)
		}
		return nil, fmt.Errorf("cached %s: %w", d, err)
	}
	return tpl.FS, nil
}

// refresh fetches the references that are due and publishes each one's
// current build for List and Get, after every fetch, so a slow registry
// doesn't hold back templates that already loaded. A reference that fails
// but still has a last good build is logged, and that build served. It
// returns when the next reference comes due; zero if none will.
func (s *Source) refresh(ctx context.Context) time.Time {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	s.mu.Lock()
	refs, known, revision := slices.Clone(s.refs), s.refsKnown, s.refsRevision
	s.mu.Unlock()
	// Until refs are given there is nothing to load, and publishing an empty
	// view would let waitReady answer "no templates" as if it were complete.
	if !known {
		return time.Time{}
	}
	if s.revoke(refs) {
		// Published at once, so List and Get by name stop serving a revoked
		// build now rather than after the first fetch, which can take a
		// while. Only then: a package that merely moves to a new ref keeps
		// serving its current build until the new one has loaded.
		s.publish(refs, revision)
	}
	now := s.now()
	s.mu.Lock()
	requested := maps.Clone(s.requested)
	s.mu.Unlock()
	keep := map[string]bool{}
	for _, r := range refs {
		keep[r.key()] = true
		if r.parseErr != nil || (r.lazy && !requested[r.key()]) {
			continue
		}
		e := s.current[r.key()]
		if e == nil {
			e = &entry{}
			s.current[r.key()] = e
		}
		if !due(*e, now) {
			continue
		}
		tpl, err := s.fetch(ctx, r, now)
		var note fetchNote
		*e, note = afterFetch(*e, tpl, err, r.pinned, ctx.Err() != nil, now)
		switch note {
		case noteServingLastGood:
			slog.Warn("template package unavailable; serving its last good build", "ref", r.raw, "build", e.tpl.Ref(), "err", err)
		case noteUnavailable:
			slog.Warn("template package unavailable", "ref", r.raw, "err", err)
		case noteServingCached:
			slog.Warn("registry unreachable; serving the build the disk cache has for it", "ref", r.raw, "build", e.tpl.Ref(), "err", err)
		}
		s.publish(refs, revision)
	}
	// A reference that was removed stops pinning its build in the cache,
	// and a request for it lapses.
	for k := range s.current {
		if !keep[k] {
			delete(s.current, k)
		}
	}
	// Against the references listed now, not refs: a request Get made for
	// a reference set after this refresh read refs must survive for the
	// next refresh, which the set kicked.
	s.mu.Lock()
	listed := map[string]bool{}
	for _, r := range s.refs {
		listed[r.key()] = true
	}
	for k := range s.requested {
		if !listed[k] {
			delete(s.requested, k)
		}
	}
	s.mu.Unlock()
	s.publish(refs, revision)
	s.mu.Lock()
	s.evict()
	s.mu.Unlock()
	s.readyOnce.Do(func() { close(s.ready) })
	return nextWake(refs, s.current, requested)
}

// revoke drops the cached builds of every installation that is gone (see
// revoked), and reports whether there was one. It runs before any fetch, so
// a build loaded for the new installation is never caught. Called with
// s.refreshMu held.
func (s *Source) revoke(refs []reference) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	gone, installed := revoked(s.installed, refs)
	for _, name := range gone {
		delete(s.previous, name)
		for d, b := range s.builds {
			if b.tpl.Manifest.Name == name {
				delete(s.builds, d)
			}
		}
	}
	s.installed = installed
	s.repositories = map[string]bool{}
	for _, r := range refs {
		if r.parseErr == nil {
			s.repositories[r.repository] = true
		}
	}
	return len(gone) > 0
}

// publish makes the builds refs currently resolve to visible to List and
// Get (see view). Called with s.refreshMu held.
func (s *Source) publish(refs []reference, revision int64) {
	p := view(refs, s.current, s.previous)
	s.previous = p.previous
	defs := map[string]string{}
	for _, r := range refs {
		if _, seen := defs[r.name]; !seen && r.def && r.parseErr == nil {
			defs[r.name] = r.key() // the first, as defaultKey picks
		}
	}
	s.mu.Lock()
	s.view, s.viewErrs, s.defaults, s.defaultErrs = p.view, p.errs, p.defaults, p.defaultErrs
	s.unloaded, s.lazyErrs = p.unloaded, p.lazyErrs
	s.publishedKeys = map[string]bool{}
	for _, r := range refs {
		s.publishedKeys[r.key()] = true
	}
	s.publishedRevision, s.publishedDefaults = revision, defs
	s.published = true
	close(s.changed)
	s.changed = make(chan struct{})
	s.mu.Unlock()
}

// fetch resolves r and returns its build, from the cache when the digest is
// already known. Called with s.refreshMu held, from Run, whose context ends
// with the server.
func (s *Source) fetch(parent context.Context, r reference, now time.Time) (*templates.Template, error) {
	ctx, cancel := context.WithTimeout(parent, registryTimeout)
	defer cancel()
	// An opener's error is configuration (a repository name, a credential
	// store), not an outage, so it isn't served from the cache.
	target, err := s.open(r.repository)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", r.raw, err)
	}
	desc, err := target.Resolve(ctx, r.ref)
	if err != nil {
		return s.stale(parent, r, now, fmt.Errorf("%s: resolve: %w", r.raw, err))
	}
	s.mu.Lock()
	b := s.builds[desc.Digest]
	s.mu.Unlock()
	if b == nil {
		if b, err = s.obtain(ctx, target, desc, r); err != nil {
			return nil, err
		}
	}
	cache, err := admit(r, b.tpl, s.verifier != nil)
	if cache {
		s.mu.Lock()
		b.used = now
		s.builds[desc.Digest] = b
		s.mu.Unlock()
	}
	if err != nil {
		return nil, fmt.Errorf("%s (%s): %w", r.raw, desc.Digest, err)
	}
	// Recorded only once the build is served, so an outage serves the last
	// good build rather than a digest that never loaded.
	s.disk.touch(desc.Digest)
	if !r.pinned {
		if err := s.disk.recordTag(r.repository, r.ref, desc.Digest); err != nil {
			slog.Warn("template package tag not recorded in the disk cache", "ref", r.raw, "err", err)
		}
	}
	// Named for r's repository, so a preview made of it records a repository
	// that serves it, even when the build was first loaded from another.
	return fromRepository(b.tpl, r.repository), nil
}

// fromRepository is t as served from repository: the same manifest copied
// into another repository is the same build, cached once, but a create's
// audit event names the repository its preview recorded.
func fromRepository(t *templates.Template, repository string) *templates.Template {
	if t.Origin.Repository == repository {
		return t
	}
	c := *t
	c.Origin.Repository = repository
	return &c
}

// serves reports whether r's template is still configured, from r's
// repository. Called with s.mu held.
func (s *Source) serves(r reference) bool {
	return s.installed[r.name] && s.repositories[r.repository]
}

// stale is what a fetch of r that couldn't reach the registry (err) can
// still serve: the build the disk cache has for the digest r last resolved
// to (or is pinned to), as a staleError, so the refresh serves it and tries
// the registry again soon. Otherwise err. ctx is the refresh's own, not the
// fetch's, whose deadline a registry that timed out has used up.
func (s *Source) stale(ctx context.Context, r reference, now time.Time, err error) (*templates.Template, error) {
	// A shutdown isn't an outage, and a registry that answered (the tag is
	// gone, or access is denied, as some registries answer for a deleted
	// package) was reached: neither is served from the cache. Nor is a
	// reference this process already serves a build of: the refresh keeps
	// serving that last good build, which the disk's record may not be.
	if ctx.Err() != nil || registryAnswered(err) {
		return nil, err
	}
	if e := s.current[r.key()]; e != nil && e.tpl != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, registryTimeout)
	defer cancel()
	var d digest.Digest
	if r.pinned {
		pd, perr := digest.Parse(r.ref)
		if perr != nil {
			return nil, err
		}
		d = pd
	} else {
		td, ok := s.disk.tag(r.repository, r.ref)
		if !ok {
			return nil, err
		}
		d = td
	}
	s.mu.Lock()
	b := s.builds[d]
	s.mu.Unlock()
	if b == nil {
		if b = s.fromDisk(ctx, d, r); b == nil {
			return nil, err
		}
	}
	if cache, aerr := admit(r, b.tpl, s.verifier != nil); aerr != nil || !cache {
		return nil, err
	}
	s.mu.Lock()
	b.used = now
	s.builds[d] = b
	s.mu.Unlock()
	return fromRepository(b.tpl, r.repository), staleError{err}
}

// registryAnswered reports whether err is the registry's own answer, a 4xx,
// rather than a failure to reach it. A timeout or rate limit (408, 429) is
// a registry that can't serve now, an outage like a 5xx.
func registryAnswered(err error) bool {
	if errors.Is(err, errdef.ErrNotFound) {
		return true
	}
	var resp *errcode.ErrorResponse
	if !errors.As(err, &resp) {
		return false
	}
	switch resp.StatusCode {
	case http.StatusRequestTimeout, http.StatusTooManyRequests:
		return false
	}
	return resp.StatusCode >= http.StatusBadRequest && resp.StatusCode < http.StatusInternalServerError
}

// staleError is a fetch that served a cached build because the registry
// couldn't be reached (see stale).
type staleError struct{ err error }

func (e staleError) Error() string { return e.err.Error() }
func (e staleError) Unwrap() error { return e.err }

// obtain verifies and loads the package desc names, reached through r: from
// the disk cache when it has it, else from target, caching what was read.
// A package that can't be cached isn't served, since its files are read
// from the cache.
func (s *Source) obtain(ctx context.Context, target oras.ReadOnlyTarget, desc ocispec.Descriptor, r reference) (*build, error) {
	if b := s.fromDisk(ctx, desc.Digest, r); b != nil {
		return b, nil
	}
	rec := newRecorder(target)
	b, err := s.loadBuild(ctx, rec, desc, r)
	if err != nil {
		return nil, err
	}
	if err := s.disk.save(desc, rec.recordedBlobs()); err != nil {
		return nil, fmt.Errorf("%s (%s): caching on disk, which its files are served from: %w", r.raw, desc.Digest, err)
	}
	return b, nil
}

// fromDisk is the build the disk cache holds for manifest digest d,
// verified and loaded as a fetch through r would; nil when it has none. One
// that fails is deleted, to be fetched again.
func (s *Source) fromDisk(ctx context.Context, d digest.Digest, r reference) *build {
	c, err := s.disk.load(ctx, d)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			slog.Warn("disk cache", "ref", r.raw, "err", err)
		}
		return nil
	}
	b, err := s.loadBuild(ctx, c.target, c.manifest, r)
	if err != nil {
		if ctx.Err() != nil {
			// Cut short, not broken: keep it for the next load.
			return nil
		}
		s.disk.remove(d)
		slog.Warn("cached template package didn't load; fetching it again", "ref", r.raw, "digest", d, "err", err)
		return nil
	}
	return b
}

// loadBuild verifies and loads the package desc names, reached through r,
// keeping only its manifest and digests: files reads its files when it is
// served. It verifies before downloading the layer, so an unsigned
// package's contents are never read; a cached build was verified when
// loaded, and the signature covers the digest, wherever it was found.
func (s *Source) loadBuild(ctx context.Context, target oras.ReadOnlyTarget, desc ocispec.Descriptor, r reference) (*build, error) {
	var signer string
	if s.verifier != nil {
		var err error
		if signer, err = s.verifier.verify(ctx, target, desc); err != nil {
			return nil, fmt.Errorf("%s (%s): %w", r.raw, desc.Digest, err)
		}
		slog.Info("verified template package", "ref", r.raw, "digest", desc.Digest, "signer", signer)
	}
	tpl, err := load(ctx, target, desc)
	if err != nil {
		return nil, fmt.Errorf("%s (%s): %w", r.raw, desc.Digest, err)
	}
	tpl.Origin = templates.Origin{Repository: r.repository, ManifestDigest: desc.Digest.String(), Signer: signer}
	tpl.FS = nil
	return &build{tpl: tpl}, nil
}

// load reads and validates the package desc names.
func load(ctx context.Context, target oras.ReadOnlyTarget, desc ocispec.Descriptor) (*templates.Template, error) {
	if err := checkManifest(desc); err != nil {
		return nil, err
	}
	b, err := content.FetchAll(ctx, target, desc)
	if err != nil {
		return nil, fmt.Errorf("fetch manifest: %w", err)
	}
	var m ocispec.Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("parse manifest: %w", err)
	}
	layer, err := templateLayer(m)
	if err != nil {
		return nil, err
	}
	gz, err := content.FetchAll(ctx, target, layer) // verifies size and digest
	if err != nil {
		return nil, fmt.Errorf("fetch layer: %w", err)
	}
	fsys, err := unpack(bytes.NewReader(gz), layer.Annotations[ocispec.AnnotationTitle])
	if err != nil {
		return nil, err
	}
	return templates.Load(fsys)
}

// evict trims the cache to maxCachedBuilds (see evictions). Called with
// s.refreshMu and s.mu held.
func (s *Source) evict() {
	for _, d := range evictions(s.builds, s.current, maxCachedBuilds) {
		delete(s.builds, d)
	}
}

// Remote opens repositories on their registries, with credentials from the
// Docker config ($DOCKER_CONFIG or ~/.docker/config.json, as written by
// `docker login` or `oras login`). Loopback registries are reached over
// plain HTTP, as Docker does, so credentials never cross a network unencrypted.
func Remote() (Opener, error) {
	store, err := credentials.NewStoreFromDocker(credentials.StoreOptions{})
	if err != nil {
		return nil, fmt.Errorf("registry credentials: %w", err)
	}
	client := &auth.Client{
		Client:     retry.DefaultClient,
		Cache:      auth.NewCache(),
		Credential: credentials.Credential(store),
	}
	return func(repository string) (oras.Target, error) {
		repo, err := remote.NewRepository(repository)
		if err != nil {
			return nil, err
		}
		repo.Client = client
		repo.PlainHTTP = isLoopback(repo.Reference.Host())
		return repo, nil
	}, nil
}

func isLoopback(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
