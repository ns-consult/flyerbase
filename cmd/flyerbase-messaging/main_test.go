package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"

	"github.com/ns-consult/flyerbase/internal/messaging"
)

func TestBuildProviders(t *testing.T) {
	dir := t.TempDir()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	raw, _ := k.Bytes()
	vapid := filepath.Join(dir, "vapid")
	_ = os.WriteFile(vapid, []byte(base64.RawURLEncoding.EncodeToString(raw)+"\n"), 0o600)
	der, _ := x509.MarshalPKCS8PrivateKey(k)
	p8 := filepath.Join(dir, "key.p8")
	_ = os.WriteFile(p8, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600)

	ps, err := buildProviders(context.Background(), providerFlags{
		vapidKeyFile: vapid, vapidSubject: "mailto:ops@example.com",
		apnsKeyFile: p8, apnsKeyID: "K", apnsTeamID: "T", apnsTopic: "com.example.app", apnsSandbox: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := ps[messaging.WebPush]; !ok || len(ps) != 2 {
		t.Fatalf("providers %v", ps)
	}
	if ps[messaging.APNs].(*messaging.APNsProvider).Endpoint != messaging.APNsSandbox {
		t.Fatal("sandbox not set")
	}
	if ps, err := buildProviders(context.Background(), providerFlags{}); err != nil || len(ps) != 0 {
		t.Fatalf("none: %v %v", ps, err)
	}
	for name, f := range map[string]providerFlags{
		"vapid without subject": {vapidKeyFile: vapid},
		"apns without team":     {apnsKeyFile: p8, apnsKeyID: "K", apnsTopic: "x"},
		"missing file":          {apnsKeyFile: filepath.Join(dir, "nope")},
	} {
		if _, err := buildProviders(context.Background(), f); err == nil {
			t.Errorf("%s should fail", name)
		}
	}
}
