package auth_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/liveauth"
)

// myAgents sends a request about somebody's own agents, and reads the answer into out.
func (e *env) myAgents(method, path, bearer string, want int, out any) {
	e.t.Helper()
	req, _ := http.NewRequest(method, e.api.URL+"/v1/users/me/agents"+path, nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var raw json.RawMessage
	_ = json.NewDecoder(resp.Body).Decode(&raw)
	if resp.StatusCode != want {
		e.t.Fatalf("%s %s: %d, want %d: %s", method, path, resp.StatusCode, want, raw)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			e.t.Fatal(err)
		}
	}
}

func (e *env) list(bearer string) []auth.AgentSignIn {
	e.t.Helper()
	var out auth.MyAgents
	e.myAgents(http.MethodGet, "", bearer, 200, &out)
	return out.Agents
}

// connect signs claude-code or another client in on a machine.
func (e *env) connect(user, client, device string) *auth.Token {
	e.t.Helper()
	return e.call("/v1/token", 200, url.Values{
		"grant_type": {auth.GrantTokenExchange}, "subject_token": {user}, "subject_token_type": {auth.TokenTypeJWT},
		"requested_token_type": {auth.TokenTypeClientAgent}, "client_id": {client}, "device": {device},
	}, "", "")
}

func (e *env) refresh(want int, token, device string) *auth.Token {
	e.t.Helper()
	return e.call("/v1/token", want, url.Values{"grant_type": {auth.GrantRefresh}, "refresh_token": {token}, "device": {device}}, "", "")
}

// A person sees where their agents are signed in and ends one, on one machine only.
func TestMyAgents(t *testing.T) {
	e := setup(t)
	now := time.Now()
	e.svc.Issuer.Now = func() time.Time { return now }
	user := e.signIn(200, e.idp.token(t, "u1", "flyerbase-app", nil))
	if got := e.list(user.AccessToken); got == nil || len(got) != 0 {
		t.Fatalf("before any: %v", got)
	}
	laptop := e.connect(user.AccessToken, "claude-code", "  ann's\x1b laptop\n")
	now = now.Add(time.Second)
	cloud := e.connect(user.AccessToken, "claude-code", strings.Repeat("é", 100))
	got := e.list(user.AccessToken)
	if len(got) != 2 || got[0].Device != strings.Repeat("é", 64) || got[1].Device != "ann's laptop" || got[1].Client != "claude-code" ||
		got[1].SignedInAt.IsZero() || got[0].ID == got[1].ID {
		t.Fatalf("%+v", got)
	}
	// A refresh keeps the sign-in, and is noted once an hour.
	now = now.Add(10 * time.Minute)
	laptop = e.refresh(200, laptop.RefreshToken, "")
	if c, _ := payload(t, laptop.AccessToken); c.SignIn != got[1].ID {
		t.Fatalf("sid %q after a refresh, want %q", c.SignIn, got[1].ID)
	}
	if again := e.list(user.AccessToken); !again[1].LastUsedAt.Equal(got[1].LastUsedAt) {
		t.Fatalf("a use soon after was written down: %+v", again)
	}
	now = now.Add(50 * time.Minute)
	laptop = e.refresh(200, laptop.RefreshToken, "")
	user = e.signIn(200, e.idp.token(t, "u1", "flyerbase-app", nil))
	if again := e.list(user.AccessToken); again[0].ID != got[1].ID || !again[0].LastUsedAt.After(got[1].LastUsedAt) {
		t.Fatalf("a use an hour later: %+v", again)
	}

	var ended auth.EndedAgents
	for range 2 { // again changes nothing
		e.myAgents(http.MethodDelete, "/"+got[1].ID, user.AccessToken, 200, &ended)
		if len(ended.Ended) != 1 || ended.Ended[0].ID != got[1].ID || ended.Left != 1 {
			t.Fatalf("ended %+v", ended)
		}
	}
	e.refresh(401, laptop.RefreshToken, "")
	e.refresh(200, cloud.RefreshToken, "")
	if left := e.list(user.AccessToken); len(left) != 1 || left[0].ID != got[0].ID {
		t.Fatalf("left %+v", left)
	}
	// Signing in again on the laptop works at once.
	if back := e.connect(user.AccessToken, "claude-code", "laptop"); e.refresh(200, back.RefreshToken, "") == nil {
		t.Fatal("no token")
	}
	// Only the newest event stays.
	if n := streamTypes(t, e)[event.AgentsUpdated]; n != 1 {
		t.Fatalf("%d events of where agents are signed in", n)
	}

	// All of a client's, and no other client's.
	other := e.connect(user.AccessToken, "pinned2", "x")
	e.myAgents(http.MethodDelete, "?client=claude-code", user.AccessToken, 200, &ended)
	if len(ended.Ended) != 2 || ended.Left != 0 {
		t.Fatalf("ended %+v", ended)
	}
	e.refresh(401, cloud.RefreshToken, "")
	e.refresh(200, other.RefreshToken, "")
}

