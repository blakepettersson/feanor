package delivery

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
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
}

func newServer(t *testing.T) *server {
	t.Helper()
	s := &server{t: t, store: NewMemoryStore(), now: t0, files: func() ([]templates.File, error) { return sampleFiles(), nil }}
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
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.mu.Lock()
		audited, registered := slices.Clone(s.audited), slices.Clone(s.registered)
		s.mu.Unlock()
		if len(audited) >= n {
			return audited, registered
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("%d downloads finished, want %d", len(audited), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (s *server) create(dir, preview string) *gitprovider.Download {
	s.t.Helper()
	repo, err := s.client.CreateRepository(s.t.Context(), templates.RepoSpec{Name: "ledger"}, sampleFiles(), gitprovider.Options{Directory: dir, Preview: preview, CreatedBy: "dev"})
	if err != nil {
		s.t.Fatal(err)
	}
	if repo.Download == nil || repo.URL != "" {
		s.t.Fatalf("repo = %+v", repo)
	}
	return repo.Download
}

func get(t *testing.T, url string) (int, string) {
	t.Helper()
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, url, http.NoBody)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func TestDownloadOnce(t *testing.T) {
	s := newServer(t)
	d := s.create("/code", "pv2_a")
	want, _ := bundle.Build(sampleFiles())
	if d.Digest != want.Digest || !d.ExpiresAt.Equal(t0.Add(time.Hour)) || !strings.HasPrefix(d.URL, s.srv.URL+"/deliveries/") {
		t.Fatalf("download = %+v", d)
	}
	code, body := get(t, d.URL)
	if code != http.StatusOK || body != string(want.Bytes) {
		t.Fatalf("first download: %d, %d bytes", code, len(body))
	}
	audited, registered := s.settled(1)
	if code, body := get(t, d.URL); code != http.StatusGone || !strings.Contains(body, "already used") {
		t.Errorf("second download: %d %q", code, body)
	}
	if len(audited) != 1 || audited[0]["completed"] != true {
		t.Errorf("audit = %v", audited)
	}
	// The completed download registered the project, for who made the link.
	if len(registered) != 1 || registered[0] != "dev" {
		t.Errorf("registered = %v", registered)
	}
}

func TestRegisterFailureStillDelivers(t *testing.T) {
	s := newServer(t)
	s.setRegister(errors.New("name taken while it was downloading"))
	d := s.create("/code", "pv2_reg")
	// The caller gets the project; the failure is in the audit log.
	if code, _ := get(t, d.URL); code != http.StatusOK {
		t.Fatalf("download: %d", code)
	}
	if audited, _ := s.settled(1); len(audited) != 1 || audited[0]["register_error"] != "name taken while it was downloading" {
		t.Errorf("audit = %v", audited)
	}
}

func TestHeadDoesNotUseTheLink(t *testing.T) {
	s := newServer(t)
	d := s.create("/code", "pv2_head")
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodHead, d.URL, http.NoBody)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed || resp.Header.Get("Allow") != http.MethodGet {
		t.Errorf("HEAD: %d, Allow %q", resp.StatusCode, resp.Header.Get("Allow"))
	}
	if code, _ := get(t, d.URL); code != http.StatusOK {
		t.Errorf("GET after HEAD: %d", code)
	}
}

func TestDownloadRefusals(t *testing.T) {
	s := newServer(t)
	expired := s.create("/code", "pv2_expired")
	s.advance(time.Hour)
	if code, body := get(t, expired.URL); code != http.StatusGone || !strings.Contains(body, "expired") {
		t.Errorf("expired: %d %q", code, body)
	}

	if code, _ := get(t, s.srv.URL+"/deliveries/short"); code != http.StatusNotFound {
		t.Errorf("malformed handle: %d", code)
	}
	if code, _ := get(t, s.srv.URL+"/deliveries/"+newHandle()); code != http.StatusNotFound {
		t.Errorf("unknown handle: %d", code)
	}

	// Two creates of one preview (two people can share a preview ID) get a
	// link each; neither cancels the other.
	first := s.create("/code", "pv2_same")
	second := s.create("/code", "pv2_same")
	if code, _ := get(t, first.URL); code != http.StatusOK {
		t.Errorf("the first of two links: %d", code)
	}

	// The template's files changed since create: the digest no longer matches.
	s.setFiles(func() ([]templates.File, error) {
		f := sampleFiles()
		f[0].Content = []byte("# changed\n")
		return f, nil
	})
	if code, body := get(t, second.URL); code != http.StatusConflict || !strings.Contains(body, "no longer matches") {
		t.Errorf("changed files: %d %q", code, body)
	}
	s.setFiles(func() ([]templates.File, error) { return nil, context.DeadlineExceeded })
	if code, body := get(t, second.URL); code != http.StatusServiceUnavailable || !strings.Contains(body, "run the command again") {
		t.Errorf("render timed out: %d %q", code, body)
	}
	s.setFiles(func() ([]templates.File, error) {
		return nil, fmt.Errorf("%w: the previewed build is no longer available", ErrStale)
	})
	if code, body := get(t, second.URL); code != http.StatusConflict || !strings.Contains(body, "no longer available") || !strings.Contains(body, "preview it again") {
		t.Errorf("stale preview: %d %q", code, body)
	}
	// Anything else may pass (the catalog briefly down): run it again.
	s.setFiles(func() ([]templates.File, error) { return nil, errors.New("catalog: connection reset") })
	if code, body := get(t, second.URL); code != http.StatusServiceUnavailable || !strings.Contains(body, "run the command again") || strings.Contains(body, "connection reset") {
		t.Errorf("transient error: %d %q", code, body)
	}
	// A failed download doesn't use the link up, or register anything.
	_, before := s.settled(1) // the first of the two links, above
	s.setFiles(func() ([]templates.File, error) { return sampleFiles(), nil })
	if code, _ := get(t, second.URL); code != http.StatusOK {
		t.Errorf("retry after failures: %d", code)
	}
	if _, after := s.settled(2); len(after) != len(before)+1 {
		t.Errorf("registered %d times for one completed download", len(after)-len(before))
	}
}

func TestCap(t *testing.T) {
	s := newServer(t)
	var first *gitprovider.Download
	for _, p := range []string{"pv2_1", "pv2_2", "pv2_3"} {
		if d := s.create("/code", p); first == nil {
			first = d
		}
	}
	// A downloaded link still counts until it expires, so creating and
	// downloading in a loop can't grow the store past the cap.
	if code, _ := get(t, first.URL); code != http.StatusOK {
		t.Fatalf("download: %d", code)
	}
	_, err := s.client.CreateRepository(t.Context(), templates.RepoSpec{Name: "ledger"}, sampleFiles(), gitprovider.Options{Directory: "/code", Preview: "pv2_4"})
	if !errors.Is(err, ErrTooManyDeliveries) {
		t.Fatalf("over the cap: %v", err)
	}
	// Expired links don't count.
	s.advance(time.Hour)
	if _, err := s.client.CreateRepository(t.Context(), templates.RepoSpec{Name: "ledger"}, sampleFiles(), gitprovider.Options{Directory: "/code", Preview: "pv2_4"}); err != nil {
		t.Errorf("after expiry: %v", err)
	}
}

func TestPlan(t *testing.T) {
	c := Client{Store: NewMemoryStore(), PublicURL: "https://feanor.example", TTL: time.Hour, MaxUnexpired: 1}
	spec := templates.RepoSpec{Name: "ledger", Teams: []templates.TeamAccess{{Name: "payments", Permission: "maintain"}}}
	d, err := c.Plan(t.Context(), spec, sampleFiles(), gitprovider.Options{Directory: "~/code/"})
	want, _ := bundle.Build(sampleFiles())
	if err != nil || d.Location != "~/code/ledger on your machine" || d.ArchiveDigest != want.Digest || len(d.Warnings) != 1 {
		t.Errorf("plan = %+v, %v", d, err)
	}
	for _, dir := range []string{"", "code", "./code", "C:\\code", "/code\n/x", "~user/code"} {
		if _, err := c.Plan(t.Context(), spec, sampleFiles(), gitprovider.Options{Directory: dir}); !errors.Is(err, ErrBadDirectory) {
			t.Errorf("directory %q: %v", dir, err)
		}
	}
	if _, err := c.Plan(t.Context(), spec, []templates.File{{Path: "../x"}}, gitprovider.Options{Directory: "/code"}); !errors.Is(err, bundle.ErrInvalid) {
		t.Errorf("unbundlable files: %v", err)
	}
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
	d := s.create("~/code/new", "pv2_cmd")
	out, err := runCommand(t, home, d.Command, true)
	if err != nil {
		t.Fatalf("command: %v\n%s", err, out)
	}
	project := filepath.Join(home, "code", "new", "ledger")
	if !strings.Contains(out, "Created "+project) {
		t.Errorf("output %q", out)
	}
	for _, f := range sampleFiles() {
		got, err := os.ReadFile(filepath.Join(project, filepath.FromSlash(f.Path)))
		if err != nil || !bytes.Equal(got, f.Content) {
			t.Errorf("%s: %q, %v", f.Path, got, err)
		}
	}
	if fi, err := os.Stat(filepath.Join(project, "scripts", "run.sh")); err != nil || fi.Mode()&0o100 == 0 {
		t.Errorf("run.sh not executable: %v", err)
	}
	// Every file is committed, even one the template's .gitignore skips.
	ls, err := exec.CommandContext(t.Context(), "git", "-C", project, "ls-files").Output()
	if err != nil || !strings.Contains(string(ls), "scripts/run.sh") || !strings.Contains(string(ls), "README.md") {
		t.Errorf("committed files: %q, %v", ls, err)
	}

	// The same directory again: mkdir stops it, and nothing is overwritten.
	again := s.create("~/code/new", "pv2_cmd_again")
	if out, err := runCommand(t, home, again.Command, true); err == nil {
		t.Errorf("an existing project wasn't refused:\n%s", out)
	}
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
			d := s.create(target, "pv2_"+dir)
			out, err := runCommand(t, home, d.Command, true)
			if err != nil {
				t.Fatalf("command: %v\n%s", err, out)
			}
			literal := target
			if strings.HasPrefix(target, "~/") {
				literal = filepath.Join(home, target[2:])
			}
			if _, err := os.Stat(filepath.Join(literal, "ledger", "README.md")); err != nil {
				t.Errorf("project not at the literal path %q: %v\n%s", literal, err, out)
			}
			for _, d := range []string{home, base, filepath.Dir(literal)} {
				if _, err := os.Stat(filepath.Join(d, "PWNED")); err == nil {
					t.Errorf("the directory ran a command")
				}
			}
		})
	}
}

