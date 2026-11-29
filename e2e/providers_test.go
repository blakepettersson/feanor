package e2e

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
	require.Len(t, ps, 1, "list_providers = %+v", ps)
	require.Equal(t, "laptop", ps[0].Name, "list_providers")
	require.Equal(t, "local", ps[0].Kind, "list_providers")
	require.True(t, ps[0].Default, "list_providers = %+v", ps)
	require.Contains(t, ps[0].Where, code, "list_providers")

	dir := filepath.Join(code, "payments")
	inputs := map[string]any{"name": "ledger", "owner": "payments"}
	pv := call[previewOut](t, cs, "preview_project", map[string]any{"template": "go-service", "inputs": inputs, "provider": "laptop", "directory": dir})
	assert.Equal(t, "laptop", pv.Provider, "preview's provider")
	assert.Equal(t, filepath.Join(dir, "ledger"), pv.Destination, "preview's destination")
	assert.Len(t, pv.Warnings, 1, "preview's warnings")
	call[struct {
		Project projectOut `json:"project"`
	}](t, cs, "create_project", map[string]any{"preview_id": pv.PreviewID})
	assert.FileExists(t, filepath.Join(dir, "ledger", "README.md"), "project not in the chosen directory")

	// Outside the allowed roots, or an unknown provider: refused at preview.
	inputs = map[string]any{"name": "other", "owner": "payments"}
	msg := toolError(t, cs, "preview_project", map[string]any{"template": "go-service", "inputs": inputs, "directory": t.TempDir()})
	assert.Contains(t, msg, "outside the directories", "directory outside the roots")
	msg = toolError(t, cs, "preview_project", map[string]any{"template": "go-service", "inputs": inputs, "provider": "github"})
	assert.Contains(t, msg, "laptop", "unknown provider")
}
