package main

import (
	"bytes"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/sigstore/sigstore-go/pkg/testing/ca"

	"github.com/ns-consult/flyerbase/internal/rules/bundle"
)

func TestRulesetPushPull(t *testing.T) {
	srv := httptest.NewServer(registry.New())
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	var out, errb bytes.Buffer
	if err := rulesetCmd([]string{"push", "../../examples/quickstart/rules", host + "/rules/qs:v1"}, &out, &errb); err != nil {
		t.Fatalf("push: %v %s", err, errb.String())
	}
	ref, rev, ok := strings.Cut(strings.TrimSpace(out.String()), "\t")
	if !ok || !strings.HasPrefix(rev, "rs-") {
		t.Fatalf("push printed %q", out.String())
	}
	out.Reset()
	dir := filepath.Join(t.TempDir(), "rs")
	if err := rulesetCmd([]string{"pull", ref, dir}, &out, &errb); err != nil {
		t.Fatalf("pull: %v %s", err, errb.String())
	}
	if !strings.Contains(out.String(), rev) {
		t.Fatalf("pull printed %q, want %s", out.String(), rev)
	}
	if err := rulesetCmd([]string{"pull", host + "/rules/qs:v1", t.TempDir()}, &out, &errb); err == nil {
		t.Fatal("pull by tag worked")
	}
}

func TestRulesetVerifyRefusesUnsigned(t *testing.T) {
	vs, err := ca.NewVirtualSigstore()
	if err != nil {
		t.Fatal(err)
	}
	orig := rulesetVerifier
	rulesetVerifier = func(p bundle.Policy) (*bundle.Verifier, error) {
		return &bundle.Verifier{Trusted: vs, Policy: p}, nil
	}
	defer func() { rulesetVerifier = orig }()
	srv := httptest.NewServer(registry.New())
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	var out, errb bytes.Buffer
	if err := rulesetCmd([]string{"push", "../../examples/quickstart/rules", host + "/rules/qs:v1"}, &out, &errb); err != nil {
		t.Fatalf("push: %v", err)
	}
	ref, _, _ := strings.Cut(strings.TrimSpace(out.String()), "\t")
	if err := rulesetCmd([]string{"verify", ref}, &out, &errb); err == nil {
		t.Fatal("verify without -identity worked")
	}
	if err := rulesetCmd([]string{"verify", "-identity", "^x$", ref}, &out, &errb); !errors.Is(err, bundle.ErrUnsigned) {
		t.Fatalf("verify unsigned: %v", err)
	}
	dir := filepath.Join(t.TempDir(), "rs")
	if err := rulesetCmd([]string{"pull", "-identity", "^x$", ref, dir}, &out, &errb); !errors.Is(err, bundle.ErrUnsigned) {
		t.Fatalf("pull unsigned with -identity: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("pull wrote %s before verifying: %v", dir, err)
	}
}
