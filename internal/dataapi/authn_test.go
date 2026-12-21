package dataapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ns-consult/flyerbase/internal/authn"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/openapi/openapitest"
)

// fakeVerifier accepts the token "good" for an agent and rejects the rest.
type fakeVerifier struct{}

func (fakeVerifier) Verify(_ context.Context, tok string) (json.RawMessage, error) {
	if tok != "good" {
		return nil, authn.ErrInvalid
	}
	return json.RawMessage(`{"sub":"extractor","kind":"agent","obo":"alice","agent_revision":"r3","roles":["reader"]}`), nil
}

func TestPrincipalFromBearer(t *testing.T) {
	a := &API{Verifier: fakeVerifier{}}
	req := func(auth, payload string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/v1/documents/posts/p1", nil)
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		if payload != "" {
			r.Header.Set(PayloadHeader, payload)
		}
		return r
	}

	p, err := a.principal(req("Bearer good", ""))
	if err != nil || p.AuthType != event.AuthAgent || p.ID != "extractor" || p.OnBehalfOf != "alice" || p.AgentRev != "r3" {
		t.Fatalf("bearer: %+v %v", p, err)
	}
	// A forged payload header is ignored once a verifier is configured.
	p, err = a.principal(req("", token(Claims{Sub: "admin", Roles: []string{"admin"}})))
	if err != nil || p.AuthType != event.AuthUnauthenticated {
		t.Fatalf("forged header: %+v %v", p, err)
	}

	rec := httptest.NewRecorder()
	openapitest.DataAPI(t, a.Handler()).ServeHTTP(rec, req("Bearer forged", ""))
	if rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") == "" {
		t.Fatalf("bad token: %d %q", rec.Code, rec.Header().Get("WWW-Authenticate"))
	}
}

func TestPayloadHeaderNeedsOptIn(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set(PayloadHeader, token(Claims{Sub: "admin"}))
	p, err := (&API{}).principal(r)
	if err != nil || p.AuthType != event.AuthUnauthenticated {
		t.Fatalf("header trusted without opt-in: %+v %v", p, err)
	}
}
