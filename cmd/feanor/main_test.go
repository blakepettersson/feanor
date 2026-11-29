package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/blakepettersson/feanor/internal/gitprovider"
	"github.com/blakepettersson/feanor/internal/templates"
	"github.com/blakepettersson/feanor/internal/templatise"
)

// These cases never reach a running server: they stop at flag parsing or
// validation. The e2e tests run `feanor serve` for real.
func TestCLI(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		wantOut string // exact stdout; "" when an error is expected
		wantErr string // substring; "" for success
	}{
		{args: []string{"version"}, wantOut: "dev\n"},
		{args: []string{"serve", "--transport", "bogus"}, wantErr: `unknown --transport "bogus": want stdio or http`},
		{args: []string{"serve", "--provider", "nope"}, wantErr: `unknown kind "nope", want local, github or client`},
		{args: []string{"serve", "-transport", "http"}, wantErr: "(did you mean --transport?)"},
		{args: []string{"serve", "extra"}, wantErr: `unknown command "extra"`},
		{args: []string{"serv"}, wantErr: `unknown command "serv" (did you mean "serve"?)`},
		// Single-dash server flags without `serve`, as in older MCP client configs.
		{args: []string{"-transport", "stdio", "-templates", "x"}, wantErr: "feanor serve --transport ..."},
		{args: []string{"--transport", "http"}, wantErr: "feanor serve --transport ..."},
		{args: []string{"stdio"}, wantErr: `unknown command "stdio"; see feanor --help`},
		{args: nil, wantErr: "no command given: run `feanor serve`"},
		{args: []string{"--version"}, wantOut: "feanor version dev\n"},
		{args: []string{"--bogus"}, wantErr: "unknown flag: --bogus"},
		{args: []string{"serve", "--provider", "github"}, wantErr: "needs GITHUB_TOKEN"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			t.Setenv("GITHUB_TOKEN", "")
			var out bytes.Buffer
			cmd := newRootCmd()
			cmd.SetArgs(tc.args)
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			err := cmd.Execute()
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("error = %v, want it to contain %q", err, tc.wantErr)
			}
			if tc.wantErr == "" && out.String() != tc.wantOut {
				t.Errorf("stdout = %q, want %q", out.String(), tc.wantOut)
			}
		})
	}
}

// A plain flag typo gets no hint: the error alone is clear.
func TestCLINoHintForUnknownLongFlag(t *testing.T) {
	cmd := newRootCmd()
	cmd.SetArgs([]string{"serve", "--bogus"})
	err := cmd.Execute()
	if err == nil || err.Error() != "unknown flag: --bogus" {
		t.Errorf("error = %v", err)
	}
}

func TestCLINoServeHintForNonServeFlag(t *testing.T) {
	cmd := newRootCmd()
	cmd.SetArgs([]string{"--bogus"})
	if err := cmd.Execute(); err == nil || strings.Contains(err.Error(), "serve") {
		t.Errorf("error = %v, want no serve hint", err)
	}
}

func TestAllowListIsCleaned(t *testing.T) {
	for _, tc := range []struct {
		in   []string
		want []string
	}{
		{[]string{"a", " b"}, []string{"a", "b"}},
		{[]string{"a", ""}, []string{"a"}},
		{[]string{""}, []string{}},
	} {
		o := serveOptions{transport: "stdio", providers: []string{"local"}, allowed: tc.in}
		if err := o.validate(); err != nil {
			t.Fatal(err)
		}
		if strings.Join(o.allowed, "|") != strings.Join(tc.want, "|") || len(o.allowed) != len(tc.want) {
			t.Errorf("%q -> %q, want %q", tc.in, o.allowed, tc.want)
		}
	}
}

// A single-dash group that isn't a flag gets no "did you mean".
func TestCLINoHintForNonFlagGroup(t *testing.T) {
	cmd := newRootCmd()
	cmd.SetArgs([]string{"serve", "-xyz"})
	if err := cmd.Execute(); err == nil || strings.Contains(err.Error(), "did you mean") {
		t.Errorf("error = %v, want no hint", err)
	}
}

func TestGitHubAPIMustBeHTTPS(t *testing.T) {
	for _, tc := range []struct {
		api string
		ok  bool
	}{
		{"https://api.github.com", true},
		{"https://ghe.example.com/api/v3", true},
		{"http://localhost:8080", true},
		{"http://127.0.0.1:9000", true},
		{"http://[::1]:9000", true},
		{"http://ghe.example.com/api/v3", false},
		{"http://localhost.evil.example", false},
		{"ftp://api.github.com", false},
		{"api.github.com", false},
	} {
		o := serveOptions{
			getenv: tokens, transport: "http", addr: ":8080", providers: []string{"github"}, githubAPI: tc.api,
			templateRefs: []string{"registry.test/acme/svc:1"}, allowUnsigned: true, resolveInterval: time.Minute,
		}
		if err := o.validate(); (err == nil) != tc.ok {
			t.Errorf("%s: err = %v, want ok=%v", tc.api, err, tc.ok)
		}
	}
}

func TestServeAddrDefaultsToLoopback(t *testing.T) {
	if got := newServeCmd().Flags().Lookup("addr").DefValue; got != "127.0.0.1:8080" {
		t.Errorf("--addr default = %q", got)
	}
}

