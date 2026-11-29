package oci

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"

	"github.com/blakepettersson/feanor/internal/templates"
)

// The core's tests need no registry: each decision is a function of plain
// values. The Source tests in oci_test.go cover the shell around them.

func tpl(name, version, contentDigest string) *templates.Template {
	return &templates.Template{Manifest: &templates.Manifest{Name: name, Version: version}, Digest: contentDigest}
}

// ref is raw parsed as its template's default, as SetRefs marks every ref.
func ref(t *testing.T, raw string) reference {
	t.Helper()
	r := parseRef(raw)
	if r.parseErr != nil {
		t.Fatal(r.parseErr)
	}
	r.def = true
	return r
}

func TestRevoked(t *testing.T) {
	refs := []reference{
		ref(t, "r.example/go-service:1.0.0"),
		ref(t, "r.example/python-service:2.0.0"),
		parseRef("r.example/typo"), // no tag: doesn't parse
	}
	installed := map[string]bool{"go-service": true, "python-service": true, "removed": true, "typo": true}
	gone, now := revoked(installed, refs)
	// No longer configured, or named only by a ref that doesn't parse.
	if want := []string{"removed", "typo"}; !slices.Equal(gone, want) {
		t.Errorf("gone = %v, want %v", gone, want)
	}
	if len(now) != 2 || !now["go-service"] || !now["python-service"] {
		t.Errorf("installed now = %v", now)
	}
	if gone, _ := revoked(now, refs); len(gone) != 0 {
		t.Errorf("nothing changed, yet %v revoked", gone)
	}
}

