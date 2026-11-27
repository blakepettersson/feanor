package oci

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	goRef = "ghcr.io/acme/feanor-templates/go-service:1.2.0"
	pyRef = "ghcr.io/acme/feanor-templates/python-service:0.4.0"
)

func TestParsePackages(t *testing.T) {
	pinned := goRef + "@sha256:" + strings.Repeat("ab", 32)
	for _, tc := range []struct {
		name string
		in   string
		want []string
	}{
		{"two", "packages:\n  - ref: " + goRef + "\n  - ref: " + pyRef + "\n", []string{goRef, pyRef}},
		{"order kept", "packages:\n  - ref: " + pyRef + "\n  - ref: " + goRef + "\n", []string{pyRef, goRef}},
		{"pinned", "packages:\n  - ref: " + pinned + "\n", []string{pinned}},
		{"spaces trimmed", "packages:\n  - ref: ' " + goRef + " '\n", []string{goRef}},
		{"none", "packages: []\n", []string{}},
		{"comments", "# served by prod\npackages:\n  - ref: " + goRef + " # promoted\n", []string{goRef}},
		// What a newer server might add, read by an older one mid-rollout.
		{"unknown keys ignored", "version: 2\npackages:\n  - ref: " + goRef + "\n    type: template\n", []string{goRef}},
		{"aliased entry", "base: &go {ref: " + goRef + "}\npackages:\n  - *go\n", []string{goRef}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParsePackages([]byte(tc.in))
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("refs = %v, want %v", got, tc.want)
			}
			if got == nil {
				t.Error("nil refs: SetRefs needs a list, even an empty one")
			}
		})
	}
}

func TestParsePackagesRefuses(t *testing.T) {
	for _, tc := range []struct {
		name, in, want string
	}{
		{"empty", "", "empty"},
		{"no list", "other: 1\n", "no \"packages\" list"},
		{"misspelt list", "pacakges:\n  - ref: " + goRef + "\n", "no \"packages\" list"},
		{"misspelt ref", "packages:\n  - reff: " + goRef + "\n", "packages[0]: ref is empty"},
		{"null list", "packages:\n", "no \"packages\" list"},
		{"bare string entry", "packages:\n  - " + goRef + "\n", "cannot unmarshal"},
		{"empty ref", "packages:\n  - ref: ''\n", "packages[0]: ref is empty"},
		{"no tag", "packages:\n  - ref: " + goRef + "\n  - ref: ghcr.io/acme/x\n", "packages[1]:"},
		{"duplicate template", "packages:\n  - ref: " + goRef + "\n  - ref: other.example/go-service:2.0.0\n", `both template "go-service"`},
		{"two documents", "packages: []\n---\npackages:\n  - ref: " + goRef + "\n", "single YAML document"},
		{"too large", "packages: []\n#" + strings.Repeat("x", MaxPackagesFile), "limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refs, err := ParsePackages([]byte(tc.in))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v (refs %v), want it to mention %q", err, refs, tc.want)
			}
		})
	}
}

func TestSetPackage(t *testing.T) {
	newGo := "ghcr.io/acme/feanor-templates/go-service:1.3.0@sha256:" + strings.Repeat("cd", 32)
	for _, tc := range []struct {
		name, in, ref string
		want          []string
		keep          []string // text the result must still hold
	}{
		{"new file", "", goRef, []string{goRef}, nil},
		{"whitespace file", "\n  \n", goRef, []string{goRef}, nil},
		{"append", "packages:\n  - ref: " + pyRef + "\n", goRef, []string{pyRef, goRef}, nil},
		{"append to empty flow list", "packages: []\n", goRef, []string{goRef}, []string{"packages:\n  - ref: "}},
		{"replace in place", "packages:\n  - ref: " + goRef + "\n  - ref: " + pyRef + "\n", newGo, []string{newGo, pyRef}, nil},
		{"same template, another repository", "packages:\n  - ref: " + goRef + "\n", "registry.example/mirror/go-service:1.2.0", []string{"registry.example/mirror/go-service:1.2.0"}, nil},
		{"comments kept", "# prod templates\npackages:\n  # the Go one\n  - ref: " + goRef + "\n  - ref: " + pyRef + " # python\n", newGo, []string{newGo, pyRef}, []string{"# prod templates", "# the Go one", "# python"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := SetPackage([]byte(tc.in), tc.ref)
			if err != nil {
				t.Fatal(err)
			}
			refs, err := ParsePackages(out)
			if err != nil {
				t.Fatalf("result doesn't parse: %v\n%s", err, out)
			}
			if !slices.Equal(refs, tc.want) {
				t.Errorf("refs = %v, want %v\n%s", refs, tc.want, out)
			}
			for _, k := range tc.keep {
				if !strings.Contains(string(out), k) {
					t.Errorf("result lost %q:\n%s", k, out)
				}
			}
			if strings.Contains(string(out), "\n    - ref") {
				t.Errorf("want two-space indents:\n%s", out)
			}
		})
	}
}

