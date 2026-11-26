package e2e

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestSignedPackage checks keyless verification against a real signature:
// the signed-package workflow pushes a template package, signs it with
// cosign v3 using the workflow's own OIDC identity, and runs this test with
//
//	FEANOR_SIGNED_REF      the pinned reference it signed
//	FEANOR_SIGNER_REGEXP   the certificate subject to trust (the workflow)
//
// Verification uses the public Sigstore instance, through TUF. Elsewhere,
// with no signed package to check, the test is skipped.
func TestSignedPackage(t *testing.T) {
	ref, signer := os.Getenv("FEANOR_SIGNED_REF"), os.Getenv("FEANOR_SIGNER_REGEXP")
	if ref == "" || signer == "" {
		t.Skip("set by the signed-package workflow, which signs a package first")
	}
	policy := func(subjectRegExp string) string {
		p := filepath.Join(t.TempDir(), "trust.yaml")
		body := "signers:\n  - issuer: https://token.actions.githubusercontent.com\n    subjectRegExp: '" + subjectRegExp + "'\n"
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// Trusting the workflow that signed it: the template loads, and the
	// create audit event names the verified signer.
	dbURL, outDir := newDB(t), t.TempDir()
	cs := startStdioWith(t, dbURL, outDir, "--template-ref", ref, "--trust-policy", policy(signer))
	waitForTemplates(t, cs, []string{"go-service"})
	pv := call[previewOut](t, cs, "preview_project", map[string]any{
		"template": "go-service", "inputs": map[string]any{"name": "signed-demo", "owner": "platform"},
	})
	call[struct {
		Project projectOut `json:"project"`
	}](t, cs, "create_project", map[string]any{"preview_id": pv.PreviewID})
	conn, err := pgx.Connect(t.Context(), dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(t.Context()) }()
	var recorded string
	if err := conn.QueryRow(t.Context(), `SELECT details->>'signer' FROM audit_log WHERE action = 'project.create'`).Scan(&recorded); err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(signer).MatchString(recorded) {
		t.Errorf("audit signer %q doesn't match the trusted subject %s", recorded, signer)
	}

	// Trusting someone else: the same package is refused.
	other := startStdioWith(t, newDB(t), t.TempDir(), "--template-ref", ref, "--trust-policy", policy(`^https://github\.com/someone-else/`))
	if msg := settledTemplates(t, other); !strings.Contains(msg, "no signature from a trusted signer") {
		t.Errorf("package signed by an untrusted identity: %q", msg)
	}
}

// settledTemplates returns list_templates' answer once the package has been
// checked. Verification fetches Sigstore's trust root over the network
// first, which can outlast list_templates' own wait, so "still loading" is
// asked again rather than taken as the answer.
func settledTemplates(t *testing.T, cs *mcp.ClientSession) string {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		msg := text(callRaw(t, cs, "list_templates", nil))
		if !strings.Contains(msg, "still loading") {
			return msg
		}
		if time.Now().After(deadline) {
			t.Fatalf("templates still loading after 2m: %s", msg)
		}
		time.Sleep(time.Second)
	}
}
