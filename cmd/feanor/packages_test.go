package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/opencontainers/go-digest"

	"github.com/blakepettersson/feanor/internal/templates/oci"
	"github.com/blakepettersson/feanor/internal/templates/packagelist"
)

const pkgRepo = "ghcr.io/acme/templates/"

// fakeRegistry names a version and digest for each ref "web:<version>".
func fakeRegistry(_ context.Context, ref string) (oci.Inspected, error) {
	name, version, ok := strings.Cut(strings.TrimPrefix(ref, pkgRepo), ":")
	if !ok || strings.HasPrefix(version, "missing") {
		return oci.Inspected{}, errors.New(ref + ": not found")
	}
	return oci.Inspected{Ref: ref, Template: name, Version: version, Digest: digest.FromString(ref)}, nil
}

func newPackageCLI(store packagelist.Store) (packageCLI, *bytes.Buffer, *bytes.Buffer) {
	var out, errOut bytes.Buffer
	return packageCLI{store: store, inspect: fakeRegistry, out: &out, errOut: &errOut, who: "alice", reason: "testing"}, &out, &errOut
}

func packagesFile(t *testing.T, s string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "packages.yaml")
	require.NoError(t, os.WriteFile(path, []byte(s), 0o600))
	return path
}

func latest(t *testing.T, s packagelist.Store) packagelist.Revision {
	t.Helper()
	r, err := s.Latest(t.Context())
	require.NoError(t, err)
	return r
}

func TestPackagesImport(t *testing.T) {
	ctx := t.Context()
	store := &packagelist.MemoryStore{}
	p, out, errOut := newPackageCLI(store)
	file := packagesFile(t, "packages:\n  - ref: "+pkgRepo+"web:1.0.0\n  - ref: "+pkgRepo+"api:2.0.0\n")
	require.NoError(t, p.importFile(ctx, file, false))
	r := latest(t, store)
	require.Equal(t, int64(1), r.Number)
	require.Equal(t, packagelist.KindImport, r.Kind)
	require.Equal(t, "alice", r.CreatedBy)
	require.Equal(t, "testing", r.Reason)
	require.Len(t, r.Entries, 2)
	require.True(t, r.Entries[0].Default, "the first entry is the default")
	assert.Contains(t, out.String(), "revision 1 (import)")
	assert.Contains(t, out.String(), "+ web@1.0.0")

	// The same file again writes nothing.
	out.Reset()
	require.NoError(t, p.importFile(ctx, file, false))
	assert.Equal(t, int64(1), latest(t, store).Number, "a second identical import")
	assert.Contains(t, out.String(), "unchanged", "a second identical import")
	// --if-empty doesn't write over an existing list.
	other := packagesFile(t, "packages:\n  - ref: "+pkgRepo+"web:2.0.0\n")
	out.Reset()
	require.NoError(t, p.importFile(ctx, other, true))
	assert.Equal(t, int64(1), latest(t, store).Number, "--if-empty over a list")
	assert.Contains(t, out.String(), "already has a package list", "--if-empty over a list")
	// Without it, the list is replaced, and what it drops is warned about.
	require.NoError(t, p.importFile(ctx, other, false))
	r = latest(t, store)
	assert.Equal(t, int64(2), r.Number, "after replacing")
	if assert.Len(t, r.Entries, 1, "after replacing") {
		assert.Equal(t, "2.0.0", r.Entries[0].Version, "after replacing")
	}
	assert.Contains(t, errOut.String(), "web@1.0.0 is no longer listed")
	assert.Contains(t, errOut.String(), "api@2.0.0 is no longer listed")
	// A ref the registry doesn't have refuses the file whole.
	bad := packagesFile(t, "packages:\n  - ref: "+pkgRepo+"web:missing\n")
	require.Error(t, p.importFile(ctx, bad, false), "import with a missing package")
	assert.Equal(t, int64(2), latest(t, store).Number, "import with a missing package")
}

