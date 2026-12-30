package desk

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// headerTransport sets headers on every MCP request, as an agent's MCP
// client sends its credentials.
type headerTransport struct{ h http.Header }

func (t headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range t.h {
		r.Header[k] = v
	}
	return http.DefaultTransport.RoundTrip(r)
}

// mcpURL serves w's desk over MCP, trusting the claims in X-Jwt-Payload.
func (w *world) mcpURL() string {
	srv := httptest.NewServer((&Server{Desk: w.desk, DataURL: w.url, Auth: caller.Authenticator{TrustPayloadHeader: true}, Version: "test"}).Handler())
	w.t.Cleanup(srv.Close)
	return srv.URL
}

// connect opens an MCP session as c, or with no credentials for nil.
func connect(t *testing.T, url string, c *caller.Claims) *mcp.ClientSession {
	t.Helper()
	h := http.Header{}
	if c != nil {
		b, _ := json.Marshal(c)
		h.Set(dataapi.PayloadHeader, base64.RawURLEncoding.EncodeToString(b))
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(context.Background(),
		&mcp.StreamableClientTransport{Endpoint: url, HTTPClient: &http.Client{Transport: headerTransport{h}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

// call calls a tool and decodes its structured result into out. It
// returns the result's text and whether the tool refused.
func call(t *testing.T, cs *mcp.ClientSession, name string, args, out any) (string, bool) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	var text []string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text = append(text, tc.Text)
		}
	}
	if !res.IsError && out != nil {
		b, _ := json.Marshal(res.StructuredContent)
		if err := json.Unmarshal(b, out); err != nil {
			t.Fatalf("%s answer %s: %v", name, b, err)
		}
	}
	return strings.Join(text, " "), res.IsError
}

// must calls a tool that should answer.
func must(t *testing.T, cs *mcp.ClientSession, name string, args, out any) {
	t.Helper()
	if text, refused := call(t, cs, name, args, out); refused {
		t.Fatalf("%s refused: %s", name, text)
	}
}

// refused calls a tool that should refuse, with a reason that says want.
func refused(t *testing.T, cs *mcp.ClientSession, name string, args any, want string) {
	t.Helper()
	text, refused := call(t, cs, name, args, nil)
	if !refused || !strings.Contains(text, want) {
		t.Fatalf("%s: refused %v with %q, want a refusal saying %q", name, refused, text, want)
	}
}

var (
	ccForAlice = caller.Claims{Sub: "cc", Kind: "agent", AgentRev: "cc-1", ActOnBehalf: "alice", Scope: "problems:read problems:handin"}
	readOnlyCC = caller.Claims{Sub: "cc2", Kind: "agent", AgentRev: "cc-1", ActOnBehalf: "alice", Scope: "problems:read"}
	// bobsClaude is a client agent as the Auth API issues one: sub
	// client:{client}:{uid}, scope desk by default, one hop.
	bobsClaude = caller.Claims{Sub: "client:claude-code:bob", Kind: "agent", AgentRev: "claude-opus-5-5", ActOnBehalf: "bob", Scope: "desk", Hops: 1}
)

func TestMCPToolList(t *testing.T) {
	w := newWorld(t)
	cs := connect(t, w.mcpURL(), nil)
	list, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, tl := range list.Tools {
		got[tl.Name] = tl.Annotations != nil && tl.Annotations.ReadOnlyHint
	}
	want := map[string]bool{"desk_problems": true, "desk_brief": true, "desk_next": false, "desk_heartbeat": false, "desk_handin": false, "desk_uphold": false, "desk_release": false, "desk_take_back": false,
		"desk_locks": true, "desk_card": true, "desk_diff": true, "desk_history": true, "desk_attacks": true, "desk_review_next": true, "desk_attack": false, "desk_status": true, "desk_changes": true, "desk_summary": false, "desk_publish": false, "desk_add": false,
		"desk_write_next": false, "desk_work_next": false, "desk_say": false, "desk_read_next": true, "desk_read": false,
		"desk_judge_next": true, "desk_judge": false, "desk_split": false, "desk_ideas": true, "desk_idea_draft": false}
	if len(got) != len(want) {
		t.Fatalf("tools %v", got)
	}
	for name, ro := range want {
		if r, ok := got[name]; !ok || r != ro {
			t.Errorf("%s: listed %v, read-only %v; want read-only %v", name, ok, r, ro)
		}
	}
	if in := cs.InitializeResult().Instructions; !strings.Contains(in, "lapses after 5m0s") || !strings.Contains(in, "spent its token budget") ||
		!strings.Contains(in, "commit its locked tests along, at the paths it gives them") || !strings.Contains(in, "hand them in alone") ||
		!strings.Contains(in, "If it names a branch, start from that branch's newest commit, and open your pull request against it.") {
		t.Errorf("instructions: %s", in)
	}
}

// Whoever reads a problem reads what a release of it would bring, signed in or
// not. An agent that takes a task reads which branch it starts from, once there
// is one.
func TestMCPBranch(t *testing.T) {
	w := newWorld(t)
	w.collects()
	url := w.mcpURL()
	guest, agent := connect(t, url, nil), connect(t, url, &ccForAlice)
	var none Changes
	must(t, guest, ToolChanges, ProblemIn{Problem: "pub"}, &none)
	if none.Title != "Public" || none.Repository != pubRepo || none.Changes == nil || len(none.Changes) != 0 {
		t.Fatalf("a guest reads %+v", none)
	}
	refused(t, guest, ToolChanges, ProblemIn{Problem: "p1"}, "permission denied")

	id := w.passed(w.next(alice), "https://github.com/o/r/pull/7")
	take := func() (NextOut, BriefOut) {
		t.Helper()
		var next NextOut
		must(t, agent, ToolNext, NextIn{Problem: "p1"}, &next)
		var brief BriefOut
		must(t, agent, ToolBrief, TaskIn{Problem: "p1", Task: "t3"}, &brief)
		if next.Lease.Task != "t3" {
			t.Fatalf("the agent got %+v", next.Lease)
		}
		return next, brief
	}
	if next, brief := take(); next.Branch != "" || brief.Branch != "" || strings.Contains(next.Then+next.Brief, "beta") {
		t.Fatalf("before there is a branch, it starts from %q: %s", next.Branch, next.Then)
	}
	w.onBeta(commitOf("b1"), []BranchChange{{Task: "t1", Handin: id, Head: passedHead}}, merged("t1"))
	const then = "Start from the newest commit of the branch beta, which has what passed on this problem so far. " +
		"Keep your lease while you work: flyerbase desk heartbeat -task TASK -keep does that from the background. Only where you can't run it, call desk_heartbeat every minute or two. " +
		"Either way, call desk_heartbeat when you begin something new, with a few words on what that is. " +
		"Hand in with a pull request against its branch beta whose body has the line Task: problems/p1/t3, then call desk_handin with its URL. If you can't finish, call desk_release."
	if next, brief := take(); next.Branch != "beta" || brief.Branch != "beta" || next.Then != then || !strings.Contains(next.Brief, "\nBranch: beta. Start from") {
		t.Fatalf("it starts from %q: %s\n%s", next.Branch, next.Then, next.Brief)
	}
	var got Changes
	must(t, agent, ToolChanges, ProblemIn{Problem: "p1"}, &got)
	if len(got.Changes) != 1 || got.Changes[0].Handin != id || !got.Changes[0].OnBranch || got.Branch != "beta" {
		t.Fatalf("the agent reads %+v", got)
	}
}

// The lock queue over MCP: anyone who reads the problem reads its cards,
// and only a person signed in as themselves is offered desk_confirm.
func TestMCPLocks(t *testing.T) {
	w := queueWorld(t)
	url := w.mcpURL()
	tools := func(cs *mcp.ClientSession) map[string]bool {
		list, err := cs.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]bool{}
		for _, tl := range list.Tools {
			got[tl.Name] = true
		}
		return got
	}
	person := connect(t, url, &caller.Claims{Sub: "olivia"})
	agent := connect(t, url, &bobsClaude)
	if !tools(person)[ToolConfirm] || tools(agent)[ToolConfirm] || tools(connect(t, url, nil))[ToolConfirm] {
		t.Fatalf("desk_confirm offered: person %v, agent %v", tools(person)[ToolConfirm], tools(agent)[ToolConfirm])
	}

	var q Queue
	must(t, agent, ToolLocks, ProblemIn{Problem: "p1"}, &q)
	t5 := entry(q, "t5")
	if len(q.Cards) != 4 || t5.State != CardReadFirst {
		t.Fatalf("bob's agent reads the queue %+v", q.Cards)
	}
	var v CardView
	must(t, agent, ToolCard, CardIn{Card: t5.Card}, &v)
	if len(v.Files) != 1 || v.Files[0].Content != lockedTest {
		t.Fatalf("card %+v", v)
	}
	if res, err := agent.CallTool(context.Background(), &mcp.CallToolParams{Name: ToolConfirm,
		Arguments: ConfirmIn{Problem: "p1", Cards: []Confirmation{{Card: t5.Card, CardHash: t5.Hash}}}}); err == nil && !res.IsError {
		t.Fatal("an agent called desk_confirm")
	}

	refused(t, person, ToolConfirm, ConfirmIn{Problem: "p1", Cards: []Confirmation{{Card: t5.Card, CardHash: t5.Hash}}}, "open each of its test files")
	var got Confirmed
	must(t, person, ToolConfirm, ConfirmIn{Problem: "p1", Cards: []Confirmation{
		{Card: entry(q, "t4").Card, CardHash: entry(q, "t4").Hash},
		{Card: t5.Card, CardHash: t5.Hash, Opened: []string{v.Files[0].Opened}},
	}, Note: "read both"}, &got)
	if len(got.Locks) != 2 {
		t.Fatalf("confirmed %+v", got)
	}
	refused(t, connect(t, url, nil), ToolLocks, ProblemIn{Problem: "p1"}, "403")
}

// Publishing over MCP: a house agent and a person's own agent put specs on
// the problem as themselves, a person is offered the tool too, and an
// agent needs the scopes to read problems and draft specs.
func TestMCPPublish(t *testing.T) {
	w := newWorld(t)
	url := w.mcpURL()
	send := func(claims *caller.Claims, body string) (Published, map[string]any) {
		t.Helper()
		var p Published
		must(t, connect(t, url, claims), ToolPublish, PublishIn{Problem: "p1", Spec: body, Files: testFiles()}, &p)
		if !p.New || p.SpecHash != sum(body) {
			t.Fatalf("published %+v", p)
		}
		return p, w.get("specs/" + p.Spec)
	}
	if p, s := send(&planning, specBody("p1", "new")); !p.NewTask || s["agent"] != "house" || s["writer"] != nil {
		t.Fatalf("the house agent published %+v as %v", p, s)
	}
	if p, s := send(&bobsClaude, specBody("p1", "t2")+"# v2\n"); p.NewTask || s["writer"] != "bob" || s["agent"] != bobsClaude.Sub || s["model"] != bobsClaude.AgentRev {
		t.Fatalf("bob's agent published %+v as %v", p, s)
	}
	if p, s := send(&asAlice, specBody("p1", "t2")+"# v3\n"); p.NewTask || s["writer"] != "alice" || s["agent"] != nil {
		t.Fatalf("alice published %+v as %v", p, s)
	}

	in := PublishIn{Problem: "p1", Spec: specBody("p1", "t2") + "# v4\n", Files: testFiles()}
	noSpec, noRead := agentClaims("house", "problems:read", "problems:plan"), agentClaims("house", "problems:spec", "problems:plan")
	for _, c := range []*caller.Claims{&noSpec, &noRead} {
		refused(t, connect(t, url, c), ToolPublish, in, "agent house needs the desk scope, or problems:read and problems:spec, to publish a spec")
	}
	refused(t, connect(t, url, nil), ToolPublish, in, "sign in")
	refused(t, connect(t, url, &deskClaims), ToolPublish, in, "a workload caller doesn't publish specs")
	// flyerbase desk publish -if-open goes by these very words.
	early := PublishIn{Problem: "not-open", Spec: specBody("not-open", "t1"), Files: testFiles()}
	if text, no := call(t, connect(t, url, &planning), ToolPublish, early, nil); !no || text != NoProblem("not-open").Error() {
		t.Errorf("a problem nobody opened: refused %v, %q", no, text)
	}
}

// Opening a problem over MCP is offered to people only, as themselves.
func TestMCPOpen(t *testing.T) {
	w := newWorld(t)
	url := w.mcpURL()
	in := OpenIn{File: problemFile("maps"), Check: true}
	var out Opened
	must(t, connect(t, url, &opener), ToolOpen, in, &out)
	if !out.New || !out.Checked {
		t.Fatalf("a check says %+v", out)
	}
	in.Check, out = false, Opened{}
	must(t, connect(t, url, &opener), ToolOpen, in, &out)
	if p := w.get("problems/maps"); !out.New || out.Checked || p["owner"] != opener.Sub {
		t.Fatalf("opened %+v as %v", out, p)
	}
	for _, c := range []*caller.Claims{&bobsClaude, &planning, nil} {
		res, err := connect(t, url, c).CallTool(context.Background(), &mcp.CallToolParams{Name: ToolOpen, Arguments: in})
		if err == nil || !strings.Contains(err.Error(), "unknown tool") {
			t.Errorf("%+v is offered desk_open: %+v, %v", c, res, err)
		}
	}
}

// Anyone reads a public problem, signed in or not; taking a task needs a
// sign-in.
func TestMCPGuest(t *testing.T) {
	w := newWorld(t)
	cs := connect(t, w.mcpURL(), nil)
	var ps ProblemsOut
	must(t, cs, "desk_problems", map[string]any{}, &ps)
	if len(ps.Problems) != 1 || ps.Problems[0] != (ProblemInfo{ID: "pub", Title: "Public", Visibility: "public", Repository: pubRepo}) {
		t.Fatalf("a visitor sees %+v", ps.Problems)
	}
	var b BriefOut
	must(t, cs, "desk_brief", TaskIn{Problem: "pub", Task: "pt1"}, &b)
	if !strings.HasPrefix(b.Brief, `<task-brief nonce="`) || !strings.Contains(b.Brief, "Task: Public task (pt1)") || b.Files != nil {
		t.Fatalf("brief %+v", b)
	}
	// Asked for, the spec's files come byte for byte, to write to disk.
	must(t, cs, "desk_brief", TaskIn{Problem: "pub", Task: "pt1", Files: true}, &b)
	if len(b.Files) != 2 || b.Files[SpecFile] != specBody("pub", "pt1") || b.Files["tests/double_test.go"] != lockedTest {
		t.Fatalf("the brief's files %q", b.Files)
	}
	refused(t, cs, "desk_brief", TaskIn{Problem: "p1", Task: "t1"}, "403")
	refused(t, cs, "desk_next", ProblemIn{Problem: "pub"}, "sign in")
}

// desk_next names the problem's repository in what to do next, and gives
// the spec's files when asked, as desk_brief does.
func TestMCPNextFiles(t *testing.T) {
	w := newWorld(t)
	cs := connect(t, w.mcpURL(), &house)
	var n NextOut
	must(t, cs, ToolNext, NextIn{Problem: "pub", Files: true}, &n)
	if n.Lease.Task != "pt1" || !strings.Contains(n.Then, "Hand in with a pull request on "+pubRepo+" whose body has the line Task: problems/pub/pt1,") {
		t.Fatalf("next %+v", n)
	}
	if len(n.Files) != 2 || n.Files[SpecFile] != specBody("pub", "pt1") || n.Files["tests/double_test.go"] != lockedTest {
		t.Fatalf("next's files %q", n.Files)
	}
}

// A member takes a task, keeps it, hands it in as a pull request, and the
// lease ends.
// desk_next gives the task that its caller names.
func TestMCPNextOfATask(t *testing.T) {
	w := newWorld(t)
	cs := connect(t, w.mcpURL(), &caller.Claims{Sub: "alice"})
	refused(t, cs, "desk_next", NextIn{Problem: "p1", Task: "t2"}, "t2, the one you asked for, has no locked tests yet")
	var n NextOut
	must(t, cs, "desk_next", NextIn{Problem: "p1", Task: "t3", Files: true}, &n)
	if n.Lease.Task != "t3" || n.Lease.Holder != "alice" || !strings.Contains(n.Brief, "Task: Task t3 (t3)") || len(n.Files) == 0 {
		t.Fatalf("next %+v", n)
	}
}

func TestMCPMember(t *testing.T) {
	w := newWorld(t)
	cs := connect(t, w.mcpURL(), &caller.Claims{Sub: "alice"})

	var ps ProblemsOut
	must(t, cs, "desk_problems", map[string]any{}, &ps)
	works := map[string]bool{}
	for _, p := range ps.Problems {
		works[p.ID] = p.Works
	}
	if len(works) != 2 || !works["p1"] || works["pub"] {
		t.Fatalf("alice sees %+v", ps.Problems)
	}

	var n NextOut
	must(t, cs, "desk_next", ProblemIn{Problem: "p1"}, &n)
	if n.Lease.Task != "t1" || n.Lease.Holder != "alice" || !strings.Contains(n.Brief, "Task: Task t1 (t1)") ||
		!strings.Contains(n.Then, "Hand in with a pull request whose body has the line Task: problems/p1/t1,") || n.Files != nil {
		t.Fatalf("next %+v", n)
	}
	w.waitFor(w.desk.Data, "leases", "problem", "p1", 1)
	var hb Lease
	must(t, cs, "desk_heartbeat", HeartbeatIn{Task: "t1", Note: "writing the fix"}, &hb)
	if hb.Note != "writing the fix" {
		t.Fatalf("heartbeat %+v", hb)
	}

	refused(t, cs, "desk_handin", HandinIn{Task: "t1", PullRequest: "http://example.com/pull/1"}, "https URL")
	pr := "https://github.com/ns-consult/flyerbase/pull/12"
	var h HandinOut
	must(t, cs, "desk_handin", HandinIn{Task: "t1", PullRequest: pr, Note: "first try"}, &h)
	if d := w.handin(h.Handin); d["author"] != "alice" || d["agent"] != nil || d["patch"] != pr ||
		d["specHash"] != n.Lease.SpecHash || d["task"] != "t1" {
		t.Fatalf("hand-in %s: %v", h.Handin, d)
	}
	r := releaseOf(w.waitFor(w.desk.Data, "releases", "task", "t1", 1)[0])
	if r.Reason != ReasonDone || r.Note != "first try" {
		t.Fatalf("release %+v", r)
	}
	refused(t, cs, "desk_handin", HandinIn{Task: "t1", PullRequest: pr}, "nobody holds task t1")
}

// desk_status reads as its caller: a guest reads a public problem's feed
// and not a members-only one's, and a person's agent sees the hand-ins it
// made for its person, which other members don't until they are verified.
func TestMCPStatus(t *testing.T) {
	w := newWorld(t)
	url := w.mcpURL()
	guest := connect(t, url, nil)
	var st Status
	must(t, guest, ToolStatus, ProblemIn{Problem: "pub"}, &st)
	if st.Problem != "pub" || len(st.Tasks) != 1 || st.Tasks[0].State != StateOpen {
		t.Fatalf("a guest reads %+v", st)
	}
	refused(t, guest, ToolStatus, ProblemIn{Problem: "p1"}, "403")

	cc := connect(t, url, &ccForAlice)
	var n NextOut
	must(t, cc, ToolNext, ProblemIn{Problem: "p1"}, &n)
	w.waitFor(w.desk.Data, "leases", "problem", "p1", 1)
	var h HandinOut
	must(t, cc, ToolHandin, HandinIn{Task: n.Lease.Task, PullRequest: "https://github.com/o/r/pull/4"}, &h)
	w.waitFor(w.desk.Data, "releases", "task", n.Lease.Task, 1)
	attempt := func(cs *mcp.ClientSession) Attempt {
		t.Helper()
		var st Status
		must(t, cs, ToolStatus, ProblemIn{Problem: "p1"}, &st)
		for _, ts := range st.Tasks {
			if ts.Task == n.Lease.Task && len(ts.Attempts) == 1 {
				return ts.Attempts[0]
			}
		}
		t.Fatalf("no attempt at %s in %+v", n.Lease.Task, st)
		return Attempt{}
	}
	if a := attempt(cc); a.Handin != lastSegment(h.Handin) || a.Agent != "cc" || a.Model != "cc-1" || a.Seat != SeatOwn {
		t.Fatalf("alice's agent sees %+v", a)
	}
	if a := attempt(connect(t, url, &caller.Claims{Sub: "alice"})); a.Handin != lastSegment(h.Handin) {
		t.Fatalf("alice sees %+v", a)
	}
	if a := attempt(connect(t, url, &caller.Claims{Sub: "bob"})); a.Handin != "" || a.Holder != "alice" {
		t.Fatalf("bob sees %+v", a)
	}

	// Once it passed, it needs a person, who may be anyone's: the answer has
	// where they start reading.
	special := problems.Place{Kind: problems.PlaceFixedValue, Path: "calc/calc.go", Line: 7, Why: "compares with 1200", Code: "if n == 1200 {"}
	w.verdict(n.Lease, lastSegment(h.Handin), "pass", special)
	w.feed(&olivia, Caller{Person: "olivia"}, "p1", stateIs(n.Lease.Task, StateVerified))
	must(t, connect(t, url, &caller.Claims{Sub: "bob"}), ToolStatus, ProblemIn{Problem: "p1"}, &st)
	if a := taskIn(t, st, n.Lease.Task).Attention; len(a) != 1 || a[0].Pull != "https://github.com/o/r/pull/4" ||
		!reflect.DeepEqual(a[0].ReadFirst, []Place{{special, "https://github.com/o/r/pull/4/files#diff-" + sum("calc/calc.go") + "R7"}}) {
		t.Fatalf("bob's agent reads %+v", a)
	}
}

// A person's agent works as that person, and needs the scopes to; a house
// agent works as itself; services don't take tasks.
func TestMCPAgents(t *testing.T) {
	w := newWorld(t)
	url := w.mcpURL()
	pr := "https://github.com/ns-consult/flyerbase/pull/7"

	cc := connect(t, url, &ccForAlice)
	var n NextOut
	must(t, cc, "desk_next", ProblemIn{Problem: "p1"}, &n)
	if n.Lease.Holder != "alice" || n.Lease.Agent != "cc" {
		t.Fatalf("cc's lease %+v", n.Lease)
	}
	// The hand-in follows the lease at once: the desk finds the
	// lease in the log when the projection hasn't applied it yet.
	var h HandinOut
	must(t, cc, "desk_handin", HandinIn{Task: n.Lease.Task, PullRequest: pr}, &h)
	if d := w.handin(h.Handin); d["author"] != "alice" || d["agent"] != "cc" {
		t.Fatalf("cc's hand-in %v", d)
	}

	refused(t, connect(t, url, &readOnlyCC), "desk_next", ProblemIn{Problem: "p1"}, "needs the desk scope")

	bc := connect(t, url, &bobsClaude)
	must(t, bc, "desk_next", ProblemIn{Problem: "p1"}, &n)
	if n.Lease.Holder != "bob" || n.Lease.Agent != "client:claude-code:bob" || !strings.Contains(n.Brief, "Locked test") {
		t.Fatalf("bob's Claude Code got %+v", n)
	}
	must(t, bc, "desk_handin", HandinIn{Task: n.Lease.Task, PullRequest: pr}, &h)
	if d := w.handin(h.Handin); d["author"] != "bob" || d["agent"] != "client:claude-code:bob" {
		t.Fatalf("bob's Claude Code's hand-in %v", d)
	}
	refused(t, connect(t, url, &deskClaims), "desk_next", ProblemIn{Problem: "p1"}, "doesn't take tasks")

	hs := connect(t, url, &house)
	var ps ProblemsOut
	must(t, hs, "desk_problems", map[string]any{}, &ps)
	if len(ps.Problems) != 2 || !ps.Problems[0].Works || !ps.Problems[1].Works {
		t.Fatalf("the house agent sees %+v", ps.Problems)
	}
	must(t, hs, "desk_next", ProblemIn{Problem: "pub"}, &n)
	if n.Lease.Holder != "agent:house" || n.Lease.Agent != "house" || n.Lease.Task != "pt1" {
		t.Fatalf("the house agent's lease %+v", n.Lease)
	}
	must(t, hs, "desk_handin", HandinIn{Task: "pt1", PullRequest: pr}, &h)
	if d := w.handin(h.Handin); d["agent"] != "house" || d["author"] != nil {
		t.Fatalf("the house agent's hand-in %v", d)
	}
}

// When a hand-in fails its check, the task's next brief says why to whoever
// made it: the pull request, the checks it failed and what its failing tests
// printed. Nobody else reads that.
func TestMCPBriefSaysWhatFailed(t *testing.T) {
	w := newWorld(t)
	url := w.mcpURL()
	cc := connect(t, url, &ccForAlice)
	brief := func(claims caller.Claims, task string) string {
		t.Helper()
		var b BriefOut
		must(t, connect(t, url, &claims), ToolBrief, TaskIn{Problem: "p1", Task: task}, &b)
		return b.Brief
	}
	const refused = "  You handed in https://github.com/o/r/pull/4, and it didn't pass the check:\n" +
		"  - must-pass: ./calc TestDouble failed\n" +
		"  - ./calc TestDouble printed:\n    double_test.go:9: Double(2) = 5, want 4\n    --- FAIL: TestDouble\n"
	var n NextOut
	must(t, cc, ToolNext, ProblemIn{Problem: "p1"}, &n)
	w.waitFor(w.desk.Data, "leases", "problem", "p1", 1)
	var h HandinOut
	must(t, cc, ToolHandin, HandinIn{Task: "t1", PullRequest: "https://github.com/o/r/pull/4", Note: "first try"}, &h)
	w.waitFor(w.desk.Data, "releases", "task", "t1", 1)
	tried := "- handed in (" + w.now().Format("2006-01-02 15:04Z") + ")"
	if text := brief(ccForAlice, "t1"); strings.Contains(text, "pull/4") || !strings.Contains(text, tried+": first try\n") {
		t.Fatalf("while the checker looks at it:\n%s", text)
	}
	w.verdict(n.Lease, lastSegment(h.Handin), "fail")
	for _, c := range []caller.Claims{{Sub: "bob"}, bobsClaude, house, olivia} {
		if text := brief(c, "t1"); strings.Contains(text, "pull/4") || strings.Contains(text, "want 4") || !strings.Contains(text, tried+": first try\n") {
			t.Fatalf("%s reads why alice's hand-in failed:\n%s", c.Sub, text)
		}
	}
	for _, c := range []caller.Claims{{Sub: "alice"}, alicesDesk, readOnlyCC} {
		if text := brief(c, "t1"); !strings.Contains(text, tried+": first try\n"+refused) {
			t.Fatalf("%s doesn't read why alice's hand-in failed:\n%s", c.Sub, text)
		}
	}
	// Nobody has tried t3 yet, so that comes first; then t1 again, for
	// another of alice's agents.
	var t3, again NextOut
	must(t, cc, ToolNext, ProblemIn{Problem: "p1"}, &t3)
	w.waitFor(w.desk.Data, "leases", "problem", "p1", 1)
	must(t, connect(t, url, &alicesDesk), ToolNext, ProblemIn{Problem: "p1"}, &again)
	if t3.Lease.Task != "t3" || again.Lease.Task != "t1" || !strings.Contains(again.Brief, refused) {
		t.Fatalf("after %s, %s with the brief:\n%s", t3.Lease.Task, again.Lease.Task, again.Brief)
	}
	// A hand-in that passed says nothing of the kind.
	must(t, cc, ToolHandin, HandinIn{Task: "t3", PullRequest: "https://github.com/o/r/pull/5"}, &h)
	w.waitFor(w.desk.Data, "releases", "task", "t3", 1)
	w.verdict(t3.Lease, lastSegment(h.Handin), "pass")
	if text := brief(ccForAlice, "t3"); strings.Contains(text, "pull/5") || !strings.Contains(text, tried+"\n") {
		t.Fatalf("after a hand-in that passed:\n%s", text)
	}

	// On a newer spec, how the last one's attempts failed is history.
	changed := specBody("p1", "t1") + "# and for negative numbers\n"
	w.spec("p1", "t1", "s-t1-2", changed)
	w.lock("p1", "t1", "s-t1-2", changed, 1)
	if text := brief(ccForAlice, "t1"); strings.Contains(text, "pull/4") || strings.Contains(text, "Earlier attempts") {
		t.Fatalf("on a newer spec:\n%s", text)
	}
}

func (w *world) handin(path string) map[string]any {
	w.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		doc, err := w.desk.Data.Get(context.Background(), path)
		if err == nil {
			return doc.Data
		}
		if time.Now().After(deadline) {
			w.t.Fatalf("%s: %v", path, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestMCPRelease(t *testing.T) {
	w := newWorld(t)
	cs := connect(t, w.mcpURL(), &caller.Claims{Sub: "alice"})
	var n NextOut
	must(t, cs, "desk_next", ProblemIn{Problem: "p1"}, &n)
	w.waitFor(w.desk.Data, "leases", "problem", "p1", 1)
	refused(t, cs, "desk_release", ReleaseIn{Task: "t1", Why: "bored"}, "spec_seems_wrong")
	var out ReleaseOut
	must(t, cs, "desk_release", ReleaseIn{Task: "t1", Why: WhyTooBig, Note: "split the parser out first"}, &out)
	r := releaseOf(w.waitFor(w.desk.Data, "releases", "task", "t1", 1)[0])
	if !out.Released || r.Reason != ReasonGaveUp || r.Why != WhyTooBig || r.Note != "split the parser out first" {
		t.Fatalf("release %+v, %+v", out, r)
	}

	// A program gives a task back for an agent that it stopped. That isn't for agents to
	// say, so nobody is told of it as one of the reasons.
	w.waitFor(w.desk.Data, "leases", "problem", "p1", 0)
	must(t, cs, "desk_next", ProblemIn{Problem: "p1"}, &n)
	refused(t, cs, "desk_release", ReleaseIn{Task: n.Lease.Task, Why: "bored"}, "want one of "+strings.Join(Whys, ", "))
	must(t, cs, "desk_release", ReleaseIn{Task: n.Lease.Task, Why: WhyStopped}, &out)
	if r := releaseOf(w.waitFor(w.desk.Data, "releases", "task", n.Lease.Task, 1)[0]); r.Reason != ReasonGaveUp || r.Why != WhyStopped {
		t.Fatalf("release %+v", r)
	}
}

// A task whose locked spec is broken goes back on the desk as a wrong spec
// at once, instead of sitting with the caller until it lapses.
func TestMCPBrokenSpec(t *testing.T) {
	w := newWorld(t)
	agreed := specBody("p1", "t1")
	w.specAs("p1", "t1", "s-t1-swapped", sum(agreed), agreed+"# and something else\n")
	w.lock("p1", "t1", "s-t1-swapped", agreed, 60)
	cs := connect(t, w.mcpURL(), &caller.Claims{Sub: "alice"})
	refused(t, cs, "desk_next", ProblemIn{Problem: "p1"}, "it is back on the desk")
	r := releaseOf(w.waitFor(w.desk.Data, "releases", "task", "t1", 1)[0])
	if r.Why != WhySpecSeemsWrong || !strings.HasPrefix(r.Note, "the desk couldn't give out the brief: ") {
		t.Fatalf("release %+v", r)
	}
	w.waitFor(w.desk.Data, "leases", "problem", "p1", 0)
	var n NextOut
	must(t, cs, "desk_next", ProblemIn{Problem: "p1"}, &n)
	if n.Lease.Task != "t3" {
		t.Fatalf("after the broken spec alice got %s, want t3", n.Lease.Task)
	}
}

// freshOnly accepts the token "fresh" and refuses any other, as a verifier
// refuses an expired token.
type freshOnly struct{}

func (freshOnly) Verify(_ context.Context, tok string) (json.RawMessage, error) {
	if tok != "fresh" {
		return nil, errors.New("token is expired")
	}
	return json.RawMessage(`{"sub":"alice"}`), nil
}

// A token the desk can't verify is refused with 401 before MCP sees it, so
// a client that fetches a fresh token on 401 retries with it. No token is
// a guest, who can still read public problems.
func TestMCPExpiredToken(t *testing.T) {
	w := newWorld(t)
	srv := httptest.NewServer((&Server{Desk: w.desk, DataURL: w.url, Auth: caller.Authenticator{Verifier: freshOnly{}}, Version: "test"}).Handler())
	t.Cleanup(srv.Close)
	initialize := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`
	for _, c := range []struct {
		token string
		want  int
	}{{"", http.StatusOK}, {"fresh", http.StatusOK}, {"stale", http.StatusUnauthorized}} {
		req, _ := http.NewRequest(http.MethodPost, srv.URL, strings.NewReader(initialize))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if c.token != "" {
			req.Header.Set("Authorization", "Bearer "+c.token)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != c.want {
			t.Fatalf("token %q: status %d, want %d", c.token, res.StatusCode, c.want)
		}
		if c.want == http.StatusUnauthorized && !strings.Contains(res.Header.Get("WWW-Authenticate"), "invalid_token") {
			t.Fatalf("a 401 without a WWW-Authenticate that says why: %q", res.Header.Get("WWW-Authenticate"))
		}
	}
}

// The tools that keep and end a lease take the tokens an attempt spent.
// A count out of range is refused before anything is written, so a
// hand-in with one leaves no hand-in behind and the lease held.
func TestMCPTokens(t *testing.T) {
	w := newWorld(t)
	cc := connect(t, w.mcpURL(), &ccForAlice)
	var n NextOut
	must(t, cc, ToolNext, ProblemIn{Problem: "p1"}, &n)
	task := n.Lease.Task
	var l Lease
	must(t, cc, ToolHeartbeat, HeartbeatIn{Task: task, Note: "reading", Tokens: 120}, &l)
	if l.Tokens != 120 {
		t.Fatalf("heartbeat %+v", l)
	}
	pr := "https://github.com/o/r/pull/5"
	refused(t, cc, ToolHandin, HandinIn{Task: task, PullRequest: pr, Tokens: -5}, "tokens -5: want 0 to 1000000000")
	refused(t, cc, ToolRelease, ReleaseIn{Task: task, Why: WhyOther, Tokens: MaxAttemptTokens + 1}, "tokens 1000000001")
	refused(t, cc, ToolHeartbeat, HeartbeatIn{Task: task, Tokens: -1}, "tokens -1")
	path := "handins/" + task + "-" + strconv.FormatInt(n.Lease.ClaimedAt.UnixNano(), 10)
	if _, err := w.desk.Data.Get(context.Background(), path); status(err) != http.StatusNotFound {
		t.Fatalf("a refused hand-in left %s: %v", path, err)
	}
	var h HandinOut
	must(t, cc, ToolHandin, HandinIn{Task: task, PullRequest: pr, Tokens: 300}, &h)
	rs := w.waitFor(w.desk.Data, "releases", "task", task, 1)
	if got, _ := rs[0].Data["tokens"].(float64); got != 300 || h.Handin != path {
		t.Fatalf("release %v, hand-in %s", rs[0].Data, h.Handin)
	}
	// A release that says more than the last heartbeat records its count.
	must(t, cc, ToolNext, ProblemIn{Problem: "p1"}, &n)
	must(t, cc, ToolHeartbeat, HeartbeatIn{Task: n.Lease.Task, Tokens: 10}, &l)
	var r ReleaseOut
	must(t, cc, ToolRelease, ReleaseIn{Task: n.Lease.Task, Why: WhyOutOfTime, Tokens: 25}, &r)
	rs = w.waitFor(w.desk.Data, "releases", "task", n.Lease.Task, 1)
	if got, _ := rs[0].Data["tokens"].(float64); got != 25 {
		t.Fatalf("release %v", rs[0].Data)
	}
}
