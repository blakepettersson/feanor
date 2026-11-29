package packagelist_test

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/blakepettersson/feanor/internal/templates/packagelist"
	"github.com/blakepettersson/feanor/internal/templates/packagelist/storetest"
)

var e = storetest.Entry

func TestValidate(t *testing.T) {
	many := func(n int, template string) []packagelist.Entry {
		var out []packagelist.Entry
		for i := range n {
			v := "1." + strconv.Itoa(i) + ".0"
			x := e(template, v, i == 0)
			x.Digest = storetest.Digest('a')
			out = append(out, x)
		}
		return out
	}
	tests := []struct {
		name string
		es   []packagelist.Entry
		want []string // substrings of the error; none means valid
	}{
		{"empty", nil, nil},
		{"one per template", []packagelist.Entry{e("web", "1.0.0", true), e("api", "2.0.0", true)}, nil},
		{"versions with one default", []packagelist.Entry{e("web", "1.0.0", false), e("web", "2.0.0", true)}, nil},
		{"no default", []packagelist.Entry{e("web", "1.0.0", false)}, []string{`"web" has 0 defaults`}},
		{"two defaults", []packagelist.Entry{e("web", "1.0.0", true), e("web", "2.0.0", true)}, []string{`"web" has 2 defaults`}},
		{"listed twice", []packagelist.Entry{e("web", "1.0.0", true), e("web", "1.0.0", false)}, []string{"listed twice"}},
		{"ref names another template", []packagelist.Entry{{Template: "web", Version: "1.0.0", Default: true, Ref: "ghcr.io/acme/api:1.0.0", Digest: storetest.Digest('1')}}, []string{`names template "api"`}},
		{"ref without tag or digest", []packagelist.Entry{{Template: "web", Version: "1.0.0", Default: true, Ref: "ghcr.io/acme/web", Digest: storetest.Digest('1')}}, []string{"add a tag or digest"}},
		{"ref too long", []packagelist.Entry{{Template: "web", Version: "1.0.0", Default: true, Ref: "ghcr.io/acme/web:" + strings.Repeat("x", 600), Digest: storetest.Digest('1')}}, []string{"the limit is 512"}},
		{"version not semver", []packagelist.Entry{{Template: "web", Version: "latest", Default: true, Ref: "ghcr.io/acme/web:latest", Digest: storetest.Digest('1')}}, []string{`"latest" isn't semver`}},
		{"same version, short form", []packagelist.Entry{e("web", "1.0.0", true), {Template: "web", Version: "1.0", Ref: "ghcr.io/acme/web:1.0", Digest: storetest.Digest('2')}}, []string{"listed twice"}},
		{"same version, other build metadata", []packagelist.Entry{{Template: "web", Version: "1.0.0+a", Default: true, Ref: "ghcr.io/acme/web:a", Digest: storetest.Digest('2')}, {Template: "web", Version: "1.0.0+b", Ref: "ghcr.io/acme/web:b", Digest: storetest.Digest('3')}}, []string{"listed twice"}},
		{"same version with and without v", []packagelist.Entry{e("web", "1.0.0", true), {Template: "web", Version: "v1.0.0", Ref: "ghcr.io/acme/web:v1.0.0", Digest: storetest.Digest('2')}}, []string{"listed twice"}},
		{"pinned ref, other digest", []packagelist.Entry{{Template: "web", Version: "1.0.0", Default: true, Ref: "ghcr.io/acme/web@" + storetest.Digest('a'), Digest: storetest.Digest('b')}}, []string{"is pinned by " + storetest.Digest('a')}},
		{"pinned ref, its digest", []packagelist.Entry{{Template: "web", Version: "1.0.0", Default: true, Ref: "ghcr.io/acme/web:1.0.0@" + storetest.Digest('a'), Digest: storetest.Digest('a')}}, nil},
		{"version too long", []packagelist.Entry{{Template: "web", Version: "1.0.0-" + strings.Repeat("a", 200), Default: true, Ref: "ghcr.io/acme/web:1.0.0", Digest: storetest.Digest('1')}}, []string{"version is 206 bytes"}},
		{"digest without hex", []packagelist.Entry{{Template: "web", Version: "1.0.0", Default: true, Ref: "ghcr.io/acme/web:1.0.0", Digest: "sha256:"}}, []string{"isn't a sha256 digest"}},
		{"digest malformed", []packagelist.Entry{{Template: "web", Version: "1.0.0", Default: true, Ref: "ghcr.io/acme/web:1.0.0", Digest: "md5:x"}}, []string{"isn't a sha256 digest"}},
		{"ten versions", many(packagelist.MaxVersions, "web"), nil},
		{"eleven versions", many(packagelist.MaxVersions+1, "web"), []string{"lists 11 versions; the limit is 10"}},
		{"every problem at once", []packagelist.Entry{e("web", "1.0.0", false), {Template: "api", Version: "x", Default: true, Ref: "ghcr.io/acme/api:x", Digest: "nope"}}, []string{`"web" has 0 defaults`, `"x" isn't semver`, "isn't a sha256 digest"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := packagelist.Validate(tt.es)
			if len(tt.want) == 0 {
				if err != nil {
					t.Fatalf("Validate = %v; want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("Validate = nil; want %q", tt.want)
			}
			for _, w := range tt.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("Validate = %v; want it to mention %q", err, w)
				}
			}
		})
	}
}