func TestPackagesAddRemoveDefault(t *testing.T) {
	ctx := t.Context()
	store := &packagelist.MemoryStore{}
	p, out, errOut := newPackageCLI(store)
	for _, v := range []string{"1.0.0", "2.0.0"} {
		require.NoError(t, p.add(ctx, pkgRepo+"web:"+v))
	}
	r := latest(t, store)
	require.Len(t, r.Entries, 2, "after two adds")
	require.Equal(t, "2.0.0", r.Entries[0].Version, "after two adds")
	require.True(t, r.Entries[0].Default, "after two adds: the newest is the default")
	require.False(t, r.Entries[1].Default, "after two adds: only one default")
	// The default can't be removed while another version is listed.
	require.ErrorContains(t, p.remove(ctx, "web@2.0.0"), "is web's default", "removing the default")
	require.NoError(t, p.setDefault(ctx, "web", "1.0.0"))
	assert.Contains(t, errOut.String(), "older 1.0.0", "an older default wasn't warned about")
	out.Reset()
	require.NoError(t, p.remove(ctx, "web@2.0.0"))
	r = latest(t, store)
	assert.Equal(t, packagelist.KindRemove, r.Kind, "after remove")
	assert.Len(t, r.Entries, 1, "after remove")
	assert.Contains(t, out.String(), "- web@2.0.0", "after remove")
	require.ErrorIs(t, p.remove(ctx, "api"), packagelist.ErrNotListed, "removing an unlisted template")
	assert.Error(t, p.add(ctx, pkgRepo+"web:missing"), "adding a ref the registry doesn't have succeeded")
}

func TestPackagesRollbackHistoryListExport(t *testing.T) {
	ctx := t.Context()
	store := &packagelist.MemoryStore{}
	p, out, errOut := newPackageCLI(store)
	require.NoError(t, p.add(ctx, pkgRepo+"web:1.0.0"))
	require.NoError(t, p.add(ctx, pkgRepo+"api:1.0.0"))
	require.NoError(t, p.remove(ctx, "web"))
	require.NoError(t, p.rollback(ctx, 2))
	r := latest(t, store)
	require.Equal(t, packagelist.KindRollback, r.Kind, "after rollback")
	require.Equal(t, int64(2), r.RolledBackTo, "after rollback")
	require.Len(t, r.Entries, 2, "after rollback")
	assert.Contains(t, errOut.String(), "restores web@1.0.0", "restoring a removed version wasn't warned about")
	require.ErrorIs(t, p.rollback(ctx, 9), packagelist.ErrNoRevision, "rollback to a missing revision")

	out.Reset()
	require.NoError(t, p.history(ctx, 10))
	h := out.String()
	for _, want := range []string{"4  ", "rollback to 2", "3  ", "remove", "- web@1.0.0", "1  ", `"testing"`, "+ web@1.0.0"} {
		assert.Contains(t, h, want, "history")
	}
	assert.LessOrEqual(t, strings.Index(h, "rollback to 2"), strings.Index(h, "remove"), "history isn't newest first:\n%s", h)

	out.Reset()
	require.NoError(t, p.list(ctx, 3))
	l := out.String()
	assert.Contains(t, l, "revision 3", "list --revision 3")
	assert.Contains(t, l, "api", "list --revision 3")
	assert.NotContains(t, l, "web", "list --revision 3")

	out.Reset()
	require.NoError(t, p.export(ctx, 0))
	refs, err := oci.ParsePackages(out.Bytes())
	if assert.NoError(t, err, "export = %q", out.String()) {
		assert.Len(t, refs, 2, "export: want a packages file of both defaults")
	}
}

// racingStore lands another write just before the first one it is given.
type racingStore struct {
	packagelist.Store
	raced bool
}

func (s *racingStore) Write(ctx context.Context, w packagelist.Write) (packagelist.Revision, error) {
	if !s.raced {
		s.raced = true
		cur, _ := s.Latest(ctx)
		e := packagelist.Entry{Template: "api", Version: "9.0.0", Ref: pkgRepo + "api:9.0.0", Digest: digest.FromString("api").String(), Default: true}
		if _, err := s.Store.Write(ctx, packagelist.Write{BasedOn: cur.Number, Kind: packagelist.KindAdd, CreatedBy: "bob", Entries: append(cur.Entries, e)}); err != nil {
			return packagelist.Revision{}, err
		}
	}
	return s.Store.Write(ctx, w)
}

