package oci

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/sigstore/sigstore-go/pkg/testing/ca"
	"github.com/sigstore/sigstore-go/pkg/testing/data"
	"github.com/sigstore/sigstore-go/pkg/verify"
	"github.com/sigstore/sigstore/pkg/httpretry"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"

	"github.com/blakepettersson/feanor/internal/templates"
)

const (
	ghIssuer  = "https://token.actions.githubusercontent.com"
	ciSubject = "https://github.com/acme/feanor-templates/.github/workflows/publish.yml@refs/heads/main"
)

// fakeSigstore signs statements with a virtual CA and transparency log. It
// can't produce bundle JSON, so a referrer's layer holds a key into
// entities, and the Verifier's parse looks it up.
type fakeSigstore struct {
	t        *testing.T
	vs       *ca.VirtualSigstore
	mu       sync.Mutex
	entities map[string]verify.SignedEntity
	parses   int
}

func newFakeSigstore(t *testing.T) *fakeSigstore {
	t.Helper()
	vs, err := ca.NewVirtualSigstore()
	if err != nil {
		t.Fatal(err)
	}
	return &fakeSigstore{t: t, vs: vs, entities: map[string]verify.SignedEntity{}}
}

func (f *fakeSigstore) parse(b []byte) (verify.SignedEntity, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.parses++
	e, ok := f.entities[string(b)]
	if !ok {
		return nil, fmt.Errorf("unknown test bundle %q", b)
	}
	return e, nil
}

func (f *fakeSigstore) verifier(signers ...Signer) *Verifier {
	f.t.Helper()
	// The virtual CA issues no SCTs, so CT isn't required here; the real
	// bundle test below covers keylessOptions.
	v, err := newVerifier(&Policy{Signers: signers}, f.vs, verify.WithTransparencyLog(1), verify.WithObserverTimestamps(1))
	if err != nil {
		f.t.Fatal(err)
	}
	v.parse = f.parse
	return v
}

type signature struct {
	subject, issuer string
	predicate       string        // default cosignSignPredicate
	over            digest.Digest // default the package's own digest
}

