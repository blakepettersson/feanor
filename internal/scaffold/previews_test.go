package scaffold

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/blakepettersson/feanor/internal/gitprovider"
	"github.com/blakepettersson/feanor/internal/preview"
	"github.com/blakepettersson/feanor/internal/templates"
)

var in2 = func(name string) map[string]any { return map[string]any{"name": name, "owner": "o"} }

// clock is a settable test clock.
type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

// A preview is stored: its ID is opaque, and a second replica sharing the
// store and catalog creates what the first previewed.
func TestStoredPreviewOnAnotherReplica(t *testing.T) {
	ctx := context.Background()
	a, src, store, out := newService(t)
	shared := preview.NewMemoryStore()
	a.Previews = shared
	pv, err := a.Preview(ctx, who, "svc", in2("billing"), PreviewOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !preview.ValidID(pv.PreviewID) {
		t.Fatalf("preview ID %q isn't a stored preview's", pv.PreviewID)
	}
	b := &Service{Templates: src, Catalog: store, Providers: map[string]gitprovider.Provider{"local": gitprovider.Local{Root: out}},
		DefaultProvider: "local", Now: a.Now, Previews: shared}
	if _, err := b.Create(ctx, who, pv.PreviewID); err != nil {
		t.Fatalf("create on the other replica: %v", err)
	}
	// A replica with its own store has never seen it.
	c := &Service{Templates: src, Catalog: store, Providers: b.Providers, DefaultProvider: "local", Now: a.Now}
	if _, err := c.Create(ctx, who, pv.PreviewID); !errors.Is(err, ErrBadPreview) {
		t.Errorf("create on a replica without the preview: %v; want ErrBadPreview", err)
	}
}

// A preview is creatable for preview.Lifetime, and a download link made
// from it re-renders it for the link's lifetime, beyond that.
func TestPreviewLifetime(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _ := newService(t)
	clk := &clock{svc.Now()}
	svc.Now = clk.now
	pv, err := svc.Preview(ctx, who, "svc", in2("billing"), PreviewOptions{})
	if err != nil {
		t.Fatal(err)
	}
	clk.t = clk.t.Add(preview.Lifetime + time.Second)
	if _, err := svc.Create(ctx, who, pv.PreviewID); !errors.Is(err, ErrBadPreview) || !errors.Is(err, preview.ErrExpired) {
		t.Errorf("create after the lifetime: %v; want ErrBadPreview saying it expired", err)
	}
	if _, err := svc.Create(ctx, who, preview.NewID()); !errors.Is(err, ErrBadPreview) {
		t.Errorf("create from an unknown preview: %v; want ErrBadPreview", err)
	}
}

func TestDownloadLinkKeepsItsPreview(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _ := newService(t)
	clk := &clock{svc.Now()}
	svc.Now = clk.now
	dp := &downloadProvider{expires: clk.t.Add(6 * time.Hour)}
	svc.Providers = map[string]gitprovider.Provider{"laptop": dp}
	svc.DefaultProvider = "laptop"
	pv, err := svc.Preview(ctx, who, "svc", in2("ledger"), PreviewOptions{Directory: "/code"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Create(ctx, who, pv.PreviewID); err != nil {
		t.Fatal(err)
	}
	// Past the preview's hour, but within the link's lifetime.
	clk.t = clk.t.Add(5 * time.Hour)
	if _, err := svc.Deliver(ctx, pv.PreviewID, "dev"); err != nil {
		t.Errorf("Deliver within the link's lifetime: %v", err)
	}
	// The link kept the preview, but create_project still holds it to an hour.
	if _, err := svc.Create(ctx, who, pv.PreviewID); !errors.Is(err, preview.ErrExpired) {
		t.Errorf("create from a kept preview past its hour: %v; want ErrExpired", err)
	}
	clk.t = dp.expires
	if _, err := svc.Deliver(ctx, pv.PreviewID, "dev"); !errors.Is(err, ErrBadPreview) {
		t.Errorf("Deliver once the link expired: %v; want ErrBadPreview", err)
	}
}

func TestPreviewBound(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _ := newService(t)
	svc.MaxPreviews = -1 // not positive: the default bound
	if _, err := svc.Preview(ctx, who, "svc", in2("zero"), PreviewOptions{}); err != nil {
		t.Fatalf("with MaxPreviews -1: %v", err)
	}
	svc.MaxPreviews = 2
	if _, err := svc.Preview(ctx, who, "svc", in2("one"), PreviewOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Preview(ctx, who, "svc", in2("two"), PreviewOptions{}); !errors.Is(err, preview.ErrTooMany) {
		t.Errorf("past the bound: %v; want ErrTooMany", err)
	}
}

// buildMapSource is a mapSource whose Get serves only its newest build, as
// oci.Source serves only what references point at, and which fetches any
// build it ever served by origin, as oci.Source.GetBuild does.
type buildMapSource struct {
	*mapSource
	byDigest map[string]*templates.Template
	revoked  bool
	calls    int
}

func (b *buildMapSource) Get(ctx context.Context, ref string) (*templates.Template, error) {
	all, err := b.List(ctx)
	if err != nil {
		return nil, err
	}
	return templates.Find(all[:1], ref, nil)
}

func (b *buildMapSource) List(ctx context.Context) ([]*templates.Template, error) {
	all, err := b.mapSource.List(ctx)
	if err != nil {
		return nil, err
	}
	for i, t := range all {
		t.Origin = templates.Origin{Repository: "reg.test/acme/svc", ManifestDigest: "sha256:m" + t.Digest}
		if old, ok := b.byDigest[t.Origin.ManifestDigest]; ok {
			all[i] = old
		} else {
			b.byDigest[t.Origin.ManifestDigest] = t
		}
	}
	return all, nil
}

func (b *buildMapSource) GetBuild(_ context.Context, o templates.Origin) (*templates.Template, error) {
	b.calls++
	if t, ok := b.byDigest[o.ManifestDigest]; ok && !b.revoked {
		return t, nil
	}
	return nil, fmt.Errorf("%w: %s", templates.ErrTemplateNotFound, o.ManifestDigest)
}

// Create fetches the exact build a preview recorded, even once the source
// has moved on to another, and not once the template is revoked.
func TestCreateUsesThePreviewedBuild(t *testing.T) {
	ctx := context.Background()
	svc, src, _, _ := newService(t)
	bs := &buildMapSource{mapSource: src, byDigest: map[string]*templates.Template{}}
	svc.Templates = bs
	pv, err := svc.Preview(ctx, who, "svc", in2("billing"), PreviewOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// A new build is published; Get no longer serves the previewed one.
	next := newFS()
	next["files/NEW.md"] = next["files/README.md.tmpl"]
	src.builds = append(src.builds, next)
	if _, err := bs.Get(ctx, "svc@"+pv.Digest); err == nil {
		t.Fatal("the test source still serves the old build")
	}
	if _, err := svc.Create(ctx, who, pv.PreviewID); err != nil || bs.calls != 1 {
		t.Fatalf("create = %v after %d GetBuild calls; want the previewed build fetched", err, bs.calls)
	}

	pv2, err := svc.Preview(ctx, who, "svc", in2("ledger"), PreviewOptions{})
	if err != nil {
		t.Fatal(err)
	}
	bs.revoked = true
	if _, err := svc.Create(ctx, who, pv2.PreviewID); !errors.Is(err, ErrTemplateChanged) {
		t.Errorf("create once revoked: %v; want ErrTemplateChanged", err)
	}
}

// A pv2_ ID from the previous release still works while its build is
// current, and has nothing stored to keep.
func TestPV2PreviewWhileCurrent(t *testing.T) {
	ctx := context.Background()
	svc, src, _, _ := newService(t)
	cur, err := src.Get(ctx, "svc")
	if err != nil {
		t.Fatal(err)
	}
	id, err := encodePreview(previewToken{V: previewVersion, Template: "svc", Version: "1.0.0", Digest: cur.Digest, Inputs: in2("billing"), Provider: "local"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Create(ctx, who, id); err != nil {
		t.Errorf("create from a current pv2_ ID: %v", err)
	}
}
