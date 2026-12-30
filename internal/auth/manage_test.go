package auth_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/event"
)

// manage calls accounts:{verb} as an admin workload, and fails the test if the
// answer isn't want: a status, and the error's code after it if there is one.
func (e *env) manage(want, verb, body string) map[string]any {
	e.t.Helper()
	status, out, _ := e.post("/v1/accounts:"+verb, e.workload(sa4), body)
	got := fmt.Sprint(status)
	if code, _ := out["error"].(string); code != "" {
		got += " " + code
	}
	if got != want {
		e.t.Fatalf("%s %.200s: %s %.200s, want %s", verb, body, got, fmt.Sprint(out), want)
	}
	return out
}

// events are the types of a user's identity events.
func (e *env) events(uid string) []string {
	e.t.Helper()
	st, err := e.js.Stream(e.t.Context(), e.svc.Dir.Stream())
	if err != nil {
		e.t.Fatal(err)
	}
	info, err := st.Info(e.t.Context())
	if err != nil {
		e.t.Fatal(err)
	}
	var types []string
	for seq := info.State.FirstSeq; seq <= info.State.LastSeq; seq++ {
		m, err := st.GetMsg(e.t.Context(), seq)
		if err != nil {
			continue // erased
		}
		var ev event.Event
		if json.Unmarshal(m.Data, &ev) == nil && ev.Subject == "users/"+uid && strings.Contains(m.Subject, ".auth.user.") {
			types = append(types, strings.TrimPrefix(ev.Type, event.TypePrefix+"auth.v1."))
		}
	}
	return types
}

func (e *env) google(sub, email string, verified bool) string {
	return e.idp.token(e.t, sub, "flyerbase-app", map[string]any{"email": email, "email_verified": verified})
}

// Whoever a server created gets their uid when a provider vouches for the
// address, with the claims that were set before.
func TestCreatedUserSignsInThroughAProvider(t *testing.T) {
	e := setup(t)
	out := e.manage("200", "create", `{"uid":"Chosen-1","email":"Ann@example.com","emailVerified":true,"displayName":"Ann Lee","roles":["editor"],"claims":{"team":"red"}}`)
	if out["uid"] != "Chosen-1" || out["email"] != "Ann@example.com" || out["emailVerified"] != true || out["displayName"] != "Ann Lee" ||
		out["anonymous"] != false || fmt.Sprint(out["roles"], out["claims"]) != "[editor] map[team:red]" {
		t.Errorf("created %v", out)
	}
	if got := e.events("Chosen-1"); !slices.Equal(got, []string{"userCreated"}) {
		t.Errorf("events %v", got)
	}
	if tok := e.signIn(200, e.google("stranger", "ann@example.com", false)); tok.UID == "Chosen-1" {
		t.Error("an address that the provider doesn't vouch for opened the account")
	}
	tok := e.signIn(200, e.google("g-ann", "ann@example.com", true))
	c, _ := payload(t, tok.AccessToken)
	if tok.UID != "Chosen-1" || !slices.Equal(c.Roles, []string{"editor"}) || c.Custom["team"] != "red" {
		t.Errorf("signed in as %s with %v %v", tok.UID, c.Roles, c.Custom)
	}
	if tok := e.signIn(200, e.google("g-ann", "ann@example.com", true)); tok.UID != "Chosen-1" {
		t.Errorf("the second time as %s", tok.UID)
	}
	// With preserveSubject the uid is the provider's.
	fb := e.fb.token(t, "fb-uid", "acme-firebase", map[string]any{"email": "ann@example.com", "email_verified": true})
	if tok := e.signIn(200, fb); tok.UID != "fb-uid" {
		t.Errorf("with preserveSubject as %s", tok.UID)
	}
	made := e.manage("200", "create", `{}`)
	if uid, _ := made["uid"].(string); len(uid) < 10 {
		t.Errorf("a uid of the server's: %v", made)
	}
}

