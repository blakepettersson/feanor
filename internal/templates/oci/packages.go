package oci

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// A packages file lists the template packages a server serves:
//
//	packages:
//	  - ref: ghcr.io/acme/feanor-templates/go-service:1.2.0@sha256:…
//	  - ref: ghcr.io/acme/feanor-templates/python-service:0.4.0
//
// It is the operator's, promoted through GitOps like any other config (in a
// cluster, a ConfigMap), and `feanor serve --packages` follows it as it
// changes. This file is the pure part: parsing and editing it.

// MaxPackagesFile bounds a packages file. A thousand references fit in a
// fraction of it; anything larger is a mistake, not a catalog.
const MaxPackagesFile = 1 << 20

// packagesKey is the file's one top-level key. An object rather than a bare
// list, so the format can grow (other package kinds, settings) without
// breaking files written today. Keys a server doesn't know are ignored, so
// during a rolling deploy an older replica still reads a file written for a
// newer one; a misspelt key that matters still fails, as the field it was
// meant to set is then missing.
const packagesKey = "packages"

type packagesDoc struct {
	Packages []packageEntry `yaml:"packages"`
}

// packageEntry is one package. A mapping rather than a bare string, so an
// entry can grow fields as packages do.
type packageEntry struct {
	Ref string `yaml:"ref"`
}

// ParsePackages reads a packages file. Every reference must parse and name a
// different template; unknown keys are ignored (see packagesKey). Unlike
// SetRefs, which keeps bad references as errors, a file with any problem is
// refused whole, so the server can keep the last good set instead of serving
// part of a broken edit.
func ParsePackages(b []byte) ([]string, error) {
	if len(b) > MaxPackagesFile {
		return nil, fmt.Errorf("%d bytes; the limit is %d", len(b), MaxPackagesFile)
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	var doc struct {
		// A pointer, to tell a missing key from an empty list.
		Packages *[]packageEntry `yaml:"packages"`
	}
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("empty; want a %q list of refs (%s: [] serves none)", packagesKey, packagesKey)
		}
		return nil, err
	}
	// A second document would be ignored, so whoever wrote it would believe
	// packages are served that aren't.
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("want a single YAML document")
	}
	if doc.Packages == nil {
		return nil, fmt.Errorf("no %q list; write %s: [] to serve none", packagesKey, packagesKey)
	}
	refs := make([]string, 0, len(*doc.Packages))
	byName := map[string]string{}
	var errs []error
	for i, p := range *doc.Packages {
		r := parseRef(strings.TrimSpace(p.Ref))
		switch {
		case r.raw == "":
			errs = append(errs, fmt.Errorf("%s[%d]: ref is empty", packagesKey, i))
			continue
		case r.parseErr != nil:
			errs = append(errs, fmt.Errorf("%s[%d]: %w", packagesKey, i, r.parseErr))
			continue
		}
		// Two packages of one template would make which one is served
		// depend on the order of the list.
		if prev, ok := byName[r.name]; ok {
			errs = append(errs, fmt.Errorf("%s[%d]: %s and %s are both template %q; list each template once", packagesKey, i, prev, r.raw, r.name))
			continue
		}
		byName[r.name] = r.raw
		refs = append(refs, r.raw)
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return refs, nil
}

// SetPackage returns the packages file b with ref as its template's entry:
// replacing the entry of the same template, or appended. An empty b starts a
// new file. Comments and the other entries are kept; the file is refused if
// it doesn't parse, so a broken file is never rewritten into a different one,
// and so is a list or entry written with YAML aliases or merge keys, which
// can't be edited in place without changing what else they stand for.
func SetPackage(b []byte, ref string) ([]byte, error) {
	r := parseRef(ref)
	if r.parseErr != nil {
		return nil, r.parseErr
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return encodeYAML(packagesDoc{Packages: []packageEntry{{Ref: ref}}})
	}
	refs, err := ParsePackages(b)
	if err != nil {
		return nil, err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return nil, err
	}
	// ParsePackages has checked the shape: a mapping holding the list.
	root := doc.Content[0]
	var list *yaml.Node
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == packagesKey {
			list = root.Content[i+1]
		}
	}
	// refs holds the list's entries in order, since every one parsed; a list
	// that is itself an alias has no entries of its own to line up.
	if list == nil || list.Kind != yaml.SequenceNode || len(list.Content) != len(refs) {
		return nil, fmt.Errorf("the %q list is written with a YAML alias; edit it by hand", packagesKey)
	}
	entry := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Content: []*yaml.Node{
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: "ref"},
		{Kind: yaml.ScalarNode, Tag: "!!str", Value: ref},
	}}
	if i := slices.IndexFunc(refs, func(x string) bool { return parseRef(x).name == r.name }); i >= 0 {
		value := refScalar(list.Content[i])
		if value == nil {
			return nil, fmt.Errorf("%s[%d] (%s) is written with a YAML alias or merge key; edit it by hand", packagesKey, i, refs[i])
		}
		value.Value = ref
	} else {
		// A flow-style empty list (packages: []) would put the new entry
		// on the same line; block style reads better in a diff.
		list.Style = 0
		list.Content = append(list.Content, entry)
	}
	return encodeYAML(&doc)
}

// refScalar is the value node of entry's own ref key, or nil when the entry
// isn't a plain mapping holding one (an alias, or a ref from a merge key).
func refScalar(entry *yaml.Node) *yaml.Node {
	if entry.Kind != yaml.MappingNode {
		return nil
	}
	for j := 0; j+1 < len(entry.Content); j += 2 {
		if k, v := entry.Content[j], entry.Content[j+1]; k.Value == "ref" && v.Kind == yaml.ScalarNode {
			return v
		}
	}
	return nil
}

// encodeYAML writes v with two-space indents, as YAML in a GitOps
// repository usually is (the library's default is four).
func encodeYAML(v any) ([]byte, error) {
	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
