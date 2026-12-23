package caller

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ns-consult/flyerbase/internal/authn"
	"github.com/ns-consult/flyerbase/internal/event"
)

type fakeAppCheck map[string]string

func (f fakeAppCheck) VerifyApp(_ context.Context, tok string) (string, error) {
	if app, ok := f[tok]; ok {
		return app, nil
	}
	return "", authn.ErrInvalid
}

func TestAppCheck(t *testing.T) {
	req := func(claims, appCheck string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		if claims != "" {
			r.Header.Set(PayloadHeader, base64.RawURLEncoding.EncodeToString([]byte(claims)))
		}
		if appCheck != "" {
			r.Header.Set(authn.AppCheckHeader, appCheck)
		}
		return r
	}
	a := Authenticator{TrustPayloadHeader: true, AppCheck: fakeAppCheck{"good": "1:1:web:a"}}

	p, err := a.Principal(req(`{"sub":"alice"}`, "good"))
	if err != nil || p.App != "1:1:web:a" || p.Ref().Properties["app"] != "1:1:web:a" {
		t.Fatalf("user with App Check: %+v, %v", p, err)
	}
	p, err = a.Principal(req("", "good"))
	if err != nil || p.AuthType != event.AuthUnauthenticated || p.Ref().Properties["app"] != "1:1:web:a" {
		t.Fatalf("guest with App Check: %+v, %v", p, err)
	}
	if p, err = a.Principal(req(`{"sub":"alice"}`, "")); err != nil || p.App != "" || p.Ref().Properties["app"] != "" {
		t.Fatalf("no App Check, not enforced: %+v, %v", p, err)
	}
	if _, err := a.Principal(req(`{"sub":"alice"}`, "forged")); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("bad App Check token: %v", err)
	}
	a.RequireAppCheck = true
	if _, err := a.Principal(req(`{"sub":"alice"}`, "")); !errors.Is(err, ErrAppCheckRequired) || !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("enforced, missing: %v", err)
	}
	if _, err := a.Principal(req("", "good")); err != nil {
		t.Fatalf("enforced, present: %v", err)
	}
	// Without an App Check verifier the header is ignored.
	if p, err := (Authenticator{TrustPayloadHeader: true}).Principal(req(`{"sub":"alice"}`, "forged")); err != nil || p.App != "" {
		t.Fatalf("no verifier: %+v, %v", p, err)
	}
}
