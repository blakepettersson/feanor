package delivery

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blakepettersson/feanor/internal/bundle"
	"github.com/blakepettersson/feanor/internal/gitprovider"
	"github.com/blakepettersson/feanor/internal/templates"
)

var t0 = time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)

func sampleFiles() []templates.File {
	return []templates.File{
		{Path: "README.md", Content: []byte("# ledger\n")},
		{Path: "scripts/run.sh", Content: []byte("#!/bin/sh\necho hi\n"), Executable: true},
		{Path: ".gitignore", Content: []byte("scripts/\n")},
	}
}

// server is a client provider and its download handler, as feanor serve
// wires them, with a clock the test moves.
type server struct {
	t       *testing.T
	store   *MemoryStore
	client  Client
	srv     *httptest.Server
	mu      sync.Mutex
	now     time.Time
	files   func() ([]templates.File, error)
	audited []map[string]any
	// registered lists who each completed download registered a project for.
	registered []string
	register   error // returned by Register when set
	// finished is signalled after each download's audit, for settled.
	finished chan struct{}
}

func newServer(t *testing.T) *server {
	t.Helper()
	s := &server{t: t, store: NewMemoryStore(), now: t0, finished: make(chan struct{}, 1), files: func() ([]templates.File, error) { return sampleFiles(), nil }}
	clock := func() time.Time { s.mu.Lock(); defer s.mu.Unlock(); return s.now }
	h := Handler{
		Store: s.store,
		Prepare: func(_ context.Context, _, createdBy string) (Prepared, error) {
			s.mu.Lock()
			filesFn := s.files
			s.mu.Unlock()
			files, err := filesFn()
			return Prepared{Files: files, Register: func(context.Context) error {
				s.mu.Lock()
				defer s.mu.Unlock()
				s.registered = append(s.registered, createdBy)
				return s.register
			}}, err
		},
		Audit: func(_ context.Context, _, _ string, d map[string]any) {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.audited = append(s.audited, d)
			select {
			case s.finished <- struct{}{}:
			default: // a signal is already pending; settled recounts
			}
		},
		Now: clock,
		Log: slog.New(slog.DiscardHandler),
	}
	mux := http.NewServeMux()
	mux.Handle("GET /deliveries/{handle}", h)
	s.srv = httptest.NewServer(mux)
	t.Cleanup(s.srv.Close)
	s.client = Client{Store: s.store, PublicURL: s.srv.URL + "/", TTL: time.Hour, MaxUnexpired: 3, Now: clock}
	return s
}

func (s *server) advance(d time.Duration) { s.mu.Lock(); s.now = s.now.Add(d); s.mu.Unlock() }

func (s *server) setFiles(f func() ([]templates.File, error)) {
	s.mu.Lock()
	s.files = f
	s.mu.Unlock()
}

func (s *server) setRegister(err error) { s.mu.Lock(); s.register = err; s.mu.Unlock() }

// settled waits until n downloads have finished on the server side and
// returns what they audited and registered. The handler marks the link
// used, registers and audits after the response is sent, so a test that
// has read the response must wait for that before looking.
func (s *server) settled(n int) ([]map[string]any, []string) {
	s.t.Helper()
	// Only a hang ends here: each finished download signals.
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
	for {
		s.mu.Lock()
		audited, registered := slices.Clone(s.audited), slices.Clone(s.registered)
		s.mu.Unlock()
		if len(audited) >= n {
			return audited, registered
		}
		select {
		case <-s.finished:
		case <-timeout.C:
			s.t.Fatalf("%d downloads finished, want %d", len(audited), n)
		}
	}
}

func (s *server) create(dir, preview string) *gitprovider.Download {
	s.t.Helper()
	repo, err := s.client.CreateRepository(s.t.Context(), templates.RepoSpec{Name: "ledger"}, sampleFiles(), gitprovider.Options{Directory: dir, Preview: preview, CreatedBy: "dev"})
	require.NoError(s.t, err)
	require.NotNil(s.t, repo.Download, "repo = %+v", repo)
	require.Empty(s.t, repo.URL, "repo = %+v", repo)
	return repo.Download
}

