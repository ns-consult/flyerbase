package main

import (
	"bytes"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/registry"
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
