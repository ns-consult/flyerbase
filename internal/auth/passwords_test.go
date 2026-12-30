package auth_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/event"
)

// The example of github.com/firebase/scrypt: user1password with this salt has
// this hash.
const (
	signerKey     = "jxspr8Ki0RYycVU8zykbdLGjFQ3McFUH0uiiTvC8pVMXAn210wjLNmdZJzxUECKbm0QsEmYUSDzZvpjeJ9WmXA=="
	saltSeparator = "Bw=="
	knownSalt     = "42xEC+ixf3L2lw=="
	knownHash     = "lSrfV15cpx95/sZS2W9c9Kp6i/LVgQNDNC/qzrCnh1SAyZvqmZqAjTdn3aoItz+VHjoZilo78198JAdRuid5lQ=="
	knownPassword = "user1password"
)

var passwordExport = fmt.Sprintf(`{"users": [
  {"localId": "Uid1", "email": "Ann@example.com", "emailVerified": true, "passwordHash": %[1]q, "salt": %[2]q,
   "customAttributes": "{\"roles\":[\"editor\"]}", "providerUserInfo": [{"providerId": "password", "rawId": "ann@example.com"}]},
  {"localId": "Uid2", "email": "bo@example.com", "passwordHash": %[3]q, "salt": %[4]q,
   "providerUserInfo": [{"providerId": "password", "rawId": "bo@example.com"}]},
  {"localId": "cut", "email": "cy@example.com", "passwordHash": "UkVEQUNURUQ=", "salt": %[2]q,
   "providerUserInfo": [{"providerId": "password", "rawId": "cy@example.com"}]},
  {"localId": "md5", "email": "di@example.com", "passwordHash": "aA==",
   "providerUserInfo": [{"providerId": "password", "rawId": "di@example.com"}]},
  {"localId": "off", "email": "ed@example.com", "disabled": true, "passwordHash": %[1]q, "salt": %[2]q,
   "providerUserInfo": [{"providerId": "password", "rawId": "ed@example.com"}]}
]}`, knownHash, knownSalt, strings.NewReplacer("+", "-", "/", "_").Replace(knownHash), strings.TrimRight(strings.NewReplacer("+", "-", "/", "_").Replace(knownSalt), "="))

func realmWithPasswords(t *testing.T, e *env, issuer string, passwords bool) (*auth.ImportReport, []byte) {
	t.Helper()
	users, rep, err := auth.ParseFirebaseExport(strings.NewReader(passwordExport), "acme-prod")
	if err != nil {
		t.Fatal(err)
	}
	realm := auth.Realm{Issuer: issuer, Passwords: passwords}
	rep.Realm = realm.Link(users)
	if rep, err = e.svc.Dir.Import(t.Context(), users, false, rep, importer); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if err := realm.WriteUsers(&b, users, rep); err != nil {
		t.Fatal(err)
	}
	return rep, b.Bytes()
}

// The report says whose password comes along, whose doesn't and why, and the
// file has hashes only if they were asked for.
func TestImportSaysWhosePasswordsComeAlong(t *testing.T) {
	e := setup(t)
	rep, file := realmWithPasswords(t, e, "https://id.example.com/realms/acme", true)
	if rep.Realm.Users != 5 || rep.Realm.Passwords != 3 || rep.Realm.NewPassword != 2 || rep.PasswordHashesSkipped != 2 {
		t.Errorf("counts: %+v, %+v", rep, rep.Realm)
	}
	why := map[string]string{}
	for reason, uids := range rep.PasswordHashesUnusable {
		why[strings.Join(uids, ",")] = reason
	}
	if len(why) != 2 || !strings.Contains(why["cut"], "may not read") || !strings.Contains(why["md5"], "no salt") {
		t.Errorf("reasons: %v", rep.PasswordHashesUnusable)
	}
	if n := bytes.Count(file, []byte("flyerbase_firebase_hash")); n != 3 {
		t.Errorf("%d hashes in the file", n)
	}
	rep, file = realmWithPasswords(t, e, "https://id.example.com/realms/other", false)
	if rep.Realm.Passwords != 0 || rep.PasswordHashesSkipped != 5 || rep.Realm.NewPassword != 5 || bytes.Contains(file, []byte("firebase_hash")) {
		t.Errorf("without asking for them: %+v, %+v\n%s", rep, rep.Realm, file)
	}
}

