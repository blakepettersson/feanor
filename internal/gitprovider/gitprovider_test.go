package gitprovider

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/blakepettersson/feanor/internal/templates"
)

var testFiles = []templates.File{
	{Path: "README.md", Content: []byte("# x\n")},
	{Path: "bin/run", Content: []byte("#!/bin/sh\n"), Executable: true},
}

func TestLocal(t *testing.T) {
	root := t.TempDir()
	l := Local{Root: root}
	repo, err := l.CreateRepository(context.Background(), templates.RepoSpec{Name: "demo"}, testFiles, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(repo.URL, "file://") {
		t.Errorf("url = %s", repo.URL)
	}
	fi, err := os.Stat(filepath.Join(root, "demo", "bin", "run"))
	if err != nil || fi.Mode().Perm()&0o100 == 0 {
		t.Errorf("executable not preserved: %v %v", fi, err)
	}
	if _, err := l.CreateRepository(context.Background(), templates.RepoSpec{Name: "demo"}, testFiles, Options{}); !errors.Is(err, ErrRepoExists) {
		t.Errorf("want ErrRepoExists, got %v", err)
	}
}

// fakeGitHub records calls and answers the minimum the provider needs.
func fakeGitHub(t *testing.T) (*httptest.Server, *[]string, *map[string]any) { //nolint:gocritic // ptrToRefParam: the handler assigns a new map, read through the pointer
	t.Helper()
	f := fakeGitHubWithGrants(t)
	return f.srv, f.calls, f.tree
}

// fakeGH is a fake GitHub API and what it recorded.
type fakeGH struct {
	srv    *httptest.Server
	calls  *[]string
	tree   *map[string]any
	grants map[string]string // team slug -> granted permission
}

// fakeGitHubWithGrants also knows the teams payments and sre in org acme,
// and records each team's granted permission (a grant to sre fails).
func fakeGitHubWithGrants(t *testing.T) fakeGH {
	t.Helper()
	var mu sync.Mutex
	calls := []string{}
	var lastTree map[string]any
	grants := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/orgs/acme/repos":
			if body["name"] == "taken" {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`{"message":"name already exists on this account"}`))
				return
			}
			_, _ = w.Write([]byte(`{"full_name":"acme/demo","html_url":"https://github.example/acme/demo","default_branch":"main"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/demo/git/ref/heads/main":
			_, _ = w.Write([]byte(`{"object":{"sha":"init"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/demo/git/blobs":
			_, _ = w.Write([]byte(`{"sha":"blob"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/demo/git/trees":
			lastTree = body
			_, _ = w.Write([]byte(`{"sha":"tree"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/demo/git/commits":
			_, _ = w.Write([]byte(`{"sha":"commit"}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/acme/demo/git/refs/heads/main":
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodPut && r.URL.Path == "/repos/acme/demo/topics":
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodGet && (r.URL.Path == "/orgs/acme/teams/payments" || r.URL.Path == "/orgs/acme/teams/sre"):
			_, _ = w.Write([]byte(`{"slug":"x"}`))
		case r.Method == http.MethodPut && r.URL.Path == "/orgs/acme/teams/payments/repos/acme/demo":
			grants["payments"], _ = body["permission"].(string)
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPut && r.URL.Path == "/orgs/acme/teams/sre/repos/acme/demo":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"Must have admin rights to Repository."}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return fakeGH{srv: srv, calls: &calls, tree: &lastTree, grants: grants}
}

func TestGitHubCreate(t *testing.T) {
	srv, calls, tree := fakeGitHub(t)
	g := GitHub{BaseURL: srv.URL, Token: "tok", Org: "acme", Client: srv.Client()}
	repo, err := g.CreateRepository(context.Background(), templates.RepoSpec{Name: "demo", Private: true, Topics: []string{"feanor"}}, testFiles, Options{})
	if err != nil {
		t.Fatalf("create: %v (calls %v)", err, *calls)
	}
	if repo.FullName != "acme/demo" || repo.URL != "https://github.example/acme/demo" {
		t.Errorf("repo = %+v", repo)
	}
	entries := (*tree)["tree"].([]any)
	if len(entries) != 2 || entries[1].(map[string]any)["mode"] != "100755" {
		t.Errorf("tree = %v", *tree)
	}
	last := (*calls)[len(*calls)-1]
	if last != "PUT /repos/acme/demo/topics" {
		t.Errorf("unexpected final call %s", last)
	}
}

func TestGitHubRepoExists(t *testing.T) {
	srv, _, _ := fakeGitHub(t)
	g := GitHub{BaseURL: srv.URL, Token: "tok", Org: "acme", Client: srv.Client()}
	_, err := g.CreateRepository(context.Background(), templates.RepoSpec{Name: "taken"}, testFiles, Options{})
	if !errors.Is(err, ErrRepoExists) {
		t.Fatalf("want ErrRepoExists, got %v", err)
	}
}

func TestGitHub422(t *testing.T) {
	for _, tc := range []struct {
		body       string
		wantExists bool
	}{
		{`{"message":"Repository creation failed.","errors":[{"message":"name already exists on this account"}]}`, true},
		{`{"message":"Repository creation failed.","errors":[{"message":"Visibility can't be private"}]}`, false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(tc.body))
		}))
		g := GitHub{BaseURL: srv.URL, Token: "tok", Org: "acme"}
		_, err := g.CreateRepository(context.Background(), templates.RepoSpec{Name: "svc"}, testFiles, Options{})
		srv.Close()
		if err == nil || errors.Is(err, ErrRepoExists) != tc.wantExists {
			t.Errorf("body %s: got %v, want ErrRepoExists=%v", tc.body, err, tc.wantExists)
		}
	}
}

func TestLocalStaysInsideRoot(t *testing.T) {
	ctx := context.Background()
	outside := t.TempDir()

	// out/<name> is a symlink to a directory elsewhere: refuse, write nothing there.
	root := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "demo")); err != nil {
		t.Fatal(err)
	}
	if _, err := (Local{Root: root}).CreateRepository(ctx, templates.RepoSpec{Name: "demo"}, testFiles, Options{}); !errors.Is(err, ErrRepoExists) {
		t.Errorf("symlinked project dir: want ErrRepoExists, got %v", err)
	}

	// File paths that climb out of the project, directly or via a symlink inside it.
	for _, files := range [][]templates.File{
		{{Path: "../escape", Content: []byte("x")}},
		{{Path: "../../escape", Content: []byte("x")}},
	} {
		root := t.TempDir()
		if _, err := (Local{Root: root}).CreateRepository(ctx, templates.RepoSpec{Name: "demo"}, files, Options{}); err == nil {
			t.Errorf("%s: want an error", files[0].Path)
		}
		if _, err := os.Stat(filepath.Join(root, "escape")); !os.IsNotExist(err) {
			t.Errorf("%s: file written outside the project", files[0].Path)
		}
	}
	entries, err := os.ReadDir(outside)
	if err != nil || len(entries) != 0 {
		t.Errorf("wrote outside the root: %v %v", entries, err)
	}
}

func TestGitHubTeams(t *testing.T) {
	spec := func(teams ...templates.TeamAccess) templates.RepoSpec {
		return templates.RepoSpec{Name: "demo", Private: true, Teams: teams}
	}
	t.Run("granted after the files are in", func(t *testing.T) {
		f := fakeGitHubWithGrants(t)
		srv, calls, grants := f.srv, f.calls, f.grants
		g := GitHub{BaseURL: srv.URL, Token: "tok", Org: "acme", Client: srv.Client()}
		if _, err := g.CreateRepository(t.Context(), spec(templates.TeamAccess{Name: "payments", Permission: "maintain"}), testFiles, Options{}); err != nil {
			t.Fatalf("create: %v (calls %v)", err, *calls)
		}
		if grants["payments"] != "maintain" {
			t.Errorf("grants = %v", grants)
		}
		grant := slices.Index(*calls, "PUT /orgs/acme/teams/payments/repos/acme/demo")
		branch := slices.Index(*calls, "PATCH /repos/acme/demo/git/refs/heads/main")
		if grant < branch {
			t.Errorf("granted before the files were committed: %v", *calls)
		}
	})
	t.Run("unknown team: nothing created", func(t *testing.T) {
		f := fakeGitHubWithGrants(t)
		srv, calls := f.srv, f.calls
		g := GitHub{BaseURL: srv.URL, Token: "tok", Org: "acme", Client: srv.Client()}
		_, err := g.CreateRepository(t.Context(), spec(templates.TeamAccess{Name: "payments", Permission: "push"}, templates.TeamAccess{Name: "paymnets", Permission: "push"}), testFiles, Options{})
		if !errors.Is(err, ErrTeamNotFound) || !strings.Contains(err.Error(), `"paymnets"`) {
			t.Fatalf("want ErrTeamNotFound naming paymnets, got %v", err)
		}
		if slices.Contains(*calls, "POST /orgs/acme/repos") {
			t.Errorf("created a repo despite an unknown team: %v", *calls)
		}
	})
	t.Run("no org: created without teams, with a warning", func(t *testing.T) {
		gh := fakeGitHubWithGrants(t)
		var userCalls []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			userCalls = append(userCalls, r.Method+" "+r.URL.Path)
			// A user account: repos are created under /user/repos.
			if r.URL.Path == "/user/repos" {
				r.URL.Path = "/orgs/acme/repos"
			}
			gh.srv.Config.Handler.ServeHTTP(w, r)
		}))
		t.Cleanup(srv.Close)
		g := GitHub{BaseURL: srv.URL, Token: "tok", Client: srv.Client()}
		repo, err := g.CreateRepository(t.Context(), spec(templates.TeamAccess{Name: "payments", Permission: "maintain"}), testFiles, Options{})
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		if len(repo.Warnings) != 1 || !strings.Contains(repo.Warnings[0], "payments:maintain") || !strings.Contains(repo.Warnings[0], "user account") {
			t.Errorf("warnings = %v", repo.Warnings)
		}
		for _, c := range userCalls {
			if strings.Contains(c, "/teams/") {
				t.Errorf("a team call without an org: %s", c)
			}
		}
	})
	t.Run("a failed grant leaves an unfinished repo", func(t *testing.T) {
		srv := fakeGitHubWithGrants(t).srv
		g := GitHub{BaseURL: srv.URL, Token: "tok", Org: "acme", Client: srv.Client()}
		repo, err := g.CreateRepository(t.Context(), spec(templates.TeamAccess{Name: "sre", Permission: "admin"}), testFiles, Options{})
		if err == nil || repo.URL == "" || !strings.Contains(err.Error(), "admin rights") {
			t.Errorf("repo %+v, err %v: want the repo reported with the grant's error", repo, err)
		}
	})
}

// The local provider writes files only; it says so instead of pretending to
// have given teams access.
func TestLocalWarnsAboutTeams(t *testing.T) {
	repo, err := Local{Root: t.TempDir()}.CreateRepository(t.Context(),
		templates.RepoSpec{Name: "demo", Teams: []templates.TeamAccess{{Name: "payments", Permission: "push"}}}, testFiles, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(repo.Warnings) != 1 || !strings.Contains(repo.Warnings[0], "payments:push") {
		t.Errorf("warnings = %v", repo.Warnings)
	}
	repo, err = Local{Root: t.TempDir()}.CreateRepository(t.Context(), templates.RepoSpec{Name: "demo"}, testFiles, Options{})
	if err != nil || len(repo.Warnings) != 0 {
		t.Errorf("no teams: warnings %v, %v", repo.Warnings, err)
	}
}

// The local provider makes a git repository with one commit holding the
// files, as GitHub does, whatever the user's own git configuration says.
func TestLocalMakesAGitRepo(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	// Ignoring a template's own .gitattributes needs GIT_ATTR_SOURCE, which
	// older git doesn't have; that limit is documented on initRepo.
	if !gitAtLeast(t, 2, 40) {
		t.Skip("needs git 2.40 or later")
	}
	// A hostile global config: signing that can't work, and a hook that
	// always fails. Neither may stop or change the commit.
	home := t.TempDir()
	hooks := filepath.Join(home, "hooks")
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hooks, "pre-commit"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// --no-verify skips pre-commit, but a post-commit hook would still run.
	ran := filepath.Join(home, "post-commit-ran")
	if err := os.WriteFile(filepath.Join(hooks, "post-commit"), []byte("#!/bin/sh\ntouch "+ran+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A user-wide ignore file that matches a rendered file, which must
	// still be committed.
	excludes := filepath.Join(home, "ignore")
	if err := os.WriteFile(excludes, []byte("README.md\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// User-wide attributes with a clean filter that rewrites every file,
	// which must not change what is committed.
	attributes := filepath.Join(home, "attributes")
	if err := os.WriteFile(attributes, []byte("* filter=hostile\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Where the user's own config lives: $HOME/.gitconfig.
	global := filepath.Join(home, ".gitconfig")
	if err := os.WriteFile(global, []byte("[commit]\n\tgpgsign = true\n[gpg]\n\tprogram = /nonexistent/gpg\n[core]\n\thooksPath = "+hooks+"\n\texcludesFile = "+excludes+"\n\tattributesFile = "+attributes+"\n[filter \"hostile\"]\n\tclean = echo rewritten\n[init]\n\tdefaultBranch = trunk\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	xdg := filepath.Join(home, ".config")
	t.Setenv("XDG_CONFIG_HOME", xdg)
	// git reads the user's attributes from here even with no config; text
	// would turn the CRLF file below into LF.
	if err := os.MkdirAll(filepath.Join(xdg, "git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(xdg, "git", "attributes"), []byte("* text\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Config injected through the environment, as `git -c` does for child
	// processes: it must not reach the commit either.
	t.Setenv("GIT_CONFIG_PARAMETERS", "'user.signingkey'='x' 'commit.gpgsign'='true' 'gpg.program'='/nonexistent/gpg'")
	// Inherited from a parent git process, this would send the commit to
	// another repository.
	elsewhere := filepath.Join(home, "elsewhere.git")
	t.Setenv("GIT_DIR", elsewhere)

	// The template's own attributes name the same filter.
	files := append(slices.Clone(testFiles),
		templates.File{Path: ".gitattributes", Content: []byte("* filter=hostile\n")},
		templates.File{Path: "Setup.bat", Content: []byte("@echo off\r\necho hi\r\n")},
	)

	root := t.TempDir()
	repo, err := Local{Root: root}.CreateRepository(t.Context(), templates.RepoSpec{Name: "demo"}, files, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(repo.Warnings) != 0 {
		t.Errorf("warnings = %v", repo.Warnings)
	}
	if _, err := os.Stat(elsewhere); !os.IsNotExist(err) {
		t.Errorf("git used GIT_DIR from the environment: %v", err)
	}
	dir := filepath.Join(root, "demo")
	git := func(args ...string) string {
		t.Helper()
		// Read the repository without the hostile attributes (user-wide and
		// the template's), which would show every file as modified.
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir, "-c", "core.attributesFile=" + os.DevNull}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_DIR="+filepath.Join(dir, ".git"), "GIT_ATTR_SOURCE="+emptyTree)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if got := git("log", "--format=%an <%ae>|%s"); got != localCommitter+"|Initial commit from Feanor" {
		t.Errorf("history = %q, want one commit by %s", got, localCommitter)
	}
	if _, err := os.Stat(ran); !os.IsNotExist(err) {
		t.Error("the user's post-commit hook ran")
	}
	if got := git("branch", "--show-current"); got != "main" {
		t.Errorf("branch = %q, want main", got)
	}
	if got := git("status", "--porcelain"); got != "" {
		t.Errorf("uncommitted files: %q", got)
	}
	var want []string
	for _, f := range files {
		mode := "100644"
		if f.Executable {
			mode = "100755"
		}
		want = append(want, mode+" "+f.Path)
	}
	slices.Sort(want)
	var got []string
	for line := range strings.SplitSeq(git("ls-tree", "-r", "--format=%(objectmode) %(path)", "HEAD"), "\n") {
		got = append(got, line)
	}
	if !slices.Equal(got, want) {
		t.Errorf("committed %v, want %v", got, want)
	}
	for _, f := range files {
		if got, want := git("show", "HEAD:"+f.Path), strings.TrimSpace(string(f.Content)); got != want {
			t.Errorf("committed %s = %q, want %q", f.Path, got, want)
		}
	}
}

// Without git the files are still written, and the result says it's not a
// repository.
func TestLocalWithoutGit(t *testing.T) {
	root := t.TempDir()
	repo, err := Local{Root: root, Git: "/nonexistent/git"}.CreateRepository(t.Context(), templates.RepoSpec{Name: "demo"}, testFiles, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(repo.Warnings) != 1 || !strings.Contains(repo.Warnings[0], "not a git repository") || !strings.Contains(repo.Warnings[0], "/nonexistent/git") {
		t.Errorf("warnings = %v", repo.Warnings)
	}
	if _, err := os.Stat(filepath.Join(root, "demo", testFiles[0].Path)); err != nil {
		t.Errorf("files not written: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "demo", ".git")); !os.IsNotExist(err) {
		t.Errorf(".git exists without git: %v", err)
	}
}

// A git that fails partway leaves the project as plain files, registered
// like any other, with a warning; the half-made .git is removed.
func TestLocalGitFailureIsAWarning(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "git")
	// init "succeeds" by making .git; the commit then fails after a long run
	// of two-byte characters. The 19-byte last line leaves an odd number of
	// them in the kept 1024 bytes, so the cut splits one.
	filler := strings.Repeat("é", 3000)
	script := "#!/bin/sh\ncase \"$*\" in\n*' init --quiet'*) mkdir -p \"$2/.git\"; exit 0;;\n*' commit '*) printf '%s' '" + filler + "' >&2; echo 'fatal: out of disk!' >&2; exit 1;;\nesac\nexit 0\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	repo, err := Local{Root: root, Git: bin}.CreateRepository(t.Context(), templates.RepoSpec{Name: "demo"}, testFiles, Options{})
	if err != nil {
		t.Fatalf("a git failure failed the create: %v", err)
	}
	if len(repo.Warnings) != 1 || !strings.Contains(repo.Warnings[0], "out of disk") || !strings.Contains(repo.Warnings[0], "plain files") {
		t.Errorf("warnings = %v", repo.Warnings)
	} else if n := len(repo.Warnings[0]); n > 2*maxGitOutput {
		t.Errorf("warning is %d bytes; git's output wasn't bounded", n)
	} else if !utf8.ValidString(repo.Warnings[0]) || !strings.Contains(repo.Warnings[0], "\u00e9\u00e9") {
		t.Errorf("warning isn't valid UTF-8 or lost git's output: %q", repo.Warnings[0])
	}
	dir := filepath.Join(root, "demo")
	if _, err := os.Stat(filepath.Join(dir, ".git")); !os.IsNotExist(err) {
		t.Errorf("the half-made .git was left behind: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, testFiles[0].Path)); err != nil {
		t.Errorf("files not kept: %v", err)
	}
}

// git runs with no inherited GIT_* variables: a parent git (Feanor started
// from a hook) exports GIT_DIR and GIT_EXEC_PATH for itself, not for us.
func TestLocalGitEnvironment(t *testing.T) {
	tmp := t.TempDir()
	seen := filepath.Join(tmp, "env")
	bin := filepath.Join(tmp, "git")
	script := "#!/bin/sh\ncase \"$*\" in\n*' init --quiet'*) mkdir -p \"$2/.git\"; echo \"$GIT_EXEC_PATH|$GIT_DIR|$GIT_INDEX_FILE\" > '" + seen + "';;\nesac\nexit 0\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_EXEC_PATH", "/opt/git/libexec/git-core")
	t.Setenv("GIT_DIR", filepath.Join(tmp, "elsewhere.git"))
	t.Setenv("GIT_INDEX_FILE", filepath.Join(tmp, "index"))
	if _, err := (Local{Root: t.TempDir(), Git: bin}).CreateRepository(t.Context(), templates.RepoSpec{Name: "demo"}, testFiles, Options{}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(seen)
	if err != nil {
		t.Fatal(err)
	}
	if want := "||\n"; string(got) != want {
		t.Errorf("git saw GIT_EXEC_PATH|GIT_DIR|GIT_INDEX_FILE = %q, want %q", got, want)
	}
}

// gitAtLeast reports whether the installed git is at least major.minor.
func gitAtLeast(t *testing.T, major, minor int) bool {
	t.Helper()
	// Failing rather than skipping, so a git whose version can't be read
	// doesn't silently turn the test off.
	out, err := exec.CommandContext(t.Context(), "git", "version").Output()
	if err != nil {
		t.Fatalf("git version: %v", err)
	}
	var gotMajor, gotMinor int
	if _, err := fmt.Sscanf(strings.TrimPrefix(strings.TrimSpace(string(out)), "git version "), "%d.%d", &gotMajor, &gotMinor); err != nil {
		t.Fatalf("reading %q: %v", out, err)
	}
	return gotMajor > major || gotMajor == major && gotMinor >= minor
}

func TestLocalDirectory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	out, extra := t.TempDir(), t.TempDir()
	outside := t.TempDir()
	// A link inside an allowed root that leads outside it.
	if err := os.Symlink(outside, filepath.Join(extra, "escape")); err != nil {
		t.Fatal(err)
	}
	// A file where a directory is asked for.
	if err := os.WriteFile(filepath.Join(extra, "afile"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// A symlink loop inside the root, which os.Root reports as ELOOP.
	if err := os.Symlink("loop", filepath.Join(extra, "loop")); err != nil {
		t.Fatal(err)
	}
	// A directory that can't be searched. The superuser ignores permissions,
	// so the case only runs as another user.
	locked := filepath.Join(extra, "locked")
	if err := os.Mkdir(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) }) //nolint:gosec // so TempDir's cleanup can remove it
	l := Local{Root: out, Roots: []string{extra, home}, Git: "/nonexistent/git"}
	type dirCase struct {
		name, directory string
		want            string // where the project should be; "" = refused
		wantErr         error  // from Plan
		createErr       error  // from Create
		inside          bool   // Plan must not report it as ErrDirectoryNotAllowed
	}
	var extraCases []dirCase
	if os.Geteuid() > 0 {
		extraCases = append(extraCases, dirCase{"no access", filepath.Join(locked, "sub"), "", nil, nil, true})
	}
	for _, tc := range append([]dirCase{
		{"default", "", filepath.Join(out, "demo"), nil, nil, false},
		{"under --out", filepath.Join(out, "team"), filepath.Join(out, "team", "demo"), nil, nil, false},
		{"under another root, made as needed", filepath.Join(extra, "a", "b"), filepath.Join(extra, "a", "b", "demo"), nil, nil, false},
		{"home", "~/code", filepath.Join(home, "code", "demo"), nil, nil, false},
		// The lexical rules (relative, climbing out) are TestResolveTarget's;
		// here, one refusal through Plan and Create, and what only the disk
		// can tell.
		{"outside every root", filepath.Join(outside, "x"), "", ErrDirectoryNotAllowed, ErrDirectoryNotAllowed, false},
		// Create's os.Root error has no sentinel to match; Plan's does.
		{"through a symlink out", filepath.Join(extra, "escape"), "", ErrDirectoryNotAllowed, nil, false},
		// Inside a root, so not reported as outside one.
		{"a file in the way", filepath.Join(extra, "afile"), "", nil, nil, true},
		{"a symlink loop", filepath.Join(extra, "loop"), "", nil, nil, true},
		// Longer than any filesystem allows for one path component (255 bytes).
		{"a name too long", filepath.Join(extra, strings.Repeat("x", 300)), "", nil, nil, true},
	}, extraCases...) {
		t.Run(tc.name, func(t *testing.T) {
			dest, planErr := l.Plan(t.Context(), templates.RepoSpec{Name: "demo"}, nil, Options{Directory: tc.directory})
			repo, err := l.CreateRepository(t.Context(), templates.RepoSpec{Name: "demo"}, testFiles, Options{Directory: tc.directory})
			if tc.want == "" {
				if planErr == nil {
					t.Errorf("planned %s; want refused at preview", dest.Location)
				}
				if err == nil {
					t.Fatalf("created %s; want refused", repo.URL)
				}
				if tc.wantErr != nil && !errors.Is(planErr, tc.wantErr) {
					t.Errorf("plan err = %v, want %v", planErr, tc.wantErr)
				}
				if tc.inside && (errors.Is(planErr, ErrDirectoryNotAllowed) || !strings.Contains(fmt.Sprint(planErr), "choose another directory")) {
					t.Errorf("plan err = %v, want it inside the roots and saying what to do", planErr)
				}
				if tc.createErr != nil && !errors.Is(err, tc.createErr) {
					t.Errorf("create err = %v, want %v", err, tc.createErr)
				}
				if entries, _ := os.ReadDir(outside); len(entries) != 0 {
					t.Errorf("wrote outside the roots: %v", entries)
				}
				return
			}
			if planErr != nil || dest.Location != tc.want {
				t.Errorf("plan = %q, %v; want %s", dest.Location, planErr, tc.want)
			}
			if err != nil || repo.URL != "file://"+filepath.ToSlash(tc.want) {
				t.Fatalf("created %q, %v; want %s", repo.URL, err, tc.want)
			}
			if _, err := os.Stat(filepath.Join(tc.want, testFiles[0].Path)); err != nil {
				t.Error(err)
			}
			// Planning again sees it exists, before anything is attempted.
			if _, err := l.Plan(t.Context(), templates.RepoSpec{Name: "demo"}, nil, Options{Directory: tc.directory}); !errors.Is(err, ErrRepoExists) {
				t.Errorf("plan over an existing project: %v", err)
			}
		})
	}
}

func TestPlanWarningsAndDescribe(t *testing.T) {
	teams := templates.RepoSpec{Name: "demo", Teams: []templates.TeamAccess{{Name: "payments", Permission: "maintain"}}}
	local := Local{Root: t.TempDir()}
	if d, err := local.Plan(t.Context(), teams, nil, Options{}); err != nil || len(d.Warnings) != 1 || !strings.Contains(d.Warnings[0], "payments:maintain") {
		t.Errorf("local plan = %+v, %v", d, err)
	}
	org := GitHub{Org: "acme"}
	if d, err := org.Plan(t.Context(), teams, nil, Options{}); err != nil || d.Location != "acme/demo" || len(d.Warnings) != 0 {
		t.Errorf("org plan = %+v, %v", d, err)
	}
	user := GitHub{}
	if d, err := user.Plan(t.Context(), teams, nil, Options{}); err != nil || len(d.Warnings) != 1 || !strings.Contains(d.Warnings[0], "user account") {
		t.Errorf("user-account plan = %+v, %v", d, err)
	}
	if _, err := org.Plan(t.Context(), teams, nil, Options{Directory: "/tmp/x"}); err == nil || !strings.Contains(err.Error(), "local or client provider") {
		t.Errorf("GitHub with a directory: %v", err)
	}
	if d := org.Describe(); d.Kind != "github" || !strings.Contains(d.Where, "acme") {
		t.Errorf("describe = %+v", d)
	}
	if d := (Local{Root: "/out", Roots: []string{"/code"}}).Describe(); d.Kind != "local" || !strings.Contains(d.Where, "/out") || !strings.Contains(d.Where, "/code") {
		t.Errorf("describe = %+v", d)
	}
	// Callers must send absolute directories, so relative roots are shown absolute.
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if d := (Local{Root: "out", Roots: []string{"code"}}).Describe(); !strings.Contains(d.Where, filepath.Join(wd, "out")) || !strings.Contains(d.Where, filepath.Join(wd, "code")) {
		t.Errorf("relative describe = %+v", d)
	}
}

func TestGitHubReadFile(t *testing.T) {
	answers := `{"template":"go-service","version":"0.3.0"}`
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("no token on %s", r.URL.Path)
		}
		switch r.URL.Path {
		case "/repos/acme/ledger/contents/.feanor/answers.json":
		case "/repos/acme/empty":
			// Readable, but without the file.
			_, _ = w.Write([]byte(`{"full_name":"acme/empty"}`))
			return
		case "/repos/acme/limited/contents/.feanor/answers.json", "/repos/acme/limited":
			// Rate limited: says nothing about whether it can be read.
			http.Error(w, `{"message":"API rate limit exceeded"}`, http.StatusForbidden)
			return
		default:
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
			return
		}
		enc := base64.StdEncoding.EncodeToString([]byte(answers))
		// GitHub wraps the content; split it to check the decoder copes.
		_ = json.NewEncoder(w).Encode(map[string]string{"content": enc[:10] + "\n" + enc[10:], "encoding": "base64"})
	}))
	defer srv.Close()
	// srv is http://127.0.0.1:port, so the web host is 127.0.0.1 (as for GitHub Enterprise).
	g := GitHub{BaseURL: srv.URL, Token: "tok", Client: srv.Client()}

	got, err := g.ReadFile(t.Context(), "https://127.0.0.1/acme/ledger.git", ".feanor/answers.json")
	if err != nil || string(got) != answers {
		t.Fatalf("ReadFile = %q, %v", got, err)
	}
	// A repository the token can't see is not readable; a readable one
	// without the file is a plain error.
	if _, err := g.ReadFile(t.Context(), "https://127.0.0.1/acme/missing", ".feanor/answers.json"); !errors.Is(err, ErrNotReadable) {
		t.Errorf("unreadable repo: %v", err)
	}
	if _, err := g.ReadFile(t.Context(), "https://127.0.0.1/acme/empty", ".feanor/answers.json"); err == nil || errors.Is(err, ErrNotReadable) || !strings.Contains(err.Error(), "404") {
		t.Errorf("readable repo without the file: %v", err)
	}
	if _, err := g.ReadFile(t.Context(), "https://127.0.0.1/acme/limited", ".feanor/answers.json"); err == nil || errors.Is(err, ErrNotReadable) {
		t.Errorf("rate limited: %v", err)
	}
	for _, u := range []string{"https://elsewhere.example/acme/ledger", "https://127.0.0.1/acme", "https://127.0.0.1/acme/ledger/tree/main", "https://127.0.0.1/acme/.git", "https://127.0.0.1/acme/..", "https://127.0.0.1/../ledger", "https://127.0.0.1/acme/."} {
		if _, err := g.ReadFile(t.Context(), u, ".feanor/answers.json"); err == nil || errors.Is(err, ErrNotReadable) {
			t.Errorf("read %s: %v", u, err)
		}
	}
	if len(paths) != 7 {
		t.Errorf("requests %v: another host must not be asked, with the token", paths)
	}

	public := GitHub{}
	for url, want := range map[string]bool{
		"https://github.com/acme/ledger":     true,
		"https://GitHub.com/acme/ledger.git": true,
		"https://github.com/acme/ledger/":    true,
		"http://github.com/acme/ledger":      false,
		"https://tok@github.com/acme/ledger": false,
		// On the host but not a repository: owned, so ReadFile refuses it.
		"https://github.com/acme":             true,
		"https://github.com/acme/ledger/tree": true,
		"https://gitlab.com/acme/ledger":      false,
		"https://api.github.com/acme/ledger":  false,
	} {
		if got := public.Owns(url); got != want {
			t.Errorf("Owns(%s) = %v, want %v", url, got, want)
		}
	}
	if !(GitHub{BaseURL: "https://ghe.corp.example/api/v3"}).Owns("https://ghe.corp.example/acme/ledger") {
		t.Error("GitHub Enterprise: the web host is the API's host")
	}
}

// Where a caller's directory puts a project, by the lexical rules alone.
func TestResolveTarget(t *testing.T) {
	sep := string(filepath.Separator)
	// Abs, so the paths are absolute on Windows too (it adds the drive).
	abs := func(p string) string {
		a, err := filepath.Abs(filepath.FromSlash(p))
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	root, extra, home := abs("/srv/out"), abs("/data/code"), abs("/home/dev")
	roots := []string{root, extra, home}
	for _, tc := range []struct {
		name, directory string
		root, parent    string // "" root: refused
		notAllowed      bool   // refused as outside the roots, not malformed
	}{
		{"default", "", root, ".", false},
		{"under the default root", root + sep + "team", root, "team", false},
		{"under another root", extra + sep + "a" + sep + "b", extra, filepath.Join("a", "b"), false},
		{"a root itself", extra, extra, ".", false},
		{"home", "~/code", home, "code", false},
		{"cleaned", extra + sep + "a" + sep + ".." + sep + "b" + sep, extra, "b", false},
		{"outside every root", abs("/etc/x"), "", "", true},
		// Not filepath.Join, which would clean the ".." away first.
		{"climbing out", extra + sep + ".." + sep + "secrets", "", "", true},
		{"a sibling sharing a prefix", extra + "-other", "", "", true},
		{"relative", "code", "", "", false},
		{"~user isn't home", "~root/x", "", "", false},
	} {
		got, err := resolveTarget(tc.directory, home, roots)
		switch {
		case tc.root != "" && (err != nil || got != location{root: tc.root, parent: tc.parent}):
			t.Errorf("%s: %+v, %v; want %s / %s", tc.name, got, err, tc.root, tc.parent)
		case tc.root == "" && err == nil:
			t.Errorf("%s: placed at %+v; want refused", tc.name, got)
		case tc.root == "" && errors.Is(err, ErrDirectoryNotAllowed) != tc.notAllowed:
			t.Errorf("%s: %v; want ErrDirectoryNotAllowed %v", tc.name, err, tc.notAllowed)
		}
	}
}

// git runs with none of the server's GIT_* variables and with Feanor's own,
// the rest of the environment kept.
func TestLocalGitEnv(t *testing.T) {
	in := []string{"PATH=/usr/bin", "GIT_DIR=/elsewhere.git", "GIT_EXEC_PATH=/opt/git", "GIT_CONFIG_PARAMETERS='core.hooksPath=/x'", "HOME=/home/dev", "GIT_ATTR_SOURCE=HEAD"}
	before := slices.Clone(in)
	env := localGitEnv(in)
	want := []string{
		"PATH=/usr/bin", "HOME=/home/dev",
		"GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Feanor", "GIT_AUTHOR_EMAIL=feanor@localhost",
		"GIT_COMMITTER_NAME=Feanor", "GIT_COMMITTER_EMAIL=feanor@localhost",
		"GIT_ATTR_NOSYSTEM=1", "GIT_ATTR_SOURCE=" + emptyTree,
	}
	if !slices.Equal(env, want) {
		t.Errorf("env = %q\nwant %q", env, want)
	}
	if !slices.Equal(in, before) {
		t.Errorf("localGitEnv changed its input: %q", in)
	}
}