func TestCreateRefuses(t *testing.T) {
	e := setup(t)
	e.manage("200", "create", `{"uid":"one","email":"one@example.com"}`)
	e.user(auth.User{Email: "old@example.com"}) // has no claim to the address
	for body, want := range map[string]string{
		`{"uid":"one","email":"two@example.com"}`:             "409 uid_already_in_use",
		`{"uid":"two","email":"ONE@example.com"}`:             "409 email_already_in_use",
		`{"email":"Old@example.com"}`:                         "409 email_already_in_use",
		`{"uid":"a/b"}`:                                       "400 invalid_request",
		`{"email":"nothing"}`:                                 "400 invalid_request",
		`{"emailVerified":true}`:                              "400 invalid_request",
		`{"password":"long-enough"}`:                          "400 invalid_request",
		`{"email":"p@example.com","password":"long-enough"}`:  "404 not_offered",
		`{"email":"p@example.com","phone":"+4512345678"}`:     "400 invalid_request",
		`{"displayName":"` + strings.Repeat("x", 1025) + `"}`: "400 invalid_request",
	} {
		e.manage(want, "create", body)
	}
	// What was refused has taken neither the uid nor the address.
	e.manage("200", "create", `{"uid":"two","email":"two@example.com"}`)
}

// Of many at once for one address, one gets it.
func TestCreateAtOnce(t *testing.T) {
	e := setup(t)
	admin := e.workload(sa4)
	var wg sync.WaitGroup
	got := make([]int, 8)
	for i := range got {
		wg.Go(func() { got[i], _, _ = e.post("/v1/accounts:create", admin, `{"email":"ann@example.com"}`) })
	}
	wg.Wait()
	slices.Sort(got)
	if got[0] != 200 || got[1] != 409 || got[7] != 409 {
		t.Errorf("answers %v", got)
	}
}

func TestOnlyAnAdminWorkloadManagesUsers(t *testing.T) {
	e := setup(t)
	e.manage("200", "create", `{"uid":"one"}`)
	user := e.call("/v1/accounts:signInAnonymously", 200, nil, "", "").AccessToken
	for _, verb := range []string{"create", "update", "unlink", "delete", "updateClaims", "list"} {
		for who, want := range map[string]int{"": 401, "nonsense": 401, user: 403, e.workload(sa3): 403} {
			if status, out, _ := e.post("/v1/accounts:"+verb, who, `{"uid":"one"}`); status != want {
				t.Errorf("%s: %d %v, want %d", verb, status, out, want)
			}
		}
		if verb != "create" && verb != "list" {
			e.manage("400 invalid_request", verb, `{"uid":""}`)
		}
	}
	e.manage("404 not_found", "update", `{"uid":"nobody","displayName":"x"}`)
	e.manage("404 not_found", "delete", `{"uid":"nobody"}`)
	e.manage("404 not_found", "updateClaims", `{"uid":"nobody","remove":["x"]}`)
	e.manage("404 not_found", "unlink", `{"uid":"nobody","provider":{"issuer":"a","sub":"b"}}`)
}

