package bundle

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/sigstore/sigstore-go/pkg/testing/ca"
	"github.com/sigstore/sigstore-go/pkg/verify"
)

const (
	testIdentity = "https://github.com/ns-consult/flyerbase/.github/workflows/rulesets.yml@refs/heads/main"
	testPolicyRE = `^https://github\.com/ns-consult/flyerbase/\.github/workflows/rulesets\.yml@refs/heads/main$`
)

// statement is the in-toto statement cosign signs for an image: its
// subject is the manifest digest.
func statement(t *testing.T, digest string) []byte {
	t.Helper()
	_, hexDigest, _ := strings.Cut(digest, ":")
	b, err := json.Marshal(map[string]any{
		"_type":         "https://in-toto.io/Statement/v1",
		"subject":       []any{map[string]any{"name": "rules", "digest": map[string]string{"sha256": hexDigest}}},
		"predicateType": "https://sigstore.dev/cosign/sign/v1",
		"predicate":     map[string]any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestVerifyEntities(t *testing.T) {
	vs, err := ca.NewVirtualSigstore()
	if err != nil {
		t.Fatal(err)
	}
	const digest = "sha256:3f6c1b0c1d7e2f4a5b6c7d8e9f0a1b2c3d4e5f60718293a4b5c6d7e8f9a0b1c2"
	const other = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
	sign := func(identity, issuer, subject string) verify.SignedEntity {
		e, err := vs.Attest(identity, issuer, statement(t, subject))
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	v := &Verifier{Trusted: vs, Policy: Policy{Identity: testPolicyRE, Issuer: GitHubIssuer}}
	if err := v.verifyEntities([]verify.SignedEntity{sign(testIdentity, GitHubIssuer, digest)}, digest); err != nil {
		t.Fatalf("good signature refused: %v", err)
	}
	// One good signature among bad ones is enough.
	mixed := []verify.SignedEntity{sign(testIdentity, GitHubIssuer, other), sign(testIdentity, GitHubIssuer, digest)}
	if err := v.verifyEntities(mixed, digest); err != nil {
		t.Fatalf("good signature after a bad one refused: %v", err)
	}
	for name, e := range map[string]verify.SignedEntity{
		"other digest":   sign(testIdentity, GitHubIssuer, other),
		"other workflow": sign("https://github.com/ns-consult/flyerbase/.github/workflows/ci.yml@refs/heads/main", GitHubIssuer, digest),
		"other branch":   sign("https://github.com/ns-consult/flyerbase/.github/workflows/rulesets.yml@refs/heads/evil", GitHubIssuer, digest),
		"other issuer":   sign(testIdentity, "https://accounts.google.com", digest),
	} {
		if err := v.verifyEntities([]verify.SignedEntity{e}, digest); !errors.Is(err, ErrUnsigned) {
			t.Errorf("%s: got %v, want ErrUnsigned", name, err)
		}
	}
	if err := v.verifyEntities(nil, digest); !errors.Is(err, ErrUnsigned) {
		t.Errorf("no signatures: got %v", err)
	}
	// Trusting another Sigstore instance refuses a good signature.
	vs2, err := ca.NewVirtualSigstore()
	if err != nil {
		t.Fatal(err)
	}
	v2 := &Verifier{Trusted: vs2, Policy: v.Policy}
	if err := v2.verifyEntities([]verify.SignedEntity{sign(testIdentity, GitHubIssuer, digest)}, digest); !errors.Is(err, ErrUnsigned) {
		t.Errorf("other trust root: got %v", err)
	}
	if err := (&Verifier{Trusted: vs}).verifyEntities(nil, digest); err == nil || errors.Is(err, ErrUnsigned) {
		t.Errorf("empty policy: got %v, want a config error", err)
	}
}

func TestVerifyUnsignedBundle(t *testing.T) {
	host := registryHost(t)
	ref, _, err := Push(context.Background(), quickstart, host+"/rules/app:v1")
	if err != nil {
		t.Fatal(err)
	}
	vs, err := ca.NewVirtualSigstore()
	if err != nil {
		t.Fatal(err)
	}
	v := &Verifier{Trusted: vs, Policy: Policy{Identity: testPolicyRE, Issuer: GitHubIssuer}}
	if err := v.Verify(context.Background(), ref); !errors.Is(err, ErrUnsigned) {
		t.Fatalf("unsigned bundle: got %v, want ErrUnsigned", err)
	}
	if err := v.Verify(context.Background(), host+"/rules/app:v1"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("tag ref: got %v, want ErrInvalid", err)
	}
}
