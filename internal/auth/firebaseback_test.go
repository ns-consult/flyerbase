package auth_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/auth"
)

// firebaseProject is a Firebase project's users.
type firebaseProject interface {
	export() string                  // `firebase auth:export --format=json`
	load(file string)                // `firebase auth:import`
	google(sub, email string) string // who signs in with this Google account
	reset(email, password string) string
}

// fakeProject replaces users as a whole, like Firebase.
type fakeProject struct {
	t     *testing.T
	users map[string]map[string]any
}

func (p *fakeProject) export() string {
	list := []any{}
	for _, u := range p.users {
		list = append(list, u)
	}
	b, _ := json.Marshal(map[string]any{"users": list})
	return string(b)
}

func (p *fakeProject) load(file string) {
	p.t.Helper()
	for _, u := range usersOf(p.t, file) {
		p.users[u["localId"].(string)] = u
	}
}

func (p *fakeProject) google(sub, _ string) string {
	for uid, u := range p.users {
		list, _ := u["providerUserInfo"].([]any)
		for _, a := range list {
			if a := a.(map[string]any); a["providerId"] == "google.com" && a["rawId"] == sub {
				return uid
			}
		}
	}
	return "somebody new"
}

func (p *fakeProject) reset(email, _ string) string {
	for uid, u := range p.users {
		if u["email"] == email {
			return uid
		}
	}
	return "nobody"
}

func usersOf(t *testing.T, file string) map[string]map[string]any {
	t.Helper()
	var f struct{ Users []map[string]any }
	if err := json.Unmarshal([]byte(file), &f); err != nil {
		t.Fatalf("%v in %s", err, file)
	}
	out := map[string]map[string]any{}
	for _, u := range f.Users {
		out[u["localId"].(string)] = u
	}
	return out
}

// emulatedProject is a project of the Firebase Auth emulator, with the code of
// Firebase's command line tool.
type emulatedProject struct {
	t           *testing.T
	host, tools string
	id          string
}

func (p *emulatedProject) cli(what, stdin string) string {
	p.t.Helper()
	cmd := exec.Command("node", "../../test/firebase-auth/users.cjs", what, p.id)
	cmd.Env = append(os.Environ(), "FIREBASE_AUTH_EMULATOR_HOST="+p.host, "FIREBASE_TOOLS="+p.tools)
	cmd.Stdin = strings.NewReader(stdin)
	var out, errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errs
	if err := cmd.Run(); err != nil {
		p.t.Fatalf("%s: %v\n%s", what, err, errs.String())
	}
	return out.String()
}

func (p *emulatedProject) export() string   { return p.cli("export", "") }
func (p *emulatedProject) load(file string) { p.cli("import", file) }

func (p *emulatedProject) post(path string, body map[string]any) map[string]any {
	p.t.Helper()
	b, _ := json.Marshal(body)
	resp, err := http.Post("http://"+p.host+"/identitytoolkit.googleapis.com/v1/"+path+"?key=any", "application/json", bytes.NewReader(b))
	if err != nil {
		p.t.Fatal(err)
	}
	return p.answer(resp)
}

func (p *emulatedProject) answer(resp *http.Response) map[string]any {
	p.t.Helper()
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	b, _ := io.ReadAll(resp.Body)
	if err := json.Unmarshal(b, &out); err != nil || resp.StatusCode != 200 {
		p.t.Fatalf("the emulator: %d %s", resp.StatusCode, b)
	}
	return out
}

func (p *emulatedProject) google(sub, email string) string {
	idToken := fmt.Sprintf(`{"sub":%q,"email":%q,"email_verified":true}`, sub, email)
	out := p.post("accounts:signInWithIdp", map[string]any{
		"postBody": url.Values{"providerId": {"google.com"}, "id_token": {idToken}}.Encode(), "requestUri": "http://localhost",
	})
	return fmt.Sprint(out["localId"])
}