func TestUpdateUser(t *testing.T) {
	e := setup(t)
	e.manage("200", "create", `{"uid":"ann","email":"ann@example.com","emailVerified":true,"displayName":"Ann","roles":["editor"],"claims":{"n":12345678901234567890}}`)
	e.manage("200", "create", `{"uid":"bo","email":"bo@example.com"}`)
	out := e.manage("200", "update", `{"uid":"ann","email":"new@example.com","displayName":""}`)
	if out["email"] != "new@example.com" || out["emailVerified"] != false || out["displayName"] != "" {
		t.Errorf("updated %v", out)
	}
	if got := e.events("ann"); !slices.Equal(got, []string{"userCreated", "userUpdated"}) {
		t.Errorf("events %v", got)
	}
	if _, raw := e.raw("lookup", `{"uid":"ann"}`); !strings.Contains(raw, "12345678901234567890") || !strings.Contains(raw, "editor") {
		t.Errorf("roles and claims are now %s", raw)
	}
	e.manage("409 email_already_in_use", "update", `{"uid":"ann","email":"BO@example.com","displayName":"x"}`)
	e.manage("400 invalid_request", "update", `{"uid":"ann"}`)
	e.manage("400 invalid_request", "update", `{"uid":"ann","email":""}`)
	e.manage("404 not_offered", "update", `{"uid":"ann","password":"long-enough"}`)
	if got := len(e.events("ann")); got != 2 {
		t.Errorf("%d events after refusals", got)
	}
	e.manage("200", "update", `{"uid":"ann","email":"new@example.com"}`) // nothing new
	if got := len(e.events("ann")); got != 2 {
		t.Errorf("%d events after a change that is none", got)
	}
	// The old address is free, and the new one opens the account.
	e.manage("200", "create", `{"uid":"cy","email":"ann@example.com"}`)
	e.manage("200", "update", `{"uid":"ann","emailVerified":true}`)
	if tok := e.signIn(200, e.google("g-new", "new@example.com", true)); tok.UID != "ann" {
		t.Errorf("the new address opens %s", tok.UID)
	}
	if tok := e.signIn(200, e.google("g-cy", "ann@example.com", true)); tok.UID != "cy" {
		t.Errorf("the old address opens %s", tok.UID)
	}
	// What a server says of the address stays, whatever the provider has.
	e.manage("200", "update", `{"uid":"ann","email":"third@example.com"}`)
	e.signIn(200, e.google("g-new", "new@example.com", true))
	if u, _ := e.svc.Dir.Get(t.Context(), "ann"); u.Email != "third@example.com" || u.EmailVerified {
		t.Errorf("after a sign-in %+v", u)
	}
}

func (e *env) raw(verb, body string) (int, string) {
	e.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, e.api.URL+"/v1/accounts:"+verb, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+e.workload(sa4))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var raw json.RawMessage
	_ = json.NewDecoder(res.Body).Decode(&raw)
	return res.StatusCode, string(raw)
}

func TestUnlinkProvider(t *testing.T) {
	e := setup(t)
	uid := e.signIn(200, e.google("g-ann", "ann@example.com", true)).UID
	provider := fmt.Sprintf(`{"issuer":%q,"sub":"g-ann"}`, e.idp.srv.URL)
	out := e.manage("200", "unlink", `{"uid":"`+uid+`","provider":`+provider+`}`)
	if p, _ := out["providers"].([]any); len(p) != 0 {
		t.Errorf("providers %v", p)
	}
	if got := e.events(uid); got[len(got)-1] != "userUpdated" {
		t.Errorf("events %v", got)
	}
	e.signIn(403, e.google("g-ann", "ann@example.com", true))
	e.manage("404 not_linked", "unlink", `{"uid":"`+uid+`","provider":`+provider+`}`)

	out = e.manage("200", "create", `{"uid":"bo","email":"bo@example.com"}`)
	address, _ := json.Marshal(out["providers"].([]any)[0])
	e.manage("400 invalid_request", "unlink", `{"uid":"bo","provider":`+string(address)+`}`)
}

// A deleted account leaves its address and providers free, also one that was
// taken off it before.
func TestDeleteUser(t *testing.T) {
	e := setup(t)
	e.manage("200", "create", `{"uid":"ann","email":"ann@example.com","emailVerified":true}`)
	old := e.signIn(200, e.google("g-ann", "ann@example.com", true))
	e.signIn(200, e.google("g-two", "ann@example.com", true))
	e.manage("200", "unlink", fmt.Sprintf(`{"uid":"ann","provider":{"issuer":%q,"sub":"g-two"}}`, e.idp.srv.URL))
	e.manage("200", "delete", `{"uid":"ann"}`)
	if got := e.events("ann"); got[len(got)-1] != "userDeleted" {
		t.Errorf("events %v", got)
	}
	e.call("/v1/token", 401, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {old.RefreshToken}}, "", "")
	e.manage("404 not_found", "delete", `{"uid":"ann"}`)
	e.manage("409 uid_already_in_use", "create", `{"uid":"ann"}`)
	for _, sub := range []string{"g-ann", "g-two"} {
		if tok := e.signIn(200, e.google(sub, sub+"@example.com", true)); tok.UID == "ann" {
			t.Errorf("%s opens the deleted account", sub)
		}
	}
	e.manage("200", "create", `{"uid":"ann2","email":"ann@example.com"}`)
}

