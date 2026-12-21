package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/ns-consult/flyerbase/internal/vectors"
)

func TestLoadVectorSpecs(t *testing.T) {
	if specs, err := loadVectorSpecs(""); err != nil || specs != nil {
		t.Fatalf("no file: %v %v", specs, err)
	}
	p := filepath.Join(t.TempDir(), "vectors.json")
	if err := os.WriteFile(p, []byte(`[{"collection":"events","fields":["title"],"model":"embeddings","dimensions":768}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if specs, err := loadVectorSpecs(p); err != nil || len(specs) != 1 {
		t.Fatalf("%v %v", specs, err)
	}
	if _, err := loadVectorSpecs(filepath.Join(t.TempDir(), "missing.json")); err == nil {
		t.Error("a missing file was accepted")
	}
}

func TestEmbedAuth(t *testing.T) {
	if _, err := embedAuth(vectorOpts{}); err == nil {
		t.Fatal("no -auth and no -trust-payload-header was accepted")
	}

	dev, err := embedAuth(vectorOpts{trustHeader: true})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/v1/embed", nil)
	if err := dev(r); err != nil || r.Header.Get("X-Jwt-Payload") == "" {
		t.Fatalf("dev claims: %v %q", err, r.Header.Get("X-Jwt-Payload"))
	}

	// The service account token is exchanged at the Auth API for the
	// workload's own token, which is cached.
	sa := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(sa, []byte("sa-jwt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var exchanges int
	authAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.URL.Path != "/v1/token" || r.Form.Get("subject_token") != "sa-jwt" {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		exchanges++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"workload-token","token_type":"Bearer","expires_in":3600}`))
	}))
	t.Cleanup(authAPI.Close)
	prod, err := embedAuth(vectorOpts{authURL: authAPI.URL, saToken: sa})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		r := httptest.NewRequest(http.MethodPost, "/v1/embed", nil)
		if err := prod(r); err != nil || r.Header.Get("Authorization") != "Bearer workload-token" {
			t.Fatalf("workload token: %v %q", err, r.Header.Get("Authorization"))
		}
	}
	if exchanges != 1 {
		t.Errorf("%d exchanges, want 1 (cached)", exchanges)
	}
	bad, _ := embedAuth(vectorOpts{authURL: authAPI.URL, saToken: filepath.Join(t.TempDir(), "none")})
	if err := bad(httptest.NewRequest(http.MethodPost, "/v1/embed", nil)); err == nil {
		t.Error("a missing service account token was accepted")
	}
}

func TestSearchFor(t *testing.T) {
	specs := []vectors.Spec{
		{Collection: "events", Fields: []string{"title"}, Model: "embeddings", Dimensions: 768},
		{Collection: "events", Fields: []string{"title", "venue"}, Model: "embeddings-v2", Dimensions: 768},
		{Collection: "venues", Fields: []string{"name"}, Model: "embeddings", Dimensions: 768},
	}
	s, err := searchFor(nil, specs, vectorOpts{trustHeader: true, modelgwURL: "http://modelgw"})
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Specs) != 2 || s.Specs["events"].Model != "embeddings" || s.Specs["venues"].Model != "embeddings" {
		t.Fatalf("the first Spec per collection must serve search: %+v", s.Specs)
	}
	if s.Store == nil || s.Embed == nil {
		t.Fatal("search without a store or an embedder")
	}
	if _, err := searchFor(nil, specs, vectorOpts{}); err == nil {
		t.Fatal("search without -auth or -trust-payload-header was accepted")
	}
}
