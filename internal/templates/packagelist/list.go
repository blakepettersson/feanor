// Package packagelist is the list of template packages a deployment serves,
// kept as numbered, append-only revisions in a database: each change writes
// a new revision holding the whole list, and replicas serve the latest.
//
// This file is the pure core: what a list may hold, and what each kind of
// write makes of the current one. Stores (MemoryStore here, and the Postgres
// one in catalog/postgres) only record what it decides.
package packagelist

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/opencontainers/go-digest"

	"github.com/blakepettersson/feanor/internal/templates"
	"github.com/blakepettersson/feanor/internal/templates/oci"
)

// Bounds on a list, so a write can't grow what every replica reads on each
// change. A list is a few dozen entries in practice.
const (
	MaxEntries = 1000
	// MaxVersions bounds one template's listed versions, and so the builds a
	// replica may hold for it and its share of list_templates.
	MaxVersions = 10
	MaxRefBytes = 512
	MaxReason   = 1 << 10
	// MaxCreatedBy bounds who a write records as its author: a principal's
	// name, never prose.
	MaxCreatedBy = 256
	// MaxVersionBytes bounds a version; semver itself sets no limit, and a
	// real one is a few characters.
	MaxVersionBytes = 128
)

// Kind is what a revision did.
type Kind string

const (
	// KindImport replaces the list with a packages file's.
	KindImport Kind = "import"
	// KindAdd adds a version of a template and makes it the default.
	KindAdd Kind = "add"
	// KindRemove drops a version, or a whole template: the kill switch.
	KindRemove Kind = "remove"
	// KindDefault points a template's default at another listed version.
	KindDefault Kind = "default"
	// KindRollback restores an earlier revision's list.
	KindRollback Kind = "rollback"
)

var kinds = []Kind{KindImport, KindAdd, KindRemove, KindDefault, KindRollback}

// Entry is one listed version of a template.
type Entry struct {
	// Template is the package's name: its repository's last path segment.
	Template string
	// Version is the version the package's manifest declares, read when the
	// entry was written.
	Version string
	// Ref is the reference as a packages file writes it, pinned or a tag.
	Ref string
	// Digest is the manifest digest Ref resolved to when written.
	Digest string
	// Default marks the version agents get when they name only the template.
	Default bool
}

// Revision is one recorded list.
type Revision struct {
	Number int64
	// CreatedAt is when the store recorded it.
	CreatedAt time.Time
	Kind      Kind
	CreatedBy string
	Reason    string
	// BasedOn is the revision this one was made from; 0 for the first.
	BasedOn int64
	// RolledBackTo is the revision a rollback restored; 0 for other kinds.
	RolledBackTo int64
	Entries      []Entry
}

// Write is a revision to record. It is refused (ErrStale) unless BasedOn is
// still the latest revision, 0 meaning there is none: two writers racing
// can't both win, and neither loses the other's change unseen.
type Write struct {
	BasedOn      int64
	Kind         Kind
	CreatedBy    string
	Reason       string
	RolledBackTo int64
	Entries      []Entry
}

// Sort orders entries as stores return them: by template, then newest
// version first.
func Sort(es []Entry) {
	slices.SortFunc(es, func(a, b Entry) int {
		return cmp.Or(strings.Compare(a.Template, b.Template), -templates.CompareVersions(a.Version, b.Version), strings.Compare(a.Version, b.Version))
	})
}

