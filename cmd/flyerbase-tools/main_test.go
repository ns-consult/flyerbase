package main

import "testing"

func TestAllowlist(t *testing.T) {
	got, err := allowlist(" https://crm.internal/mcp, http://127.0.0.1:9/mcp ,")
	if err != nil || len(got) != 2 || got["https://crm.internal/mcp"] == nil {
		t.Fatalf("%v %v", got, err)
	}
	for _, bad := range []string{"crm.internal/mcp", "ftp://x/mcp", "https://"} {
		if _, err := allowlist(bad); err == nil {
			t.Errorf("%q: accepted", bad)
		}
	}
}

func TestFlagsNeedAnIssuer(t *testing.T) {
	if err := newFlags().parse([]string{"-servers", "https://crm/mcp"}); err == nil {
		t.Fatal("no -issuer and no -trust-payload-header was accepted")
	}
	if err := newFlags().parse([]string{"-trust-payload-header"}); err == nil {
		t.Fatal("neither -servers nor -data was accepted")
	}
	f := newFlags()
	if err := f.parse([]string{"-trust-payload-header", "-data", "http://flyerbase-data:8080", "-project", "acme", "-env", "prod"}); err != nil || *f.audience != "fb-acme-prod" {
		t.Fatalf("%v %q", err, *f.audience)
	}
}