func get(t *testing.T, url string) (int, string) {
	t.Helper()
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, url, http.NoBody)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func TestDownloadOnce(t *testing.T) {
	s := newServer(t)
	d := s.create("/code", "pv3_a")
	want, _ := bundle.Build(sampleFiles())
	require.Equal(t, want.Digest, d.Digest, "download = %+v", d)
	require.True(t, d.ExpiresAt.Equal(t0.Add(time.Hour)), "download = %+v", d)
	require.True(t, strings.HasPrefix(d.URL, s.srv.URL+"/deliveries/"), "download = %+v", d)
	code, body := get(t, d.URL)
	require.Equal(t, http.StatusOK, code, "first download")
	require.Equal(t, string(want.Bytes), body, "first download")
	audited, registered := s.settled(1)
	code, body = get(t, d.URL)
	assert.Equal(t, http.StatusGone, code, "second download")
	assert.Contains(t, body, "already used", "second download")
	if assert.Len(t, audited, 1) {
		assert.Equal(t, true, audited[0]["completed"], "audit = %v", audited)
	}
	// The completed download registered the project, for who made the link.
	assert.Equal(t, []string{"dev"}, registered)
}

func TestRegisterFailureStillDelivers(t *testing.T) {
	s := newServer(t)
	s.setRegister(errors.New("name taken while it was downloading"))
	d := s.create("/code", "pv3_reg")
	// The caller gets the project; the failure is in the audit log.
	code, _ := get(t, d.URL)
	require.Equal(t, http.StatusOK, code, "download")
	audited, _ := s.settled(1)
	if assert.Len(t, audited, 1) {
		assert.Equal(t, "name taken while it was downloading", audited[0]["register_error"])
	}
}

func TestHeadDoesNotUseTheLink(t *testing.T) {
	s := newServer(t)
	d := s.create("/code", "pv3_head")
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodHead, d.URL, http.NoBody)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusMethodNotAllowed, resp.StatusCode, "HEAD")
	assert.Equal(t, http.MethodGet, resp.Header.Get("Allow"), "HEAD: Allow")
	code, _ := get(t, d.URL)
	assert.Equal(t, http.StatusOK, code, "GET after HEAD")
}

func TestDownloadRefusals(t *testing.T) {
	s := newServer(t)
	expired := s.create("/code", "pv3_expired")
	s.advance(time.Hour)
	code, body := get(t, expired.URL)
	assert.Equal(t, http.StatusGone, code, "expired")
	assert.Contains(t, body, "expired")

	code, _ = get(t, s.srv.URL+"/deliveries/short")
	assert.Equal(t, http.StatusNotFound, code, "malformed handle")
	code, _ = get(t, s.srv.URL+"/deliveries/"+newHandle())
	assert.Equal(t, http.StatusNotFound, code, "unknown handle")

	// Two creates of one preview (two people can share a preview ID) get a
	// link each; neither cancels the other.
	first := s.create("/code", "pv3_same")
	second := s.create("/code", "pv3_same")
	code, _ = get(t, first.URL)
	assert.Equal(t, http.StatusOK, code, "the first of two links")

	// The template's files changed since create: the digest no longer matches.
	s.setFiles(func() ([]templates.File, error) {
		f := sampleFiles()
		f[0].Content = []byte("# changed\n")
		return f, nil
	})
	code, body = get(t, second.URL)
	assert.Equal(t, http.StatusConflict, code, "changed files")
	assert.Contains(t, body, "no longer matches", "changed files")
	s.setFiles(func() ([]templates.File, error) { return nil, context.DeadlineExceeded })
	code, body = get(t, second.URL)
	assert.Equal(t, http.StatusServiceUnavailable, code, "render timed out")
	assert.Contains(t, body, "run the command again", "render timed out")
	s.setFiles(func() ([]templates.File, error) {
		return nil, fmt.Errorf("%w: the previewed build is no longer available", ErrStale)
	})
	code, body = get(t, second.URL)
	assert.Equal(t, http.StatusConflict, code, "stale preview")
	assert.Contains(t, body, "no longer available", "stale preview")
	assert.Contains(t, body, "preview it again", "stale preview")
	// Anything else may pass (the catalog briefly down): run it again.
	s.setFiles(func() ([]templates.File, error) { return nil, errors.New("catalog: connection reset") })
	code, body = get(t, second.URL)
	assert.Equal(t, http.StatusServiceUnavailable, code, "transient error")
	assert.Contains(t, body, "run the command again", "transient error")
	assert.NotContains(t, body, "connection reset", "transient error")
	// A failed download doesn't use the link up, or register anything.
	_, before := s.settled(1) // the first of the two links, above
	s.setFiles(func() ([]templates.File, error) { return sampleFiles(), nil })
	code, _ = get(t, second.URL)
	assert.Equal(t, http.StatusOK, code, "retry after failures")
	_, after := s.settled(2)
	assert.Len(t, after, len(before)+1, "registered more than once for one completed download")
}