func TestValidateBoundsEntries(t *testing.T) {
	var es []packagelist.Entry
	for i := range packagelist.MaxEntries + 1 {
		name := "t" + strings.Repeat("a", i/26) + string(rune('a'+i%26))
		es = append(es, packagelist.Entry{Template: name, Version: "1.0.0", Default: true, Ref: "ghcr.io/acme/" + name + ":1.0.0", Digest: storetest.Digest('1')})
	}
	if err := packagelist.Validate(es[:packagelist.MaxEntries]); err != nil {
		t.Fatalf("%d entries: %v", packagelist.MaxEntries, err)
	}
	if err := packagelist.Validate(es); err == nil || !strings.Contains(err.Error(), "1001 entries; the limit is 1000") {
		t.Errorf("%d entries: %v", len(es), err)
	}
}

func TestCheckWrite(t *testing.T) {
	ok := packagelist.Write{Kind: packagelist.KindAdd, CreatedBy: "alice", Entries: []packagelist.Entry{e("web", "1.0.0", true)}}
	tests := []struct {
		name string
		edit func(*packagelist.Write)
		want string
	}{
		{"valid", func(*packagelist.Write) {}, ""},
		{"unknown kind", func(w *packagelist.Write) { w.Kind = "merge" }, `kind "merge"`},
		{"nobody", func(w *packagelist.Write) { w.CreatedBy = " " }, "who made it"},
		{"long reason", func(w *packagelist.Write) { w.Reason = strings.Repeat("x", packagelist.MaxReason+1) }, "reason is 1025 bytes"},
		{"rollback without target", func(w *packagelist.Write) { w.Kind = packagelist.KindRollback }, "names the revision it restored"},
		{"target without rollback", func(w *packagelist.Write) { w.RolledBackTo = 1 }, "names the revision it restored"},
		{"rollback with target", func(w *packagelist.Write) { w.Kind, w.RolledBackTo = packagelist.KindRollback, 1 }, ""},
		{"negative base", func(w *packagelist.Write) { w.BasedOn = -1 }, "can't exist"},
		{"bad list", func(w *packagelist.Write) { w.Entries[0].Default = false }, "0 defaults"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := ok
			w.Entries = slices.Clone(ok.Entries)
			tt.edit(&w)
			err := packagelist.CheckWrite(w)
			if tt.want == "" {
				if err != nil {
					t.Fatalf("CheckWrite = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("CheckWrite = %v; want %q", err, tt.want)
			}
		})
	}
}

func TestNext(t *testing.T) {
	w := packagelist.Write{
		BasedOn: 2, Kind: packagelist.KindAdd, CreatedBy: "alice", Reason: "r",
		Entries: []packagelist.Entry{e("web", "1.0.0", true), e("api", "1.0.0", true)},
	}
	r, err := packagelist.Next(2, w)
	require.NoError(t, err)
	if r.Number != 3 || r.BasedOn != 2 || r.Entries[0].Template != "api" {
		t.Errorf("Next = %+v; want revision 3 based on 2, entries sorted", r)
	}
	if w.Entries[0].Template != "web" {
		t.Error("Next sorted the caller's entries in place")
	}
	if _, err := packagelist.Next(3, w); !errors.Is(err, packagelist.ErrStale) {
		t.Errorf("based on 2 after 3: %v; want ErrStale", err)
	}
	rb := packagelist.Write{BasedOn: 2, Kind: packagelist.KindRollback, CreatedBy: "a", RolledBackTo: 3}
	if _, err := packagelist.Next(2, rb); !errors.Is(err, packagelist.ErrNoRevision) {
		t.Errorf("rollback to the future: %v; want ErrNoRevision", err)
	}
}

func TestImport(t *testing.T) {
	got := packagelist.Import([]packagelist.Entry{e("web", "1.0.0", false), e("api", "2.0.0", false)})
	want := []packagelist.Entry{e("api", "2.0.0", true), e("web", "1.0.0", true)}
	if !slices.Equal(got, want) {
		t.Errorf("Import = %+v; want %+v", got, want)
	}
	if err := packagelist.Validate(got); err != nil {
		t.Errorf("Import's list is invalid: %v", err)
	}
}

func TestAdd(t *testing.T) {
	cur := []packagelist.Entry{e("web", "2.0.0", true), e("web", "1.0.0", false), e("api", "1.0.0", true)}
	tests := []struct {
		name      string
		add       packagelist.Entry
		want      []packagelist.Entry
		wantWarns int
	}{
		{
			"newer version", e("web", "3.0.0", false),
			[]packagelist.Entry{e("api", "1.0.0", true), e("web", "3.0.0", true), e("web", "2.0.0", false), e("web", "1.0.0", false)},
			0,
		},
		{
			"older version warns", e("web", "0.9.0", false),
			[]packagelist.Entry{e("api", "1.0.0", true), e("web", "2.0.0", false), e("web", "1.0.0", false), e("web", "0.9.0", true)},
			1,
		},
		{
			"listed version is replaced", func() packagelist.Entry { x := e("web", "1.0.0", false); x.Digest = storetest.Digest('f'); return x }(),
			[]packagelist.Entry{e("api", "1.0.0", true), e("web", "2.0.0", false), func() packagelist.Entry { x := e("web", "1.0.0", true); x.Digest = storetest.Digest('f'); return x }()},
			1,
		},
		{
			"new template", e("cli", "0.1.0", false),
			[]packagelist.Entry{e("api", "1.0.0", true), e("cli", "0.1.0", true), e("web", "2.0.0", true), e("web", "1.0.0", false)},
			0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ed := packagelist.Add(cur, tt.add)
			got, warns := ed.Entries, ed.Warnings
			if !slices.Equal(got, tt.want) {
				t.Errorf("Add = %+v\nwant  %+v", got, tt.want)
			}
			if len(warns) != tt.wantWarns {
				t.Errorf("warnings = %q; want %d", warns, tt.wantWarns)
			}
			if err := packagelist.Validate(got); err != nil {
				t.Errorf("Add's list is invalid: %v", err)
			}
		})
	}
}

