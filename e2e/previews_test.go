package e2e

import (
	"testing"

	"github.com/blakepettersson/feanor/internal/preview"
	"github.com/blakepettersson/feanor/internal/preview/storetest"
)

// The Postgres preview store behaves as MemoryStore does: the same suite.
func TestPostgresPreviews(t *testing.T) {
	storetest.Run(t, func(t *testing.T) preview.Store {
		t.Helper()
		return openStore(t, newDB(t))
	})
}
