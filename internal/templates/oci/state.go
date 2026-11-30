package oci

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/opencontainers/go-digest"
	"golang.org/x/mod/semver"

	"github.com/blakepettersson/feanor/internal/templates"
)

// This file is the Source's functional core: a refresh's scheduling and
// serving decisions (what is due, what a fetch's outcome means, what to
// revoke, publish and evict, when to wake) as pure functions over plain
// values. oci.go is the shell that holds the locks, talks to registries,
// logs, and applies them.

// revoked is which template names are no longer configured, given the
// names configured as of the last refresh, and the names now. A reference
// that doesn't parse has no name, so it doesn't hold one: its template is
// revoked like a removed one.
func revoked(installed map[string]bool, refs []reference) (gone []string, now map[string]bool) {
	now = map[string]bool{}
	for _, r := range refs {
		if r.parseErr == nil {
			now[r.name] = true
		}
	}
	for _, name := range slices.Sorted(maps.Keys(installed)) {
		if !now[name] {
			gone = append(gone, name)
		}
	}
	return gone, now
}

// due reports whether a reference whose entry is e is to be fetched at now:
// its entry's time has come, and it has no build yet, or serves one from the
// disk cache while the registry was unreachable (a stand-in until the tag is
// first resolved, which then decides the build). A tag is resolved once, when
// it is listed: a loaded build is never fetched again, so a moved tag takes
// effect only when the list names the package anew (pinned by digest, as
// the database's list always is).
func due(e entry, now time.Time) bool {
	return !now.Before(e.next) && (e.tpl == nil || e.stale)
}

// fetchNote is what the shell should say about a fetch's outcome.
type fetchNote int

const (
	noteNone            fetchNote = iota
	noteServingLastGood           // failed, but an earlier build is still served
	noteUnavailable               // failed, with nothing to serve
	noteServingCached             // the registry was unreachable; the disk cache's build is served
)

// afterFetch is e once a fetch at now of a reference (pinned or a tag)
// returned tpl or err. A loaded build is kept, never fetched again (see
// due). A failure keeps the last good build and retries after errorRetry; a
// fetch cut short by shutdown is not the package's fault, so it is retried
// at once and not reported.
func afterFetch(e entry, tpl *templates.Template, err error, pinned, shuttingDown bool, now time.Time) (entry, fetchNote) {
	var stale staleError
	switch {
	case err == nil:
		return entry{tpl: tpl}, noteNone
	case errors.As(err, &stale) && tpl != nil && pinned:
		// A digest's build can't change: the disk's copy is the build.
		return entry{tpl: tpl}, noteServingCached
	case errors.As(err, &stale) && tpl != nil:
		// Served, but the disk cache's record of a tag may be out of date,
		// so the registry is tried again soon.
		return entry{tpl: tpl, stale: true, next: now.Add(errorRetry)}, noteServingCached
	case shuttingDown:
		e.next = now
		return e, noteNone
	case e.tpl != nil:
		e.err, e.next = err, now.Add(errorRetry)
		return e, noteServingLastGood
	default:
		e.err, e.next = err, now.Add(errorRetry)
		return e, noteUnavailable
	}
}

// nextWake is when the earliest reference still to fetch comes due, or
// zero when none is (see due): one loaded only on request isn't, until
// requested.
func nextWake(refs []reference, current map[string]*entry, requested map[string]bool) time.Time {
	var next time.Time
	for _, r := range refs {
		e := current[r.key()]
		if r.parseErr != nil || e == nil || (e.tpl != nil && !e.stale) || (r.lazy && !requested[r.key()]) {
			continue
		}
		if next.IsZero() || e.next.Before(next) {
			next = e.next
		}
	}
	return next
}

// published is what List and Get see after a publish.
type published struct {
	view []*templates.Template // the builds served, sorted, each once
	errs []error               // why a reference has no build
	// previous is the build each template's default served, for the next
	// publish.
	previous map[string]*templates.Template
	// defaults is the build each template's default serves now, and
	// defaultErrs why a template's default has none.
	defaults    map[string]*templates.Template
	defaultErrs map[string]error
	// unloaded is each version loaded only on request (reference.lazy)
	// that hasn't loaded yet, nor failed; lazyErrs is why each one that
	// failed did, by key.
	unloaded []templates.Unloaded
	lazyErrs map[string]error
}