// Nobody sees or ends somebody else's, and an agent not even its own person's.
func TestMyAgentsAreMine(t *testing.T) {
	e := setup(t)
	ann := e.signIn(200, e.idp.token(t, "u1", "flyerbase-app", nil))
	bob := e.signIn(200, e.idp.token(t, "u2", "flyerbase-app", nil))
	agent := e.connect(ann.AccessToken, "claude-code", "laptop")
	id := e.list(ann.AccessToken)[0].ID
	if got := e.list(bob.AccessToken); len(got) != 0 {
		t.Fatalf("bob sees %+v", got)
	}
	e.myAgents(http.MethodDelete, "/"+id, bob.AccessToken, 404, nil)
	e.myAgents(http.MethodDelete, "?client=claude-code", bob.AccessToken, 200, nil)
	for _, c := range []struct {
		token string
		want  int
	}{{agent.AccessToken, 403}, {e.delegate(200, ann.AccessToken, sa1, "flyers:read").AccessToken, 403}, {agent.RefreshToken, 401}, {"", 401}} {
		e.myAgents(http.MethodGet, "", c.token, c.want, nil)
		e.myAgents(http.MethodDelete, "/"+id, c.token, c.want, nil)
	}
	e.myAgents(http.MethodDelete, "", ann.AccessToken, 400, nil)
	e.myAgents(http.MethodDelete, "?client=No+Such", ann.AccessToken, 400, nil)
	e.refresh(200, agent.RefreshToken, "")
}

// oldToken is a refresh token as the Auth API gave them out before it kept sign-ins.
func (e *env) oldToken(uid, client, id string, at time.Time) string {
	e.t.Helper()
	signer, err := e.svc.Issuer.Keys.Signer()
	if err != nil {
		e.t.Fatal(err)
	}
	tok, err := jwt.Signed(signer).Claims(map[string]any{"iss": e.svc.Issuer.URL, "aud": e.svc.Issuer.URL + "#refresh", "sub": uid,
		"iat": at.Unix(), "exp": at.Add(time.Hour).Unix(), "jti": id, "typ": "client-refresh", "client": client, "scope": "desk"}).Serialize()
	if err != nil {
		e.t.Fatal(err)
	}
	return tok
}

// A sign-in from before they were kept goes on, shows once it is used, once only, and
// ends like any other.
func TestMyAgentsFromBefore(t *testing.T) {
	e := setup(t)
	user := e.signIn(200, e.idp.token(t, "u1", "flyerbase-app", nil))
	at := time.Now().Add(-10 * time.Minute)
	first, second := e.oldToken(user.UID, "claude-code", "t1", at), e.oldToken(user.UID, "claude-code", "t2", at)
	next := e.refresh(200, first, "laptop")
	e.refresh(200, first, "laptop")
	next = e.refresh(200, next.RefreshToken, "")
	got := e.list(user.AccessToken)
	if len(got) != 1 || got[0].Device != "laptop" || !got[0].SignedInAt.IsZero() || got[0].LastUsedAt.IsZero() {
		t.Fatalf("%+v", got)
	}
	e.myAgents(http.MethodDelete, "/"+got[0].ID, user.AccessToken, 200, nil)
	for _, tok := range []string{first, second, next.RefreshToken} {
		e.refresh(401, tok, "")
	}
	// Another client's goes on, until all of that client's are ended, unseen as it is.
	codex := e.oldToken(user.UID, "pinned2", "t3", at)
	e.myAgents(http.MethodDelete, "?client=pinned2", user.AccessToken, 200, nil)
	e.refresh(401, codex, "")
	if got := e.list(user.AccessToken); len(got) != 0 {
		t.Fatalf("%+v", got)
	}
}

