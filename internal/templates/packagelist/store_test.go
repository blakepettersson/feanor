package packagelist_test

import (
	"testing"

	"github.com/blakepettersson/feanor/internal/templates/packagelist"
	"github.com/blakepettersson/feanor/internal/templates/packagelist/storetest"
)

func TestMemoryStore(t *testing.T) {
	storetest.Run(t, func(*testing.T) packagelist.Store { return &packagelist.MemoryStore{} })
}
