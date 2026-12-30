package auth_test

import (
	"context"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/event"
)

const sampleExport = `{"users": [
  {"localId": "u1", "email": "a@example.com", "emailVerified": true, "displayName": "Ada",
   "passwordHash": "aGFzaA==", "salt": "c2FsdA==", "createdAt": "1700000000000",
   "customAttributes": "{\"roles\":[\"editor\"],\"tier\":\"gold\"}",
   "providerUserInfo": [
     {"providerId": "google.com", "rawId": "1098", "email": "a@example.com"},
     {"providerId": "password", "rawId": "a@example.com"},
     {"providerId": "facebook.com", "rawId": "fb1"}]},
  {"localId": "anon1", "createdAt": "1700000000001"},
  {"localId": "u3", "phoneNumber": "+15550100", "disabled": true,
   "providerUserInfo": [{"providerId": "phone", "rawId": "+15550100"}]}
]}`

var importer = event.Origin{AuthType: event.AuthSystem, AuthID: "test-import"}

func TestParseFirebaseExport(t *testing.T) {
	users, rep, err := auth.ParseFirebaseExport(strings.NewReader(sampleExport), "acme-prod")
	if err != nil {
		t.Fatal(err)
	}
	if len(users) != 3 {
		t.Fatalf("%d users", len(users))
	}
	u := users[0]
	fb := auth.ProviderLink{Issuer: "https://securetoken.google.com/acme-prod", Subject: "u1"}
	google := auth.ProviderLink{Issuer: "https://accounts.google.com", Subject: "1098"}
	if u.UID != "u1" || u.Email != "a@example.com" || !u.EmailVerified || u.DisplayName != "Ada" || u.Anonymous ||
		!slices.Equal(u.Roles, []string{"editor"}) || u.Custom["tier"] != "gold" || u.Custom["roles"] != nil ||
		!slices.Equal(u.Providers, []auth.ProviderLink{fb, google}) || u.CreatedAt.UnixMilli() != 1700000000000 {
		t.Fatalf("u1 = %+v", u)
	}
	if !users[1].Anonymous || users[2].Anonymous || !users[2].Disabled {
		t.Fatalf("anonymous/disabled: %+v %+v", users[1], users[2])
	}
	if rep.PasswordHashesSkipped != 1 || rep.ProvidersSkipped["password"] != 1 ||
		rep.ProvidersSkipped["facebook.com"] != 1 || rep.ProvidersSkipped["phone"] != 0 {
		t.Fatalf("report = %+v", rep)
	}
	if _, _, err := auth.ParseFirebaseExport(strings.NewReader(sampleExport), ""); err == nil {
		t.Fatal("no project accepted")
	}
}

func TestImportIsIdempotentAndMerges(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	dir := e.svc.Dir
	users, rep, err := auth.ParseFirebaseExport(strings.NewReader(sampleExport), "acme-prod")
	if err != nil {
		t.Fatal(err)
	}

	dry, err := dir.Import(ctx, users, true, rep, importer)
	if err != nil || len(dry.Created) != 3 || !dry.DryRun {
		t.Fatalf("dry run: %+v, %v", dry, err)
	}
	if _, err := dir.Get(ctx, "u1"); err == nil {
		t.Fatal("dry run wrote a user")
	}

	got, err := dir.Import(ctx, users, false, nil, importer)
	if err != nil || len(got.Created) != 3 || len(got.Updated) != 0 || len(got.Conflicts) != 0 {
		t.Fatalf("import: %+v, %v", got, err)
	}
	u, err := dir.Get(ctx, "u1")
	if err != nil || u.DisplayName != "Ada" || !slices.Equal(u.Roles, []string{"editor"}) || len(u.Providers) != 2 {
		t.Fatalf("u1 = %+v, %v", u, err)
	}
	if owner, err := dir.ByProvider(ctx, auth.ProviderLink{Issuer: "https://accounts.google.com", Subject: "1098"}); err != nil || owner.UID != "u1" {
		t.Fatalf("google link: %+v, %v", owner, err)
	}

	again, err := dir.Import(ctx, users, false, nil, importer)
	if err != nil || len(again.Created) != 0 || len(again.Updated) != 0 || again.Unchanged != 3 {
		t.Fatalf("re-import: %+v, %v", again, err)
	}

	// A changed export updates; the anonymous user who linked Google upgrades.
	users[0].Roles = []string{"editor", "admin"}
	users[1].Anonymous, users[1].Email = false, "anon@example.com"
	upd, err := dir.Import(ctx, users, false, nil, importer)
	if err != nil || !slices.Equal(upd.Updated, []string{"u1", "anon1"}) || upd.Unchanged != 1 {
		t.Fatalf("update: %+v, %v", upd, err)
	}
	if a, _ := dir.Get(ctx, "anon1"); a.Anonymous || a.UpgradedAt == nil {
		t.Fatalf("anon1 not upgraded: %+v", a)
	}
}

