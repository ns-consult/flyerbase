package console

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/agent"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/modelgw"
	"github.com/ns-consult/flyerbase/internal/subject"
)

func runsFixture(t *testing.T) (*fixture, *Runs, modelgw.KVRuns) {
	t.Helper()
	f := setup(t)
	ctx := context.Background()
	kv, err := f.js.CreateOrUpdateKeyValue(ctx, modelgw.RunsBucket("demo", "dev", 1))
	if err != nil {
		t.Fatal(err)
	}
	sharded, err := commitlog.NewSharded(f.js, subject.Scope{Project: "demo", Env: "dev", Database: "default"}, 1, 5*time.Second, 3)
	if err != nil {
		t.Fatal(err)
	}
	store := modelgw.KVRuns{KV: kv}
	return f, &Runs{Server: f.s, Log: sharded, Store: store}, store
}

func (f *fixture) createRun(t *testing.T, run v1alpha1.SwarmRun) {
	t.Helper()
	run.TypeMeta = metav1.TypeMeta{APIVersion: "flyerbase.dev/v1alpha1", Kind: "SwarmRun"}
	run.Namespace = "fb-demo-dev"
	raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&run)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Kube.Resource(swarmRunsGVR).Namespace("fb-demo-dev").Create(context.Background(), &unstructured.Unstructured{Object: raw}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) getRun(t *testing.T, name string) v1alpha1.SwarmRun {
	t.Helper()
	u, err := f.s.Kube.Resource(swarmRunsGVR).Namespace("fb-demo-dev").Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var run v1alpha1.SwarmRun
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &run); err != nil {
		t.Fatal(err)
	}
	return run
}

