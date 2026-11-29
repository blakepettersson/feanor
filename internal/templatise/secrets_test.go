package templatise

import (
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
	require.NoError(t, err)
	assert.GreaterOrEqual(t, len(rs.Rules), 200, "the embedded gitleaks set has over 200 rules")
}

func rulesFound(t *testing.T, files map[string]string) []string {
	t.Helper()
	found, err := FindSecrets(source(files))
	require.NoError(t, err)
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
		assert.Equal(t, tc.want, rulesFound(t, map[string]string{"f.ini": tc.content}), name)
	}
	// Invalid UTF-8 (a Latin-1 comment) is still text to scan.
	assert.Equal(t, []string{"latin1.ini:aws-access-token"}, rulesFound(t, map[string]string{"latin1.ini": "# caf\xe9\naws_access_key_id = " + fakeAWS + "\n"}), "latin-1")
	// azure-ad-client-secret's match starts with the previous line's
	// newline: the finding is on the next line, and a gitleaks:allow on the
	// previous line doesn't let it through.
	found, err := FindSecrets(source(map[string]string{"a.ini": "x=1 # gitleaks:allow\n" + fakeAzure + "\n"}))
	require.NoError(t, err, "a match after a newline")
	require.Len(t, found, 1, "a match after a newline")
	assert.Equal(t, "azure-ad-client-secret", found[0].Rule, "a match after a newline")
	assert.Equal(t, 2, found[0].Line, "a match after a newline")
	// The global allowlist skips files by path: go.sum is all hashes.
	assert.Empty(t, rulesFound(t, map[string]string{"go.sum": "aws_access_key_id = " + fakeAWS + "\n"}), "go.sum")
	// Binary content isn't scanned (blob.dat, which gitleaks' path
	// allowlist doesn't cover); path-only rules still apply.
	assert.Equal(t, []string{"cert.p12:file-name", "cert.p12:pkcs12-file"}, rulesFound(t, map[string]string{"blob.dat": "\x00" + fakeAWS, "cert.p12": "\x00"}), "binary files")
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
		assert.Equal(t, want, got, "secretName(%q)", p)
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
		_, got := secretName(name, []byte(content))
		assert.Equal(t, want, got, "%s %q", name, content)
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
	require.NoError(t, rs.compile())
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
		got := len(rs.scan(tc.path, []byte(tc.content))) > 0
		assert.Equal(t, tc.found, got, "%s %q: found", tc.path, tc.content)
	}
}

func TestSecretGroupAndEntropy(t *testing.T) {
	r := rule{regex: regexp.MustCompile(`(a)?key=(\w+)`)}
	assert.Equal(t, "value", r.secret("key=value"), "first group") // the first non-empty group
	r.SecretGroup = 2
	assert.Equal(t, "value", r.secret("akey=value"), "secret group")
	for s, want := range map[string]float64{"": 0, "aaaa": 0, "ab": 1, "abcd": 2} {
		assert.InDelta(t, want, entropy(s), 1e-9, "entropy(%q)", s)
	}
}

// The bundled templates, and projects made from them, are clean: a false
// positive there would refuse every init of a Feanor-made project.
func TestBundledTemplatesHaveNoSecrets(t *testing.T) {
	matches, err := filepath.Glob("../../templates/*/files")
	require.NoError(t, err)
	require.NotEmpty(t, matches, "no bundled templates")
	for _, dir := range matches {
		src, err := Select(t.Context(), dir, nil)
		require.NoError(t, err)
		found, err := FindSecrets(src)
		require.NoError(t, err, dir)
		assert.Empty(t, found, dir)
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
	require.ErrorAs(t, err, &se)
	require.Len(t, se.Found, 2)
	// The error says where, never what.
	msg := err.Error()
	assert.Contains(t, msg, "config.ini:1  aws-access-token")
	assert.Contains(t, msg, ".env  file-name")
	assert.NotContains(t, msg, fakeAWS)

	opts.AllowFiles = []string{"config.ini"}
	_, err = PlanInit(src, opts)
	require.ErrorAs(t, err, &se, "one let through")
	require.Len(t, se.Found, 1, "one let through")
	assert.Equal(t, ".env", se.Found[0].Path, "one let through")
	assert.True(t, strings.HasPrefix(err.Error(), "1 likely secret in"), "one let through: %v", err)
	opts.AllowFiles = []string{"./config.ini", ".env"}
	plan, err := PlanInit(src, opts)
	require.NoError(t, err, "both let through")
	assert.Len(t, plan.AllowedSecrets, 2, "both let through")
	opts.AllowFiles = []string{"config.ini", ".env", "./nope.txt"}
	_, err = PlanInit(src, opts)
	assert.ErrorContains(t, err, "--allow-file ./nope.txt:", "an unknown --allow-file")
}