// sign attaches a signature to the manifest desc as a referrer, the way
// cosign v3 does.
func (f *fakeSigstore) sign(target oras.Target, desc ocispec.Descriptor, s signature) {
	t := f.t
	t.Helper()
	over := desc.Digest
	if s.over != "" {
		over = s.over
	}
	predicate := cosignSignPredicate
	if s.predicate != "" {
		predicate = s.predicate
	}
	statement, err := json.Marshal(map[string]any{
		"_type":         "https://in-toto.io/Statement/v1",
		"subject":       []any{map[string]any{"digest": map[string]string{"sha256": over.Encoded()}}},
		"predicateType": predicate,
		"predicate":     map[string]any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	entity, err := f.vs.Attest(s.subject, s.issuer, statement)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	key := fmt.Sprintf("bundle-%d", len(f.entities))
	f.entities[key] = entity
	f.mu.Unlock()

	ctx := t.Context()
	layer := content.NewDescriptorFromBytes(bundleArtifactType, []byte(key))
	if err := target.Push(ctx, layer, bytes.NewReader([]byte(key))); err != nil {
		t.Fatal(err)
	}
	if _, err := oras.PackManifest(ctx, target, oras.PackManifestVersion1_1, bundleArtifactType, oras.PackManifestOptions{
		Subject: &desc,
		Layers:  []ocispec.Descriptor{layer},
	}); err != nil {
		t.Fatal(err)
	}
}

// fetchRecorder notes every blob fetched, to show what was read.
type fetchRecorder struct {
	*registryFake
	mu      sync.Mutex
	fetched map[digest.Digest]bool
}

type recordingTarget struct {
	oras.Target
	rec *fetchRecorder
}

func (r *fetchRecorder) open(repository string) (oras.Target, error) {
	t, err := r.registryFake.open(repository)
	if err != nil {
		return nil, err
	}
	return recordingTarget{Target: t, rec: r}, nil
}

func (rt recordingTarget) Fetch(ctx context.Context, desc ocispec.Descriptor) (io.ReadCloser, error) {
	rt.rec.mu.Lock()
	rt.rec.fetched[desc.Digest] = true
	rt.rec.mu.Unlock()
	return rt.Target.Fetch(ctx, desc)
}

func (rt recordingTarget) Predecessors(ctx context.Context, node ocispec.Descriptor) ([]ocispec.Descriptor, error) {
	return rt.Target.(content.ReadOnlyGraphStorage).Predecessors(ctx, node)
}

func TestVerifiedPackages(t *testing.T) {
	trusted := Signer{Issuer: ghIssuer, SubjectRegExp: `^https://github\.com/acme/feanor-templates/`}
	for _, tc := range []struct {
		name string
		sigs func(pkg ocispec.Descriptor) []signature
		want string // "" = loads
	}{
		{"signed by a trusted signer", func(ocispec.Descriptor) []signature {
			return []signature{{subject: ciSubject, issuer: ghIssuer}}
		}, ""},
		{"unsigned", func(ocispec.Descriptor) []signature { return nil }, "unsigned: no Sigstore bundle"},
		{"signed by someone else", func(ocispec.Descriptor) []signature {
			return []signature{{subject: "https://github.com/mallory/x/.github/workflows/a.yml@refs/heads/main", issuer: ghIssuer}}
		}, "no signature from a trusted signer"},
		{"trusted subject, other issuer", func(ocispec.Descriptor) []signature {
			return []signature{{subject: ciSubject, issuer: "https://accounts.example.com"}}
		}, "no signature from a trusted signer"},
		{"signature over another digest", func(ocispec.Descriptor) []signature {
			return []signature{{subject: ciSubject, issuer: ghIssuer, over: digest.FromString("something else")}}
		}, "no signature from a trusted signer"},
		{"an SBOM attestation is not a signature", func(ocispec.Descriptor) []signature {
			return []signature{{subject: ciSubject, issuer: ghIssuer, predicate: "https://spdx.dev/Document"}}
		}, "not a cosign signature"},
		{"one good signature among bad ones", func(ocispec.Descriptor) []signature {
			return []signature{
				{subject: "https://github.com/mallory/x/.github/workflows/a.yml@refs/heads/main", issuer: ghIssuer},
				{subject: ciSubject, issuer: ghIssuer},
			}
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := newFakeSigstore(t)
			rec := &fetchRecorder{registryFake: &registryFake{}, fetched: map[digest.Digest]bool{}}
			desc := rec.push(t, repo, templateFS("1.0.0", "x\n"), "1.0.0")
			target, _ := rec.registryFake.open(repo)
			for _, s := range tc.sigs(desc) {
				fs.sign(target, desc, s)
			}
			src := mustNewVerified(t, Options{Refs: []string{repo + ":1.0.0"}, Open: rec.open, Verifier: fs.verifier(trusted)})
			tpl, err := src.Get(t.Context(), "svc")
			if tc.want == "" {
				if err != nil || tpl.Ref() != "svc@1.0.0" {
					t.Fatalf("got %v, %v; want svc@1.0.0", tpl, err)
				}
				want := templates.Origin{Repository: repo, ManifestDigest: desc.Digest.String(), Signer: ciSubject}
				if tpl.Origin != want {
					t.Errorf("Origin = %+v, want %+v", tpl.Origin, want)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error mentioning %q, got %v", tc.want, err)
			}
			// A refused package's files are never downloaded.
			layer := packageLayer(t, target, desc)
			if rec.fetched[layer] {
				t.Errorf("the layer of a refused package was fetched")
			}
		})
	}
}

func packageLayer(t *testing.T, target oras.Target, desc ocispec.Descriptor) digest.Digest {
	t.Helper()
	b, err := content.FetchAll(t.Context(), target, desc)
	if err != nil {
		t.Fatal(err)
	}
	var m ocispec.Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m.Layers[0].Digest
}

func mustNewVerified(t *testing.T, o Options) testSource {
	t.Helper()
	s, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	return testSource{s}
}

func TestNewRequiresExactlyOneMode(t *testing.T) {
	v := newFakeSigstore(t).verifier(Signer{Issuer: ghIssuer, Subject: ciSubject})
	for _, tc := range []struct {
		name string
		o    Options
		ok   bool
	}{
		{"neither", Options{}, false},
		{"both", Options{Verifier: v, AllowUnsigned: true}, false},
		{"trust policy", Options{Verifier: v}, true},
		{"unsigned", Options{AllowUnsigned: true}, true},
	} {
		tc.o.Refs, tc.o.Open = []string{repo + ":1"}, (&registryFake{}).open
		if _, err := New(tc.o); (err == nil) != tc.ok {
			t.Errorf("%s: err = %v, want ok=%v", tc.name, err, tc.ok)
		}
	}
}

func TestPolicyValidation(t *testing.T) {
	vs := newFakeSigstore(t).vs
	for _, tc := range []struct {
		name    string
		signers []Signer
		want    string
	}{
		{"no signers", nil, "no signers"},
		{"no issuer", []Signer{{Subject: ciSubject}}, "exactly one of issuer"},
		{"issuer and regexp", []Signer{{Issuer: ghIssuer, IssuerRegExp: ".*", Subject: ciSubject}}, "exactly one of issuer"},
		{"no subject", []Signer{{Issuer: ghIssuer}}, "exactly one of subject"},
		{"bad regexp", []Signer{{Issuer: ghIssuer, SubjectRegExp: "("}}, "signer 1"},
	} {
		if _, err := newVerifier(&Policy{Signers: tc.signers}, vs); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want error mentioning %q, got %v", tc.name, tc.want, err)
		}
	}
}

func TestLoadPolicyRejectsUnknownKeys(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.yaml")
	bad := filepath.Join(dir, "bad.yaml")
	writeTestFile(t, good, "signers:\n  - issuer: "+ghIssuer+"\n    subjectRegExp: ^https://github\\.com/acme/\ntrustedRoot: /etc/feanor/trusted_root.json\n")
	writeTestFile(t, bad, "signers:\n  - issuer: "+ghIssuer+"\n    subjectRegex: .*\n") // misspelt key
	p, err := LoadPolicy(good)
	if err != nil || len(p.Signers) != 1 || p.Signers[0].SubjectRegExp != `^https://github\.com/acme/` || p.TrustedRoot != "/etc/feanor/trusted_root.json" {
		t.Errorf("LoadPolicy(good) = %+v, %v", p, err)
	}
	if _, err := LoadPolicy(bad); err == nil || !strings.Contains(err.Error(), "subjectRegex") {
		t.Errorf("LoadPolicy(bad): want an error naming subjectRegex, got %v", err)
	}
}

func TestLoadPolicyShape(t *testing.T) {
	dir := t.TempDir()
	signer := "signers:\n  - issuer: " + ghIssuer + "\n    subject: " + ciSubject + "\n"
	for _, tc := range []struct {
		name, body, want, root string // want "" = loads
	}{
		{"empty", "", "is empty", ""},
		{"two documents", signer + "---\nsigners: []\n", "single YAML document", ""},
		{"relative root", signer + "trustedRoot: roots/tr.json\n", "", filepath.Join(dir, "roots", "tr.json")},
		{"absolute root", signer + "trustedRoot: /etc/feanor/tr.json\n", "", "/etc/feanor/tr.json"},
	} {
		path := filepath.Join(dir, strings.ReplaceAll(tc.name, " ", "-")+".yaml")
		writeTestFile(t, path, tc.body)
		p, err := LoadPolicy(path)
		if tc.want != "" {
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s: want error mentioning %q, got %v", tc.name, tc.want, err)
			}
			continue
		}
		if err != nil || p.TrustedRoot != tc.root {
			t.Errorf("%s: got %+v, %v; want trustedRoot %q", tc.name, p, err, tc.root)
		}
	}
}

// pagingLister serves referrers one at a time, without end, as a hostile
// registry could.
type pagingLister struct {
	content.ReadOnlyGraphStorage
	pages int
}

func (p *pagingLister) Referrers(_ context.Context, _ ocispec.Descriptor, _ string, fn func([]ocispec.Descriptor) error) error {
	for {
		p.pages++
		d := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, fmt.Appendf(nil, "ref-%d", p.pages))
		if err := fn([]ocispec.Descriptor{d}); err != nil {
			return err
		}
	}
}

