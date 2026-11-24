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
	"os"
	"path/filepath"
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/tuf"
	"github.com/sigstore/sigstore-go/pkg/util"
	"github.com/sigstore/sigstore-go/pkg/verify"
	"github.com/sigstore/sigstore/pkg/httpretry"
	"github.com/theupdateframework/go-tuf/v2/metadata/fetcher"
	"go.yaml.in/yaml/v3"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/registry"
)

const (
	// bundleArtifactType is how cosign v3 attaches a Sigstore bundle to the
	// manifest it signs, as an OCI 1.1 referrer.
	bundleArtifactType = "application/vnd.dev.sigstore.bundle.v0.3+json"
	// cosignSignPredicate is the in-toto predicate type `cosign sign` puts in
	// its statement. Other attestations from the same signer (SBOMs,
	// provenance) also name the digest, but don't say "this is approved".
	cosignSignPredicate = "https://sigstore.dev/cosign/sign/v1"

	// maxReferrers bounds how many referrers are listed and examined per
	// package; a registry could otherwise make one load fetch without end.
	maxReferrers = 32
	// maxBundleBytes bounds one bundle; real ones are a few KiB.
	maxBundleBytes = 1 * 1024 * 1024
	// tufAttemptTimeout bounds the wait for response headers on one attempt
	// at a Sigstore TUF download, so a stalled attempt is retried (see
	// tufTransport). sigstore-go's default client has no timeout and its
	// requests carry no context, so a stalled connection would hang startup
	// (and every later refresh) for good.
	tufAttemptTimeout = 30 * time.Second
	// tufDownloadTimeout bounds one download including httpretry's retries,
	// since http.Client.Timeout spans every attempt. It leaves room for 5
	// header stalls (httpretry.DefaultMaxRetries+1 attempts of
	// tufAttemptTimeout) plus the default backoff (1s doubling, at most 15s in
	// all). Slow dials, TLS handshakes or Retry-After waits (up to 30s each)
	// can use it up sooner; the download then fails rather than hangs.
	tufDownloadTimeout = 3 * time.Minute
)

// Policy says who may sign template packages. It comes from the server's
// own configuration, never from a package or a Package resource, so whoever
// can publish a package can't also choose who may sign it.
type Policy struct {
	// Signers are keyless (Fulcio) identities; a signature from any of them
	// is accepted.
	Signers []Signer `yaml:"signers"`
	// TrustedRoot is the path of a Sigstore trusted_root.json, for a private
	// Sigstore; a relative path is relative to the policy file. Empty means
	// the public Sigstore instance, kept current through TUF.
	TrustedRoot string `yaml:"trustedRoot,omitempty"`
}

// Signer is one OIDC identity: the token issuer and the certificate subject
// (for GitHub Actions, the workflow URL), each exact or a regexp.
type Signer struct {
	Issuer        string `yaml:"issuer,omitempty"`
	IssuerRegExp  string `yaml:"issuerRegExp,omitempty"`
	Subject       string `yaml:"subject,omitempty"`
	SubjectRegExp string `yaml:"subjectRegExp,omitempty"`
}

// LoadPolicy reads a trust policy file. Unknown keys are errors, so a
// misspelt field can't silently widen who is trusted.
func LoadPolicy(path string) (*Policy, error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: the path is the operator's own --trust-policy flag
	if err != nil {
		return nil, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	var p Policy
	if err := dec.Decode(&p); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("trust policy %s is empty", path)
		}
		return nil, fmt.Errorf("trust policy %s: %w", path, err)
	}
	// A second document would be ignored, so whoever wrote it would believe
	// signers apply that don't.
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("trust policy %s: want a single YAML document", path)
	}
	if p.TrustedRoot != "" && !filepath.IsAbs(p.TrustedRoot) {
		p.TrustedRoot = filepath.Join(filepath.Dir(path), p.TrustedRoot)
	}
	return &p, nil
}

// Verifier checks template packages against a Policy.
type Verifier struct {
	v          *verify.Verifier
	identities []verify.CertificateIdentity
	// parse turns a bundle's bytes into something verifiable; tests swap in
	// entities from a fake Sigstore, which can't produce bundle JSON.
	parse func([]byte) (verify.SignedEntity, error)
}

