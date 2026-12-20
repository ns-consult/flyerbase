package auth_test

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/event"
)

func TestPreserveSubjectKeepsFirebaseUID(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	first := e.signIn(200, e.fb.token(t, "fbUid123", "acme-firebase", map[string]any{
		"email": "a@example.com", "firebase": map[string]any{"sign_in_provider": "google.com"},
	}))
	if first.UID != "fbUid123" {
		t.Fatalf("uid = %q, want the Firebase uid", first.UID)
	}
	c, err := e.svc.Issuer.Verify(first.AccessToken)
	if err != nil || c.Subject != "fbUid123" || c.Anonymous {
		t.Fatalf("token claims %+v, %v", c, err)
	}
	if again := e.signIn(200, e.fb.token(t, "fbUid123", "acme-firebase", nil)); again.UID != "fbUid123" {
		t.Fatalf("second sign-in uid %q", again.UID)
	}
	u, err := e.svc.Dir.ByProvider(ctx, auth.ProviderLink{Issuer: e.fb.srv.URL, Subject: "fbUid123"})
	if err != nil || u.UID != "fbUid123" || u.Email != "a@example.com" {
		t.Fatalf("link: %+v, %v", u, err)
	}

	// Other upstreams still mint new uids.
	if kc := e.signIn(200, e.idp.token(t, "kc-1", "flyerbase-app", nil)); kc.UID == "kc-1" {
		t.Fatal("an upstream without preserveSubject kept the sub")
	}
}

func TestPreserveSubjectRefusesATakenUID(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	anon := e.call("/v1/accounts:signInAnonymously", 200, nil, "", "")
	e.call("/v1/token", 409, url.Values{
		"grant_type": {auth.GrantTokenExchange}, "subject_token": {e.fb.token(t, anon.UID, "acme-firebase", nil)},
		"subject_token_type": {auth.TokenTypeIDToken},
	}, "", "")
	if _, err := e.svc.Dir.ByProvider(ctx, auth.ProviderLink{Issuer: e.fb.srv.URL, Subject: anon.UID}); err == nil {
		t.Fatal("a refused sign-in left its link behind")
	}
	u, err := e.svc.Dir.Get(ctx, anon.UID)
	if err != nil || len(u.Providers) != 0 || !u.Anonymous {
		t.Fatalf("existing user changed: %+v, %v", u, err)
	}

	e.signIn(400, e.fb.token(t, "a/b", "acme-firebase", nil))
	e.signIn(400, e.fb.token(t, strings.Repeat("x", 129), "acme-firebase", nil))
}

func TestPreserveSubjectFirebaseAnonymousThenUpgrade(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	anon := e.signIn(200, e.fb.token(t, "anonUid", "acme-firebase", map[string]any{
		"firebase": map[string]any{"sign_in_provider": "anonymous"},
	}))
	c, err := e.svc.Issuer.Verify(anon.AccessToken)
	if err != nil || anon.UID != "anonUid" || !c.Anonymous || c.AuthType() != event.AuthAnonymous {
		t.Fatalf("anonymous exchange: uid %q, claims %+v, %v", anon.UID, c, err)
	}
	// Still anonymous in Firebase: no change.
	e.signIn(200, e.fb.token(t, "anonUid", "acme-firebase", map[string]any{
		"firebase": map[string]any{"sign_in_provider": "anonymous"},
	}))
	if u, _ := e.svc.Dir.Get(ctx, "anonUid"); !u.Anonymous {
		t.Fatal("upgraded without a non-anonymous token")
	}
	// The user linked Google in Firebase; the uid stays the same.
	up := e.signIn(200, e.fb.token(t, "anonUid", "acme-firebase", map[string]any{
		"email": "b@example.com", "firebase": map[string]any{"sign_in_provider": "google.com"},
	}))
	c, err = e.svc.Issuer.Verify(up.AccessToken)
	if err != nil || up.UID != "anonUid" || c.Anonymous {
		t.Fatalf("after upgrade: uid %q, claims %+v, %v", up.UID, c, err)
	}
	u, _ := e.svc.Dir.Get(ctx, "anonUid")
	if u.Anonymous || u.UpgradedAt == nil || u.Email != "b@example.com" {
		t.Fatalf("user after upgrade: %+v", u)
	}
}

func TestPreserveSubjectOnlyForUsers(t *testing.T) {
	p := filepath.Join(t.TempDir(), "auth.json")
	if err := os.WriteFile(p, []byte(`{"upstreams":[{"issuer":"https://k8s","audience":"a","kind":"workload","preserveSubject":true}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := auth.LoadConfig(p); err == nil || !strings.Contains(err.Error(), "preserveSubject") {
		t.Fatalf("LoadConfig: %v", err)
	}
}
