package console

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/agent"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/modelgw"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

var now = time.Date(2026, 12, 22, 10, 30, 0, 0, time.UTC)

func testSwarm(t *testing.T) *v1alpha1.Swarm {
	t.Helper()
	sw := &v1alpha1.Swarm{Metadata: v1alpha1.ObjectMeta{Name: "triage"}, Spec: v1alpha1.SwarmSpec{
		Members: []v1alpha1.SwarmMember{{Agent: "extractor", Roles: []string{"extract"}}, {Agent: "checker", Roles: []string{"check"}}},
		Board:   v1alpha1.SwarmBoard{Collection: "boards"},
		Roles:   []v1alpha1.SwarmRole{{Name: "extract"}, {Name: "check", Lease: "2m"}},
		Budget:  v1alpha1.SwarmBudget{Tokens: 10000, Window: "1h"},
		MaxHops: 4,
	}}
	if err := sw.Validate(); err != nil {
		t.Fatal(err)
	}
	return sw
}

func obj(apiVersion, kind, name string, fields map[string]any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": apiVersion, "kind": kind,
		"metadata": map[string]any{"name": name, "namespace": "fb-demo-dev", "labels": map[string]any{"app.kubernetes.io/part-of": "flyerbase"}}}}
	for k, v := range fields {
		u.Object[k] = v
	}
	return u
}

func fakeKube() *dynfake.FakeDynamicClient {
	gvrs := map[schema.GroupVersionResource]string{deploymentsGVR: "DeploymentList", functionsGVR: "FunctionList", swarmRunsGVR: "SwarmRunList"}
	return dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), gvrs,
		obj("apps/v1", "Deployment", "flyerbase-data", map[string]any{"spec": map[string]any{"replicas": int64(2)}, "status": map[string]any{"readyReplicas": int64(2)}}),
		obj("apps/v1", "Deployment", "flyerbase-rules", map[string]any{"spec": map[string]any{"replicas": int64(2)}, "status": map[string]any{"readyReplicas": int64(1)}}),
		obj("apps/v1", "Deployment", "flyerbase-modelgw", map[string]any{"spec": map[string]any{"replicas": int64(1)},
			"status": map[string]any{"conditions": []any{map[string]any{"type": "Available", "status": "False", "message": "image pull back-off"}}}}),
		obj("flyerbase.dev/v1alpha1", "Function", "extractor", map[string]any{"status": map[string]any{"url": "http://extractor.fb-demo-dev.svc",
			"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}}),
		obj("flyerbase.dev/v1alpha1", "Function", "checker", map[string]any{"status": map[string]any{
			"conditions": []any{map[string]any{"type": "Ready", "status": "False", "reason": "BuildFailed", "message": "no buildpack matched"}}}}),
	)
}

type fixture struct {
	s   *Server
	js  jetstream.JetStream
	log *commitlog.Log
	srv *httptest.Server
}

func setup(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	_, js := testenv.NATS(t)
	if _, err := js.CreateOrUpdateStream(ctx, agent.StreamConfig("demo", "dev", 1)); err != nil {
		t.Fatal(err)
	}
	l := &commitlog.Log{JS: js, Scope: subject.Scope{Project: "demo", Env: "dev", Database: "default"}}
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	sw := testSwarm(t)
	budget := &modelgw.MemoryBudget{}
	if _, err := budget.Add(ctx, modelgw.SwarmKey(sw, now), 8500); err != nil {
		t.Fatal(err)
	}
	s := &Server{Project: "demo", Env: "dev", Database: "default", Shards: 1, Namespace: "fb-demo-dev",
		Swarms: []*v1alpha1.Swarm{sw}, JS: js, Budget: budget, Kube: fakeKube(), Now: func() time.Time { return now }}
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return &fixture{s: s, js: js, log: l, srv: srv}
}

var origin = event.Origin{Source: "//flyerbase/test", AuthType: event.AuthAgent, AuthID: "extractor", AgentRevision: "extractor-test"}

func (f *fixture) post(t *testing.T, id string, expect uint64, doc map[string]any) uint64 {
	t.Helper()
	typ := event.DocumentCreated
	if expect > 0 {
		typ = event.DocumentUpdated
	}
	ev, err := event.New(typ, "boards/"+id, origin, event.DocumentData{New: doc})
	if err != nil {
		t.Fatal(err)
	}
	seq, err := f.log.Append(context.Background(), "boards/"+id, expect, ev)
	if err != nil {
		t.Fatal(err)
	}
	return seq
}

func (f *fixture) agentEvent(t *testing.T, agentName, session, typ string, data any) {
	t.Helper()
	ev, err := event.New(typ, "agents/"+agentName+"/sessions/"+session, origin, data)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(ev)
	if _, err := f.js.Publish(context.Background(), subject.AgentSession("demo", "dev", agentName, session), raw); err != nil {
		t.Fatal(err)
	}
}

func getJSON(t *testing.T, url string, v any) {
	t.Helper()
	r, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Body.Close() }()
	if r.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(r.Body)
		t.Fatalf("GET %s: %d %s", url, r.StatusCode, b)
	}
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		t.Fatal(err)
	}
}