// run executes the CLI and returns stdout and the error.
func run(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	cmd := newRootCmd()
	cmd.SetArgs(args)
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	err := cmd.Execute()
	return out.String(), err
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestTemplatesValidate(t *testing.T) {
	// The bundled templates must always validate.
	if out, err := run(t, "templates", "validate", "../../templates"); err != nil || !strings.Contains(out, "ok   ../../templates/go-service") {
		t.Fatalf("bundled templates: %v\n%s", err, out)
	}

	root := t.TempDir()
	writeFile(t, filepath.Join(root, "good", "feanor.yaml"), "name: good\nversion: 1.0.0\nrepo: {name: x}\n")
	writeFile(t, filepath.Join(root, "good", "files", "README.md.tmpl"), "# {{ ._template.name }}\n")
	writeFile(t, filepath.Join(root, "good", "files", "docs", "{{ ._template.name }}.md"), "x")
	writeFile(t, filepath.Join(root, "warned", "feanor.yaml"), "name: warned\nversion: 1.0.0\nrepo: {name: \"{{ .name }}\"}\ninputs:\n  - {name: name, type: string, default: demo}\n")
	writeFile(t, filepath.Join(root, "warned", "files", "{{ .name }}.txt"), "x")
	writeFile(t, filepath.Join(root, "typo", "feanor.yaml"), "name: typo\nversion: 1.0.0\nrepo: {name: \"{{ .naame }}\"}\n")
	writeFile(t, filepath.Join(root, "typo", "files", "x"), "x")
	// A duplicate that also fails Check: the duplicate must still be reported.
	writeFile(t, filepath.Join(root, "zz-dup", "feanor.yaml"), "name: good\nversion: v1.0.0\nrepo: {name: \"{{ .naame }}\"}\n")
	writeFile(t, filepath.Join(root, "zz-dup", "files", "x"), "x")
	writeFile(t, filepath.Join(root, "not-a-template", "notes.txt"), "ignored")

	out, err := run(t, "templates", "validate", root)
	if err == nil || err.Error() != "2 of 4 templates failed validation" {
		t.Errorf("error = %v", err)
	}
	for _, want := range []string{
		"ok   " + filepath.Join(root, "good"),
		"FAIL " + filepath.Join(root, "typo"), `no entry for key "naame"`,
		"FAIL " + filepath.Join(root, "zz-dup"), "also defined in",
		// A warning doesn't fail the template.
		"ok   " + filepath.Join(root, "warned"), `warning: input "name" is used in the path {{ .name }}.txt but has no pattern`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if n := strings.Count(out, "warning:"); n != 1 {
		t.Errorf("%d warnings, want 1 (only warned's):\n%s", n, out)
	}

	// A single template directory works too.
	if _, err := run(t, "templates", "validate", filepath.Join(root, "good")); err != nil {
		t.Errorf("single dir: %v", err)
	}
	if _, err := run(t, "templates", "validate", filepath.Join(root, "not-a-template")); err == nil || !strings.Contains(err.Error(), "no templates in") {
		t.Errorf("empty dir: %v", err)
	}
	// Every argument must contribute templates, not just one of them.
	if _, err := run(t, "templates", "validate", filepath.Join(root, "good"), filepath.Join(root, "not-a-template")); err == nil || !strings.Contains(err.Error(), "no templates in "+filepath.Join(root, "not-a-template")) {
		t.Errorf("one empty argument among several: %v", err)
	}
	if _, err := run(t, "templates", "validate", filepath.Join(root, "good", "feanor.yaml")); err == nil || !strings.Contains(err.Error(), "is a file: pass the template's directory") {
		t.Errorf("file argument: %v", err)
	}
}

func TestTemplatesRender(t *testing.T) {
	tpl := "../../templates/go-service"
	out, err := run(t, "templates", "render", tpl, "--set", "name=demo", "--set", "owner=platform", "--set", "with_docker=false")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"repo:   demo (private)", "team-platform", "teams:  platform:maintain", "main.go", ".feanor/answers.json"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Dockerfile") {
		t.Errorf("condition ignored:\n%s", out)
	}

	dir := t.TempDir()
	out, err = run(t, "templates", "render", tpl, "--set", "name=demo", "--set", "owner=platform", "--set", "description=a, b and c", "--out", dir)
	if err != nil {
		t.Fatal(err)
	}
	// The local provider can't give teams access; the CLI passes that on.
	if !strings.Contains(out, "warning: team access (platform:maintain)") {
		t.Errorf("--out output lacks the team warning:\n%s", out)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "demo", "go.mod")); err != nil || !strings.Contains(string(b), "module github.com/your-org/demo") {
		t.Errorf("go.mod: %s %v", b, err)
	}

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--set", "name"}, `--set "name": want key=value`},
		{[]string{"--set", "name=Bad", "--set", "colour=red"}, `colour: unknown input`},
		{[]string{"--set", "name=demo"}, "owner: required"},
	} {
		if _, err := run(t, append([]string{"templates", "render", tpl}, tc.args...)...); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: error %v, want %q", tc.args, err, tc.want)
		}
	}
}

func TestTemplatesRenderCompare(t *testing.T) {
	root := t.TempDir()
	tpl, src := filepath.Join(root, "tpl"), filepath.Join(root, "src")
	writeFile(t, filepath.Join(tpl, "feanor.yaml"), "name: svc\nversion: 0.1.0\nrepo: {name: \"{{ .name }}\"}\ninputs:\n"+
		"  - {name: name, type: string, required: true}\n  - {name: port, type: int, default: 8080}\n  - {name: docs, type: bool, default: true}\n")
	writeFile(t, filepath.Join(tpl, "files", "README.md.tmpl"), "# {{ .name }}\nport {{ .port }}\nBillingApi client\n")
	// Not a git repository: every file is compared.
	writeFile(t, filepath.Join(src, "README.md"), "# billing-api\nport 8081\nBillingApi client\n")
	args := []string{"templates", "render", tpl, "--set", "name=billing-api", "--set", "port=8081", "--set", "docs=true", "--compare", src}

	// The template reproduces the source, but left one spelling of name in.
	out, err := run(t, args...)
	if err == nil || err.Error() != "the leak check (1 leak) failed" {
		t.Errorf("error = %v", err)
	}
	for _, want := range []string{"not a git repository", "round trip: ok", "with name=zq-name-id, port=8082", `README.md:3  "BillingApi" (name)`} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}

	// Acknowledged, it passes; as JSON, by wire name.
	out, err = run(t, append(args, "--keep", "BillingApi:*.md", "--json")...)
	if err != nil {
		t.Fatalf("with --keep: %v\n%s", err, out)
	}
	var rep struct {
		Git       bool `json:"git"`
		RoundTrip struct {
			OK bool `json:"ok"`
		} `json:"round_trip"`
		LeakCheck struct {
			OK      bool              `json:"ok"`
			Kept    int               `json:"kept"`
			Samples map[string]string `json:"samples"`
		} `json:"leak_check"`
		Counts map[string]int `json:"counts"`
	}
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if rep.Git || !rep.RoundTrip.OK || !rep.LeakCheck.OK || rep.LeakCheck.Kept != 1 || rep.LeakCheck.Samples["port"] != "8082" || rep.Counts["leaks"] != 0 {
		t.Errorf("report = %+v", rep)
	}

	// A source the template doesn't reproduce.
	writeFile(t, filepath.Join(src, "README.md"), "# billing-api\nport 9090\nBillingApi client\n")
	writeFile(t, filepath.Join(src, "main.go"), "package main\n")
	out, err = run(t, append(args, "--keep", "BillingApi:*.md")...)
	if err == nil || err.Error() != "the round trip (1 lost, 0 extra, 1 changed) failed" {
		t.Errorf("error = %v", err)
	}
	for _, want := range []string{"lost     main.go", "changed  README.md: line 2", `source:   "port 9090\n"`, `rendered: "port 8081\n"`} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}

	// An int given with a leading zero is looked for as the template prints it.
	writeFile(t, filepath.Join(src, "README.md"), "# billing-api\nport 8081\nBillingApi client\n")
	if err := os.Remove(filepath.Join(src, "main.go")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(tpl, "files", "PORT.tmpl"), "8081\n")
	writeFile(t, filepath.Join(src, "PORT"), "8081\n")
	zeroArgs := []string{"templates", "render", tpl, "--set", "name=billing-api", "--set", "port=08081", "--compare", src, "--keep", "BillingApi:*.md"}
	out, err = run(t, zeroArgs...)
	if err == nil || !strings.Contains(out, `PORT:1  "8081" (port)`) {
		t.Errorf("leading zero: %v\n%s", err, out)
	}
	if err := os.Remove(filepath.Join(tpl, "files", "PORT.tmpl")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(src, "PORT")); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"templates", "render", tpl, "--set", "name=x", "--keep", "a:b"}, "need --compare"},
		{append(slices.Clone(args), "--out", root), "drop --out"},
		{append(slices.Clone(args), "--sample", "owner=x"), "only inputs given with --set"},
		{append(slices.Clone(args), "--sample", "docs=false"), "doesn't vary bool"},
		{append(slices.Clone(args), "--sample", "name=my-billing-api"), "a spelling of the original value"},
		// The made-up value zq-name-id contains this one.
		{[]string{"templates", "render", tpl, "--set", "name=zq", "--compare", src}, "pass --sample name=VALUE"},
		{append(slices.Clone(args), "--keep", "BillingApi"), "want VALUE:PATH"},
	} {
		if _, err := run(t, tc.args...); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: error %v, want %q", tc.args[len(tc.args)-2:], err, tc.want)
		}
	}

	// Every bundled template reproduces a project made from it, which is a
	// git repository.
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	entries, err := os.ReadDir("../../templates")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join("../../templates", e.Name())
		set := []string{"--set", "name=ledger", "--set", "owner=payments", "--set", "description=Keeps the books"}
		made := t.TempDir()
		if out, err := run(t, append([]string{"templates", "render", dir, "--out", made}, set...)...); err != nil {
			t.Fatalf("%s: %v\n%s", e.Name(), err, out)
		}
		out, err := run(t, append([]string{"templates", "render", dir, "--compare", filepath.Join(made, "ledger")}, set...)...)
		if err != nil || !strings.Contains(out, "its tracked files (git)") || !strings.Contains(out, "round trip: ok") {
			t.Errorf("%s: %v\n%s", e.Name(), err, out)
		}
	}
}

