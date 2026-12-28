package auth_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
)

// everywhere is an Auth API with the server that answers, which a test can change.
type everywhere struct {
	*env
	api string
}

func newEverywhere(t *testing.T) *everywhere {
	e := setup(t)
	return &everywhere{env: e, api: e.api.URL}
}

// post sends a body to the Auth API and returns the status and the answer.
func (e *everywhere) post(path, contentType, bearer, body string) (int, map[string]any) {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.api+path, strings.NewReader(body))
	if err != nil {
		e.t.Error(err)
		return 0, nil
	}
	req.Header.Set("Content-Type", contentType)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Error(err)
		return 0, nil
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Error(err)
	}
	var said map[string]any
	_ = json.Unmarshal(raw, &said)
	return resp.StatusCode, said
}

// out asks to sign somebody out, and wants a status.
func (e *everywhere) out(want int, bearer, body string) map[string]any {
	e.t.Helper()
	status, said := e.post("/v1/accounts:signOut", "application/json", bearer, body)
	if status != want {
		e.t.Fatalf("accounts:signOut with %q: status %d, want %d: %v", body, status, want, said)
	}
	return said
}

func (e *everywhere) tokens(form url.Values) (int, map[string]any) {
	e.t.Helper()
	return e.post("/v1/token", "application/x-www-form-urlencoded", "", form.Encode())
}

func (e *everywhere) refresh(token string) (int, map[string]any) {
	e.t.Helper()
	return e.tokens(url.Values{"grant_type": {auth.GrantRefresh}, "refresh_token": {token}})
}

// works uses a refresh token and returns the next one.
func (e *everywhere) works(what, token string) string {
	e.t.Helper()
	status, said := e.refresh(token)
	next, _ := said["refresh_token"].(string)
	if status != 200 || next == "" || said["access_token"] == "" {
		e.t.Errorf("%s: refreshing answers %d %v, want new tokens", what, status, said["error"])
	}
	return next
}

// refused wants a refresh token to be of no use any more.
func (e *everywhere) refused(what, token string) {
	e.t.Helper()
	if status, said := e.refresh(token); status != 401 || said["error"] != "invalid_grant" {
		e.t.Errorf("%s: refreshing answers %d %v, want 401 invalid_grant", what, status, said["error"])
	}
}

// tokenOf asks for an access token and returns it.
func (e *everywhere) tokenOf(form url.Values) string {
	e.t.Helper()
	status, said := e.tokens(form)
	token, _ := said["access_token"].(string)
	if status != 200 || token == "" {
		e.t.Fatalf("a token: %d %v", status, said)
	}
	return token
}

func (e *everywhere) person(name string) *auth.Token {
	e.t.Helper()
	return e.signIn(200, e.idp.token(e.t, name, "flyerbase-app", nil))
}

func (e *everywhere) agent(person *auth.Token) *auth.Token {
	e.t.Helper()
	return e.signInClient(200, person.AccessToken, "claude-code", "claude-opus-5-5", "")
}

func (e *everywhere) workload(sa string) string {
	e.t.Helper()
	return e.call("/v1/token", 200, url.Values{
		"grant_type": {auth.GrantTokenExchange}, "subject_token_type": {auth.TokenTypeJWT},
		"subject_token": {e.cluster.token(e.t, sa, "flyerbase-auth", nil)},
	}, "", "").AccessToken
}

// earlier is a refresh token as the Auth API gave them out before it could sign
// anybody out, for a sign-in at that time. Without one it has no auth_time.
func (e *everywhere) earlier(typ, uid string, signedIn time.Time) string {
	e.t.Helper()
	signer, err := e.svc.Issuer.Keys.Signer()
	if err != nil {
		e.t.Fatal(err)
	}
	now := time.Now().Truncate(time.Second)
	claims := map[string]any{
		"iss": e.svc.Issuer.URL, "aud": []string{e.svc.Issuer.URL + "#refresh"}, "sub": uid, "jti": event.NewID(),
		"iat": now.Unix(), "exp": now.Add(time.Hour).Unix(), "typ": typ,
	}
	switch {
	case typ == "client-refresh":
		claims["client"], claims["model"], claims["scope"] = "claude-code", "claude-opus-5-5", "desk"
		claims["iat"] = signedIn.Unix()
	case !signedIn.IsZero():
		claims["auth_time"] = signedIn.Unix()
	}
	token, err := jwt.Signed(signer).Claims(claims).Serialize()
	if err != nil {
		e.t.Fatal(err)
	}
	return token
}

// earlierAccess is a person's access token as the Auth API gave it out before it could
// sign anybody out: with what such a token had then, for a sign-in at that time.
func (e *everywhere) earlierAccess(token string, signedIn time.Time) string {
	e.t.Helper()
	signer, err := e.svc.Issuer.Keys.Signer()
	if err != nil {
		e.t.Fatal(err)
	}
	c, _ := payload(e.t, token)
	access, err := jwt.Signed(signer).Claims(map[string]any{
		"iss": c.Issuer, "aud": c.Audience, "sub": c.Subject, "jti": event.NewID(), "kind": c.Kind,
		"iat": signedIn.Unix(), "nbf": signedIn.Unix(), "exp": signedIn.Add(15 * time.Minute).Unix(), "auth_time": signedIn.Unix(),
	}).Serialize()
	if err != nil {
		e.t.Fatal(err)
	}
	return access
}