// NewVerifier loads the policy's trusted root (fetching the public one
// through TUF if none is given) and checks the policy. The public root is
// refreshed in the background until ctx is done.
func NewVerifier(ctx context.Context, p *Policy) (*Verifier, error) {
	var trusted root.TrustedMaterial
	var err error
	if p.TrustedRoot != "" {
		trusted, err = root.NewTrustedRootFromPath(p.TrustedRoot)
	} else {
		// Live: refreshed in the background, since the server runs for weeks.
		// Kept in memory: in-cluster the filesystem is read-only.
		opts := tuf.DefaultOptions()
		opts.DisableLocalCache = true
		opts.Context = ctx
		f := fetcher.NewDefaultFetcher()
		f.SetHTTPUserAgent(util.ConstructUserAgent())
		f.SetHTTPClient(&http.Client{Transport: tufTransport(tufAttemptTimeout), Timeout: tufDownloadTimeout})
		opts.Fetcher = f
		trusted, err = root.NewLiveTrustedRoot(opts)
	}
	if err != nil {
		return nil, fmt.Errorf("sigstore trusted root: %w", err)
	}
	return newVerifier(p, trusted, keylessOptions()...)
}

// tufTransport retries failed TUF downloads, including attempts that wait
// longer than attemptTimeout for response headers. httpretry's default policy
// won't retry those: net/http's header timeout error matches
// context.DeadlineExceeded, which it reads as the caller giving up.
func tufTransport(attemptTimeout time.Duration) *httpretry.Transport {
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.ResponseHeaderTimeout = attemptTimeout
	t := httpretry.NewTransport(base)
	t.CheckRetry = func(req *http.Request, resp *http.Response, err error) bool {
		// Once the request's own context is done (http.Client.Timeout), the
		// whole download has run out of time; only per-attempt timeouts retry.
		var ne net.Error
		if err != nil && req.Context().Err() == nil && errors.As(err, &ne) && ne.Timeout() {
			return true
		}
		return httpretry.DefaultRetryPolicy(req, resp, err)
	}
	return t
}

// keylessOptions is what `cosign verify` requires of keyless signatures: a
// certificate logged in CT, an entry in the transparency log, and a time
// the certificate was valid at that someone other than the signer observed.
func keylessOptions() []verify.VerifierOption {
	return []verify.VerifierOption{
		verify.WithSignedCertificateTimestamps(1),
		verify.WithTransparencyLog(1),
		verify.WithObserverTimestamps(1),
	}
}

func newVerifier(p *Policy, trusted root.TrustedMaterial, opts ...verify.VerifierOption) (*Verifier, error) {
	if len(p.Signers) == 0 {
		return nil, errors.New("the trust policy lists no signers")
	}
	var ids []verify.CertificateIdentity
	var errs []error
	for i, s := range p.Signers {
		if (s.Issuer == "") == (s.IssuerRegExp == "") || (s.Subject == "") == (s.SubjectRegExp == "") {
			errs = append(errs, fmt.Errorf("signer %d: set exactly one of issuer and issuerRegExp, and exactly one of subject and subjectRegExp", i+1))
			continue
		}
		id, err := verify.NewShortCertificateIdentity(s.Issuer, s.IssuerRegExp, s.Subject, s.SubjectRegExp)
		if err != nil {
			errs = append(errs, fmt.Errorf("signer %d: %w", i+1, err))
			continue
		}
		ids = append(ids, id)
	}
	if err := errors.Join(errs...); err != nil {
		return nil, fmt.Errorf("trust policy: %w", err)
	}
	v, err := verify.NewVerifier(trusted, opts...)
	if err != nil {
		return nil, err
	}
	return &Verifier{v: v, identities: ids, parse: parseBundle}, nil
}

func parseBundle(b []byte) (verify.SignedEntity, error) {
	var bun bundle.Bundle
	if err := bun.UnmarshalJSON(b); err != nil {
		return nil, err
	}
	return &bun, nil
}

// verify finds a Sigstore bundle attached to desc that a policy signer made
// with `cosign sign` over desc's digest, and returns that signer's identity.
func (v *Verifier) verify(ctx context.Context, target oras.ReadOnlyTarget, desc ocispec.Descriptor) (string, error) {
	graph, ok := target.(content.ReadOnlyGraphStorage)
	if !ok {
		return "", errors.New("the registry client can't list referrers")
	}
	refs, err := listBundles(ctx, graph, desc)
	if err != nil {
		return "", fmt.Errorf("list signatures: %w", err)
	}
	if len(refs) == 0 {
		return "", errors.New("unsigned: no Sigstore bundle is attached (sign it with cosign v3, or serve with --allow-unsigned)")
	}
	hexDigest, err := digestBytes(desc.Digest)
	if err != nil {
		return "", err
	}
	var reasons []error
	for i, ref := range refs {
		if i == maxReferrers {
			reasons = append(reasons, fmt.Errorf("stopped after %d signatures", maxReferrers))
			break
		}
		signer, err := v.verifyOne(ctx, target, ref, hexDigest)
		if err == nil {
			return signer, nil
		}
		reasons = append(reasons, fmt.Errorf("%s: %w", ref.Digest, err))
	}
	return "", fmt.Errorf("no signature from a trusted signer: %w", errors.Join(reasons...))
}