func TestTemplatesInit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git: projects made with --out aren't repositories")
	}
	// A project made from each bundled template becomes a template again,
	// and both checks pass on it.
	entries, err := os.ReadDir("../../templates")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		root := t.TempDir()
		set := []string{"--set", "name=ledger", "--set", "owner=payments", "--set", "description=Keeps the books"}
		if out, err := run(t, append([]string{"templates", "render", filepath.Join("../../templates", e.Name()), "--out", root}, set...)...); err != nil {
			t.Fatalf("%s: %v\n%s", e.Name(), err, out)
		}
		src, tpl := filepath.Join(root, "ledger"), filepath.Join(root, "tpl")
		args := []string{"templates", "init", src, tpl, "--name", "ledger-svc", "--replace", "ledger=name", "--replace", "payments=owner", "--replace", "Keeps the books=description"}
		out, err := run(t, args...)
		if err != nil || !strings.Contains(out, "round trip: ok") || !strings.Contains(out, ": ok\n") {
			t.Errorf("%s: %v\n%s", e.Name(), err, out)
		}
		// Without a --replace, the project's answers suggest them; with
		// only name, the report lists the rest.
		if _, err := run(t, "templates", "init", src, filepath.Join(root, "none"), "--name", "x"); err == nil || !strings.Contains(err.Error(), "its answers suggest --replace ledger=name") || !strings.Contains(err.Error(), "--replace 'Keeps the books=description'") {
			t.Errorf("%s: no --replace: %v", e.Name(), err)
		}
		if out, _ := run(t, "templates", "init", src, filepath.Join(root, "nameonly"), "--name", "x", "--replace", "ledger=name"); !strings.Contains(out, "its answers suggest --replace 'Keeps the books=description'") || strings.Contains(out, "ledger=name") {
			t.Errorf("%s: suggestions in the report:\n%s", e.Name(), out)
		}
		// The template validates like any other.
		if out, err := run(t, "templates", "validate", tpl); err != nil {
			t.Errorf("%s: validate: %v\n%s", e.Name(), err, out)
		}
		// render --compare takes the values from the sidecar.
		if out, err := run(t, "templates", "render", tpl, "--compare", src); err != nil || !strings.Contains(out, "round trip: ok") {
			t.Errorf("%s: render --compare from the sidecar: %v\n%s", e.Name(), err, out)
		}
		// A rerun replaces it whole: without owner, there's no owner input.
		if out, err := run(t, "templates", "init", src, tpl, "--name", "ledger-svc", "--replace", "ledger=name"); err != nil {
			t.Errorf("%s: rerun: %v\n%s", e.Name(), err, out)
		}
		if b, err := os.ReadFile(filepath.Join(tpl, "feanor.yaml")); err != nil || strings.Contains(string(b), "owner") {
			t.Errorf("%s: rerun kept the old manifest: %v\n%s", e.Name(), err, b)
		}
		// Answers that don't parse only lose the suggestions.
		writeFile(t, filepath.Join(src, ".feanor", "answers.json"), "{")
		if out, err := run(t, "templates", "init", src, filepath.Join(root, "badanswers"), "--name", "x", "--replace", "ledger=name"); err != nil || strings.Contains(out, "suggest") {
			t.Errorf("%s: unreadable answers: %v\n%s", e.Name(), err, out)
		}
		if _, err := run(t, "templates", "init", src, filepath.Join(root, "badanswers2"), "--name", "x"); err == nil || !strings.Contains(err.Error(), "no suggestions") {
			t.Errorf("%s: unreadable answers, no --replace: %v", e.Name(), err)
		}
	}

	root := t.TempDir()
	writeFile(t, filepath.Join(root, "src", "README.md"), "# billing-api\n")
	writeFile(t, filepath.Join(root, "src.init.json"), "{}")
	writeFile(t, root+".init.json", "{}")
	writeFile(t, filepath.Join(root, "mine", "notes.txt"), "keep me")
	// A link to SRC: an OUT under it is inside SRC however it is spelled.
	if err := os.Symlink(filepath.Join(root, "src"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	// A link into a directory below SRC: OUT's own ancestors never name SRC.
	writeFile(t, filepath.Join(root, "src", "sub", "notes.txt"), "billing-api\n")
	if err := os.Symlink(filepath.Join(root, "src", "sub"), filepath.Join(root, "sublink")); err != nil {
		t.Fatal(err)
	}
	type refusal struct {
		args []string
		want string
	}
	refusals := []refusal{
		{[]string{filepath.Join(root, "src"), filepath.Join(root, "mine"), "--name", "x", "--replace", "billing-api=name"}, "already exists"},
		{[]string{filepath.Join(root, "src"), filepath.Join(root, "new"), "--name", "x", "--replace", "billing-api"}, "want VALUE=INPUT"},
		{[]string{filepath.Join(root, "src"), filepath.Join(root, "new"), "--name", "x", "--replace", "billing-api=owner"}, "for the input name"},
		{[]string{filepath.Join(root, "src"), filepath.Join(root, "new"), "--replace", "billing-api=name"}, `"name" not set`},
		{[]string{filepath.Join(root, "nope"), filepath.Join(root, "new"), "--name", "x", "--replace", "billing-api=name"}, filepath.Join(root, "nope") + " doesn't exist"},
		// Overlaps are refused even where a sidecar would let a rerun replace OUT.
		{[]string{filepath.Join(root, "src"), filepath.Join(root, "src"), "--name", "x", "--replace", "billing-api=name"}, "overlap"},
		{[]string{filepath.Join(root, "src"), filepath.Join(root, "src", "tpl"), "--name", "x", "--replace", "billing-api=name"}, "overlap"},
		{[]string{filepath.Join(root, "src"), root, "--name", "x", "--replace", "billing-api=name"}, "overlap"},
		{[]string{filepath.Join(root, "src"), filepath.Join(root, "link", "tpl"), "--name", "x", "--replace", "billing-api=name"}, "overlap"},
		{[]string{filepath.Join(root, "src"), filepath.Join(root, "sublink", "tpl"), "--name", "x", "--replace", "billing-api=name"}, "overlap"},
	}
	// On a case-insensitive filesystem (macOS's default), SRC spelled in
	// upper case is SRC, so an OUT under it is inside SRC too.
	upper := filepath.Join(root, "SRC")
	if a, errA := os.Stat(upper); errA == nil {
		if b, errB := os.Stat(filepath.Join(root, "src")); errB == nil && os.SameFile(a, b) {
			refusals = append(refusals, refusal{[]string{filepath.Join(root, "src"), filepath.Join(upper, "tpl"), "--name", "x", "--replace", "billing-api=name"}, "overlap"})
		}
	}
	for _, tc := range refusals {
		if _, err := run(t, append([]string{"templates", "init"}, tc.args...)...); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: %v, want %q", tc.args[2:], err, tc.want)
		}
	}
	// A likely secret refuses, before anything is written; --allow-file lets
	// the file through, and the report says so.
	writeFile(t, filepath.Join(root, "withenv", "README.md"), "# billing-api\n")
	writeFile(t, filepath.Join(root, "withenv", ".env"), "DB_PASSWORD=hunter2\n")
	secretArgs := []string{"templates", "init", filepath.Join(root, "withenv"), filepath.Join(root, "envtpl"), "--name", "x", "--replace", "billing-api=name"}
	if _, err := run(t, secretArgs...); err == nil || !strings.Contains(err.Error(), ".env  file-name") || !strings.Contains(err.Error(), "--allow-file PATH") {
		t.Errorf("a .env: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "envtpl")); !os.IsNotExist(err) {
		t.Errorf("a refused init wrote the template: %v", err)
	}
	out, err := run(t, append(secretArgs, "--allow-file", ".env", "--json")...)
	if err != nil || !strings.Contains(out, `"allowed_secrets": [`) || !strings.Contains(out, `"path": ".env"`) || !strings.Contains(out, `"allowed_secrets": 1`) {
		t.Errorf("--allow-file: %v\n%s", err, out)
	}

	if b, err := os.ReadFile(filepath.Join(root, "mine", "notes.txt")); err != nil || string(b) != "keep me" {
		t.Errorf("a directory init didn't make was touched: %q, %v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(root, "src", "README.md")); err != nil || string(b) != "# billing-api\n" {
		t.Errorf("an overlapping OUT touched SRC: %q, %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(root, "src", "tpl")); !os.IsNotExist(err) {
		t.Errorf("an OUT inside SRC was written: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "new")); !os.IsNotExist(err) {
		t.Errorf("a refused init wrote something: %v", err)
	}
}

func TestInitReportPathsOnly(t *testing.T) {
	src := &templatise.Source{Files: map[string]templatise.File{
		"README.md":               {Content: []byte("# billing-api\n")},
		"deploy/eu-west/conf.txt": {Content: []byte("plain\n")},
	}}
	plan, err := templatise.PlanInit(src, templatise.InitOptions{Name: "billing", Replacements: []templatise.Replacement{
		{Value: "billing-api", Input: "name", Type: templates.TypeString},
		{Value: "eu-west", Input: "region", Type: templates.TypeString},
	}})
	if err != nil {
		t.Fatal(err)
	}
	view := newInitReport("tpl", "tpl.init.json", plan, compareReport{})
	text := formatInit(view)
	if !strings.Contains(text, `"eu-west" -> {{ .region }}  in paths only`) || strings.Contains(text, `"billing-api" -> {{ .name }}  in paths only`) {
		t.Errorf("text report:\n%s", text)
	}
	b, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		PathsOnly []string `json:"paths_only"`
	}
	if err := json.Unmarshal(b, &got); err != nil || !slices.Equal(got.PathsOnly, []string{"eu-west"}) {
		t.Errorf("paths_only = %v (%v) in %s", got.PathsOnly, err, b)
	}
}

func TestTemplateSourceFlags(t *testing.T) {
	ref := []string{"ghcr.io/acme/templates/svc:1"}
	noDB := func(string) string { return "" }
	withDB := func(k string) string {
		if k == "DATABASE_URL" {
			return "postgres://db/feanor"
		}
		return ""
	}
	for _, tc := range []struct {
		name string
		o    serveOptions
		want string // "" = valid
	}{
		{"refs need a mode", serveOptions{templateRefs: ref, resolveInterval: time.Minute}, "need one of --trust-policy"},
		{"refs with --allow-unsigned", serveOptions{templateRefs: ref, allowUnsigned: true, resolveInterval: time.Minute}, ""},
		{"refs with --trust-policy", serveOptions{templateRefs: ref, trustPolicy: "trust.yaml", resolveInterval: time.Minute}, ""},
		{"not both modes", serveOptions{templateRefs: ref, trustPolicy: "trust.yaml", allowUnsigned: true, resolveInterval: time.Minute}, "need one of --trust-policy"},
		{"file needs a mode", serveOptions{packagesFile: "packages.yaml", resolveInterval: time.Minute}, "need one of --trust-policy"},
		{"file with --allow-unsigned", serveOptions{packagesFile: "packages.yaml", allowUnsigned: true, resolveInterval: time.Minute}, ""},
		{"file with --trust-policy", serveOptions{packagesFile: "packages.yaml", trustPolicy: "trust.yaml", resolveInterval: time.Minute}, ""},
		{"trust policy alone", serveOptions{trustPolicy: "trust.yaml"}, "apply only to template packages"},
		{"allow-unsigned alone", serveOptions{allowUnsigned: true}, "apply only to template packages"},
		// With DATABASE_URL and no source flag, the package list in the
		// database is the source, a package source like the others.
		{"database mode needs a mode", serveOptions{getenv: withDB, resolveInterval: time.Minute}, "package list in the database, which needs one of --trust-policy"},
		{"database mode with --allow-unsigned", serveOptions{getenv: withDB, allowUnsigned: true, resolveInterval: time.Minute}, ""},
		{"database mode with --trust-policy", serveOptions{getenv: withDB, trustPolicy: "trust.yaml", resolveInterval: time.Minute}, ""},
		{"database mode interval must be positive", serveOptions{getenv: withDB, allowUnsigned: true}, "must be positive"},
		{"a directory despite DATABASE_URL", serveOptions{getenv: withDB, templatesSet: true}, ""},
		{"a directory with a trust flag despite DATABASE_URL", serveOptions{getenv: withDB, templatesSet: true, allowUnsigned: true}, "apply only to template packages"},
		{"a file despite DATABASE_URL", serveOptions{getenv: withDB, packagesFile: "packages.yaml", allowUnsigned: true, resolveInterval: time.Minute}, ""},
		{"cache dir without packages", serveOptions{cacheDir: "/cache"}, "--cache-dir and --no-cache apply only"},
		{"no-cache without packages", serveOptions{noCache: true}, "--cache-dir and --no-cache apply only"},
		{"cache dir and no-cache", serveOptions{packagesFile: "packages.yaml", allowUnsigned: true, resolveInterval: time.Minute, cacheDir: "/cache", noCache: true}, "choose one: --cache-dir or --no-cache"},
		{"file with a cache dir", serveOptions{packagesFile: "packages.yaml", allowUnsigned: true, resolveInterval: time.Minute, cacheDir: "/cache"}, ""},
		{"file with no cache", serveOptions{packagesFile: "packages.yaml", allowUnsigned: true, resolveInterval: time.Minute, noCache: true}, ""},
		{"templates and refs", serveOptions{templateRefs: ref, allowUnsigned: true, resolveInterval: time.Minute, templatesSet: true}, "choose one template source"},
		{"templates and file", serveOptions{packagesFile: "packages.yaml", allowUnsigned: true, resolveInterval: time.Minute, templatesSet: true}, "choose one template source"},
		{"refs and file", serveOptions{templateRefs: ref, packagesFile: "packages.yaml", allowUnsigned: true, resolveInterval: time.Minute}, "choose one template source"},
		{"interval must be positive", serveOptions{templateRefs: ref, allowUnsigned: true}, "must be positive"},
		{"file interval must be positive", serveOptions{packagesFile: "packages.yaml", allowUnsigned: true}, "must be positive"},
	} {
		tc.o.transport, tc.o.providers = "stdio", []string{"local"}
		if tc.o.getenv == nil {
			tc.o.getenv = noDB // not the developer's DATABASE_URL
		}
		err := tc.o.validate()
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}
}

func TestTemplatesPushChecksBeforeContactingARegistry(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir()) // not the developer's credentials
	// Port 9 (discard) on loopback: a push that got as far as the registry
	// would fail with a connection error instead of these.
	for _, tc := range []struct {
		ref, want string
	}{
		{"127.0.0.1:9/acme/other", `the repository is named "other" but the template is "go-service"`},
		{"127.0.0.1:9/acme/go-service@sha256:" + strings.Repeat("0", 64), "push to a tag, not a digest"},
	} {
		_, err := run(t, "templates", "push", filepath.Join("..", "..", "templates", "go-service"), tc.ref)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.ref, err, tc.want)
		}
	}
	goService := filepath.Join("..", "..", "templates", "go-service")
	// A --packages under a file can't be written, and is refused first.
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := run(t, "templates", "push", goService, "127.0.0.1:9/acme/go-service", "--packages", filepath.Join(file, "packages.yaml"))
	if err == nil || !strings.Contains(err.Error(), "--packages") || strings.Contains(err.Error(), "127.0.0.1:9") {
		t.Errorf("--packages under a file: %v", err)
	}
	// So is a packages file that doesn't parse: push won't rewrite it.
	broken := filepath.Join(t.TempDir(), "packages.yaml")
	if err := os.WriteFile(broken, []byte("packages:\n  - ref: ghcr.io/acme/no-tag\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = run(t, "templates", "push", goService, "127.0.0.1:9/acme/go-service", "--packages", broken)
	if err == nil || !strings.Contains(err.Error(), "packages[0]") || strings.Contains(err.Error(), "127.0.0.1:9") {
		t.Errorf("--packages naming a broken file: %v", err)
	}
	// A missing directory is made before the push (which then fails here,
	// with no registry), and an empty file is fine.
	missing := filepath.Join(t.TempDir(), "deploy", "feanor")
	_, err = run(t, "templates", "push", goService, "127.0.0.1:9/acme/go-service", "--packages", filepath.Join(missing, "packages.yaml"))
	if info, statErr := os.Stat(missing); statErr != nil || !info.IsDir() || err == nil || !strings.Contains(err.Error(), "127.0.0.1:9") {
		t.Errorf("--packages into a missing directory: %v (dir: %v)", err, statErr)
	}
	if _, err = run(t, "templates", "push", goService, "127.0.0.1:9/acme/go-service", "--packages", file); err == nil || !strings.Contains(err.Error(), "127.0.0.1:9") {
		t.Errorf("--packages naming an empty file: %v, want it to get as far as the registry", err)
	}
	// A template that fails its checks makes no directory.
	bad := filepath.Join(t.TempDir(), "made")
	if _, err := run(t, "templates", "push", t.TempDir(), "127.0.0.1:9/acme/go-service", "--packages", filepath.Join(bad, "packages.yaml")); err == nil {
		t.Error("pushed an empty template")
	}
	if _, err := os.Stat(bad); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a failed push left %s: %v", bad, err)
	}
	// Nor is a --packages that is itself a directory.
	_, err = run(t, "templates", "push", goService, "127.0.0.1:9/acme/go-service", "--packages", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "is a directory") {
		t.Errorf("--packages naming a directory: %v", err)
	}
	if _, err := run(t, "templates", "push", goService, "127.0.0.1:9/acme/go-service", "--tag-only"); err == nil || !strings.Contains(err.Error(), "needs --packages") {
		t.Errorf("--tag-only alone: %v", err)
	}
}

func TestProviderSpecs(t *testing.T) {
	for _, tc := range []struct {
		name    string
		flags   []string
		org     string // --github-org
		want    []providerSpec
		wantErr string
	}{
		{"default", []string{"local"}, "", []providerSpec{{name: "local", kind: "local"}}, ""},
		{
			"old single github flags still work",
			[]string{"github"},
			"acme",
			[]providerSpec{{name: "github", kind: "github", org: "acme", api: "https://api.github.com", tokenEnv: "GITHUB_TOKEN"}},
			"",
		},
		{
			"several, named",
			[]string{"local", "work=github,org=acme-internal,token-env=WORK_TOKEN", "github,org=acme"},
			"",
			[]providerSpec{
				{name: "local", kind: "local"},
				{name: "work", kind: "github", org: "acme-internal", api: "https://api.github.com", tokenEnv: "WORK_TOKEN"},
				{name: "github", kind: "github", org: "acme", api: "https://api.github.com", tokenEnv: "GITHUB_TOKEN"},
			},
			"",
		},
		{"unknown kind", []string{"gitlab"}, "", nil, `unknown kind "gitlab"`},
		{"bad name", []string{"Work=github"}, "", nil, "lowercase letters"},
		{"duplicate name", []string{"github", "github,org=x"}, "", nil, "used twice"},
		{"unknown setting", []string{"github,orgs=acme"}, "", nil, `"orgs=acme" isn't a setting`},
		{"local takes no settings", []string{"local,root=/x"}, "", nil, "takes no settings"},
		{"missing token", []string{"github,token-env=EMPTY_TOKEN"}, "", nil, "needs EMPTY_TOKEN set"},
		{"plain http to a remote API", []string{"github,api=http://ghe.example.com"}, "", nil, "must be https"},
		{
			"plain http on loopback is fine",
			[]string{"github,api=http://127.0.0.1:9000"},
			"",
			[]providerSpec{{name: "github", kind: "github", api: "http://127.0.0.1:9000", tokenEnv: "GITHUB_TOKEN"}},
			"",
		},
	} {
		o := serveOptions{getenv: tokens, providers: tc.flags, githubOrg: tc.org, githubAPI: "https://api.github.com"}
		got, err := o.providerSpecs()
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%s: err = %v, want %q", tc.name, err, tc.wantErr)
			}
			continue
		}
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("%s: %+v, %v; want %+v", tc.name, got, err, tc.want)
		}
	}
}

