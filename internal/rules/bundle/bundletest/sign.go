// Package bundletest signs ruleset bundles with a virtual Sigstore and
// attaches the signature as cosign does, so tests can verify the whole
// path: registry referrers, Sigstore bundle JSON, certificate identity.
package bundletest

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/types"
	protobundle "github.com/sigstore/protobuf-specs/gen/pb-go/bundle/v1"
	protocommon "github.com/sigstore/protobuf-specs/gen/pb-go/common/v1"
	protodsse "github.com/sigstore/protobuf-specs/gen/pb-go/dsse"
	protorekor "github.com/sigstore/protobuf-specs/gen/pb-go/rekor/v1"
	"github.com/sigstore/rekor/pkg/types/dsse"
	sgbundle "github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/testing/ca"
	"github.com/sigstore/sigstore-go/pkg/tlog"
	"google.golang.org/protobuf/proto"

	"github.com/ns-consult/flyerbase/internal/rules/bundle"
)

// Sign attaches to ref (repo@sha256:...) a Sigstore bundle signing it as
// identity and issuer, made by vs, as an OCI referrer of the digest the
// way cosign sign (v3) does. subject is the digest the statement names;
// pass ref's own digest for a valid signature.
func Sign(vs *ca.VirtualSigstore, ref, subject, identity, issuer string) error {
	d, err := name.NewDigest(ref)
	if err != nil {
		return err
	}
	_, hexDigest, _ := strings.Cut(subject, ":")
	stmt, err := json.Marshal(map[string]any{
		"_type":         "https://in-toto.io/Statement/v1",
		"subject":       []any{map[string]any{"name": d.Context().Name(), "digest": map[string]string{"sha256": hexDigest}}},
		"predicateType": "https://sigstore.dev/cosign/sign/v1",
		"predicate":     map[string]any{},
	})
	if err != nil {
		return err
	}
	// Bundle v0.3 needs an inclusion proof; Attest's own time (five
	// minutes ahead) is when its leaf certificate is valid.
	e, err := vs.AttestAtTime(identity, issuer, stmt, time.Now().Add(5*time.Minute), true)
	if err != nil {
		return err
	}
	raw, err := toJSON(vs, e)
	if err != nil {
		return err
	}
	desc, err := remote.Head(d, remote.WithAuthFromKeychain(bundle.Keychain))
	if err != nil {
		return err
	}
	img := mutate.MediaType(empty.Image, types.OCIManifestSchema1)
	img = mutate.ConfigMediaType(img, types.MediaType(bundle.SigstoreBundleType))
	img, err = mutate.AppendLayers(img, static.NewLayer(raw, types.MediaType(bundle.SigstoreBundleType)))
	if err != nil {
		return err
	}
	sig := mutate.Subject(img, *desc).(v1.Image)
	dig, err := sig.Digest()
	if err != nil {
		return err
	}
	return remote.Write(d.Context().Digest(dig.String()), sig, remote.WithAuthFromKeychain(bundle.Keychain))
}

// toJSON turns a virtual Sigstore entity into Sigstore bundle JSON.
func toJSON(vs *ca.VirtualSigstore, e *ca.TestEntity) ([]byte, error) {
	vc, err := e.VerificationContent()
	if err != nil {
		return nil, err
	}
	cert, ok := vc.(*sgbundle.Certificate)
	if !ok {
		return nil, fmt.Errorf("verification content is %T", vc)
	}
	sc, err := e.SignatureContent()
	if err != nil {
		return nil, err
	}
	env, ok := sc.(*sgbundle.Envelope)
	if !ok {
		return nil, fmt.Errorf("signature content is %T", sc)
	}
	raw := env.RawEnvelope()
	payload, err := base64.StdEncoding.DecodeString(raw.Payload)
	if err != nil {
		return nil, err
	}
	penv := &protodsse.Envelope{Payload: payload, PayloadType: raw.PayloadType}
	for _, s := range raw.Signatures {
		sig, err := base64.StdEncoding.DecodeString(s.Sig)
		if err != nil {
			return nil, err
		}
		penv.Signatures = append(penv.Signatures, &protodsse.Signature{Sig: sig, Keyid: s.KeyID})
	}
	entries, err := e.TlogEntries()
	if err != nil {
		return nil, err
	}
	var tles []*protorekor.TransparencyLogEntry
	for _, t := range entries {
		// The virtual entry keeps its signed entry timestamp (the Rekor
		// inclusion promise) private: sign the same payload again.
		tle := proto.Clone(t.TransparencyLogEntry()).(*protorekor.TransparencyLogEntry)
		set, err := vs.RekorSignPayload(tlog.RekorPayload{
			Body:           base64.StdEncoding.EncodeToString(tle.CanonicalizedBody),
			IntegratedTime: tle.IntegratedTime,
			LogIndex:       tle.LogIndex,
			LogID:          hex.EncodeToString(tle.LogId.KeyId),
		})
		if err != nil {
			return nil, err
		}
		tle.KindVersion = &protorekor.KindVersion{Kind: dsse.KIND, Version: dsse.New().DefaultVersion()}
		tle.InclusionPromise = &protorekor.InclusionPromise{SignedEntryTimestamp: set}
		tles = append(tles, tle)
	}
	pb := &protobundle.Bundle{
		MediaType: bundle.SigstoreBundleType,
		VerificationMaterial: &protobundle.VerificationMaterial{
			Content:     &protobundle.VerificationMaterial_Certificate{Certificate: &protocommon.X509Certificate{RawBytes: cert.Certificate().Raw}},
			TlogEntries: tles,
		},
		Content: &protobundle.Bundle_DsseEnvelope{DsseEnvelope: penv},
	}
	b, err := sgbundle.NewBundle(pb)
	if err != nil {
		return nil, err
	}
	return b.MarshalJSON()
}