func TestCommandRefusesAWrongDigest(t *testing.T) {
	s := newServer(t)
	home := t.TempDir()
	d := s.create("~/code", "pv2_digest")
	bad := Command(d.URL, "sha256:"+strings.Repeat("0", 64), "~/code", "ledger")
	if out, err := runCommand(t, home, bad, true); err == nil {
		t.Fatalf("a wrong digest wasn't refused:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(home, "code", "ledger")); err == nil {
		t.Error("the project directory was made before the digest check")
	}
}

func TestCommandWithoutGitIdentity(t *testing.T) {
	s := newServer(t)
	home := t.TempDir()
	d := s.create("~/code", "pv2_noid")
	out, err := runCommand(t, home, d.Command, false)
	if err == nil {
		t.Fatalf("committed without an identity:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(home, "code", "ledger", "README.md")); err != nil {
		t.Errorf("files should be in place when the commit fails: %v", err)
	}
}

func TestMemoryStore(t *testing.T) {
	ctx := t.Context()
	s := NewMemoryStore()
	put := func(h, preview string, expires time.Time) {
		if err := s.PutDelivery(ctx, Delivery{HandleHash: h, PreviewID: preview, CreatedAt: t0, ExpiresAt: expires}); err != nil {
			t.Fatal(err)
		}
	}
	put("a", "p1", t0.Add(time.Hour))
	put("b", "p2", t0.Add(time.Hour))
	put("c", "p1", t0.Add(time.Hour)) // the same preview: a second link, a kept
	if _, err := s.GetDelivery(ctx, "a"); err != nil {
		t.Errorf("a: %v", err)
	}
	if n, _ := s.CountUnexpired(ctx, t0); n != 3 {
		t.Errorf("unexpired = %d", n)
	}
	if err := s.MarkUsed(ctx, "b", t0.Add(time.Minute), time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkUsed(ctx, "b", t0.Add(2*time.Minute), time.Time{}); err != nil {
		t.Fatal(err)
	}
	if d, _ := s.GetDelivery(ctx, "b"); !d.UsedAt.Equal(t0.Add(time.Minute)) {
		t.Errorf("used at %v, want the first time", d.UsedAt)
	}
	// A used link still counts until it expires: it is still stored.
	if n, _ := s.CountUnexpired(ctx, t0); n != 3 {
		t.Errorf("unexpired after use = %d", n)
	}
	if err := s.MarkUsed(ctx, "zzz", t0, time.Time{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown: %v", err)
	}

	// Storing a link drops the expired ones, used or not, and keeps the rest.
	put("d", "p3", t0.Add(3*time.Hour))
	if err := s.PutDelivery(ctx, Delivery{HandleHash: "e", PreviewID: "p4", CreatedAt: t0.Add(time.Hour), ExpiresAt: t0.Add(2 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	for h, want := range map[string]bool{"a": false, "b": false, "c": false, "d": true, "e": true} {
		if _, err := s.GetDelivery(ctx, h); (err == nil) != want {
			t.Errorf("%s kept = %v, want %v", h, err == nil, want)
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
		if got := Claim(tc.d, tc.now); (tc.want == nil) != (got == nil) || !errors.Is(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Two downloads of one link at once: one sends it, the other is told it is
// in progress, and the project is registered once.
func TestConcurrentDownloadsSendOnce(t *testing.T) {
	s := newServer(t)
	link := s.create("/code", "pv2_race")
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
	if code, body := get(t, link.URL); code != http.StatusConflict || !strings.Contains(body, "being downloaded") {
		t.Errorf("the second, while the first renders: %d %q", code, body)
	}
	unblock()
	if code := <-first; code != http.StatusOK {
		t.Errorf("the first: %d", code)
	}
	if _, registered := s.settled(1); len(registered) != 1 {
		t.Errorf("registered %v, want once", registered)
	}
	if code, body := get(t, link.URL); code != http.StatusGone || !strings.Contains(body, "already used") {
		t.Errorf("after: %d %q", code, body)
	}
}

// A download that fails gives the link back at once, and a link is tried at
// most MaxAttempts times.
func TestFailedDownloadsReleaseUntilExhausted(t *testing.T) {
	s := newServer(t)
	link := s.create("/code", "pv2_flaky")
	s.setFiles(func() ([]templates.File, error) { return nil, errors.New("catalog: connection reset") })
	for i := range MaxAttempts - 1 {
		if code, _ := get(t, link.URL); code != http.StatusServiceUnavailable {
			t.Fatalf("attempt %d: %d", i+1, code)
		}
	}
	s.setFiles(func() ([]templates.File, error) { return sampleFiles(), nil })
	if code, _ := get(t, link.URL); code != http.StatusOK {
		t.Errorf("the last attempt, after failures released the link: %d", code)
	}

	other := s.create("/code", "pv2_broken")
	s.setFiles(func() ([]templates.File, error) { return nil, errors.New("catalog: connection reset") })
	for range MaxAttempts {
		get(t, other.URL)
	}
	if code, body := get(t, other.URL); code != http.StatusGone || !strings.Contains(body, "tried") {
		t.Errorf("past MaxAttempts: %d %q", code, body)
	}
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
	repo, err := c.CreateRepository(t.Context(), templates.RepoSpec{Name: "ledger"}, sampleFiles(), gitprovider.Options{Directory: "/code", Preview: "pv2_x", CreatedBy: "dev"})
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := get(t, repo.Download.URL); code != http.StatusOK {
		t.Fatalf("download: %d", code)
	}
	if code, body := get(t, repo.Download.URL); code != http.StatusConflict {
		t.Errorf("again, after marking failed: %d %q", code, body)
	}
}