func TestListUsersInPages(t *testing.T) {
	e := setup(t)
	if out := e.manage("200", "list", `{}`); len(out["users"].([]any)) != 0 || out["nextPageToken"] != nil {
		t.Errorf("nobody: %v", out)
	}
	for i := range 7 {
		e.manage("200", "create", fmt.Sprintf(`{"uid":"u%d","displayName":"n%d"}`, i, i))
	}
	e.manage("200", "delete", `{"uid":"u3"}`)
	var got []string
	next, pages := "", 0
	for {
		out := e.manage("200", "list", `{"pageSize":2,"pageToken":"`+next+`"}`)
		for _, u := range out["users"].([]any) {
			u := u.(map[string]any)
			got = append(got, fmt.Sprint(u["uid"], u["displayName"]))
			if len(u) != 10 {
				t.Errorf("fields %v", u)
			}
		}
		// Somebody who changes meanwhile comes once all the same.
		e.manage("200", "update", fmt.Sprintf(`{"uid":"u0","displayName":"p%d"}`, pages))
		e.manage("200", "update", fmt.Sprintf(`{"uid":"u6","displayName":"p%d"}`, pages))
		pages++
		if next, _ = out["nextPageToken"].(string); next == "" {
			break
		}
	}
	if want := []string{"u0n0", "u1n1", "u2n2", "u4n4", "u5n5", "u6p1"}; !slices.Equal(got, want) {
		t.Errorf("listed %v, want %v", got, want)
	}
	for _, bad := range []string{`{"pageSize":1001}`, `{"pageSize":-1}`, `{"pageToken":"x"}`, `{"pageToken":"0"}`} {
		e.manage("400 invalid_request", "list", bad)
	}
	if out := e.manage("200", "list", `{"pageToken":"999999"}`); len(out["users"].([]any)) != 0 {
		t.Errorf("behind the end: %v", out)
	}
}

func TestUpdateClaims(t *testing.T) {
	e := setup(t)
	e.manage("200", "create", `{"uid":"ann","roles":["editor"],"claims":{"big":12345678901234567890,"teams":["a"],"old":1}}`)
	if status, raw := e.raw("updateClaims", `{"uid":"ann","set":{"teams":["a","b"]},"remove":["old","never"],"if":{"teams":["a"],"new":null}}`); status != 200 ||
		raw != `{"claims":{"big":12345678901234567890,"teams":["a","b"]},"uid":"ann"}` {
		t.Errorf("%d %s", status, raw)
	}
	e.manage("409 stale_claims", "updateClaims", `{"uid":"ann","set":{"teams":["a","c"]},"if":{"teams":["a"]}}`)
	e.manage("409 stale_claims", "updateClaims", `{"uid":"ann","set":{"x":1},"if":{"teams":null}}`)
	e.manage("409 stale_claims", "updateClaims", `{"uid":"ann","set":{"x":1},"if":{"x":0}}`)
	e.manage("409 stale_claims", "updateClaims", `{"uid":"ann","set":{"x":1},"if":{"big":12345678901234567891}}`)
	e.manage("400 invalid_request", "updateClaims", `{"uid":"ann"}`)
	e.manage("400 invalid_request", "updateClaims", `{"uid":"ann","set":{"x":1},"remove":["x"]}`)
	e.manage("400 invalid_request", "updateClaims", `{"uid":"ann","set":{"x":"`+strings.Repeat("x", 60<<10)+`","y":"`+strings.Repeat("y", 5<<10)+`"}}`) // the body
	e.manage("200", "updateClaims", `{"uid":"ann","set":{"x":"`+strings.Repeat("x", 60<<10)+`"}}`)
	e.manage("400 invalid_request", "updateClaims", `{"uid":"ann","set":{"y":"`+strings.Repeat("y", 10<<10)+`"}}`)
	e.manage("200", "updateClaims", `{"uid":"ann","remove":["x","big","teams"]}`)
	if u, _ := e.svc.Dir.Get(t.Context(), "ann"); len(u.Custom) != 0 || !slices.Equal(u.Roles, []string{"editor"}) {
		t.Errorf("left with %v %v", u.Roles, u.Custom)
	}
	if got := len(e.events("ann")); got != 4 {
		t.Errorf("%d events", got)
	}
	// Many at once, each a claim of its own: none is lost.
	admin := e.workload(sa4)
	var wg sync.WaitGroup
	for i := range 5 {
		wg.Go(func() {
			if status, out, _ := e.post("/v1/accounts:updateClaims", admin, fmt.Sprintf(`{"uid":"ann","set":{"c%d":true}}`, i)); status != 200 {
				t.Errorf("%d %v", status, out)
			}
		})
	}
	wg.Wait()
	if u, _ := e.svc.Dir.Get(t.Context(), "ann"); len(u.Custom) != 5 {
		t.Errorf("claims %v", u.Custom)
	}
}

