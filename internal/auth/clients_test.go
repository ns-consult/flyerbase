package auth_test

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/auth"
)

func (e *env) signInClient(want int, userToken, client, model, scope string) *auth.Token {
	return e.call("/v1/token", want, url.Values{
		"grant_type": {auth.GrantTokenExchange}, "subject_token": {userToken}, "subject_token_type": {auth.TokenTypeJWT},
		"requested_token_type": {auth.TokenTypeClientAgent}, "client_id": {client}, "model": {model}, "scope": {scope},
	}, "", "")
}

func TestClientAgentActsForThePerson(t *testing.T) {
	e := setup(t)
	user := e.signIn(200, e.idp.token(t, "u1", "flyerbase-app", nil))
	uc, _ := payload(t, user.AccessToken)

	tok := e.signInClient(200, user.AccessToken, "claude-code", "claude-opus-5-5", "")
	c, _ := payload(t, tok.AccessToken)
	if c.Kind != auth.KindAgent || c.Subject != auth.ClientSubject("claude-code", uc.Subject) || tok.UID != c.Subject ||
		c.OnBehalfOf != uc.Subject || c.Scope != "desk" || c.Hops != 1 || c.AgentRevision != "claude-opus-5-5" ||
		!slices.Equal(c.Roles, []string{"contributor"}) {
		t.Fatalf("client agent claims %+v", c)
	}
	if tok.RefreshToken == "" || tok.Scope != "desk" {
		t.Fatalf("token %+v", tok)
	}

	// The Data API sees both the agent and the person.
	p := principal(t, tok.AccessToken)
	if !p.Delegated() || p.ID != c.Subject || p.OnBehalfOf != uc.Subject || p.AgentRev != "claude-opus-5-5" ||
		!slices.Equal(p.Scopes, []string{"desk"}) {
		t.Fatalf("principal %+v", p)
	}

	// Two people's Claude Code are two agents. One declared no model, and
	// its agent still has a revision, which agent writes need.
	other := e.signIn(200, e.idp.token(t, "u2", "flyerbase-app", nil))
	undeclared := e.signInClient(200, other.AccessToken, "claude-code", "", "")
	if c2, _ := payload(t, undeclared.AccessToken); c2.Subject == c.Subject || c2.AgentRevision != auth.UndeclaredModel {
		t.Fatalf("second person's client agent %+v, first %s", c2, c.Subject)
	}
	again := e.call("/v1/token", 200, url.Values{"grant_type": {auth.GrantRefresh}, "refresh_token": {undeclared.RefreshToken}}, "", "")
	if p2 := principal(t, again.AccessToken); p2.AgentRev != auth.UndeclaredModel {
		t.Fatalf("refreshed undeclared agent %+v", p2)
	}

	// Refresh keeps the agent, the person, the model and the scope, and is
	// never a user token.
	ref := e.call("/v1/token", 200, url.Values{"grant_type": {auth.GrantRefresh}, "refresh_token": {tok.RefreshToken}}, "", "")
	if rc, _ := payload(t, ref.AccessToken); rc.Subject != c.Subject || rc.OnBehalfOf != uc.Subject || rc.Kind != auth.KindAgent ||
		rc.Scope != "desk" || rc.AgentRevision != "claude-opus-5-5" {
		t.Fatalf("refreshed claims %+v", rc)
	}
}

func TestClientAgentSignInIsNarrow(t *testing.T) {
	e := setup(t)
	user := e.signIn(200, e.idp.token(t, "u1", "flyerbase-app", nil))

	e.signInClient(403, user.AccessToken, "unknown", "", "")              // not registered
	e.signInClient(400, user.AccessToken, "Claude Code", "", "")          // bad id
	e.signInClient(400, user.AccessToken, "claude-code", "two words", "") // bad model
	e.signInClient(403, user.AccessToken, "claude-code", "", "desk:lock") // outside the grant
	e.signInClient(403, user.AccessToken, "pinned", "gpt-9", "")          // model not allowed
	e.signInClient(401, "not-a-token", "claude-code", "", "")             // no person
	if tok := e.signInClient(200, user.AccessToken, "pinned", "claude-opus-5-5", "desk"); tok.Scope != "desk" {
		t.Fatalf("narrowed scope %q", tok.Scope)
	}

	// Anonymous people can't connect agents: independence goes by person.
	anon := e.call("/v1/accounts:signInAnonymously", 200, nil, "", "")
	e.signInClient(403, anon.AccessToken, "claude-code", "", "")

	// Only a person's own token: not an agent's, not a client agent's.
	agentTok := e.delegate(200, user.AccessToken, sa1, "flyers:read")
	e.signInClient(403, agentTok.AccessToken, "claude-code", "", "")
	client := e.signInClient(200, user.AccessToken, "claude-code", "", "")
	e.signInClient(403, client.AccessToken, "claude-code", "", "")

	// A client sign-in never takes an actor token.
	e.call("/v1/token", 400, url.Values{
		"grant_type": {auth.GrantTokenExchange}, "subject_token": {user.AccessToken}, "subject_token_type": {auth.TokenTypeJWT},
		"requested_token_type": {auth.TokenTypeClientAgent}, "client_id": {"claude-code"},
		"actor_token": {e.cluster.token(t, sa1, "flyerbase-auth", nil)},
	}, "", "")
}

func TestDisabledPersonStopsTheirAgent(t *testing.T) {
	e := setup(t)
	admin := e.call("/v1/token", 200, url.Values{
		"grant_type": {auth.GrantTokenExchange}, "subject_token_type": {auth.TokenTypeJWT},
		"subject_token": {e.cluster.token(t, sa4, "flyerbase-auth", nil)},
	}, "", "").AccessToken
	user := e.signIn(200, e.idp.token(t, "u1", "flyerbase-app", nil))
	uc, _ := payload(t, user.AccessToken)
	client := e.signInClient(200, user.AccessToken, "claude-code", "", "")
	refresh := url.Values{"grant_type": {auth.GrantRefresh}, "refresh_token": {client.RefreshToken}}

	disable := func(v string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, e.api.URL+"/v1/accounts:setDisabled",
			strings.NewReader(`{"uid":"`+uc.Subject+`","disabled":`+v+`}`))
		req.Header.Set("Authorization", "Bearer "+admin)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("setDisabled: %d", resp.StatusCode)
		}
	}
	disable("true")
	e.call("/v1/token", 403, refresh, "", "")
	disable("false")
	e.call("/v1/token", 200, refresh, "", "")
}
