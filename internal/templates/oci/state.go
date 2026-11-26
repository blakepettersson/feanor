package oci

import (
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/opencontainers/go-digest"

	"github.com/blakepettersson/feanor/internal/templates"
)

// This file is the Source's functional core: a refresh's scheduling and
// serving decisions (what is due, what a fetch's outcome means, what to
// revoke, publish and evict, when to wake) as pure functions over plain
// values. oci.go is the shell that holds the locks, talks to registries,
// logs, and applies them.

// revoked is which template names lost their installation (no longer
// configured, or configured under a new ID), given the installation IDs as
// of the last refresh, and the IDs now. A reference that doesn't parse
// still names its template: a typo in a Package's ref hides its builds
// until fixed, rather than revoking them.
func revoked(installed map[string]string, refs []reference) (gone []string, now map[string]string) {
	now = map[string]string{} // template name -> installation ID
	for _, r := range refs {
		now[r.name] = r.id
	}
	for _, name := range slices.Sorted(maps.Keys(installed)) {
		if id, ok := now[name]; !ok || id != installed[name] {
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
	view     []*templates.Template // the builds served, sorted, each once
	errs     []error               // why a reference has no build
	statuses []RefStatus           // every reference's state, for OnPublish
	served   map[string]bool       // template names refs name
	// previous is the build each installation served, for the next publish.
	previous map[string]installedBuild
}

// view decides what refs serve, given what each one's entry holds and the
// build each installation served before (which it doesn't change).
//
// A reference whose new ref hasn't loaded yet keeps serving its
// installation's previous build, marked Pending, so a promotion doesn't hide
// the template while it loads. A new ref that failed is reported as failed,
// and its previous build is forgotten, so moving the ref again can't bring
// it back. References to the same files are listed once.
func view(refs []reference, current map[string]*entry, previous map[string]installedBuild) published {
	p := published{
		statuses: make([]RefStatus, 0, len(refs)),
		served:   map[string]bool{},
		previous: maps.Clone(previous),
	}
	if p.previous == nil { // maps.Clone keeps nil, and view writes to it
		p.previous = map[string]installedBuild{}
	}
	for _, r := range refs {
		if r.parseErr != nil {
			p.errs = append(p.errs, r.parseErr)
			p.statuses = append(p.statuses, RefStatus{Ref: r.in, Err: r.parseErr})
			continue
		}
		p.served[r.name] = true
		st := RefStatus{Ref: r.in}
		if e := current[r.key()]; e != nil {
			st.Template, st.Err = e.tpl, e.err
		}
		switch prev, ok := p.previous[r.name]; {
		case st.Template != nil:
			p.previous[r.name] = installedBuild{id: r.id, tpl: st.Template}
		case st.Err != nil:
			delete(p.previous, r.name)
		case ok && prev.id == r.id:
			st.Template, st.Pending = prev.tpl, true
		}
		p.statuses = append(p.statuses, st)
		switch {
		case st.Template == nil && st.Err == nil:
			p.errs = append(p.errs, fmt.Errorf("%s: still loading; try again shortly", r.raw))
		case st.Template == nil:
			p.errs = append(p.errs, st.Err)
		case !slices.ContainsFunc(p.view, func(t *templates.Template) bool { return t.Digest == st.Template.Digest }):
			// A tag and its pinned digest, one ref repeated, or two manifests
			// packing the same files (each push stamps its own creation time,
			// so its own digest) all serve one build.
			p.view = append(p.view, st.Template)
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