func TestListBundlesStopsPaging(t *testing.T) {
	lister := &pagingLister{}
	refs, err := listBundles(t.Context(), lister, ocispec.Descriptor{})
	if err != nil {
		t.Fatal(err)
	}
	if lister.pages != maxReferrers+1 || len(refs) != maxReferrers+1 {
		t.Errorf("fetched %d pages, %d referrers; want %d of each", lister.pages, len(refs), maxReferrers+1)
	}
}

func writeTestFile(t *testing.T, path, s string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A real bundle from the public Sigstore instance (sigstore-js's npm
// provenance) runs the production path: JSON parsing, keylessOptions and the
// public trusted root. It is provenance, not a cosign signature, so a
// matching identity gets as far as the predicate check and no further.
func TestRealBundle(t *testing.T) {
	b := data.Bundle(t, "sigstore.js@2.0.0-provenance.sigstore.json")
	raw, err := b.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	trusted := data.TrustedRoot(t, "public-good.json")
	// The statement's subject digest (sha512 of the npm tarball).
	sha512, err := hex.DecodeString("46d4e2f74c4877316640000a6fdf8a8b59f1e0847667973e9859f774dd31b8f1e0937813b777fb66a2ac67d50540fe34640966eee9fc2ccca387082b4c85cd3c")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		signer Signer
		want   string
	}{
		{"matching identity", Signer{Issuer: ghIssuer, SubjectRegExp: `^https://github\.com/sigstore/sigstore-js/`}, "not a cosign signature"},
		{"other repository", Signer{Issuer: ghIssuer, SubjectRegExp: `^https://github\.com/acme/`}, "no matching CertificateIdentity"},
	} {
		v, err := newVerifier(&Policy{Signers: []Signer{tc.signer}}, trusted, keylessOptions()...)
		if err != nil {
			t.Fatal(err)
		}
		entity, err := v.parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := v.check(entity, "sha512", sha512); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want error mentioning %q, got %v", tc.name, tc.want, err)
		}
	}
}