func pass(t *testing.T, r *Runs) {
	t.Helper()
	if err := r.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// A run posts its goal on the board, follows the members' work by the
// goal's correlation, succeeds when the goal task is done and is then over
// for the model gateway.
func TestSwarmRunLifecycle(t *testing.T) {
	f, r, store := runsFixture(t)
	ctx := context.Background()
	f.createRun(t, v1alpha1.SwarmRun{ObjectMeta: metav1.ObjectMeta{Name: "weekly"}, Spec: v1alpha1.SwarmRunSpec{
		Swarm: "triage", Role: "check", Goal: v1alpha1.Goal{Text: "Check this week's flyers", DoneWhen: "every flyer has a result"},
		Data: &runtime.RawExtension{Raw: []byte(`{"week":"2026-W52"}`)}, Budget: v1alpha1.RunBudget{Tokens: 5000},
	}})
	pass(t, r)
	run := f.getRun(t, "weekly")
	if run.Status.Phase != v1alpha1.RunRunning || run.Status.Correlation == "" || run.Status.Goal != "boards/run-weekly" || run.Status.StartedAt == nil {
		t.Fatalf("after posting: %+v", run.Status)
	}
	l, _ := r.Log.Log("boards/run-weekly")
	goal, version, found, err := l.Current(ctx, "boards/run-weekly")
	if err != nil || !found {
		t.Fatalf("goal not on the board: %v", err)
	}
	var d event.DocumentData
	_ = json.Unmarshal(goal.Data, &d)
	if d.New["role"] != "check" || d.New["status"] != agent.BoardOpen || goal.AuthType != event.AuthOperator ||
		goal.AuthID != "swarmrun/fb-demo-dev/weekly" || goal.CorrelationID != run.Status.Correlation {
		t.Fatalf("goal = %+v %+v", goal, d.New)
	}
	// Agents' triggers match on the subject the Data API would give it.
	if goal.Subject != "documents/boards/run-weekly" {
		t.Fatalf("goal subject = %q: no agent's trigger would match it", goal.Subject)
	}
	if in := d.New["data"].(map[string]any)["input"].(map[string]any); in["week"] != "2026-W52" {
		t.Fatalf("goal data = %+v", d.New["data"])
	}
	rec, ok, _ := store.Run(ctx, run.Status.Correlation)
	if !ok || rec.Name != "fb-demo-dev/weekly" || rec.Tokens != 5000 || rec.Stopped {
		t.Fatalf("run record = %+v %v", rec, ok)
	}

	// A member claims the goal in a session the goal caused, and spends.
	claim, _ := event.CausedBy(goal, event.DocumentUpdated, "boards/run-weekly", origin, event.DocumentData{New: map[string]any{
		"topic": "Check this week's flyers", "role": "check", "status": agent.BoardClaimed, "claim": map[string]any{"agent": "checker"}}})
	if _, err := l.Append(ctx, "boards/run-weekly", version, claim); err != nil {
		t.Fatal(err)
	}
	step, _ := event.CausedBy(goal, event.AgentStep, "agents/checker/sessions/s1", origin, agent.Step{Session: "s1", Turn: 1})
	raw, _ := json.Marshal(step)
	if _, err := f.js.Publish(ctx, subject.AgentSession("demo", "dev", "checker", "s1"), raw); err != nil {
		t.Fatal(err)
	}
	f.agentEvent(t, "checker", "other", event.AgentStep, agent.Step{Session: "other", Turn: 1}) // not in the run
	if _, err := f.s.Budget.Add(ctx, modelgw.RunKey(run.Status.Correlation), 1200); err != nil {
		t.Fatal(err)
	}
	pass(t, r)
	run = f.getRun(t, "weekly")
	if run.Status.Phase != v1alpha1.RunRunning || run.Status.Tasks["claimed"] != 1 || run.Status.Sessions != 1 || run.Status.Tokens != 1200 {
		t.Fatalf("while claimed: %+v", run.Status)
	}

	_, version, _, _ = l.Current(ctx, "boards/run-weekly")
	done, _ := event.CausedBy(goal, event.DocumentUpdated, "boards/run-weekly", origin, event.DocumentData{New: map[string]any{
		"topic": "Check this week's flyers", "role": "check", "status": agent.BoardDone, "result": map[string]any{"ok": true}}})
	if _, err := l.Append(ctx, "boards/run-weekly", version, done); err != nil {
		t.Fatal(err)
	}
	pass(t, r)
	run = f.getRun(t, "weekly")
	if run.Status.Phase != v1alpha1.RunSucceeded || run.Status.FinishedAt == nil {
		t.Fatalf("after done: %+v", run.Status)
	}
	if rec, _, _ := store.Run(ctx, run.Status.Correlation); !rec.Stopped {
		t.Fatalf("a finished run is not over for the gateway: %+v", rec)
	}
}

// Stop, an unknown swarm, an exhausted budget and a deleted SwarmRun each
// end a run, and every ended run is over for the gateway.
func TestSwarmRunEnds(t *testing.T) {
	f, r, store := runsFixture(t)
	ctx := context.Background()
	goal := v1alpha1.Goal{Text: "x"}
	f.createRun(t, v1alpha1.SwarmRun{ObjectMeta: metav1.ObjectMeta{Name: "stopme"}, Spec: v1alpha1.SwarmRunSpec{Swarm: "triage", Goal: goal}})
	f.createRun(t, v1alpha1.SwarmRun{ObjectMeta: metav1.ObjectMeta{Name: "nope"}, Spec: v1alpha1.SwarmRunSpec{Swarm: "missing", Goal: goal}})
	f.createRun(t, v1alpha1.SwarmRun{ObjectMeta: metav1.ObjectMeta{Name: "badrole"}, Spec: v1alpha1.SwarmRunSpec{Swarm: "triage", Role: "judge", Goal: goal}})
	f.createRun(t, v1alpha1.SwarmRun{ObjectMeta: metav1.ObjectMeta{Name: "cheap"}, Spec: v1alpha1.SwarmRunSpec{Swarm: "triage", Goal: goal, Budget: v1alpha1.RunBudget{Tokens: 100}}})
	f.createRun(t, v1alpha1.SwarmRun{ObjectMeta: metav1.ObjectMeta{Name: "gone"}, Spec: v1alpha1.SwarmRunSpec{Swarm: "triage", Goal: goal}})
	pass(t, r)
	if p := f.getRun(t, "nope").Status; p.Phase != v1alpha1.RunFailed {
		t.Fatalf("unknown swarm: %+v", p)
	}
	if p := f.getRun(t, "badrole").Status; p.Phase != v1alpha1.RunFailed {
		t.Fatalf("unknown role: %+v", p)
	}
	stop := f.getRun(t, "stopme")
	if stop.Status.Phase != v1alpha1.RunRunning {
		t.Fatalf("stopme: %+v", stop.Status)
	}
	// The default role is the swarm's first.
	if l, _ := r.Log.Log("boards/run-stopme"); l != nil {
		ev, _, _, _ := l.Current(ctx, "boards/run-stopme")
		var d event.DocumentData
		_ = json.Unmarshal(ev.Data, &d)
		if d.New["role"] != "extract" {
			t.Fatalf("default role = %v", d.New["role"])
		}
	}
	if _, err := f.s.Kube.Resource(swarmRunsGVR).Namespace("fb-demo-dev").Patch(ctx, "stopme", "application/merge-patch+json", []byte(`{"spec":{"stop":true}}`), metav1.PatchOptions{}); err != nil {
		t.Fatal(err)
	}
	cheap := f.getRun(t, "cheap")
	if _, err := f.s.Budget.Add(ctx, modelgw.RunKey(cheap.Status.Correlation), 150); err != nil {
		t.Fatal(err)
	}
	gone := f.getRun(t, "gone")
	if err := f.s.Kube.Resource(swarmRunsGVR).Namespace("fb-demo-dev").Delete(ctx, "gone", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	pass(t, r)
	stop, cheap = f.getRun(t, "stopme"), f.getRun(t, "cheap")
	if stop.Status.Phase != v1alpha1.RunStopped || cheap.Status.Phase != v1alpha1.RunBudgetExhausted {
		t.Fatalf("stop %+v, cheap %+v", stop.Status, cheap.Status)
	}
	for _, c := range []string{stop.Status.Correlation, cheap.Status.Correlation, gone.Status.Correlation} {
		if rec, ok, _ := store.Run(ctx, c); !ok || !rec.Stopped {
			t.Fatalf("run %s not over: %+v", c, rec)
		}
	}
	// A final phase stays put.
	pass(t, r)
	if p := f.getRun(t, "stopme").Status.Phase; p != v1alpha1.RunStopped {
		t.Fatalf("phase moved to %s", p)
	}
}

// The page launches and stops runs only with the console's header and from
// its own origin.
func TestLaunchAndStop(t *testing.T) {
	f, _, _ := runsFixture(t)
	f.s.Launch = true
	post := func(path, body string, hdr map[string]string) *http.Response {
		req, _ := http.NewRequest(http.MethodPost, f.srv.URL+path, bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res
	}
	ok := map[string]string{ConsoleHeader: "1"}
	body := `{"goal":"Check the weekend","doneWhen":"all checked","role":"check","tokens":900}`
	if res := post("/api/swarms/triage/runs", body, nil); res.StatusCode != http.StatusForbidden {
		t.Fatalf("without the header: %d", res.StatusCode)
	}
	if res := post("/api/swarms/triage/runs", body, map[string]string{ConsoleHeader: "1", "Origin": "https://evil.example"}); res.StatusCode != http.StatusForbidden {
		t.Fatalf("cross origin: %d", res.StatusCode)
	}
	if res := post("/api/swarms/triage/runs", `{"goal":"x","role":"judge"}`, ok); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad role: %d", res.StatusCode)
	}
	if res := post("/api/swarms/triage/runs", body, ok); res.StatusCode != http.StatusCreated {
		t.Fatalf("launch: %d", res.StatusCode)
	}
	var d SwarmDetail
	getJSON(t, f.srv.URL+"/api/swarms/triage", &d)
	if len(d.Runs) != 1 || d.Runs[0].Spec.Goal.Text != "Check the weekend" || d.Runs[0].Spec.Budget.Tokens != 900 || d.Runs[0].Spec.Role != "check" {
		t.Fatalf("runs = %+v", d.Runs)
	}
	if res := post("/api/runs/"+d.Runs[0].Name+"/stop", "", ok); res.StatusCode != http.StatusOK {
		t.Fatalf("stop: %d", res.StatusCode)
	}
	if !f.getRun(t, d.Runs[0].Name).Spec.Stop {
		t.Fatal("stop did not set spec.stop")
	}
	f.s.Launch = false
	if res := post("/api/swarms/triage/runs", body, ok); res.StatusCode != http.StatusForbidden {
		t.Fatalf("launch while off: %d", res.StatusCode)
	}
}

// With a lead the goal goes to the lead whatever role the run names; with
// verify per goal required, done is not the end: the verifier's verdict is.
func TestSwarmRunLeadAndVerifier(t *testing.T) {
	f, r, _ := runsFixture(t)
	ctx := context.Background()
	f.s.Swarms = []*v1alpha1.Swarm{{Metadata: v1alpha1.ObjectMeta{Name: "fix"}, Spec: v1alpha1.SwarmSpec{
		Members: []v1alpha1.SwarmMember{{Agent: "planner"}, {Agent: "w", Roles: []string{"work"}}, {Agent: "v"}},
		Board:   v1alpha1.SwarmBoard{Collection: "boards"},
		Roles:   []v1alpha1.SwarmRole{{Name: "work"}},
		Lead:    &v1alpha1.SwarmLead{Agent: "planner"},
		Verify:  &v1alpha1.SwarmVerify{Agent: "v", Required: true},
	}}}
	for _, name := range []string{"ok", "bad"} {
		f.createRun(t, v1alpha1.SwarmRun{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.SwarmRunSpec{
			Swarm: "fix", Role: "work", Goal: v1alpha1.Goal{Text: "Fix the flaky test"}}})
	}
	pass(t, r)
	write := func(name string, doc map[string]any) {
		t.Helper()
		p := "boards/" + GoalID(name)
		l, _ := r.Log.Log(p)
		cur, version, _, err := l.Current(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		doc["topic"], doc["role"], doc["run"] = "Fix the flaky test", v1alpha1.RoleLead, name
		ev, _ := event.CausedBy(cur, event.DocumentUpdated, p, origin, event.DocumentData{New: doc})
		if _, err := l.Append(ctx, p, version, ev); err != nil {
			t.Fatal(err)
		}
	}
	l, _ := r.Log.Log("boards/run-ok")
	goal, _, _, _ := l.Current(ctx, "boards/run-ok")
	var d event.DocumentData
	_ = json.Unmarshal(goal.Data, &d)
	if d.New["role"] != v1alpha1.RoleLead {
		t.Fatalf("goal role = %v, want the lead's", d.New["role"])
	}
	write("ok", map[string]any{"status": agent.BoardClaimed, "claim": map[string]any{"agent": "planner"}, "rounds": 1, "tasks": []any{"a"}})
	pass(t, r)
	if st := f.getRun(t, "ok").Status; st.Rounds != 1 || st.Reason != "the lead planner has the goal: round 1 of 3" {
		t.Fatalf("while planning: %+v", st)
	}
	write("ok", map[string]any{"status": agent.BoardClaimed, "claim": map[string]any{"agent": "planner"}, "rounds": 1, "stalls": 3, "stalled": true})
	pass(t, r)
	if st := f.getRun(t, "ok").Status; st.Stalls != 3 || st.Reason != "stalled after 3 setbacks in a row: open tasks are paused until the lead planner replans" {
		t.Fatalf("while stalled: %+v", st)
	}
	write("ok", map[string]any{"status": agent.BoardDone, "rounds": 1})
	write("bad", map[string]any{"status": agent.BoardDone})
	pass(t, r)
	if st := f.getRun(t, "ok").Status; st.Phase != v1alpha1.RunRunning || st.Reason != "the goal is done; waiting for v to verify it" {
		t.Fatalf("done, unverified: %+v", st)
	}
	write("ok", map[string]any{"status": agent.BoardVerified, "verification": map[string]any{"agent": "v", "findings": "tests pass"}})
	write("bad", map[string]any{"status": agent.BoardRejected, "verification": map[string]any{"agent": "v", "findings": "still flaky"}})
	pass(t, r)
	if st := f.getRun(t, "ok").Status; st.Phase != v1alpha1.RunSucceeded {
		t.Fatalf("verified: %+v", st)
	}
	if st := f.getRun(t, "bad").Status; st.Phase != v1alpha1.RunFailed || st.Reason != "the goal task was rejected: still flaky" {
		t.Fatalf("rejected: %+v", st)
	}
}

// The run controller puts tasks whose claims lapsed back to open, keeping
// the attempt; live claims and a lead's goal are left alone.
func TestLapsedClaimsReopen(t *testing.T) {
	f, r, _ := runsFixture(t)
	ctx := context.Background()
	f.s.Swarms[0].Spec.Lead = &v1alpha1.SwarmLead{Agent: f.s.Swarms[0].Spec.Members[0].Agent}
	put := func(id string, doc map[string]any) {
		t.Helper()
		ev, _ := event.New(event.DocumentCreated, "boards/"+id, origin, event.DocumentData{New: doc})
		if _, err := r.Log.Append(ctx, "boards/"+id, 0, ev); err != nil {
			t.Fatal(err)
		}
	}
	claim := func(exp time.Time) map[string]any {
		return map[string]any{"agent": "checker", "claimedAt": now.Add(-time.Minute).Format(time.RFC3339), "expiresAt": exp.Format(time.RFC3339)}
	}
	put("dead", map[string]any{"topic": "x", "role": "check", "status": agent.BoardClaimed, "claim": claim(now.Add(-time.Second))})
	put("alive", map[string]any{"topic": "y", "role": "check", "status": agent.BoardClaimed, "claim": claim(now.Add(time.Minute))})
	put("goal", map[string]any{"topic": "z", "role": v1alpha1.RoleLead, "status": agent.BoardClaimed, "claim": claim(now.Add(-time.Hour))})
	pass(t, r)
	state := func(id string) map[string]any {
		l, _ := r.Log.Log("boards/" + id)
		cur, _, _, err := l.Current(ctx, "boards/"+id)
		if err != nil {
			t.Fatal(err)
		}
		var d event.DocumentData
		_ = json.Unmarshal(cur.Data, &d)
		return d.New
	}
	dead := state("dead")
	tries, _ := dead["attempts"].([]any)
	if dead["status"] != agent.BoardOpen || dead["claim"] != nil || len(tries) != 1 || tries[0].(map[string]any)["lapsed"] != "no heartbeat within the lease" {
		t.Fatalf("dead = %v", dead)
	}
	if l, _ := r.Log.Log("boards/dead"); l != nil {
		if cur, _, _, _ := l.Current(ctx, "boards/dead"); cur.Subject != "documents/boards/dead" {
			t.Fatalf("reopened with subject %q: no agent's trigger would match it", cur.Subject)
		}
	}
	if state("alive")["status"] != agent.BoardClaimed || state("goal")["status"] != agent.BoardClaimed {
		t.Fatal("a live claim or the lead's goal was reopened")
	}
}
