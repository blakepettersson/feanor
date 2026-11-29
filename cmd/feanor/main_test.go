package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantOut, out.String(), "stdout")
		})
	}
}

// A plain flag typo gets no hint: the error alone is clear.
func TestCLINoHintForUnknownLongFlag(t *testing.T) {
	cmd := newRootCmd()
	cmd.SetArgs([]string{"serve", "--bogus"})
	assert.EqualError(t, cmd.Execute(), "unknown flag: --bogus")
}

func TestCLINoServeHintForNonServeFlag(t *testing.T) {
	cmd := newRootCmd()
	cmd.SetArgs([]string{"--bogus"})
	err := cmd.Execute()
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "serve", "want no serve hint")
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
		t.Run(fmt.Sprintf("%q", tc.in), func(t *testing.T) {
			o := serveOptions{transport: "stdio", providers: []string{"local"}, allowed: tc.in}
			require.NoError(t, o.validate())
			assert.Equal(t, tc.want, o.allowed, "%q", tc.in)
		})
	}
}

// A single-dash group that isn't a flag gets no "did you mean".
func TestCLINoHintForNonFlagGroup(t *testing.T) {
	cmd := newRootCmd()
	cmd.SetArgs([]string{"serve", "-xyz"})
	err := cmd.Execute()
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "did you mean", "want no hint")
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
			templateRefs: []string{"registry.test/acme/svc:1"}, allowUnsigned: true,
		}
		assertOK(t, tc.ok, o.validate(), tc.api)
	}
}