// An email link opens the account that a server made for the address, and
// nobody else's comes to be.
func TestCreatedUserOpensAnEmailLink(t *testing.T) {
	l := withLinks(t, nil)
	l.manage("200", "create", `{"uid":"ann","email":"ann@example.com"}`)
	if tok := l.open(200, "ann@example.com", l.link("ann@example.com")); tok.UID != "ann" {
		t.Errorf("signed in as %s", tok.UID)
	}
	if u := l.stored("ann"); !u.EmailVerified || len(u.Providers) != 1 {
		t.Errorf("stored %+v", u)
	}
	l.manage("409 email_already_in_use", "create", `{"email":"ann@example.com"}`)
	if tok := l.signIn(200, l.google("g-ann", "ann@example.com", true)); tok.UID != "ann" {
		t.Errorf("then through a provider as %s", tok.UID)
	}
}

// realm is as much of a Keycloak realm as managing users needs. It refuses
// passwords that begin with "weak".
type realm struct {
	*httptest.Server
	mu    sync.Mutex
	users map[string]map[string]any
	pass  map[string]string
	// fail, if it returns a status, is the answer instead.
	fail func(method, path string) int
}

func withRealm(t *testing.T) (*env, *realm) {
	t.Helper()
	e := setup(t)
	r := &realm{users: map[string]map[string]any{}, pass: map[string]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /realms/acme/protocol/openid-connect/token", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"tok"}`))
	})
	const users = " /admin/realms/acme/users"
	taken := func(u map[string]any, but string) bool {
		for id, other := range r.users {
			if id != but && (strings.EqualFold(other["email"].(string), u["email"].(string)) || other["username"] == u["username"]) {
				return true
			}
		}
		return false
	}
	mux.HandleFunc("POST"+users, func(w http.ResponseWriter, req *http.Request) {
		var u map[string]any
		_ = json.NewDecoder(req.Body).Decode(&u)
		if taken(u, "") {
			w.WriteHeader(409)
			return
		}
		u["id"] = event.NewID()
		r.users[u["id"].(string)] = u
		w.WriteHeader(201)
	})
	mux.HandleFunc("GET"+users, func(w http.ResponseWriter, req *http.Request) {
		found := []map[string]any{}
		for _, u := range r.users {
			for _, by := range []string{"username", "email"} {
				if q := req.URL.Query().Get(by); q != "" && strings.EqualFold(u[by].(string), q) {
					found = append(found, u)
				}
			}
		}
		_ = json.NewEncoder(w).Encode(found)
	})
	mux.HandleFunc("GET"+users+"/{id}", func(w http.ResponseWriter, req *http.Request) {
		if u := r.users[req.PathValue("id")]; u != nil {
			_ = json.NewEncoder(w).Encode(u)
			return
		}
		w.WriteHeader(404)
	})
	mux.HandleFunc("PUT"+users+"/{id}", func(w http.ResponseWriter, req *http.Request) {
		var u map[string]any
		_ = json.NewDecoder(req.Body).Decode(&u)
		if taken(u, req.PathValue("id")) {
			w.WriteHeader(409)
			return
		}
		r.users[req.PathValue("id")] = u
		w.WriteHeader(204)
	})
	mux.HandleFunc("DELETE"+users+"/{id}", func(w http.ResponseWriter, req *http.Request) {
		delete(r.users, req.PathValue("id"))
		delete(r.pass, req.PathValue("id"))
		w.WriteHeader(204)
	})
	mux.HandleFunc("PUT"+users+"/{id}/reset-password", func(w http.ResponseWriter, req *http.Request) {
		var c struct{ Value string }
		_ = json.NewDecoder(req.Body).Decode(&c)
		if strings.HasPrefix(c.Value, "weak") {
			w.WriteHeader(400)
			return
		}
		r.pass[req.PathValue("id")] = c.Value
		w.WriteHeader(204)
	})
	mux.HandleFunc("POST"+users+"/{id}/logout", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.fail != nil {
			if status := r.fail(req.Method, strings.TrimPrefix(req.URL.Path, "/admin/realms/acme")); status != 0 {
				w.WriteHeader(status)
				return
			}
		}
		mux.ServeHTTP(w, req)
	}))
	t.Cleanup(r.Close)
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("s"), 0o600); err != nil {
		t.Fatal(err)
	}
	var err error
	if e.svc.Passwords, err = auth.NewPasswords(&auth.PasswordConfig{Issuer: r.URL + "/realms/acme", ClientID: "fb", ClientSecretFile: secret}); err != nil {
		t.Fatal(err)
	}
	return e, r
}