func TestBuildProvidersDefaultIsFirst(t *testing.T) {
	o := serveOptions{getenv: tokens, outDir: t.TempDir(), localRoots: []string{"/code"}}
	got, def := o.buildProviders([]providerSpec{{name: "work", kind: "github", org: "acme", tokenEnv: "WORK_TOKEN"}, {name: "local", kind: "local"}}, nil)
	if def != "work" || len(got) != 2 {
		t.Errorf("default %q, providers %v", def, got)
	}
	// The token comes from the variable the provider names, through getenv.
	if g, ok := got["work"].(gitprovider.GitHub); !ok || g.Token != "tok-work" || g.Org != "acme" {
		t.Errorf("work = %+v", got["work"])
	}
	if l, ok := got["local"].(gitprovider.Local); !ok || l.Root != o.outDir || !slices.Equal(l.Roots, []string{"/code"}) {
		t.Errorf("local = %+v", got["local"])
	}
}

func TestLocalProviderOnlyOnLoopback(t *testing.T) {
	for _, tc := range []struct {
		transport, addr string
		providers       []string
		allow           bool
		ok              bool
	}{
		{"http", "127.0.0.1:8080", []string{"local"}, false, true},
		{"http", "[::1]:8080", []string{"local"}, false, true},
		{"http", "localhost:8080", []string{"local"}, false, true},
		{"stdio", ":8080", []string{"local"}, false, true},
		{"http", ":8080", []string{"local"}, false, false},
		{"http", "0.0.0.0:8080", []string{"laptop=local"}, false, false},
		{"http", "10.0.0.5:8080", []string{"github", "local"}, false, false},
		{"http", "feanor.corp:8080", []string{"local"}, false, false},
		{"http", ":8080", []string{"local"}, true, true},
		{"http", ":8080", []string{"github"}, false, true},
		// The override alone does nothing, so it is refused.
		{"http", ":8080", []string{"github"}, true, false},
		{"stdio", ":8080", []string{"local"}, true, false},
	} {
		// Packages, so only the providers decide (a template directory has
		// its own rule: TestTemplateDirectoryOnlyOnLoopback).
		o := serveOptions{
			getenv: tokens, transport: tc.transport, addr: tc.addr, providers: tc.providers, allowNetLocal: tc.allow, githubAPI: "https://api.github.com",
			templateRefs: []string{"registry.test/acme/svc:1"}, allowUnsigned: true, resolveInterval: time.Minute,
		}
		err := o.validate()
		if (err == nil) != tc.ok {
			t.Errorf("%s %s %v allow=%v: err = %v, want ok=%v", tc.transport, tc.addr, tc.providers, tc.allow, err, tc.ok)
		}
		// Each refusal has its own reason: a misplaced override, or a
		// local provider beyond loopback.
		want := "listens beyond loopback"
		if tc.allow {
			want = "applies only"
		}
		if err != nil && (!strings.Contains(err.Error(), "--allow-local-on-network") || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s %v allow=%v: the error should name the override and say %q: %v", tc.addr, tc.providers, tc.allow, want, err)
		}
	}
}