func (p *emulatedProject) reset(email, password string) string {
	p.post("accounts:sendOobCode", map[string]any{"requestType": "PASSWORD_RESET", "email": email})
	resp, err := http.Get("http://" + p.host + "/emulator/v1/projects/" + p.id + "/oobCodes")
	if err != nil {
		p.t.Fatal(err)
	}
	codes := p.answer(resp)["oobCodes"].([]any)
	p.post("accounts:resetPassword", map[string]any{"oobCode": codes[len(codes)-1].(map[string]any)["oobCode"], "newPassword": password})
	return fmt.Sprint(p.post("accounts:signInWithPassword", map[string]any{"email": email, "password": password})["localId"])
}

func TestWayBackToFirebase(t *testing.T) {
	t.Run("stand-in", func(t *testing.T) {
		wayBack(t, &fakeProject{t: t, users: map[string]map[string]any{}}, "acme-prod")
	})
	t.Run("emulator", func(t *testing.T) {
		// Requests without a project, such as a sign-in, are for the emulator's own.
		p := &emulatedProject{t: t, host: os.Getenv("FIREBASE_AUTH_EMULATOR_HOST"), tools: os.Getenv("FIREBASE_TOOLS"), id: "demo-acme"}
		if p.host == "" || p.tools == "" {
			t.Skip("set FIREBASE_AUTH_EMULATOR_HOST to a Firebase Auth emulator and FIREBASE_TOOLS to an installed firebase-tools")
		}
		req, _ := http.NewRequest(http.MethodDelete, "http://"+p.host+"/emulator/v1/projects/"+p.id+"/accounts", nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		p.answer(resp)
		wayBack(t, p, p.id)
	})
}

// wayBack moves a project's users to a Keycloak realm, changes them there, and
// goes back.
func wayBack(t *testing.T, fb firebaseProject, project string) {
	e := setup(t)
	ctx, dir := t.Context(), e.svc.Dir
	fb.load(`{"users": [
	  {"localId": "ann", "email": "ann@example.com", "emailVerified": true, "createdAt": "1700000000000", "photoUrl": "https://example.com/a.png",
	   "providerUserInfo": [{"providerId": "google.com", "rawId": "g-ann"}, {"providerId": "facebook.com", "rawId": "f-ann"}]},
	  {"localId": "bo", "email": "bo@example.com", "emailVerified": true, "createdAt": "1700000000001", "customAttributes": "{\"roles\":[\"editor\"],\"tier\":\"gold\"}",
	   "providerUserInfo": [{"providerId": "google.com", "rawId": "g-bo"}]},
	  {"localId": "kim", "phoneNumber": "+15550100", "createdAt": "1700000000002"},
	  {"localId": "gone", "email": "gone@example.com", "createdAt": "1700000000003"}]}`)

	// There: the realm signs them in from now on.
	identities := map[string]string{} // of the realm's users, as the admin API has them
	kc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/openid-connect/token") {
			_, _ = w.Write([]byte(`{"access_token": "admin"}`))
			return
		}
		id, ok := strings.CutPrefix(r.URL.Path, "/admin/realms/acme/users/")
		id, ok2 := strings.CutSuffix(id, "/federated-identity")
		if s := identities[id]; ok && ok2 && s != "" {
			_, _ = w.Write([]byte(s))
			return
		}
		w.WriteHeader(404)
	}))
	t.Cleanup(kc.Close)
	issuer := kc.URL + "/realms/acme"
	aliases := map[string]string{"google.com": "google"}
	e.svc.Upstream.Upstreams = append(e.svc.Upstream.Upstreams,
		auth.Upstream{Issuer: issuer, Audience: "app", JWKSURL: e.idp.srv.URL + "/certs", Kind: auth.KindUser},
		auth.Upstream{Issuer: auth.FirebaseIssuer(project), Audience: project, JWKSURL: e.fb.srv.URL + "/certs", Kind: auth.KindUser, PreserveSubject: true})
	inRealm := func(sub, email string) string {
		return e.signIn(200, e.idp.token(t, sub, "app", map[string]any{"iss": issuer, "email": email, "email_verified": true})).UID
	}
	take := func(file string, opts auth.ImportOptions, realm *auth.Realm) *auth.ImportReport {
		t.Helper()
		users, rep, err := auth.ParseFirebaseExport(strings.NewReader(file), project)
		if err != nil {
			t.Fatal(err)
		}
		if realm != nil {
			rep.Realm = realm.Link(users)
		}
		if rep, err = dir.ImportWith(ctx, users, opts, rep, importer); err != nil || len(rep.Conflicts) > 0 {
			t.Fatal(rep, err)
		}
		return rep
	}
	take(fb.export(), auth.ImportOptions{}, &auth.Realm{Issuer: issuer, Aliases: aliases})

	identities["kc-zoe"] = `[{"identityProvider": "google", "userId": "g-zoe", "userName": "zoe"}, {"identityProvider": "corp", "userId": "77", "userName": "zoe"}]`
	zoe, pat := inRealm("kc-zoe", "zoe@example.com"), inRealm("kc-pat", "pat@example.com")
	if _, err := dir.SetClaims(ctx, zoe, []string{"author"}, nil, importer); err != nil {
		t.Fatal(err)
	}
	if _, err := dir.SetClaims(ctx, "bo", []string{"admin"}, map[string]any{"limit": json.Number("9007199254740991")}, importer); err != nil {
		t.Fatal(err)
	}
	if _, err := dir.SetDisabled(ctx, "bo", true, importer); err != nil {
		t.Fatal(err)
	}
	if _, err := dir.EraseUser(ctx, "gone", importer, 0); err != nil {
		t.Fatal(err)
	}

	// And back.
	way := func() auth.FirebaseWay {
		return auth.FirebaseWay{Old: strings.NewReader(fb.export()), Realm: &auth.KeycloakAdmin{Issuer: issuer}, Aliases: aliases}
	}
	var file bytes.Buffer
	rep, err := dir.ExportFirebase(ctx, &file, way())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Users != 3 || rep.Unchanged != 2 || !slices.Equal(rep.NewPassword, []string{pat}) || !slices.Equal(rep.Deleted, []string{"gone"}) ||
		len(rep.LeftOut) != 1 || !slices.Equal(rep.LeftOut["corp in the realm"], []string{zoe}) || len(rep.Refused)+len(rep.NoWayIn)+rep.OnlyInFirebase != 0 {
		t.Errorf("report %+v\n%s", rep, file.String())
	}
	if got := take(file.String(), auth.ImportOptions{KeepAccess: true}, nil); len(got.Created)+len(got.Access) != 0 {
		t.Errorf("linking them again: %+v", got)
	}
	fb.load(file.String())

	now := usersOf(t, fb.export())
	claims := func(uid string) string { s, _ := now[uid]["customAttributes"].(string); return s }
	if u := now[zoe]; u["email"] != "zoe@example.com" || u["emailVerified"] != true || u["disabled"] == true || claims(zoe) != `{"roles":["author"]}` {
		t.Errorf("zoe in Firebase: %v", u)
	}
	if u := now["bo"]; u["disabled"] != true || u["createdAt"] != "1700000000001" || claims("bo") != `{"limit":9007199254740991,"roles":["admin"]}` {
		t.Errorf("bo in Firebase: %v", u)
	}
	if u := now["ann"]; u["photoUrl"] != "https://example.com/a.png" || len(u["providerUserInfo"].([]any)) != 2 {
		t.Errorf("ann in Firebase: %v", u)
	}

	// They sign in there, and with that here, as who they were.
	back := func(want int, uid string) {
		t.Helper()
		if tok := e.signIn(want, fbToken(t, e.fb, project, uid, nil)); want == 200 && tok.UID != uid {
			t.Errorf("%s came back as %s", uid, tok.UID)
		}
	}
	for sub, uid := range map[string]string{"g-zoe": zoe, "g-ann": "ann"} {
		if got := fb.google(sub, uid+"@example.com"); got != uid {
			t.Errorf("%s signs in to Firebase as %s", uid, got)
		}
		back(200, uid)
	}
	if got := fb.reset("pat@example.com", "a new password"); got != pat {
		t.Errorf("pat signs in to Firebase as %s", got)
	}
	back(200, pat)
	back(200, "kim")
	back(403, "bo")
	if u, err := dir.Get(ctx, zoe); err != nil || !slices.Equal(u.Roles, []string{"author"}) {
		t.Errorf("zoe here: %+v, %v", u, err)
	}
}

