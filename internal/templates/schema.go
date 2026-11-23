package templates

import (
	"encoding/json"
	"slices"

	"github.com/google/jsonschema-go/jsonschema"
)

// semverPattern is the version syntax golang.org/x/mod/semver accepts once
// Feanor adds the leading "v": MAJOR, MAJOR.MINOR or MAJOR.MINOR.PATCH, with a
// pre-release and build only on the full form. A numeric pre-release
// identifier has no leading zeros.
const semverPattern = `^v?(0|[1-9][0-9]*)(\.(0|[1-9][0-9]*)|\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)` +
	`(-(0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)(\.(0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*))*)?` +
	`(\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?)?$`

// inputDescriptions are for template authors, so they live here rather than
// in jsonschema tags on Input (see Input).
var inputDescriptions = map[string]string{
	"name":        "The name templates use: {{ .name }}. Lowercase letters, digits and _.",
	"type":        `string (the default), int or bool. Values are converted, so "8080" works for an int.`,
	"description": "Shown to the developer by the agent: say what the input is for and what a good value looks like.",
	"required":    "The developer must give a value; an empty string doesn't count.",
	"default":     "Used when no value is given. Must satisfy type, pattern and enum.",
	"example":     "A realistic value, shown to developers and used by feanor templates validate. Never filled in for the developer. Required inputs without a default or enum need one.",
	"pattern":     "A Go regular expression the value must match. Anchor it (^...$).",
	"enum":        "The allowed values.",
}

// ManifestSchema returns the JSON Schema (draft 2020-12) for feanor.yaml, for
// editor completion and inline errors. It is generated from Manifest; rules
// the loader enforces with regular expressions and constants are added from
// those same values. ParseManifest and Check stay authoritative: a few rules
// (a default matching its pattern or enum, a valid regexp, unique input
// names, int range) aren't expressed here.
func ManifestSchema() ([]byte, error) {
	s, err := jsonschema.For[Manifest](nil)
	if err != nil {
		return nil, err
	}
	s.Schema = "https://json-schema.org/draft/2020-12/schema"
	s.Title = "Feanor template manifest (feanor.yaml)"
	s.Description = "Describes a Feanor project template. See docs/templates.md."

	in := s.Properties["inputs"].Items
	// type may be left out in feanor.yaml (it defaults to string); the tag
	// keeps it required in list_templates' output, where it is always set.
	in.Required = slices.DeleteFunc(in.Required, func(p string) bool { return p == "type" })
	for name, desc := range inputDescriptions {
		in.Properties[name].Description = desc
	}

	allowNull(s)
	s.Properties["name"].Pattern = tmplNameRe.String()
	s.Properties["version"].Pattern = semverPattern
	// The loader trims repo.name before requiring it.
	s.Properties["repo"].Properties["name"].Pattern = `\S`
	team := s.Properties["repo"].Properties["teams"].Items
	team.Properties["name"].Pattern = `\S`
	team.Properties["permission"].Enum = make([]any, 0, len(teamPermissions))
	for _, perm := range teamPermissions {
		team.Properties["permission"].Enum = append(team.Properties["permission"].Enum, perm)
	}
	in.Properties["name"].Pattern = identRe.String()
	// "" and null both mean string, as in validate().
	in.Properties["type"].Enum = []any{string(TypeString), string(TypeInt), string(TypeBool), "", nil}
	// default and example take the input's type; values are converted the way
	// Input.coerce does (strconv.Atoi and strconv.ParseBool accept strings).
	valueOfType := func(typ InputType, then *jsonschema.Schema) *jsonschema.Schema {
		cond := &jsonschema.Schema{Properties: map[string]*jsonschema.Schema{"type": {Const: new(any(string(typ)))}}}
		// An absent property passes "properties", which is right for string
		// (the default type) but not for the others. "" and null are string too.
		if typ == TypeString {
			cond.Properties["type"] = &jsonschema.Schema{Enum: []any{string(TypeString), "", nil}}
		} else {
			cond.Required = []string{"type"}
		}
		// A null default or example is the same as none.
		then = &jsonschema.Schema{AnyOf: []*jsonschema.Schema{{Type: "null"}, then}}
		return &jsonschema.Schema{
			If:   cond,
			Then: &jsonschema.Schema{Properties: map[string]*jsonschema.Schema{"default": then, "example": then}},
		}
	}
	in.AllOf = []*jsonschema.Schema{
		valueOfType(TypeString, &jsonschema.Schema{Type: "string"}),
		valueOfType(TypeInt, &jsonschema.Schema{AnyOf: []*jsonschema.Schema{
			{Type: "integer"},
			{Type: "string", Pattern: `^[+-]?[0-9]+$`},
		}}),
		valueOfType(TypeBool, &jsonschema.Schema{AnyOf: []*jsonschema.Schema{
			{Type: "boolean"},
			{Type: "string", Enum: []any{"1", "t", "T", "TRUE", "true", "True", "0", "f", "F", "FALSE", "false", "False"}},
		}}),
	}

	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// allowNull lets every optional property of s and its nested objects be null:
// an empty YAML value (`title:`) is null, and the loader treats it as unset.
// Required properties stay non-null, as the loader rejects them empty.
func allowNull(s *jsonschema.Schema) {
	if s == nil {
		return
	}
	for name, p := range s.Properties {
		if p.Type != "" && !slices.Contains(s.Required, name) {
			p.Types, p.Type = []string{"null", p.Type}, ""
		}
		// Empty list items (`- `) and map values (`key:`) are null too.
		for _, v := range []*jsonschema.Schema{p.Items, p.AdditionalProperties} {
			if v != nil && v.Type != "" && v.Type != "object" {
				v.Types, v.Type = []string{"null", v.Type}, ""
			}
		}
		allowNull(p)
		allowNull(p.Items)
	}
}