func TestVerifiesEachDigestOnce(t *testing.T) {
	fs, reg, clk := newFakeSigstore(t), &registryFake{}, newClock()
	desc := reg.push(t, repo, templateFS("1.0.0", "x\n"), "1.0.0")
	target, _ := reg.open(repo)
	fs.sign(target, desc, signature{subject: ciSubject, issuer: ghIssuer})
	src := mustNewVerified(t, Options{
		Refs: []string{repo + ":1.0.0", repo + "@" + desc.Digest.String()},
		Open: reg.open, Now: clk.now,
		Verifier: fs.verifier(Signer{Issuer: ghIssuer, Subject: ciSubject}),
	})
	// The tag and the pin name one digest; re-listing them changes nothing.
	for range 3 {
		if err := src.SetRefs([]string{repo + ":1.0.0", repo + "@" + desc.Digest.String()}); err != nil {
			t.Fatal(err)
		}
		if _, err := src.Get(t.Context(), "svc"); err != nil {
			t.Fatal(err)
		}
	}
	if fs.parses != 1 {
		t.Errorf("verified %d times; a digest already verified needs no second check", fs.parses)
	}
}

func TestRefusesOversizedBundle(t *testing.T) {
	fs, reg := newFakeSigstore(t), &registryFake{}
	desc := reg.push(t, repo, templateFS("1.0.0", "x\n"), "1.0.0")
	target, _ := reg.open(repo)
	big := bytes.Repeat([]byte("x"), maxBundleBytes+1)
	layer := content.NewDescriptorFromBytes(bundleArtifactType, big)
	if err := target.Push(t.Context(), layer, bytes.NewReader(big)); err != nil {
		t.Fatal(err)
	}
	if _, err := oras.PackManifest(t.Context(), target, oras.PackManifestVersion1_1, bundleArtifactType, oras.PackManifestOptions{
		Subject: &desc, Layers: []ocispec.Descriptor{layer},
	}); err != nil {
		t.Fatal(err)
	}
	src := mustNewVerified(t, Options{Refs: []string{repo + ":1.0.0"}, Open: reg.open, Verifier: fs.verifier(Signer{Issuer: ghIssuer, Subject: ciSubject})})
	if _, err := src.Get(t.Context(), "svc"); err == nil || !strings.Contains(err.Error(), "the limit is") {
		t.Errorf("want a size-limit error, got %v", err)
	}
	if fs.parses != 0 {
		t.Error("an oversized bundle was parsed")
	}
}