func TestExportForFirebase(t *testing.T) {
	e := setup(t)
	ctx, dir := t.Context(), e.svc.Dir
	hash := `"passwordHash": "aGFzaA==", "salt": "c2FsdA=="`
	google := `"providerUserInfo": [{"providerId": "google.com", "rawId": "g-%s"}]`
	old := `{"users": [
	  {"localId": "a-keeps", "email": "a@example.com", ` + hash + `, "mfaInfo": [{"mfaEnrollmentId": "m"}], "lastSignedInAt": "1700000000009"},
	  {"localId": "b-new-password", "email": "b@example.com", "emailVerified": true, ` + hash + `, "providerUserInfo": [{"providerId": "github.com", "rawId": "h"}]},
	  {"localId": "c-same", "email": "C@example.com", "disabled": false, ` + hash + `, "customAttributes": "{ \"a\": 1.0 }"},
	  {"localId": "d-unlinked", "email": "d@example.com", ` + fmt.Sprintf(google, "d") + `},
	  {"localId": "only-there", "email": "z@example.com"}]}`
	users, rep, err := auth.ParseFirebaseExport(strings.NewReader(`{"users": [
	  {"localId": "a-keeps", "email": "a@example.com", "customAttributes": "{\"x\":\"<&>\"}"},
	  {"localId": "b-new-password", "email": "b@example.com", "emailVerified": true},
	  {"localId": "c-same", "email": "c@example.com", "customAttributes": "{\"a\":1}"},
	  {"localId": "d-unlinked", "email": "d@example.com"},
	  {"localId": "e-anonymous"},
	  {"localId": "f-reserved", "email": "f@example.com", "customAttributes": "{\"sub\":\"x\"}"},
	  {"localId": "g-long", "email": "g@example.com", "customAttributes": "{\"x\":\"`+strings.Repeat("y", 1000)+`\"}"},
	  {"localId": "h-twin", "email": "twin@example.com"}, {"localId": "i-twin", "email": "Twin@example.com"},
	  {"localId": "j-saml", "providerUserInfo": [{"providerId": "google.com", "rawId": "g-j"}]}]}`), "acme-prod")
	if err != nil {
		t.Fatal(err)
	}
	for i := range users {
		if users[i].UID == "j-saml" { // somebody who is only at a provider that Firebase doesn't know
			users[i].Providers = []auth.ProviderLink{{Issuer: "https://sso.example.com", Subject: "j"}}
		}
	}
	if _, err := dir.Import(ctx, users, false, rep, importer); err != nil {
		t.Fatal(err)
	}
	if _, err := dir.SignOut(ctx, "b-new-password", time.Now, importer); err != nil {
		t.Fatal(err)
	}

	var file bytes.Buffer
	got, err := dir.ExportFirebase(ctx, &file, auth.FirebaseWay{Old: strings.NewReader(old)})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Refused) != 4 || !strings.Contains(got.Refused[0].Reason, "no claim sub") || !strings.Contains(got.Refused[1].Reason, "Firebase takes 1000") ||
		got.Refused[2].Reason != "2 users have the email twin@example.com" || got.Refused[3].UID != "i-twin" {
		t.Errorf("refused: %+v", got.Refused)
	}
	got.Refused = nil
	want := &auth.FirebaseReport{
		Users: 5, Unchanged: 1, Passwords: 1, NewPassword: []string{"b-new-password", "d-unlinked"}, NoWayIn: []string{"j-saml"}, Deleted: []string{}, OnlyInFirebase: 1,
		LeftOut: map[string][]string{"github.com": {"b-new-password"}, "google.com": {"d-unlinked"}, "https://sso.example.com": {"j-saml"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("report\n%+v, want\n%+v", got, want)
	}
	in := usersOf(t, file.String())
	if a := in["a-keeps"]; a["passwordHash"] != "aGFzaA==" || a["salt"] != "c2FsdA==" || a["mfaInfo"] == nil || a["lastSignedInAt"] != "1700000000009" || a["customAttributes"] != `{"x":"<&>"}` {
		t.Errorf("a: %v", a)
	}
	if b := in["b-new-password"]; b["passwordHash"] != nil || b["salt"] != nil || b["providerUserInfo"] != nil {
		t.Errorf("b was signed out everywhere, and has %v", b)
	}
	if len(in) != 5 || in["e-anonymous"] == nil || in["c-same"] != nil {
		t.Errorf("in the file: %v", in)
	}

	for name, old := range map[string]string{
		"no export":      `{}`,
		"a part":         `{"users": [{"localId": "a"}`,
		"hashes hidden":  `{"users": [{"localId": "a", "passwordHash": "UkVEQUNURUQ="}]}`,
		"somebody blank": `{"users": [{"email": "a@example.com"}]}`,
	} {
		if _, err := dir.ExportFirebase(ctx, io.Discard, auth.FirebaseWay{Old: strings.NewReader(old)}); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestExportForFirebaseNeedsTheRealm(t *testing.T) {
	e := setup(t)
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500) }))
	defer down.Close()
	issuer := down.URL + "/realms/acme"
	u := &auth.User{UID: "a", Email: "a@example.com", Providers: []auth.ProviderLink{{Issuer: issuer, Subject: "kc-a"}}}
	if err := e.svc.Dir.Create(t.Context(), u, importer); err != nil {
		t.Fatal(err)
	}
	way := auth.FirebaseWay{Old: strings.NewReader(`{"users": []}`), Realm: &auth.KeycloakAdmin{Issuer: issuer}}
	if _, err := e.svc.Dir.ExportFirebase(t.Context(), io.Discard, way); err == nil || !strings.Contains(err.Error(), "user a: ") {
		t.Errorf("the realm doesn't answer: %v", err)
	}
}

