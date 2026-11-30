package packagelist

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/blakepettersson/feanor/internal/preview"
	"github.com/blakepettersson/feanor/internal/templates"
	"github.com/blakepettersson/feanor/internal/templates/oci"
)

// Revoked reports whether template@version's build (its manifest digest)
// was revoked after the preview made under revs[0]: a remove revision after
// it dropped that version, and no revision since lists it on that build
// again. revs are consecutive revisions, oldest first, from the preview's.
// Only a remove revokes: a version an import or a rollback drops stays
// creatable, and one a rollback restores is creatable again.
func Revoked(revs []Revision, template, version, digest string) bool {
	revoked := false
	for i := 1; i < len(revs); i++ {
		prev, cur := revs[i-1].Entries, revs[i].Entries
		switch {
		case revs[i].Kind == KindRemove && listsVersion(prev, template, version) && !listsVersion(cur, template, version):
			revoked = true
		case slices.ContainsFunc(cur, func(e Entry) bool { return sameVersion(e, template, version) && e.Digest == digest }):
			revoked = false
		}
	}
	return revoked
}

func listsVersion(es []Entry, template, version string) bool {
	return slices.ContainsFunc(es, func(e Entry) bool { return sameVersion(e, template, version) })
}

// checkTimeout bounds one check of the database (the latest revision, and
// reading it when it changed); a check that times out keeps the last list.
const checkTimeout = 5 * time.Second

// Follower keeps an oci.Source serving the latest revision, checking when a
// request needs templates (Sync) rather than on a timer: an idle server has
// nothing to keep current, and a change reaches a busy one within Every.
type Follower struct {
	Store  Store
	Source PackageSetter
	// Every is how long a check of the latest revision is reused; 0 means
	// oci.DefaultCheckEvery.
	Every time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time

	mu      sync.Mutex
	checked time.Time
	synced  bool  // the Source has been set from the database at least once
	started bool  // the Source has been set at all, if only to nothing
	served  int64 // the revision the Source serves; 0 for none
	listed  int   // how many packages revision served lists
	problem string
}

// PackageSetter is what a Follower keeps current: an oci.Source.
type PackageSetter interface {
	SetPackagesAt(revision int64, pkgs []oci.Package) error
	// PublishedRevision is the revision whose list reads are served from,
	// which lags the latest set while a refresh that began before it runs.
	PublishedRevision() int64
}

// Sync sets the Source to the latest revision's list when it has changed,
// unless the latest was checked within Every. A database it can't read is
// logged and leaves the last good list serving, so it never fails the
// request. With no revision yet, the Source serves nothing, so reads answer
// at once rather than wait for packages that will never load.
func (f *Follower) Sync(ctx context.Context) {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now()
	if f.Now != nil {
		now = f.Now()
	}
	// Failed checks are reused too, so a database that is down costs one
	// request a timeout per Every, not every request in turn.
	if !f.checked.IsZero() && now.Sub(f.checked) < cmp.Or(f.Every, oci.DefaultCheckEvery) {
		return
	}
	f.checked = now
	// Bounded: every templates read waits on f.mu, so a database that hangs
	// would otherwise hang every request, even one with no deadline (stdio).
	// Not cancelled with the request: a caller that went away doesn't make
	// the database unreadable for the others.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), checkTimeout)
	defer cancel()
	n, err := f.Store.LatestNumber(ctx)
	if err == nil && (!f.synced || n != f.served) {
		err = f.set(ctx, n)
	}
	if err != nil && !f.started {
		// Unreadable before anything was served: serve nothing for now, so
		// reads answer at once instead of each waiting out the first load,
		// and keep trying on later requests.
		if serr := f.Source.SetPackagesAt(0, nil); serr == nil {
			f.started = true
		}
	}
	switch {
	case err != nil && err.Error() != f.problem:
		f.problem = err.Error()
		slog.Error("package list unreadable; still serving the revision read before", "revision", f.served, "err", err)
	case err == nil && f.problem != "":
		f.problem = ""
		slog.Info("package list readable again", "revision", f.served)
	}
}

// servedRef is the reference the Source serves for e: e.Ref pinned to the
// digest it resolved to when written, so every replica serves that build
// and a tag moved since changes nothing until a write names the new build.
// Validation keeps a pinned Ref's digest equal to Digest.
func servedRef(e Entry) string {
	if oci.RefPin(e.Ref) != "" {
		return e.Ref
	}
	return e.Ref + "@" + e.Digest
}

// set makes the Source serve revision n (none when 0). Called with f.mu held.
func (f *Follower) set(ctx context.Context, n int64) error {
	var pkgs []oci.Package
	if n > 0 {
		r, err := f.Store.Revision(ctx, n)
		if err != nil {
			return err
		}
		for _, e := range r.Entries {
			pkgs = append(pkgs, oci.Package{Ref: servedRef(e), Default: e.Default, Tag: oci.RefTag(e.Ref), Version: e.Version})
		}
	}
	// Each ref was validated when written, so none fails to parse.
	if err := f.Source.SetPackagesAt(n, pkgs); err != nil {
		slog.Warn("package list has unusable references", "revision", n, "err", err)
	}
	if !f.synced || n != f.served {
		slog.Info("package list", "revision", n, "packages", len(pkgs))
	}
	f.synced, f.started, f.served, f.listed = true, true, n, len(pkgs)
	return nil
}

// Readable reports whether the last check read the database: when not, the
// revision read before (if any) is still served, and Latest's 0 may mean
// "unknown" rather than "no revision".
func (f *Follower) Readable() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.synced && f.problem == ""
}

// Packages is how many packages the latest revision read lists.
func (f *Follower) Packages() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listed
}

// Describe says where the list is kept and how a package is added to it.
func (*Follower) Describe() (where, add string) {
	return "the package list in its database", "feanor packages add REF (or, into a database never given a list, feanor packages import FILE)"
}

// Latest is the latest revision read from the database, which the Source
// may not serve yet (Revision): 0 for none, or none read (Readable).
func (f *Follower) Latest() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.served
}

// Revision is the revision whose list the Source serves reads from now,
// which a preview made now records. It can be older than the latest read
// while a refresh that began before it runs, so CheckPreview judges from
// the list the preview was really made from.
func (f *Follower) Revision() int64 { return f.Source.PublishedRevision() }

// CheckPreview refuses a stored preview whose version a remove revoked
// after it was made (Revoked), read from the history, so every replica
// gives the same answer whatever revision it serves. A preview made with no
// revision (before the list was in the database) has nothing to check.
func (f *Follower) CheckPreview(ctx context.Context, rec preview.Record) error {
	if rec.Revision == 0 {
		return nil
	}
	// From the preview's own revision: Revision is the list the Source
	// served it from (PublishedRevision), even while a refresh lags.
	revs, err := f.Store.Since(ctx, rec.Revision)
	if err != nil {
		return err
	}
	if len(revs) > MaxSince {
		return fmt.Errorf("%w: the package list changed too often (%d revisions or more) since the preview; preview again", templates.ErrTemplateNotFound, MaxSince)
	}
	if Revoked(revs, rec.Template, rec.Version, rec.ManifestDigest) {
		return fmt.Errorf("%w: %s@%s was removed from the package list", templates.ErrTemplateNotFound, rec.Template, rec.Version)
	}
	return nil
}
