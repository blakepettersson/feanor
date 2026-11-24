package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestChooseWhereToCreate runs the binary with a local provider that may
// also write under a second root, and creates a project in a directory the
// caller picks there.
func TestChooseWhereToCreate(t *testing.T) {
	out, code := t.TempDir(), t.TempDir()
	cs := startStdioWith(t, newDB(t), out, "--templates", filepath.Join(repoRoot, "templates"),
		"--provider", "laptop=local", "--local-root", code)

	ps := call[struct {
		Providers []struct {
			Name    string `json:"name"`
			Kind    string `json:"kind"`
			Default bool   `json:"default"`
			Where   string `json:"where"`
		} `json:"providers"`
	}](t, cs, "list_providers", nil).Providers
	if len(ps) != 1 || ps[0].Name != "laptop" || ps[0].Kind != "local" || !ps[0].Default || !strings.Contains(ps[0].Where, code) {
		t.Fatalf("list_providers = %+v", ps)
	}

	dir := filepath.Join(code, "payments")
	inputs := map[string]any{"name": "ledger", "owner": "payments"}
	pv := call[previewOut](t, cs, "preview_project", map[string]any{"template": "go-service", "inputs": inputs, "provider": "laptop", "directory": dir})
	if pv.Provider != "laptop" || pv.Destination != filepath.Join(dir, "ledger") || len(pv.Warnings) != 1 {
		t.Errorf("preview: provider %q, destination %q, warnings %v", pv.Provider, pv.Destination, pv.Warnings)
	}
	call[struct {
		Project projectOut `json:"project"`
	}](t, cs, "create_project", map[string]any{"preview_id": pv.PreviewID})
	if _, err := os.Stat(filepath.Join(dir, "ledger", "README.md")); err != nil {
		t.Errorf("project not in the chosen directory: %v", err)
	}

	// Outside the allowed roots, or an unknown provider: refused at preview.
	inputs = map[string]any{"name": "other", "owner": "payments"}
	if msg := toolError(t, cs, "preview_project", map[string]any{"template": "go-service", "inputs": inputs, "directory": t.TempDir()}); !strings.Contains(msg, "outside the directories") {
		t.Errorf("directory outside the roots: %q", msg)
	}
	if msg := toolError(t, cs, "preview_project", map[string]any{"template": "go-service", "inputs": inputs, "provider": "github"}); !strings.Contains(msg, "laptop") {
		t.Errorf("unknown provider: %q", msg)
	}
}
