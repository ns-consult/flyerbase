package auth_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/event"
)

func readRealm(t *testing.T, file map[string]any, env map[string]string) *auth.RealmFile {
	t.Helper()
	b, err := json.Marshal(file)
	if err != nil {
		t.Fatal(err)
	}
	f, err := auth.ReadRealm(bytes.NewReader(b), func(n string) (string, bool) { v, ok := env[n]; return v, ok })
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func said(cs []auth.RealmChange) string {
	var out []string
	for _, c := range cs {
		out = append(out, strings.TrimSpace(c.Did+" "+c.What+" "+strings.Join(c.Fields, ",")))
	}
	return strings.Join(out, "\n")
}

// A realm made from a file, changed by it, and otherwise left alone.
func TestKeycloakRealmFromAFile(t *testing.T) {
	base := os.Getenv("FLYERBASE_TEST_KEYCLOAK")
	if base == "" {
		t.Skip("set FLYERBASE_TEST_KEYCLOAK to the URL of a Keycloak whose administrator is admin/admin")
	}
	k := &keycloak{t: t, base: strings.TrimSuffix(base, "/"), realm: "file-" + strings.ToLower(event.NewID())}
	made := false
	t.Cleanup(func() {
		if made {
			k.call("DELETE", "/"+k.realm, nil, nil)
		}
	})
	env := map[string]string{"GOOGLE_SECRET": "s1", "OPS_SECRET": "ops-secret"}
	file := func() map[string]any {
		return map[string]any{
			"realm": k.realm, "enabled": true, "displayName": "Acme", "bruteForceProtected": true, "failureFactor": 7,
			"attributes":   map[string]any{"acme.note": "one"},
			"clientScopes": []any{map[string]any{"name": "acme", "protocol": "openid-connect", "attributes": map[string]any{"include.in.token.scope": "false"}}},
			"roles":        map[string]any{"realm": []any{map[string]any{"name": "editor", "description": "May edit"}}},
			"clients": []any{
				map[string]any{
					"clientId": "web", "publicClient": true, "redirectUris": []any{"https://a.example/*", "https://b.example/*"},
					"attributes": map[string]any{"pkce.code.challenge.method": "S256"}, "defaultClientScopes": []any{"basic", "acme", "email"},
					"optionalClientScopes": []any{"profile"},
					"protocolMappers": []any{map[string]any{"name": "dept", "protocol": "openid-connect", "protocolMapper": "oidc-usermodel-attribute-mapper",
						"config": map[string]any{"user.attribute": "dept", "claim.name": "dept", "id.token.claim": "true", "jsonType.label": "String"}}},
				},
				map[string]any{"clientId": "ops", "secret": "${OPS_SECRET}", "serviceAccountsEnabled": true, "standardFlowEnabled": false,
					"defaultClientScopes": []any{"basic", "roles", "kc-admin-api"}},
			},
			"users": []any{map[string]any{"username": "service-account-ops", "serviceAccountClientId": "ops",
				"clientRoles": map[string]any{"realm-management": []any{"realm-admin"}}, "realmRoles": []any{"editor"}}},
			"identityProviders": []any{map[string]any{"alias": "google", "providerId": "google", "enabled": true,
				"config": map[string]any{"clientId": "g", "clientSecret": "${GOOGLE_SECRET}", "syncMode": "IMPORT"}}},
			"identityProviderMappers": []any{map[string]any{"name": "hd", "identityProviderAlias": "google", "identityProviderMapper": "google-user-attribute-mapper",
				"config": map[string]any{"syncMode": "INHERIT", "jsonField": "hd", "userAttribute": "hd"}}},
			"components": map[string]any{"org.keycloak.userprofile.UserProfileProvider": []any{map[string]any{"providerId": "declarative-user-profile",
				"config": map[string]any{"kc.user.profile.config": []any{`{"attributes":[{"name":"username"},{"name":"email"}],"unmanagedAttributePolicy":"ADMIN_EDIT"}`}}}}},
		}
	}
	admin := &auth.RealmAdmin{URL: k.base, User: "admin", Password: "admin"}
	sync := func(a *auth.RealmAdmin, f map[string]any, dry bool) string {
		t.Helper()
		cs, err := a.Sync(context.Background(), readRealm(t, f, env), dry)
		if err != nil {
			t.Fatalf("%v\n%s", err, said(cs))
		}
		return said(cs)
	}

	// A dry run makes nothing.
	if got := sync(admin, file(), true); !strings.HasPrefix(got, "created realm") || !strings.Contains(got, "created client web") {
		t.Fatalf("dry run: %s", got)
	}
	if res, err := http.Get(k.issuer()); err != nil || res.StatusCode != http.StatusNotFound {
		t.Fatalf("the dry run made the realm: %v %v", res, err)
	}

	made = true
	t.Log(sync(admin, file(), false))
	if got := sync(admin, file(), false); got != "" {
		t.Fatalf("the second time changed something: %s", got)
	}

	// All of it is there.
	var realm struct {
		Enabled       bool
		DisplayName   string
		FailureFactor int
		Attributes    map[string]string
	}
	k.call("GET", "/"+k.realm, nil, &realm)
	if !realm.Enabled || realm.DisplayName != "Acme" || realm.FailureFactor != 7 || realm.Attributes["acme.note"] != "one" {
		t.Fatalf("realm %+v", realm)
	}
	web := func() (c struct {
		ID, Name             string
		RedirectURIs         []string
		DefaultClientScopes  []string
		OptionalClientScopes []string
		ProtocolMappers      []struct {
			Name   string
			Config map[string]string
		}
	}) {
		cs := []json.RawMessage{}
		k.call("GET", "/"+k.realm+"/clients?clientId=web", nil, &cs)
		if err := json.Unmarshal(cs[0], &c); err != nil {
			t.Fatal(err)
		}
		slices.Sort(c.DefaultClientScopes)
		return c
	}
	if c := web(); !slices.Equal(c.DefaultClientScopes, []string{"acme", "basic", "email"}) || !slices.Equal(c.OptionalClientScopes, []string{"profile"}) ||
		len(c.ProtocolMappers) != 1 || len(c.RedirectURIs) != 2 {
		t.Fatalf("client %+v", c)
	}

	// Somebody uses it, and somebody changed things by hand that the file doesn't name.
	k.call("POST", "/"+k.realm+"/users", map[string]any{"username": "ana", "email": "ana@example.com", "enabled": true}, nil)
	ana := k.user("ana")["id"]
	id := web().ID
	k.call("PUT", "/"+k.realm+"/clients/"+id, map[string]any{"clientId": "web", "name": "By hand"}, nil)
	k.call("POST", "/"+k.realm+"/clients", map[string]any{"clientId": "extra"}, nil)

	f := file()
	f["failureFactor"], f["attributes"] = 9, map[string]any{"acme.other": "two"}
	c := f["clients"].([]any)[0].(map[string]any)
	c["redirectUris"] = []any{"https://b.example/*", "https://c.example/*"}
	c["defaultClientScopes"], c["optionalClientScopes"] = []any{"basic", "profile"}, []any{"email"}
	c["protocolMappers"].([]any)[0].(map[string]any)["config"].(map[string]any)["claim.name"] = "department"
	f["users"].([]any)[0].(map[string]any)["realmRoles"] = []any{}
	f["identityProviders"].([]any)[0].(map[string]any)["displayName"] = "Google"
	want := `updated client web redirectUris,mapper dept,defaultClientScopes,optionalClientScopes
not in the file client extra
updated service account of ops -editor
updated provider google displayName
updated realm attributes.acme.other,failureFactor`
	if got := sync(admin, f, true); got != want {
		t.Fatalf("dry run:\n%s", got)
	}
	if got := web().RedirectURIs; slices.Contains(got, "https://c.example/*") {
		t.Fatal("the dry run changed the client")
	}
	// This time as the realm's own client, which has the secret of the file and the role.
	ops := &auth.RealmAdmin{URL: k.base, ClientID: "ops", ClientSecret: "ops-secret"}
	if got := sync(ops, f, false); got != want {
		t.Fatalf("changed:\n%s", got)
	}
	if got := sync(ops, f, false); got != "not in the file client extra" {
		t.Fatalf("again:\n%s", got)
	}
	now := web()
	slices.Sort(now.RedirectURIs)
	if now.ID != id || now.Name != "By hand" || !slices.Equal(now.RedirectURIs, []string{"https://b.example/*", "https://c.example/*"}) ||
		!slices.Equal(now.DefaultClientScopes, []string{"basic", "profile"}) || !slices.Equal(now.OptionalClientScopes, []string{"email"}) ||
		now.ProtocolMappers[0].Config["claim.name"] != "department" || now.ProtocolMappers[0].Config["user.attribute"] != "dept" {
		t.Fatalf("client %+v", now)
	}
	k.call("GET", "/"+k.realm, nil, &realm)
	if realm.FailureFactor != 9 || realm.Attributes["acme.note"] != "one" || realm.Attributes["acme.other"] != "two" {
		t.Fatalf("realm %+v", realm)
	}
	if k.user("ana")["id"] != ana {
		t.Fatal("ana is somebody else now")
	}

	// A setting that Keycloak doesn't know is an error, not silence.
	f["failureFacter"] = 3
	if _, err := ops.Sync(context.Background(), readRealm(t, f, env), false); err == nil || !strings.Contains(err.Error(), "failureFacter") {
		t.Fatalf("a setting that isn't one: %v", err)
	}
}

// The realms that are in this repository, over themselves: importing one and applying it is the same.
func TestKeycloakRealmFilesOfTheRepository(t *testing.T) {
	k := newKeycloak(t)
	admin := &auth.RealmAdmin{URL: k.base, User: "admin", Password: "admin"}
	for _, name := range []string{"testdata/password-realm.json", "../../deploy/identity/demo-dev-realm.json"} {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		b = bytes.ReplaceAll(bytes.ReplaceAll(b, []byte("${GOOGLE_CLIENT_ID}"), []byte("id")), []byte("${GOOGLE_CLIENT_SECRET}"), []byte("s"))
		var file map[string]any
		if err := json.Unmarshal(b, &file); err != nil {
			t.Fatal(err)
		}
		realm := "repo-" + strings.ToLower(event.NewID())
		file["realm"] = realm
		k.call("POST", "", file, nil)
		t.Cleanup(func() { k.call("DELETE", "/"+url.PathEscape(realm), nil, nil) })
		for range 2 {
			cs, err := admin.Sync(context.Background(), readRealm(t, file, nil), false)
			if err != nil || len(cs) > 0 {
				t.Errorf("%s: %v\n%s", name, err, said(cs))
			}
		}
	}
}

func TestReadRealmRefuses(t *testing.T) {
	for file, want := range map[string]string{
		`{"realm":"a","groups":[]}`:                                                            "groups",
		`{"realm":"a","users":[{"username":"ana"}]}`:                                           "ana is a person",
		`{"realm":"a","components":{"org.keycloak.keys.KeyProvider":[]}}`:                      "KeyProvider",
		`{"realm":"a","roles":{"client":{}}}`:                                                  "roles.client",
		`{"realm":"a","roles":{"realm":[{"name":"x","composite":true}]}}`:                      "composite",
		`{"realm":"a","clients":[{"clientId":"x"},{"clientId":"x"}]}`:                          "twice",
		`{"realm":"a","clients":[{"name":"x"}]}`:                                               "clientId",
		`{"realm":"a","clientScopeMappings":{"b":[{"clientScope":"x"}]}}`:                      "clientScope",
		`{"realm":"a","clients":[{"clientId":"x","secret":"${B_SECRET}","name":"${A_NAME}"}]}`: "not set: A_NAME, B_SECRET",
		`{"realm":"master"}`: "master",
		`{"enabled":true}`:   "name",
		`[]`:                 "realm",
	} {
		_, err := auth.ReadRealm(strings.NewReader(file), func(string) (string, bool) { return "", false })
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", file, err)
		}
	}
	// A name of Keycloak's own isn't a variable.
	if _, err := auth.ReadRealm(strings.NewReader(`{"realm":"a","displayName":"${client_account}"}`), func(string) (string, bool) { return "", false }); err != nil {
		t.Error(err)
	}
}