// CheckWrite is every rule a write must meet, all problems at once: its
// kind, who made it, its reason and the list it records (Validate).
func CheckWrite(w Write) error {
	var errs []error
	if !slices.Contains(kinds, w.Kind) {
		errs = append(errs, fmt.Errorf("kind %q isn't one of %v", w.Kind, kinds))
	}
	if strings.TrimSpace(w.CreatedBy) == "" {
		errs = append(errs, errors.New("a write needs who made it"))
	} else if len(w.CreatedBy) > MaxCreatedBy {
		errs = append(errs, fmt.Errorf("created by is %d bytes; the limit is %d", len(w.CreatedBy), MaxCreatedBy))
	}
	if len(w.Reason) > MaxReason {
		errs = append(errs, fmt.Errorf("reason is %d bytes; the limit is %d", len(w.Reason), MaxReason))
	}
	if w.BasedOn < 0 {
		errs = append(errs, fmt.Errorf("based on revision %d, which can't exist", w.BasedOn))
	}
	// A rollback names what it restored, and nothing else does, so history
	// reads the same whoever wrote it (the schema checks this too).
	if (w.Kind == KindRollback) != (w.RolledBackTo > 0) {
		errs = append(errs, errors.New("a rollback, and only a rollback, names the revision it restored"))
	}
	if err := Validate(w.Entries); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// Validate is every rule a list must meet, all problems at once: within
// the bounds, each ref parsing and naming its entry's template, each version
// of a template listed once, and exactly one default per template.
func Validate(es []Entry) error {
	var errs []error
	if len(es) > MaxEntries {
		errs = append(errs, fmt.Errorf("%d entries; the limit is %d", len(es), MaxEntries))
	}
	type key struct{ template, version string }
	seen := map[key]bool{}
	versions := map[string]int{}
	defaults := map[string]int{}
	var order []string
	for i, e := range es {
		where := fmt.Sprintf("entry %d (%s@%s)", i, e.Template, e.Version)
		switch {
		case len(e.Ref) > MaxRefBytes:
			errs = append(errs, fmt.Errorf("%s: ref is %d bytes; the limit is %d", where, len(e.Ref), MaxRefBytes))
		default:
			name, err := oci.RefTemplate(e.Ref)
			switch {
			case err != nil:
				errs = append(errs, fmt.Errorf("%s: %w", where, err))
			case name != e.Template:
				errs = append(errs, fmt.Errorf("%s: ref %s names template %q", where, e.Ref, name))
			}
			// A pinned ref resolves to its pin, so a different digest beside it
			// would serve something other than what the ref names.
			if pin := oci.RefPin(e.Ref); pin != "" && pin != e.Digest {
				errs = append(errs, fmt.Errorf("%s: ref is pinned by %s but the digest is %s", where, pin, e.Digest))
			}
		}
		switch {
		case len(e.Version) > MaxVersionBytes:
			errs = append(errs, fmt.Errorf("%s: version is %d bytes; the limit is %d", where, len(e.Version), MaxVersionBytes))
		case !templates.ValidVersion(e.Version):
			errs = append(errs, fmt.Errorf("%s: version %q isn't semver", where, e.Version))
		}
		if d := digest.Digest(e.Digest); !strings.HasPrefix(e.Digest, templates.DigestPrefix) || d.Validate() != nil {
			errs = append(errs, fmt.Errorf("%s: digest %q isn't a %s digest", where, e.Digest, strings.TrimSuffix(templates.DigestPrefix, ":")))
		}
		k := key{e.Template, versionKey(e.Version)}
		if seen[k] {
			errs = append(errs, fmt.Errorf("%s: listed twice; list each version once", where))
			continue
		}
		seen[k] = true
		if versions[e.Template] == 0 {
			order = append(order, e.Template)
		}
		versions[e.Template]++
		if e.Default {
			defaults[e.Template]++
		}
	}
	for _, t := range order {
		if n := versions[t]; n > MaxVersions {
			errs = append(errs, fmt.Errorf("template %q lists %d versions; the limit is %d, so remove one first", t, n, MaxVersions))
		}
		if n := defaults[t]; n != 1 {
			errs = append(errs, fmt.Errorf("template %q has %d defaults; want exactly one", t, n))
		}
	}
	return errors.Join(errs...)
}

// Import is the list a packages file's entries make: each its template's
// only version, and so its default. Which versions the file's refs name is
// read before calling (resolved at write); a file never lists a template
// twice (oci.ParsePackages), so Validate catching it here means a caller's
// bug, not a user's.
func Import(file []Entry) []Entry {
	out := slices.Clone(file)
	for i := range out {
		out[i].Default = true
	}
	Sort(out)
	return out
}

// Edit is a list a write would record, with what a reader of the change
// should know, such as a default moving to an older version.
type Edit struct {
	Entries  []Entry
	Warnings []string
}

// Add is cur with e added as its template's default, replacing the entry for
// the same version (however it is spelt) if there is one.
func Add(cur []Entry, e Entry) Edit {
	prev, hadDefault := defaultOf(cur, e.Template)
	out := make([]Entry, 0, len(cur)+1)
	for _, c := range cur {
		if c.Template == e.Template {
			if sameVersion(c, e.Template, e.Version) {
				continue
			}
			c.Default = false
		}
		out = append(out, c)
	}
	e.Default = true
	out = append(out, e)
	Sort(out)
	var warns []string
	if hadDefault {
		warns = olderDefault(e.Template, prev.Version, e.Version)
	}
	return Edit{Entries: out, Warnings: warns}
}

// CanAdd is why Add of template@version to cur would make a list Validate
// refuses for its bounds, or nil: what can be checked before the package
// exists to read, so a push that would then be refused isn't made.
func CanAdd(cur []Entry, template, version string) error {
	switch {
	case len(version) > MaxVersionBytes:
		return fmt.Errorf("version is %d bytes; the limit is %d", len(version), MaxVersionBytes)
	case !templates.ValidVersion(version):
		return fmt.Errorf("version %q isn't semver", version)
	}
	versions, listed := 0, false
	for _, c := range cur {
		if c.Template == template {
			versions++
			listed = listed || sameVersion(c, template, version)
		}
	}
	switch {
	case listed:
		return nil // replaces an entry: no more versions or entries
	case versions >= MaxVersions:
		return fmt.Errorf("template %q already lists %d versions, the limit; remove one first (feanor packages remove)", template, versions)
	case len(cur) >= MaxEntries:
		return fmt.Errorf("the list already has %d entries, the limit", len(cur))
	}
	return nil
}

// Remove is cur without template's version, or without the whole template
// when version is "". The default can't be removed while other versions
// stay listed: which one agents get next must be chosen, not guessed.
func Remove(cur []Entry, template, version string) ([]Entry, error) {
	out := []Entry{}
	found, listed := false, 0
	var dropped Entry
	for _, c := range cur {
		if c.Template != template {
			out = append(out, c)
			continue
		}
		listed++
		if version == "" || sameVersion(c, template, version) {
			found, dropped = true, c
			continue
		}
		out = append(out, c)
	}
	if !found {
		return nil, notListed(template, version)
	}
	if version != "" && dropped.Default && listed > 1 {
		return nil, fmt.Errorf("%s@%s is %s's default; point the default at another version first (feanor packages default), or remove the whole template", template, dropped.Version, template)
	}
	return out, nil
}

// SetDefault is cur with template's default moved to version, which must be
// listed. Moving it to an older version is allowed, to back out a bad
// release, and warned about.
func SetDefault(cur []Entry, template, version string) (Edit, error) {
	prev, ok := defaultOf(cur, template)
	if !ok {
		return Edit{}, notListed(template, "")
	}
	at := slices.IndexFunc(cur, func(c Entry) bool { return sameVersion(c, template, version) })
	if at < 0 {
		return Edit{}, notListed(template, version)
	}
	// Warnings name the version as listed, not as the caller spelt it.
	listed := cur[at].Version
	out := slices.Clone(cur)
	for i := range out {
		if out[i].Template == template {
			out[i].Default = sameVersion(out[i], template, version)
		}
	}
	return Edit{Entries: out, Warnings: olderDefault(template, prev.Version, listed)}, nil
}

// Rollback is the list revision restored held, as it was.
func Rollback(restored Revision) []Entry {
	out := slices.Clone(restored.Entries)
	Sort(out)
	return out
}

// Dropped warns about each build in next's predecessor cur that next no
// longer lists: a version gone, alone or with its whole template, or listed
// on another build. In database mode only a remove revokes, so previews
// already made of such a build stay creatable for a while, which a reader of
// an import or a rollback should know.
func Dropped(cur, next []Entry) []string {
	var warns []string
	for _, c := range cur {
		i := slices.IndexFunc(next, func(n Entry) bool { return sameVersion(n, c.Template, c.Version) })
		switch {
		case i < 0:
			warns = append(warns, fmt.Sprintf("%s@%s is no longer listed, but previews already made of it stay creatable for a while; to stop it at once, remove it instead", c.Template, c.Version))
		case next[i].Digest != c.Digest:
			warns = append(warns, fmt.Sprintf("%s@%s moves from build %s to %s, but previews already made of the old build stay creatable for a while; to stop it at once, remove the version first (if it is the default and other versions stay listed, point the default at one of them before)", c.Template, c.Version, c.Digest, next[i].Digest))
		}
	}
	return warns
}

// Equal reports whether two lists hold the same entries, in any order and
// however their versions are spelt: a write Diff would show as no change is
// skipped. Diff keys entries by version, so a list repeating one (which
// Validate refuses) would collapse into a valid one. Against a stored list,
// which never repeats one, the lengths tell them apart, so such a write
// still reaches Validate.
func Equal(a, b []Entry) bool { return len(a) == len(b) && len(Diff(a, b)) == 0 }

// Change is how one template version differs between two lists.
type Change struct {
	Template, Version string
	// Op is "added", "removed", "changed" (another ref or digest),
	// "default" (became the default) or "undefault" (stopped being it).
	Op string
	// From and To are the refs before and after: From is "" when added, To
	// when removed.
	From, To string
	// FromDigest and ToDigest are the manifest digests before and after,
	// as From and To are the refs.
	FromDigest, ToDigest string
	// Default is whether the version is its template's default after the
	// change (for "added", whether it was added as the default).
	Default bool
}

// Diff lists how next differs from cur, in Sort order.
func Diff(cur, next []Entry) []Change {
	type key struct{ template, version string }
	before := map[key]Entry{}
	for _, c := range cur {
		before[key{c.Template, versionKey(c.Version)}] = c
	}
	var out []Change
	all := slices.Clone(next)
	for _, c := range cur {
		if !slices.ContainsFunc(next, func(n Entry) bool { return sameVersion(n, c.Template, c.Version) }) {
			all = append(all, c)
		}
	}
	Sort(all)
	after := map[key]Entry{}
	for _, n := range next {
		after[key{n.Template, versionKey(n.Version)}] = n
	}
	for _, e := range all {
		k := key{e.Template, versionKey(e.Version)}
		b, inBefore := before[k]
		a, inAfter := after[k]
		switch {
		case !inBefore:
			out = append(out, Change{Template: e.Template, Version: e.Version, Op: "added", To: a.Ref, ToDigest: a.Digest, Default: a.Default})
		case !inAfter:
			out = append(out, Change{Template: e.Template, Version: e.Version, Op: "removed", From: b.Ref, FromDigest: b.Digest})
		default:
			if b.Ref != a.Ref || b.Digest != a.Digest {
				out = append(out, Change{Template: e.Template, Version: e.Version, Op: "changed", From: b.Ref, To: a.Ref, FromDigest: b.Digest, ToDigest: a.Digest})
			}
			if b.Default != a.Default {
				op := "default"
				if !a.Default {
					op = "undefault"
				}
				out = append(out, Change{Template: e.Template, Version: e.Version, Op: op, From: b.Ref, To: a.Ref, FromDigest: b.Digest, ToDigest: a.Digest})
			}
		}
	}
	return out
}

// versionKey is how versions are told apart: semver's full spelling, so
// "1.0", "v1.0.0" and "1.0.0+build" are one version, as they are to anything
// choosing between them. A version that isn't semver is its own key (Validate
// refuses it anyway).
func versionKey(v string) string {
	if c := templates.CanonicalVersion(v); c != "" {
		return c
	}
	return v
}

// sameVersion reports whether e is template's version, however spelt.
func sameVersion(e Entry, template, version string) bool {
	return e.Template == template && versionKey(e.Version) == versionKey(version)
}

func defaultOf(es []Entry, template string) (Entry, bool) {
	i := slices.IndexFunc(es, func(e Entry) bool { return e.Template == template && e.Default })
	if i < 0 {
		return Entry{}, false
	}
	return es[i], true
}

func olderDefault(template, from, to string) []string {
	if templates.CompareVersions(to, from) < 0 {
		return []string{fmt.Sprintf("%s's default moves from %s to the older %s", template, from, to)}
	}
	return nil
}

// ErrNotListed is returned when a write names a template or version the
// current list doesn't hold.
var ErrNotListed = errors.New("not listed")

func notListed(template, version string) error {
	if version == "" {
		return fmt.Errorf("template %q: %w (feanor packages list shows what is)", template, ErrNotListed)
	}
	return fmt.Errorf("%s@%s: %w (feanor packages list shows what is)", template, version, ErrNotListed)
}
