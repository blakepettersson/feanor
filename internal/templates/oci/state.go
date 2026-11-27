package oci

import (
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

// due reports whether r is to be fetched at now: its entry's time has come,
// and it is a tag, or a pinned digest not yet loaded (a pinned build never
// changes, so once loaded it is never fetched again).
func due(r reference, e entry, now time.Time) bool {
	return !now.Before(e.next) && (!r.pinned || e.tpl == nil)
}

// fetchNote is what the shell should say about a fetch's outcome.
type fetchNote int

const (
	noteNone            fetchNote = iota
	noteServingLastGood           // failed, but an earlier build is still served
	noteUnavailable               // failed, with nothing to serve
)

// afterFetch is e once a fetch at now returned tpl or err. A failure keeps
// the last good build and retries after errorRetry; a fetch cut short by
// shutdown is not the package's fault, so it is retried at once and not
// reported.
func afterFetch(e entry, tpl *templates.Template, err error, shuttingDown bool, now time.Time, interval time.Duration) (entry, fetchNote) {
	switch {
	case err == nil:
		return entry{tpl: tpl, next: now.Add(interval)}, noteNone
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

// nextWake is when the earliest reference that can still change comes due,
// or zero when none can: a loaded pinned digest never needs another fetch.
func nextWake(refs []reference, current map[string]*entry) time.Time {
	var next time.Time
	for _, r := range refs {
		e := current[r.key()]
		if r.parseErr != nil || e == nil || (r.pinned && e.tpl != nil) {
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
	// previous is the build each template name served, for the next publish.
	previous map[string]*templates.Template
}

// view decides what refs serve, given what each one's entry holds and the
// build each template served before (which it doesn't change).
//
// A template whose new ref hasn't loaded yet keeps serving its previous
// build, so a promotion doesn't hide the template while it loads. A new ref
// that failed is reported as failed, and its previous build is forgotten, so
// moving the ref again can't bring it back. References to the same files are
// listed once.
func view(refs []reference, current map[string]*entry, previous map[string]*templates.Template) published {
	p := published{previous: maps.Clone(previous)}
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
		switch prev, ok := p.previous[r.name]; {
		case tpl != nil:
			p.previous[r.name] = tpl
		case err != nil:
			delete(p.previous, r.name)
		case ok:
			tpl = prev
		}
		switch {
		case tpl == nil && err == nil:
			p.errs = append(p.errs, fmt.Errorf("%s: still loading; try again shortly", r.raw))
		case tpl == nil:
			p.errs = append(p.errs, err)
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
	inUse := map[*templates.Template]bool{}
	for _, e := range current {
		inUse[e.tpl] = true
	}
	keys := slices.SortedFunc(maps.Keys(builds), func(a, b digest.Digest) int {
		return builds[a].used.Compare(builds[b].used)
	})
	var drop []digest.Digest
	for _, k := range keys {
		if len(builds)-len(drop) <= limit {
			break
		}
		if !inUse[builds[k].tpl] {
			drop = append(drop, k)
		}
	}
	return drop
}

// followedTag checks a tag that a server with a trust policy follows: it
// must be the version of the package it names. A signature covers a
// manifest, not the tag pointing at it, so whoever can push to the
// registry could otherwise move a tag to any other signed build, such as
// an older release with a known bug. A version tag can only name that
// version's build, since push never moves one to another. A version tag is
// spelt as push spells it (spellsVersion), so the two agree on which tags
// are a version's. To follow another tag, pin the reference by digest
// instead.
func followedTag(tag, version string) error {
	// Build metadata's "+" is spelt "_" in a tag (see spellsVersion).
	v := "v" + strings.TrimPrefix(strings.Replace(tag, "_", "+", 1), "v")
	if !semver.IsValid(v) || semver.Canonical(v)+semver.Build(v) != v {
		return fmt.Errorf("tag %q isn't a version (such as 1.2.0); with a trust policy, follow the package's version tag or pin the reference by digest (@sha256:...), since a signature doesn't cover which tag names it", tag)
	}
	if !spellsVersion(tag, version) {
		return fmt.Errorf("tag %q names a package of version %q; with a trust policy, a version tag must name that version's build", tag, version)
	}
	return nil
}

// retire returns retired updated for the view going from before to after
// at now: a build that left it is added, one back in it removed, and one
// that left grace or more ago dropped. Only builds of a template name still
// configured (names) are kept, so removing a package revokes its builds at
// once. A build already retired keeps the time it first left; one that
// comes back is served again, and its grace starts over when it next
// leaves.
func retire(before, after []*templates.Template, retired map[*templates.Template]time.Time, names map[string]bool, now time.Time, grace time.Duration) map[*templates.Template]time.Time {
	out := map[*templates.Template]time.Time{}
	for t, at := range retired {
		if now.Sub(at) < grace && names[t.Manifest.Name] {
			out[t] = at
		}
	}
	for _, t := range before {
		if _, ok := out[t]; !ok && names[t.Manifest.Name] {
			out[t] = now
		}
	}
	for _, t := range after {
		delete(out, t)
	}
	return out
}

// recent are the retired builds still within grace at now, sorted.
func recent(retired map[*templates.Template]time.Time, now time.Time, grace time.Duration) []*templates.Template {
	var out []*templates.Template
	for t, at := range retired {
		if now.Sub(at) < grace {
			out = append(out, t)
		}
	}
	templates.Sort(out)
	return out
}
