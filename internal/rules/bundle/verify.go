package bundle

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	sgbundle "github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/tuf"
	"github.com/sigstore/sigstore-go/pkg/verify"
)

// SigstoreBundleType is the artifact type cosign (v3, the new bundle
// format) gives the signature it attaches to an image as an OCI referrer.
const SigstoreBundleType = "application/vnd.dev.sigstore.bundle.v0.3+json"

// GitHubIssuer is the OIDC issuer of GitHub Actions' keyless signatures.
const GitHubIssuer = "https://token.actions.githubusercontent.com"

// ErrUnsigned means no signature on the digest passed the policy.
var ErrUnsigned = errors.New("bundle: no valid signature")

// Policy says whose keyless signature a bundle needs: the certificate's
// subject (for GitHub Actions, the workflow file and ref) must match
// Identity, a regular expression, and its issuer must be Issuer.
type Policy struct {
	Identity string
	Issuer   string
}

// Verifier checks signatures against Sigstore trusted material: the public
// good instance's, from TUF, in production.
type Verifier struct {
	Trusted root.TrustedMaterial
	Policy  Policy
}

// NewVerifier fetches the public good Sigstore trusted root over TUF,
// caching it under $HOME/.sigstore.
func NewVerifier(p Policy) (*Verifier, error) {
	return NewVerifierCache(p, "")
}

// NewVerifierCache is NewVerifier with the TUF cache in dir, for a
// service whose home directory is read-only. Empty dir means the default.
func NewVerifierCache(p Policy, dir string) (*Verifier, error) {
	opts := tuf.DefaultOptions()
	if dir != "" {
		opts = opts.WithCachePath(dir)
	}
	tr, err := root.FetchTrustedRootWithOptions(opts)
	if err != nil {
		return nil, fmt.Errorf("bundle: sigstore trusted root: %w", err)
	}
	return &Verifier{Trusted: tr, Policy: p}, nil
}

// Verify checks that the bundle at ref, which must be pinned by digest,
// carries a Sigstore signature for that digest that passes the policy.
// It reads the signatures from the OCI referrers of the digest.
func (v *Verifier) Verify(ctx context.Context, ref string) error {
	d, err := name.NewDigest(ref)
	if err != nil {
		return fmt.Errorf("%w: verify needs a digest reference: %w", ErrInvalid, err)
	}
	idx, err := remote.Referrers(d, remote.WithContext(ctx), remote.WithAuthFromKeychain(Keychain))
	if err != nil {
		return fmt.Errorf("bundle: referrers of %s: %w", ref, err)
	}
	im, err := idx.IndexManifest()
	if err != nil {
		return err
	}
	var entities []verify.SignedEntity
	var unread []error
	for _, desc := range im.Manifests {
		if desc.ArtifactType != SigstoreBundleType {
			continue
		}
		e, err := readSigstoreBundle(ctx, d.Context().Digest(desc.Digest.String()))
		if err != nil {
			unread = append(unread, fmt.Errorf("signature %s: %w", desc.Digest, err))
			continue
		}
		entities = append(entities, e)
	}
	if err := v.verifyEntities(entities, d.DigestStr()); err != nil {
		return errors.Join(append([]error{err}, unread...)...)
	}
	return nil
}

// readSigstoreBundle reads the Sigstore bundle JSON in the one layer of a
// signature manifest.
func readSigstoreBundle(ctx context.Context, ref name.Digest) (*sgbundle.Bundle, error) {
	img, err := remote.Image(ref, remote.WithContext(ctx), remote.WithAuthFromKeychain(Keychain))
	if err != nil {
		return nil, err
	}
	layers, err := img.Layers()
	if err != nil {
		return nil, err
	}
	if len(layers) != 1 {
		return nil, fmt.Errorf("%d layers, want 1", len(layers))
	}
	rc, err := layers[0].Compressed()
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	raw, err := io.ReadAll(io.LimitReader(rc, 1<<20))
	if err != nil {
		return nil, err
	}
	var b sgbundle.Bundle
	if err := b.UnmarshalJSON(raw); err != nil {
		return nil, err
	}
	return &b, nil
}

// verifyEntities passes if any entity is a signature over digest
// ("sha256:hex") by the policy's identity.
func (v *Verifier) verifyEntities(entities []verify.SignedEntity, digest string) error {
	alg, hexDigest, ok := strings.Cut(digest, ":")
	sum, err := hex.DecodeString(hexDigest)
	if !ok || err != nil {
		return fmt.Errorf("%w: digest %q", ErrInvalid, digest)
	}
	if v.Policy.Identity == "" || v.Policy.Issuer == "" {
		return errors.New("bundle: a policy needs an identity and an issuer")
	}
	id, err := verify.NewShortCertificateIdentity(v.Policy.Issuer, "", "", v.Policy.Identity)
	if err != nil {
		return err
	}
	sv, err := verify.NewVerifier(v.Trusted, verify.WithTransparencyLog(1), verify.WithIntegratedTimestamps(1))
	if err != nil {
		return err
	}
	policy := verify.NewPolicy(verify.WithArtifactDigest(alg, sum), verify.WithCertificateIdentity(id))
	var errs []error
	for _, e := range entities {
		if _, err := sv.Verify(e, policy); err != nil {
			errs = append(errs, err)
			continue
		}
		return nil
	}
	if len(errs) == 0 {
		return ErrUnsigned
	}
	return fmt.Errorf("%w: %w", ErrUnsigned, errors.Join(errs...))
}

// Fetch verifies the bundle at ref (a digest reference) with v, then pulls
// it into dir, which must not exist or be empty. Nothing is written unless
// the signature passes. It returns the ruleset revision.
func Fetch(ctx context.Context, ref, dir string, v *Verifier) (string, error) {
	if v == nil {
		return "", errors.New("bundle: fetch needs a verifier")
	}
	if err := v.Verify(ctx, ref); err != nil {
		return "", err
	}
	return Pull(ctx, ref, dir)
}