// state is each account in the realm: address, password and whether it is on.
func (r *realm) state() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for id, u := range r.users {
		out = append(out, fmt.Sprint(u["email"], " ", r.pass[id], " ", u["enabled"]))
	}
	slices.Sort(out)
	return strings.Join(out, ", ")
}

func (r *realm) failing(method, suffix string, status int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.fail = func(m, path string) int {
		if m == method && strings.HasSuffix(path, suffix) {
			return status
		}
		return 0
	}
}

func (r *realm) works() { r.mu.Lock(); r.fail = nil; r.mu.Unlock() }

// A create that fails halfway leaves nothing in either store, so that the same
// call works afterwards.
func TestCreateFailsHalfway(t *testing.T) {
	const ann = `{"uid":"ann","email":"ann@example.com","password":"long-enough"}`
	for _, c := range []struct{ method, suffix, want string }{
		{"POST", "/users", "500 server_error"},
		{"PUT", "/reset-password", "500 server_error"},
	} {
		e, r := withRealm(t)
		r.failing(c.method, c.suffix, 503)
		e.manage(c.want, "create", ann)
		if got := r.state(); got != "" {
			t.Errorf("%s: left in the realm: %s", c.suffix, got)
		}
		if got := e.events("ann"); len(got) != 0 {
			t.Errorf("%s: events %v", c.suffix, got)
		}
		r.works()
		e.manage("200", "create", ann)
		if got := r.state(); got != "ann@example.com long-enough true" {
			t.Errorf("%s: then %s", c.suffix, got)
		}
	}
	e, r := withRealm(t)
	e.manage("400 weak_password", "create", strings.Replace(ann, "long-enough", "weak-one", 1))
	if got := r.state(); got != "" {
		t.Errorf("a refused password left %s", got)
	}
	// At the last step the user is there. The password given again does it.
	r.failing("PUT", "", 503)
	r.mu.Lock()
	r.fail = func(m, path string) int {
		if m == "PUT" && !strings.HasSuffix(path, "/reset-password") {
			return 503
		}
		return 0
	}
	r.mu.Unlock()
	e.manage("502 password_pending", "create", ann)
	r.works()
	e.manage("409 uid_already_in_use", "create", ann)
	e.manage("200", "update", `{"uid":"ann","password":"another-one"}`)
	if got := r.state(); got != "ann@example.com another-one true" {
		t.Errorf("in the end %s", got)
	}
}

