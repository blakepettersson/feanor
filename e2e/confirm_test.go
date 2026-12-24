package e2e

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// create_project asks the user through their client before creating, over
// stdio (on the session, or by the client retrying on protocol 2026-07-28)
// and over stateless HTTP (by retrying); declined, nothing is created. An
// older client over stateless HTTP can't be asked, so creates as before.
func TestCreateProjectAsksTheUser(t *testing.T) {
	for _, tc := range []struct {
		name      string
		transport string
		protocol  string // empty: the SDK's latest
		asks      bool
	}{
		{"stdio", "stdio", "2025-11-25", true},
		{"stdio, retried", "stdio", "", true},
		{"http, retried", "http", "", true},
		{"http, older protocol", "http", "2025-11-25", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbURL, outDir := newDB(t), t.TempDir()
			var endpoint string
			if tc.transport == "http" {
				endpoint = serveHTTP(t, dbURL, outDir, nil)
			}
			// Each answer gets its own session, as a user would see it.
			session := func(answer string, asked *[]string) *mcp.ClientSession {
				opts := &mcp.ClientOptions{ElicitationHandler: func(_ context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
					*asked = append(*asked, req.Params.Message)
					return &mcp.ElicitResult{Action: answer}, nil
				}}
				sopts := &mcp.ClientSessionOptions{ProtocolVersion: tc.protocol}
				if tc.transport == "http" {
					return connectWith(t, &mcp.StreamableClientTransport{Endpoint: endpoint}, opts, sopts)
				}
				cmd := exec.CommandContext(t.Context(), feanorBin, "serve", "--transport", "stdio", "--out", outDir, "--templates", filepath.Join(repoRoot, "templates"))
				cmd.Env = append(os.Environ(), "DATABASE_URL="+dbURL, "USER=e2e-user")
				cmd.Stderr = os.Stderr
				return connectWith(t, &mcp.CommandTransport{Command: cmd}, opts, sopts)
			}
			inputs := map[string]any{"name": "ledger", "owner": "finance"}

			var asked []string
			cs := session("decline", &asked)
			pv := call[previewOut](t, cs, "preview_project", map[string]any{"template": "go-service", "inputs": inputs})
			if tc.asks {
				msg := toolError(t, cs, "create_project", map[string]any{"preview_id": pv.PreviewID})
				assert.Contains(t, msg, "the user declined to create the project")
				require.Len(t, asked, 1, "the user is asked once")
				assert.Contains(t, asked[0], "Create ledger at "+filepath.Join(outDir, "ledger"))
				assert.Contains(t, asked[0], "owner: finance")
				_, err := os.Stat(filepath.Join(outDir, "ledger"))
				require.ErrorIs(t, err, os.ErrNotExist, "declined, nothing is created")

				asked = nil
				cs = session("accept", &asked)
			}
			created := call[struct {
				Project projectOut `json:"project"`
			}](t, cs, "create_project", map[string]any{"preview_id": pv.PreviewID}).Project
			assert.Equal(t, "ledger", created.Name)
			assert.Len(t, asked, map[bool]int{true: 1, false: 0}[tc.asks], "asked: %q", asked)
			_, err := os.Stat(filepath.Join(outDir, "ledger"))
			assert.NoError(t, err, "the project was created")
		})
	}
}
