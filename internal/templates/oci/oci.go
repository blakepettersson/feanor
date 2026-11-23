// Package oci serves templates from OCI registries.
//
// Each configured reference names one template package. A tag is resolved
// to a manifest digest, and that same digest is then fetched, so the content
// can't change between resolving and reading. Tags are re-resolved after
// ResolveInterval; a reference pinned with @sha256: never is. Builds are
// cached by manifest digest, which also lets create_project fetch a build a
// tag has since moved away from.
//
// With a Verifier, a package is used only once a Sigstore bundle attached
// to its manifest digest verifies against the trust policy; otherwise
// unsigned packages must be allowed explicitly.
//
// Registry calls happen only in Run, in the background: List and Get read
// what the last refresh loaded, so a tool call never waits on a registry.
// The set of references can change while running (SetRefs), as Package
// resources come and go.
package oci

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/registry"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/credentials"
	"oras.land/oras-go/v2/registry/remote/retry"

	"github.com/blakepettersson/feanor/internal/templates"
)

const (
	// DefaultResolveInterval bounds how stale a tag's digest may get.
	DefaultResolveInterval = 5 * time.Minute
	// errorRetry is how soon a failed reference is tried again; shorter than
	// the resolve interval so a registry blip heals quickly.
	errorRetry = 30 * time.Second
	// registryTimeout bounds one reference's resolve and fetch.
	registryTimeout = 30 * time.Second
	// maxCachedBuilds bounds the cache. Builds no reference points at any
	// more are evicted first, least recently used; they only serve previews
	// made before a tag moved.
	maxCachedBuilds = 64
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
	// ResolveInterval is how often tags are re-resolved; 0 means
	// DefaultResolveInterval.
	ResolveInterval time.Duration
	// Open opens repositories; nil means Remote.
	Open Opener
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// OnPublish, if set, receives every reference's state each time List and
	// Get see a new view: for writing Package status. It is called from Run
	// and must not block.
	OnPublish func([]RefStatus)
}

// RefStatus is what one reference resolves to, as of the last publish.
type RefStatus struct {
	Ref Ref
	// Template is the build being served; nil until one has loaded.
	Template *templates.Template
	// Err is the latest attempt's error. With a Template, that last good
	// build is still served; with neither set, the first fetch is pending.
	Err error
	// Pending means Ref changed and its first fetch hasn't finished: the
	// Template is the build this installation served under its previous ref.
	Pending bool
}

// Ref is one template package to serve.
type Ref struct {
	// Ref is registry/path/name:tag, optionally pinned as :tag@sha256:… or
	// @sha256:….
	Ref string
	// Name is the template name the package must declare. Empty means the
	// repository's last path segment; a Package resource sets its own name.
	Name string
	// ID identifies the object that installed the package, such as a
	// Package's UID; empty for flags. A new ID under the same name is a new
	// installation: the old one's builds are revoked, even if the watch only
	// ever saw the name present (a delete and recreate between two lists).
	ID string
}

type reference struct {
	raw        string // as configured, for messages
	repository string // registry/path
	ref        string // the tag or digest to resolve
	pinned     bool
	name       string // the template name the package must declare
	nameFrom   string // what name comes from, for the mismatch message
	id         string // Ref.ID
	parseErr   error  // set if raw isn't a usable reference
	in         Ref    // as given, for RefStatus
}

type installedBuild struct {
	id  string
	tpl *templates.Template
}

// key identifies a reference's entry. The name is part of it: a Package
// renamed over the same ref must be checked again, not served from an entry
// that passed under the old name.
func (r reference) key() string { return r.raw + "\x00" + r.name + "\x00" + r.id }

// entry is what one reference currently resolves to.
type entry struct {
	tpl  *templates.Template // last good build; nil if there never was one
	err  error               // the last attempt's error, if it failed
	next time.Time           // when to resolve again
}

type build struct {
	tpl  *templates.Template
	used time.Time
}

// Source is a templates.Source backed by OCI registries. It is safe for
// concurrent use; registry calls are made one reference at a time, by Run.
type Source struct {
	open     Opener
	verifier *Verifier // nil: unsigned packages are allowed
	interval time.Duration
	now      func() time.Time

	// refreshMu serializes refreshes, and so registry calls, and guards current.
	refreshMu sync.Mutex
	current   map[string]*entry // by reference.key
	// previous is the build each installation (template name, Ref.ID) last
	// served, so a ref change keeps serving it until the new ref's first
	// fetch finishes: a promotion doesn't hide the template while it loads.
	// If that fetch fails, the template is reported as failed instead.
	previous map[string]installedBuild

	// mu guards everything below and is never held across a registry call,
	// so reads never wait on a refresh.
	mu        sync.Mutex
	refs      []reference              // what to serve, as last set
	refsKnown bool                     // refs were given, even if empty
	builds    map[digest.Digest]*build // by manifest digest
	view      []*templates.Template    // the last refresh's builds, sorted
	viewErrs  []error                  // the last refresh's refs with no build
	published bool                     // view has been set at least once
	// served holds the template names of the references last refreshed;
	// cached builds are served by digest only under these names. Not keyed
	// by repository: a cached build keeps the repository it was first loaded
	// from, so a package copied to another repository still matches.
	served map[string]bool
	// installed is each configured template name's installation ID, as of
	// the last refresh, for revoke.
	installed map[string]string

	ready     chan struct{} // closed after the first refresh with refs known
	readyOnce sync.Once
	kick      chan struct{} // wakes Run when refs change
	readyWait time.Duration // maxReadyWait; shorter in tests
	onPublish func([]RefStatus)
}

