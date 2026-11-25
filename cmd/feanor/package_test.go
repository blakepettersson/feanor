package main

import (
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/blakepettersson/feanor/internal/kube"
)

func TestPackageYAML(t *testing.T) {
	ref := "ghcr.io/acme/feanor-templates/go-service:0.3.0@sha256:" + strings.Repeat("ab", 32)
	b, err := packageYAML("go-service", ref)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		APIVersion string `yaml:"apiVersion"`
		Kind       string `yaml:"kind"`
		Metadata   map[string]string
		Spec       map[string]string
	}
	if err := yaml.Unmarshal(b, &got); err != nil {
		t.Fatalf("%v\n%s", err, b)
	}
	if got.APIVersion != kube.Group+"/"+kube.Version || got.Kind != "Package" || got.Spec["type"] != kube.TypeTemplate || got.Spec["ref"] != ref {
		t.Errorf("package = %+v", got)
	}
	// The namespace is the GitOps repository's to set.
	if len(got.Metadata) != 1 || got.Metadata["name"] != "go-service" {
		t.Errorf("metadata = %v", got.Metadata)
	}
	if _, err := packageYAML("x", "r/"+strings.Repeat("a", maxPackageRef)); err == nil {
		t.Error("a reference over the CRD's limit was accepted")
	}
	for _, name := range []string{"svc-", strings.Repeat("a", maxObjectName+1), ""} {
		if _, err := packageYAML(name, ref); err == nil {
			t.Errorf("name %q, which Kubernetes refuses, was accepted", name)
		}
	}
	if err := checkPackageName(strings.Repeat("a", maxObjectName)); err != nil {
		t.Errorf("a name at the limit: %v", err)
	}
}
