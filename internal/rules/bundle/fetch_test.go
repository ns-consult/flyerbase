package bundle_test

import (
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/sigstore/sigstore-go/pkg/testing/ca"

	"github.com/ns-consult/flyerbase/internal/rules/bundle"
	"github.com/ns-consult/flyerbase/internal/rules/bundle/bundletest"
)

const (
	identity = "https://github.com/ns-consult/flyerbase/.github/workflows/rulesets.yml@refs/heads/main"
	policyRE = `^https://github\.com/ns-consult/flyerbase/\.github/workflows/rulesets\.yml@refs/heads/main$`
)

// TestFetchSigned runs the whole path: push, attach a signature as an
// OCI referrer the way cosign does, verify it from the registry, pull.
func TestFetchSigned(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(registry.New())
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	vs, err := ca.NewVirtualSigstore()
	if err != nil {
		t.Fatal(err)
	}
	v := &bundle.Verifier{Trusted: vs, Policy: bundle.Policy{Identity: policyRE, Issuer: bundle.GitHubIssuer}}
	push := func(repo string) string {
		ref, _, err := bundle.Push(ctx, "../../../examples/quickstart/rules", host+repo)
		if err != nil {
			t.Fatal(err)
		}
		return ref
	}
	digestOf := func(ref string) string { _, d, _ := strings.Cut(ref, "@"); return d }

	good := push("/rules/good:v1")
	if err := bundletest.Sign(vs, good, digestOf(good), identity, bundle.GitHubIssuer); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "rs")
	rev, err := bundle.Fetch(ctx, good, dir, v)
	if err != nil {
		t.Fatalf("fetch signed bundle: %v", err)
	}
	if !strings.HasPrefix(rev, "rs-") {
		t.Fatalf("revision %q", rev)
	}
	if _, err := os.Stat(filepath.Join(dir, "schema.cedarschema")); err != nil {
		t.Fatal(err)
	}

	for name, sign := range map[string]func(ref string) error{
		"unsigned": func(string) error { return nil },
		"other identity": func(ref string) error {
			return bundletest.Sign(vs, ref, digestOf(ref), strings.Replace(identity, "main", "evil", 1), bundle.GitHubIssuer)
		},
		"other digest": func(ref string) error {
			return bundletest.Sign(vs, ref, digestOf(good)[:7]+strings.Repeat("0", 64), identity, bundle.GitHubIssuer)
		},
	} {
		t.Run(name, func(t *testing.T) {
			// Same files, same digest: a repository of its own keeps the good
			// signature out, since referrers are per repository.
			ref := push("/rules/" + strings.ReplaceAll(name, " ", "-") + ":v1")
			if err := sign(ref); err != nil {
				t.Fatal(err)
			}
			out := filepath.Join(t.TempDir(), "rs")
			if _, err := bundle.Fetch(ctx, ref, out, v); !errors.Is(err, bundle.ErrUnsigned) {
				t.Fatalf("got %v, want ErrUnsigned", err)
			}
			if _, err := os.Stat(out); !os.IsNotExist(err) {
				t.Fatalf("fetch wrote %s before the signature passed", out)
			}
		})
	}
}
