package oci

import (
	"context"

	"github.com/blakepettersson/feanor/internal/templates"
)

// Synced is a Source that brings its package list up to date before every
// read: List, Get and GetBuild, which serve list_templates, preview_project,
// create_project and a download link's re-render. Sync is a FileFollower's
// or a database follower's; it reuses a recent check, so a burst of
// requests reads the list once, and it never fails a read: a list it can't
// read leaves the last good one serving.
type Synced struct {
	*Source
	Sync func(context.Context)
}

var _ templates.Source = Synced{}

func (s Synced) List(ctx context.Context) ([]*templates.Template, error) {
	s.Sync(ctx)
	return s.Source.List(ctx)
}

func (s Synced) Get(ctx context.Context, ref string) (*templates.Template, error) {
	s.Sync(ctx)
	return s.Source.Get(ctx, ref)
}

func (s Synced) GetBuild(ctx context.Context, o templates.Origin) (*templates.Template, error) {
	s.Sync(ctx)
	return s.Source.GetBuild(ctx, o)
}
