package preview_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blakepettersson/feanor/internal/preview"
	"github.com/blakepettersson/feanor/internal/preview/storetest"
)

func TestMemoryStore(t *testing.T) {
	storetest.Run(t, func(*testing.T) preview.Store { return preview.NewMemoryStore() })
}

func TestIDs(t *testing.T) {
	a, b := preview.NewID(), preview.NewID()
	assert.NotEqual(t, a, b, "NewID twice")
	assert.True(t, strings.HasPrefix(a, preview.IDPrefix), "NewID = %q", a)
	assert.True(t, preview.ValidID(a), "NewID = %q", a)
	for _, bad := range []string{"", "pv3_", "pv2_" + strings.Repeat("a", 32), preview.IDPrefix + strings.Repeat("a", 31), preview.IDPrefix + strings.Repeat("A", 32), preview.IDPrefix + strings.Repeat("g", 32), a + "0"} {
		assert.False(t, preview.ValidID(bad), "ValidID(%q)", bad)
	}
}

func TestLifetime(t *testing.T) {
	t0 := storetest.T0
	r := preview.New(preview.Record{ID: preview.NewID()}, t0)
	// Stored past Lifetime, so a create begun within it can still keep it.
	assert.WithinDuration(t, t0, r.CreatedAt, 0, "New")
	assert.True(t, r.SweepAfter.After(t0.Add(preview.Lifetime)), "New = %+v", r)
	require.NoError(t, preview.Creatable(r, t0.Add(preview.Lifetime)), "at Lifetime")
	require.ErrorIs(t, preview.Creatable(r, t0.Add(preview.Lifetime+time.Second)), preview.ErrExpired, "past Lifetime")
	assert.True(t, preview.Recent(r, t0.Add(preview.Lifetime-time.Second)), "Recent disagrees with Lifetime")
	assert.False(t, preview.Recent(r, t0.Add(preview.Lifetime)), "Recent disagrees with Lifetime")
	assert.False(t, preview.Swept(r, t0.Add(preview.Lifetime+time.Second)), "swept just past Lifetime: a create begun within it couldn't keep it for its link")
	assert.False(t, preview.Swept(r, r.SweepAfter.Add(-time.Second)), "Swept disagrees with SweepAfter")
	assert.True(t, preview.Swept(r, r.SweepAfter), "Swept disagrees with SweepAfter")
	link := t0.Add(5 * time.Hour)
	assert.WithinDuration(t, link, preview.Kept(r, link).SweepAfter, 0, "Kept(later)")
	assert.WithinDuration(t, r.SweepAfter, preview.Kept(r, t0).SweepAfter, 0, "Kept(earlier) shortened it")
}
