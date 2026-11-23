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
}

type reference struct {
	raw        string // as configured, for messages
	repository string // registry/path
	ref        string // the tag or digest to resolve
	pinned     bool
	name       string // the template name the package must declare
}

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
// concurrent use; registry calls are made one reference at a time.
type Source struct {
	refs     []reference
	open     Opener
	verifier *Verifier // nil: unsigned packages are allowed
	interval time.Duration
	now      func() time.Time

	// refreshMu serializes refreshes, and so registry calls, and guards current.
	refreshMu sync.Mutex
	current   map[string]*entry // by reference.raw

	// mu guards builds and is never held across a registry call, so a digest
	// lookup of a cached build doesn't wait on a refresh.
	mu     sync.Mutex
	builds map[digest.Digest]*build // by manifest digest
}

var _ templates.Source = (*Source)(nil)

// New checks the options and parses the references. It contacts no registry;
// packages are fetched on first use.
func New(o Options) (*Source, error) {
	if (o.Verifier == nil) == !o.AllowUnsigned {
		return nil, errors.New("choose one: a trust policy to verify template packages, or allow unsigned packages")
	}
	if len(o.Refs) == 0 {
		return nil, errors.New("no template package references")
	}
	if o.ResolveInterval < 0 {
		return nil, fmt.Errorf("resolve interval %s must not be negative", o.ResolveInterval)
	}
	s := &Source{
		open:     o.Open,
		verifier: o.Verifier,
		interval: cmp.Or(o.ResolveInterval, DefaultResolveInterval),
		now:      o.Now,
		current:  map[string]*entry{},
		builds:   map[digest.Digest]*build{},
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
	var errs []error
	for _, raw := range o.Refs {
		r, err := parseRef(raw)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		s.refs = append(s.refs, r)
	}
	return s, errors.Join(errs...)
}

func parseRef(raw string) (reference, error) {
	r, err := registry.ParseReference(raw)
	if err != nil {
		return reference{}, fmt.Errorf("template package %q: %w", raw, err)
	}
	if r.Reference == "" {
		return reference{}, fmt.Errorf("template package %q: add a tag or digest, e.g. %s:1.0.0", raw, raw)
	}
	_, digestErr := r.Digest()
	return reference{
		raw:        raw,
		repository: r.Registry + "/" + r.Repository,
		ref:        r.Reference,
		pinned:     digestErr == nil,
		name:       path.Base(r.Repository),
	}, nil
}

// List returns the build each reference currently resolves to. A reference
// that fails is skipped with a warning, unless none loaded.
func (s *Source) List(ctx context.Context) ([]*templates.Template, error) {
	current, errs := s.refresh(ctx)
	for _, err := range errs {
		slog.Warn("skipping template package", "err", err)
	}
	if len(current) == 0 && len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return current, nil
}

// Get resolves ref as templates.Source documents. A digest ref also matches
// cached builds a tag has moved away from, so a preview made before the move
// can still be created.
func (s *Source) Get(ctx context.Context, ref string) (*templates.Template, error) {
	if _, v, _ := strings.Cut(ref, "@"); strings.HasPrefix(v, templates.DigestPrefix) {
		// A digest names fixed content, so a cached build answers without
		// waiting on registry calls for other references.
		if t, err := s.findBuild(ref, nil); err == nil {
			return t, nil
		}
		_, errs := s.refresh(ctx)
		return s.findBuild(ref, errs)
	}
	current, errs := s.refresh(ctx)
	return templates.Find(current, ref, errs)
}

// findBuild resolves a digest ref among the cached builds and marks the match
// used, so eviction spares builds that outstanding previews still name.
func (s *Source) findBuild(ref string, errs []error) (*templates.Template, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := make([]*templates.Template, 0, len(s.builds))
	for _, b := range s.builds {
		all = append(all, b.tpl)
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

// refresh resolves references that are due and returns each one's current
// build, sorted, and an error for each that has no build. A reference that
// fails but still has a last good build is only logged, and that build served.
func (s *Source) refresh(ctx context.Context) ([]*templates.Template, []error) {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	now := s.now()
	var out []*templates.Template
	var errs []error
	for _, r := range s.refs {
		e := s.current[r.raw]
		if e == nil {
			e = &entry{}
			s.current[r.raw] = e
		}
		due := !now.Before(e.next) && (!r.pinned || e.tpl == nil)
		if due {
			tpl, err := s.fetch(ctx, r, now)
			switch {
			case err == nil:
				*e = entry{tpl: tpl, next: now.Add(s.interval)}
			case e.tpl != nil:
				slog.Warn("template package unavailable; serving its last good build", "ref", r.raw, "build", e.tpl.Ref(), "err", err)
				e.err, e.next = err, now.Add(errorRetry)
			default:
				e.err, e.next = err, now.Add(errorRetry)
			}
		}
		switch {
		case e.tpl == nil:
			errs = append(errs, e.err)
		case !slices.ContainsFunc(out, func(t *templates.Template) bool { return t.Digest == e.tpl.Digest }):
			// References to the same files list them once: a tag and its pinned
			// digest, one ref repeated, or two manifests packing the same files
			// (each push stamps its own creation time, so its own digest).
			out = append(out, e.tpl)
		}
	}
	s.mu.Lock()
	s.evict()
	s.mu.Unlock()
	templates.Sort(out)
	return out, errs
}

// fetch resolves r and returns its build, from the cache when the digest is
// already known. Called with s.refreshMu held.
func (s *Source) fetch(ctx context.Context, r reference, now time.Time) (*templates.Template, error) {
	// The result is cached for every caller, and a failure backs off for
	// errorRetry, so one caller cancelling must not fail the fetch for all.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), registryTimeout)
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
		return nil, fmt.Errorf("%s: the package declares template %q, but its repository is named %q; they must match", r.raw, b.tpl.Manifest.Name, r.name)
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