// A real realm says which Google account somebody has there.
func TestKeycloakWayBackToFirebase(t *testing.T) {
	k := newKeycloak(t)
	e := setup(t)
	k.call("POST", "/"+k.realm+"/identity-provider/instances", map[string]any{
		"alias": "google", "providerId": "google", "enabled": true, "config": map[string]any{"clientId": "c", "clientSecret": "s"},
	}, nil)
	k.call("POST", "/"+k.realm+"/users", map[string]any{"username": "zoe", "email": "zoe@example.com", "enabled": true}, nil)
	id := k.user("zoe")["id"].(string)
	k.call("POST", "/"+k.realm+"/users/"+id+"/federated-identity/google", map[string]any{"userId": "g-zoe", "userName": "zoe@example.com"}, nil)
	for uid, sub := range map[string]string{"zoe": id, "left": "00000000-0000-4000-8000-000000000000"} {
		u := &auth.User{UID: uid, Email: uid + "@example.com", Providers: []auth.ProviderLink{{Issuer: k.issuer(), Subject: sub}}}
		if err := e.svc.Dir.Create(t.Context(), u, importer); err != nil {
			t.Fatal(err)
		}
	}
	var file bytes.Buffer
	rep, err := e.svc.Dir.ExportFirebase(t.Context(), &file, auth.FirebaseWay{
		Old:   strings.NewReader(`{"users": []}`),
		Realm: &auth.KeycloakAdmin{Issuer: k.issuer(), ClientID: "flyerbase-auth", ClientSecret: "change-me"}, Aliases: map[string]string{"google.com": "google"},
	})
	if err != nil || rep.Users != 2 || !slices.Equal(rep.NewPassword, []string{"left"}) {
		t.Fatalf("%+v, %v", rep, err)
	}
	want := []any{map[string]any{"providerId": "google.com", "rawId": "g-zoe"}}
	if got := usersOf(t, file.String())["zoe"]["providerUserInfo"]; !reflect.DeepEqual(got, want) {
		t.Errorf("zoe has %v", got)
	}
}
