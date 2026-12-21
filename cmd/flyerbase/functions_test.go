package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestFunctionsConformance(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	var out strings.Builder
	err := functionsCmd([]string{"conformance", srv.URL}, &out)
	if !errors.Is(err, errNonConformant) {
		t.Fatalf("err %v", err)
	}
	if !strings.Contains(out.String(), "FAIL  accepts: status 500") {
		t.Fatalf("output %q", out.String())
	}
}