func TestRemove(t *testing.T) {
	cur := []packagelist.Entry{e("api", "1.0.0", true), e("web", "2.0.0", true), e("web", "1.0.0", false)}
	tests := []struct {
		name, template, version string
		want                    []packagelist.Entry
		wantErr                 string
	}{
		{"a non-default version", "web", "1.0.0", []packagelist.Entry{e("api", "1.0.0", true), e("web", "2.0.0", true)}, ""},
		{"a whole template", "web", "", []packagelist.Entry{e("api", "1.0.0", true)}, ""},
		{"a template's only version", "api", "1.0.0", []packagelist.Entry{e("web", "2.0.0", true), e("web", "1.0.0", false)}, ""},
		{"the default while others stay", "web", "2.0.0", nil, "is web's default"},
		{"the default, respelt, names it as listed", "web", "v2.0", nil, "web@2.0.0 is web's default"},
		{"an unlisted version", "web", "9.0.0", nil, "not listed"},
		{"an unlisted template", "cli", "", nil, "not listed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := packagelist.Remove(cur, tt.template, tt.version)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("Remove err = %v; want %q", err, tt.wantErr)
				}
				return
			}
			require.NoError(t, err)
			if !slices.Equal(got, tt.want) {
				t.Errorf("Remove = %+v; want %+v", got, tt.want)
			}
		})
	}
	if _, err := packagelist.Remove(cur, "cli", ""); !errors.Is(err, packagelist.ErrNotListed) {
		t.Errorf("Remove unlisted: %v; want ErrNotListed", err)
	}
}

