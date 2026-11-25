package main

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/blakepettersson/feanor/internal/kube"
)

// maxPackageRef is the Package CRD's limit on spec.ref.
const maxPackageRef = 1024

// maxObjectName is Kubernetes' limit on metadata.name (a DNS subdomain).
const maxObjectName = 253

// checkPackageName refuses a template name Kubernetes won't take as a
// Package's metadata.name. Template names are already lowercase letters,
// digits and hyphens, but may end in a hyphen or run longer than an object
// name may; it runs before the push, so a bad name doesn't leave a pushed
// package without its Package.
func checkPackageName(name string) error {
	if name == "" || len(name) > maxObjectName || strings.HasSuffix(name, "-") {
		return fmt.Errorf("the template name %q can't be a Package name: Kubernetes needs at most %d characters, ending in a letter or digit", name, maxObjectName)
	}
	return nil
}

// packageYAML is the Package resource that installs a pushed template: name
// is the template's (the server requires they match), ref where it was
// pushed. The namespace is left to the GitOps repository, which sets it,
// since the server reads Packages only from its own. Strings are JSON-
// quoted, which is valid YAML, so nothing needs escaping.
func packageYAML(name, ref string) ([]byte, error) {
	if err := checkPackageName(name); err != nil {
		return nil, err
	}
	if len(ref) > maxPackageRef {
		return nil, fmt.Errorf("the reference %s is longer than the %d characters a Package's spec.ref allows", ref, maxPackageRef)
	}
	q := func(s string) string { b, _ := json.Marshal(s); return string(b) }
	return fmt.Appendf(nil, "apiVersion: %s/%s\nkind: %s\nmetadata:\n  name: %s\nspec:\n  type: %s\n  ref: %s\n",
		kube.Group, kube.Version, kube.Kind, q(name), kube.TypeTemplate, q(ref)), nil
}