func TestCap(t *testing.T) {
	s := newServer(t)
	var first *gitprovider.Download
	for _, p := range []string{"pv3_1", "pv3_2", "pv3_3"} {
		if d := s.create("/code", p); first == nil {
			first = d
		}
	}
	// A downloaded link still counts until it expires, so creating and
	// downloading in a loop can't grow the store past the cap.
	code, _ := get(t, first.URL)
	require.Equal(t, http.StatusOK, code, "download")
	_, err := s.client.CreateRepository(t.Context(), templates.RepoSpec{Name: "ledger"}, sampleFiles(), gitprovider.Options{Directory: "/code", Preview: "pv3_4"})
	require.ErrorIs(t, err, ErrTooManyDeliveries, "over the cap")
	// Expired links don't count.
	s.advance(time.Hour)
	_, err = s.client.CreateRepository(t.Context(), templates.RepoSpec{Name: "ledger"}, sampleFiles(), gitprovider.Options{Directory: "/code", Preview: "pv3_4"})
	assert.NoError(t, err, "after expiry")
}

func TestPlan(t *testing.T) {
	c := Client{Store: NewMemoryStore(), PublicURL: "https://feanor.example", TTL: time.Hour, MaxUnexpired: 1}
	spec := templates.RepoSpec{Name: "ledger", Teams: []templates.TeamAccess{{Name: "payments", Permission: "maintain"}}}
	d, err := c.Plan(t.Context(), spec, sampleFiles(), gitprovider.Options{Directory: "~/code/"})
	want, _ := bundle.Build(sampleFiles())
	require.NoError(t, err)
	assert.Equal(t, "~/code/ledger on your machine", d.Location)
	assert.Equal(t, want.Digest, d.ArchiveDigest)
	assert.Len(t, d.Warnings, 1)
	for _, dir := range []string{"", "code", "./code", "C:\\code", "/code\n/x", "~user/code"} {
		_, err := c.Plan(t.Context(), spec, sampleFiles(), gitprovider.Options{Directory: dir})
		require.ErrorIs(t, err, ErrBadDirectory, "directory %q", dir)
	}
	_, err = c.Plan(t.Context(), spec, []templates.File{{Path: "../x"}}, gitprovider.Options{Directory: "/code"})
	assert.ErrorIs(t, err, bundle.ErrInvalid, "unbundlable files")
}