// server starts another server of the same Auth API. The two have the stream and the keys
// in common, as two pods do, and nothing that is only in memory.
func (e *everywhere) server(now func() time.Time) string {
	e.t.Helper()
	is, cfg := e.svc.Issuer, *e.svc.Config
	s := &auth.Service{
		Project: e.svc.Project, Env: e.svc.Env,
		Issuer:   &auth.Issuer{URL: is.URL, Audience: is.Audience, Keys: is.Keys, TTL: is.TTL, RefreshTTL: is.RefreshTTL, Now: now},
		Upstream: &auth.Verifier{Upstreams: cfg.Upstreams},
		Dir:      &auth.Directory{JS: e.js, Project: "acme", Env: "dev", Source: "//auth/acme/dev"},
		Hooks:    &auth.Hooks{URLs: e.svc.Hooks.URLs, Timeout: e.svc.Hooks.Timeout},
		Config:   &cfg,
	}
	api := httptest.NewServer(s.Handler())
	e.t.Cleanup(api.Close)
	return api.URL
}

// everywhereASecondBegins waits until a second has just begun, so that what
// follows happens within it.
func everywhereASecondBegins() {
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second + 5*time.Millisecond)))
}

// record is the data of somebody's last event, as it is stored, and the event.
func (e *everywhere) record(uid string) (map[string]json.RawMessage, *event.Event) {
	e.t.Helper()
	st, err := e.js.Stream(context.Background(), e.svc.Dir.Stream())
	if err != nil {
		e.t.Fatal(err)
	}
	m, err := st.GetLastMsgForSubject(context.Background(), subject.AuthUser("acme", "dev", uid))
	if err != nil {
		e.t.Fatal(err)
	}
	var ev event.Event
	var data map[string]json.RawMessage
	if err := json.Unmarshal(m.Data, &ev); err != nil {
		e.t.Fatal(err)
	}
	if err := json.Unmarshal(ev.Data, &data); err != nil {
		e.t.Fatal(err)
	}
	return data, &ev
}