// A template directory is a local, unsigned dev mode: a server others can
// reach serves packages.
func TestTemplateDirectoryOnlyOnLoopback(t *testing.T) {
	for _, tc := range []struct {
		transport, addr string
		packages, allow bool
		ok              bool
	}{
		{"stdio", ":8080", false, false, true},
		{"http", "127.0.0.1:8080", false, false, true},
		{"http", "localhost:8080", false, false, true},
		{"http", ":8080", false, false, false},
		{"http", "10.0.0.5:8080", false, false, false},
		{"http", ":8080", false, true, true},   // a container published to localhost
		{"http", ":8080", true, false, true},   // packages: any address
		{"stdio", ":8080", false, true, false}, // the flag is only for http
	} {
		o := serveOptions{
			getenv: tokens, transport: tc.transport, addr: tc.addr, providers: []string{"github"}, allowNetLocal: tc.allow,
			githubAPI: "https://api.github.com", templatesDir: "./templates", resolveInterval: time.Minute,
		}
		if tc.packages {
			o.templateRefs, o.allowUnsigned = []string{"registry.test/acme/svc:1"}, true
		}
		err := o.validate()
		if (err == nil) != tc.ok {
			t.Errorf("%s %s packages=%v allow=%v: err = %v, want ok=%v", tc.transport, tc.addr, tc.packages, tc.allow, err, tc.ok)
		}
		if err != nil && !tc.allow && (!strings.Contains(err.Error(), "local, unsigned dev mode") || !strings.Contains(err.Error(), "--template-ref")) {
			t.Errorf("%s: the error should say why and point at packages: %v", tc.addr, err)
		}
		if err != nil && tc.allow && !strings.Contains(err.Error(), "--allow-local-on-network applies only with --transport http") {
			t.Errorf("%s %s: err = %v, want the flag refused", tc.transport, tc.addr, err)
		}
	}
}