func TestServeAddrDefaultsToLoopback(t *testing.T) {
	assert.Equal(t, "127.0.0.1:8080", newServeCmd().Flags().Lookup("addr").DefValue, "--addr default")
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

// assertOK asserts that err is nil when ok and not nil otherwise.
func assertOK(t *testing.T, ok bool, err error, msgAndArgs ...any) {
	t.Helper()
	if ok {
		assert.NoError(t, err, msgAndArgs...)
	} else {
		assert.Error(t, err, msgAndArgs...)
	}
}

// assertErr asserts that err is nil when want is "" and contains want
// otherwise.
func assertErr(t *testing.T, err error, want string, msgAndArgs ...any) {
	t.Helper()
	if want == "" {
		assert.NoError(t, err, msgAndArgs...)
	} else {
		assert.ErrorContains(t, err, want, msgAndArgs...)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

func TestTemplatesValidate(t *testing.T) {
	// The bundled templates must always validate.
	out, err := run(t, "templates", "validate", "../../templates")
	require.NoError(t, err, "bundled templates: %s", out)
	require.Contains(t, out, "ok   ../../templates/go-service", "bundled templates")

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

	out, err = run(t, "templates", "validate", root)
	require.EqualError(t, err, "2 of 4 templates failed validation")
	for _, want := range []string{
		"ok   " + filepath.Join(root, "good"),
		"FAIL " + filepath.Join(root, "typo"), `no entry for key "naame"`,
		"FAIL " + filepath.Join(root, "zz-dup"), "also defined in",
		// A warning doesn't fail the template.
		"ok   " + filepath.Join(root, "warned"), `warning: input "name" is used in the path {{ .name }}.txt but has no pattern`,
	} {
		assert.Contains(t, out, want)
	}
	assert.Equal(t, 1, strings.Count(out, "warning:"), "warnings (only warned's):\n%s", out)

	// A single template directory works too.
	_, err = run(t, "templates", "validate", filepath.Join(root, "good"))
	require.NoError(t, err, "single dir")
	_, err = run(t, "templates", "validate", filepath.Join(root, "not-a-template"))
	require.ErrorContains(t, err, "no templates in", "empty dir")
	// Every argument must contribute templates, not just one of them.
	_, err = run(t, "templates", "validate", filepath.Join(root, "good"), filepath.Join(root, "not-a-template"))
	require.ErrorContains(t, err, "no templates in "+filepath.Join(root, "not-a-template"), "one empty argument among several")
	_, err = run(t, "templates", "validate", filepath.Join(root, "good", "feanor.yaml"))
	assert.ErrorContains(t, err, "is a file: pass the template's directory", "file argument")
}

func TestTemplatesRender(t *testing.T) {
	tpl := "../../templates/go-service"
	out, err := run(t, "templates", "render", tpl, "--set", "name=demo", "--set", "owner=platform", "--set", "with_docker=false")
	require.NoError(t, err)
	for _, want := range []string{"repo:   demo (private)", "team-platform", "teams:  platform:maintain", "main.go", ".feanor/answers.json"} {
		assert.Contains(t, out, want)
	}
	assert.NotContains(t, out, "Dockerfile", "condition ignored")

	dir := t.TempDir()
	out, err = run(t, "templates", "render", tpl, "--set", "name=demo", "--set", "owner=platform", "--set", "description=a, b and c", "--out", dir)
	require.NoError(t, err)
	// The local provider can't give teams access; the CLI passes that on.
	assert.Contains(t, out, "warning: team access (platform:maintain)", "--out output lacks the team warning")
	b, err := os.ReadFile(filepath.Join(dir, "demo", "go.mod"))
	if assert.NoError(t, err) {
		assert.Contains(t, string(b), "module github.com/your-org/demo", "go.mod")
	}

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--set", "name"}, `--set "name": want key=value`},
		{[]string{"--set", "name=Bad", "--set", "colour=red"}, `colour: unknown input`},
		{[]string{"--set", "name=demo"}, "owner: required"},
	} {
		_, err := run(t, append([]string{"templates", "render", tpl}, tc.args...)...)
		assert.ErrorContains(t, err, tc.want, "%v", tc.args)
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
	require.EqualError(t, err, "the leak check (1 leak) failed")
	for _, want := range []string{"not a git repository", "round trip: ok", "with name=zq-name-id, port=8082", `README.md:3  "BillingApi" (name)`} {
		assert.Contains(t, out, want)
	}

	// Acknowledged, it passes; as JSON, by wire name.
	out, err = run(t, append(args, "--keep", "BillingApi:*.md", "--json")...)
	require.NoError(t, err, "with --keep: %s", out)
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
	require.NoError(t, json.Unmarshal([]byte(out), &rep), out)
	assert.False(t, rep.Git, "git")
	assert.True(t, rep.RoundTrip.OK, "round_trip.ok")
	assert.True(t, rep.LeakCheck.OK, "leak_check.ok")
	assert.Equal(t, 1, rep.LeakCheck.Kept, "leak_check.kept")
	assert.Equal(t, "8082", rep.LeakCheck.Samples["port"], "leak_check.samples")
	assert.Zero(t, rep.Counts["leaks"], "counts.leaks")

	// A source the template doesn't reproduce.
	writeFile(t, filepath.Join(src, "README.md"), "# billing-api\nport 9090\nBillingApi client\n")
	writeFile(t, filepath.Join(src, "main.go"), "package main\n")
	out, err = run(t, append(args, "--keep", "BillingApi:*.md")...)
	require.EqualError(t, err, "the round trip (1 lost, 0 extra, 1 changed) failed")
	for _, want := range []string{"lost     main.go", "changed  README.md: line 2", `source:   "port 9090\n"`, `rendered: "port 8081\n"`} {
		assert.Contains(t, out, want)
	}

	// An int given with a leading zero is looked for as the template prints it.
	writeFile(t, filepath.Join(src, "README.md"), "# billing-api\nport 8081\nBillingApi client\n")
	require.NoError(t, os.Remove(filepath.Join(src, "main.go")))
	writeFile(t, filepath.Join(tpl, "files", "PORT.tmpl"), "8081\n")
	writeFile(t, filepath.Join(src, "PORT"), "8081\n")
	zeroArgs := []string{"templates", "render", tpl, "--set", "name=billing-api", "--set", "port=08081", "--compare", src, "--keep", "BillingApi:*.md"}
	out, err = run(t, zeroArgs...)
	require.Error(t, err, "leading zero")
	assert.Contains(t, out, `PORT:1  "8081" (port)`, "leading zero")
	require.NoError(t, os.Remove(filepath.Join(tpl, "files", "PORT.tmpl")))
	require.NoError(t, os.Remove(filepath.Join(src, "PORT")))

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
		t.Run(tc.want, func(t *testing.T) {
			_, err := run(t, tc.args...)
			require.ErrorContains(t, err, tc.want, "%v", tc.args[len(tc.args)-2:])
		})
	}

	// Every bundled template reproduces a project made from it, which is a
	// git repository.
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	entries, err := os.ReadDir("../../templates")
	require.NoError(t, err)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join("../../templates", e.Name())
		set := []string{"--set", "name=ledger", "--set", "owner=payments", "--set", "description=Keeps the books"}
		made := t.TempDir()
		out, err := run(t, append([]string{"templates", "render", dir, "--out", made}, set...)...)
		require.NoError(t, err, "%s: %s", e.Name(), out)
		out, err = run(t, append([]string{"templates", "render", dir, "--compare", filepath.Join(made, "ledger")}, set...)...)
		require.NoError(t, err, "%s: %s", e.Name(), out)
		assert.Contains(t, out, "its tracked files (git)", e.Name())
		assert.Contains(t, out, "round trip: ok", e.Name())
	}
}

func TestTemplatesInit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git: projects made with --out aren't repositories")
	}
	// A project made from each bundled template becomes a template again,
	// and both checks pass on it.
	entries, err := os.ReadDir("../../templates")
	require.NoError(t, err)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		root := t.TempDir()
		set := []string{"--set", "name=ledger", "--set", "owner=payments", "--set", "description=Keeps the books"}
		out, err := run(t, append([]string{"templates", "render", filepath.Join("../../templates", e.Name()), "--out", root}, set...)...)
		require.NoError(t, err, "%s: %s", e.Name(), out)
		src, tpl := filepath.Join(root, "ledger"), filepath.Join(root, "tpl")
		args := []string{"templates", "init", src, tpl, "--name", "ledger-svc", "--replace", "ledger=name", "--replace", "payments=owner", "--replace", "Keeps the books=description"}
		out, err = run(t, args...)
		require.NoError(t, err, "%s: %s", e.Name(), out)
		assert.Contains(t, out, "round trip: ok", e.Name())
		assert.Contains(t, out, ": ok\n", e.Name())
		// Without a --replace, the project's answers suggest them; with
		// only name, the report lists the rest.
		_, err = run(t, "templates", "init", src, filepath.Join(root, "none"), "--name", "x")
		if assert.Error(t, err, "%s: no --replace", e.Name()) {
			assert.Contains(t, err.Error(), "its answers suggest --replace ledger=name", "%s: no --replace", e.Name())
			assert.Contains(t, err.Error(), "--replace 'Keeps the books=description'", "%s: no --replace", e.Name())
		}
		out, _ = run(t, "templates", "init", src, filepath.Join(root, "nameonly"), "--name", "x", "--replace", "ledger=name")
		assert.Contains(t, out, "its answers suggest --replace 'Keeps the books=description'", "%s: suggestions in the report", e.Name())
		assert.NotContains(t, out, "ledger=name", "%s: suggestions in the report", e.Name())
		// The template validates like any other.
		out, err = run(t, "templates", "validate", tpl)
		require.NoError(t, err, "%s: validate: %s", e.Name(), out)
		// render --compare takes the values from the sidecar.
		out, err = run(t, "templates", "render", tpl, "--compare", src)
		require.NoError(t, err, "%s: render --compare from the sidecar: %s", e.Name(), out)
		assert.Contains(t, out, "round trip: ok", "%s: render --compare from the sidecar", e.Name())
		// A rerun replaces it whole: without owner, there's no owner input.
		out, err = run(t, "templates", "init", src, tpl, "--name", "ledger-svc", "--replace", "ledger=name")
		require.NoError(t, err, "%s: rerun: %s", e.Name(), out)
		b, err := os.ReadFile(filepath.Join(tpl, "feanor.yaml"))
		if assert.NoError(t, err, e.Name()) {
			assert.NotContains(t, string(b), "owner", "%s: rerun kept the old manifest", e.Name())
		}
		// Answers that don't parse only lose the suggestions.
		writeFile(t, filepath.Join(src, ".feanor", "answers.json"), "{")
		out, err = run(t, "templates", "init", src, filepath.Join(root, "badanswers"), "--name", "x", "--replace", "ledger=name")
		require.NoError(t, err, "%s: unreadable answers: %s", e.Name(), out)
		assert.NotContains(t, out, "suggest", "%s: unreadable answers", e.Name())
		_, err = run(t, "templates", "init", src, filepath.Join(root, "badanswers2"), "--name", "x")
		require.ErrorContains(t, err, "no suggestions", "%s: unreadable answers, no --replace", e.Name())
	}

	root := t.TempDir()
	writeFile(t, filepath.Join(root, "src", "README.md"), "# billing-api\n")
	writeFile(t, filepath.Join(root, "src.init.json"), "{}")
	writeFile(t, root+".init.json", "{}")
	writeFile(t, filepath.Join(root, "mine", "notes.txt"), "keep me")
	// A link to SRC: an OUT under it is inside SRC however it is spelled.
	require.NoError(t, os.Symlink(filepath.Join(root, "src"), filepath.Join(root, "link")))
	// A link into a directory below SRC: OUT's own ancestors never name SRC.
	writeFile(t, filepath.Join(root, "src", "sub", "notes.txt"), "billing-api\n")
	require.NoError(t, os.Symlink(filepath.Join(root, "src", "sub"), filepath.Join(root, "sublink")))
	type refusal struct {
		name string
		args []string
		want string
	}
	refusals := []refusal{
		{"OUT exists", []string{filepath.Join(root, "src"), filepath.Join(root, "mine"), "--name", "x", "--replace", "billing-api=name"}, "already exists"},
		{"replace without INPUT", []string{filepath.Join(root, "src"), filepath.Join(root, "new"), "--name", "x", "--replace", "billing-api"}, "want VALUE=INPUT"},
		{"replace for another input", []string{filepath.Join(root, "src"), filepath.Join(root, "new"), "--name", "x", "--replace", "billing-api=owner"}, "for the input name"},
		{"no --name", []string{filepath.Join(root, "src"), filepath.Join(root, "new"), "--replace", "billing-api=name"}, `"name" not set`},
		{"SRC missing", []string{filepath.Join(root, "nope"), filepath.Join(root, "new"), "--name", "x", "--replace", "billing-api=name"}, filepath.Join(root, "nope") + " doesn't exist"},
		// Overlaps are refused even where a sidecar would let a rerun replace OUT.
		{"OUT is SRC", []string{filepath.Join(root, "src"), filepath.Join(root, "src"), "--name", "x", "--replace", "billing-api=name"}, "overlap"},
		{"OUT inside SRC", []string{filepath.Join(root, "src"), filepath.Join(root, "src", "tpl"), "--name", "x", "--replace", "billing-api=name"}, "overlap"},
		{"OUT contains SRC", []string{filepath.Join(root, "src"), root, "--name", "x", "--replace", "billing-api=name"}, "overlap"},
		{"OUT through a link to SRC", []string{filepath.Join(root, "src"), filepath.Join(root, "link", "tpl"), "--name", "x", "--replace", "billing-api=name"}, "overlap"},
		{"OUT through a link below SRC", []string{filepath.Join(root, "src"), filepath.Join(root, "sublink", "tpl"), "--name", "x", "--replace", "billing-api=name"}, "overlap"},
	}
	// On a case-insensitive filesystem (macOS's default), SRC spelled in
	// upper case is SRC, so an OUT under it is inside SRC too.
	upper := filepath.Join(root, "SRC")
	if a, errA := os.Stat(upper); errA == nil {
		if b, errB := os.Stat(filepath.Join(root, "src")); errB == nil && os.SameFile(a, b) {
			refusals = append(refusals, refusal{"OUT inside SRC spelled in upper case", []string{filepath.Join(root, "src"), filepath.Join(upper, "tpl"), "--name", "x", "--replace", "billing-api=name"}, "overlap"})
		}
	}
	for _, tc := range refusals {
		t.Run(tc.name, func(t *testing.T) {
			_, err := run(t, append([]string{"templates", "init"}, tc.args...)...)
			require.ErrorContains(t, err, tc.want, "%v", tc.args[2:])
		})
	}
	// A likely secret refuses, before anything is written; --allow-file lets
	// the file through, and the report says so.
	writeFile(t, filepath.Join(root, "withenv", "README.md"), "# billing-api\n")
	writeFile(t, filepath.Join(root, "withenv", ".env"), "DB_PASSWORD=hunter2\n")
	secretArgs := []string{"templates", "init", filepath.Join(root, "withenv"), filepath.Join(root, "envtpl"), "--name", "x", "--replace", "billing-api=name"}
	_, err = run(t, secretArgs...)
	if assert.Error(t, err, "a .env") {
		assert.Contains(t, err.Error(), ".env  file-name", "a .env")
		assert.Contains(t, err.Error(), "--allow-file PATH", "a .env")
	}
	_, err = os.Stat(filepath.Join(root, "envtpl"))
	require.ErrorIs(t, err, os.ErrNotExist, "a refused init wrote the template")
	out, err := run(t, append(secretArgs, "--allow-file", ".env", "--json")...)
	require.NoError(t, err, "--allow-file: %s", out)
	for _, want := range []string{`"allowed_secrets": [`, `"path": ".env"`, `"allowed_secrets": 1`} {
		assert.Contains(t, out, want, "--allow-file")
	}

	b, err := os.ReadFile(filepath.Join(root, "mine", "notes.txt"))
	if assert.NoError(t, err) {
		assert.Equal(t, "keep me", string(b), "a directory init didn't make was touched")
	}
	b, err = os.ReadFile(filepath.Join(root, "src", "README.md"))
	if assert.NoError(t, err) {
		assert.Equal(t, "# billing-api\n", string(b), "an overlapping OUT touched SRC")
	}
	_, err = os.Stat(filepath.Join(root, "src", "tpl"))
	require.ErrorIs(t, err, os.ErrNotExist, "an OUT inside SRC was written")
	_, err = os.Stat(filepath.Join(root, "new"))
	assert.ErrorIs(t, err, os.ErrNotExist, "a refused init wrote something")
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
	require.NoError(t, err)
	view := newInitReport("tpl", "tpl.init.json", plan, compareReport{})
	text := formatInit(view)
	assert.Contains(t, text, `"eu-west" -> {{ .region }}  in paths only`)
	assert.NotContains(t, text, `"billing-api" -> {{ .name }}  in paths only`)
	b, err := json.Marshal(view)
	require.NoError(t, err)
	var got struct {
		PathsOnly []string `json:"paths_only"`
	}
	require.NoError(t, json.Unmarshal(b, &got), string(b))
	assert.Equal(t, []string{"eu-west"}, got.PathsOnly, "paths_only in %s", b)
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
		{"refs need a mode", serveOptions{templateRefs: ref}, "need one of --trust-policy"},
		{"refs with --allow-unsigned", serveOptions{templateRefs: ref, allowUnsigned: true}, ""},
		{"refs with --trust-policy", serveOptions{templateRefs: ref, trustPolicy: "trust.yaml"}, ""},
		{"not both modes", serveOptions{templateRefs: ref, trustPolicy: "trust.yaml", allowUnsigned: true}, "need one of --trust-policy"},
		{"file needs a mode", serveOptions{packagesFile: "packages.yaml"}, "need one of --trust-policy"},
		{"file with --allow-unsigned", serveOptions{packagesFile: "packages.yaml", allowUnsigned: true}, ""},
		{"file with --trust-policy", serveOptions{packagesFile: "packages.yaml", trustPolicy: "trust.yaml"}, ""},
		{"trust policy alone", serveOptions{trustPolicy: "trust.yaml"}, "apply only to template packages"},
		{"allow-unsigned alone", serveOptions{allowUnsigned: true}, "apply only to template packages"},
		// With DATABASE_URL and no source flag, the package list in the
		// database is the source, a package source like the others.
		{"database mode needs a mode", serveOptions{getenv: withDB}, "package list in the database, which needs one of --trust-policy"},
		{"database mode with --allow-unsigned", serveOptions{getenv: withDB, allowUnsigned: true}, ""},
		{"database mode with --trust-policy", serveOptions{getenv: withDB, trustPolicy: "trust.yaml"}, ""},
		{"a directory despite DATABASE_URL", serveOptions{getenv: withDB, templatesSet: true}, ""},
		{"a directory with a trust flag despite DATABASE_URL", serveOptions{getenv: withDB, templatesSet: true, allowUnsigned: true}, "apply only to template packages"},
		{"a file despite DATABASE_URL", serveOptions{getenv: withDB, packagesFile: "packages.yaml", allowUnsigned: true}, ""},
		{"cache dir without packages", serveOptions{cacheDir: "/cache"}, "--cache-dir and --no-cache apply only"},
		{"no-cache without packages", serveOptions{noCache: true}, "--cache-dir and --no-cache apply only"},
		{"cache dir and no-cache", serveOptions{packagesFile: "packages.yaml", allowUnsigned: true, cacheDir: "/cache", noCache: true}, "choose one: --cache-dir or --no-cache"},
		{"file with a cache dir", serveOptions{packagesFile: "packages.yaml", allowUnsigned: true, cacheDir: "/cache"}, ""},
		{"file with no cache", serveOptions{packagesFile: "packages.yaml", allowUnsigned: true, noCache: true}, ""},
		{"templates and refs", serveOptions{templateRefs: ref, allowUnsigned: true, templatesSet: true}, "choose one template source"},
		{"templates and file", serveOptions{packagesFile: "packages.yaml", allowUnsigned: true, templatesSet: true}, "choose one template source"},
		{"refs and file", serveOptions{templateRefs: ref, packagesFile: "packages.yaml", allowUnsigned: true}, "choose one template source"},
	} {
		tc.o.transport, tc.o.providers = "stdio", []string{"local"}
		if tc.o.getenv == nil {
			tc.o.getenv = noDB // not the developer's DATABASE_URL
		}
		assertErr(t, tc.o.validate(), tc.want, tc.name)
	}
}