// An agent that signs out ends its own sign-in, with its refresh token.
func TestRevoke(t *testing.T) {
	e := setup(t)
	user := e.signIn(200, e.idp.token(t, "u1", "flyerbase-app", nil))
	one, two := e.connect(user.AccessToken, "claude-code", "one"), e.connect(user.AccessToken, "claude-code", "two")
	unused := e.oldToken(user.UID, "claude-code", "t0", time.Now().Add(-time.Minute))
	for _, tok := range []string{one.RefreshToken, one.RefreshToken, "nonsense", e.oldToken(user.UID, "claude-code", "t1", time.Now())} {
		e.call("/v1/revoke", 200, url.Values{"token": {tok}}, "", "")
	}
	e.call("/v1/revoke", 400, url.Values{"token": {user.RefreshToken}}, "", "")
	e.call("/v1/revoke", 400, url.Values{"x": {"y"}}, "", "")
	e.refresh(401, one.RefreshToken, "")
	e.refresh(200, two.RefreshToken, "")
	e.refresh(200, user.RefreshToken, "")
	e.refresh(200, unused, "three") // another machine's, from before sign-ins were kept
	if got := e.list(user.AccessToken); len(got) != 2 || got[0].Device != "three" || got[1].Device != "two" {
		t.Fatalf("%+v", got)
	}
}

// Services that follow the identity stream refuse a removed agent's token before it
// expires, also after they were started anew, and no other.
func TestRemovedAgentIsRefusedAtOnce(t *testing.T) {
	e := setup(t)
	user := e.signIn(200, e.idp.token(t, "u1", "flyerbase-app", nil))
	gone, stays := e.connect(user.AccessToken, "claude-code", "one"), e.connect(user.AccessToken, "claude-code", "two")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	start := func() *liveauth.Watcher { return liveauth.Start(ctx, e.js, "acme", "dev", 10*time.Second) }
	ask := func(w *liveauth.Watcher, tok string) error {
		_, p64 := payload(t, tok)
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set(caller.PayloadHeader, p64)
		_, err := caller.Authenticator{TrustPayloadHeader: true, Live: w}.Principal(r)
		return err
	}
	w := start()
	for _, tok := range []string{gone.AccessToken, stays.AccessToken, user.AccessToken} {
		if err := ask(w, tok); err != nil {
			t.Fatal(err)
		}
	}
	told := make(chan string, 10)
	w.Subscribe(func(uid string) { told <- uid })
	c, _ := payload(t, gone.AccessToken)
	e.myAgents(http.MethodDelete, "/"+c.SignIn, user.AccessToken, 200, nil)
	select {
	case uid := <-told:
		if uid != user.UID {
			t.Fatalf("told of %s", uid)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("not told in 10 s")
	}
	for _, w := range []*liveauth.Watcher{w, start()} {
		if err := ask(w, gone.AccessToken); !errors.Is(err, caller.ErrSignInEnded) || !errors.Is(err, caller.ErrUnauthenticated) {
			t.Fatalf("the removed one: %v", err)
		}
		for _, tok := range []string{stays.AccessToken, user.AccessToken} {
			if err := ask(w, tok); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// Erasing somebody leaves nothing of where their agents were signed in.
func TestEraseUserForgetsTheirAgents(t *testing.T) {
	e := setup(t)
	user := e.signIn(200, e.idp.token(t, "u1", "flyerbase-app", nil))
	e.connect(user.AccessToken, "claude-code", "ann's laptop")
	if _, err := e.svc.Dir.EraseUser(context.Background(), user.UID, event.Origin{AuthType: event.AuthSystem, AuthID: "test"}, time.Second); err != nil {
		t.Fatal(err)
	}
	if n := streamTypes(t, e)[event.AgentsUpdated]; n != 0 {
		t.Fatalf("%d left", n)
	}
}

// readOnly is a log that takes no writes.
type readOnly struct{ jetstream.JetStream }

func (readOnly) Publish(context.Context, string, []byte, ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	return nil, errors.New("no write")
}

// An agent goes on when only the note of its last use can't be written, but one that was
// removed doesn't, and one that isn't in the record yet waits until it can be.
func TestRefreshWithoutItsNote(t *testing.T) {
	e := setup(t)
	now := time.Now()
	e.svc.Issuer.Now = func() time.Time { return now }
	user := e.signIn(200, e.idp.token(t, "u1", "flyerbase-app", nil))
	works := e.connect(user.AccessToken, "claude-code", "a")
	now = now.Add(59*time.Minute + 59*time.Second)
	works = e.refresh(200, works.RefreshToken, "") // no note is due yet
	now = now.Add(2 * time.Second)
	user = e.signIn(200, e.idp.token(t, "u1", "flyerbase-app", nil))
	removed := e.connect(user.AccessToken, "pinned2", "b")
	e.myAgents(http.MethodDelete, "?client=pinned2", user.AccessToken, 200, nil)
	js := e.svc.Dir.JS
	e.svc.Dir.JS = readOnly{js}
	defer func() { e.svc.Dir.JS = js }()
	e.refresh(200, works.RefreshToken, "")
	e.refresh(401, removed.RefreshToken, "")
	e.refresh(500, e.oldToken(user.UID, "claude-code", "t1", now), "")
}