func TestSetPackageRefuses(t *testing.T) {
	if _, err := SetPackage([]byte("packages:\n  - ref: "+goRef+"\n"), "ghcr.io/acme/no-tag"); err == nil {
		t.Error("a ref without a tag was written")
	}
	// A broken file is left for its owner to fix, not rewritten.
	if _, err := SetPackage([]byte("packages:\n  - ref: ''\n"), goRef); err == nil {
		t.Error("a file that doesn't parse was rewritten")
	}
	// Entries written with aliases or merge keys can't be edited in place:
	// refused, rather than written back with the old ref.
	newGo := "ghcr.io/acme/feanor-templates/go-service:9.9.9"
	for name, in := range map[string]string{
		"aliased entry": "base: &go {ref: " + goRef + "}\npackages:\n  - *go\n",
		"merged entry":  "base: &go {ref: " + goRef + "}\npackages:\n  - <<: *go\n",
		"aliased list":  "all: &all\n  - ref: " + goRef + "\npackages: *all\n",
		"in alias, too": "base: &py {ref: " + pyRef + "}\npackages:\n  - *py\n  - ref: " + goRef + "\n",
	} {
		out, err := SetPackage([]byte(in), newGo)
		switch {
		case name == "in alias, too":
			// Another entry being an alias doesn't stop a plain one's edit.
			if refs, perr := ParsePackages(out); err != nil || perr != nil || !slices.Equal(refs, []string{pyRef, newGo}) {
				t.Errorf("%s: %v, %v, %v\n%s", name, refs, err, perr, out)
			}
		case err == nil || !strings.Contains(err.Error(), "edit it by hand"):
			t.Errorf("%s: err = %v, out:\n%s", name, err, out)
		}
	}
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestReadPackages(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "packages.yaml")
	if _, _, err := ReadPackages(path); err == nil {
		t.Error("a missing file was accepted")
	}
	writeFile(t, path, "packages:\n  - ref: ''\n")
	if _, _, err := ReadPackages(path); err == nil || !strings.Contains(err.Error(), path) {
		t.Errorf("a bad file: %v, want an error naming the file", err)
	}
	body := "packages:\n  - ref: " + goRef + "\n"
	writeFile(t, path, body)
	refs, b, err := ReadPackages(path)
	if err != nil || !slices.Equal(refs, []string{goRef}) || string(b) != body {
		t.Errorf("ReadPackages = %v, %q, %v", refs, b, err)
	}
	writeFile(t, path, "packages: []\n#"+strings.Repeat("x", MaxPackagesFile))
	if _, _, err := ReadPackages(path); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Errorf("an oversized file: %v", err)
	}
}

// FollowPackages sets each new valid version of the file, skips a broken one
// (keeping what was set), and picks up the fix.
func TestFollowPackages(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "packages.yaml")
	first := "packages:\n  - ref: " + goRef + "\n"
	writeFile(t, path, first)
	sets := make(chan []string, 10)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		FollowPackages(ctx, path, []byte(first), time.Millisecond, func(refs []string) error {
			sets <- refs
			return nil
		})
	}()
	next := func() []string {
		t.Helper()
		select {
		case got := <-sets:
			return got
		case <-time.After(5 * time.Second):
			t.Fatal("no set within 5s")
			return nil
		}
	}

	writeFile(t, path, "packages:\n  - ref: "+goRef+"\n  - ref: "+pyRef+"\n")
	if got := next(); !slices.Equal(got, []string{goRef, pyRef}) {
		t.Errorf("after adding python-service: %v", got)
	}
	// Broken, missing and restored files are TestFollowNext's; here, that
	// a change is read and set, and the loop ends with its context.
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("FollowPackages didn't return when its context ended")
	}
	if len(sets) != 0 {
		t.Errorf("unchanged contents were set again: %v", <-sets)
	}
}

// Each check of a packages file, in a sequence: a change is set; a broken
// or missing file is logged once per distinct problem, never set; the
// contents set last coming back end the problem; a fix is set.
func TestFollowNext(t *testing.T) {
	first := []byte("packages:\n  - ref: " + goRef + "\n")
	both := []byte("packages:\n  - ref: " + goRef + "\n  - ref: " + pyRef + "\n")
	broken := []byte("packages:\n  - ref: ghcr.io/acme/no-tag\n")
	missing := fs.ErrNotExist
	st := follow{path: "packages.yaml", last: first}
	describe := func(s followStep) string {
		switch {
		case s.set:
			return fmt.Sprintf("set %d", len(s.refs))
		case s.problem != nil:
			return "problem: " + s.problem.Error()
		case s.recovered:
			return "recovered"
		}
		return "nothing"
	}
	for i, tc := range []struct {
		b    []byte
		err  error
		want string // describe's output, or its prefix for a problem
	}{
		{first, nil, "nothing"},
		{both, nil, "set 2"},
		{both, nil, "nothing"},
		{broken, nil, "problem: packages file packages.yaml: packages[0]"},
		{broken, nil, "nothing"}, // the same problem isn't logged again
		{nil, missing, "problem: file does not exist"},
		{nil, missing, "nothing"},
		{both, nil, "recovered"}, // back to what was set: nothing to set
		{both, nil, "nothing"},
		{broken, nil, "problem: packages file packages.yaml: packages[0]"},
		{first, nil, "set 1"},                                              // a fix sets, and ends the problem
		{broken, nil, "problem: packages file packages.yaml: packages[0]"}, // so the next is logged again
	} {
		var step followStep
		st, step = st.next(tc.b, tc.err)
		if got := describe(step); !strings.HasPrefix(got, tc.want) {
			t.Errorf("check %d: %s, want %s", i, got, tc.want)
		}
	}
}
