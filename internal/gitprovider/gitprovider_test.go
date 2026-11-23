package gitprovider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/blakepettersson/feanor/internal/templates"
)

var testFiles = []templates.File{
	{Path: "README.md", Content: []byte("# x\n")},
	{Path: "bin/run", Content: []byte("#!/bin/sh\n"), Executable: true},
}

func TestLocal(t *testing.T) {
	root := t.TempDir()
	l := Local{Root: root}
	repo, err := l.CreateRepository(context.Background(), templates.RepoSpec{Name: "demo"}, testFiles)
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
	if _, err := l.CreateRepository(context.Background(), templates.RepoSpec{Name: "demo"}, testFiles); !errors.Is(err, ErrRepoExists) {
		t.Errorf("want ErrRepoExists, got %v", err)
	}
}

// fakeGitHub records calls and answers the minimum the provider needs.
func fakeGitHub(t *testing.T) (*httptest.Server, *[]string, *map[string]any) {
	t.Helper()
	var mu sync.Mutex
	calls := []string{}
	var lastTree map[string]any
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
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &calls, &lastTree
}

func TestGitHubCreate(t *testing.T) {
	srv, calls, tree := fakeGitHub(t)
	g := GitHub{BaseURL: srv.URL, Token: "tok", Org: "acme", Client: srv.Client()}
	repo, err := g.CreateRepository(context.Background(), templates.RepoSpec{Name: "demo", Private: true, Topics: []string{"feanor"}}, testFiles)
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
	_, err := g.CreateRepository(context.Background(), templates.RepoSpec{Name: "taken"}, testFiles)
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
		_, err := g.CreateRepository(context.Background(), templates.RepoSpec{Name: "svc"}, testFiles)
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
	if _, err := (Local{Root: root}).CreateRepository(ctx, templates.RepoSpec{Name: "demo"}, testFiles); !errors.Is(err, ErrRepoExists) {
		t.Errorf("symlinked project dir: want ErrRepoExists, got %v", err)
	}

	// File paths that climb out of the project, directly or via a symlink inside it.
	for _, files := range [][]templates.File{
		{{Path: "../escape", Content: []byte("x")}},
		{{Path: "../../escape", Content: []byte("x")}},
	} {
		root := t.TempDir()
		if _, err := (Local{Root: root}).CreateRepository(ctx, templates.RepoSpec{Name: "demo"}, files); err == nil {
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