// What a process that died left in the realm is replaced, and nobody's account
// is.
func TestCreateFindsAnAccountInTheRealm(t *testing.T) {
	e, r := withRealm(t)
	r.users["left"] = map[string]any{"id": "left", "username": "x", "email": "ann@example.com", "enabled": false}
	r.users["theirs"] = map[string]any{"id": "theirs", "username": "y", "email": "bo@example.com", "enabled": true}
	e.manage("200", "create", `{"uid":"ann","email":"ann@example.com","password":"long-enough"}`)
	e.manage("409 email_already_in_use", "create", `{"uid":"bo","email":"bo@example.com","password":"long-enough"}`)
	if got := r.state(); got != "ann@example.com long-enough true, bo@example.com  true" {
		t.Errorf("the realm has %s", got)
	}
	// One that is switched off, but somebody's.
	r.users["theirs"]["enabled"] = false
	e.user(auth.User{UID: "cy", Providers: []auth.ProviderLink{{Issuer: r.URL + "/realms/acme", Subject: "theirs"}}})
	e.manage("409 email_already_in_use", "create", `{"uid":"bo","email":"bo@example.com","password":"long-enough"}`)
}

func TestUpdateReachesTheRealm(t *testing.T) {
	e, r := withRealm(t)
	e.manage("200", "create", `{"uid":"ann","email":"ann@example.com","password":"long-enough"}`)
	e.manage("200", "create", `{"uid":"bo","email":"bo@example.com"}`)
	e.manage("200", "update", `{"uid":"ann","email":"new@example.com","displayName":"Ann","password":"second-one"}`)
	if got := e.events("ann"); !slices.Equal(got, []string{"userCreated", "userUpdated"}) {
		t.Errorf("events %v", got)
	}
	if u, _ := e.svc.Dir.Get(t.Context(), "ann"); u.ValidSince == nil {
		t.Error("not signed out by a new password")
	}
	if got := r.state(); got != "new@example.com second-one true" {
		t.Errorf("the realm has %s", got)
	}
	// A refused password takes the address back too, in both.
	e.manage("400 weak_password", "update", `{"uid":"ann","email":"third@example.com","password":"weak-one"}`)
	r.failing("PUT", "/reset-password", 503)
	e.manage("500 server_error", "update", `{"uid":"ann","email":"third@example.com","password":"third-one"}`)
	r.works()
	if u, _ := e.svc.Dir.Get(t.Context(), "ann"); u.Email != "new@example.com" || r.state() != "new@example.com second-one true" {
		t.Errorf("after refusals %s, and %s in the realm", u.Email, r.state())
	}
	e.manage("200", "create", `{"uid":"cy","email":"third@example.com"}`)
	// A first password for somebody who has none.
	e.manage("200", "update", `{"uid":"bo","password":"bos-first"}`)
	if got := r.state(); got != "bo@example.com bos-first true, new@example.com second-one true" {
		t.Errorf("the realm has %s", got)
	}
	if got := e.events("bo"); !slices.Equal(got, []string{"userCreated", "userUpdated"}) {
		t.Errorf("events %v", got)
	}
	// Taking the password off and giving another.
	u, _ := e.svc.Dir.Get(t.Context(), "bo")
	l, _ := json.Marshal(u.Providers[1])
	e.manage("200", "unlink", `{"uid":"bo","provider":`+string(l)+`}`)
	if got := r.state(); got != "new@example.com second-one true" {
		t.Errorf("the realm has %s", got)
	}
	e.manage("200", "update", `{"uid":"bo","password":"bos-second"}`)

	r.failing("DELETE", "", 503)
	e.manage("500 server_error", "delete", `{"uid":"ann"}`)
	if got := e.events("ann"); got[len(got)-1] == "userDeleted" {
		t.Error("deleted here though not in the realm")
	}
	r.works()
	e.manage("200", "delete", `{"uid":"ann"}`)
	if got := r.state(); got != "bo@example.com bos-second true" {
		t.Errorf("the realm has %s", got)
	}
}