func TestTemplatesPushChecksBeforeContactingARegistry(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir()) // not the developer's credentials
	// Port 9 (discard) on loopback: a push that got as far as the registry
	// would fail with a connection error instead of these.
	for _, tc := range []struct {
		name, ref, want string
	}{
		{"another repository name", "127.0.0.1:9/acme/other", `the repository is named "other" but the template is "go-service"`},
		{"a digest", "127.0.0.1:9/acme/go-service@sha256:" + strings.Repeat("0", 64), "push to a tag, not a digest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := run(t, "templates", "push", filepath.Join("..", "..", "templates", "go-service"), tc.ref)
			require.ErrorContains(t, err, tc.want, tc.ref)
		})
	}
	goService := filepath.Join("..", "..", "templates", "go-service")
	// A --packages under a file can't be written, and is refused first.
	file := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	_, err := run(t, "templates", "push", goService, "127.0.0.1:9/acme/go-service", "--packages", filepath.Join(file, "packages.yaml"))
	if assert.ErrorContains(t, err, "--packages", "--packages under a file") {
		assert.NotContains(t, err.Error(), "127.0.0.1:9", "--packages under a file")
	}
	// So is a packages file that doesn't parse: push won't rewrite it.
	broken := filepath.Join(t.TempDir(), "packages.yaml")
	require.NoError(t, os.WriteFile(broken, []byte("packages:\n  - ref: ghcr.io/acme/no-tag\n"), 0o600))
	_, err = run(t, "templates", "push", goService, "127.0.0.1:9/acme/go-service", "--packages", broken)
	if assert.ErrorContains(t, err, "packages[0]", "--packages naming a broken file") {
		assert.NotContains(t, err.Error(), "127.0.0.1:9", "--packages naming a broken file")
	}
	// A missing directory is made before the push (which then fails here,
	// with no registry), and an empty file is fine.
	missing := filepath.Join(t.TempDir(), "deploy", "feanor")
	_, err = run(t, "templates", "push", goService, "127.0.0.1:9/acme/go-service", "--packages", filepath.Join(missing, "packages.yaml"))
	info, statErr := os.Stat(missing)
	if assert.NoError(t, statErr, "--packages into a missing directory") {
		assert.True(t, info.IsDir(), "--packages into a missing directory")
	}
	require.ErrorContains(t, err, "127.0.0.1:9", "--packages into a missing directory")
	_, err = run(t, "templates", "push", goService, "127.0.0.1:9/acme/go-service", "--packages", file)
	require.ErrorContains(t, err, "127.0.0.1:9", "--packages naming an empty file: want it to get as far as the registry")
	// A template that fails its checks makes no directory.
	bad := filepath.Join(t.TempDir(), "made")
	_, err = run(t, "templates", "push", t.TempDir(), "127.0.0.1:9/acme/go-service", "--packages", filepath.Join(bad, "packages.yaml"))
	require.Error(t, err, "pushed an empty template")
	_, err = os.Stat(bad)
	require.ErrorIs(t, err, os.ErrNotExist, "a failed push left %s", bad)
	// Nor is a --packages that is itself a directory.
	_, err = run(t, "templates", "push", goService, "127.0.0.1:9/acme/go-service", "--packages", t.TempDir())
	require.ErrorContains(t, err, "is a directory", "--packages naming a directory")
	_, err = run(t, "templates", "push", goService, "127.0.0.1:9/acme/go-service", "--tag-only")
	assert.ErrorContains(t, err, "needs --packages", "--tag-only alone")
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
		t.Run(tc.name, func(t *testing.T) {
			o := serveOptions{getenv: tokens, providers: tc.flags, githubOrg: tc.org, githubAPI: "https://api.github.com"}
			got, err := o.providerSpecs()
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			if assert.NoError(t, err) {
				assert.Equal(t, tc.want, got)
			}
		})
	}
}