// A write beaten by another is remade from the new latest, keeping both.
func TestPackagesWriteRetriesAStaleBase(t *testing.T) {
	store := &racingStore{Store: &packagelist.MemoryStore{}}
	p, _, _ := newPackageCLI(store)
	require.NoError(t, p.add(t.Context(), pkgRepo+"web:1.0.0"))
	r := latest(t, store)
	assert.Equal(t, int64(2), r.Number, "after a race")
	assert.Len(t, r.Entries, 2, "after a race: want both writes' entries")
	assert.Equal(t, "alice", r.CreatedBy, "after a race")
}

// "web@" (an empty version variable) is refused, not taken as the whole
// template.
func TestPackagesRemoveRefusesAnEmptyVersion(t *testing.T) {
	ctx := t.Context()
	store := &packagelist.MemoryStore{}
	p, _, _ := newPackageCLI(store)
	for _, v := range []string{"1.0.0", "2.0.0"} {
		require.NoError(t, p.add(ctx, pkgRepo+"web:"+v))
	}
	for _, arg := range []string{"web@", "@1.0.0", ""} {
		require.ErrorContains(t, p.remove(ctx, arg), "NAME@VERSION", "remove %q: want it refused", arg)
	}
	r := latest(t, store)
	assert.Equal(t, int64(2), r.Number, "after refused removes")
	assert.Len(t, r.Entries, 2, "after refused removes")
}

// --if-empty over an existing list doesn't read the registry, so a seeding
// Job keeps working when the registry can't be reached.
func TestPackagesImportIfEmptySkipsTheRegistry(t *testing.T) {
	ctx := t.Context()
	store := &packagelist.MemoryStore{}
	p, out, _ := newPackageCLI(store)
	require.NoError(t, p.add(ctx, pkgRepo+"web:1.0.0"))
	p.inspect = func(context.Context, string) (oci.Inspected, error) {
		t.Error("the registry was read")
		return oci.Inspected{}, errors.New("unreachable")
	}
	file := packagesFile(t, "packages:\n  - ref: "+pkgRepo+"web:2.0.0\n")
	require.NoError(t, p.importFile(ctx, file, true))
	assert.Equal(t, int64(1), latest(t, store).Number)
	assert.Contains(t, out.String(), "already has a package list (revision 1)")
	// Without a list, it reads the registry and refuses the file on failure.
	empty, _, _ := newPackageCLI(&packagelist.MemoryStore{})
	called := false
	empty.inspect = func(context.Context, string) (oci.Inspected, error) {
		called = true
		return oci.Inspected{}, errors.New("unreachable")
	}
	require.Error(t, empty.importFile(ctx, file, true), "--if-empty on an empty database")
	assert.True(t, called, "--if-empty on an empty database: the registry wasn't read")
}

// --if-empty with a file listing nothing writes no revision, so a seed
// from a ConfigMap not yet filled in doesn't block the real one later.
func TestPackagesImportIfEmptyEmptyFile(t *testing.T) {
	ctx := t.Context()
	store := &packagelist.MemoryStore{}
	p, out, _ := newPackageCLI(store)
	require.NoError(t, p.importFile(ctx, packagesFile(t, "packages: []\n"), true))
	n, err := store.LatestNumber(ctx)
	require.NoError(t, err)
	require.Zero(t, n, "revision")
	require.Contains(t, out.String(), "lists no packages")
	// So the filled-in file seeds it afterwards.
	require.NoError(t, p.importFile(ctx, packagesFile(t, "packages:\n  - ref: "+pkgRepo+"web:1.0.0\n"), true))
	r := latest(t, store)
	assert.Equal(t, int64(1), r.Number, "after the filled-in file")
	assert.Len(t, r.Entries, 1, "after the filled-in file")
	// Without --if-empty, an empty file is a list like any other: it clears.
	require.NoError(t, p.importFile(ctx, packagesFile(t, "packages: []\n"), false))
	r = latest(t, store)
	assert.Equal(t, int64(2), r.Number, "importing an empty file")
	assert.Empty(t, r.Entries, "importing an empty file")
	// Once there is a list, --if-empty says so, whatever the file lists.
	out.Reset()
	require.NoError(t, p.importFile(ctx, packagesFile(t, "packages: []\n"), true))
	assert.Contains(t, out.String(), "already has a package list (revision 2)", "--if-empty of an empty file into a listed database")
}

