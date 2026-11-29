package preview_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/blakepettersson/feanor/internal/preview"
	"github.com/blakepettersson/feanor/internal/preview/storetest"
)

func TestMemoryStore(t *testing.T) {
	storetest.Run(t, func(*testing.T) preview.Store { return preview.NewMemoryStore() })
}

func TestIDs(t *testing.T) {
	a, b := preview.NewID(), preview.NewID()
	if a == b || !strings.HasPrefix(a, preview.IDPrefix) || !preview.ValidID(a) {
		t.Errorf("NewID = %q, %q", a, b)
	}
	for _, bad := range []string{"", "pv3_", "pv2_" + strings.Repeat("a", 32), preview.IDPrefix + strings.Repeat("a", 31), preview.IDPrefix + strings.Repeat("A", 32), preview.IDPrefix + strings.Repeat("g", 32), a + "0"} {
		if preview.ValidID(bad) {
			t.Errorf("ValidID(%q) = true", bad)
		}
	}
}

func TestLifetime(t *testing.T) {
	t0 := storetest.T0
	r := preview.New(preview.Record{ID: preview.NewID()}, t0)
	// Stored past Lifetime, so a create begun within it can still keep it.
	if !r.CreatedAt.Equal(t0) || !r.SweepAfter.After(t0.Add(preview.Lifetime)) {
		t.Errorf("New = %+v", r)
	}
	if err := preview.Creatable(r, t0.Add(preview.Lifetime)); err != nil {
		t.Errorf("at Lifetime: %v", err)
	}
	if err := preview.Creatable(r, t0.Add(preview.Lifetime+time.Second)); !errors.Is(err, preview.ErrExpired) {
		t.Errorf("past Lifetime: %v; want ErrExpired", err)
	}
	if !preview.Recent(r, t0.Add(preview.Lifetime-time.Second)) || preview.Recent(r, t0.Add(preview.Lifetime)) {
		t.Error("Recent disagrees with Lifetime")
	}
	if preview.Swept(r, t0.Add(preview.Lifetime+time.Second)) {
		t.Error("swept just past Lifetime: a create begun within it couldn't keep it for its link")
	}
	if preview.Swept(r, r.SweepAfter.Add(-time.Second)) || !preview.Swept(r, r.SweepAfter) {
		t.Error("Swept disagrees with SweepAfter")
	}
	link := t0.Add(5 * time.Hour)
	if k := preview.Kept(r, link); !k.SweepAfter.Equal(link) {
		t.Errorf("Kept(later) = %v", k.SweepAfter)
	}
	if k := preview.Kept(r, t0); !k.SweepAfter.Equal(r.SweepAfter) {
		t.Errorf("Kept(earlier) shortened it to %v", k.SweepAfter)
	}
}
