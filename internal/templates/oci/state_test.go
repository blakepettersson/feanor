package oci

import (
	"errors"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
	require.NoError(t, r.parseErr)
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
	assert.Equal(t, []string{"removed", "typo"}, gone)
	assert.Equal(t, map[string]bool{"go-service": true, "python-service": true}, now, "installed now")
	gone, _ = revoked(now, refs)
	assert.Empty(t, gone, "nothing changed, yet revoked")
}

func TestDue(t *testing.T) {
	now := time.Unix(1000, 0)
	built := tpl("svc", "1.0.0", "sha256:a")
	for _, tc := range []struct {
		name string
		e    entry
		want bool
	}{
		{"new", entry{}, true},
		{"failed and due", entry{err: errors.New("x"), next: now}, true},
		{"failed, retry not due", entry{err: errors.New("x"), next: now.Add(time.Second)}, false},
		// A loaded build is never fetched again, however long ago it loaded.
		{"loaded", entry{tpl: built, next: now.Add(-time.Hour)}, false},
		{"loaded, failed since", entry{tpl: built, err: errors.New("x"), next: now.Add(-time.Hour)}, false},
		{"from the disk cache, due", entry{tpl: built, stale: true, next: now}, true},
		{"from the disk cache, retry not due", entry{tpl: built, stale: true, next: now.Add(time.Second)}, false},
	} {
		assert.Equal(t, tc.want, due(tc.e, now), "%s: due", tc.name)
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
		pinned       bool
		shuttingDown bool
		want         entry
		note         fetchNote
	}{
		{"loaded", entry{tpl: old, err: boom, stale: true, next: now}, fresh, nil, false, false, entry{tpl: fresh}, noteNone},
		{"failed with a last good build", entry{tpl: old}, nil, boom, false, false, entry{tpl: old, err: boom, next: now.Add(errorRetry)}, noteServingLastGood},
		{"failed with nothing", entry{}, nil, boom, false, false, entry{err: boom, next: now.Add(errorRetry)}, noteUnavailable},
		{"cut short by shutdown", entry{tpl: old, err: boom, next: now.Add(-time.Hour)}, nil, errors.New("canceled"), false, true, entry{tpl: old, err: boom, next: now}, noteNone},
		{"loaded as shutdown began", entry{tpl: old}, fresh, nil, false, true, entry{tpl: fresh}, noteNone},
		{"served from the disk cache", entry{}, old, staleError{boom}, false, false, entry{tpl: old, stale: true, next: now.Add(errorRetry)}, noteServingCached},
		{"from the disk cache, registry still down", entry{tpl: old, stale: true}, nil, boom, false, false, entry{tpl: old, stale: true, err: boom, next: now.Add(errorRetry)}, noteServingLastGood},
		{"pinned, from the disk cache", entry{}, old, staleError{boom}, true, false, entry{tpl: old}, noteServingCached},
		{"stale without a build", entry{}, nil, staleError{boom}, false, false, entry{err: staleError{boom}, next: now.Add(errorRetry)}, noteUnavailable},
	} {
		got, note := afterFetch(tc.e, tc.tpl, tc.err, tc.pinned, tc.shuttingDown, now)
		assert.Equal(t, tc.want, got, "%s", tc.name)
		assert.Equal(t, tc.note, note, "%s: note", tc.name)
	}
}

func TestNextWake(t *testing.T) {
	now := time.Unix(1000, 0)
	loaded, failed := ref(t, "r.example/a:1"), ref(t, "r.example/b:1")
	cached := ref(t, "r.example/c:1")
	pin := ref(t, "r.example/d@sha256:"+digest.FromString("d").Encoded())
	bad := reference{raw: "x", parseErr: errors.New("bad")}
	built := tpl("a", "1.0.0", "sha256:a")
	current := map[string]*entry{
		// Loaded: never fetched again, whatever its next says.
		loaded.key(): {tpl: built, next: now.Add(time.Second)},
		failed.key(): {err: errors.New("x"), next: now.Add(30 * time.Second)},
		// Served from the disk cache: the registry is tried again.
		cached.key(): {tpl: built, stale: true, next: now.Add(2 * time.Minute)},
		pin.key():    {err: errors.New("x"), next: now.Add(time.Minute)},
	}
	// A bad ref has no entry. The earliest is neither first nor last, so only
	// a minimum finds it.
	assert.WithinDuration(t, now.Add(30*time.Second), nextWake([]reference{cached, failed, loaded, bad, pin}, current, nil), 0, "want the failed tag's retry")
	assert.WithinDuration(t, now.Add(2*time.Minute), nextWake([]reference{loaded, cached}, current, nil), 0, "want the cached build's retry")
	got := nextWake([]reference{loaded}, current, nil)
	assert.True(t, got.IsZero(), "only a loaded build: next = %v, want none", got)
	// A version loaded only on request waits for the request, even failed.
	lazy := failed
	lazy.lazy = true
	got = nextWake([]reference{lazy}, current, nil)
	assert.True(t, got.IsZero(), "an unrequested version: next = %v, want none", got)
	assert.WithinDuration(t, now.Add(30*time.Second), nextWake([]reference{lazy}, current, map[string]bool{lazy.key(): true}), 0, "a requested version's retry")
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
	assert.Equal(t, []*templates.Template{v1, py}, p.view, "want the previous go-service and python-service once")
	if assert.Len(t, p.errs, 1) {
		assert.EqualError(t, p.errs[0], "bad ref")
	}
	assert.Same(t, v1, previous["go-service"], "view changed its input")
	assert.Len(t, previous, 1, "view changed its input")

	// The new ref loads: it is served, and becomes the template's build.
	current[promoted.key()] = &entry{tpl: v2}
	p = view([]reference{promoted}, current, p.previous)
	assert.Equal(t, []*templates.Template{v2}, p.view, "after loading")
	assert.Same(t, v2, p.previous["go-service"], "after loading")

	// A failed promotion is reported, and forgets the previous build, so
	// moving the ref again can't bring it back.
	failed := ref(t, "r.example/go-service:3.0.0")
	current[failed.key()] = &entry{err: errors.New("no such tag")}
	p = view([]reference{failed}, current, p.previous)
	assert.Empty(t, p.view, "failed promotion")
	if assert.Len(t, p.errs, 1, "failed promotion") {
		assert.EqualError(t, p.errs[0], "no such tag", "failed promotion")
	}
	assert.NotContains(t, p.previous, "go-service", "a failed promotion kept the previous build")

	// A template with no previous build and an unloaded ref says it is
	// still loading.
	p = view([]reference{ref(t, "r.example/go-service:1.0.0")}, map[string]*entry{}, nil)
	assert.Empty(t, p.view, "first load")
	if assert.Len(t, p.errs, 1, "first load") {
		assert.ErrorContains(t, p.errs[0], "still loading", "first load")
	}

	// No previous builds at all: the first publish still records what it serves.
	p = view([]reference{pyTag}, current, nil)
	assert.Same(t, py, p.previous["python-service"], "from nil previous")
}

