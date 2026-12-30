package main

import (
	"context"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/sigstore/sigstore-go/pkg/testing/ca"

	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/bundle"
	"github.com/ns-consult/flyerbase/internal/rules/bundle/bundletest"
)

func TestFetchBundles(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(registry.New())
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	vs, err := ca.NewVirtualSigstore()
	if err != nil {
		t.Fatal(err)
	}
	orig := newVerifier
	newVerifier = func(p bundle.Policy, _ string) (*bundle.Verifier, error) {
		return &bundle.Verifier{Trusted: vs, Policy: p}, nil
	}
	defer func() { newVerifier = orig }()
	const id = "https://github.com/acme/app/.github/workflows/rules.yml@refs/heads/main"
	policy := bundle.Policy{Identity: `^https://github\.com/acme/app/\.github/workflows/rules\.yml@refs/heads/main$`, Issuer: bundle.GitHubIssuer}

	signed, rev, err := bundle.Push(ctx, "../../examples/quickstart/rules", host+"/rules/signed:v1")
	if err != nil {
		t.Fatal(err)
	}
	_, digest, _ := strings.Cut(signed, "@")
	if err := bundletest.Sign(vs, signed, digest, id, bundle.GitHubIssuer); err != nil {
		t.Fatal(err)
	}
	unsigned, _, err := bundle.Push(ctx, "../../examples/flyer-triage/rules", host+"/rules/unsigned:v1")
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	live, cand, err := fetchBundles(ctx, signed, "", dir, policy)
	if err != nil || cand != "" {
		t.Fatalf("signed live bundle: %q %q %v", live, cand, err)
	}
	if rs, err := rules.LoadDir(live); err != nil || rs.Revision != rev {
		t.Fatalf("loaded %v %v, want revision %s", rs, err, rev)
	}
	// What the chart's init container runs leaves the files in the same place.
	fetched := t.TempDir()
	if err := fetch([]string{"-bundle", signed, "-bundle-identity", policy.Identity, "-bundle-dir", fetched}); err != nil {
		t.Fatal(err)
	}
	if rs, err := rules.LoadDir(filepath.Join(fetched, "live")); err != nil || rs.Revision != rev {
		t.Fatalf("fetched %v %v, want revision %s", rs, err, rev)
	}
	for name, args := range map[string][]string{
		"unsigned":         {"-bundle", unsigned, "-bundle-identity", policy.Identity, "-bundle-dir", t.TempDir()},
		"without identity": {"-bundle", signed, "-bundle-dir", t.TempDir()},
		"without a bundle": {"-bundle-identity", policy.Identity, "-bundle-dir", t.TempDir()},
	} {
		if err := fetch(args); err == nil {
			t.Fatalf("fetch %s worked", name)
		}
	}
	// A restart fetches again over what is there.
	if _, _, err := fetchBundles(ctx, signed, signed, dir, policy); err != nil {
		t.Fatalf("second fetch: %v", err)
	}
	if _, _, err := fetchBundles(ctx, signed, unsigned, filepath.Join(t.TempDir(), "b"), policy); !errors.Is(err, bundle.ErrUnsigned) {
		t.Fatalf("unsigned candidate: got %v, want ErrUnsigned", err)
	}
	if _, _, err := fetchBundles(ctx, signed, "", dir, bundle.Policy{Issuer: bundle.GitHubIssuer}); err == nil {
		t.Fatal("a bundle without -bundle-identity worked")
	}
}
