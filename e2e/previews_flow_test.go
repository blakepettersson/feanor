package e2e

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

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
	require.True(t, strings.HasPrefix(pv.PreviewID, "pv3_"), "preview_id %q isn't a stored preview's", pv.PreviewID)
	created := call[struct {
		Project projectOut `json:"project"`
	}](t, b, "create_project", map[string]any{"preview_id": pv.PreviewID}).Project
	assert.Equal(t, "ledger", created.Name, "created %+v", created)

	// A pv2_ ID (the format before previews were stored) is refused, even for
	// a build still served: preview again.
	tok, err := json.Marshal(map[string]any{"v": 2, "t": "go-service", "ver": "1.0.0", "d": pv.Digest, "i": map[string]any{"name": "billing", "owner": "finance"}, "p": "local"})
	require.NoError(t, err)
	msg := toolError(t, b, "create_project", map[string]any{"preview_id": "pv2_" + base64.RawURLEncoding.EncodeToString(tok)})
	assert.Contains(t, msg, "preview_project again", "pv2_ preview")
	// An ID no preview has is refused, saying to preview again.
	msg = toolError(t, b, "create_project", map[string]any{"preview_id": "pv3_" + strings.Repeat("0", 32)})
	assert.Contains(t, msg, "preview_project again", "unknown preview")
}
