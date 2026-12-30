package auth_test

import (
	"testing"

	"github.com/ns-consult/flyerbase/internal/auth"
)

// A Firebase project's own people and those of its Identity Platform tenants are
// separate, and two of them can have one uid. The Auth API only knows the project's own.
func TestATenantsTokenIsNotTheProjectsOwn(t *testing.T) {
	const aud = "flyerbase-app"
	tenants := []any{"shop-a1b2c", "", nil, 7, []string{"shop-a1b2c"}}
	of := func(tenant any) map[string]any {
		return map[string]any{"firebase": map[string]any{"sign_in_provider": "google.com", "tenant": tenant}}
	}
	own := map[string]any{"firebase": map[string]any{"sign_in_provider": "google.com"}}

	for _, up := range []struct {
		name, aud string
		issuer    func(e *env) *fakeIssuer
	}{
		{"linked by the sub", aud, func(e *env) *fakeIssuer { return e.idp }},
		{"with preserveSubject", "acme-firebase", func(e *env) *fakeIssuer { return e.fb }},
	} {
		t.Run(up.name, func(t *testing.T) {
			e := setup(t)
			iss := up.issuer(e)
			ana := e.signIn(200, iss.token(t, "ana", up.aud, own))
			for _, tenant := range tenants {
				e.signIn(401, iss.token(t, "ana", up.aud, of(tenant)))
				// Nor may it be the first to take a uid of the project.
				e.signIn(401, iss.token(t, "ben", up.aud, of(tenant)))
				// Nor be linked to somebody who is signed in.
				e.call("/v1/accounts:link", 401, nil, ana.AccessToken, `{"idToken":"`+iss.token(t, "cleo", up.aud, of(tenant))+`"}`)
			}
			for _, sub := range []string{"ben", "cleo"} {
				if u, err := e.svc.Dir.ByProvider(t.Context(), auth.ProviderLink{Issuer: iss.srv.URL, Subject: sub}); err == nil {
					t.Errorf("a refused token left somebody behind: %+v", u)
				}
			}
			if again := e.signIn(200, iss.token(t, "ana", up.aud, own)); again.UID != ana.UID {
				t.Errorf("the project's own person is %q now, was %q", again.UID, ana.UID)
			}
		})
	}
}
