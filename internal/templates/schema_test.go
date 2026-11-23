package templates

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"go.yaml.in/yaml/v3"
)

func TestSchemaFileIsCurrent(t *testing.T) {
	want, err := ManifestSchema()
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile("../../templates/feanor.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Error("templates/feanor.schema.json is out of date: run make schema")
	}
}

// The schema and the loader must agree on every manifest here. Rules only the
// loader enforces (a default matching its pattern, valid regexps) are left out.
func TestSchemaAgreesWithLoader(t *testing.T) {
	raw, err := ManifestSchema()
	if err != nil {
		t.Fatal(err)
	}
	var schema jsonschema.Schema
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	goService, err := os.ReadFile("../../templates/go-service/feanor.yaml")
	if err != nil {
		t.Fatal(err)
	}

	const head = "name: svc\nversion: 1.0.0\nrepo: {name: x}\n"
	for _, tc := range []struct {
		name, manifest string
		valid          bool
	}{
		{"bundled go-service", string(goService), true},
		{"minimal", head, true},
		{"teams", "name: svc\nversion: 1.0.0\nrepo: {name: x, teams: [{name: \"{{ .owner }}\", permission: maintain}, {name: sre, permission: pull}]}\n", true},
		{"team with an unknown permission", "name: svc\nversion: 1.0.0\nrepo: {name: x, teams: [{name: sre, permission: write}]}\n", false},
		{"team without a permission", "name: svc\nversion: 1.0.0\nrepo: {name: x, teams: [{name: sre}]}\n", false},
		{"team with an empty name", "name: svc\nversion: 1.0.0\nrepo: {name: x, teams: [{name: \" \", permission: pull}]}\n", false},
		{"v-prefixed version", "name: svc\nversion: v1.2.3\nrepo: {name: x}\n", true},
		{"shorthand version", "name: svc\nversion: \"1\"\nrepo: {name: x}\n", true},
		{"pre-release and build", "name: svc\nversion: 2.0.0-rc.1+build.5\nrepo: {name: x}\n", true},
		{"type omitted means string", head + "inputs: [{name: a, default: hello}]\n", true},
		{"int default as a number", head + "inputs: [{name: port, type: int, default: 8080}]\n", true},
		{"int default as a string", head + "inputs: [{name: port, type: int, default: \"8080\"}]\n", true},
		{"bool default as a string", head + "inputs: [{name: d, type: bool, default: \"false\"}]\n", true},
		{"all fields", head + "title: T\ndescription: D\ninputs: [{name: a, description: x, required: true, example: b, pattern: \"^[a-z]+$\", enum: [b, c]}]\nconditions: {f.tmpl: \"true\"}\n", true},

		{"empty title, description, inputs and conditions", head + "title:\ndescription:\ninputs:\nconditions:\n", true},
		{"empty input fields", head + "inputs:\n  - name: a\n    type:\n    description:\n    default:\n    example:\n    pattern:\n    enum:\n", true},
		{"empty type string means string", head + "inputs: [{name: a, type: \"\", default: x}]\n", true},
		{"null default for an int", head + "inputs: [{name: p, type: int, default: null}]\n", true},
		{"pre-release with letters and zeros", "name: svc\nversion: 1.0.0-0a.01b.0\nrepo: {name: x}\n", true},

		{"empty list items and map values", "name: svc\nversion: 1.0.0\nrepo:\n  name: x\n  topics:\n    -\ninputs:\n  - name: a\n    enum: [b, null]\nconditions:\n  f:\n", true},

		{"unknown top-level key", head + "inptus: []\n", false},
		{"miscased key", head + "inputs: [{name: p, Type: int, default: 5}]\n", false},
		{"blank repo name", "name: svc\nversion: 1.0.0\nrepo: {name: \"  \"}\n", false},
		{"empty version", "name: svc\nversion:\nrepo: {name: x}\n", false},
		{"empty repo name", "name: svc\nversion: 1.0.0\nrepo: {name: }\n", false},
		{"numeric pre-release with a leading zero", "name: svc\nversion: 1.0.0-01\nrepo: {name: x}\n", false},
		{"unknown input key", head + "inputs: [{name: a, requird: true}]\n", false},
		{"missing version", "name: svc\nrepo: {name: x}\n", false},
		{"missing repo name", "name: svc\nversion: 1.0.0\nrepo: {private: true}\n", false},
		{"unknown repo key", "name: svc\nversion: 1.0.0\nrepo: {name: x, visibility: public}\n", false},
		{"uppercase template name", "name: Svc\nversion: 1.0.0\nrepo: {name: x}\n", false},
		{"dashed input name", head + "inputs: [{name: module-prefix}]\n", false},
		{"unknown input type", head + "inputs: [{name: a, type: float}]\n", false},
		{"version not semver", "name: svc\nversion: latest\nrepo: {name: x}\n", false},
		{"four-part version", "name: svc\nversion: 1.0.0.0\nrepo: {name: x}\n", false},
		{"pre-release on a short version", "name: svc\nversion: 1.2-rc.1\nrepo: {name: x}\n", false},
		{"int default not a number", head + "inputs: [{name: port, type: int, default: lots}]\n", false},
		{"bool default not a bool", head + "inputs: [{name: d, type: bool, default: maybe}]\n", false},
		{"string default as a number", head + "inputs: [{name: a, default: 5}]\n", false},
		{"string example as a bool", head + "inputs: [{name: a, required: true, example: true}]\n", false},
		{"topics not a list", "name: svc\nversion: 1.0.0\nrepo: {name: x, topics: feanor}\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, loadErr := ParseManifest([]byte(tc.manifest))
			if (loadErr == nil) != tc.valid {
				t.Fatalf("loader: err = %v, want valid=%v (fix the test case)", loadErr, tc.valid)
			}
			var doc any
			if err := yaml.Unmarshal([]byte(tc.manifest), &doc); err != nil {
				t.Fatal(err)
			}
			b, err := json.Marshal(doc) // the validator wants JSON values
			if err != nil {
				t.Fatal(err)
			}
			var instance any
			if err := json.Unmarshal(b, &instance); err != nil {
				t.Fatal(err)
			}
			schemaErr := resolved.Validate(instance)
			if (schemaErr == nil) != tc.valid {
				t.Errorf("schema: err = %v, want valid=%v (the loader agrees with valid=%v)", schemaErr, tc.valid, tc.valid)
			}
		})
	}
}
