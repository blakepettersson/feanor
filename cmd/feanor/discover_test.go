package main

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/blakepettersson/feanor/internal/discovery"
)

func TestDiscoverSpecs(t *testing.T) {
	gh := func(name string, orgs ...string) discoverSpec {
		return discoverSpec{name: name, kind: "github", orgs: orgs, api: "https://api.github.com", tokenEnv: defaultDiscoveryTokenEnv}
	}
	ghe := gh("ghe", "platform")
	ghe.api, ghe.tokenEnv, ghe.filter = "https://ghe.example/api/v3", "GHE_TOKEN", discovery.Filter{Forks: true, SkipPrivate: true}
	for _, tc := range []struct {
		name    string
		flags   []string
		want    []discoverSpec
		wantErr string
	}{
		{"orgs", []string{"github,org=acme,org=acme-labs"}, []discoverSpec{gh("github", "acme", "acme-labs")}, ""},
		{
			"two hosts, named",
			[]string{"github,org=acme", "ghe=github,org=platform,api=https://ghe.example/api/v3,token-env=GHE_TOKEN,forks=true,private=false"},
			[]discoverSpec{gh("github", "acme"), ghe},
			"",
		},
		{"no org", []string{"github"}, nil, "at least one org"},
		{"org twice", []string{"github,org=acme,org=acme"}, nil, "listed twice"},
		{"unknown kind", []string{"gitlab,org=acme"}, nil, `unknown kind "gitlab"`},
		{"unknown setting", []string{"github,org=acme,orgs=x"}, nil, `"orgs" isn't a setting`},
		{"not key=value", []string{"github,org=acme,forks"}, nil, "isn't key=value"},
		{"bad bool", []string{"github,org=acme,private=nope"}, nil, "want true or false"},
		{"duplicate name", []string{"github,org=a", "github,org=b"}, nil, "used twice"},
		{"missing token", []string{"github,org=acme,token-env=EMPTY_TOKEN"}, nil, "needs EMPTY_TOKEN set"},
		{"plain http to a remote API", []string{"github,org=acme,api=http://ghe.example"}, nil, "must be https"},
	} {
		got, err := discoverSpecs(tc.flags, tokens)
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%s: err = %v, want %q", tc.name, err, tc.wantErr)
			}
			continue
		}
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %+v, %v; want %+v", tc.name, got, err, tc.want)
		}
	}
}

func TestDiscoverInterval(t *testing.T) {
	for in, want := range map[string]time.Duration{"once": 0, "30m": 30 * time.Minute, "1m": time.Minute} {
		if got, err := parseDiscoverInterval(in); err != nil || got != want {
			t.Errorf("%s: %v, %v", in, got, err)
		}
	}
	for _, in := range []string{"10s", "0", "-1h", "never", ""} {
		if _, err := parseDiscoverInterval(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
	// serve checks both before starting.
	o := serveOptions{getenv: tokens, transport: "stdio", providers: []string{"local"}, discover: []string{"github,org=acme"}, discoverInterval: "5s"}
	if err := o.validate(); err == nil || !strings.Contains(err.Error(), "--discover-interval") {
		t.Errorf("validate: %v", err)
	}
	o.discover, o.discoverInterval = []string{"github"}, "30m"
	if err := o.validate(); err == nil || !strings.Contains(err.Error(), "org") {
		t.Errorf("validate: %v", err)
	}
}

// A scan cut short before some namespaces returns no result for them; the
// command must still fail, not report success over the ones it reached.
func TestReportScans(t *testing.T) {
	done := discovery.Result{Connector: "github", Namespace: "a", Complete: true}
	cut := discovery.Result{Connector: "github", Namespace: "b", Err: errors.New("context deadline exceeded")}
	for _, tc := range []struct {
		name       string
		results    []discovery.Result
		namespaces int
		wantErr    string
	}{
		{"all complete", []discovery.Result{done}, 1, ""},
		{"one incomplete", []discovery.Result{done, cut}, 2, "1 of 2 namespaces"},
		{"unreached, rest complete", []discovery.Result{done}, 3, "2 of 3 namespaces"},
		{"incomplete and unreached", []discovery.Result{cut}, 3, "3 of 3 namespaces"},
	} {
		var out strings.Builder
		err := reportScans(&out, tc.results, tc.namespaces)
		if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.wantErr)
		}
		if got := strings.Count(out.String(), "\n"); got != len(tc.results) {
			t.Errorf("%s: printed %d lines, want %d", tc.name, got, len(tc.results))
		}
	}
}

// Each connector gets the token from the variable its spec names, through getenv.
func TestConnectorsTokens(t *testing.T) {
	cs := connectors([]discoverSpec{
		{name: "github", orgs: []string{"acme"}, api: "https://api.github.com", tokenEnv: defaultDiscoveryTokenEnv},
		{name: "ghe", orgs: []string{"corp"}, api: "https://ghe.example/api/v3", tokenEnv: "GHE_TOKEN"},
	}, tokens)
	want := []string{"tok-discovery", "tok-ghe"}
	if len(cs) != len(want) {
		t.Fatalf("got %d connectors, want %d", len(cs), len(want))
	}
	for i, c := range cs {
		if g, ok := c.(discovery.GitHub); !ok || g.Token != want[i] {
			t.Errorf("connector %d: %+v, want token %q", i, c, want[i])
		}
	}
}