func TestBuildProvidersDefaultIsFirst(t *testing.T) {
	o := serveOptions{getenv: tokens, outDir: t.TempDir(), localRoots: []string{"/code"}}
	got, def := o.buildProviders([]providerSpec{{name: "work", kind: "github", org: "acme", tokenEnv: "WORK_TOKEN"}, {name: "local", kind: "local"}}, nil)
	assert.Equal(t, "work", def, "default")
	assert.Len(t, got, 2)
	// The token comes from the variable the provider names, through getenv.
	if assert.IsType(t, gitprovider.GitHub{}, got["work"]) {
		g := got["work"].(gitprovider.GitHub)
		assert.Equal(t, "tok-work", g.Token, "work")
		assert.Equal(t, "acme", g.Org, "work")
	}
	if assert.IsType(t, gitprovider.Local{}, got["local"]) {
		l := got["local"].(gitprovider.Local)
		assert.Equal(t, o.outDir, l.Root, "local")
		assert.Equal(t, []string{"/code"}, l.Roots, "local")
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
			templateRefs: []string{"registry.test/acme/svc:1"}, allowUnsigned: true,
		}
		err := o.validate()
		assertOK(t, tc.ok, err, "%s %s %v allow=%v", tc.transport, tc.addr, tc.providers, tc.allow)
		// Each refusal has its own reason: a misplaced override, or a
		// local provider beyond loopback.
		want := "listens beyond loopback"
		if tc.allow {
			want = "applies only"
		}
		if err != nil {
			assert.Contains(t, err.Error(), "--allow-local-on-network", "%s %v allow=%v: the error should name the override", tc.addr, tc.providers, tc.allow)
			assert.Contains(t, err.Error(), want, "%s %v allow=%v", tc.addr, tc.providers, tc.allow)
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
			githubAPI: "https://api.github.com", templatesDir: "./templates",
		}
		if tc.packages {
			o.templateRefs, o.allowUnsigned = []string{"registry.test/acme/svc:1"}, true
		}
		err := o.validate()
		assertOK(t, tc.ok, err, "%s %s packages=%v allow=%v", tc.transport, tc.addr, tc.packages, tc.allow)
		if err != nil && !tc.allow {
			assert.Contains(t, err.Error(), "local, unsigned dev mode", "%s: the error should say why", tc.addr)
			assert.Contains(t, err.Error(), "--template-ref", "%s: the error should point at packages", tc.addr)
		}
		if err != nil && tc.allow {
			assert.Contains(t, err.Error(), "--allow-local-on-network applies only with --transport http", "%s %s: want the flag refused", tc.transport, tc.addr)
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
		require.Error(t, err, "set=%v: want refused", set)
		if set {
			assert.NotContains(t, err.Error(), "the default, --templates ./tpl", "set=%v", set)
		} else {
			assert.Contains(t, err.Error(), "the default, --templates ./tpl", "set=%v", set)
		}
		assert.Contains(t, err.Error(), "--templates ./tpl", "set=%v: should name the directory", set)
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
			templateRefs: []string{"registry.test/acme/svc:1"}, allowUnsigned: true,
		}
		err := o.validate()
		assertOK(t, tc.ok, err, "%s %s %v", tc.transport, tc.addr, tc.providers)
		if err != nil {
			assert.Contains(t, err.Error(), "want host:port", "%s %s: the error should say what --addr wants", tc.transport, tc.addr)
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
			assertErr(t, o.validate(), tc.want)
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
		if tc.refused {
			assert.ErrorContains(t, err, "apply only to a client provider", "%q", tc.flag)
		} else {
			// Any other failure would also mean the server never started.
			assert.NoError(t, err, "%q: want the server to start", tc.flag)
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
		assertOK(t, tc.ok, o.validate(), "%v", tc.providers)
	}
}

// The text report says how many let-through secrets it didn't list.
func TestFormatInitAllowedSecretsCapped(t *testing.T) {
	var plan templatise.InitPlan
	for i := range maxListed + 3 {
		plan.AllowedSecrets = append(plan.AllowedSecrets, templatise.Secret{Path: fmt.Sprintf("f%d.ini", i), Rule: "r", Line: 1})
	}
	out := formatInit(newInitReport("out", "out.init.json", plan, compareReport{}))
	assert.Contains(t, out, "… and 3 more let through")
	assert.NotContains(t, out, fmt.Sprintf("f%d.ini", maxListed))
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
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(src, p)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(src, p), []byte(content), 0o644))
	}
	out, err := run(t, "templates", "init", src, tpl, "--name", "guestbook-tpl", "--replace", "guestbook=name",
		"--exclude", "personalize.sh", "--exclude", "docs/*.png", "--json")
	require.NoError(t, err, "init: %s", out)
	var rep struct {
		Renamed []templatise.Rename `json:"renamed"`
		Check   struct {
			Skipped []templatise.Skip `json:"skipped"`
		} `json:"check"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &rep))
	// The file whose contents were also rewritten is listed as renamed.
	assert.Equal(t, []templatise.Rename{{From: "base/guestbook-deploy.yaml", To: "base/{{ .name }}-deploy.yaml"}}, rep.Renamed, "renamed")
	assert.Len(t, rep.Check.Skipped, 2, "skipped: want the two excluded files")
	for _, p := range []string{"personalize.sh.tmpl", "personalize.sh", "docs/shot.png"} {
		_, err := os.Stat(filepath.Join(tpl, "files", p))
		require.Error(t, err, "%s is in the template", p)
	}
	// The files beside an excluded one, and under a directory a glob
	// didn't name, are kept.
	for _, p := range []string{"docs/guide.md.tmpl", "README.md.tmpl"} {
		_, err := os.Stat(filepath.Join(tpl, "files", p))
		require.NoError(t, err, "%s is missing from the template", p)
	}
	out, err = run(t, "templates", "render", tpl, "--compare", src)
	require.NoError(t, err, "render --compare from the sidecar: %s", out)
	assert.Contains(t, out, "round trip: ok", "render --compare from the sidecar")
	// Without the sidecar, the excluded files are missing from the
	// template, unless --exclude says so again.
	require.NoError(t, os.Remove(templatise.SidecarPath(tpl)))
	set := []string{"--set", "name=guestbook"}
	out, _ = run(t, append([]string{"templates", "render", tpl, "--compare", src}, set...)...)
	assert.Contains(t, out, "personalize.sh", "render --compare without the excludes didn't miss them")
	assert.NotContains(t, out, "round trip: ok", "render --compare without the excludes didn't miss them")
	out, err = run(t, append([]string{"templates", "render", tpl, "--compare", src, "--exclude", "personalize.sh", "--exclude", "docs/*.png"}, set...)...)
	require.NoError(t, err, "render --compare --exclude: %s", out)
	_, err = run(t, "templates", "init", src, filepath.Join(root, "bad"), "--name", "x", "--replace", "guestbook=name", "--exclude", "[")
	assert.ErrorContains(t, err, "--exclude", "a bad pattern")
}

// A project made by Feanor suggests --input for its bool input, and taking
// every suggestion leaves none, with both checks passing; the sidecar keeps
// the --input values for render --compare.
func TestTemplatesInitInput(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git: projects made with --out aren't repositories")
	}
	root := t.TempDir()
	out, err := run(t, "templates", "render", "../../templates/go-service", "--out", root,
		"--set", "name=ledger", "--set", "owner=payments", "--set", "description=Keeps the books")
	require.NoError(t, err, "render: %s", out)
	src := filepath.Join(root, "ledger")
	base := []string{"templates", "init", src, "", "--name", "ledger-svc", "--replace", "ledger=name"}
	at := func(dir string, more ...string) []string {
		args := slices.Clone(base)
		args[3] = filepath.Join(root, dir)
		return append(args, more...)
	}
	out, _ = run(t, at("partial")...)
	require.Contains(t, out, "--input with_docker:bool=true", "no --input suggestion")
	// Without a --replace, the suggestions leave out what --input declared.
	_, err = run(t, "templates", "init", src, filepath.Join(root, "none"), "--name", "ledger-svc", "--input", "with_docker:bool=true")
	if assert.ErrorContains(t, err, "--replace ledger=name", "no --replace, with --input") {
		assert.NotContains(t, err.Error(), "--input with_docker", "no --replace, with --input")
	}
	tpl := filepath.Join(root, "tpl")
	out, err = run(t, at("tpl", "--replace", "payments=owner", "--replace", "Keeps the books=description",
		"--replace", "github.com/your-org=module_prefix", "--replace", "8080=port:int", "--input", "with_docker:bool=true",
		// A value all over the project: --input replaces nothing, so the
		// leak check, here and in compare from the sidecar, keeps it fixed.
		"--input", "replicas:int=1")...)
	require.NoError(t, err, "init with every suggestion: %s", out)
	require.NotContains(t, out, "its answers suggest", "init with every suggestion")
	require.Contains(t, out, "round trip: ok", "init with every suggestion")
	b, err := os.ReadFile(filepath.Join(tpl, "feanor.yaml"))
	if assert.NoError(t, err) {
		assert.Contains(t, string(b), `"with_docker"`, "feanor.yaml lacks with_docker")
		assert.Contains(t, string(b), "type: bool", "feanor.yaml lacks with_docker")
	}
	out, err = run(t, "templates", "render", tpl, "--compare", src)
	require.NoError(t, err, "render --compare from the sidecar: %s", out)
	assert.Contains(t, out, "round trip: ok", "render --compare from the sidecar")
	_, err = run(t, at("bad", "--input", "with_docker:bool=maybe")...)
	assert.ErrorContains(t, err, "--input", "a bad --input")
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
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(src, p)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(src, p), []byte(content), 0o644))
	}
	_, err := run(t, "templates", "init", src, filepath.Join(root, "tpl"), "--name", "x-tpl")
	require.ErrorContains(t, err, "--input with_docker:bool=true", "without --input, the suggestion")
	_, err = run(t, "templates", "init", src, filepath.Join(root, "tpl"), "--name", "x-tpl", "--input", "with_docker:bool=true")
	if assert.ErrorContains(t, err, "give at least --replace", "with every suggestion given by --input") {
		assert.NotContains(t, err.Error(), "with_docker", "with every suggestion given by --input")
	}
}

// --literal keeps a value where it isn't the input (kargo-simple's CRD
// group), through init and through render --compare from the sidecar.
func TestTemplatesInitLiteral(t *testing.T) {
	root := t.TempDir()
	src, tpl := filepath.Join(root, "kargo-simple"), filepath.Join(root, "tpl")
	require.NoError(t, os.MkdirAll(filepath.Join(src, "kargo"), 0o755))
	stage := "apiVersion: kargo.akuity.io/v1alpha1\nrepoURL: https://github.com/akuity/kargo-simple\n"
	require.NoError(t, os.WriteFile(filepath.Join(src, "kargo", "stage.yaml"), []byte(stage), 0o644))
	args := []string{"templates", "init", src, tpl, "--name", "kargo-tpl", "--replace", "kargo-simple=name", "--replace", "akuity=github_org"}
	out, err := run(t, append(slices.Clone(args), "--literal", "kargo.akuity.io", "--json")...)
	require.NoError(t, err, "init: %s", out)
	var rep struct {
		Literals []templatise.LiteralUse `json:"literals"`
	}
	if assert.NoError(t, json.Unmarshal([]byte(out), &rep)) {
		assert.Equal(t, []templatise.LiteralUse{{Text: "kargo.akuity.io", Count: 1}}, rep.Literals, "literals")
	}
	b, err := os.ReadFile(filepath.Join(tpl, "files", "kargo", "stage.yaml.tmpl"))
	if assert.NoError(t, err) {
		assert.Contains(t, string(b), "apiVersion: kargo.akuity.io/v1alpha1", "stage.yaml.tmpl")
		assert.Contains(t, string(b), "github.com/{{ .github_org }}/{{ .name }}", "stage.yaml.tmpl")
	}
	out, err = run(t, "templates", "render", tpl, "--compare", src)
	require.NoError(t, err, "render --compare from the sidecar: %s", out)
	assert.Contains(t, out, "round trip: ok", "render --compare from the sidecar")
	// Without the sidecar the leak check finds the literal's "akuity" in
	// every render, unless --literal says so again.
	require.NoError(t, os.Remove(templatise.SidecarPath(tpl)))
	set := []string{"--set", "name=kargo-simple", "--set", "github_org=akuity"}
	out, err = run(t, append([]string{"templates", "render", tpl, "--compare", src}, set...)...)
	require.Error(t, err, "render --compare without the literal found no leak")
	assert.Contains(t, out, "kargo/stage.yaml", "render --compare without the literal found no leak")
	out, err = run(t, append([]string{"templates", "render", tpl, "--compare", src, "--literal", "kargo.akuity.io"}, set...)...)
	require.NoError(t, err, "render --compare --literal: %s", out)
	_, err = run(t, "templates", "render", tpl, "--literal", "x")
	assert.ErrorContains(t, err, "--compare", "--literal without --compare")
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
			githubAPI: "https://api.github.com", templatesDir: "./templates",
		}
		assertOK(t, tc.ok, o.validate(), "%s %v", tc.transport, tc.hosts)
	}
}

// tokens is the environment the serve and discover tests check flags
// against: a distinct token for each variable they name, none for
// EMPTY_TOKEN or anything else.
func tokens(key string) string {
	return map[string]string{"GITHUB_TOKEN": "tok-github", "WORK_TOKEN": "tok-work", "GHE_TOKEN": "tok-ghe", defaultDiscoveryTokenEnv: "tok-discovery"}[key]
}
