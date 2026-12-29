package auth_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/authn"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/liveauth"
)

// The services refuse what was out within seconds, and take what comes after at once.
func TestSignedOutTokensAreRefused(t *testing.T) {
	e := newEverywhere(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	start := func() *liveauth.Watcher { return liveauth.Start(ctx, e.js, "acme", "dev", 10*time.Second) }
	verifier := &authn.Verifier{Issuer: "https://auth.acme-dev.test", Audience: "fb-acme-dev", JWKSURL: e.env.api.URL + "/.well-known/jwks.json"}
	ask := func(w *liveauth.Watcher, token string) error {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		_, err := caller.Authenticator{Verifier: verifier, Live: w}.Principal(r)
		return err
	}
	active := func(token string) bool {
		status, said := e.post("/v1/introspect", "application/x-www-form-urlencoded", e.workload(sa3), url.Values{"token": {token}}.Encode())
		is, ok := said["active"].(bool)
		if status != 200 || !ok || !is && len(said) != 1 {
			t.Fatalf("introspect: %d %v", status, said)
		}
		return is
	}

	w := start()
	phone, other := e.person("u1"), e.person("u2")
	_, said := e.refresh(phone.RefreshToken)
	refreshed, _ := said["access_token"].(string)
	agent := e.delegate(200, phone.AccessToken, sa1, "events:write")
	before := map[string]string{
		"the user's": phone.AccessToken, "the user's, refreshed": refreshed, "their own agent's": e.agent(phone).AccessToken,
		"an agent's": agent.AccessToken, "a second agent's": e.delegate(200, agent.AccessToken, sa2, "events:write").AccessToken,
	}
	stays := map[string]string{"somebody else's": other.AccessToken, "somebody else's agent's": e.delegate(200, other.AccessToken, sa1, "events:write").AccessToken}
	for _, tokens := range []map[string]string{before, stays} {
		for what, token := range tokens {
			if err := ask(w, token); err != nil || !active(token) {
				t.Fatalf("%s token before: %v", what, err)
			}
		}
	}

	told := make(chan string, 10)
	w.Subscribe(func(uid string) { told <- uid })

	// Within one second, so that only the exact time tells them apart.
	everywhereASecondBegins()
	e.out(200, phone.AccessToken, "")
	again := e.person("u1")
	after := map[string]string{"a new sign-in's": again.AccessToken, "its own agent's": e.agent(again).AccessToken, "its agent's": e.delegate(200, again.AccessToken, sa1, "events:write").AccessToken}
	late := e.delegate(200, phone.AccessToken, sa1, "events:write").AccessToken
	before["an agent's, asked for since with the old token,"] = late
	deadline := time.Now().Add(5 * time.Second)
	for !errors.Is(ask(w, phone.AccessToken), caller.ErrSignedOut) {
		if time.Now().After(deadline) {
			t.Fatal("still taken after 5 s")
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case uid := <-told:
		if uid != phone.UID {
			t.Errorf("told of %s", uid)
		}
	case <-time.After(5 * time.Second):
		t.Error("open listeners aren't told of it")
	}
	for _, w := range []*liveauth.Watcher{w, start()} {
		for what, token := range before {
			if err := ask(w, token); !errors.Is(err, caller.ErrSignedOut) || active(token) {
				t.Errorf("%s token from before: %v", what, err)
			}
		}
		for _, tokens := range []map[string]string{after, stays} {
			for what, token := range tokens {
				if err := ask(w, token); err != nil || !active(token) {
					t.Errorf("%s token: %v", what, err)
				}
			}
		}
	}
}

func TestIntrospect(t *testing.T) {
	e := newEverywhere(t)
	user := e.person("u1")
	agent := e.agent(user)
	workload := e.workload(sa3)
	ask := func(bearer, body string) (int, map[string]any) {
		return e.post("/v1/introspect", "application/x-www-form-urlencoded", bearer, body)
	}
	form := func(token string) string { return url.Values{"token": {token}}.Encode() }

	_, said := ask(workload, form(user.AccessToken))
	c, _ := payload(t, user.AccessToken)
	if said["active"] != true || said["sub"] != user.UID || said["kind"] != "user" || said["iss"] != c.Issuer ||
		said["exp"] != float64(c.Expiry.Time().Unix()) || said["auth_time"] != float64(c.AuthTime.Time().Unix()) {
		t.Errorf("a user's: %v", said)
	}
	if _, said = ask(workload, form(agent.AccessToken)); said["active"] != true || said["obo"] != user.UID || said["scope"] != "desk" {
		t.Errorf("an agent's: %v", said)
	}
	if _, said = ask(workload, form(workload)); said["active"] != true || said["kind"] != "workload" {
		t.Errorf("a workload's: %v", said)
	}
	inactive := func(what, token string) {
		t.Helper()
		if status, said := ask(workload, form(token)); status != 200 || said["active"] != false || len(said) != 1 {
			t.Errorf("%s: %d %v", what, status, said)
		}
	}
	inactive("nonsense", "x")
	inactive("a refresh token", user.RefreshToken)
	inactive("a token whose signature is another's", user.AccessToken[:len(user.AccessToken)-6]+"AAAAAA")

	// Only workloads may ask, and they have to say about what.
	for want, a := range map[int][2]string{401: {"", form(user.AccessToken)}, 403: {user.AccessToken, form(user.AccessToken)}, 400: {workload, ""}} {
		if status, said := ask(a[0], a[1]); status != want || said["active"] != nil {
			t.Errorf("%d %v, want %d", status, said, want)
		}
	}
	if status, _ := ask(agent.AccessToken, form(user.AccessToken)); status != 403 {
		t.Errorf("an agent asks: %d", status)
	}

	ac, _ := payload(t, agent.AccessToken)
	e.myAgents(http.MethodDelete, "/"+ac.SignIn, user.AccessToken, 200, nil)
	inactive("an agent whose sign-in was removed", agent.AccessToken)
	by := event.Origin{AuthType: event.AuthSystem, AuthID: "test"}
	if _, err := e.svc.Dir.SetDisabled(context.Background(), user.UID, true, by); err != nil {
		t.Fatal(err)
	}
	inactive("a disabled user", user.AccessToken)
	if _, err := e.svc.Dir.EraseUser(context.Background(), user.UID, by, time.Second); err != nil {
		t.Fatal(err)
	}
	inactive("a deleted user", user.AccessToken)
}