// runCommand runs a download's one-liner with sh, as the caller's agent
// would, with HOME and git's identity pointed at the test.
func runCommand(t *testing.T, home, command string, withIdentity bool) (string, error) {
	t.Helper()
	for _, tool := range []string{"sh", "curl", "tar", "git"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s on this machine", tool)
		}
	}
	cmd := exec.CommandContext(t.Context(), "sh", "-c", command)
	cmd.Dir = t.TempDir()
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
	if withIdentity {
		cmd.Env = append(cmd.Env, "GIT_AUTHOR_NAME=Dev", "GIT_AUTHOR_EMAIL=dev@example.com", "GIT_COMMITTER_NAME=Dev", "GIT_COMMITTER_EMAIL=dev@example.com")
	} else {
		// Without this, git may make up an identity from the host name.
		cmd.Env = append(cmd.Env, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=user.useConfigOnly", "GIT_CONFIG_VALUE_0=true")
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestCommandUnpacksAndCommits(t *testing.T) {
	s := newServer(t)
	home := t.TempDir()
	d := s.create("~/code/new", "pv3_cmd")
	out, err := runCommand(t, home, d.Command, true)
	require.NoError(t, err, "command\n%s", out)
	project := filepath.Join(home, "code", "new", "ledger")
	assert.Contains(t, out, "Created "+project, "output")
	for _, f := range sampleFiles() {
		got, err := os.ReadFile(filepath.Join(project, filepath.FromSlash(f.Path)))
		require.NoError(t, err, f.Path)
		assert.Equal(t, f.Content, got, f.Path)
	}
	fi, err := os.Stat(filepath.Join(project, "scripts", "run.sh"))
	if assert.NoError(t, err, "run.sh") {
		assert.NotZero(t, fi.Mode()&0o100, "run.sh not executable")
	}
	// Every file is committed, even one the template's .gitignore skips.
	ls, err := exec.CommandContext(t.Context(), "git", "-C", project, "ls-files").Output()
	require.NoError(t, err, "committed files")
	assert.Contains(t, string(ls), "scripts/run.sh", "committed files")
	assert.Contains(t, string(ls), "README.md", "committed files")

	// The same directory again: mkdir stops it, and nothing is overwritten.
	again := s.create("~/code/new", "pv3_cmd_again")
	out, err = runCommand(t, home, again.Command, true)
	assert.Error(t, err, "an existing project wasn't refused:\n%s", out)
}

func TestCommandQuotesHostileDirectories(t *testing.T) {
	for _, dir := range []string{
		`/tmp/x'; touch PWNED; '`,
		`/tmp/$(touch PWNED)`,
		"/tmp/`touch PWNED`",
		`/tmp/a b; touch PWNED`,
		`/tmp/"quoted" & touch PWNED`,
		`~/it's $HOME`,
	} {
		t.Run(dir, func(t *testing.T) {
			s := newServer(t)
			home := t.TempDir()
			base := t.TempDir()
			// Re-root absolute directories under a temp dir so the test
			// writes nowhere else; ~ already goes to home.
			target := dir
			if strings.HasPrefix(dir, "/tmp/") {
				target = base + dir[len("/tmp"):]
			}
			d := s.create(target, "pv3_"+dir)
			out, err := runCommand(t, home, d.Command, true)
			require.NoError(t, err, "command\n%s", out)
			literal := target
			if strings.HasPrefix(target, "~/") {
				literal = filepath.Join(home, target[2:])
			}
			_, err = os.Stat(filepath.Join(literal, "ledger", "README.md"))
			require.NoError(t, err, "project not at the literal path %q\n%s", literal, out)
			for _, d := range []string{home, base, filepath.Dir(literal)} {
				_, err := os.Stat(filepath.Join(d, "PWNED"))
				assert.ErrorIs(t, err, fs.ErrNotExist, "the directory ran a command")
			}
		})
	}
}

func TestCommandRefusesAWrongDigest(t *testing.T) {
	s := newServer(t)
	home := t.TempDir()
	d := s.create("~/code", "pv3_digest")
	bad := Command(d.URL, "sha256:"+strings.Repeat("0", 64), "~/code", "ledger")
	out, err := runCommand(t, home, bad, true)
	require.Error(t, err, "a wrong digest wasn't refused:\n%s", out)
	_, err = os.Stat(filepath.Join(home, "code", "ledger"))
	assert.ErrorIs(t, err, fs.ErrNotExist, "the project directory was made before the digest check")
}

func TestCommandWithoutGitIdentity(t *testing.T) {
	s := newServer(t)
	home := t.TempDir()
	d := s.create("~/code", "pv3_noid")
	out, err := runCommand(t, home, d.Command, false)
	require.Error(t, err, "committed without an identity:\n%s", out)
	_, err = os.Stat(filepath.Join(home, "code", "ledger", "README.md"))
	assert.NoError(t, err, "files should be in place when the commit fails")
}

func TestMemoryStore(t *testing.T) {
	ctx := t.Context()
	s := NewMemoryStore()
	put := func(h, preview string, expires time.Time) {
		require.NoError(t, s.PutDelivery(ctx, Delivery{HandleHash: h, PreviewID: preview, CreatedAt: t0, ExpiresAt: expires}))
	}
	put("a", "p1", t0.Add(time.Hour))
	put("b", "p2", t0.Add(time.Hour))
	put("c", "p1", t0.Add(time.Hour)) // the same preview: a second link, a kept
	_, err := s.GetDelivery(ctx, "a")
	require.NoError(t, err, "a")
	n, _ := s.CountUnexpired(ctx, t0)
	assert.Equal(t, 3, n, "unexpired")
	require.NoError(t, s.MarkUsed(ctx, "b", t0.Add(time.Minute), time.Time{}))
	require.NoError(t, s.MarkUsed(ctx, "b", t0.Add(2*time.Minute), time.Time{}))
	d, _ := s.GetDelivery(ctx, "b")
	assert.True(t, d.UsedAt.Equal(t0.Add(time.Minute)), "used at %v, want the first time", d.UsedAt)
	// A used link still counts until it expires: it is still stored.
	n, _ = s.CountUnexpired(ctx, t0)
	assert.Equal(t, 3, n, "unexpired after use")
	err = s.MarkUsed(ctx, "zzz", t0, time.Time{})
	require.ErrorIs(t, err, ErrNotFound, "unknown")

	// Storing a link drops the expired ones, used or not, and keeps the rest.
	put("d", "p3", t0.Add(3*time.Hour))
	require.NoError(t, s.PutDelivery(ctx, Delivery{HandleHash: "e", PreviewID: "p4", CreatedAt: t0.Add(time.Hour), ExpiresAt: t0.Add(2 * time.Hour)}))
	for h, want := range map[string]bool{"a": false, "b": false, "c": false, "d": true, "e": true} {
		_, err := s.GetDelivery(ctx, h)
		if want {
			assert.NoError(t, err, "%s: want kept", h)
		} else {
			assert.Error(t, err, "%s: want dropped", h)
		}
	}
}

func TestClaim(t *testing.T) {
	d := Delivery{ExpiresAt: t0.Add(time.Hour)}
	used, held, tried := d, d, d
	used.UsedAt = t0
	held.ClaimedUntil = t0.Add(time.Minute)
	tried.Attempts = MaxAttempts
	for _, tc := range []struct {
		name string
		d    Delivery
		now  time.Time
		want error
	}{
		{"fresh", d, t0, nil},
		{"used", used, t0, ErrUsed},
		{"expired", d, t0.Add(time.Hour), ErrExpired},
		{"held", held, t0, ErrBusy},
		{"held, but the holder's time passed (its replica died)", held, t0.Add(time.Minute), nil},
		{"tried too often", tried, t0, ErrExhausted},
	} {
		got := Claim(tc.d, tc.now)
		if tc.want == nil {
			assert.NoError(t, got, tc.name)
		} else {
			assert.ErrorIs(t, got, tc.want, tc.name)
		}
	}
}

// Two downloads of one link at once: one sends it, the other is told it is
// in progress, and the project is registered once.
func TestConcurrentDownloadsSendOnce(t *testing.T) {
	s := newServer(t)
	link := s.create("/code", "pv3_race")
	// The first render waits for the second request; any later render
	// (which the hold should prevent) doesn't, so a regression fails rather
	// than hangs.
	release, started := make(chan struct{}), make(chan struct{})
	// Registered after newServer's, so it runs first: a test that stops
	// early still lets the first render finish, and the server close.
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	var renders sync.Mutex
	n := 0
	s.setFiles(func() ([]templates.File, error) {
		renders.Lock()
		n++
		first := n == 1
		renders.Unlock()
		if first {
			close(started)
			<-release
		}
		return sampleFiles(), nil
	})
	// Not get: its t.Fatal would end this goroutine and leave the test
	// waiting.
	first := make(chan int, 1)
	go func() {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, link.URL, http.NoBody)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			first <- 0
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		first <- resp.StatusCode
	}()
	select {
	case <-started:
	case code := <-first:
		t.Fatalf("the first finished before rendering: %d", code)
	}
	code, body := get(t, link.URL)
	assert.Equal(t, http.StatusConflict, code, "the second, while the first renders")
	assert.Contains(t, body, "being downloaded", "the second, while the first renders")
	unblock()
	assert.Equal(t, http.StatusOK, <-first, "the first")
	_, registered := s.settled(1)
	assert.Len(t, registered, 1, "want registered once")
	code, body = get(t, link.URL)
	assert.Equal(t, http.StatusGone, code, "after")
	assert.Contains(t, body, "already used", "after")
}

// A download that fails gives the link back at once, and a link is tried at
// most MaxAttempts times.
func TestFailedDownloadsReleaseUntilExhausted(t *testing.T) {
	s := newServer(t)
	link := s.create("/code", "pv3_flaky")
	s.setFiles(func() ([]templates.File, error) { return nil, errors.New("catalog: connection reset") })
	for i := range MaxAttempts - 1 {
		code, _ := get(t, link.URL)
		require.Equal(t, http.StatusServiceUnavailable, code, "attempt %d", i+1)
	}
	s.setFiles(func() ([]templates.File, error) { return sampleFiles(), nil })
	code, _ := get(t, link.URL)
	assert.Equal(t, http.StatusOK, code, "the last attempt, after failures released the link")

	other := s.create("/code", "pv3_broken")
	s.setFiles(func() ([]templates.File, error) { return nil, errors.New("catalog: connection reset") })
	for range MaxAttempts {
		get(t, other.URL)
	}
	code, body := get(t, other.URL)
	assert.Equal(t, http.StatusGone, code, "past MaxAttempts")
	assert.Contains(t, body, "tried", "past MaxAttempts")
}

// markFails is a store whose MarkUsed fails, as a database timing out would.
type markFails struct{ *MemoryStore }

func (markFails) MarkUsed(context.Context, string, time.Time, time.Time) error {
	return errors.New("catalog: timeout")
}

// A download that completed spends its link even if marking it fails: the
// hold isn't released, so a retry can't send it again.
func TestCompletedSendKeepsTheHold(t *testing.T) {
	store := markFails{NewMemoryStore()}
	clock := func() time.Time { return t0 }
	h := Handler{
		Store: store,
		Prepare: func(context.Context, string, string) (Prepared, error) {
			return Prepared{Files: sampleFiles(), Register: func(context.Context) error { return nil }}, nil
		},
		Audit: func(context.Context, string, string, map[string]any) {},
		Now:   clock,
		Log:   slog.New(slog.DiscardHandler),
	}
	mux := http.NewServeMux()
	mux.Handle("GET /deliveries/{handle}", h)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c := Client{Store: store, PublicURL: srv.URL + "/", TTL: time.Hour, MaxUnexpired: 3, Now: clock}
	repo, err := c.CreateRepository(t.Context(), templates.RepoSpec{Name: "ledger"}, sampleFiles(), gitprovider.Options{Directory: "/code", Preview: "pv3_x", CreatedBy: "dev"})
	require.NoError(t, err)
	code, _ := get(t, repo.Download.URL)
	require.Equal(t, http.StatusOK, code, "download")
	code, body := get(t, repo.Download.URL)
	assert.Equal(t, http.StatusConflict, code, "again, after marking failed: %q", body)
}
