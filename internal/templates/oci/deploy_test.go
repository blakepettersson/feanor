package oci

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// The trust policy deploy/k8s ships loads as a policy, and trusts the
// release workflow on a version tag and nothing else: a typo there would
// make a fresh install serve nothing, or trust too much.
func TestDeployTrustPolicy(t *testing.T) {
	manifest, err := os.ReadFile(filepath.Join("..", "..", "..", "deploy", "k8s", "feanor.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var policy string
	for doc := range strings.SplitSeq(string(manifest), "\n---\n") {
		var cm struct {
			Kind     string
			Metadata struct{ Name string }
			Data     map[string]string
		}
		if err := yaml.Unmarshal([]byte(doc), &cm); err == nil && cm.Kind == "ConfigMap" && cm.Metadata.Name == "feanor-trust" {
			policy = cm.Data["trust.yaml"]
		}
	}
	if policy == "" {
		t.Fatal("no feanor-trust ConfigMap with trust.yaml in deploy/k8s/feanor.yaml")
	}
	path := filepath.Join(t.TempDir(), "trust.yaml")
	if err := os.WriteFile(path, []byte(policy), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := LoadPolicy(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Signers) != 1 || p.Signers[0].Issuer != "https://token.actions.githubusercontent.com" {
		t.Fatalf("signers = %+v", p.Signers)
	}
	subject := regexp.MustCompile(p.Signers[0].SubjectRegExp)
	const workflows = "https://github.com/blakepettersson/feanor/.github/workflows/"
	for s, want := range map[string]bool{
		workflows + "release.yml@refs/tags/v0.1.0":                                                                      true,
		workflows + "release.yml@refs/tags/v1.2.3-rc.1":                                                                 true,
		workflows + "release.yml@refs/heads/main":                                                                       false, // only tags release
		workflows + "signed-package.yml@refs/heads/main":                                                                false, // CI's test signatures
		"https://github.com/someone/feanor/.github/workflows/release.yml@refs/tags/v0.1.0":                              false,
		"https://evil.example/https://github.com/blakepettersson/feanor/.github/workflows/release.yml@refs/tags/v0.1.0": false, // anchored at the start
	} {
		if got := subject.MatchString(s); got != want {
			t.Errorf("%s: trusted %v, want %v", s, got, want)
		}
	}
}