func TestImportMergesPreservedSignInAndSkipsConflicts(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	dir := e.svc.Dir
	// Signed in through the seam before the import ran.
	e.signIn(200, e.fb.token(t, "early", "acme-firebase", nil))
	// A local user who owns a Google identity the export also names.
	kc := e.signIn(200, e.idp.token(t, "kc-9", "flyerbase-app", nil))

	rep, err := dir.Import(ctx, []auth.ImportUser{
		{UID: "early", Email: "early@example.com", Providers: []auth.ProviderLink{{Issuer: e.fb.srv.URL, Subject: "early"}}},
		{UID: "clash", Providers: []auth.ProviderLink{{Issuer: e.idp.srv.URL, Subject: "kc-9"}}},
		{UID: "a/b"},
	}, false, nil, importer)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rep.Updated, []string{"early"}) || len(rep.Created) != 0 || len(rep.Conflicts) != 2 {
		t.Fatalf("report: %+v", rep)
	}
	if !strings.Contains(rep.Conflicts[0].Reason, kc.UID) {
		t.Fatalf("conflict reason %q", rep.Conflicts[0].Reason)
	}
	if _, err := dir.Get(ctx, "clash"); err == nil {
		t.Fatal("a conflicting user was written")
	}
	u, _ := dir.Get(ctx, "early")
	if u.Email != "early@example.com" || len(u.Providers) != 1 {
		t.Fatalf("early = %+v", u)
	}
	// The merged user still signs in to the same uid.
	if tok := e.signIn(200, e.fb.token(t, "early", "acme-firebase", nil)); tok.UID != "early" {
		t.Fatalf("sign-in after import: %q", tok.UID)
	}
}

// `firebase auth:export` 16.0.1 writes a phone number and a password's hash, and
// names neither as a provider.
func TestImportFromTheFirebaseCLI(t *testing.T) {
	const export = `{"users": [
	  {"localId": "tel", "emailVerified": false, "phoneNumber": "+15550100", "disabled": false, "providerUserInfo": []},
	  {"localId": "both", "email": "ann@example.com", "phoneNumber": "+15550101", "providerUserInfo": [{"providerId": "google.com", "rawId": "g1"}]},
	  {"localId": "pwd", "email": "bo@example.com", "passwordHash": "aA==", "salt": "cw==", "providerUserInfo": []},
	  {"localId": "link", "email": "cy@example.com", "providerUserInfo": []},
	  {"localId": "twin1", "phoneNumber": "+15550102"}, {"localId": "twin2", "phoneNumber": "+15550102"},
	  {"localId": "odd", "phoneNumber": "5550103"},
	  {"localId": "ano", "providerUserInfo": []}]}`
	users, rep, err := auth.ParseFirebaseExport(strings.NewReader(export), "acme-prod")
	if err != nil || len(rep.ProvidersSkipped) != 0 {
		t.Fatal(rep, err)
	}
	phone := map[string]string{"tel": "+15550100", "both": "+15550101"}
	password := map[string]bool{"pwd": true, "link": true}
	for _, u := range users {
		var number string
		for _, l := range u.Providers {
			if l.Issuer == "phone" {
				number += l.Subject
			}
		}
		if number != phone[u.UID] {
			t.Errorf("%s has the number %q, want %q", u.UID, number, phone[u.UID])
		}
		if has := slices.Contains(u.Accounts, auth.ProviderAccount{ProviderID: "password", RawID: u.Email}); has != password[u.UID] {
			t.Errorf("%s signs in with a password: %v", u.UID, has)
		}
		if u.Anonymous != (u.UID == "ano") {
			t.Errorf("%s is anonymous: %v", u.UID, u.Anonymous)
		}
	}
	realm := auth.Realm{Issuer: "https://id.example.com/realms/acme", Aliases: map[string]string{"google.com": "google"}, Passwords: true}
	rep.Realm = realm.Link(users)
	if err := realm.WriteUsers(io.Discard, users, rep); err != nil {
		t.Fatal(err)
	}
	if r := rep.Realm; r.Users != 3 || r.Passwords != 1 || r.NewPassword != 1 || len(r.LeftOut["phone"]) != 2 {
		t.Errorf("the realm's report: %+v", r)
	}
}
