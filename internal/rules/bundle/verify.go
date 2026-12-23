package bundle

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	sgbundle "github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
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

// NewVerifier fetches the public good Sigstore trusted root over TUF.
func NewVerifier(p Policy) (*Verifier, error) {
	tr, err := root.FetchTrustedRoot()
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
	idx, err := remote.Referrers(d, remote.WithContext(ctx), remote.WithAuthFromKeychain(authn.DefaultKeychain))
	if err != nil {
		return fmt.Errorf("bundle: referrers of %s: %w", ref, err)
	}
	im, err := idx.IndexManifest()
	if err != nil {
		return err
	}
	var entities []verify.SignedEntity
	for _, desc := range im.Manifests {
		if desc.ArtifactType != SigstoreBundleType {
			continue
		}
		img, err := remote.Image(d.Context().Digest(desc.Digest.String()), remote.WithContext(ctx), remote.WithAuthFromKeychain(authn.DefaultKeychain))
		if err != nil {
			return fmt.Errorf("bundle: signature %s: %w", desc.Digest, err)
		}
		layers, err := img.Layers()
		if err != nil || len(layers) != 1 {
			continue
		}
		rc, err := layers[0].Compressed()
		if err != nil {
			continue
		}
		raw, err := io.ReadAll(io.LimitReader(rc, 1<<20))
		_ = rc.Close()
		if err != nil {
			continue
		}
		var b sgbundle.Bundle
		if err := b.UnmarshalJSON(raw); err != nil {
			continue
		}
		entities = append(entities, &b)
	}
	return v.verifyEntities(entities, d.DigestStr())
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
