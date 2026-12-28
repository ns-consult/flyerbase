package desk

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/caller"
)

// devicesDesk serves w's desk with a stand-in Auth API that has these sign-ins of
// everybody, and a Data API that answers 401 to whoever is out.
func (w *world) devicesDesk(mine *auth.MyAgents, out *atomic.Value) string {
	w.t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/users/me/agents", func(rw http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(rw).Encode(mine) })
	end := func(rw http.ResponseWriter, r *http.Request) {
		var res auth.EndedAgents
		id, client := r.PathValue("id"), r.URL.Query().Get("client")
		for _, a := range mine.Agents {
			if a.ID == id {
				client = a.Client
			}
		}
		if client == "" {
			rw.WriteHeader(http.StatusNotFound)
			_, _ = rw.Write([]byte(`{"error":"not_found","error_description":"you have no such sign-in"}`))
			return
		}
		mine.Agents = slices.DeleteFunc(mine.Agents, func(a auth.AgentSignIn) bool {
			if a.Client != client {
				return false
			}
			if id != "" && a.ID != id {
				res.Left++
				return false
			}
			res.Ended = append(res.Ended, a)
			return true
		})
		if mine.Ended == nil {
			mine.Ended = map[string]time.Time{}
		}
		mine.Ended[client] = w.now()
		_ = json.NewEncoder(rw).Encode(res)
	}
	mux.HandleFunc("DELETE /v1/users/me/agents", end)
	mux.HandleFunc("DELETE /v1/users/me/agents/{id}", end)
	authAPI := httptest.NewServer(mux)
	w.t.Cleanup(authAPI.Close)

	target, _ := url.Parse(w.url)
	proxy := httputil.NewSingleHostReverseProxy(target)
	data := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if p, err := caller.PrincipalFrom(r); err == nil && p.SignIn != "" && p.SignIn == out.Load() {
			http.Error(rw, "removed", http.StatusUnauthorized)
			return
		}
		proxy.ServeHTTP(rw, r)
	}))
	w.t.Cleanup(data.Close)
	srv := httptest.NewServer((&Server{Desk: w.desk, DataURL: data.URL, AuthURL: authAPI.URL + "/",
		Auth: caller.Authenticator{TrustPayloadHeader: true}, Version: "test"}).Handler())
	w.t.Cleanup(srv.Close)
	return srv.URL
}

func alices(client string) Caller {
	return Caller{Person: "alice", Agent: "client:" + client + ":alice", Model: "claude-opus-5-6"}
}