// The returned signer is the certificate's subject, also for a regexp signer,
// whose policy matcher carries no subject of its own.
func TestVerifyReturnsCertificateSubject(t *testing.T) {
	for _, signer := range []Signer{
		{Issuer: ghIssuer, Subject: ciSubject},
		{IssuerRegExp: `^https://token\.actions\.`, SubjectRegExp: `^https://github\.com/acme/`},
	} {
		fs, reg := newFakeSigstore(t), &registryFake{}
		desc := reg.push(t, repo, templateFS("1.0.0", "x\n"), "1.0.0")
		target, _ := reg.open(repo)
		fs.sign(target, desc, signature{subject: ciSubject, issuer: ghIssuer})
		got, err := fs.verifier(signer).verify(t.Context(), target, desc)
		if err != nil || got != ciSubject {
			t.Errorf("signer %+v: got %q, %v; want %q", signer, got, err, ciSubject)
		}
	}
}

func TestDigestBytes(t *testing.T) {
	sum := strings.Repeat("ab", 32)
	for _, c := range []struct {
		name    string
		d       digest.Digest
		wantIs  error  // a sentinel the error must wrap
		wantErr string // for errors with no sentinel to match
	}{
		{"sha256", digest.Digest("sha256:" + sum), nil, ""},
		{"malformed", digest.Digest("sha256:zz"), digest.ErrDigestInvalidLength, ""},
		{"sha256 of content", digest.FromString("feanor"), nil, ""},
		// No sentinel: digestBytes itself rejects the valid sha512 digest.
		{"other algorithm", digest.SHA512.FromString("x"), nil, "is not sha256"},
	} {
		got, err := digestBytes(c.d)
		switch {
		case c.wantIs != nil:
			if !errors.Is(err, c.wantIs) {
				t.Errorf("%s: err %v, want %v", c.name, err, c.wantIs)
			}
		case c.wantErr != "":
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("%s: err %v, want %q", c.name, err, c.wantErr)
			}
		case err != nil || hex.EncodeToString(got) != c.d.Encoded():
			t.Errorf("%s: got %x, %v", c.name, got, err)
		}
	}
}

func TestTUFTransportRetriesStalledAttempts(t *testing.T) {
	// Long enough that a prompt response never times out on a loaded CI
	// runner, short enough that five stalls stay quick.
	const attemptTimeout = 200 * time.Millisecond
	for _, c := range []struct {
		name          string
		stalls        int32         // attempts that send no headers before responding
		status        int           // status once the server responds
		clientTimeout time.Duration // http.Client.Timeout; 0 means none
		wantAttempts  int32
		wantErr       bool
	}{
		{"stalls then succeeds", 2, http.StatusOK, 0, 3, false},
		{"stalls every attempt", 99, http.StatusOK, 0, httpretry.DefaultMaxRetries + 1, true},
		{"not found is not retried", 0, http.StatusNotFound, 0, 1, false},
		{"client timeout stops retries", 99, http.StatusOK, attemptTimeout / 2, 1, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if attempts.Add(1) <= c.stalls {
					<-r.Context().Done()
					return
				}
				w.WriteHeader(c.status)
			}))
			defer srv.Close()
			tr := tufTransport(attemptTimeout)
			tr.WaitMin, tr.WaitMax = time.Millisecond, time.Millisecond
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, http.NoBody)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := (&http.Client{Transport: tr, Timeout: c.clientTimeout}).Do(req)
			if err == nil {
				_ = resp.Body.Close()
			}
			if (err != nil) != c.wantErr {
				t.Errorf("err %v, want error %v", err, c.wantErr)
			}
			if err == nil && resp.StatusCode != c.status {
				t.Errorf("status %d, want %d", resp.StatusCode, c.status)
			}
			if got := attempts.Load(); got != c.wantAttempts {
				t.Errorf("attempts %d, want %d", got, c.wantAttempts)
			}
		})
	}
}