// With no template flag, the refusal says the directory is the default
// rather than one the caller chose.
func TestTemplateDirectoryRefusalNamesDefault(t *testing.T) {
	for _, set := range []bool{false, true} {
		o := serveOptions{
			getenv: tokens, transport: "http", addr: ":8080", providers: []string{"github"}, githubAPI: "https://api.github.com",
			templatesDir: "./tpl", templatesSet: set,
		}
		err := o.validate()
		if err == nil {
			t.Fatalf("set=%v: want refused", set)
		}
		if got := strings.Contains(err.Error(), "the default, --templates ./tpl"); got == set {
			t.Errorf("set=%v: names the default = %v: %v", set, got, err)
		}
		if !strings.Contains(err.Error(), "--templates ./tpl") {
			t.Errorf("set=%v: should name the directory: %v", set, err)
		}
	}
}

func TestAddrMustBeHostPort(t *testing.T) {
	for _, tc := range []struct {
		transport, addr string
		providers       []string
		ok              bool
	}{
		{"http", "8080", []string{"github"}, false},
		{"http", "8080", []string{"local"}, false},
		{"http", "127.0.0.1", []string{"local"}, false},
		{"http", ":8080", []string{"github"}, true},
		{"stdio", "8080", []string{"local"}, true},
	} {
		o := serveOptions{
			getenv: tokens, transport: tc.transport, addr: tc.addr, providers: tc.providers, githubAPI: "https://api.github.com",
			templateRefs: []string{"registry.test/acme/svc:1"}, allowUnsigned: true, resolveInterval: time.Minute,
		}
		err := o.validate()
		if (err == nil) != tc.ok {
			t.Errorf("%s %s %v: err = %v, want ok=%v", tc.transport, tc.addr, tc.providers, err, tc.ok)
		}
		if err != nil && !strings.Contains(err.Error(), "want host:port") {
			t.Errorf("%s %s: the error should say what --addr wants: %v", tc.transport, tc.addr, err)
		}
	}
}