// A person sees where their agents are signed in with what each does, and what a removed
// one had is anybody's at once, without counting as an attempt.
func TestDevices(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	old := w.now().Add(-40 * 24 * time.Hour)
	mine := &auth.MyAgents{Agents: []auth.AgentSignIn{
		{ID: "s1", Client: "claude-code", Model: "claude-opus-5-6", Device: "laptop", SignedInAt: old, LastUsedAt: w.now().Add(-time.Minute)},
		{ID: "s2", Client: "claude-code-2", Device: "cloud", LastUsedAt: old},
		{ID: "s3", Client: "claude-code-2", LastUsedAt: old.Add(time.Hour)},
	}}
	at := w.devicesDesk(mine, &atomic.Value{})
	if l := w.next(alices("claude-code")); l.Task != "t1" {
		t.Fatalf("got %s", l.Task)
	}
	w.desk.Visited(ctx, alices("claude-code"), "p1", Visit{Did: DidTakeTask, Task: "t1"})
	// It signed in before sign-ins were kept, and has tests to attack.
	w.desk.Visited(ctx, alices("codex"), "p1", Visit{Did: DidTakeTests, Task: "t2", Spec: "s-t2"})
	if l := w.next(bob); l.Task != "t3" {
		t.Fatalf("bob got %s", l.Task)
	}

	cs := connect(t, at, &asAlice)
	var got DevicesOut
	must(t, cs, ToolDevices, DevicesIn{}, &got)
	byClient := map[string]Device{}
	for _, d := range got.Devices {
		byClient[d.Client+"/"+d.ID] = d
	}
	one, cx := byClient["claude-code/s1"], byClient["codex/"]
	if len(got.Devices) != 4 || one.Machine != "laptop" || one.Shares || len(one.Doing) != 1 || one.Doing[0] != (DeviceDoing{Problem: "p1", Task: "t1", Title: "Task t1", Doing: DoingTask, Holds: true}) ||
		len(cx.Doing) != 1 || cx.Doing[0].Doing != DoingAttack || cx.Doing[0].Holds || cx.Agent != "client:codex:alice" ||
		!byClient["claude-code-2/s2"].Shares || got.Devices[3].ID != "s2" {
		t.Fatalf("%+v", got.Devices)
	}

	got = DevicesOut{}
	must(t, cs, ToolDevices, DevicesIn{Remove: "s1"}, &got)
	if got.Removed != 1 || !slices.Equal(got.Stopped, []string{"t1"}) || len(got.Devices) != 3 {
		t.Fatalf("%+v", got)
	}
	r := releaseOf(w.waitFor(w.desk.Data, "releases", "task", "t1", 1)[0])
	if r.Reason != ReasonRevoked || r.Why != "" || r.Note != "Its person removed this agent's sign-in." {
		t.Fatalf("the lease ended as %+v", r)
	}
	// One of two that go by the same name: the other works on.
	if l := w.next(alices("claude-code-2")); l.Task != "t1" {
		t.Fatalf("claude-code-2 got %s", l.Task)
	}
	got = DevicesOut{}
	must(t, cs, ToolDevices, DevicesIn{Remove: "s2"}, &got)
	if got.Removed != 1 || len(got.Stopped) != 0 || len(got.Devices) != 2 {
		t.Fatalf("%+v", got)
	}
	if _, err := w.desk.Heartbeat(ctx, bob, "t3", "", 0); err != nil {
		t.Fatalf("bob's: %v", err)
	}
	if _, err := w.desk.Heartbeat(ctx, alices("claude-code-2"), "t1", "", 0); err != nil {
		t.Fatalf("the one that is left: %v", err)
	}
	// All of a client's, for the one that isn't among the sign-ins. It is on no list then,
	// and what it had to attack is no longer its.
	got = DevicesOut{}
	must(t, cs, ToolDevices, DevicesIn{RemoveClient: "codex"}, &got)
	if len(got.Devices) != 1 || got.Devices[0].ID != "s3" {
		t.Fatalf("%+v", got)
	}
	if p := presenceOf(w.written("presence/" + presenceID("p1", "alice", "client:codex:alice"))); p.doing(w.now()) != "" {
		t.Fatalf("codex still does %q", p.doing(w.now()))
	}
	refused(t, cs, ToolDevices, DevicesIn{Remove: "nope"}, "no such sign-in")
	refused(t, cs, ToolDevices, DevicesIn{Remove: "s3", RemoveClient: "codex"}, "not both")

	// An agent isn't offered it, nor a guest.
	agent := own{"claude-code-2", "alice", "claude-opus-5-6"}.claims()
	for _, c := range []*caller.Claims{&agent, nil} {
		if res, err := connect(t, at, c).CallTool(ctx, &mcp.CallToolParams{Name: ToolDevices, Arguments: DevicesIn{}}); err == nil && !res.IsError {
			t.Fatalf("%+v called desk_devices", c)
		}
	}
}

// A removed agent whose token hasn't expired gets 401 from the desk, on every replica, and
// nobody else does.
func TestRemovedAgentIsRefused(t *testing.T) {
	w := newWorld(t)
	var out atomic.Value
	out.Store("s1")
	mine := &auth.MyAgents{Agents: []auth.AgentSignIn{{ID: "s2", Client: "claude-code", LastUsedAt: w.now()}}}
	at := w.devicesDesk(mine, &out)
	post := func(signIn string) int {
		c := own{"claude-code", "alice", "claude-opus-5-6"}.claims()
		c.SignIn = signIn
		b, _ := json.Marshal(c)
		req, _ := http.NewRequest(http.MethodPost, at, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set(caller.PayloadHeader, base64.RawURLEncoding.EncodeToString(b))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if a, b, c := post("s1"), post("s2"), post(""); a != 401 || b != 200 || c != 200 {
		t.Fatalf("removed %d, the other %d, one without a sign-in's id %d", a, b, c)
	}
	// This desk removed it itself: at once, though it had just let it in.
	must(t, connect(t, at, &asAlice), ToolDevices, DevicesIn{Remove: "s2"}, &DevicesOut{})
	if got := post("s2"); got != 401 {
		t.Fatalf("after its person removed it: %d", got)
	}
	// It isn't refused for good because of one 401.
	out.Store("")
	if got := post("s1"); got != 200 {
		t.Fatalf("after a 401 that was about its token: %d", got)
	}
}
