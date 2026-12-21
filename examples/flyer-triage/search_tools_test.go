package flyertriage

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/agent"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
)

// claimCreds sends unsigned claims, which the test Data API trusts.
type claimCreds struct{ c caller.Claims }

func (c claimCreds) Apply(r *http.Request) {
	b, _ := json.Marshal(c.c)
	r.Header.Set(caller.PayloadHeader, base64.RawURLEncoding.EncodeToString(b))
}

func resultPaths(t *testing.T, out any) []string {
	t.Helper()
	b, _ := json.Marshal(out)
	var r struct{ Documents []struct{ Path string } }
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatalf("%s: %v", b, err)
	}
	ps := []string{}
	for _, d := range r.Documents {
		ps = append(ps, d.Path)
	}
	return ps
}

// An agent recalls by meaning with the data.search platform tool, and an
// agent outside the runtime with data_search over MCP. Both go through the
// Data API's search, so the demo rules decide what each one finds.
func TestSearchToolsFollowTheRules(t *testing.T) {
	s, wait := searchStack(t)
	alice, bob := caller.Claims{Sub: "alice"}, caller.Claims{Sub: "bob"}
	var last uint64
	for _, d := range []struct {
		who  caller.Claims
		path string
		doc  map[string]any
	}{
		{alice, "events/a-jazz", map[string]any{"owner": "alice", "status": "pending", "title": "Jazz night", "venue": "Blue Lantern"}},
		{alice, "events/a-poetry", map[string]any{"owner": "alice", "status": "pending", "title": "Poetry slam", "venue": "Library"}},
		{bob, "events/b-jazz", map[string]any{"owner": "bob", "status": "pending", "title": "Jazz night", "venue": "Blue Lantern"}},
	} {
		st, out := s.do(t, d.who, "POST", d.path, d.doc, nil)
		if st != 201 {
			t.Fatalf("create %s: %d %v", d.path, st, out)
		}
		last = max(last, uint64(out["version"].(float64)))
	}
	wait(last)
	// The projection catches up with the index before the searches.
	if st, _ := s.search(t, alice, map[string]any{"collection": "events", "text": "x", "minVersion": last}); st != 200 {
		t.Fatalf("search: %d", st)
	}

	obo := caller.Claims{Sub: "flyer-extractor", Kind: "agent", AgentRev: "flyer-extractor-1", ActOnBehalf: "alice", Scope: "events:read", Hops: 1}
	upload, _ := event.New(event.ObjectFinalized, "objects/flyers/alice/a.png",
		event.Origin{Source: "//test", AuthType: event.AuthUser, AuthID: "alice"}, nil)
	env := agent.Env{DataURL: s.srv.URL, Creds: claimCreds{obo}, Session: &agent.Session{Trigger: upload}}
	ag := &v1alpha1.Agent{Spec: v1alpha1.AgentSpec{Tools: []v1alpha1.ToolGrant{
		{Platform: agent.ToolDataSearch, Collections: []string{"events"}}}}}
	tools, err := agent.BuildTools(ag, nil)
	if err != nil {
		t.Fatal(err)
	}
	search := tools[0]
	if search.Def.Name != "data_search" || search.Writes || !strings.Contains(string(search.Def.InputSchema), `"enum":["events"]`) {
		t.Fatalf("tool %s writes %v schema %s", search.Def.Name, search.Writes, search.Def.InputSchema)
	}
	ctx := context.Background()
	out, err := search.Run(ctx, env, "call-1", json.RawMessage(`{"collection":"events","text":"jazz at the blue lantern"}`))
	if got := resultPaths(t, out); err != nil || len(got) != 2 || got[0] != "events/a-jazz" {
		t.Fatalf("agent for alice: %v %v", got, err)
	}
	if _, err := search.Run(ctx, env, "call-2", json.RawMessage(`{"collection":"flyers","text":"jazz"}`)); err == nil ||
		!strings.Contains(err.Error(), "not granted") {
		t.Errorf("ungranted collection: %v", err)
	}
	if _, err := search.Run(ctx, env, "call-3", json.RawMessage(`{"collection":"events","text":" "}`)); err == nil {
		t.Error("empty text accepted")
	}

	// Over MCP, with bob's own token: bob finds only his event.
	cs := mcpAs(t, s, bob, nil)
	res, msg := mcpCall(t, cs, "data_search", map[string]any{"collection": "events", "text": "jazz at the blue lantern"})
	if res.IsError {
		t.Fatalf("data_search: %s", msg)
	}
	if got := resultPaths(t, res.StructuredContent); len(got) != 1 || got[0] != "events/b-jazz" {
		t.Errorf("bob over MCP: %v", got)
	}
	if res, msg := mcpCall(t, cs, "data_search", map[string]any{"collection": "notes", "text": "jazz"}); !res.IsError || !strings.Contains(msg, "404") {
		t.Errorf("collection without an index: isError %v %q", res.IsError, msg)
	}
}
