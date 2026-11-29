package e2e

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// A preview is stored in the database, so a create on another replica works:
// two servers, one database, preview on one and create on the other.
func TestPreviewOnOneReplicaCreateOnAnother(t *testing.T) {
	dbURL, outDir := newDB(t), t.TempDir()
	a, _ := startHTTP(t, dbURL, outDir)
	b, _ := startHTTP(t, dbURL, outDir)
	inputs := map[string]any{"name": "ledger", "owner": "finance"}
	pv := call[previewOut](t, a, "preview_project", map[string]any{"template": "go-service", "inputs": inputs})
	if !strings.HasPrefix(pv.PreviewID, "pv3_") {
		t.Fatalf("preview_id %q isn't a stored preview's", pv.PreviewID)
	}
	created := call[struct {
		Project projectOut `json:"project"`
	}](t, b, "create_project", map[string]any{"preview_id": pv.PreviewID}).Project
	if created.Name != "ledger" {
		t.Errorf("created %+v", created)
	}

	// A pv2_ ID, as the previous release's replicas made them, still works
	// while its build is current.
	tok, err := json.Marshal(map[string]any{"v": 2, "t": "go-service", "ver": "1.0.0", "d": pv.Digest, "i": map[string]any{"name": "billing", "owner": "finance"}, "p": "local"})
	require.NoError(t, err)
	old := call[struct {
		Project projectOut `json:"project"`
	}](t, b, "create_project", map[string]any{"preview_id": "pv2_" + base64.RawURLEncoding.EncodeToString(tok)}).Project
	if old.Name != "billing" {
		t.Errorf("created from a pv2_ ID: %+v", old)
	}
	// An ID no preview has is refused, saying to preview again.
	if msg := toolError(t, b, "create_project", map[string]any{"preview_id": "pv3_" + strings.Repeat("0", 32)}); !strings.Contains(msg, "preview_project again") {
		t.Errorf("unknown preview: %q", msg)
	}
}