func TestRecordedAs(t *testing.T) {
	cases := []struct {
		name             string
		as, user, reason string
		want             string
		wantErr          string
	}{
		{name: "as given", as: "bob", user: "alice", want: "bob"},
		{name: "USER", user: "alice", want: "alice"},
		{name: "blank as, no USER", as: "  ", user: "", wantErr: "--as"},
		{name: "no USER", user: "", wantErr: "--as"},
		{name: "as too long", as: strings.Repeat("x", packagelist.MaxCreatedBy+1), wantErr: "--as is"},
		{name: "reason too long", as: "bob", reason: strings.Repeat("r", packagelist.MaxReason+1), wantErr: "--reason is"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("USER", c.user)
			got, err := recordedAs(c.as, c.reason)
			if c.wantErr != "" {
				require.ErrorContains(t, err, c.wantErr, "recordedAs(%q) with USER=%q", c.as, c.user)
				return
			}
			if assert.NoError(t, err, "recordedAs(%q) with USER=%q", c.as, c.user) {
				assert.Equal(t, c.want, got, "recordedAs(%q) with USER=%q", c.as, c.user)
			}
		})
	}
}

func TestPackagesHistoryLimitIsChecked(t *testing.T) {
	t.Setenv("DATABASE_URL", "")
	for _, limit := range []string{"0", "-1", "101"} {
		cmd := newRootCmd()
		cmd.SetArgs([]string{"packages", "history", "--limit", limit})
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		assert.ErrorContains(t, cmd.Execute(), "want 1 to 100", "--limit %s", limit)
	}
}

// Rollback promises revived previews only for a version a remove took out.
func TestPackagesRollbackWarnings(t *testing.T) {
	ctx := t.Context()
	store := &packagelist.MemoryStore{}
	p, _, errOut := newPackageCLI(store)
	for _, ref := range []string{"web:1.0.0", "api:1.0.0"} {
		require.NoError(t, p.add(ctx, pkgRepo+ref))
	}
	require.NoError(t, p.remove(ctx, "web")) // revision 3: revokes web
	only := packagesFile(t, "packages:\n  - ref: "+pkgRepo+"other:1.0.0\n")
	require.NoError(t, p.importFile(ctx, only, false)) // revision 4: drops api, revokes nothing
	errOut.Reset()
	require.NoError(t, p.rollback(ctx, 2))
	got := errOut.String()
	assert.Contains(t, got, "restores web@1.0.0, which a remove took out", "the removed version's warning")
	assert.NotContains(t, got, "api@1.0.0, which a remove", "the imported-away version's warning")
	assert.Contains(t, got, "restores api@1.0.0, which revision 4 doesn't list", "the imported-away version's warning")
}

func TestRecordedAsBlank(t *testing.T) {
	t.Setenv("USER", "alice")
	_, err := recordedAs("  ", "")
	require.ErrorContains(t, err, "--as is blank", "blank --as")
	who, err := recordedAs("", "")
	if assert.NoError(t, err, "no --as") {
		assert.Equal(t, "alice", who, "no --as: want $USER")
	}
}

// Reads refuse --as and --reason rather than ignore them.
func TestPackagesReadsRefuseWriteFlags(t *testing.T) {
	t.Setenv("DATABASE_URL", "")
	for _, args := range [][]string{{"packages", "history", "--as", "bob"}, {"packages", "list", "--reason", "x"}} {
		root := newRootCmd()
		root.SetArgs(args)
		root.SetOut(io.Discard)
		root.SetErr(io.Discard)
		assert.ErrorContains(t, root.Execute(), "apply only to commands that write", "%v", args)
	}
}