// A swarm page puts together the board from the commit log, sessions from
// the agents stream, the shared budget and each member's Function.
func TestSwarmPage(t *testing.T) {
	f := setup(t)
	seq := f.post(t, "flyer-1", 0, map[string]any{"topic": "Extract jazz night", "role": "extract", "status": "open", "author": "extractor"})
	f.post(t, "flyer-1", seq, map[string]any{"topic": "Extract jazz night", "role": "extract", "status": "claimed", "author": "extractor",
		"claim": map[string]any{"agent": "extractor", "session": "s1", "expiresAt": "2026-12-22T10:35:00Z"}})
	f.post(t, "flyer-2", 0, map[string]any{"topic": "Check overlap", "role": "check", "status": "done", "author": "extractor", "result": map[string]any{"conflict": true},
		"tokens": 1234, "attempts": []any{map[string]any{"tokens": 900}}})
	f.post(t, "venue-notes", 0, map[string]any{"topic": "Venue list", "author": "checker", "data": map[string]any{}})

	f.agentEvent(t, "extractor", "s1", event.AgentStep, agent.Step{Session: "s1", Turn: 1, Model: "vision", Usage: modelgw.Usage{InputTokens: 300, OutputTokens: 50}})
	f.agentEvent(t, "extractor", "s1", event.ToolCalled, map[string]any{"session": "s1", "tool": "swarm.claim"})
	f.agentEvent(t, "extractor", "s1", event.AgentStep, agent.Step{Session: "s1", Turn: 2, Model: "vision", Usage: modelgw.Usage{InputTokens: 400, OutputTokens: 60}})
	f.agentEvent(t, "checker", "s2", event.AgentStep, agent.Step{Session: "s2", Turn: 1, Usage: modelgw.Usage{InputTokens: 100}})
	f.agentEvent(t, "checker", "s2", event.AgentSessionEnded, agent.Ended{Session: "s2", Outcome: "failed", Turns: 1, Tokens: 100, Reason: "tool denied"})
	f.agentEvent(t, "checker", "s3", event.AgentSessionEnded, agent.Ended{Session: "s3", Outcome: agent.Ignored})
	// Another agent's session is not this swarm's.
	f.agentEvent(t, "publisher", "s9", event.AgentStep, agent.Step{Session: "s9", Turn: 1})

	var d SwarmDetail
	getJSON(t, f.srv.URL+"/api/swarms/triage", &d)
	if len(d.Errors) > 0 {
		t.Fatalf("errors: %v", d.Errors)
	}
	if d.Budget == nil || d.Budget.Used != 8500 || d.Budget.Limit != 10000 || d.Budget.Window != "1h" ||
		!d.Budget.ResetsAt.Equal(time.Date(2026, 12, 22, 11, 0, 0, 0, time.UTC)) {
		t.Fatalf("budget = %+v", d.Budget)
	}
	status := map[string]string{}
	for _, task := range d.Board {
		status[task.ID] = task.Status
		if task.ID == "flyer-2" && (task.Tokens != 1234 || len(task.AttemptTokens) != 1 || task.AttemptTokens[0] != 900) {
			t.Fatalf("task spend %d, earlier %v", task.Tokens, task.AttemptTokens)
		}
	}
	want := map[string]string{"flyer-1": "claimed", "flyer-2": "done", "venue-notes": "note"}
	if len(status) != len(want) {
		t.Fatalf("board = %v, want %v", status, want)
	}
	for k, v := range want {
		if status[k] != v {
			t.Fatalf("board = %v, want %v", status, want)
		}
	}
	if len(d.Sessions) != 2 {
		t.Fatalf("sessions = %+v, want s1 and s2 (ignored and other agents left out)", d.Sessions)
	}
	byID := map[string]Session{}
	for _, s := range d.Sessions {
		byID[s.ID] = s
	}
	if s := byID["s1"]; s.Agent != "extractor" || s.Outcome != "" || s.Turns != 2 || s.Tokens != 810 || s.Tools != 1 {
		t.Fatalf("s1 = %+v", s)
	}
	if s := byID["s2"]; s.Outcome != "failed" || s.Reason != "tool denied" || s.Tokens != 100 {
		t.Fatalf("s2 = %+v", s)
	}
	if len(d.Members) != 2 {
		t.Fatalf("members = %+v", d.Members)
	}
	ex, ch := d.Members[0], d.Members[1]
	if ex.Agent != "extractor" || ex.Active != 1 || ex.Tokens != 810 || ex.Function == nil || ex.Function.State != "ready" {
		t.Fatalf("extractor = %+v", ex)
	}
	if ch.Failed != 1 || ch.Function == nil || ch.Function.State != "down" || ch.Function.Detail != "BuildFailed: no buildpack matched" {
		t.Fatalf("checker = %+v %+v", ch, ch.Function)
	}

	r, _ := http.Get(f.srv.URL + "/api/swarms/nope")
	if r.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown swarm: %d", r.StatusCode)
	}
}

