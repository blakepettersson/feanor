package packagelist_test

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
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
				require.NoError(t, err)
				return
			}
			require.Error(t, err, "want %q", tt.want)
			for _, w := range tt.want {
				assert.ErrorContains(t, err, w)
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
	require.NoError(t, packagelist.Validate(es[:packagelist.MaxEntries]), "%d entries", packagelist.MaxEntries)
	assert.ErrorContains(t, packagelist.Validate(es), "1001 entries; the limit is 1000", "%d entries", len(es))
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
				require.NoError(t, err, "CheckWrite")
				return
			}
			assert.ErrorContains(t, err, tt.want, "CheckWrite")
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
	assert.Equal(t, int64(3), r.Number, "Next: want revision 3")
	assert.Equal(t, int64(2), r.BasedOn, "Next: want based on 2")
	assert.Equal(t, "api", r.Entries[0].Template, "Next: want entries sorted")
	assert.Equal(t, "web", w.Entries[0].Template, "Next sorted the caller's entries in place")
	_, err = packagelist.Next(3, w)
	require.ErrorIs(t, err, packagelist.ErrStale, "based on 2 after 3")
	rb := packagelist.Write{BasedOn: 2, Kind: packagelist.KindRollback, CreatedBy: "a", RolledBackTo: 3}
	_, err = packagelist.Next(2, rb)
	assert.ErrorIs(t, err, packagelist.ErrNoRevision, "rollback to the future")
}

func TestImport(t *testing.T) {
	got := packagelist.Import([]packagelist.Entry{e("web", "1.0.0", false), e("api", "2.0.0", false)})
	want := []packagelist.Entry{e("api", "2.0.0", true), e("web", "1.0.0", true)}
	assert.Equal(t, want, got, "Import")
	assert.NoError(t, packagelist.Validate(got), "Import's list is invalid")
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
			assert.Equal(t, tt.want, got, "Add")
			assert.Len(t, warns, tt.wantWarns, "warnings")
			assert.NoError(t, packagelist.Validate(got), "Add's list is invalid")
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
				require.ErrorContains(t, err, tt.wantErr, "Remove")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got, "Remove")
		})
	}
	_, err := packagelist.Remove(cur, "cli", "")
	assert.ErrorIs(t, err, packagelist.ErrNotListed, "Remove unlisted")
}

func TestSetDefault(t *testing.T) {
	cur := []packagelist.Entry{e("web", "2.0.0", true), e("web", "1.0.0", false)}
	ed, err := packagelist.SetDefault(cur, "web", "1.0.0")
	require.NoError(t, err)
	got, warns := ed.Entries, ed.Warnings
	assert.Equal(t, []packagelist.Entry{e("web", "2.0.0", false), e("web", "1.0.0", true)}, got, "SetDefault")
	if assert.Len(t, warns, 1, "warnings: want the older default noted") {
		assert.Contains(t, warns[0], "older 1.0.0", "warnings: want the older default noted")
	}
	newer, _ := packagelist.SetDefault(got, "web", "2.0.0")
	assert.Empty(t, newer.Warnings, "moving to a newer default warned")
	// A version is found however it is spelt.
	respelt, err := packagelist.SetDefault(cur, "web", "v1.0")
	require.NoError(t, err, "SetDefault(web@v1.0)")
	if assert.True(t, respelt.Entries[1].Default, "SetDefault(web@v1.0) = %+v; want 1.0.0 the default", respelt.Entries) && assert.Len(t, respelt.Warnings, 1, "SetDefault(web@v1.0) warnings") {
		assert.Contains(t, respelt.Warnings[0], "older 1.0.0", "SetDefault(web@v1.0) warnings: want the listed spelling")
	}
	for _, tc := range [][2]string{{"web", "3.0.0"}, {"cli", "1.0.0"}} {
		_, err := packagelist.SetDefault(cur, tc[0], tc[1])
		assert.ErrorIs(t, err, packagelist.ErrNotListed, "SetDefault(%s@%s)", tc[0], tc[1])
	}
}

func TestRollback(t *testing.T) {
	r := packagelist.Revision{Entries: []packagelist.Entry{e("web", "1.0.0", true), e("api", "1.0.0", true)}}
	got := packagelist.Rollback(r)
	assert.Equal(t, []packagelist.Entry{e("api", "1.0.0", true), e("web", "1.0.0", true)}, got, "Rollback")
	got[0].Ref = "x"
	assert.NotEqual(t, "x", r.Entries[1].Ref, "Rollback shares the restored revision's entries")
}