// view decides what refs serve, given what each one's entry holds and the
// build each template served before (which it doesn't change).
//
// A template whose new default ref hasn't loaded yet keeps serving its
// previous default build, so a promotion doesn't hide the template while it
// loads. A new default ref that failed is reported as failed, and the
// previous build is forgotten, so moving the ref again can't bring it back.
// A ref that isn't its template's default has no previous build: until it
// loads, it is reported as loading, or, when it loads only on request, as
// unloaded. References to the same files are listed once.
func view(refs []reference, current map[string]*entry, previous map[string]*templates.Template) published {
	p := published{previous: maps.Clone(previous), defaults: map[string]*templates.Template{}, defaultErrs: map[string]error{}, lazyErrs: map[string]error{}}
	if p.previous == nil { // maps.Clone keeps nil, and view writes to it
		p.previous = map[string]*templates.Template{}
	}
	for _, r := range refs {
		if r.parseErr != nil {
			p.errs = append(p.errs, r.parseErr)
			continue
		}
		var tpl *templates.Template
		var err error
		if e := current[r.key()]; e != nil {
			tpl, err = e.tpl, e.err
		}
		if r.def {
			switch prev, ok := p.previous[r.name]; {
			case tpl != nil:
				p.previous[r.name] = tpl
			case err != nil:
				delete(p.previous, r.name)
			case ok:
				tpl = prev
			}
			switch {
			case tpl != nil:
				p.defaults[r.name] = tpl
			case err != nil:
				p.defaultErrs[r.name] = err
			}
		}
		switch {
		case tpl == nil && err == nil && r.lazy:
			p.unloaded = append(p.unloaded, templates.Unloaded{Name: r.name, Version: r.version})
		case tpl == nil && err == nil:
			p.errs = append(p.errs, fmt.Errorf("%s: still loading; try again shortly", r.raw))
		case tpl == nil:
			p.errs = append(p.errs, err)
			if r.lazy {
				p.lazyErrs[r.key()] = err
			}
		case !slices.ContainsFunc(p.view, func(t *templates.Template) bool { return t.Digest == tpl.Digest }):
			// A tag and its pinned digest, one ref repeated, or two manifests
			// packing the same files (each push stamps its own creation time,
			// so its own digest) all serve one build.
			p.view = append(p.view, tpl)
		}
	}
	templates.Sort(p.view)
	return p
}

// evictions are the cached builds to drop to get down to limit: least
// recently used first, never one a reference currently points at.
func evictions(builds map[digest.Digest]*build, current map[string]*entry, limit int) []digest.Digest {
	if len(builds) <= limit {
		return nil
	}
	// By manifest digest, not pointer: an entry holds a copy of its build
	// when it names another repository (fromRepository).
	inUse := map[string]bool{}
	for _, e := range current {
		if e.tpl != nil {
			inUse[e.tpl.Origin.ManifestDigest] = true
		}
	}
	keys := slices.SortedFunc(maps.Keys(builds), func(a, b digest.Digest) int {
		return builds[a].used.Compare(builds[b].used)
	})
	var drop []digest.Digest
	for _, k := range keys {
		if len(builds)-len(drop) <= limit {
			break
		}
		if !inUse[k.String()] {
			drop = append(drop, k)
		}
	}
	return drop
}

// followedTag checks a tag that a server with a trust policy resolves: it
// must be the version of the package it names. A signature covers a
// manifest, not the tag pointing at it, so whoever can push to the
// registry could otherwise move a tag to any other signed build, such as
// an older release with a known bug. A version tag can only name that
// version's build, since push never moves one to another. A version tag is
// spelt as push spells it (spellsVersion), so the two agree on which tags
// are a version's. To follow another tag, the reference is pinned by
// digest instead; pin says how to do that where the tag came from.
func followedTag(tag, version, pin string) error {
	// Build metadata's "+" is spelt "_" in a tag (see spellsVersion).
	v := "v" + strings.TrimPrefix(strings.Replace(tag, "_", "+", 1), "v")
	if !semver.IsValid(v) || semver.Canonical(v)+semver.Build(v) != v {
		return fmt.Errorf("tag %q isn't a version (such as 1.2.0); with a trust policy, follow the package's version tag or %s, since a signature doesn't cover which tag names it", tag, pin)
	}
	if !spellsVersion(tag, version) {
		return fmt.Errorf("tag %q names a package of version %q; with a trust policy, a version tag must name that version's build (to serve this build anyway, %s)", tag, version, pin)
	}
	return nil
}