func TestClientProviderFlags(t *testing.T) {
	for _, tc := range []struct {
		name      string
		transport string
		providers []string
		publicURL string
		insecure  bool
		want      string // "" for ok
	}{
		{"https", "http", []string{"client"}, "https://feanor.corp.example", false, ""},
		{"https with a path", "http", []string{"laptops=client", "local"}, "https://corp.example/feanor/", false, ""},
		{"plain http, allowed", "http", []string{"client"}, "http://127.0.0.1:8090", true, ""},
		{"plain http", "http", []string{"client"}, "http://feanor.corp.example", false, "--insecure-public-url"},
		{"plain http on loopback still needs the flag", "http", []string{"client"}, "http://127.0.0.1:8090", false, "--insecure-public-url"},
		{"no public url", "http", []string{"client"}, "", false, "needs --public-url"},
		{"stdio", "stdio", []string{"client"}, "https://feanor.corp.example", false, "--transport http"},
		{"relative", "http", []string{"client"}, "feanor.corp.example", false, "absolute URL"},
		{"query", "http", []string{"client"}, "https://feanor.corp.example/?x=1", false, "absolute URL"},
		{"ftp", "http", []string{"client"}, "ftp://feanor.corp.example", false, "must be https"},
		{"insecure with https", "http", []string{"client"}, "https://feanor.corp.example", true, "applies only to an http"},
		{"public url without a client provider", "http", []string{"local"}, "https://feanor.corp.example", false, "apply only to a client provider"},
		{"delivery flags without a client provider", "http", []string{"local"}, "", false, "--draft-ttl apply only"},
		{"client takes no settings", "http", []string{"client,ttl=1h"}, "https://feanor.corp.example", false, "--public-url, --delivery-ttl"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := serveOptions{
				transport: tc.transport, addr: "127.0.0.1:8080", providers: tc.providers, publicURL: tc.publicURL,
				insecurePublic: tc.insecure, deliveryTTL: time.Hour, maxDeliveries: 10, draftTTL: time.Hour, githubAPI: "https://api.github.com",
				deliverySet: tc.name == "delivery flags without a client provider",
			}
			err := o.validate()
			switch {
			case tc.want == "" && err != nil:
				t.Errorf("unexpected error: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Errorf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

// The delivery flags have defaults, so only an explicit one is refused
// without a client provider; this goes through the flag parsing that sets
// deliverySet. Without either flag the defaults must not be refused.
func TestDeliveryFlagsNeedAClientProvider(t *testing.T) {
	// An accepted flag starts the server; keep it off any real Postgres.
	t.Setenv("DATABASE_URL", "")
	for _, tc := range []struct {
		flag    string
		refused bool
	}{
		{"--delivery-ttl=2h", true},
		{"--max-deliveries=5", true},
		{"--draft-ttl=48h", true},
		{"", false},
	} {
		// Cancelled, so that if the flag were accepted the server stops
		// at once instead of hanging the test.
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		args := []string{"serve", "--transport", "http", "--addr", "127.0.0.1:0", "--provider", "local", "--out", t.TempDir()}
		if tc.flag != "" {
			args = append(args, tc.flag)
		}
		cmd := newRootCmd()
		cmd.SetArgs(args)
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		err := cmd.ExecuteContext(ctx)
		switch refused := err != nil && strings.Contains(err.Error(), "apply only to a client provider"); {
		case refused != tc.refused:
			t.Errorf("%q: err = %v, want refused=%v", tc.flag, err, tc.refused)
		case !tc.refused && err != nil:
			// Any other failure would also mean the server never started.
			t.Errorf("%q: err = %v, want the server to start", tc.flag, err)
		}
	}
}

func TestLocalRootNeedsALocalProvider(t *testing.T) {
	for _, tc := range []struct {
		providers []string
		ok        bool
	}{
		{[]string{"github"}, false},
		{[]string{"github", "local"}, true},
		{[]string{"laptop=local"}, true},
	} {
		o := serveOptions{getenv: tokens, transport: "stdio", providers: tc.providers, githubAPI: "https://api.github.com", localRoots: []string{"/code"}}
		if err := o.validate(); (err == nil) != tc.ok {
			t.Errorf("%v: err = %v, want ok=%v", tc.providers, err, tc.ok)
		}
	}
}

// The text report says how many let-through secrets it didn't list.
func TestFormatInitAllowedSecretsCapped(t *testing.T) {
	var plan templatise.InitPlan
	for i := range maxListed + 3 {
		plan.AllowedSecrets = append(plan.AllowedSecrets, templatise.Secret{Path: fmt.Sprintf("f%d.ini", i), Rule: "r", Line: 1})
	}
	out := formatInit(newInitReport("out", "out.init.json", plan, compareReport{}))
	if !strings.Contains(out, "… and 3 more let through") || strings.Contains(out, fmt.Sprintf("f%d.ini", maxListed)) {
		t.Errorf("report:\n%s", out)
	}
}

// --exclude leaves files out of the template, and render --compare, from
// the sidecar, leaves them out of the source too, so the round trip holds.
func TestTemplatesInitExclude(t *testing.T) {
	root := t.TempDir()
	src, tpl := filepath.Join(root, "guestbook"), filepath.Join(root, "tpl")
	for p, content := range map[string]string{
		"README.md":                  "# guestbook\n",
		"base/guestbook-deploy.yaml": "name: guestbook\n",
		"personalize.sh":             "echo guestbook\n",
		"docs/shot.png":              "\x89PNG",
		"docs/guide.md":              "the guestbook guide\n",
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(src, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, p), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	out, err := run(t, "templates", "init", src, tpl, "--name", "guestbook-tpl", "--replace", "guestbook=name",
		"--exclude", "personalize.sh", "--exclude", "docs/*.png", "--json")
	if err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	var rep struct {
		Renamed []templatise.Rename `json:"renamed"`
		Check   struct {
			Skipped []templatise.Skip `json:"skipped"`
		} `json:"check"`
	}
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatal(err)
	}
	// The file whose contents were also rewritten is listed as renamed.
	if want := []templatise.Rename{{From: "base/guestbook-deploy.yaml", To: "base/{{ .name }}-deploy.yaml"}}; !slices.Equal(rep.Renamed, want) {
		t.Errorf("renamed = %v, want %v", rep.Renamed, want)
	}
	if len(rep.Check.Skipped) != 2 {
		t.Errorf("skipped = %v, want the two excluded files", rep.Check.Skipped)
	}
	for _, p := range []string{"personalize.sh.tmpl", "personalize.sh", "docs/shot.png"} {
		if _, err := os.Stat(filepath.Join(tpl, "files", p)); err == nil {
			t.Errorf("%s is in the template", p)
		}
	}
	// The files beside an excluded one, and under a directory a glob
	// didn't name, are kept.
	for _, p := range []string{"docs/guide.md.tmpl", "README.md.tmpl"} {
		if _, err := os.Stat(filepath.Join(tpl, "files", p)); err != nil {
			t.Errorf("%s is missing from the template: %v", p, err)
		}
	}
	if out, err := run(t, "templates", "render", tpl, "--compare", src); err != nil || !strings.Contains(out, "round trip: ok") {
		t.Errorf("render --compare from the sidecar: %v\n%s", err, out)
	}
	// Without the sidecar, the excluded files are missing from the
	// template, unless --exclude says so again.
	if err := os.Remove(templatise.SidecarPath(tpl)); err != nil {
		t.Fatal(err)
	}
	set := []string{"--set", "name=guestbook"}
	if out, _ := run(t, append([]string{"templates", "render", tpl, "--compare", src}, set...)...); !strings.Contains(out, "personalize.sh") || strings.Contains(out, "round trip: ok") {
		t.Errorf("render --compare without the excludes didn't miss them:\n%s", out)
	}
	if out, err := run(t, append([]string{"templates", "render", tpl, "--compare", src, "--exclude", "personalize.sh", "--exclude", "docs/*.png"}, set...)...); err != nil {
		t.Errorf("render --compare --exclude: %v\n%s", err, out)
	}
	if _, err := run(t, "templates", "init", src, filepath.Join(root, "bad"), "--name", "x", "--replace", "guestbook=name", "--exclude", "["); err == nil || !strings.Contains(err.Error(), "--exclude") {
		t.Errorf("a bad pattern: %v", err)
	}
}

// A project made by Feanor suggests --input for its bool input, and taking
// every suggestion leaves none, with both checks passing; the sidecar keeps
// the --input values for render --compare.
func TestTemplatesInitInput(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git: projects made with --out aren't repositories")
	}
	root := t.TempDir()
	if out, err := run(t, "templates", "render", "../../templates/go-service", "--out", root,
		"--set", "name=ledger", "--set", "owner=payments", "--set", "description=Keeps the books"); err != nil {
		t.Fatalf("render: %v\n%s", err, out)
	}
	src := filepath.Join(root, "ledger")
	base := []string{"templates", "init", src, "", "--name", "ledger-svc", "--replace", "ledger=name"}
	at := func(dir string, more ...string) []string {
		args := slices.Clone(base)
		args[3] = filepath.Join(root, dir)
		return append(args, more...)
	}
	if out, _ := run(t, at("partial")...); !strings.Contains(out, "--input with_docker:bool=true") {
		t.Fatalf("no --input suggestion:\n%s", out)
	}
	// Without a --replace, the suggestions leave out what --input declared.
	if _, err := run(t, "templates", "init", src, filepath.Join(root, "none"), "--name", "ledger-svc", "--input", "with_docker:bool=true"); err == nil ||
		!strings.Contains(err.Error(), "--replace ledger=name") || strings.Contains(err.Error(), "--input with_docker") {
		t.Errorf("no --replace, with --input: %v", err)
	}
	tpl := filepath.Join(root, "tpl")
	out, err := run(t, at("tpl", "--replace", "payments=owner", "--replace", "Keeps the books=description",
		"--replace", "github.com/your-org=module_prefix", "--replace", "8080=port:int", "--input", "with_docker:bool=true",
		// A value all over the project: --input replaces nothing, so the
		// leak check, here and in compare from the sidecar, keeps it fixed.
		"--input", "replicas:int=1")...)
	if err != nil || strings.Contains(out, "its answers suggest") || !strings.Contains(out, "round trip: ok") {
		t.Fatalf("init with every suggestion: %v\n%s", err, out)
	}
	b, err := os.ReadFile(filepath.Join(tpl, "feanor.yaml"))
	if err != nil || !strings.Contains(string(b), `"with_docker"`) || !strings.Contains(string(b), "type: bool") {
		t.Errorf("feanor.yaml lacks with_docker: %v\n%s", err, b)
	}
	if out, err := run(t, "templates", "render", tpl, "--compare", src); err != nil || !strings.Contains(out, "round trip: ok") {
		t.Errorf("render --compare from the sidecar: %v\n%s", err, out)
	}
	if _, err := run(t, at("bad", "--input", "with_docker:bool=maybe")...); err == nil || !strings.Contains(err.Error(), "--input") {
		t.Errorf("a bad --input: %v", err)
	}
}

// Without a --replace, answers whose every input --input declared leave
// nothing to suggest, so the error repeats none of those flags.
func TestTemplatesInitInputNoneLeft(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	for p, content := range map[string]string{
		"README.md":            "# readme\n",
		".feanor/answers.json": `{"template":"t","version":"1.0.0","inputs":{"with_docker":true}}`,
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(src, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, p), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	_, err := run(t, "templates", "init", src, filepath.Join(root, "tpl"), "--name", "x-tpl")
	if err == nil || !strings.Contains(err.Error(), "--input with_docker:bool=true") {
		t.Fatalf("without --input, the suggestion: %v", err)
	}
	_, err = run(t, "templates", "init", src, filepath.Join(root, "tpl"), "--name", "x-tpl", "--input", "with_docker:bool=true")
	if err == nil || !strings.Contains(err.Error(), "give at least --replace") || strings.Contains(err.Error(), "with_docker") {
		t.Errorf("with every suggestion given by --input: %v", err)
	}
}

// --literal keeps a value where it isn't the input (kargo-simple's CRD
// group), through init and through render --compare from the sidecar.
func TestTemplatesInitLiteral(t *testing.T) {
	root := t.TempDir()
	src, tpl := filepath.Join(root, "kargo-simple"), filepath.Join(root, "tpl")
	if err := os.MkdirAll(filepath.Join(src, "kargo"), 0o755); err != nil {
		t.Fatal(err)
	}
	stage := "apiVersion: kargo.akuity.io/v1alpha1\nrepoURL: https://github.com/akuity/kargo-simple\n"
	if err := os.WriteFile(filepath.Join(src, "kargo", "stage.yaml"), []byte(stage), 0o644); err != nil {
		t.Fatal(err)
	}
	args := []string{"templates", "init", src, tpl, "--name", "kargo-tpl", "--replace", "kargo-simple=name", "--replace", "akuity=github_org"}
	out, err := run(t, append(slices.Clone(args), "--literal", "kargo.akuity.io", "--json")...)
	if err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	var rep struct {
		Literals []templatise.LiteralUse `json:"literals"`
	}
	if err := json.Unmarshal([]byte(out), &rep); err != nil || !slices.Equal(rep.Literals, []templatise.LiteralUse{{Text: "kargo.akuity.io", Count: 1}}) {
		t.Errorf("literals = %+v (%v)", rep.Literals, err)
	}
	b, err := os.ReadFile(filepath.Join(tpl, "files", "kargo", "stage.yaml.tmpl"))
	if err != nil || !strings.Contains(string(b), "apiVersion: kargo.akuity.io/v1alpha1") || !strings.Contains(string(b), "github.com/{{ .github_org }}/{{ .name }}") {
		t.Errorf("stage.yaml.tmpl: %v\n%s", err, b)
	}
	if out, err := run(t, "templates", "render", tpl, "--compare", src); err != nil || !strings.Contains(out, "round trip: ok") {
		t.Errorf("render --compare from the sidecar: %v\n%s", err, out)
	}
	// Without the sidecar the leak check finds the literal's "akuity" in
	// every render, unless --literal says so again.
	if err := os.Remove(templatise.SidecarPath(tpl)); err != nil {
		t.Fatal(err)
	}
	set := []string{"--set", "name=kargo-simple", "--set", "github_org=akuity"}
	if out, err := run(t, append([]string{"templates", "render", tpl, "--compare", src}, set...)...); err == nil || !strings.Contains(out, "kargo/stage.yaml") {
		t.Errorf("render --compare without the literal found no leak: %v\n%s", err, out)
	}
	if out, err := run(t, append([]string{"templates", "render", tpl, "--compare", src, "--literal", "kargo.akuity.io"}, set...)...); err != nil {
		t.Errorf("render --compare --literal: %v\n%s", err, out)
	}
	if _, err := run(t, "templates", "render", tpl, "--literal", "x"); err == nil || !strings.Contains(err.Error(), "--compare") {
		t.Errorf("--literal without --compare: %v", err)
	}
}

// --allowed-host is for the HTTP transport, and takes host names only.
func TestServeAllowedHost(t *testing.T) {
	for _, tc := range []struct {
		transport string
		hosts     []string
		ok        bool
	}{
		{"http", []string{"feanor", "feanor.feanor.svc.cluster.local"}, true},
		{"http", []string{"*"}, true},
		{"http", []string{"feanor:8080"}, false},
		{"stdio", []string{"feanor"}, false},
	} {
		o := serveOptions{
			getenv: tokens, transport: tc.transport, addr: "127.0.0.1:8080", providers: []string{"github"}, allowedHosts: tc.hosts,
			githubAPI: "https://api.github.com", templatesDir: "./templates", resolveInterval: time.Minute,
		}
		if err := o.validate(); (err == nil) != tc.ok {
			t.Errorf("%s %v: err = %v, want ok=%v", tc.transport, tc.hosts, err, tc.ok)
		}
	}
}

// tokens is the environment the serve and discover tests check flags
// against: a distinct token for each variable they name, none for
// EMPTY_TOKEN or anything else.
func tokens(key string) string {
	return map[string]string{"GITHUB_TOKEN": "tok-github", "WORK_TOKEN": "tok-work", "GHE_TOKEN": "tok-ghe", defaultDiscoveryTokenEnv: "tok-discovery"}[key]
}