func TestPasswordsAreOffWithoutConfig(t *testing.T) {
	e := setup(t)
	e.call("/v1/accounts:signInWithPassword", 404, nil, "", `{"email":"ann@example.com","password":"user1password"}`)
	admin := e.workload(sa4)
	e.call("/v1/accounts:setPassword", 404, nil, admin, `{"uid":"x","password":"user1password"}`)
}

func TestPasswordConfig(t *testing.T) {
	const up = `{"issuer":"https://id.example/realms/a","audience":"fb","kind":"user"}`
	for cfg, ok := range map[string]bool{
		`{"upstreams":[` + up + `],"passwords":{"issuer":"https://id.example/realms/a","clientId":"fb","clientSecretFile":"s"}}`:                                                                                    true,
		`{"upstreams":[` + up + `],"passwords":{"issuer":"https://id.example/realms/a","clientId":"web","clientSecretFile":"s"}}`:                                                                                   false,
		`{"upstreams":[` + up + `],"passwords":{"issuer":"https://id.example/realms/b","clientId":"fb","clientSecretFile":"s"}}`:                                                                                    false,
		`{"upstreams":[` + up + `],"passwords":{"issuer":"https://id.example/realms/a","clientId":"fb"}}`:                                                                                                           false,
		`{"upstreams":[` + up + `],"passwords":{"issuer":"https://id.example","clientId":"fb","clientSecretFile":"s"}}`:                                                                                             false,
		`{"upstreams":[{"issuer":"https://id.example/realms/a","audience":"fb","kind":"user","preserveSubject":true}],"passwords":{"issuer":"https://id.example/realms/a","clientId":"fb","clientSecretFile":"s"}}`: false,
	} {
		f := filepath.Join(t.TempDir(), "c.json")
		if err := os.WriteFile(f, []byte(cfg), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := auth.LoadConfig(f); (err == nil) != ok {
			t.Errorf("%s: %v", cfg, err)
		}
	}
}

// keycloak is a realm of a real Keycloak (FLYERBASE_TEST_KEYCLOAK, whose first
// administrator is admin with the password admin), set up as the docs say.
type keycloak struct {
	t     *testing.T
	base  string
	realm string
}

func (k *keycloak) issuer() string { return k.base + "/realms/" + k.realm }

func (k *keycloak) call(method, path string, body any, out any) {
	k.t.Helper()
	form := url.Values{"grant_type": {"password"}, "client_id": {"admin-cli"}, "username": {"admin"}, "password": {"admin"}}
	res, err := http.PostForm(k.base+"/realms/master/protocol/openid-connect/token", form)
	if err != nil {
		k.t.Fatal(err)
	}
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.NewDecoder(res.Body).Decode(&tok)
	_ = res.Body.Close()
	var b []byte
	switch body := body.(type) {
	case nil:
	case []byte:
		b = body
	default:
		b, _ = json.Marshal(body)
	}
	req, _ := http.NewRequest(method, k.base+"/admin/realms"+path, bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	req.Header.Set("Content-Type", "application/json")
	if res, err = http.DefaultClient.Do(req); err != nil {
		k.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	raw, _ := io.ReadAll(res.Body)
	if res.StatusCode/100 != 2 {
		k.t.Fatalf("%s %s: %s %s", method, path, res.Status, raw)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			k.t.Fatal(err)
		}
	}
}

func newKeycloak(t *testing.T) *keycloak {
	t.Helper()
	base := os.Getenv("FLYERBASE_TEST_KEYCLOAK")
	if base == "" {
		t.Skip("set FLYERBASE_TEST_KEYCLOAK to the URL of a Keycloak whose administrator is admin/admin")
	}
	k := &keycloak{t: t, base: strings.TrimSuffix(base, "/"), realm: "pw-" + strings.ToLower(event.NewID())}
	b, err := os.ReadFile("testdata/password-realm.json")
	if err != nil {
		t.Fatal(err)
	}
	var realm map[string]any
	if err := json.Unmarshal(b, &realm); err != nil {
		t.Fatal(err)
	}
	realm["realm"] = k.realm
	k.call("POST", "", realm, nil)
	t.Cleanup(func() { k.call("DELETE", "/"+k.realm, nil, nil) })
	return k
}

func (k *keycloak) user(name string) map[string]any {
	k.t.Helper()
	var us []map[string]any
	k.call("GET", "/"+k.realm+"/users?exact=true&briefRepresentation=false&username="+url.QueryEscape(name), nil, &us)
	if len(us) != 1 {
		k.t.Fatalf("%d users %s", len(us), name)
	}
	return us[0]
}

// hashedBy is the algorithm of a user's password in the realm, or "".
func (k *keycloak) hashedBy(name string) string {
	k.t.Helper()
	var creds []struct{ Type, CredentialData string }
	k.call("GET", "/"+k.realm+"/users/"+k.user(name)["id"].(string)+"/credentials", nil, &creds)
	for _, c := range creds {
		var d struct{ Algorithm string }
		if c.Type == "password" && json.Unmarshal([]byte(c.CredentialData), &d) == nil {
			return d.Algorithm
		}
	}
	return ""
}

func withPasswords(t *testing.T, tries int) (*env, *keycloak) {
	t.Helper()
	k := newKeycloak(t)
	e := setup(t)
	_, file := realmWithPasswords(t, e, k.issuer(), true)
	k.call("POST", "/"+k.realm+"/partialImport", file, nil)
	dir := t.TempDir()
	write := func(name, s string) string {
		f := filepath.Join(dir, name)
		if err := os.WriteFile(f, []byte(s+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return f
	}
	var err error
	e.svc.Passwords, err = auth.NewPasswords(&auth.PasswordConfig{
		Issuer: k.issuer(), ClientID: "flyerbase-auth", ClientSecretFile: write("secret", "change-me"), AttemptsPerMinute: tries,
		FirebaseHash: &auth.FirebaseHash{SignerKeyFile: write("key", signerKey), SaltSeparator: saltSeparator, Rounds: 8, MemCost: 14},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.svc.Upstream.Upstreams = append(e.svc.Upstream.Upstreams, auth.Upstream{Issuer: k.issuer(), Audience: "flyerbase-auth", Kind: auth.KindUser})
	return e, k
}

func (e *env) password(want int, email, password string) *auth.Token {
	e.t.Helper()
	b, _ := json.Marshal(map[string]string{"email": email, "password": password})
	return e.call("/v1/accounts:signInWithPassword", want, nil, "", string(b))
}

// TestKeycloakFirebasePassword: whoever has a Firebase hash signs in with the
// same password as the same user, and from then on the realm's own hash counts.
func TestKeycloakFirebasePassword(t *testing.T) {
	e, k := withPasswords(t, 100)
	if k.hashedBy("ann@example.com") != "" {
		t.Fatal("the realm has a password already")
	}
	if tok := e.password(200, "ann@example.com", knownPassword); tok.UID != "Uid1" || tok.RefreshToken == "" {
		t.Errorf("signed in as %+v", tok)
	} else if c, _ := payload(t, tok.AccessToken); !slices.Equal(c.Roles, []string{"editor"}) {
		t.Errorf("roles %v", c.Roles)
	}
	if alg := k.hashedBy("ann@example.com"); alg != "argon2" {
		t.Errorf("the realm keeps the password with %q", alg)
	}
	if a := k.user("ann@example.com")["attributes"]; a != nil {
		t.Errorf("the Firebase hash is still there: %v", a)
	}
	// The user as it was, but for the hash.
	if u := k.user("ann@example.com"); u["email"] != "ann@example.com" || u["emailVerified"] != true || u["enabled"] != true {
		t.Errorf("the realm's user is now %v", u)
	}
	// Through the realm alone now, and with the address in any case.
	e.svc.Passwords = withoutHash(t, k)
	if tok := e.password(200, "ANN@example.com", knownPassword); tok.UID != "Uid1" {
		t.Errorf("the second time as %s", tok.UID)
	}
	e.password(401, "bo@example.com", knownPassword) // whose hash nobody checks now
}

func withoutHash(t *testing.T, k *keycloak) *auth.Passwords {
	t.Helper()
	f := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(f, []byte("change-me"), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := auth.NewPasswords(&auth.PasswordConfig{Issuer: k.issuer(), ClientID: "flyerbase-auth", ClientSecretFile: f, AttemptsPerMinute: 100})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// refusal is the whole answer to a sign-in, and how long it took.
func (e *env) refusal(email, password string) (string, time.Duration) {
	e.t.Helper()
	b, _ := json.Marshal(map[string]string{"email": email, "password": password})
	start := time.Now()
	res, err := http.Post(e.api.URL+"/v1/accounts:signInWithPassword", "application/json", bytes.NewReader(b))
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	raw, _ := io.ReadAll(res.Body)
	return res.Status + " " + string(raw), time.Since(start)
}

func TestKeycloakRefusalsAreAlike(t *testing.T) {
	e, k := withPasswords(t, 100)
	e.password(200, "ann@example.com", knownPassword)
	want, _ := e.refusal("nobody@example.com", "wrong-one")
	if !strings.HasPrefix(want, "401 ") {
		t.Fatalf("an unknown address: %s", want)
	}
	for _, c := range [][2]string{{"ann@example.com", "wrong-one"}, {"bo@example.com", "wrong-one"}, {"cy@example.com", knownPassword},
		{"md5", "REDACTED"}, {"ed@example.com", knownPassword}, {"nobody@example.com", knownPassword}} {
		got, took := e.refusal(c[0], c[1])
		if got != want || took < e.svc.Passwords.Floor {
			t.Errorf("%s: %s after %v, want %s", c[0], got, took, want)
		}
	}
	if k.hashedBy("bo@example.com") != "" || k.hashedBy("ed@example.com") != "" {
		t.Error("a wrong password or a blocked user's got into the realm")
	}
}

// TestKeycloakLocksGuessing: after a few wrong tries the right password is
// refused too, also one that is still a Firebase hash.
func TestKeycloakLocksGuessing(t *testing.T) {
	e, k := withPasswords(t, 100)
	e.svc.Passwords.Floor = 1100 * time.Millisecond // or the realm sees a machine at once
	for range 5 {
		e.password(401, "bo@example.com", "wrong-one")
	}
	e.password(401, "bo@example.com", knownPassword)
	if k.hashedBy("bo@example.com") != "" {
		t.Error("a locked account got its password")
	}
	k.call("DELETE", "/"+k.realm+"/attack-detection/brute-force/users/"+k.user("bo@example.com")["id"].(string), nil, nil)
	if tok := e.password(200, "bo@example.com", knownPassword); tok.UID != "Uid2" {
		t.Errorf("after the lock as %s", tok.UID)
	}
}

func TestKeycloakTriesOfAnAddress(t *testing.T) {
	e, _ := withPasswords(t, 2)
	e.svc.Passwords.Floor = 0
	for _, email := range []string{"nobody@example.com", "ann@example.com"} {
		e.password(401, email, "wrong-one")
		e.password(401, strings.ToUpper(email), "wrong-two")
		e.password(429, email, knownPassword)
	}
}

func TestKeycloakChangePassword(t *testing.T) {
	e, k := withPasswords(t, 100)
	change := func(want int, bearer, from, to string) *auth.Token {
		t.Helper()
		b, _ := json.Marshal(map[string]string{"currentPassword": from, "newPassword": to})
		return e.call("/v1/accounts:changePassword", want, nil, bearer, string(b))
	}
	tok := e.password(200, "ann@example.com", knownPassword)
	other := e.password(200, "ann@example.com", knownPassword)
	change(401, tok.AccessToken, "wrong-one", "brand-new-1")
	change(400, tok.AccessToken, knownPassword, "short")
	change(401, "", knownPassword, "brand-new-1")
	change(403, e.workload(sa4), knownPassword, "brand-new-1")
	minted, err := e.svc.MintToken(t.Context(), &auth.Claims{Claims: jwt.Claims{Subject: "exporter"}, Kind: auth.KindWorkload, Roles: []string{auth.AdminRole}}, auth.MintRequest{UID: "Uid1"})
	if err != nil {
		t.Fatal(err)
	}
	change(403, minted.AccessToken, knownPassword, "brand-new-1")
	google := e.signIn(200, e.idp.token(t, "someone", "flyerbase-app", nil))
	change(400, google.AccessToken, knownPassword, "brand-new-1")

	fresh := change(200, tok.AccessToken, knownPassword, "brand-new-1")
	if fresh.UID != "Uid1" {
		t.Errorf("changed as %s", fresh.UID)
	}
	refresh := func(want int, rt string) {
		t.Helper()
		e.call("/v1/token", want, url.Values{"grant_type": {auth.GrantRefresh}, "refresh_token": {rt}}, "", "")
	}
	refresh(200, fresh.RefreshToken)
	refresh(401, other.RefreshToken)
	refresh(401, tok.RefreshToken)
	change(401, other.AccessToken, "brand-new-1", "another-new-1") // a token from before
	e.password(401, "ann@example.com", knownPassword)
	e.password(200, "ann@example.com", "brand-new-1")

	// With a hash from Firebase still, by somebody who came in another way.
	bo, err := e.svc.Dir.Get(t.Context(), "Uid2")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Dir.Link(t.Context(), bo.UID, auth.ProviderLink{Issuer: e.idp.srv.URL, Subject: "bo"}, "", importer); err != nil {
		t.Fatal(err)
	}
	change(200, e.signIn(200, e.idp.token(t, "bo", "flyerbase-app", nil)).AccessToken, knownPassword, "bo-is-new-here")
	e.password(401, "bo@example.com", knownPassword)
	e.password(200, "bo@example.com", "bo-is-new-here")
	if k.user("bo@example.com")["attributes"] != nil {
		t.Error("the old hash is still there")
	}
}

func TestKeycloakServerSetsPassword(t *testing.T) {
	e, k := withPasswords(t, 100)
	set := func(want int, bearer, uid, password string) {
		t.Helper()
		b, _ := json.Marshal(map[string]string{"uid": uid, "password": password})
		e.call("/v1/accounts:setPassword", want, nil, bearer, string(b))
	}
	admin := e.workload(sa4)
	ann := e.password(200, "ann@example.com", knownPassword)
	set(403, ann.AccessToken, "Uid1", "from-the-server")
	set(403, e.workload(sa3), "Uid1", "from-the-server")
	set(404, admin, "nobody", "from-the-server")
	set(400, admin, "Uid1", "short")
	set(200, admin, "Uid1", "from-the-server")
	e.call("/v1/token", 401, url.Values{"grant_type": {auth.GrantRefresh}, "refresh_token": {ann.RefreshToken}}, "", "")
	e.password(401, "ann@example.com", knownPassword)
	e.password(200, "ann@example.com", "from-the-server")
	// Somebody whose hash is still Firebase's, and somebody who had none.
	set(200, admin, "Uid2", "from-the-server")
	e.password(401, "bo@example.com", knownPassword)
	e.password(200, "bo@example.com", "from-the-server")
	if k.user("bo@example.com")["attributes"] != nil {
		t.Error("the old hash is still there")
	}
	set(200, admin, "cut", "from-the-server")
	if tok := e.password(200, "cy@example.com", "from-the-server"); tok.UID != "cut" {
		t.Errorf("signed in as %s", tok.UID)
	}
}

// Whoever got a new password from the realm itself can't use the old one, though
// the realm knows nothing of the hash.
func TestKeycloakNewPasswordWins(t *testing.T) {
	e, k := withPasswords(t, 100)
	k.call("PUT", "/"+k.realm+"/users/"+k.user("bo@example.com")["id"].(string)+"/reset-password",
		map[string]any{"type": "password", "value": "from-their-email", "temporary": false}, nil)
	e.password(401, "bo@example.com", knownPassword)
	e.password(200, "bo@example.com", "from-their-email")
}

// A blocking hook has its say, as at every sign-in.
func TestKeycloakPasswordRunsHooks(t *testing.T) {
	e, _ := withPasswords(t, 100)
	e.hook = func(w http.ResponseWriter, _ auth.HookRequest) { w.WriteHeader(http.StatusForbidden) }
	e.password(403, "ann@example.com", knownPassword)
}

// Erasure deletes users with a client that is set up in the same way.
func TestKeycloakDeleteUser(t *testing.T) {
	k := newKeycloak(t)
	k.call("POST", "/"+k.realm+"/users", map[string]any{"username": "ann", "enabled": true}, nil)
	admin := &auth.KeycloakAdmin{Issuer: k.issuer(), ClientID: "flyerbase-auth", ClientSecret: "change-me"}
	id := k.user("ann")["id"].(string)
	for range 2 { // the second time they are gone already
		if err := admin.DeleteUser(t.Context(), id); err != nil {
			t.Fatal(err)
		}
	}
	var us []any
	if k.call("GET", "/"+k.realm+"/users?username=ann", nil, &us); len(us) != 0 {
		t.Error("they are still there")
	}
}