// A version on the same tag but another build says which builds.
func TestPrintDiffShowsMovedBuilds(t *testing.T) {
	var out bytes.Buffer
	printDiff(&out, []packagelist.Change{{Template: "web", Version: "1.0", Op: "changed", From: "r/web:1.0", To: "r/web:1.0", FromDigest: "sha256:aa", ToDigest: "sha256:bb"}})
	assert.Contains(t, out.String(), "sha256:aa", "printDiff: want both digests")
	assert.Contains(t, out.String(), "sha256:bb", "printDiff: want both digests")
}

// The ref --publish records is known, and checked, before pushing.
func TestPinnedRefLen(t *testing.T) {
	const pin = len("@sha256:") + 64
	for _, c := range []struct {
		raw, version string
		want         int
	}{
		{"localhost:5000/t/web", "1.2.0", len("localhost:5000/t/web:1.2.0") + pin},
		{"localhost:5000/t/web:dev", "1.2.0", len("localhost:5000/t/web:dev") + pin},
	} {
		assert.Equal(t, c.want, pinnedRefLen(c.raw, c.version), "pinnedRefLen(%q, %q)", c.raw, c.version)
	}
}

// Rolling a listed version back onto a build a remove revoked revives that
// build's previews, so it warns as a version listed again does.
func TestPackagesRollbackWarnsOfRevivedBuild(t *testing.T) {
	ctx := t.Context()
	store := &packagelist.MemoryStore{}
	p, _, errOut := newPackageCLI(store)
	build := func(d string) packagelist.Entry {
		return packagelist.Entry{Template: "web", Version: "1.0.0", Ref: pkgRepo + "web:1.0.0@" + d, Digest: d}
	}
	a, b := digest.FromString("a").String(), digest.FromString("b").String()
	require.NoError(t, p.publish(ctx, build(a))) // revision 1
	require.NoError(t, p.remove(ctx, "web"))     // revision 2: revokes build a
	require.NoError(t, p.publish(ctx, build(b))) // revision 3: another build
	errOut.Reset()
	require.NoError(t, p.rollback(ctx, 1)) // revision 4: back on build a
	assert.Contains(t, errOut.String(), "restores web@1.0.0's build "+a+", which a remove took out", "the revived build's warning")
	errOut.Reset()
	require.NoError(t, p.rollback(ctx, 3)) // back on build b, which no remove took out
	r := latest(t, store)
	require.Equal(t, int64(5), r.Number, "rollback to build b wasn't written")
	require.Equal(t, b, r.Entries[0].Digest, "rollback to build b wasn't written")
	assert.NotContains(t, errOut.String(), "restores", "moving to a build no remove revoked warned")
}

// Past MaxSince revisions the history read is cut short, and a remove may be
// unread, so the warning says it can't tell, for a version listed again and
// for one put back on another build.
func TestPackagesRollbackPastMaxSince(t *testing.T) {
	ctx := t.Context()
	store := &packagelist.MemoryStore{}
	p, _, errOut := newPackageCLI(store)
	require.NoError(t, p.add(ctx, pkgRepo+"web:1.0.0")) // revision 1
	webDigest := latest(t, store).Entries[0].Digest
	require.NoError(t, p.add(ctx, pkgRepo+"docs:1.0.0")) // revision 2
	for _, name := range []string{"docs", "web"} {
		require.NoError(t, p.remove(ctx, name))
	}
	other := digest.FromString("other").String()
	require.NoError(t, p.publish(ctx, packagelist.Entry{Template: "web", Version: "1.0.0", Ref: pkgRepo + "web:1.0.0@" + other, Digest: other}))
	for i := range packagelist.MaxSince {
		var err error
		if i%2 == 0 {
			err = p.add(ctx, pkgRepo+"api:1.0.0")
		} else {
			err = p.remove(ctx, "api")
		}
		require.NoError(t, err)
	}
	errOut.Reset()
	require.NoError(t, p.rollback(ctx, 2))
	got := errOut.String()
	assert.Contains(t, got, "restores docs@1.0.0, which revision", "the cut-short warning for a version listed again")
	assert.Contains(t, got, "if a remove took it out", "the cut-short warning for a version listed again")
	assert.Contains(t, got, "restores web@1.0.0's build "+webDigest+"; if a remove took it out", "the cut-short warning for a version on another build")
}