func TestSetDefault(t *testing.T) {
	cur := []packagelist.Entry{e("web", "2.0.0", true), e("web", "1.0.0", false)}
	ed, err := packagelist.SetDefault(cur, "web", "1.0.0")
	require.NoError(t, err)
	got, warns := ed.Entries, ed.Warnings
	if want := []packagelist.Entry{e("web", "2.0.0", false), e("web", "1.0.0", true)}; !slices.Equal(got, want) {
		t.Errorf("SetDefault = %+v; want %+v", got, want)
	}
	if len(warns) != 1 || !strings.Contains(warns[0], "older 1.0.0") {
		t.Errorf("warnings = %q; want the older default noted", warns)
	}
	if ed, _ := packagelist.SetDefault(got, "web", "2.0.0"); len(ed.Warnings) != 0 {
		t.Errorf("moving to a newer default warned: %q", ed.Warnings)
	}
	// A version is found however it is spelt.
	if ed, err := packagelist.SetDefault(cur, "web", "v1.0"); err != nil || !ed.Entries[1].Default {
		t.Errorf("SetDefault(web@v1.0) = %+v, %v; want 1.0.0 the default", ed.Entries, err)
	} else if len(ed.Warnings) != 1 || !strings.Contains(ed.Warnings[0], "older 1.0.0") {
		t.Errorf("SetDefault(web@v1.0) warnings = %q; want the listed spelling, older 1.0.0", ed.Warnings)
	}
	for _, tc := range [][2]string{{"web", "3.0.0"}, {"cli", "1.0.0"}} {
		if _, err := packagelist.SetDefault(cur, tc[0], tc[1]); !errors.Is(err, packagelist.ErrNotListed) {
			t.Errorf("SetDefault(%s@%s) err = %v; want ErrNotListed", tc[0], tc[1], err)
		}
	}
}

func TestRollback(t *testing.T) {
	r := packagelist.Revision{Entries: []packagelist.Entry{e("web", "1.0.0", true), e("api", "1.0.0", true)}}
	got := packagelist.Rollback(r)
	if !slices.Equal(got, []packagelist.Entry{e("api", "1.0.0", true), e("web", "1.0.0", true)}) {
		t.Errorf("Rollback = %+v", got)
	}
	got[0].Ref = "x"
	if r.Entries[1].Ref == "x" {
		t.Error("Rollback shares the restored revision's entries")
	}
}

// Writes find a listed version however it is spelt, so they can't list one
// twice or miss it.
func TestVersionSpellings(t *testing.T) {
	cur := []packagelist.Entry{e("web", "2.0.0", true), e("web", "1.0.0", false)}
	respelt := packagelist.Entry{Template: "web", Version: "v1.0.0", Ref: "ghcr.io/acme/templates/web:v1.0.0", Digest: storetest.Digest('9')}
	ed := packagelist.Add(cur, respelt)
	if len(ed.Entries) != 2 || packagelist.Validate(ed.Entries) != nil {
		t.Errorf("Add(web@v1.0.0) = %+v; want 1.0.0 replaced, a valid list", ed.Entries)
	}
	got, err := packagelist.Remove(cur, "web", "1.0")
	if err != nil || len(got) != 1 || got[0].Version != "2.0.0" {
		t.Errorf("Remove(web@1.0) = %+v, %v; want only 2.0.0 left", got, err)
	}
	same := respelt
	same.Ref, same.Digest = e("web", "1.0.0", false).Ref, e("web", "1.0.0", false).Digest
	if w := packagelist.Dropped(cur, []packagelist.Entry{e("web", "2.0.0", true), same}); len(w) != 0 {
		t.Errorf("Dropped after only a respelling = %q", w)
	}
	// Respelt on another build: the old build is no longer listed.
	if w := packagelist.Dropped(cur, []packagelist.Entry{e("web", "2.0.0", true), respelt}); len(w) != 1 || !strings.Contains(w[0], "moves from build") {
		t.Errorf("Dropped after a new build = %q; want the old build noted", w)
	}
	if !packagelist.Equal(cur, []packagelist.Entry{e("web", "2.0.0", true), same}) {
		t.Error("a list that only respells a version isn't Equal")
	}
	if d := packagelist.Diff(cur, []packagelist.Entry{e("web", "2.0.0", true), func() packagelist.Entry {
		x := respelt
		x.Digest = e("web", "1.0.0", false).Digest
		x.Ref = e("web", "1.0.0", false).Ref
		return x
	}()}); len(d) != 0 {
		t.Errorf("Diff after only a respelling = %+v", d)
	}
}

func TestDropped(t *testing.T) {
	cur := []packagelist.Entry{e("web", "2.0.0", true), e("web", "1.0.0", false), e("api", "1.0.0", true)}
	next := []packagelist.Entry{e("web", "2.0.0", true), e("api", "1.1.0", true)}
	warns := packagelist.Dropped(cur, next)
	if len(warns) != 2 || !strings.Contains(warns[0], "web@1.0.0") || !strings.Contains(warns[1], "api@1.0.0") {
		t.Errorf("Dropped = %q; want web@1.0.0 and api@1.0.0", warns)
	}
	if w := packagelist.Dropped(cur, cur); len(w) != 0 {
		t.Errorf("Dropped(same) = %q", w)
	}
	// A tag pinned to the build it already served drops nothing.
	pinned := slices.Clone(cur)
	pinned[1].Ref += "@" + pinned[1].Digest
	if w := packagelist.Dropped(cur, pinned); len(w) != 0 {
		t.Errorf("Dropped(same build, pinned ref) = %q", w)
	}
	// Only a remove revokes, so a template dropped whole is warned about too.
	if w := packagelist.Dropped(cur, next[:1]); len(w) != 2 || !strings.Contains(w[1], "api@1.0.0") {
		t.Errorf("Dropped(api gone) = %q; want web@1.0.0 and api@1.0.0", w)
	}
}

