package auth_test

import (
	"bytes"
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ns-consult/flyerbase/internal/auth"
)

const realmExport = `{"users": [
  {"localId": "ggl", "email": "Ann@example.com", "emailVerified": true, "displayName": "Ann Lee Drill", "createdAt": "1700000000000",
   "customAttributes": "{\"roles\":[\"editor\"],\"tier\":\"gold\"}",
   "providerUserInfo": [{"providerId": "google.com", "rawId": "1098"}]},
  {"localId": "pwd", "email": "bo@example.com", "passwordHash": "aA==",
   "providerUserInfo": [{"providerId": "password", "rawId": "bo@example.com"}]},
  {"localId": "sml", "providerUserInfo": [{"providerId": "saml.acme", "rawId": "cy@acme"}]},
  {"localId": "oid", "disabled": true, "providerUserInfo": [{"providerId": "oidc.corp", "rawId": "77"}]},
  {"localId": "fbk", "email": "di@example.com", "providerUserInfo": [{"providerId": "facebook.com", "rawId": "f1"}]},
  {"localId": "twin", "email": "ann@example.com", "providerUserInfo": [{"providerId": "google.com", "rawId": "1099"}]},
  {"localId": "tel", "phoneNumber": "+15550100", "providerUserInfo": [{"providerId": "phone", "rawId": "+15550100"}]},
  {"localId": "ano"},
  {"localId": "a/b", "email": "bad@example.com"}
]}`

type realmFile struct {
	IfResourceExists string
	Users            []struct {
		ID, Username, Email, FirstName, LastName string
		EmailVerified, Enabled                   bool
		CreatedTimestamp                         int64
		FederatedIdentities                      []struct{ IdentityProvider, UserID, UserName string }
	}
}

// importForRealm imports realmExport for a realm and returns the ids that
// its file gives the users, by uid.
func importForRealm(t *testing.T, e *env, realm auth.Realm) (*auth.ImportReport, realmFile) {
	t.Helper()
	users, rep, err := auth.ParseFirebaseExport(strings.NewReader(realmExport), "acme-prod")
	if err != nil {
		t.Fatal(err)
	}
	rep.Realm = realm.Link(users)
	if rep, err = e.svc.Dir.Import(context.Background(), users, false, rep, importer); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if err := realm.WriteUsers(&b, users, rep); err != nil {
		t.Fatal(err)
	}
	var f realmFile
	if err := json.Unmarshal(b.Bytes(), &f); err != nil {
		t.Fatal(err)
	}
	return rep, f
}