// errEnoughReferrers stops listing referrers once maxReferrers is exceeded.
var errEnoughReferrers = errors.New("enough referrers")

// listBundles lists the bundles attached to desc, stopping after one page
// past maxReferrers when the registry pages them, since registry.Referrers
// would follow every page a registry offers.
func listBundles(ctx context.Context, graph content.ReadOnlyGraphStorage, desc ocispec.Descriptor) ([]ocispec.Descriptor, error) {
	rl, ok := graph.(registry.ReferrerLister)
	if !ok {
		return registry.Referrers(ctx, graph, desc, bundleArtifactType)
	}
	var out []ocispec.Descriptor
	err := rl.Referrers(ctx, desc, bundleArtifactType, func(page []ocispec.Descriptor) error {
		out = append(out, page...)
		if len(out) > maxReferrers {
			return errEnoughReferrers
		}
		return nil
	})
	if err != nil && !errors.Is(err, errEnoughReferrers) {
		return nil, err
	}
	return out, nil
}

func (v *Verifier) verifyOne(ctx context.Context, target oras.ReadOnlyTarget, ref ocispec.Descriptor, hexDigest []byte) (string, error) {
	if ref.Size > maxManifestBytes {
		return "", fmt.Errorf("referrer manifest is %d bytes", ref.Size)
	}
	mb, err := content.FetchAll(ctx, target, ref)
	if err != nil {
		return "", err
	}
	var m ocispec.Manifest
	if err := json.Unmarshal(mb, &m); err != nil {
		return "", fmt.Errorf("parse referrer: %w", err)
	}
	if len(m.Layers) != 1 || m.Layers[0].MediaType != bundleArtifactType {
		return "", fmt.Errorf("want one %s layer", bundleArtifactType)
	}
	if m.Layers[0].Size > maxBundleBytes {
		return "", fmt.Errorf("bundle is %d bytes; the limit is %d", m.Layers[0].Size, maxBundleBytes)
	}
	b, err := content.FetchAll(ctx, target, m.Layers[0])
	if err != nil {
		return "", err
	}
	entity, err := v.parse(b)
	if err != nil {
		return "", fmt.Errorf("parse bundle: %w", err)
	}
	return v.check(entity, "sha256", hexDigest)
}

// check verifies entity against the policy as a `cosign sign` signature over
// the artifact with this digest, and returns the signer's identity.
func (v *Verifier) check(entity verify.SignedEntity, alg string, artifactDigest []byte) (string, error) {
	opts := make([]verify.PolicyOption, 0, len(v.identities))
	for _, id := range v.identities {
		opts = append(opts, verify.WithCertificateIdentity(id))
	}
	res, err := v.v.Verify(entity, verify.NewPolicy(verify.WithArtifactDigest(alg, artifactDigest), opts...))
	if err != nil {
		return "", err
	}
	if res.Statement == nil || res.Statement.GetPredicateType() != cosignSignPredicate {
		return "", fmt.Errorf("not a cosign signature (want an in-toto statement with predicate type %s)", cosignSignPredicate)
	}
	// VerifiedIdentity is the policy's matcher, whose subject is empty for a
	// subjectRegExp signer; the certificate names who actually signed.
	if res.Signature == nil || res.Signature.Certificate == nil {
		return "", errors.New("signature has no certificate identity")
	}
	return res.Signature.Certificate.SubjectAlternativeName, nil
}

// digestBytes returns a sha256 digest's raw bytes, the form sigstore-go compares.
func digestBytes(d digest.Digest) ([]byte, error) {
	if err := d.Validate(); err != nil {
		return nil, fmt.Errorf("manifest digest %q: %w", d, err)
	}
	if d.Algorithm() != digest.SHA256 {
		return nil, fmt.Errorf("manifest digest %q is not sha256", d)
	}
	return hex.DecodeString(d.Encoded())
}