// The front page lists services by state and summarizes each swarm.
func TestOverview(t *testing.T) {
	f := setup(t)
	f.post(t, "a", 0, map[string]any{"topic": "x", "role": "check", "status": "open"})
	var o Overview
	getJSON(t, f.srv.URL+"/api/overview", &o)
	if len(o.Errors) > 0 {
		t.Fatalf("errors: %v", o.Errors)
	}
	states := map[string]string{}
	for _, s := range o.Services {
		states[s.Kind+"/"+s.Name] = s.State
	}
	want := map[string]string{"Deployment/flyerbase-data": "ready", "Deployment/flyerbase-rules": "progressing",
		"Deployment/flyerbase-modelgw": "down", "Function/extractor": "ready", "Function/checker": "down"}
	for k, v := range want {
		if states[k] != v {
			t.Fatalf("services = %v, want %v", states, want)
		}
	}
	if len(o.Swarms) != 1 || o.Swarms[0].Ready != 1 || o.Swarms[0].Board["open"] != 1 || o.Swarms[0].Budget.Used != 8500 {
		t.Fatalf("swarms = %+v", o.Swarms)
	}
}

// Without Kubernetes, a budget or any events the console still answers.
func TestOverviewWithoutBackends(t *testing.T) {
	s := &Server{Project: "demo", Env: "dev", Database: "default", Swarms: []*v1alpha1.Swarm{testSwarm(t)}}
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	var o Overview
	getJSON(t, srv.URL+"/api/overview", &o)
	if len(o.Services) != 0 || len(o.Swarms) != 1 || o.Swarms[0].Budget != nil {
		t.Fatalf("overview = %+v", o)
	}
}

// The live feed ends when the console is told to stop.
func TestLiveFeedStops(t *testing.T) {
	f := setup(t)
	stopping := make(chan struct{})
	f.s.Stopping = stopping
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, f.srv.URL+"/api/swarms/triage/live", nil)
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Body.Close() }()
	close(stopping)
	if _, err := io.ReadAll(r.Body); err != nil {
		t.Errorf("the feed didn't end: %v", err)
	}
}