// Writes find a listed version however it is spelt, so they can't list one
// twice or miss it.
func TestVersionSpellings(t *testing.T) {
	cur := []packagelist.Entry{e("web", "2.0.0", true), e("web", "1.0.0", false)}
	respelt := packagelist.Entry{Template: "web", Version: "v1.0.0", Ref: "ghcr.io/acme/templates/web:v1.0.0", Digest: storetest.Digest('9')}
	ed := packagelist.Add(cur, respelt)
	assert.Len(t, ed.Entries, 2, "Add(web@v1.0.0): want 1.0.0 replaced")
	require.NoError(t, packagelist.Validate(ed.Entries), "Add(web@v1.0.0): want a valid list")
	got, err := packagelist.Remove(cur, "web", "1.0")
	if assert.NoError(t, err, "Remove(web@1.0)") && assert.Len(t, got, 1, "Remove(web@1.0): want only 2.0.0 left") {
		assert.Equal(t, "2.0.0", got[0].Version, "Remove(web@1.0): want only 2.0.0 left")
	}
	same := respelt
	same.Ref, same.Digest = e("web", "1.0.0", false).Ref, e("web", "1.0.0", false).Digest
	assert.Empty(t, packagelist.Dropped(cur, []packagelist.Entry{e("web", "2.0.0", true), same}), "Dropped after only a respelling")
	// Respelt on another build: the old build is no longer listed.
	w := packagelist.Dropped(cur, []packagelist.Entry{e("web", "2.0.0", true), respelt})
	if assert.Len(t, w, 1, "Dropped after a new build: want the old build noted") {
		assert.Contains(t, w[0], "moves from build", "Dropped after a new build: want the old build noted")
	}
	assert.True(t, packagelist.Equal(cur, []packagelist.Entry{e("web", "2.0.0", true), same}), "a list that only respells a version isn't Equal")
	d := packagelist.Diff(cur, []packagelist.Entry{e("web", "2.0.0", true), func() packagelist.Entry {
		x := respelt
		x.Digest = e("web", "1.0.0", false).Digest
		x.Ref = e("web", "1.0.0", false).Ref
		return x
	}()})
	assert.Empty(t, d, "Diff after only a respelling")
}

func TestDropped(t *testing.T) {
	cur := []packagelist.Entry{e("web", "2.0.0", true), e("web", "1.0.0", false), e("api", "1.0.0", true)}
	next := []packagelist.Entry{e("web", "2.0.0", true), e("api", "1.1.0", true)}
	warns := packagelist.Dropped(cur, next)
	if assert.Len(t, warns, 2, "Dropped: want web@1.0.0 and api@1.0.0") {
		assert.Contains(t, warns[0], "web@1.0.0", "Dropped")
		assert.Contains(t, warns[1], "api@1.0.0", "Dropped")
	}
	assert.Empty(t, packagelist.Dropped(cur, cur), "Dropped(same)")
	// A tag pinned to the build it already served drops nothing.
	pinned := slices.Clone(cur)
	pinned[1].Ref += "@" + pinned[1].Digest
	assert.Empty(t, packagelist.Dropped(cur, pinned), "Dropped(same build, pinned ref)")
	// Only a remove revokes, so a template dropped whole is warned about too.
	w := packagelist.Dropped(cur, next[:1])
	if assert.Len(t, w, 2, "Dropped(api gone): want web@1.0.0 and api@1.0.0") {
		assert.Contains(t, w[1], "api@1.0.0", "Dropped(api gone)")
	}
}

func TestEqual(t *testing.T) {
	a := []packagelist.Entry{e("web", "1.0.0", true), e("api", "1.0.0", true)}
	b := []packagelist.Entry{e("api", "1.0.0", true), e("web", "1.0.0", true)}
	assert.True(t, packagelist.Equal(a, b), "same entries in another order aren't Equal")
	b[0].Digest = storetest.Digest('z')
	assert.False(t, packagelist.Equal(a, b), "another digest is Equal")
	assert.Equal(t, "web", a[0].Template, "Equal sorted its argument in place")
	// A version listed twice, however spelt, is a different (invalid) list.
	twice := e("web", "1.0.0", true)
	twice.Version = "v1.0"
	assert.False(t, packagelist.Equal(a, append(slices.Clone(a), twice)), "a list repeating a version is Equal to one listing it once")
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
	assert.Equal(t, want, ops, "Diff")
	assert.Empty(t, packagelist.Diff(cur, cur), "Diff(same)")
	// The digests stand beside the refs whatever the change.
	for _, c := range got {
		if c.From != "" {
			assert.NotEmpty(t, c.FromDigest, "%s@%s %s: want a digest beside each ref", c.Template, c.Version, c.Op)
		}
		if c.To != "" {
			assert.NotEmpty(t, c.ToDigest, "%s@%s %s: want a digest beside each ref", c.Template, c.Version, c.Op)
		}
	}
	assert.NotEqual(t, got[0].FromDigest, got[0].ToDigest, "a moved build's digests are both the same")
}

func TestCanAdd(t *testing.T) {
	var cur []packagelist.Entry
	for i := range packagelist.MaxVersions {
		x := e("web", "1."+strconv.Itoa(i)+".0", i == 0)
		cur = append(cur, x)
	}
	require.ErrorContains(t, packagelist.CanAdd(cur, "web", "2.0.0"), "already lists 10 versions", "an 11th version")
	require.NoError(t, packagelist.CanAdd(cur, "web", "v1.3"), "replacing a listed version")
	require.NoError(t, packagelist.CanAdd(cur, "api", "1.0.0"), "another template")
	require.Error(t, packagelist.CanAdd(nil, "web", "latest"), "a version that isn't semver was accepted")
	long := "1.0.0-" + strings.Repeat("a", packagelist.MaxVersionBytes)
	require.ErrorContains(t, packagelist.CanAdd(nil, "web", long), "bytes", "a version over the limit")
	full := make([]packagelist.Entry, packagelist.MaxEntries)
	for i := range full {
		full[i] = e("t"+strconv.Itoa(i), "1.0.0", true)
	}
	require.ErrorContains(t, packagelist.CanAdd(full, "web", "1.0.0"), "entries", "an entry past MaxEntries")
	assert.NoError(t, packagelist.CanAdd(full, "t0", "1.0"), "replacing an entry in a full list")
}
