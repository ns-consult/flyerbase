package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func writeKey(t *testing.T, file string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The desk runs without the key for alerts, takes it once it is there, and keeps it.
func TestPushKeyComesLater(t *testing.T) {
	file := filepath.Join(t.TempDir(), "vapid-key")
	c, err := parse([]string{"-trust-payload-header", "-push-key-file", file, "-push-subject", "https://example.com"})
	if err != nil {
		t.Fatal(err)
	}
	d := newDesk(c)
	h := handler(context.Background(), c, d)
	key := func() string {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/shared/config.json", nil))
		var got struct {
			PushKey string `json:"pushKey"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("%d %s: %v", rec.Code, rec.Body, err)
		}
		return got.PushKey
	}
	if key() != "" || d.Push() != nil {
		t.Fatal("the desk has a key that isn't there")
	}
	if err := os.WriteFile(file, []byte("not a key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if key() != "" || d.Push() != nil {
		t.Fatal("the desk takes what is no key")
	}
	writeKey(t, file)
	first := key()
	if first == "" || d.Push() == nil {
		t.Fatal("the desk doesn't take the key once it is there")
	}
	writeKey(t, file)
	if key() != first {
		t.Fatal("the desk took another key")
	}
}

func TestPushSubject(t *testing.T) {
	for _, args := range [][]string{{"-push-key-file", "x"}, {"-push-key-file", "x", "-push-subject", "example.com"}} {
		if _, err := parse(append([]string{"-trust-payload-header"}, args...)); err == nil {
			t.Errorf("%v: no error", args)
		}
	}
	c, err := parse([]string{"-trust-payload-header"})
	if err != nil || newDesk(c).Push() != nil {
		t.Errorf("a desk without a key: %v", err)
	}
}