// TestKeycloakManagedUsers is the same against a real one, with sign-ins.
func TestKeycloakManagedUsers(t *testing.T) {
	e, k := withPasswords(t, 100)
	e.manage("200", "create", `{"uid":"Dee-1","email":"Dee@example.com","password":"first-one","displayName":"Dee Van Ho","claims":{"team":"red"}}`)
	tok := e.password(200, "dee@example.com", "first-one")
	if c, _ := payload(t, tok.AccessToken); tok.UID != "Dee-1" || c.Custom["team"] != "red" {
		t.Errorf("signed in as %s with %v", tok.UID, c.Custom)
	}
	e.manage("409 email_already_in_use", "create", `{"email":"dee@example.com","password":"first-one"}`)
	e.manage("409 email_already_in_use", "create", `{"email":"ann@example.com","password":"first-one"}`)
	k.call("POST", "/"+k.realm+"/users", map[string]any{"username": "own", "email": "own@example.com", "enabled": true}, nil)
	e.manage("409 email_already_in_use", "create", `{"uid":"own","email":"own@example.com","password":"first-one"}`)

	// A server's own user, and one who came with an import and is called as
	// their address in the realm.
	e.password(200, "ann@example.com", knownPassword)
	k.call("PUT", "/"+k.realm, map[string]any{"editUsernameAllowed": false}, nil)
	e.manage("400 invalid_request", "update", `{"uid":"Uid1","email":"new-ann@example.com"}`)
	k.call("PUT", "/"+k.realm, map[string]any{"editUsernameAllowed": true}, nil)
	for uid, old := range map[string][2]string{"Dee-1": {"dee@example.com", "first-one"}, "Uid1": {"ann@example.com", knownPassword}} {
		now := "new-" + old[0]
		e.manage("200", "update", fmt.Sprintf(`{"uid":%q,"email":%q}`, uid, now))
		if tok := e.password(200, now, old[1]); tok.UID != uid {
			t.Errorf("%s opens %s", now, tok.UID)
		}
		e.password(401, old[0], old[1])
		e.manage("200", "update", fmt.Sprintf(`{"uid":%q,"password":"second-one"}`, uid))
		e.password(401, now, old[1])
		e.password(200, now, "second-one")
		if u, _ := e.svc.Dir.Get(t.Context(), uid); u.Email != now {
			t.Errorf("%s has %s", uid, u.Email)
		}
		e.manage("200", "delete", fmt.Sprintf(`{"uid":%q}`, uid))
		e.password(401, now, "second-one")
		// Both addresses can be had again.
		e.manage("200", "create", fmt.Sprintf(`{"email":%q,"password":"third-one"}`, old[0]))
		e.manage("200", "create", fmt.Sprintf(`{"email":%q,"password":"third-one"}`, now))
	}
	// Nobody had shown that this address is theirs, so whoever does ends what
	// was there before.
	e.manage("200", "create", `{"uid":"fay","email":"fay@example.com","password":"first-one"}`)
	e.password(200, "fay@example.com", "first-one")
	if tok := e.signIn(200, e.google("g-fay", "fay@example.com", true)); tok.UID != "fay" {
		t.Errorf("signed in as %s", tok.UID)
	}
	e.password(401, "fay@example.com", "first-one")
	e.manage("200", "create", `{"uid":"gus","email":"gus@example.com","emailVerified":true,"password":"first-one"}`)
	if tok := e.signIn(200, e.google("g-gus", "gus@example.com", true)); tok.UID != "gus" {
		t.Errorf("signed in as %s", tok.UID)
	}
	e.password(200, "gus@example.com", "first-one")

	k.call("PUT", "/"+k.realm, map[string]any{"passwordPolicy": "length(10)"}, nil)
	e.manage("400 weak_password", "create", `{"uid":"eve","email":"eve@example.com","password":"8letters"}`)
	e.manage("200", "create", `{"uid":"eve","email":"eve@example.com","password":"a-long-new-one"}`)
}