func TestEqual(t *testing.T) {
	a := []packagelist.Entry{e("web", "1.0.0", true), e("api", "1.0.0", true)}
	b := []packagelist.Entry{e("api", "1.0.0", true), e("web", "1.0.0", true)}
	if !packagelist.Equal(a, b) {
		t.Error("same entries in another order aren't Equal")
	}
	b[0].Digest = storetest.Digest('z')
	if packagelist.Equal(a, b) {
		t.Error("another digest is Equal")
	}
	if a[0].Template != "web" {
		t.Error("Equal sorted its argument in place")
	}
	// A version listed twice, however spelt, is a different (invalid) list.
	twice := e("web", "1.0.0", true)
	twice.Version = "v1.0"
	if packagelist.Equal(a, append(slices.Clone(a), twice)) {
		t.Error("a list repeating a version is Equal to one listing it once")
	}
}

func TestDiff(t *testing.T) {
	moved := e("api", "1.0.0", true)
	moved.Digest = storetest.Digest('9')
	cur := []packagelist.Entry{e("web", "2.0.0", true), e("web", "1.0.0", false), e("api", "1.0.0", true), e("old", "1.0.0", true)}
	next := []packagelist.Entry{e("web", "2.0.0", false), e("web", "1.0.0", true), moved, e("new", "1.0.0", true)}
	got := packagelist.Diff(cur, next)
	var ops []string
	for _, c := range got {
		ops = append(ops, c.Template+"@"+c.Version+" "+c.Op)
	}
	want := []string{"api@1.0.0 changed", "new@1.0.0 added", "old@1.0.0 removed", "web@2.0.0 undefault", "web@1.0.0 default"}
	if !slices.Equal(ops, want) {
		t.Errorf("Diff = %q\nwant   %q", ops, want)
	}
	if d := packagelist.Diff(cur, cur); len(d) != 0 {
		t.Errorf("Diff(same) = %+v", d)
	}
	// The digests stand beside the refs whatever the change.
	for _, c := range got {
		if c.From != "" && c.FromDigest == "" || c.To != "" && c.ToDigest == "" {
			t.Errorf("%s@%s %s: digests %q -> %q; want one beside each ref", c.Template, c.Version, c.Op, c.FromDigest, c.ToDigest)
		}
	}
	if got[0].FromDigest == got[0].ToDigest {
		t.Errorf("a moved build's digests are both %s", got[0].FromDigest)
	}
}

func TestCanAdd(t *testing.T) {
	var cur []packagelist.Entry
	for i := range packagelist.MaxVersions {
		x := e("web", "1."+strconv.Itoa(i)+".0", i == 0)
		cur = append(cur, x)
	}
	if err := packagelist.CanAdd(cur, "web", "2.0.0"); err == nil || !strings.Contains(err.Error(), "already lists 10 versions") {
		t.Errorf("an 11th version: %v", err)
	}
	if err := packagelist.CanAdd(cur, "web", "v1.3"); err != nil {
		t.Errorf("replacing a listed version: %v", err)
	}
	if err := packagelist.CanAdd(cur, "api", "1.0.0"); err != nil {
		t.Errorf("another template: %v", err)
	}
	if err := packagelist.CanAdd(nil, "web", "latest"); err == nil {
		t.Error("a version that isn't semver was accepted")
	}
	long := "1.0.0-" + strings.Repeat("a", packagelist.MaxVersionBytes)
	if err := packagelist.CanAdd(nil, "web", long); err == nil || !strings.Contains(err.Error(), "bytes") {
		t.Errorf("a version over the limit: %v", err)
	}
	full := make([]packagelist.Entry, packagelist.MaxEntries)
	for i := range full {
		full[i] = e("t"+strconv.Itoa(i), "1.0.0", true)
	}
	if err := packagelist.CanAdd(full, "web", "1.0.0"); err == nil || !strings.Contains(err.Error(), "entries") {
		t.Errorf("an entry past MaxEntries: %v", err)
	}
	if err := packagelist.CanAdd(full, "t0", "1.0"); err != nil {
		t.Errorf("replacing an entry in a full list: %v", err)
	}
}
