package templatise

import (
	"errors"
	"math"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// Fake credentials, put together at run time so this file never holds a
// whole one: secret scanners (and GitHub's push protection) would flag it.
var (
	fakeAWS    = "AK" + "IA" + "QYLPMN5HHHFPZAM2"
	fakeGitHub = "gh" + "p_" + "aB3dE5fG7hJ9kL1mN2pQ4rS6tU8vW0xYz1Ab"
	fakeKey    = "-----BEGIN RSA PRI" + "VATE KEY-----\n" + strings.Repeat("MIIEowIBAAKCAQEAu1SU1LfVLPHCozMxH2Mo4lgOEePzNm0tRgeLezV6ffAt0gun\n", 2) + "-----END RSA PRI" + "VATE KEY-----\n"
	fakeAPIKey = "Zx8Qw2Er4Ty6Ui8Op0As2Df4Gh6Jk8Lz"
	fakeAzure  = "abc" + "8Q~" + "aB3dE5fG7hJ9kL1mN2pQ4rS6tU8vW0xY"
)

func TestSecretRulesCompile(t *testing.T) {
	rs, err := rules()
	if err != nil {
		t.Fatal(err)
	}
	if len(rs.Rules) < 200 {
		t.Errorf("%d rules; the embedded gitleaks set has over 200", len(rs.Rules))
	}
}

func rulesFound(t *testing.T, files map[string]string) []string {
	t.Helper()
	found, err := FindSecrets(source(files))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range found {
		got = append(got, s.Path+":"+s.Rule)
	}
	return got
}

func TestFindSecretsByContent(t *testing.T) {
	for name, tc := range map[string]struct {
		content string
		want    []string // path:rule
	}{
		"aws key":          {"aws_access_key_id = " + fakeAWS + "\n", []string{"f.ini:aws-access-token"}},
		"github token":     {"GITHUB_TOKEN=" + fakeGitHub + "\n", []string{"f.ini:github-pat"}},
		"private key":      {fakeKey, []string{"f.ini:private-key"}},
		"generic api key":  {`api_key = "` + fakeAPIKey + `"` + "\n", []string{"f.ini:generic-api-key"}},
		"allowed line":     {"aws_access_key_id = " + fakeAWS + " # gitleaks:allow\n", nil},
		"low entropy":      {"aws_access_key_id = " + "AK" + "IA" + "AAAAAAAAAAAAAAAA\n", nil},
		"rule allowlist":   {"aws_access_key_id = " + "AK" + "IA" + "IOSFODNN7EXAMPLE\n", nil}, // AWS's documented example key
		"from environment": {"token: ${GITHUB_TOKEN}\npassword = os.Getenv(\"DB_PASSWORD\")\n", nil},
		"a word":           {"password = \"changeme\"\n", nil},
		"plain code":       {"package main\n\nfunc main() { println(\"hello\") }\n", nil},
	} {
		if got := rulesFound(t, map[string]string{"f.ini": tc.content}); !slices.Equal(got, tc.want) {
			t.Errorf("%s: found %v, want %v", name, got, tc.want)
		}
	}
	// Invalid UTF-8 (a Latin-1 comment) is still text to scan.
	if got := rulesFound(t, map[string]string{"latin1.ini": "# caf\xe9\naws_access_key_id = " + fakeAWS + "\n"}); !slices.Equal(got, []string{"latin1.ini:aws-access-token"}) {
		t.Errorf("latin-1: %v", got)
	}
	// azure-ad-client-secret's match starts with the previous line's
	// newline: the finding is on the next line, and a gitleaks:allow on the
	// previous line doesn't let it through.
	found, err := FindSecrets(source(map[string]string{"a.ini": "x=1 # gitleaks:allow\n" + fakeAzure + "\n"}))
	if err != nil || len(found) != 1 || found[0].Rule != "azure-ad-client-secret" || found[0].Line != 2 {
		t.Errorf("a match after a newline: %+v, %v", found, err)
	}
	// The global allowlist skips files by path: go.sum is all hashes.
	if got := rulesFound(t, map[string]string{"go.sum": "aws_access_key_id = " + fakeAWS + "\n"}); len(got) != 0 {
		t.Errorf("go.sum: %v", got)
	}
	// Binary content isn't scanned (blob.dat, which gitleaks' path
	// allowlist doesn't cover); path-only rules still apply.
	if got := rulesFound(t, map[string]string{"blob.dat": "\x00" + fakeAWS, "cert.p12": "\x00"}); !slices.Equal(got, []string{"cert.p12:file-name", "cert.p12:pkcs12-file"}) {
		t.Errorf("binary files: %v", got)
	}
}

func TestFindSecretsByName(t *testing.T) {
	for p, want := range map[string]bool{
		".env": true, "config/.env.production": true, ".env.example": false, ".env.sample": false,
		"deploy/server.pem": true, "tls.key": true, "app.jks": true, "keys/id_rsa": true, "keys/id_ed25519": true, "keys/id_rsa.pub": false,
		"credentials.json": true, "gcp-credentials.json": false, ".netrc": true, ".git-credentials": true,
		"ops/.kube/config": true, "kubeconfig": true, "infra/terraform.tfstate": true, "infra/terraform.tfstate.backup": true,
		"README.md": false, "keyboard.go": false,
		".env.local.example": false, ".env.local": true, "home/.aws/credentials": true, "aws/credentials.go": false,
		".aws/credentials": true, "my.aws/credentials": false, "ops/x.kube/config": false,
	} {
		_, got := secretName(p, nil)
		if got != want {
			t.Errorf("secretName(%q) = %v, want %v", p, got, want)
		}
	}
	for content, want := range map[string]bool{
		"//registry.npmjs.org/:_authToken=npm_abc123\n":     true,
		"//registry.npmjs.org/:_authToken=${NPM_TOKEN}\n":   false,
		"registry=https://registry.npmjs.org/\n":            false,
		"; _authToken=old\n":                                false,
		"[pypi]\nusername = __token__\npassword = pypi-x\n": true,
		"//r/:_authToken=\nregistry=https://r/\n":           false, // an empty value doesn't take the next line
		"npmAuthToken: \"${NPM_TOKEN}\"\n":                  false,
		"npmAuthToken: \"npm_abc123\"\n":                    true,
		"npmAuthIdent: \"user:pass\"\n":                     true,
		"\"//r/:_authToken\" \"npm_abc123\"\n":              true,
		"_authToken = ${NPM_TOKEN}\n":                       false,
		"\"//r/:_authToken\" \"${NPM_TOKEN}\"\n":            false,
		"'npmAuthToken': npm_abc123\n":                      true,
		"npmAuthToken: ~\n":                                 false,
		"npmAuthToken: # set in CI\n":                       false,
		"\"//r/:_authToken\" # filled by CI\n":              false,
		"[pypi]\npassword = =abc\n":                         true,
		"_auth=${MY_TOKEN:-x}\n":                            false, // the key ends at the first =
	} {
		name := ".npmrc"
		switch {
		case strings.Contains(content, "[pypi]"):
			name = ".pypirc"
		case strings.Contains(content, "npmAuth"):
			name = ".yarnrc.yml"
		case strings.HasPrefix(content, "\""):
			name = ".yarnrc"
		}
		if _, got := secretName(name, []byte(content)); got != want {
			t.Errorf("%s %q: %v, want %v", name, content, got, want)
		}
	}
}

// The allowlist semantics, on a rule set of our own: OR (any regex or
// stopword) and AND (every condition given, paths included).
func TestAllowlists(t *testing.T) {
	rs := &ruleSet{Rules: []rule{{
		ID: "demo", Regex: `secret=(\w+)`, Keywords: []string{"secret="},
		Allowlists: []allowlist{
			{Condition: "OR", RegexTarget: "secret", Regexes: []string{`^test`}},
			{Condition: "OR", Stopwords: []string{"dummy"}},
			{Condition: "AND", RegexTarget: "line", Paths: []string{`\.md$`}, Regexes: []string{`example`}},
			{Condition: "OR", Paths: []string{`^vendor/`}},
		},
	}}}
	if err := rs.compile(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path, content string
		found         bool
	}{
		{"a.txt", "secret=realvalue", true},
		{"a.txt", "secret=testvalue", false},     // regex on the secret
		{"a.txt", "secret=DummyValue", false},    // a stopword, matched case-insensitively
		{"a.md", "an example: secret=x1", false}, // AND: path and line regex
		{"a.txt", "an example: secret=x1", true}, // AND: the path doesn't match
		{"a.md", "secret=x1", true},              // AND: the line regex doesn't match
		{"vendor/x.txt", "secret=realvalue", false},
		{"a.txt", "nothing here", false},
	} {
		if got := len(rs.scan(tc.path, []byte(tc.content))) > 0; got != tc.found {
			t.Errorf("%s %q: found %v, want %v", tc.path, tc.content, got, tc.found)
		}
	}
}

func TestSecretGroupAndEntropy(t *testing.T) {
	r := rule{regex: regexp.MustCompile(`(a)?key=(\w+)`)}
	if got := r.secret("key=value"); got != "value" { // the first non-empty group
		t.Errorf("first group: %q", got)
	}
	r.SecretGroup = 2
	if got := r.secret("akey=value"); got != "value" {
		t.Errorf("secret group: %q", got)
	}
	for s, want := range map[string]float64{"": 0, "aaaa": 0, "ab": 1, "abcd": 2} {
		if got := entropy(s); math.Abs(got-want) > 1e-9 {
			t.Errorf("entropy(%q) = %v, want %v", s, got, want)
		}
	}
}

// The bundled templates, and projects made from them, are clean: a false
// positive there would refuse every init of a Feanor-made project.
func TestBundledTemplatesHaveNoSecrets(t *testing.T) {
	matches, err := filepath.Glob("../../templates/*/files")
	if err != nil || len(matches) == 0 {
		t.Fatalf("no bundled templates: %v", err)
	}
	for _, dir := range matches {
		src, err := Select(t.Context(), dir, nil)
		if err != nil {
			t.Fatal(err)
		}
		found, err := FindSecrets(src)
		if err != nil || len(found) > 0 {
			t.Errorf("%s: %+v, %v", dir, found, err)
		}
	}
}

func TestPlanInitSecrets(t *testing.T) {
	src := source(map[string]string{
		"README.md":  "# billing-api\n",
		"config.ini": "aws_access_key_id = " + fakeAWS + "\n",
		".env":       "X=1\n",
	})
	opts := InitOptions{Name: "x", Replacements: []Replacement{{Value: "billing-api", Input: "name"}}}
	_, err := PlanInit(src, opts)
	var se *SecretsError
	if !errors.As(err, &se) || len(se.Found) != 2 {
		t.Fatalf("err = %v", err)
	}
	// The error says where, never what.
	if msg := err.Error(); !strings.Contains(msg, "config.ini:1  aws-access-token") || !strings.Contains(msg, ".env  file-name") || strings.Contains(msg, fakeAWS) {
		t.Errorf("message = %s", msg)
	}

	opts.AllowFiles = []string{"config.ini"}
	if _, err := PlanInit(src, opts); !errors.As(err, &se) || len(se.Found) != 1 || se.Found[0].Path != ".env" || !strings.HasPrefix(err.Error(), "1 likely secret in") {
		t.Errorf("one let through: %v", err)
	}
	opts.AllowFiles = []string{"./config.ini", ".env"}
	plan, err := PlanInit(src, opts)
	if err != nil || len(plan.AllowedSecrets) != 2 {
		t.Errorf("both let through: %+v, %v", plan.AllowedSecrets, err)
	}
	opts.AllowFiles = []string{"config.ini", ".env", "./nope.txt"}
	if _, err := PlanInit(src, opts); err == nil || !strings.Contains(err.Error(), "--allow-file ./nope.txt:") {
		t.Errorf("an unknown --allow-file: %v", err)
	}
}