// The live feed streams member steps and board changes as they land.
func TestLiveFeed(t *testing.T) {
	f := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, f.srv.URL+"/api/swarms/triage/live", nil)
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Body.Close() }()
	if ct := r.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	lines := bufio.NewScanner(r.Body)
	lines.Scan() // ": live" comment: both consumers are in place
	f.agentEvent(t, "checker", "s5", event.AgentStep, agent.Step{Session: "s5", Turn: 1, Model: "fast", StopReason: "tool_use", Usage: modelgw.Usage{InputTokens: 10, OutputTokens: 5}})
	f.agentEvent(t, "publisher", "s6", event.AgentStep, agent.Step{Session: "s6", Turn: 1})
	f.post(t, "t1", 0, map[string]any{"topic": "Check it", "role": "check", "status": "open", "author": "extractor"})

	var got []Activity
	for len(got) < 2 && lines.Scan() {
		data, ok := strings.CutPrefix(lines.Text(), "data: ")
		if !ok {
			continue
		}
		var a Activity
		if err := json.Unmarshal([]byte(data), &a); err != nil {
			t.Fatal(err)
		}
		got = append(got, a)
	}
	if len(got) != 2 {
		t.Fatalf("got %+v", got)
	}
	kinds := map[string]Activity{}
	for _, a := range got {
		kinds[a.Kind] = a
	}
	if a := kinds["step"]; a.Agent != "checker" || a.Text != "turn 1 on fast, 15 tokens (tool_use)" {
		t.Fatalf("step = %+v", a)
	}
	if a := kinds["board"]; a.Task == nil || a.Task.ID != "t1" || a.Text != `check "Check it" is open` {
		t.Fatalf("board = %+v", a)
	}
}

// The page is served with a policy that allows only its own script.
func TestPage(t *testing.T) {
	f := setup(t)
	for _, p := range []string{"/", "/app.js", "/map.js", "/press.js", "/sample.js", "/inbox.js", "/launch.js", "/problems.js", "/admin.js", "/menu.js", "/app.css"} {
		r, err := http.Get(f.srv.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Body.Close()
		if r.StatusCode != http.StatusOK || !strings.Contains(r.Header.Get("Content-Security-Policy"), "script-src 'self'") {
			t.Fatalf("%s: %d %q", p, r.StatusCode, r.Header.Get("Content-Security-Policy"))
		}
	}
}

// The page asks the desk for its problems only when the console serves one.
func TestOverviewDesk(t *testing.T) {
	f := setup(t)
	for _, desk := range []*url.URL{nil, {Scheme: "http", Host: "desk.invalid"}} {
		f.s.Desk = desk
		var o Overview
		getAs(t, http.DefaultClient, f.srv.URL+"/api/overview", &o)
		if o.Desk != (desk != nil) {
			t.Fatalf("desk %v: overview says %v", desk, o.Desk)
		}
	}
}

// A task the verifier sent back keeps its earlier tries; the map shows the count.
func TestBoardTaskAttempts(t *testing.T) {
	ev, err := event.New(event.DocumentUpdated, "boards/t1", event.Origin{AuthType: "agent", AuthID: "v"}, event.DocumentData{New: map[string]any{
		"topic": "Mixed-type order", "role": "build", "status": "open", "parent": "run-x", "dependsOn": []any{"t0"},
		"verification": map[string]any{"verdict": "rejected", "agent": "v"},
		"attempts": []any{
			map[string]any{"verification": map[string]any{"verdict": "rejected"}},
			map[string]any{"claim": map[string]any{"agent": "w"}, "lapsed": "out_of_time"},
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(ev)
	task, ok := boardTask(raw)
	if !ok || task.Attempts != 2 || task.Rejected != 1 || task.LastTry != "lapsed" || task.Verification["verdict"] != "rejected" || len(task.DependsOn) != 1 {
		t.Fatalf("task = %+v, ok %v", task, ok)
	}
}