var _ templates.Source = (*Source)(nil)

// New checks the options and parses the references. It contacts no registry:
// Run fetches. With no Refs, reads wait until SetRefs has been called and
// refreshed, so a server watching Package resources doesn't start out empty.
func New(o Options) (*Source, error) {
	if (o.Verifier == nil) == !o.AllowUnsigned {
		return nil, errors.New("choose one: a trust policy to verify template packages, or allow unsigned packages")
	}
	if o.ResolveInterval < 0 {
		return nil, fmt.Errorf("resolve interval %s must not be negative", o.ResolveInterval)
	}
	s := &Source{
		open:      o.Open,
		verifier:  o.Verifier,
		interval:  cmp.Or(o.ResolveInterval, DefaultResolveInterval),
		now:       o.Now,
		current:   map[string]*entry{},
		previous:  map[string]installedBuild{},
		builds:    map[digest.Digest]*build{},
		ready:     make(chan struct{}),
		kick:      make(chan struct{}, 1),
		readyWait: maxReadyWait,
		onPublish: o.OnPublish,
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
	if len(o.Refs) > 0 {
		refs := make([]Ref, 0, len(o.Refs))
		for _, r := range o.Refs {
			refs = append(refs, Ref{Ref: r})
		}
		// Configured by hand, so a bad reference is a startup error.
		if err := s.SetRefs(refs); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// SetRefs replaces the references to serve and wakes Run. A reference that
// doesn't parse is kept, as an error that List and Get report, and also
// returned; the others take effect either way.
func (s *Source) SetRefs(refs []Ref) error {
	parsed := make([]reference, 0, len(refs))
	var errs []error
	for _, r := range refs {
		pr := parseRef(r)
		if pr.parseErr != nil {
			errs = append(errs, pr.parseErr)
		}
		parsed = append(parsed, pr)
	}
	s.mu.Lock()
	s.refs, s.refsKnown = parsed, true
	s.mu.Unlock()
	select {
	case s.kick <- struct{}{}:
	default: // a wake-up is already pending
	}
	return errors.Join(errs...)
}

func parseRef(in Ref) reference {
	out := reference{raw: in.Ref, name: in.Name, id: in.ID, in: in, nameFrom: "its Package is named"}
	r, err := registry.ParseReference(in.Ref)
	switch {
	case err != nil:
		out.parseErr = fmt.Errorf("template package %q: %w", in.Ref, err)
		return out
	case r.Reference == "":
		out.parseErr = fmt.Errorf("template package %q: add a tag or digest, e.g. %s:1.0.0", in.Ref, in.Ref)
		return out
	}
	_, digestErr := r.Digest()
	out.repository, out.ref, out.pinned = r.Registry+"/"+r.Repository, r.Reference, digestErr == nil
	if out.name == "" {
		out.name, out.nameFrom = path.Base(r.Repository), "its repository is named"
	}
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
// reference with no build is skipped (Run logs why), unless none loaded.
func (s *Source) List(ctx context.Context) ([]*templates.Template, error) {
	if err := s.waitReady(ctx); err != nil {
		return nil, err
	}
	s.mu.Lock()
	current, errs := slices.Clone(s.view), slices.Clone(s.viewErrs)
	s.mu.Unlock()
	if len(current) == 0 && len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return current, nil
}

// Get resolves ref as templates.Source documents. A digest ref also matches
// cached builds a tag has moved away from, so a preview made before the move
// can still be created.
func (s *Source) Get(ctx context.Context, ref string) (*templates.Template, error) {
	if err := s.waitReady(ctx); err != nil {
		return nil, err
	}
	s.mu.Lock()
	current, errs := slices.Clone(s.view), slices.Clone(s.viewErrs)
	s.mu.Unlock()
	if _, v, _ := strings.Cut(ref, "@"); strings.HasPrefix(v, templates.DigestPrefix) {
		return s.findBuild(ref, errs)
	}
	return templates.Find(current, ref, errs)
}

// findBuild resolves a digest ref among the cached builds and marks the match
// used, so eviction spares builds that outstanding previews still name. Only
// builds of a template name still configured count, from any repository;
// revoke drops the rest, so removing a Package revokes its builds for good.
func (s *Source) findBuild(ref string, errs []error) (*templates.Template, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := make([]*templates.Template, 0, len(s.builds))
	for _, b := range s.builds {
		if s.served[b.tpl.Manifest.Name] {
			all = append(all, b.tpl)
		}
	}
	templates.Sort(all)
	t, err := templates.Find(all, ref, errs)
	if err != nil {
		return nil, err
	}
	now := s.now()
	for _, b := range s.builds {
		if b.tpl == t {
			b.used = now
		}
	}
	return t, nil
}

// refresh resolves the references that are due and publishes each one's
// current build for List and Get, after every fetch, so a slow registry
// doesn't hold back templates that already loaded. A reference that fails
// but still has a last good build is logged, and that build served. It
// returns when the next reference comes due; zero if none will.
func (s *Source) refresh(ctx context.Context) time.Time {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	s.mu.Lock()
	refs, known := slices.Clone(s.refs), s.refsKnown
	s.mu.Unlock()
	// Until refs are given there is nothing to load, and publishing an empty
	// view would let waitReady answer "no templates" as if it were complete.
	if !known {
		return time.Time{}
	}
	if s.revoke(refs) {
		// Published at once, so List and Get by name stop serving a revoked
		// build now rather than after the first fetch, which can take a
		// while. Only then: a Package that merely moves to a new tag keeps
		// serving its current build until the new one has loaded.
		s.publish(refs)
	}
	now := s.now()
	var next time.Time
	keep := map[string]bool{}
	for _, r := range refs {
		keep[r.key()] = true
		if r.parseErr != nil {
			continue
		}
		e := s.current[r.key()]
		if e == nil {
			e = &entry{}
			s.current[r.key()] = e
		}
		if due := !now.Before(e.next) && (!r.pinned || e.tpl == nil); due {
			tpl, err := s.fetch(ctx, r, now)
			switch {
			case err == nil:
				*e = entry{tpl: tpl, next: now.Add(s.interval)}
			case ctx.Err() != nil:
				// Shutting down: not the package's fault, and not worth a warning.
				e.next = now
			case e.tpl != nil:
				slog.Warn("template package unavailable; serving its last good build", "ref", r.raw, "build", e.tpl.Ref(), "err", err)
				e.err, e.next = err, now.Add(errorRetry)
			default:
				slog.Warn("template package unavailable", "ref", r.raw, "err", err)
				e.err, e.next = err, now.Add(errorRetry)
			}
			s.publish(refs)
		}
		if !r.pinned || e.tpl == nil {
			if next.IsZero() || e.next.Before(next) {
				next = e.next
			}
		}
	}
	// A reference that was removed stops pinning its build in the cache.
	for k := range s.current {
		if !keep[k] {
			delete(s.current, k)
		}
	}
	s.publish(refs)
	s.mu.Lock()
	s.evict()
	s.mu.Unlock()
	s.readyOnce.Do(func() { close(s.ready) })
	return next
}

// revoke drops the cached builds of every installation that is gone, and
// reports whether there was one: a
// template name no longer configured, or configured under a new ID. It runs
// before any fetch, so a build loaded for the new installation is never
// caught. A reference that doesn't parse still names its template: a typo
// in a Package's ref hides its builds until fixed, rather than revoking them.
// Called with s.refreshMu held.
func (s *Source) revoke(refs []reference) (revoked bool) {
	installed := map[string]string{} // template name -> installation ID
	for _, r := range refs {
		installed[r.name] = r.id
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, id := range s.installed {
		if now, ok := installed[name]; ok && now == id {
			continue
		}
		revoked = true
		delete(s.previous, name)
		for d, b := range s.builds {
			if b.tpl.Manifest.Name == name {
				delete(s.builds, d)
			}
		}
	}
	s.installed = installed
	return revoked
}

// publish makes the builds refs currently resolve to visible to List and
// Get. A reference not fetched yet is reported as still loading. Called with
// s.refreshMu held.
func (s *Source) publish(refs []reference) {
	var out []*templates.Template
	var errs []error
	statuses := make([]RefStatus, 0, len(refs))
	served := map[string]bool{}
	for _, r := range refs {
		if r.parseErr != nil {
			errs = append(errs, r.parseErr)
			statuses = append(statuses, RefStatus{Ref: r.in, Err: r.parseErr})
			continue
		}
		served[r.name] = true
		st := RefStatus{Ref: r.in}
		if e := s.current[r.key()]; e != nil {
			st.Template, st.Err = e.tpl, e.err
		}
		switch prev, ok := s.previous[r.name]; {
		case st.Template != nil:
			s.previous[r.name] = installedBuild{id: r.id, tpl: st.Template}
		case st.Err != nil:
			// The new ref failed: the promotion is reported as failed, and
			// moving the ref again must not bring the old build back.
			delete(s.previous, r.name)
		case ok && prev.id == r.id:
			// Same installation, new ref not fetched yet: keep serving.
			st.Template, st.Pending = prev.tpl, true
		}
		statuses = append(statuses, st)
		switch {
		case st.Template == nil && st.Err == nil:
			errs = append(errs, fmt.Errorf("%s: still loading; try again shortly", r.raw))
		case st.Template == nil:
			errs = append(errs, st.Err)
		case !slices.ContainsFunc(out, func(t *templates.Template) bool { return t.Digest == st.Template.Digest }):
			// References to the same files list them once: a tag and its pinned
			// digest, one ref repeated, or two manifests packing the same files
			// (each push stamps its own creation time, so its own digest).
			out = append(out, st.Template)
		}
	}
	templates.Sort(out)
	s.mu.Lock()
	s.view, s.viewErrs, s.served = out, errs, served
	s.published = true
	s.mu.Unlock()
	if s.onPublish != nil {
		s.onPublish(statuses)
	}
}

// fetch resolves r and returns its build, from the cache when the digest is
// already known. Called with s.refreshMu held, from Run, whose context ends
// with the server.
func (s *Source) fetch(ctx context.Context, r reference, now time.Time) (*templates.Template, error) {
	ctx, cancel := context.WithTimeout(ctx, registryTimeout)
	defer cancel()
	target, err := s.open(r.repository)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", r.raw, err)
	}
	desc, err := target.Resolve(ctx, r.ref)
	if err != nil {
		return nil, fmt.Errorf("%s: resolve: %w", r.raw, err)
	}
	s.mu.Lock()
	b := s.builds[desc.Digest]
	s.mu.Unlock()
	if b == nil {
		// Verify before downloading the layer: an unsigned package's
		// contents are never read. A cached build was verified when loaded,
		// and the signature covers the digest, wherever it was found.
		var signer string
		if s.verifier != nil {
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
		b = &build{tpl: tpl}
	}
	// Checked on cache hits too, since the same manifest can be copied into
	// another repository. Otherwise a package in one repository could stand
	// in for another template, past the allow-list.
	if b.tpl.Manifest.Name != r.name {
		return nil, fmt.Errorf("%s: the package declares template %q, but %s %q; they must match", r.raw, b.tpl.Manifest.Name, r.nameFrom, r.name)
	}
	s.mu.Lock()
	b.used = now
	s.builds[desc.Digest] = b
	s.mu.Unlock()
	return b.tpl, nil
}

// load reads and validates the package desc names.
func load(ctx context.Context, target oras.ReadOnlyTarget, desc ocispec.Descriptor) (*templates.Template, error) {
	if desc.MediaType != ocispec.MediaTypeImageManifest {
		return nil, fmt.Errorf("not an OCI image manifest (media type %q)", desc.MediaType)
	}
	if desc.Size > maxManifestBytes {
		return nil, fmt.Errorf("manifest is %d bytes; the limit is %d", desc.Size, maxManifestBytes)
	}
	b, err := content.FetchAll(ctx, target, desc)
	if err != nil {
		return nil, fmt.Errorf("fetch manifest: %w", err)
	}
	var m ocispec.Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("parse manifest: %w", err)
	}
	// oras writes the type to the config media type for pre-1.1 manifests.
	if m.ArtifactType != ArtifactType && m.Config.MediaType != ArtifactType {
		return nil, fmt.Errorf("not a template package: artifactType is %q, want %q", cmp.Or(m.ArtifactType, m.Config.MediaType), ArtifactType)
	}
	if len(m.Layers) != 1 || m.Layers[0].MediaType != layerMediaType {
		return nil, fmt.Errorf("a template package has exactly one %s layer", layerMediaType)
	}
	layer := m.Layers[0]
	if layer.Size > maxLayerBytes {
		return nil, fmt.Errorf("layer is %d bytes; the limit is %d MiB", layer.Size, maxLayerBytes>>20)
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

// evict trims the cache to maxCachedBuilds, keeping every build a reference
// currently points at. Called with s.refreshMu and s.mu held.
func (s *Source) evict() {
	if len(s.builds) <= maxCachedBuilds {
		return
	}
	inUse := map[*templates.Template]bool{}
	for _, e := range s.current {
		inUse[e.tpl] = true
	}
	keys := slices.SortedFunc(maps.Keys(s.builds), func(a, b digest.Digest) int {
		return s.builds[a].used.Compare(s.builds[b].used)
	})
	for _, k := range keys {
		if len(s.builds) <= maxCachedBuilds {
			return
		}
		if !inUse[s.builds[k].tpl] {
			delete(s.builds, k)
		}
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
