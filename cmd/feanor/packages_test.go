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
	if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func latest(t *testing.T, s packagelist.Store) packagelist.Revision {
	t.Helper()
	r, err := s.Latest(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestPackagesImport(t *testing.T) {
	ctx := t.Context()
	store := &packagelist.MemoryStore{}
	p, out, errOut := newPackageCLI(store)
	file := packagesFile(t, "packages:\n  - ref: "+pkgRepo+"web:1.0.0\n  - ref: "+pkgRepo+"api:2.0.0\n")
	if err := p.importFile(ctx, file, false); err != nil {
		t.Fatal(err)
	}
	r := latest(t, store)
	if r.Number != 1 || r.Kind != packagelist.KindImport || r.CreatedBy != "alice" || r.Reason != "testing" || len(r.Entries) != 2 || !r.Entries[0].Default {
		t.Fatalf("revision = %+v", r)
	}
	if got := out.String(); !strings.Contains(got, "revision 1 (import)") || !strings.Contains(got, "+ web@1.0.0") {
		t.Errorf("output = %q", got)
	}

	// The same file again writes nothing.
	out.Reset()
	if err := p.importFile(ctx, file, false); err != nil {
		t.Fatal(err)
	}
	if latest(t, store).Number != 1 || !strings.Contains(out.String(), "unchanged") {
		t.Errorf("a second identical import: revision %d, output %q", latest(t, store).Number, out.String())
	}
	// --if-empty doesn't write over an existing list.
	other := packagesFile(t, "packages:\n  - ref: "+pkgRepo+"web:2.0.0\n")
	out.Reset()
	if err := p.importFile(ctx, other, true); err != nil {
		t.Fatal(err)
	}
	if latest(t, store).Number != 1 || !strings.Contains(out.String(), "already has a package list") {
		t.Errorf("--if-empty over a list: revision %d, output %q", latest(t, store).Number, out.String())
	}
	// Without it, the list is replaced, and what it drops is warned about.
	if err := p.importFile(ctx, other, false); err != nil {
		t.Fatal(err)
	}
	if r := latest(t, store); r.Number != 2 || len(r.Entries) != 1 || r.Entries[0].Version != "2.0.0" {
		t.Errorf("after replacing: %+v", r)
	}
	if got := errOut.String(); !strings.Contains(got, "web@1.0.0 is no longer listed") || !strings.Contains(got, "api@2.0.0 is no longer listed") {
		t.Errorf("warnings = %q", got)
	}
	// A ref the registry doesn't have refuses the file whole.
	bad := packagesFile(t, "packages:\n  - ref: "+pkgRepo+"web:missing\n")
	if err := p.importFile(ctx, bad, false); err == nil || latest(t, store).Number != 2 {
		t.Errorf("import with a missing package: %v, revision %d", err, latest(t, store).Number)
	}
}

func TestPackagesAddRemoveDefault(t *testing.T) {
	ctx := t.Context()
	store := &packagelist.MemoryStore{}
	p, out, errOut := newPackageCLI(store)
	for _, v := range []string{"1.0.0", "2.0.0"} {
		if err := p.add(ctx, pkgRepo+"web:"+v); err != nil {
			t.Fatal(err)
		}
	}
	if r := latest(t, store); len(r.Entries) != 2 || r.Entries[0].Version != "2.0.0" || !r.Entries[0].Default || r.Entries[1].Default {
		t.Fatalf("after two adds: %+v", r.Entries)
	}
	// The default can't be removed while another version is listed.
	if err := p.remove(ctx, "web@2.0.0"); err == nil || !strings.Contains(err.Error(), "is web's default") {
		t.Errorf("removing the default: %v", err)
	}
	if err := p.setDefault(ctx, "web", "1.0.0"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(errOut.String(), "older 1.0.0") {
		t.Errorf("an older default wasn't warned about: %q", errOut.String())
	}
	out.Reset()
	if err := p.remove(ctx, "web@2.0.0"); err != nil {
		t.Fatal(err)
	}
	if r := latest(t, store); r.Kind != packagelist.KindRemove || len(r.Entries) != 1 || !strings.Contains(out.String(), "- web@2.0.0") {
		t.Errorf("after remove: %+v, output %q", r, out.String())
	}
	if err := p.remove(ctx, "api"); !errors.Is(err, packagelist.ErrNotListed) {
		t.Errorf("removing an unlisted template: %v", err)
	}
	if err := p.add(ctx, pkgRepo+"web:missing"); err == nil {
		t.Error("adding a ref the registry doesn't have succeeded")
	}
}

func TestPackagesRollbackHistoryListExport(t *testing.T) {
	ctx := t.Context()
	store := &packagelist.MemoryStore{}
	p, out, errOut := newPackageCLI(store)
	if err := p.add(ctx, pkgRepo+"web:1.0.0"); err != nil {
		t.Fatal(err)
	}
	if err := p.add(ctx, pkgRepo+"api:1.0.0"); err != nil {
		t.Fatal(err)
	}
	if err := p.remove(ctx, "web"); err != nil {
		t.Fatal(err)
	}
	if err := p.rollback(ctx, 2); err != nil {
		t.Fatal(err)
	}
	r := latest(t, store)
	if r.Kind != packagelist.KindRollback || r.RolledBackTo != 2 || len(r.Entries) != 2 {
		t.Fatalf("after rollback: %+v", r)
	}
	if !strings.Contains(errOut.String(), "restores web@1.0.0") {
		t.Errorf("restoring a removed version wasn't warned about: %q", errOut.String())
	}
	if err := p.rollback(ctx, 9); !errors.Is(err, packagelist.ErrNoRevision) {
		t.Errorf("rollback to a missing revision: %v", err)
	}

	out.Reset()
	if err := p.history(ctx, 10); err != nil {
		t.Fatal(err)
	}
	h := out.String()
	for _, want := range []string{"4  ", "rollback to 2", "3  ", "remove", "- web@1.0.0", "1  ", `"testing"`, "+ web@1.0.0"} {
		if !strings.Contains(h, want) {
			t.Errorf("history doesn't mention %q:\n%s", want, h)
		}
	}
	if strings.Index(h, "rollback to 2") > strings.Index(h, "remove") {
		t.Errorf("history isn't newest first:\n%s", h)
	}

	out.Reset()
	if err := p.list(ctx, 3); err != nil {
		t.Fatal(err)
	}
	if l := out.String(); !strings.Contains(l, "revision 3") || !strings.Contains(l, "api") || strings.Contains(l, "web") {
		t.Errorf("list --revision 3:\n%s", l)
	}

	out.Reset()
	if err := p.export(ctx, 0); err != nil {
		t.Fatal(err)
	}
	refs, err := oci.ParsePackages(out.Bytes())
	if err != nil || len(refs) != 2 {
		t.Errorf("export = %q (%v, %v); want a packages file of both defaults", out.String(), refs, err)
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
	if err := p.add(t.Context(), pkgRepo+"web:1.0.0"); err != nil {
		t.Fatal(err)
	}
	if r := latest(t, store); r.Number != 2 || len(r.Entries) != 2 || r.CreatedBy != "alice" {
		t.Errorf("after a race: %+v; want revision 2 with both writes' entries", r)
	}
}

// "web@" (an empty version variable) is refused, not taken as the whole
// template.
func TestPackagesRemoveRefusesAnEmptyVersion(t *testing.T) {
	ctx := t.Context()
	store := &packagelist.MemoryStore{}
	p, _, _ := newPackageCLI(store)
	for _, v := range []string{"1.0.0", "2.0.0"} {
		if err := p.add(ctx, pkgRepo+"web:"+v); err != nil {
			t.Fatal(err)
		}
	}
	for _, arg := range []string{"web@", "@1.0.0", ""} {
		if err := p.remove(ctx, arg); err == nil || !strings.Contains(err.Error(), "NAME@VERSION") {
			t.Errorf("remove %q: %v; want it refused", arg, err)
		}
	}
	if r := latest(t, store); r.Number != 2 || len(r.Entries) != 2 {
		t.Errorf("after refused removes: %+v", r)
	}
}

// --if-empty over an existing list doesn't read the registry, so a seeding
// Job keeps working when the registry can't be reached.
func TestPackagesImportIfEmptySkipsTheRegistry(t *testing.T) {
	ctx := t.Context()
	store := &packagelist.MemoryStore{}
	p, out, _ := newPackageCLI(store)
	if err := p.add(ctx, pkgRepo+"web:1.0.0"); err != nil {
		t.Fatal(err)
	}
	p.inspect = func(context.Context, string) (oci.Inspected, error) {
		t.Error("the registry was read")
		return oci.Inspected{}, errors.New("unreachable")
	}
	file := packagesFile(t, "packages:\n  - ref: "+pkgRepo+"web:2.0.0\n")
	if err := p.importFile(ctx, file, true); err != nil {
		t.Fatal(err)
	}
	if latest(t, store).Number != 1 || !strings.Contains(out.String(), "already has a package list (revision 1)") {
		t.Errorf("revision %d, output %q", latest(t, store).Number, out.String())
	}
	// Without a list, it reads the registry and refuses the file on failure.
	empty, _, _ := newPackageCLI(&packagelist.MemoryStore{})
	called := false
	empty.inspect = func(context.Context, string) (oci.Inspected, error) {
		called = true
		return oci.Inspected{}, errors.New("unreachable")
	}
	if err := empty.importFile(ctx, file, true); err == nil || !called {
		t.Errorf("--if-empty on an empty database: %v, registry read %v", err, called)
	}
}

// --if-empty with a file listing nothing writes no revision, so a seed
// from a ConfigMap not yet filled in doesn't block the real one later.
func TestPackagesImportIfEmptyEmptyFile(t *testing.T) {
	ctx := t.Context()
	store := &packagelist.MemoryStore{}
	p, out, _ := newPackageCLI(store)
	if err := p.importFile(ctx, packagesFile(t, "packages: []\n"), true); err != nil {
		t.Fatal(err)
	}
	if n, err := store.LatestNumber(ctx); err != nil || n != 0 || !strings.Contains(out.String(), "lists no packages") {
		t.Fatalf("revision %d (%v), output %q", n, err, out.String())
	}
	// So the filled-in file seeds it afterwards.
	if err := p.importFile(ctx, packagesFile(t, "packages:\n  - ref: "+pkgRepo+"web:1.0.0\n"), true); err != nil {
		t.Fatal(err)
	}
	if r := latest(t, store); r.Number != 1 || len(r.Entries) != 1 {
		t.Errorf("after the filled-in file: %+v", r)
	}
	// Without --if-empty, an empty file is a list like any other: it clears.
	if err := p.importFile(ctx, packagesFile(t, "packages: []\n"), false); err != nil {
		t.Fatal(err)
	}
	if r := latest(t, store); r.Number != 2 || len(r.Entries) != 0 {
		t.Errorf("importing an empty file: %+v", r)
	}
	// Once there is a list, --if-empty says so, whatever the file lists.
	out.Reset()
	if err := p.importFile(ctx, packagesFile(t, "packages: []\n"), true); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "already has a package list (revision 2)") {
		t.Errorf("--if-empty of an empty file into a listed database: %q", out.String())
	}
}

func TestRecordedAs(t *testing.T) {
	cases := []struct {
		as, user, reason string
		want             string
		wantErr          string
	}{
		{as: "bob", user: "alice", want: "bob"},
		{user: "alice", want: "alice"},
		{as: "  ", user: "", wantErr: "--as"},
		{user: "", wantErr: "--as"},
		{as: strings.Repeat("x", packagelist.MaxCreatedBy+1), wantErr: "--as is"},
		{as: "bob", reason: strings.Repeat("r", packagelist.MaxReason+1), wantErr: "--reason is"},
	}
	for _, c := range cases {
		t.Setenv("USER", c.user)
		got, err := recordedAs(c.as, c.reason)
		if c.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("recordedAs(%q) with USER=%q: %q, %v; want an error naming %s", c.as, c.user, got, err, c.wantErr)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("recordedAs(%q) with USER=%q: %q, %v; want %q", c.as, c.user, got, err, c.want)
		}
	}
}

func TestPackagesHistoryLimitIsChecked(t *testing.T) {
	t.Setenv("DATABASE_URL", "")
	for _, limit := range []string{"0", "-1", "101"} {
		cmd := newRootCmd()
		cmd.SetArgs([]string{"packages", "history", "--limit", limit})
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "want 1 to 100") {
			t.Errorf("--limit %s: %v", limit, err)
		}
	}
}

// Rollback promises revived previews only for a version a remove took out.
func TestPackagesRollbackWarnings(t *testing.T) {
	ctx := t.Context()
	store := &packagelist.MemoryStore{}
	p, _, errOut := newPackageCLI(store)
	for _, ref := range []string{"web:1.0.0", "api:1.0.0"} {
		if err := p.add(ctx, pkgRepo+ref); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.remove(ctx, "web"); err != nil { // revision 3: revokes web
		t.Fatal(err)
	}
	only := packagesFile(t, "packages:\n  - ref: "+pkgRepo+"other:1.0.0\n")
	if err := p.importFile(ctx, only, false); err != nil { // revision 4: drops api, revokes nothing
		t.Fatal(err)
	}
	errOut.Reset()
	if err := p.rollback(ctx, 2); err != nil {
		t.Fatal(err)
	}
	got := errOut.String()
	if !strings.Contains(got, "restores web@1.0.0, which a remove took out") {
		t.Errorf("the removed version's warning: %q", got)
	}
	if strings.Contains(got, "api@1.0.0, which a remove") || !strings.Contains(got, "restores api@1.0.0, which revision 4 doesn't list") {
		t.Errorf("the imported-away version's warning: %q", got)
	}
}

func TestRecordedAsBlank(t *testing.T) {
	t.Setenv("USER", "alice")
	if _, err := recordedAs("  ", ""); err == nil || !strings.Contains(err.Error(), "--as is blank") {
		t.Errorf("blank --as: %v", err)
	}
	if who, err := recordedAs("", ""); err != nil || who != "alice" {
		t.Errorf("no --as: %q, %v; want $USER", who, err)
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
		if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "apply only to commands that write") {
			t.Errorf("%v: %v", args, err)
		}
	}
}

// A version on the same tag but another build says which builds.
func TestPrintDiffShowsMovedBuilds(t *testing.T) {
	var out bytes.Buffer
	printDiff(&out, []packagelist.Change{{Template: "web", Version: "1.0", Op: "changed", From: "r/web:1.0", To: "r/web:1.0", FromDigest: "sha256:aa", ToDigest: "sha256:bb"}})
	if got := out.String(); !strings.Contains(got, "sha256:aa") || !strings.Contains(got, "sha256:bb") {
		t.Errorf("printDiff = %q; want both digests", got)
	}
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
		if got := pinnedRefLen(c.raw, c.version); got != c.want {
			t.Errorf("pinnedRefLen(%q, %q) = %d; want %d", c.raw, c.version, got, c.want)
		}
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
	if err := p.publish(ctx, build(a)); err != nil { // revision 1
		t.Fatal(err)
	}
	if err := p.remove(ctx, "web"); err != nil { // revision 2: revokes build a
		t.Fatal(err)
	}
	if err := p.publish(ctx, build(b)); err != nil { // revision 3: another build
		t.Fatal(err)
	}
	errOut.Reset()
	if err := p.rollback(ctx, 1); err != nil { // revision 4: back on build a
		t.Fatal(err)
	}
	if got := errOut.String(); !strings.Contains(got, "restores web@1.0.0's build "+a+", which a remove took out") {
		t.Errorf("the revived build's warning: %q", got)
	}
	errOut.Reset()
	if err := p.rollback(ctx, 3); err != nil { // back on build b, which no remove took out
		t.Fatal(err)
	}
	if r := latest(t, store); r.Number != 5 || r.Entries[0].Digest != b {
		t.Fatalf("rollback to build b wasn't written: %+v", r)
	}
	if got := errOut.String(); strings.Contains(got, "restores") {
		t.Errorf("moving to a build no remove revoked warned: %q", got)
	}
}

// Past MaxSince revisions the history read is cut short, and a remove may be
// unread, so the warning says it can't tell, for a version listed again and
// for one put back on another build.
func TestPackagesRollbackPastMaxSince(t *testing.T) {
	ctx := t.Context()
	store := &packagelist.MemoryStore{}
	p, _, errOut := newPackageCLI(store)
	if err := p.add(ctx, pkgRepo+"web:1.0.0"); err != nil { // revision 1
		t.Fatal(err)
	}
	webDigest := latest(t, store).Entries[0].Digest
	if err := p.add(ctx, pkgRepo+"docs:1.0.0"); err != nil { // revision 2
		t.Fatal(err)
	}
	for _, name := range []string{"docs", "web"} {
		if err := p.remove(ctx, name); err != nil {
			t.Fatal(err)
		}
	}
	other := digest.FromString("other").String()
	if err := p.publish(ctx, packagelist.Entry{Template: "web", Version: "1.0.0", Ref: pkgRepo + "web:1.0.0@" + other, Digest: other}); err != nil {
		t.Fatal(err)
	}
	for i := range packagelist.MaxSince {
		var err error
		if i%2 == 0 {
			err = p.add(ctx, pkgRepo+"api:1.0.0")
		} else {
			err = p.remove(ctx, "api")
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	errOut.Reset()
	if err := p.rollback(ctx, 2); err != nil {
		t.Fatal(err)
	}
	got := errOut.String()
	if !strings.Contains(got, "restores docs@1.0.0, which revision") || !strings.Contains(got, "if a remove took it out") {
		t.Errorf("the cut-short warning for a version listed again: %q", got)
	}
	if !strings.Contains(got, "restores web@1.0.0's build "+webDigest+"; if a remove took it out") {
		t.Errorf("the cut-short warning for a version on another build: %q", got)
	}
}
