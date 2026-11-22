package main

import (
	"bytes"
	"strings"
	"testing"
)

// These cases never reach a running server: they stop at flag parsing or
// validation. The e2e tests run `forge serve` for real.
func TestCLI(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		wantOut string // exact stdout; "" when an error is expected
		wantErr string // substring; "" for success
	}{
		{args: []string{"version"}, wantOut: "dev\n"},
		{args: []string{"serve", "--transport", "bogus"}, wantErr: `unknown --transport "bogus": want stdio or http`},
		{args: []string{"serve", "--provider", "nope"}, wantErr: `unknown --provider "nope": want local or github`},
		{args: []string{"serve", "-transport", "http"}, wantErr: "(did you mean --transport?)"},
		{args: []string{"serve", "extra"}, wantErr: `unknown command "extra"`},
		{args: []string{"serv"}, wantErr: `unknown command "serv" (did you mean "serve"?)`},
		// Single-dash server flags without `serve`, as in older MCP client configs.
		{args: []string{"-transport", "stdio", "-templates", "x"}, wantErr: "forge serve --transport ..."},
		{args: []string{"--transport", "http"}, wantErr: "forge serve --transport ..."},
		{args: []string{"stdio"}, wantErr: `unknown command "stdio"; see forge --help`},
		{args: nil, wantErr: "no command given: run `forge serve`"},
		{args: []string{"--version"}, wantOut: "forge version dev\n"},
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
		o := serveOptions{transport: "stdio", provider: "local", allowed: tc.in}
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
	t.Setenv("GITHUB_TOKEN", "tok")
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
		o := serveOptions{transport: "http", provider: "github", githubAPI: tc.api}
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