func TestDue(t *testing.T) {
	now := time.Unix(1000, 0)
	built := tpl("svc", "1.0.0", "sha256:a")
	tag := reference{pinned: false}
	pinned := reference{pinned: true}
	for _, tc := range []struct {
		name string
		r    reference
		e    entry
		want bool
	}{
		{"new tag", tag, entry{}, true},
		{"tag not yet due", tag, entry{tpl: built, next: now.Add(time.Second)}, false},
		{"tag due exactly now", tag, entry{tpl: built, next: now}, true},
		{"pinned, not loaded", pinned, entry{}, true},
		{"pinned, failed and due", pinned, entry{err: errors.New("x"), next: now}, true},
		{"pinned, failed, retry not due", pinned, entry{err: errors.New("x"), next: now.Add(time.Second)}, false},
		{"pinned, loaded", pinned, entry{tpl: built, next: now.Add(-time.Hour)}, false},
	} {
		if got := due(tc.r, tc.e, now); got != tc.want {
			t.Errorf("%s: due = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestAfterFetch(t *testing.T) {
	now := time.Unix(1000, 0)
	old, fresh := tpl("svc", "1.0.0", "sha256:a"), tpl("svc", "1.1.0", "sha256:b")
	boom := errors.New("registry down")
	for _, tc := range []struct {
		name         string
		e            entry
		tpl          *templates.Template
		err          error
		shuttingDown bool
		want         entry
		note         fetchNote
	}{
		{"loaded", entry{tpl: old, err: boom}, fresh, nil, false, entry{tpl: fresh, next: now.Add(time.Minute)}, noteNone},
		{"failed with a last good build", entry{tpl: old}, nil, boom, false, entry{tpl: old, err: boom, next: now.Add(errorRetry)}, noteServingLastGood},
		{"failed with nothing", entry{}, nil, boom, false, entry{err: boom, next: now.Add(errorRetry)}, noteUnavailable},
		{"cut short by shutdown", entry{tpl: old, err: boom, next: now.Add(-time.Hour)}, nil, errors.New("canceled"), true, entry{tpl: old, err: boom, next: now}, noteNone},
		{"loaded as shutdown began", entry{tpl: old}, fresh, nil, true, entry{tpl: fresh, next: now.Add(time.Minute)}, noteNone},
		{"served from the disk cache", entry{}, old, staleError{boom}, false, entry{tpl: old, next: now.Add(errorRetry)}, noteServingCached},
		{"stale without a build", entry{}, nil, staleError{boom}, false, entry{err: staleError{boom}, next: now.Add(errorRetry)}, noteUnavailable},
	} {
		got, note := afterFetch(tc.e, tc.tpl, tc.err, tc.shuttingDown, now, time.Minute)
		if got != tc.want || note != tc.note {
			t.Errorf("%s: %+v, %v; want %+v, %v", tc.name, got, note, tc.want, tc.note)
		}
	}
}

func TestNextWake(t *testing.T) {
	now := time.Unix(1000, 0)
	tagA, tagB := ref(t, "r.example/a:1"), ref(t, "r.example/b:1")
	pin := ref(t, "r.example/c@sha256:"+digest.FromString("c").Encoded())
	unloadedPin := ref(t, "r.example/d@sha256:"+digest.FromString("d").Encoded())
	bad := reference{raw: "x", parseErr: errors.New("bad")}
	built := tpl("c", "1.0.0", "sha256:c")
	current := map[string]*entry{
		tagA.key(): {tpl: built, next: now.Add(5 * time.Minute)},
		tagB.key(): {err: errors.New("x"), next: now.Add(30 * time.Second)},
		pin.key():  {tpl: built, next: now.Add(time.Second)},
		// A pinned digest that hasn't loaded yet is retried like a tag.
		unloadedPin.key(): {err: errors.New("x"), next: now.Add(2 * time.Minute)},
	}
	// The pinned, loaded build never wakes the loop, and a bad ref has no
	// entry. The earliest is neither first nor last, so only a minimum finds it.
	if got := nextWake([]reference{tagA, tagB, pin, bad, tagA}, current); !got.Equal(now.Add(30 * time.Second)) {
		t.Errorf("next = %v, want the failed tag's retry", got)
	}
	if got := nextWake([]reference{tagA, unloadedPin, pin}, current); !got.Equal(now.Add(2 * time.Minute)) {
		t.Errorf("next = %v, want the unloaded pin's retry", got)
	}
	if got := nextWake([]reference{pin}, current); !got.IsZero() {
		t.Errorf("only a loaded pin: next = %v, want none", got)
	}
}

func TestView(t *testing.T) {
	v1, v2 := tpl("go-service", "1.0.0", "sha256:one"), tpl("go-service", "2.0.0", "sha256:two")
	py := tpl("python-service", "1.0.0", "sha256:py")
	promoted := ref(t, "r.example/go-service:2.0.0")
	pyTag := ref(t, "r.example/python-service:1.0.0")
	pyPin := ref(t, "r.example/python-service@sha256:"+digest.FromString("py").Encoded())
	bad := reference{raw: "not a ref", parseErr: errors.New("bad ref")}

	// A promotion (go-service moved to 2.0.0, not loaded yet) keeps serving
	// the template's previous build; two refs to the same files list once,
	// sorted whatever the refs' order; a bad ref is reported.
	current := map[string]*entry{pyTag.key(): {tpl: py}, pyPin.key(): {tpl: py}}
	previous := map[string]*templates.Template{"go-service": v1}
	p := view([]reference{pyTag, promoted, pyPin, bad}, current, previous)
	if want := []*templates.Template{v1, py}; !slices.Equal(p.view, want) {
		t.Errorf("view = %v, want the previous go-service and python-service once", p.view)
	}
	if len(p.errs) != 1 || p.errs[0].Error() != "bad ref" {
		t.Errorf("errs = %v", p.errs)
	}
	if previous["go-service"] != v1 || len(previous) != 1 {
		t.Errorf("view changed its input: %v", previous)
	}

	// The new ref loads: it is served, and becomes the template's build.
	current[promoted.key()] = &entry{tpl: v2}
	p = view([]reference{promoted}, current, p.previous)
	if !slices.Equal(p.view, []*templates.Template{v2}) || p.previous["go-service"] != v2 {
		t.Errorf("after loading: view %v, previous %v", p.view, p.previous)
	}

	// A failed promotion is reported, and forgets the previous build, so
	// moving the ref again can't bring it back.
	failed := ref(t, "r.example/go-service:3.0.0")
	current[failed.key()] = &entry{err: errors.New("no such tag")}
	p = view([]reference{failed}, current, p.previous)
	if len(p.view) != 0 || len(p.errs) != 1 || p.errs[0].Error() != "no such tag" {
		t.Errorf("failed promotion: view %v, errs %v", p.view, p.errs)
	}
	if _, ok := p.previous["go-service"]; ok {
		t.Errorf("a failed promotion kept the previous build: %v", p.previous)
	}

	// A template with no previous build and an unloaded ref says it is
	// still loading.
	p = view([]reference{ref(t, "r.example/go-service:1.0.0")}, map[string]*entry{}, nil)
	if len(p.view) != 0 || len(p.errs) != 1 || !strings.Contains(p.errs[0].Error(), "still loading") {
		t.Errorf("first load: view %v, errs %v", p.view, p.errs)
	}

	// No previous builds at all: the first publish still records what it serves.
	p = view([]reference{pyTag}, current, nil)
	if p.previous["python-service"] != py {
		t.Errorf("from nil previous: %v", p.previous)
	}
}

// A template listing several versions: only the default keeps a previous
// build while it loads, and defaults says which build a bare name gets.
func TestViewVersions(t *testing.T) {
	v1, v2 := tpl("svc", "1.0.0", "sha256:one"), tpl("svc", "2.0.0", "sha256:two")
	old, cur := ref(t, "r.example/svc:1.0.0"), ref(t, "r.example/svc:2.0.0")
	old.def = false
	current := map[string]*entry{old.key(): {tpl: v1}, cur.key(): {tpl: v2}}
	p := view([]reference{old, cur}, current, nil)
	if !slices.Equal(p.view, []*templates.Template{v2, v1}) || p.defaults["svc"] != v2 {
		t.Errorf("view %v, defaults %v; want both versions, 2.0.0 the default", p.view, p.defaults)
	}
	// A new non-default version that hasn't loaded is reported loading, and
	// doesn't take the default's previous build.
	extra := ref(t, "r.example/svc:3.0.0")
	extra.def = false
	p = view([]reference{old, cur, extra}, current, p.previous)
	if len(p.view) != 2 || len(p.errs) != 1 || !strings.Contains(p.errs[0].Error(), "3.0.0: still loading") || p.defaults["svc"] != v2 {
		t.Errorf("unloaded extra version: view %v, errs %v, defaults %v", p.view, p.errs, p.defaults)
	}
	// The default moves to a version not loaded yet: the previous default
	// is still what a bare name gets.
	next := ref(t, "r.example/svc:4.0.0")
	cur.def = false
	p = view([]reference{old, cur, next}, current, p.previous)
	if p.defaults["svc"] != v2 {
		t.Errorf("default moving to an unloaded version: defaults %v; want the previous 2.0.0", p.defaults)
	}
}

func TestEvictions(t *testing.T) {
	at := func(s int) time.Time { return time.Unix(int64(s), 0) }
	cur := tpl("a", "1", "sha256:cur")
	cur.Origin = templates.Origin{Repository: "registry.test/a/a", ManifestDigest: "sha256:cur"}
	builds := map[digest.Digest]*build{
		"sha256:old":    {tpl: tpl("a", "0", "sha256:old"), used: at(1)},
		"sha256:cur":    {tpl: cur, used: at(2)},
		"sha256:middle": {tpl: tpl("a", "0.5", "sha256:middle"), used: at(3)},
		"sha256:recent": {tpl: tpl("a", "0.9", "sha256:recent"), used: at(4)},
	}
	// The entry holds the build as served from another repository, a copy.
	current := map[string]*entry{"k": {tpl: fromRepository(cur, "registry.test/mirror/a")}, "failed": {}}
	// Least recently used first, skipping the build a reference points at.
	if got := evictions(builds, current, 2); !slices.Equal(got, []digest.Digest{"sha256:old", "sha256:middle"}) {
		t.Errorf("evictions = %v", got)
	}
	if got := evictions(builds, current, 4); got != nil {
		t.Errorf("within the limit: %v", got)
	}
	// Builds in use are never dropped, even over the limit.
	if got := evictions(map[digest.Digest]*build{"sha256:cur": builds["sha256:cur"]}, current, 0); got != nil {
		t.Errorf("only an in-use build: %v", got)
	}
}

func TestFollowedTag(t *testing.T) {
	for _, c := range []struct {
		tag, version string
		ok           bool
	}{
		{"1.2.0", "1.2.0", true},
		{"v1.2.0", "1.2.0", true},
		{"1.2.0", "v1.2.0", true},
		{"1.2.0-rc.1", "1.2.0-rc.1", true},
		{"1.2.0_build.7", "1.2.0+build.7", true}, // a tag can't hold "+", so push spells it "_"
		{"1.2.0", "1.2.0+build.7", false},        // push doesn't treat it as that version's tag, so may move it
		{"1.2.0_build.8", "1.2.0+build.7", false},
		{"1.2.0_build_7", "1.2.0+build.7", false},
		{"1.1.0", "1.2.0", false},
		{"1.2.0", "1.2.0-rc.1", false},
		{"1.2", "1.2.0", false}, // shorthand: it could follow any 1.2.x
		{"1", "1.0.0", false},
		{"latest", "1.2.0", false},
		{"dev", "1.2.0", false},
	} {
		if err := followedTag(c.tag, c.version); (err == nil) != c.ok {
			t.Errorf("followedTag(%q, %q) = %v, want ok %v", c.tag, c.version, err, c.ok)
		}
	}
}