// httpretry's backoff sleep also stops on a done context, so the round trips
// above can't tell whether CheckRetry itself refuses to retry once the
// download's context is done; ask it directly.
func TestTUFTransportCheckRetryStopsWhenContextDone(t *testing.T) {
	timeout := &net.DNSError{Err: "i/o timeout", IsTimeout: true}
	done, cancel := context.WithCancel(t.Context())
	cancel()
	for _, c := range []struct {
		name string
		ctx  context.Context
		want bool
	}{
		{"live context retries a timeout", t.Context(), true},
		{"done context does not", done, false},
	} {
		req, err := http.NewRequestWithContext(c.ctx, http.MethodGet, "http://example.invalid/", http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		if got := tufTransport(time.Second).CheckRetry(req, nil, timeout); got != c.want {
			t.Errorf("%s: CheckRetry = %v, want %v", c.name, got, c.want)
		}
	}
}

// With a trust policy, a tag can't be moved to another signed build: a
// server resolving a version tag moved to an older release refuses it, and a
// tag that isn't a version is refused unless the reference is pinned.
// Without one, tags are served as they resolve.
func TestTrustPolicyLocksTagsToVersions(t *testing.T) {
	fs, reg, clk := newFakeSigstore(t), &registryFake{}, newClock()
	target, _ := reg.open(repo)
	old := reg.push(t, repo, templateFS("1.0.0", "old\n"), "1.0.0")
	fs.sign(target, old, signature{subject: ciSubject, issuer: ghIssuer})
	cur := reg.push(t, repo, templateFS("1.1.0", "new\n"), "1.1.0")
	fs.sign(target, cur, signature{subject: ciSubject, issuer: ghIssuer})
	if err := target.Tag(t.Context(), cur, "stable"); err != nil {
		t.Fatal(err)
	}
	verifier := fs.verifier(Signer{Issuer: ghIssuer, Subject: ciSubject})

	src := mustNewVerified(t, Options{Refs: []string{repo + ":1.1.0"}, Open: reg.open, Now: clk.now, Verifier: verifier})
	first, err := src.Get(t.Context(), "svc")
	if err != nil || first.Manifest.Version != "1.1.0" {
		t.Fatalf("before the move: %v, %v", first, err)
	}
	// Someone who can push, but not sign, rolls the tag back.
	if err := target.Tag(t.Context(), old, "1.1.0"); err != nil {
		t.Fatal(err)
	}
	// A server that resolves the tag afresh refuses the rolled-back build.
	fresh := mustNewVerified(t, Options{Refs: []string{repo + ":1.1.0"}, Open: reg.open, Now: clk.now, Verifier: verifier})
	if got, err := fresh.Get(t.Context(), "svc"); err == nil || !strings.Contains(err.Error(), `names a package of version "1.0.0"`) {
		t.Errorf("a fresh server for the rolled-back tag: %v, %v; want it refused for its version", got, err)
	}
	if _, err := fresh.Get(t.Context(), "svc@1.0.0"); !errors.Is(err, templates.ErrTemplateNotFound) {
		t.Errorf("the older build was served: %v", err)
	}

	for _, c := range []struct {
		name, ref string
		// listedTag, when set, serves ref through SetPackages as the
		// database list's follower does, naming the tag it pinned.
		listedTag string
		verified  bool
		wantErr   string
	}{
		{"a tag that isn't a version", repo + ":stable", "", true, `tag "stable" isn't a version`},
		{"the same tag, pinned", repo + ":stable@" + cur.Digest.String(), "", true, ""},
		{"the same tag, unsigned allowed", repo + ":stable", "", false, ""},
		{"the same tag, pinned by the list", repo + ":stable@" + cur.Digest.String(), "stable", true, "write the package list's entry pinned by digest"},
		{"the version's tag, pinned by the list", repo + ":1.1.0@" + cur.Digest.String(), "1.1.0", true, ""},
		{"the same tag, pinned by the list, unsigned allowed", repo + ":stable@" + cur.Digest.String(), "stable", false, ""},
	} {
		o := Options{Open: reg.open}
		if c.listedTag == "" {
			o.Refs = []string{c.ref}
		}
		var s testSource
		if c.verified {
			o.Verifier = verifier
			s = mustNewVerified(t, o)
		} else {
			s = mustNew(t, o)
		}
		if c.listedTag != "" {
			if err := s.SetPackages([]Package{{Ref: c.ref, Default: true, Tag: c.listedTag}}); err != nil {
				t.Fatal(err)
			}
		}
		got, err := s.Get(t.Context(), "svc")
		switch {
		case c.wantErr == "" && (err != nil || got.Manifest.Version != "1.1.0"):
			t.Errorf("%s: %v, %v; want 1.1.0", c.name, got, err)
		case c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)):
			t.Errorf("%s: %v; want an error containing %q", c.name, err, c.wantErr)
		}
	}
}
