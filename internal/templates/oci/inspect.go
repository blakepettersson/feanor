package oci

import (
	"context"
	"fmt"

	"github.com/opencontainers/go-digest"
)

// Inspected is what a package reference names, as the registry has it now.
type Inspected struct {
	// Ref is the reference as given.
	Ref string
	// Template and Version are what the package's manifest declares.
	Template string
	Version  string
	// Digest is the manifest digest Ref resolved to.
	Digest digest.Digest
}

// Inspect resolves raw and loads the package it names, within the limits a
// server loads one with, to read the template and version it declares: a
// package list records both when it is written. It doesn't verify a
// signature; the server verifies what it serves.
func Inspect(ctx context.Context, raw string, open Opener) (Inspected, error) {
	r := parseRef(raw)
	if r.parseErr != nil {
		return Inspected{}, r.parseErr
	}
	ctx, cancel := context.WithTimeout(ctx, registryTimeout)
	defer cancel()
	target, err := open(r.repository)
	if err != nil {
		return Inspected{}, fmt.Errorf("%s: %w", raw, err)
	}
	desc, err := target.Resolve(ctx, r.ref)
	if err != nil {
		return Inspected{}, fmt.Errorf("%s: resolve: %w", raw, err)
	}
	tpl, err := load(ctx, target, desc)
	if err != nil {
		return Inspected{}, fmt.Errorf("%s (%s): %w", raw, desc.Digest, err)
	}
	if tpl.Manifest.Name != r.name {
		return Inspected{}, fmt.Errorf("%s: the package declares template %q, but its repository is named %q; they must match", raw, tpl.Manifest.Name, r.name)
	}
	return Inspected{Ref: raw, Template: tpl.Manifest.Name, Version: tpl.Manifest.Version, Digest: desc.Digest}, nil
}

// FormatPackages is a packages file listing refs, as `feanor serve
// --packages` reads one.
func FormatPackages(refs []string) ([]byte, error) {
	doc := packagesDoc{Packages: make([]packageEntry, 0, len(refs))}
	for _, r := range refs {
		doc.Packages = append(doc.Packages, packageEntry{Ref: r})
	}
	return encodeYAML(doc)
}