func (e *everywhere) events() int {
	e.t.Helper()
	st, err := e.js.Stream(context.Background(), e.svc.Dir.Stream())
	if err != nil {
		e.t.Fatal(err)
	}
	info, err := st.Info(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	return int(info.State.LastSeq)
}

// Every refresh token from before is refused, on whichever device it is.
func TestSignOutEverywhere(t *testing.T) {
	e := newEverywhere(t)
	phone, laptop, other := e.person("u1"), e.person("u1"), e.person("u2")
	uid := phone.UID
	agent, otherAgent := e.agent(laptop), e.agent(other)
	second := e.signInClient(200, phone.AccessToken, "pinned", "claude-opus-5-5", "")
	fromBefore := map[string]string{
		"the phone": phone.RefreshToken, "the laptop": laptop.RefreshToken, "an agent": agent.RefreshToken,
		"another client's agent":                        second.RefreshToken,
		"another client's agent, refreshed":             e.works("the other client's agent", second.RefreshToken),
		"the phone, refreshed twice":                    e.works("the phone", e.works("the phone", phone.RefreshToken)),
		"the agent, refreshed twice":                    e.works("the agent", e.works("the agent", agent.RefreshToken)),
		"a token of an older server":                    e.earlier("refresh", uid, time.Now().Add(-time.Minute)),
		"a token of an older server without a sign-in":  e.earlier("refresh", uid, time.Time{}),
		"an agent's token of an older server":           e.earlier("client-refresh", uid, time.Now().Add(-time.Minute)),
		"a sign-in with the account's other app client": e.signIn(200, e.idp.token(t, "u1", "flyerbase-console", nil)).RefreshToken,
	}
	for what, token := range fromBefore {
		e.works(what+", before", token)
	}
	time.Sleep(5 * time.Millisecond)
	if said := e.out(200, phone.AccessToken, ""); said["uid"] != uid {
		t.Errorf("signing out answers %v, want uid %s", said, uid)
	}
	for what, token := range fromBefore {
		e.refused(what, token)
		e.refused(what+", asked again", token)
	}
	e.works("somebody else", other.RefreshToken)
	e.works("somebody else's agent", otherAgent.RefreshToken)

	// They sign in again at once, as the same user, and all that they get then works.
	time.Sleep(5 * time.Millisecond)
	again := e.person("u1")
	if again.UID != uid {
		t.Errorf("signed in again as %s, want %s", again.UID, uid)
	}
	newAgent := e.agent(again)
	next, nextAgent := again.RefreshToken, newAgent.RefreshToken
	e.works("the new sign-in's other agent", e.signInClient(200, again.AccessToken, "pinned", "claude-opus-5-5", "").RefreshToken)
	for range 3 {
		next, nextAgent = e.works("the new sign-in", next), e.works("the new sign-in's agent", nextAgent)
	}
	for what, token := range fromBefore {
		e.refused(what+", after a new sign-in", token)
	}

	// Later it signs out what came in between, too.
	time.Sleep(5 * time.Millisecond)
	e.out(200, again.AccessToken, `{}`)
	for what, token := range map[string]string{"the new sign-in": next, "the new sign-in's agent": nextAgent, "the new sign-in's first token": again.RefreshToken} {
		e.refused(what, token)
	}
	time.Sleep(5 * time.Millisecond)
	e.works("a third sign-in", e.person("u1").RefreshToken)
}

// What counts is whether somebody signed in before or after, and not in which second.
func TestSignOutEverywhereWithinASecond(t *testing.T) {
	e := newEverywhere(t)
	e.person("u1")
	for range 2 {
		everywhereASecondBegins()
		before := e.person("u1")
		beforeAgent := e.agent(before)
		time.Sleep(5 * time.Millisecond)
		e.out(200, before.AccessToken, "")
		time.Sleep(5 * time.Millisecond)
		after := e.person("u1")
		afterAgent := e.agent(after)
		e.refused("signed in just before", before.RefreshToken)
		e.refused("an agent connected just before", beforeAgent.RefreshToken)
		next, nextAgent := e.works("signed in just after", after.RefreshToken), e.works("an agent connected just after", afterAgent.RefreshToken)

		// Still so once the second is over: what a token says about its sign-in stays.
		everywhereASecondBegins()
		e.refused("signed in just before, a second later", before.RefreshToken)
		e.works("signed in just after, a second later", next)
		e.works("an agent connected just after, a second later", nextAgent)
	}
}

// A token that is out already works until it ends, but gets nothing that lasts.
func TestSignOutEverywhereLeavesTokensThatAreOut(t *testing.T) {
	e := newEverywhere(t)
	phone := e.person("u1")
	_, said := e.refresh(phone.RefreshToken)
	refreshed, _ := said["access_token"].(string)
	if refreshed == "" {
		t.Fatalf("refreshing answers %v", said)
	}
	out := map[string]string{
		"with a token from before": phone.AccessToken, "with a token that was refreshed before": refreshed,
		"with a token of an older server": e.earlierAccess(phone.AccessToken, time.Now().Add(-time.Minute)),
	}
	for what, token := range out {
		if c, err := e.svc.Issuer.Verify(token); err != nil || c.Subject != phone.UID {
			t.Fatalf("%s, before: %v", what, err)
		}
	}
	time.Sleep(5 * time.Millisecond)
	e.out(200, phone.AccessToken, "")
	if c, err := e.svc.Issuer.Verify(phone.AccessToken); err != nil || c.Subject != phone.UID {
		t.Errorf("the token that was out: %v", err)
	}
	e.delegate(200, phone.AccessToken, sa1, "flyers:read")

	connect := func(when string) {
		t.Helper()
		for what, token := range out {
			for _, client := range []string{"claude-code", "pinned"} {
				status, said := e.tokens(url.Values{
					"grant_type": {auth.GrantTokenExchange}, "subject_token": {token}, "subject_token_type": {auth.TokenTypeJWT},
					"requested_token_type": {auth.TokenTypeClientAgent}, "client_id": {client}, "model": {"claude-opus-5-5"},
				})
				if lasting, _ := said["refresh_token"].(string); lasting != "" {
					e.refused(what+when+": the refresh token of "+client, lasting)
				} else if status < 400 || status > 499 {
					t.Errorf("%s%s: connecting %s answers %d %v", what, when, client, status, said)
				}
			}
		}
	}
	connect("")
	time.Sleep(5 * time.Millisecond)
	after := e.person("u1")
	connect(", after a new sign-in")
	e.works("an agent of the new sign-in", e.agent(after).RefreshToken)
	_, said = e.refresh(after.RefreshToken)
	renewed, _ := said["access_token"].(string)
	e.works("an agent of the new sign-in, connected with a refreshed token", e.signInClient(200, renewed, "claude-code", "claude-opus-5-5", "").RefreshToken)

	// Signing out with a token from before works as well: whoever lost the phone may
	// have no other.
	time.Sleep(5 * time.Millisecond)
	e.out(200, phone.AccessToken, "")
	e.refused("the sign-in in between", after.RefreshToken)
}

// Tokens that somebody gets while they are signed out don't outlast it.
func TestSignOutEverywhereMeanwhile(t *testing.T) {
	e := newEverywhere(t)
	for range 5 {
		phone := e.person("u1")
		chains := []string{phone.RefreshToken, e.agent(phone).RefreshToken, phone.RefreshToken}
		got := make([][]string, len(chains))
		stop := make(chan struct{})
		var all sync.WaitGroup
		for i, token := range chains {
			all.Go(func() {
				for {
					status, said := e.refresh(token)
					if status == 401 {
						return
					}
					next, _ := said["refresh_token"].(string)
					if status != 200 || next == "" {
						t.Errorf("refreshing meanwhile answers %d %v", status, said["error"])
						return
					}
					token = next
					got[i] = append(got[i], next)
					select {
					case <-stop:
						return
					default:
					}
				}
			})
		}
		time.Sleep(20 * time.Millisecond)
		e.out(200, phone.AccessToken, "")
		time.Sleep(20 * time.Millisecond)
		close(stop)
		all.Wait()
		for i, tokens := range got {
			if len(tokens) == 0 {
				t.Errorf("chain %d got no token", i)
				continue
			}
			for _, token := range tokens[max(0, len(tokens)-5):] {
				e.refused("a token from meanwhile", token)
			}
		}
	}
}

// Everybody signs themselves out, and only an admin workload somebody else.
func TestSignOutEverywhereWhoMay(t *testing.T) {
	e := newEverywhere(t)
	u1 := e.signIn(200, e.idp.token(t, "u1", "flyerbase-app", map[string]any{"email": "ada@example.com"}))
	u2 := e.person("u2")
	admin, publisher := e.workload(sa4), e.workload(sa3)
	agentItself := e.workload(sa1)
	agent := e.agent(u1)
	delegated := e.delegate(200, u1.AccessToken, sa1, "flyers:read")
	id := func(uid string) string { return `{"uid": ` + fmt.Sprintf("%q", uid) + `}` }

	// A person who has the role is no admin workload, and neither is their agent.
	if status, said := e.post("/v1/accounts:setClaims", "application/json", admin, `{"uid": "`+e.person("u4").UID+`", "roles": ["`+auth.AdminRole+`"]}`); status != 200 {
		t.Fatalf("setClaims: %d %v", status, said)
	}
	boss := e.person("u4")
	if c, _ := payload(t, boss.AccessToken); !slices.Contains(c.Roles, auth.AdminRole) {
		t.Fatalf("a person with the role has the roles %v", c.Roles)
	}
	bossAgent := e.agent(boss)
	bossDelegated := e.delegate(200, boss.AccessToken, sa1, "flyers:read")

	// These have ended. A server whose clock is an hour behind gave them out.
	now := e.api
	e.api = e.server(func() time.Time { return time.Now().Add(-time.Hour) })
	idToken := func(from *fakeIssuer, sub, aud string) string { return from.token(t, sub, aud, nil) }
	endedUser := e.tokenOf(url.Values{"grant_type": {auth.GrantTokenExchange}, "subject_token": {idToken(e.idp, "u1", "flyerbase-app")}, "subject_token_type": {auth.TokenTypeIDToken}})
	endedAdmin := e.tokenOf(url.Values{"grant_type": {auth.GrantTokenExchange}, "subject_token": {idToken(e.cluster, sa4, "flyerbase-auth")}, "subject_token_type": {auth.TokenTypeJWT}})
	e.api = now

	before := e.events()
	for _, c := range []struct {
		what, bearer, body string
		want               []int
	}{
		{"somebody else's id", u2.AccessToken, id(u1.UID), []int{403}},
		{"an id that nobody has, by a user", u2.AccessToken, id("nobody"), []int{403}},
		{"somebody else's email address", u2.AccessToken, id("ada@example.com"), []int{403}},
		{"the person's client agent", agent.AccessToken, "", []int{403}},
		{"the person's client agent, with the id", agent.AccessToken, id(u1.UID), []int{403}},
		{"an agent on their behalf", delegated.AccessToken, "", []int{403}},
		{"an agent on their behalf, with the id", delegated.AccessToken, id(u1.UID), []int{403}},
		{"a workload without the role", publisher, id(u1.UID), []int{403}},
		{"a workload without the role and without an id", publisher, "", []int{400, 403}},
		{"a workload without the role, with its own name", publisher, id("publisher"), []int{403}},
		{"an agent as itself", agentItself, id(u1.UID), []int{403}},
		{"a person with the role", boss.AccessToken, id(u1.UID), []int{403}},
		{"a person with the role, an id that nobody has", boss.AccessToken, id("nobody"), []int{403}},
		{"the agent of a person with the role", bossAgent.AccessToken, id(u1.UID), []int{403}},
		{"an agent on behalf of a person with the role", bossDelegated.AccessToken, id(u1.UID), []int{403}},
		{"a person whose token has ended", endedUser, "", []int{401}},
		{"a person whose token has ended, with the id", endedUser, id(u1.UID), []int{401}},
		{"an admin whose token has ended", endedAdmin, id(u1.UID), []int{401}},
		{"an admin without an id", admin, "", []int{400}},
		{"an admin without an id, with a body", admin, "{}", []int{400}},
		{"an admin with an empty id", admin, id(""), []int{400}},
		{"an admin with an id that nobody has", admin, id("nobody"), []int{404}},
		{"an admin with an email address, which is no id", admin, id("ada@example.com"), []int{404}},
		{"an admin with a wildcard", admin, id("*"), []int{400, 404}},
		{"an admin with the other wildcard", admin, id(">"), []int{400, 404}},
		{"nobody", "", id(u1.UID), []int{401}},
		{"nobody, without a body", "", "", []int{401}},
		{"what is no token", "not-a-token", "", []int{401}},
		{"a refresh token", u1.RefreshToken, "", []int{401}},
		{"an empty id", u1.AccessToken, id(""), []int{400}},
		{"a body that isn't whole", u1.AccessToken, `{"uid": "` + u1.UID, []int{400}},
		{"no JSON", u1.AccessToken, "uid=" + u1.UID, []int{400}},
		{"a number as the id", u1.AccessToken, `{"uid": 7}`, []int{400}},
		{"a list", u1.AccessToken, `["` + u1.UID + `"]`, []int{400}},
	} {
		status, said := e.post("/v1/accounts:signOut", "application/json", c.bearer, c.body)
		if !slices.Contains(c.want, status) {
			t.Errorf("%s: status %d, want %v: %v", c.what, status, c.want, said)
		}
		if text, _ := said["error"].(string); text == "" {
			t.Errorf("%s: the answer names no error: %v", c.what, said)
		}
	}
	if after := e.events(); after != before {
		t.Errorf("%d events were written though nobody was signed out", after-before)
	}
	next, nextAgent := e.works("the person", u1.RefreshToken), e.works("their agent", agent.RefreshToken)
	other := e.works("somebody else", u2.RefreshToken)

	time.Sleep(5 * time.Millisecond)
	if said := e.out(200, admin, id(u1.UID)); said["uid"] != u1.UID {
		t.Errorf("the admin's answer is %v, want uid %s", said, u1.UID)
	}
	e.refused("whom the admin signed out", next)
	e.refused("their agent", nextAgent)
	other = e.works("somebody else", other)

	// One's own id is oneself, and somebody anonymous can sign out as well.
	e.out(200, u2.AccessToken, id(u2.UID))
	e.refused("who named their own id", other)
	anonymous := e.call("/v1/accounts:signInAnonymously", 200, nil, "", "")
	kept := e.works("somebody anonymous", anonymous.RefreshToken)
	time.Sleep(5 * time.Millisecond)
	e.out(200, anonymous.AccessToken, "")
	e.refused("somebody anonymous who signed out", kept)

	// Who was deleted is nobody.
	gone := e.person("u3")
	if _, err := e.svc.Dir.EraseUser(context.Background(), gone.UID, event.Origin{AuthType: event.AuthSystem, AuthID: "test"}, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	before = e.events()
	e.out(404, admin, id(gone.UID))
	if after := e.events(); after != before {
		t.Error("signing out somebody who was deleted wrote an event")
	}
}

// Nothing else about them changes, and it is one event.
func TestSignOutEverywhereChangesNothingElse(t *testing.T) {
	e := newEverywhere(t)
	ctx := context.Background()
	by := event.Origin{AuthType: event.AuthSystem, AuthID: "test"}
	created := time.Date(2024, 2, 29, 12, 30, 0, 123456789, time.UTC)
	rep, err := e.svc.Dir.Import(ctx, []auth.ImportUser{{
		UID: "ada", Email: "ada@example.com", EmailVerified: true, DisplayName: "Ada <Å>", Roles: []string{"editor", "approver"},
		Custom:    map[string]any{"account": json.Number("9007199254740993"), "share": json.Number("0.10"), "nested": map[string]any{"a": []any{nil, true}}},
		Providers: []auth.ProviderLink{{Issuer: e.idp.srv.URL, Subject: "ada-1"}}, CreatedAt: created,
	}}, false, nil, by)
	if err != nil {
		t.Fatalf("import: %+v, %v", rep, err)
	}
	was, _ := e.record("ada")
	if !bytes.Contains(was["claims"], []byte("9007199254740993")) {
		t.Fatalf("the claims are stored as %s", was["claims"])
	}
	ada := e.signIn(200, e.idp.token(t, "ada-1", "flyerbase-app", nil))
	if ada.UID != "ada" {
		t.Fatalf("signed in as %s", ada.UID)
	}
	admin := e.workload(sa4)
	c, _ := payload(t, admin)

	for i, by := range []struct {
		bearer, body, id string
		typ              event.AuthType
	}{
		{ada.AccessToken, "", "ada", event.AuthUser},
		{admin, `{"uid": "ada"}`, c.Subject, event.AuthWorkload},
	} {
		before := e.events()
		e.out(200, by.bearer, by.body)
		if n := e.events() - before; n != 1 {
			t.Errorf("sign-out %d wrote %d events, want one", i+1, n)
		}
		is, ev := e.record("ada")
		if ev.Type != event.UserUpdated || ev.AuthType != by.typ || ev.AuthID != by.id {
			t.Errorf("sign-out %d is the event %s by %s %s, want %s by %s %s", i+1, ev.Type, ev.AuthType, ev.AuthID, event.UserUpdated, by.typ, by.id)
		}
		for field, value := range was {
			if !bytes.Equal(is[field], value) {
				t.Errorf("sign-out %d: %s was %s and is %s", i+1, field, value, is[field])
			}
		}
		if len(is) <= len(was) {
			t.Errorf("sign-out %d: the record doesn't say that they were signed out: %s", i+1, ev.Data)
		}
	}
	// The schema of every event that holds a whole user says what is new in the record, and
	// still refuses what no schema has.
	is, _ := e.record("ada")
	for _, name := range []string{event.UserCreated, event.UserLinked, event.UserUpdated} {
		b, err := os.ReadFile("../../docs/schemas/events/" + strings.TrimPrefix(name, "dev.flyerbase.") + ".schema.json")
		if err != nil {
			t.Fatal(err)
		}
		var schema struct {
			Properties map[string]struct {
				Type        any    `json:"type"`
				Description string `json:"description"`
			} `json:"properties"`
			More *bool `json:"additionalProperties"`
		}
		if err := json.Unmarshal(b, &schema); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if schema.More == nil || *schema.More {
			t.Errorf("the schema of %s lets any field in", name)
		}
		for field := range is {
			if p, ok := schema.Properties[field]; !ok || was[field] == nil && (p.Type == nil || p.Description == "") {
				t.Errorf("the schema of %s doesn't describe %s", name, field)
			}
		}
	}

	again := e.signIn(200, e.idp.token(t, "ada-1", "flyerbase-app", nil))
	if c, _ := payload(t, again.AccessToken); !slices.Equal(c.Roles, []string{"editor", "approver"}) || c.Custom["share"] == nil {
		t.Errorf("signed in again with %+v", c)
	}
}

// Whatever happens to somebody's record afterwards, they stay signed out, and
// their new sign-in stays good.
func TestSignOutEverywhereOutlastsOtherChanges(t *testing.T) {
	e := newEverywhere(t)
	ctx := context.Background()
	by := event.Origin{AuthType: event.AuthSystem, AuthID: "test"}
	admin := e.workload(sa4)
	id := func(rest string) string { return `{"uid": "ada"` + rest + `}` }
	provider := auth.ProviderLink{Issuer: e.idp.srv.URL, Subject: "ada-1"}
	person := auth.ImportUser{UID: "ada", Email: "ada@example.com", Providers: []auth.ProviderLink{provider}, CreatedAt: time.Now().Add(-time.Hour)}
	if _, err := e.svc.Dir.Import(ctx, []auth.ImportUser{person}, false, nil, by); err != nil {
		t.Fatal(err)
	}
	signIn := func() *auth.Token {
		t.Helper()
		return e.signIn(200, e.idp.token(t, "ada-1", "flyerbase-app", nil))
	}
	lost := signIn()
	lostAgent := e.agent(lost)
	old := e.earlier("refresh", "ada", time.Now().Add(-time.Minute))
	time.Sleep(5 * time.Millisecond)
	e.out(200, admin, id(""))
	time.Sleep(5 * time.Millisecond)
	now := signIn()
	next, nextAgent := now.RefreshToken, e.agent(now).RefreshToken

	post := func(path, body string) {
		t.Helper()
		if status, said := e.post(path, "application/json", admin, body); status != 200 {
			t.Fatalf("%s %s: %d %v", path, body, status, said)
		}
	}
	for _, change := range []struct {
		what string
		do   func()
	}{
		{"new claims", func() { post("/v1/accounts:setClaims", id(`, "roles": ["editor"], "claims": {"team": "events"}`)) }},
		{"blocked and let in again", func() {
			post("/v1/accounts:setDisabled", id(`, "disabled": true`))
			if status, _ := e.refresh(lost.RefreshToken); status != 401 && status != 403 {
				t.Errorf("blocked and signed out: refreshing answers %d", status)
			}
			post("/v1/accounts:setDisabled", id(`, "disabled": false`))
		}},
		{"other roles", func() {
			if _, changed, err := e.svc.Dir.ReplaceRoles(ctx, "ada", []string{"approver"}, by); err != nil || !changed {
				t.Fatal(changed, err)
			}
		}},
		{"blocked by the command and let in again", func() {
			for _, blocked := range []bool{true, false} {
				if _, changed, err := e.svc.Dir.Block(ctx, "ada", blocked, by); err != nil || !changed {
					t.Fatal(changed, err)
				}
			}
		}},
		{"another account linked", func() {
			if status, said := e.post("/v1/accounts:link", "application/json", now.AccessToken, `{"idToken": "`+e.fb.token(t, "ada-fb", "acme-firebase", nil)+`"}`); status != 200 {
				t.Fatalf("link: %d %v", status, said)
			}
		}},
		{"a hook's claims", func() {
			e.hook = func(w http.ResponseWriter, _ auth.HookRequest) {
				_, _ = io.WriteString(w, `{"roles": ["viewer"], "claims": {"plan": "pro"}}`)
			}
			signIn()
			e.hook = nil
		}},
		{"imported again", func() {
			person.DisplayName = "Ada"
			if _, err := e.svc.Dir.Import(ctx, []auth.ImportUser{person}, false, nil, by); err != nil {
				t.Fatal(err)
			}
		}},
		{"imported again without access", func() {
			person.DisplayName = "Ada L."
			if _, err := e.svc.Dir.ImportWith(ctx, []auth.ImportUser{person}, auth.ImportOptions{KeepAccess: true}, nil, by); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		before := e.events()
		change.do()
		if e.events() == before {
			t.Errorf("%s: nothing was written", change.what)
		}
		e.refused("after "+change.what+", the lost phone", lost.RefreshToken)
		e.refused("after "+change.what+", its agent", lostAgent.RefreshToken)
		e.refused("after "+change.what+", an older server's token", old)
		next, nextAgent = e.works("after "+change.what+", the new sign-in", next), e.works("after "+change.what+", its agent", nextAgent)
	}
}

// Somebody anonymous who gets an account afterwards stays signed out where they were.
func TestSignOutEverywhereOfSomebodyAnonymous(t *testing.T) {
	e := newEverywhere(t)
	anonymous := e.call("/v1/accounts:signInAnonymously", 200, nil, "", "")
	next := e.works("before", anonymous.RefreshToken)
	time.Sleep(5 * time.Millisecond)
	e.out(200, e.workload(sa4), `{"uid": "`+anonymous.UID+`"}`)
	status, said := e.post("/v1/accounts:link", "application/json", anonymous.AccessToken, `{"idToken": "`+e.idp.token(t, "u9", "flyerbase-app", nil)+`"}`)
	if status != 200 && (status < 400 || status > 499) {
		t.Fatalf("linking an account answers %d %v", status, said)
	}
	e.refused("somebody anonymous", anonymous.RefreshToken)
	e.refused("somebody anonymous, the next token", next)
	if status != 200 {
		return
	}
	is, ev := e.record(anonymous.UID)
	if len(is) == 0 || ev.Type == "" {
		t.Errorf("their record is %v", is)
	}
	time.Sleep(5 * time.Millisecond)
	after := e.person("u9")
	if after.UID != anonymous.UID {
		t.Errorf("signed in as %s with the account that was linked, want %s", after.UID, anonymous.UID)
	}
	e.works("signed in with the account that was linked", after.RefreshToken)
}

// Who is blocked stays blocked when an admin signs them out.
func TestSignOutEverywhereOfSomebodyBlocked(t *testing.T) {
	e := newEverywhere(t)
	admin := e.workload(sa4)
	u1 := e.person("u1")
	set := func(blocked bool) {
		t.Helper()
		body := fmt.Sprintf(`{"uid": %q, "disabled": %t}`, u1.UID, blocked)
		if status, said := e.post("/v1/accounts:setDisabled", "application/json", admin, body); status != 200 {
			t.Fatalf("setDisabled %s: %d %v", body, status, said)
		}
	}
	set(true)
	time.Sleep(5 * time.Millisecond)
	e.out(200, admin, `{"uid": "`+u1.UID+`"}`)
	if u, err := e.svc.Dir.Get(context.Background(), u1.UID); err != nil || !u.Disabled {
		t.Fatalf("after signing out they are %+v, %v, want them blocked", u, err)
	}
	e.signIn(403, e.idp.token(t, "u1", "flyerbase-app", nil))
	set(false)
	e.refused("let in again", u1.RefreshToken)
	time.Sleep(5 * time.Millisecond)
	e.works("signed in after they were let in again", e.person("u1").RefreshToken)
}

// It holds on every server at once, and after a restart.
func TestSignOutEverywhereOnEveryServer(t *testing.T) {
	e := newEverywhere(t)
	first := e.api
	second := e.server(nil)
	phone := e.person("u1")
	agent := e.agent(phone)
	e.api = second
	next, nextAgent := e.works("on the second server", phone.RefreshToken), e.works("an agent on the second server", agent.RefreshToken)
	time.Sleep(5 * time.Millisecond)
	e.api = first
	e.out(200, phone.AccessToken, "")
	time.Sleep(5 * time.Millisecond)
	after := e.person("u1")
	for name, api := range map[string]string{"the second server": second, "the first server": first, "a server started later": e.server(nil)} {
		e.api = api
		for _, token := range []string{phone.RefreshToken, next, agent.RefreshToken, nextAgent} {
			e.refused(name, token)
		}
		e.works(name+", signed in after", after.RefreshToken)
	}
}

// Several at once all get their answer, whatever else is written to the record.
func TestSignOutEverywhereSeveralAtOnce(t *testing.T) {
	e := newEverywhere(t)
	ctx := context.Background()
	phone := e.person("u1")
	admin := e.workload(sa4)
	id := `{"uid": "` + phone.UID + `"}`
	for round := range 4 {
		var all sync.WaitGroup
		all.Go(func() {
			by := event.Origin{AuthType: event.AuthSystem, AuthID: "test"}
			if _, _, err := e.svc.Dir.ReplaceRoles(ctx, phone.UID, []string{fmt.Sprint("role-", round)}, by); err != nil {
				t.Error(err)
			}
		})
		for i := range 3 {
			all.Go(func() {
				bearer, body := phone.AccessToken, ""
				if i == 0 {
					bearer, body = admin, id
				}
				if status, said := e.post("/v1/accounts:signOut", "application/json", bearer, body); status != 200 {
					t.Errorf("signing out at once: %d %v", status, said)
				}
			})
		}
		all.Wait()
		e.refused("after several at once", phone.RefreshToken)
		if u, err := e.svc.Dir.Get(ctx, phone.UID); err != nil || !slices.Equal(u.Roles, []string{fmt.Sprint("role-", round)}) {
			t.Errorf("after several at once their record is %+v, %v", u, err)
		}
	}
	time.Sleep(5 * time.Millisecond)
	e.works("signed in after several at once", e.person("u1").RefreshToken)
}

// Who was never signed out keeps every refresh token, an older server's too.
func TestSignOutEverywhereOnlyWhoAsked(t *testing.T) {
	e := newEverywhere(t)
	u1, u2 := e.person("u1"), e.person("u2")
	time.Sleep(5 * time.Millisecond)
	e.out(200, u1.AccessToken, "")
	for what, token := range map[string]string{
		"their own": u2.RefreshToken, "an agent's": e.agent(u2).RefreshToken,
		"an older server's":                   e.earlier("refresh", u2.UID, time.Now().Add(-time.Minute)),
		"an older server's without a sign-in": e.earlier("refresh", u2.UID, time.Time{}),
		"an older server's for an agent":      e.earlier("client-refresh", u2.UID, time.Now().Add(-time.Minute)),
	} {
		e.works(what+", again and again", e.works(what+", again", e.works(what, token)))
	}

	// A token of an older server goes on, and signing out ends what came of it.
	kept := e.works("an older server's", e.earlier("refresh", u2.UID, time.Now().Add(-time.Minute)))
	keptAgent := e.works("an older server's for an agent", e.earlier("client-refresh", u2.UID, time.Now().Add(-time.Minute)))
	keptWithout := e.works("an older server's without a sign-in", e.earlier("refresh", u2.UID, time.Time{}))
	time.Sleep(5 * time.Millisecond)
	e.out(200, u2.AccessToken, "")
	e.refused("what came of an older server's token", kept)
	e.refused("what came of an older server's token for an agent", keptAgent)
	e.refused("what came of an older server's token without a sign-in", keptWithout)
}

// The answer says who, and from which time on sign-ins count.
func TestSignOutEverywhereAnswer(t *testing.T) {
	e := newEverywhere(t)
	phone := e.person("u1")
	var last time.Time
	for i := range 2 {
		before := time.Now()
		said := e.out(200, phone.AccessToken, "")
		after := time.Now()
		text, _ := said["validSince"].(string)
		since, err := time.Parse(time.RFC3339, text)
		if err != nil || said["uid"] != phone.UID {
			t.Fatalf("answer %d is %v, want uid and validSince: %v", i+1, said, err)
		}
		if since.Before(before.Add(-time.Second)) || since.After(after.Add(time.Second)) {
			t.Errorf("answer %d says validSince %s, asked between %s and %s", i+1, text, before.UTC(), after.UTC())
		}
		if !since.After(last) {
			t.Errorf("answer %d says validSince %s, and the one before it %s", i+1, since, last)
		}
		last = since
		time.Sleep(1100 * time.Millisecond)
	}

	docs, err := os.ReadFile("../../docs/auth-api.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(docs), "\n") {
		if strings.HasPrefix(line, "| `POST /v1/accounts:signOut`") {
			if text := strings.ToLower(line); !strings.Contains(text, "15 minutes") && !strings.Contains(text, "fifteen minutes") {
				t.Errorf("docs/auth-api.md doesn't say how long a token that is out still works: %s", line)
			}
			return
		}
	}
	t.Error("the table of docs/auth-api.md has no line for `POST /v1/accounts:signOut`")
}

// Somebody has lost a phone.
func TestSignOutEverywhereDemo(t *testing.T) {
	e := newEverywhere(t)
	refresh := func(device, token string) int {
		status, said := e.refresh(token)
		if status == 200 {
			fmt.Printf("%-24s goes on\n", device)
		} else {
			fmt.Printf("%-24s %d %v\n", device, status, said["error"])
		}
		return status
	}
	phone, laptop := e.person("u1"), e.person("u1")
	agent := e.agent(laptop)
	fmt.Println("Signed in on a phone, on a laptop and with an agent:")
	got := []int{refresh("the phone", phone.RefreshToken), refresh("the laptop", laptop.RefreshToken), refresh("the agent", agent.RefreshToken)}
	time.Sleep(5 * time.Millisecond)
	fmt.Println("\nThe phone is lost, so from the laptop:\n> POST /v1/accounts:signOut")
	status, _ := e.post("/v1/accounts:signOut", "application/json", laptop.AccessToken, "")
	fmt.Println(status)
	fmt.Println()
	got = append(got, status, refresh("the phone", phone.RefreshToken), refresh("the laptop", laptop.RefreshToken), refresh("the agent", agent.RefreshToken))
	time.Sleep(5 * time.Millisecond)
	again := e.person("u1")
	fmt.Println("\nSigned in again on the laptop:")
	got = append(got, refresh("the laptop", again.RefreshToken), refresh("the phone", phone.RefreshToken))
	if want := []int{200, 200, 200, 200, 401, 401, 401, 200, 401}; !slices.Equal(got, want) {
		t.Errorf("the answers are %v, want %v", got, want)
	}
}