// A template listing several versions: only the default keeps a previous
// build while it loads, and defaults says which build a bare name gets.
// A version loaded only on request is listed as unloaded until it loads,
// not as loading; one that failed is reported as failed.
func TestViewListsUnloadedVersions(t *testing.T) {
	def, lazy, failed := ref(t, "r.example/svc:1.0.0"), ref(t, "r.example/svc:2.0.0"), ref(t, "r.example/svc:3.0.0")
	lazy.def, lazy.lazy, lazy.version = false, true, "2.0.0"
	failed.def, failed.lazy, failed.version = false, true, "3.0.0"
	boom := errors.New("boom")
	current := map[string]*entry{
		def.key():    {tpl: tpl("svc", "1.0.0", "sha256:one")},
		failed.key(): {err: boom},
	}
	p := view([]reference{def, lazy, failed}, current, nil)
	assert.Equal(t, []templates.Unloaded{{Name: "svc", Version: "2.0.0"}}, p.unloaded)
	assert.Len(t, p.view, 1)
	assert.Equal(t, []error{boom}, p.errs, "only the failed version is an error")
	assert.Equal(t, map[string]error{failed.key(): boom}, p.lazyErrs, "only the failed version loaded on request")

	current[lazy.key()] = &entry{tpl: tpl("svc", "2.0.0", "sha256:two")}
	p = view([]reference{def, lazy, failed}, current, nil)
	assert.Empty(t, p.unloaded, "once loaded")
	assert.Len(t, p.view, 2, "once loaded")

	// A version loaded at start that failed isn't one loaded on request.
	current[def.key()] = &entry{err: boom}
	p = view([]reference{def, lazy}, current, nil)
	assert.Empty(t, p.lazyErrs, "failed default")
}

func TestViewVersions(t *testing.T) {
	v1, v2 := tpl("svc", "1.0.0", "sha256:one"), tpl("svc", "2.0.0", "sha256:two")
	old, cur := ref(t, "r.example/svc:1.0.0"), ref(t, "r.example/svc:2.0.0")
	old.def = false
	current := map[string]*entry{old.key(): {tpl: v1}, cur.key(): {tpl: v2}}
	p := view([]reference{old, cur}, current, nil)
	assert.Equal(t, []*templates.Template{v2, v1}, p.view, "want both versions")
	assert.Same(t, v2, p.defaults["svc"], "want 2.0.0 the default")
	// A new non-default version that hasn't loaded is reported loading, and
	// doesn't take the default's previous build.
	extra := ref(t, "r.example/svc:3.0.0")
	extra.def = false
	p = view([]reference{old, cur, extra}, current, p.previous)
	assert.Len(t, p.view, 2, "unloaded extra version")
	if assert.Len(t, p.errs, 1, "unloaded extra version") {
		assert.ErrorContains(t, p.errs[0], "3.0.0: still loading", "unloaded extra version")
	}
	assert.Same(t, v2, p.defaults["svc"], "unloaded extra version")
	// The default moves to a version not loaded yet: the previous default
	// is still what a bare name gets.
	next := ref(t, "r.example/svc:4.0.0")
	cur.def = false
	p = view([]reference{old, cur, next}, current, p.previous)
	assert.Same(t, v2, p.defaults["svc"], "default moving to an unloaded version: want the previous 2.0.0")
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
	assert.Equal(t, []digest.Digest{"sha256:old", "sha256:middle"}, evictions(builds, current, 2))
	assert.Nil(t, evictions(builds, current, 4), "within the limit")
	// Builds in use are never dropped, even over the limit.
	assert.Nil(t, evictions(map[digest.Digest]*build{"sha256:cur": builds["sha256:cur"]}, current, 0), "only an in-use build")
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
		err := followedTag(c.tag, c.version, "pin it")
		if c.ok {
			assert.NoError(t, err, "followedTag(%q, %q)", c.tag, c.version)
		} else {
			// Every refusal carries the caller's advice on pinning.
			assert.ErrorContains(t, err, "pin it", "followedTag(%q, %q)", c.tag, c.version)
		}
	}
}