// TestImportForARealm: whoever signs in through the realm for the first time,
// with no session from before, is the user they were in Firebase.
func TestImportForARealm(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	realm := auth.Realm{Issuer: e.idp.srv.URL, Aliases: map[string]string{"google.com": "google", "saml.acme": "acme", "oidc.corp": "corp"}}
	rep, f := importForRealm(t, e, realm)

	if r := rep.Realm; r.Users != 6 || r.NewPassword != 1 || !slices.Equal(r.NoWayIn, []string{"tel"}) || len(r.LeftOut) != 2 ||
		!slices.Equal(r.LeftOut["facebook.com"], []string{"fbk"}) || !slices.Equal(r.LeftOut["phone"], []string{"tel"}) {
		t.Errorf("report: %+v", r)
	}
	// The one with an invalid uid is a conflict, and not in the file.
	if len(f.Users) != 6 || f.IfResourceExists != "SKIP" || len(rep.Conflicts) != 1 {
		t.Fatalf("%d users in the file, conflicts %+v: %+v", len(f.Users), rep.Conflicts, f)
	}
	ann := f.Users[0]
	if ann.Username != "ann@example.com" || ann.Email != "Ann@example.com" || !ann.EmailVerified || !ann.Enabled || ann.FirstName != "Ann Lee" ||
		ann.LastName != "Drill" || ann.CreatedTimestamp != 1700000000000 || len(ann.FederatedIdentities) != 1 ||
		ann.FederatedIdentities[0].IdentityProvider != "google" || ann.FederatedIdentities[0].UserID != "1098" {
		t.Errorf("ann: %+v", ann)
	}
	if bo := f.Users[1]; bo.EmailVerified || len(bo.FederatedIdentities) != 0 {
		t.Errorf("bo: %+v", bo)
	}
	if f.Users[3].Enabled {
		t.Error("a blocked user is enabled in the realm")
	}
	if twin := f.Users[5]; twin.Username != "twin" {
		t.Errorf("two users with one address have the username %q", twin.Username)
	}
	uuid := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-5[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	for i, uid := range []string{"ggl", "pwd", "sml", "oid", "fbk", "twin"} {
		id := f.Users[i].ID
		if !uuid.MatchString(id) {
			t.Errorf("%s has the id %q", uid, id)
		}
		if uid == "oid" {
			e.signIn(403, e.idp.token(t, id, "flyerbase-app", nil))
			continue
		}
		tok := e.signIn(200, e.idp.token(t, id, "flyerbase-app", nil))
		if tok.UID != uid {
			t.Errorf("%s got the uid %s", uid, tok.UID)
		}
		if uid == "ggl" {
			if c, _ := payload(t, tok.AccessToken); !slices.Equal(c.Roles, []string{"editor"}) || c.Custom["tier"] != "gold" {
				t.Errorf("roles %v, claims %v", c.Roles, c.Custom)
			}
		}
	}

	// Somebody else with the same address, verified or not, is somebody else.
	for sub, verified := range map[string]bool{"stranger-1": false, "stranger-2": true} {
		tok := e.signIn(200, e.idp.token(t, sub, "flyerbase-app", map[string]any{"email": "ann@example.com", "email_verified": verified}))
		if tok.UID == "ggl" || tok.UID == "twin" {
			t.Errorf("a stranger with ann's address (verified: %v) is %s", verified, tok.UID)
		}
	}

	// Again: the same ids, and nothing to write.
	again, f2 := importForRealm(t, e, realm)
	if len(again.Created)+len(again.Updated) != 0 || len(f2.Users) != len(f.Users) || f2.Users[0].ID != ann.ID {
		t.Errorf("a second import: %+v", again)
	}
	if u, err := e.svc.Dir.Get(ctx, "ggl"); err != nil || len(u.Providers) != 3 {
		t.Errorf("ggl after it: %+v, %v", u, err)
	}
	other := realm
	other.Issuer = "https://id.example.com/realms/other"
	if _, f3 := importForRealm(t, e, other); f3.Users[0].ID == ann.ID {
		t.Error("two realms have one id for a user")
	}
}

func TestFirstRealmSignInsAtOnce(t *testing.T) {
	e := setup(t)
	_, f := importForRealm(t, e, auth.Realm{Issuer: e.idp.srv.URL})
	tok := e.idp.token(t, f.Users[1].ID, "flyerbase-app", nil)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if got, err := e.svc.SignIn(context.Background(), tok); err != nil || got.UID != "pwd" {
				t.Errorf("signed in as %+v, %v", got, err)
			}
		})
	}
	wg.Wait()
	if u, err := e.svc.Dir.Get(context.Background(), "pwd"); err != nil || len(u.Providers) != 2 {
		t.Errorf("after 8 sign-ins at once: %+v, %v", u, err)
	}
}

func TestRealmCheck(t *testing.T) {
	ok := map[string]string{"google.com": "google"}
	for issuer, want := range map[string]bool{
		"https://id.example.com/realms/acme": true, "http://localhost:8080/auth/realms/acme": true,
		"https://id.example.com/realms/acme/": false, "https://id.example.com/realms/": false, "https://id.example.com": false, "id.example.com/realms/acme": false,
	} {
		if err := (auth.Realm{Issuer: issuer, Aliases: ok}).Check(); (err == nil) != want {
			t.Errorf("%s: %v", issuer, err)
		}
	}
	for id, alias := range map[string]string{"": "x", "google.com": "", "password": "x", "phone": "x"} {
		if err := (auth.Realm{Issuer: "https://id.example.com/realms/acme", Aliases: map[string]string{id: alias}}).Check(); err == nil {
			t.Errorf("%q=%q was taken", id, alias)
		}
	}
}
