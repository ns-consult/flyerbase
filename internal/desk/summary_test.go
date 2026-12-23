package desk

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/dataapi"
)

// houseCaller is the house agent, as the desk's endpoint verified it.
var houseCaller = Caller{Agent: "house", Model: "house-1"}

// agentClaims is a house agent's own token, with the scopes given.
func agentClaims(id string, scopes ...string) caller.Claims {
	return caller.Claims{Sub: id, Kind: "agent", AgentRev: id + "-1", Scope: strings.Join(scopes, " ")}
}

func sameSummary(a, b Summary) bool {
	return a.Text == b.Text && a.Agent == b.Agent && a.Model == b.Model && a.At.Equal(b.At)
}

// summaryIs waits for the feed to show the summary text, or none for "".
func summaryIs(text string) func(Status) bool {
	return func(st Status) bool {
		if st.Summary == nil {
			return text == ""
		}
		return st.Summary.Text == text
	}
}

// A house agent's summary shows in the feed, with who wrote it and when,
// to everyone who reads the problem, and the newest one stands.
func TestSummarize(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	aliceClaims := caller.Claims{Sub: "alice"}
	if st := w.feed(&aliceClaims, alice, "p1", nil); st.Summary != nil {
		t.Fatalf("a summary nobody wrote: %+v", st.Summary)
	}

	s, err := w.desk.Summarize(ctx, as(w.url, house), houseCaller, "p1", "  One of three tasks is done.\nt2 waits for a lock.\n")
	want := Summary{Text: "One of three tasks is done.\nt2 waits for a lock.", Agent: "house", Model: "house-1", At: w.clock}
	if err != nil || !sameSummary(s, want) {
		t.Fatalf("summary %+v, %v; want %+v", s, err, want)
	}
	// It shows as soon as the desk answers, to a member and to the owner.
	oliviaClaims := caller.Claims{Sub: "olivia"}
	for _, r := range []struct {
		claims caller.Claims
		c      Caller
	}{{aliceClaims, alice}, {oliviaClaims, Caller{Person: "olivia"}}} {
		st, err := w.desk.Status(ctx, as(w.url, r.claims), r.c, "p1")
		if err != nil || st.Summary == nil || !sameSummary(*st.Summary, want) {
			t.Fatalf("%s's feed shows %+v, %v", r.c, st.Summary, err)
		}
	}
	d := w.waitFor(w.desk.Data, "summaries", "problem", "p1", 1)[0].Data
	if d["agent"] != "house" || d["model"] != "house-1" || d["text"] != want.Text || d["createdAt"] != stamp(w.clock) || len(d) != 5 {
		t.Fatalf("summary document %v", d)
	}

	// Nobody edits a summary, and a second one written at the same moment
	// is refused, not lost.
	if _, err := w.desk.Summarize(ctx, as(w.url, house), houseCaller, "p1", "Another."); err == nil || !strings.Contains(err.Error(), "at the same moment") {
		t.Fatalf("a second summary at the same moment: %v", err)
	}

	// A newer one stands, and an agent whose token names no model has none.
	w.advance(time.Minute)
	if _, err := w.desk.Summarize(ctx, as(w.url, house), Caller{Agent: "house"}, "p1", "Two of three tasks are done."); err != nil {
		t.Fatal(err)
	}
	st := w.feed(&aliceClaims, alice, "p1", nil)
	if s := st.Summary; s == nil || s.Text != "Two of three tasks are done." || s.Model != "" || !s.At.Equal(w.clock) {
		t.Fatalf("the newest summary %+v", s)
	}
	for _, d := range w.waitFor(w.desk.Data, "summaries", "problem", "p1", 2) {
		if _, named := d.Data["model"]; named != (d.Data["text"] == want.Text) {
			t.Fatalf("summary document %v", d.Data)
		}
	}

	// Anyone reads a public problem's, and each problem shows its own.
	if _, err := w.desk.Summarize(ctx, as(w.url, house), houseCaller, "pub", "Nothing is done yet."); err != nil {
		t.Fatal(err)
	}
	if s := w.feed(nil, Caller{}, "pub", nil).Summary; s == nil || s.Text != "Nothing is done yet." {
		t.Fatalf("a visitor sees %+v", s)
	}
	if s := w.feed(&aliceClaims, alice, "p1", nil).Summary; s.Text != "Two of three tasks are done." {
		t.Fatalf("p1's feed after pub's summary %+v", s)
	}
}

// Only a house agent that reads the problem writes its summary, in a few
// sentences: nothing refused is recorded.
func TestSummarizeRefuses(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	long := strings.Repeat("é", MaxSummary)
	for _, c := range []struct {
		name    string
		claims  caller.Claims
		c       Caller
		problem string
		text    string
		want    string
		is      error
	}{
		{"a person", caller.Claims{Sub: "alice"}, alice, "p1", "Fine.", "comes from one of the problem's house agents", ErrNotAllowed},
		{"a member's agent the owner didn't name", ccForAlice, Caller{Person: "alice", Agent: "cc", Model: "cc-1"}, "p1", "Fine.",
			"agent cc isn't one of problem p1's house agents; its owner names them", ErrNotAllowed},
		{"another problem's house agent", agentClaims("house2", "problems:read"), Caller{Agent: "house2"}, "p1", "Fine.", "data api: 403", nil},
		{"a house agent that can't read the problem", agentClaims("house", "problems:plan"), houseCaller, "p1", "Fine.", "data api: 403", nil},
		{"no such problem", house, houseCaller, "nope", "Fine.", "data api: 404", nil},
		{"nothing to say", house, houseCaller, "p1", " \n\t", "the summary is empty", nil},
		{"too long", house, houseCaller, "p1", long + "é", "the summary has 1001 characters: keep it to 1000", nil},
	} {
		_, err := w.desk.Summarize(ctx, as(w.url, c.claims), c.c, c.problem, c.text)
		if err == nil || !strings.Contains(err.Error(), c.want) || (c.is != nil && !errors.Is(err, c.is)) {
			t.Errorf("%s: %v, want an error saying %q", c.name, err, c.want)
		}
	}
	// The limit counts characters, not bytes.
	if _, err := w.desk.Summarize(ctx, as(w.url, house), houseCaller, "p1", " "+long+" "); err != nil {
		t.Fatalf("a summary of %d characters: %v", MaxSummary, err)
	}
	w.waitFor(w.desk.Data, "summaries", "problem", "p1", 1)
}

// The feed shows the newest summary by an agent that is still one of the
// problem's house agents, however many it has and however many summaries
// were written.
func TestSummaryByTheHouseAgentsNow(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	olivias := caller.Claims{Sub: "olivia"}
	agents := []any{"house"}
	for i := range 30 {
		agents = append(agents, fmt.Sprintf("h%02d", i))
	}
	w.write(olivia, update("problems/p1", map[string]any{"houseAgents": agents}))
	post := func(id, text string) {
		t.Helper()
		if _, err := w.desk.Summarize(ctx, as(w.url, agentClaims(id, "problems:read")), Caller{Agent: id}, "p1", text); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
	}
	// h29 is the last of the 31, past the 30 values one query's in filter
	// takes; h00 is among the first 30.
	post("h29", "From h29.")
	w.feed(&olivias, Caller{Person: "olivia"}, "p1", summaryIs("From h29."))
	w.advance(time.Minute)
	post("h00", "From h00.")
	w.feed(&olivias, Caller{Person: "olivia"}, "p1", summaryIs("From h00."))
	w.advance(time.Minute)
	post("h29", "Later from h29.")
	w.feed(&olivias, Caller{Person: "olivia"}, "p1", summaryIs("Later from h29."))

	// Off the problem, an agent's summaries are off the feed.
	w.write(olivia, update("problems/p1", map[string]any{"houseAgents": agents[:30]}))
	w.feed(&olivias, Caller{Person: "olivia"}, "p1", summaryIs("From h00."))
	w.write(olivia, update("problems/p1", map[string]any{"houseAgents": []any{"house"}}))
	w.feed(&olivias, Caller{Person: "olivia"}, "p1", summaryIs(""))
	w.write(olivia, update("problems/p1", map[string]any{"houseAgents": []any{}}))
	w.feed(&olivias, Caller{Person: "olivia"}, "p1", summaryIs(""))

	// Many summaries: the feed reads only the newest.
	w.write(olivia, update("problems/p1", map[string]any{"houseAgents": []any{"house"}}))
	var writes []dataapi.BatchWrite
	for i := range maxPages + 1 {
		at := w.clock.Add(time.Duration(i+1) * time.Second)
		writes = append(writes, create(fmt.Sprintf("summaries/p1-%d", at.UnixNano()), map[string]any{"problem": "p1", "agent": "house",
			"text": fmt.Sprintf("Number %d.", i), "createdAt": stamp(at)}))
	}
	slices.Reverse(writes)
	w.write(deskClaims, writes...)
	w.feed(&olivias, Caller{Person: "olivia"}, "p1", summaryIs(fmt.Sprintf("Number %d.", maxPages)))
}

// tap is a transport to the Data API that keeps each request it sends,
// and answers in its place, 503 unless answer says otherwise, when refuse
// says so of it and its body.
type tap struct {
	mu     sync.Mutex
	sent   []string
	refuse func(r *http.Request, body []byte) bool
	answer int
}

func (t *tap) RoundTrip(r *http.Request) (*http.Response, error) {
	var body []byte
	if r.Body != nil {
		var err error
		if body, err = io.ReadAll(r.Body); err != nil {
			return nil, err
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	t.mu.Lock()
	t.sent = append(t.sent, r.Method+" "+r.URL.RequestURI())
	t.mu.Unlock()
	if t.refuse != nil && t.refuse(r, body) {
		return &http.Response{StatusCode: cmp.Or(t.answer, http.StatusServiceUnavailable), Header: http.Header{}, Request: r,
			Body: io.NopCloser(strings.NewReader("not now"))}, nil
	}
	return http.DefaultTransport.RoundTrip(r)
}

// through is w's desk with its own requests going through t.
func (w *world) through(t *tap) *Desk {
	cl := w.desk.Data
	cl.HTTP = &http.Client{Transport: t}
	return &Desk{Data: cl, Now: w.now}
}

// A summary the desk can't write, or can't read back for the feed, is an
// error, not silence. One it wrote shows as soon as it answers.
func TestSummaryWithTheDataAPIDown(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	noWrites := w.through(&tap{refuse: func(r *http.Request, _ []byte) bool { return r.URL.Path == "/v1/batch" }})
	if _, err := noWrites.Summarize(ctx, as(w.url, house), houseCaller, "p1", "Fine."); status(err) != http.StatusServiceUnavailable {
		t.Fatalf("a summary the desk couldn't write: %v", err)
	}
	noReads := w.through(&tap{refuse: func(_ *http.Request, body []byte) bool {
		return bytes.Contains(body, []byte(`"collection":"summaries"`))
	}})
	if _, err := noReads.Status(ctx, as(w.url, caller.Claims{Sub: "alice"}), alice, "p1"); status(err) != http.StatusServiceUnavailable {
		t.Fatalf("a feed whose summary can't be read: %v", err)
	}

	tapped := &tap{}
	if _, err := w.through(tapped).Summarize(ctx, as(w.url, house), houseCaller, "p1", "Fine."); err != nil {
		t.Fatal(err)
	}
	waited := fmt.Sprintf("GET /v1/documents/summaries/p1-%d?minVersion=", w.clock.UnixNano())
	if !slices.ContainsFunc(tapped.sent, func(s string) bool { return strings.HasPrefix(s, waited) }) {
		t.Fatalf("it answered before the summary showed: sent %q, want %s…", tapped.sent, waited)
	}
}

// Over MCP a house agent with the desk scope, or the scopes to read and
// plan problems, posts a summary, and desk_status shows it; people aren't
// offered the tool.
func TestMCPSummary(t *testing.T) {
	w := newWorld(t)
	url := w.mcpURL()
	in := SummaryIn{Problem: "pub", Text: "The first task is out."}

	var s Summary
	must(t, connect(t, url, ptr(agentClaims("house", "desk"))), ToolSummary, in, &s)
	if s.Agent != "house" || s.Model != "house-1" || s.Text != in.Text || !s.At.Equal(w.clock) {
		t.Fatalf("summary %+v", s)
	}
	var st Status
	must(t, connect(t, url, nil), ToolStatus, ProblemIn{Problem: "pub"}, &st)
	if st.Summary == nil || !sameSummary(*st.Summary, s) {
		t.Fatalf("a visitor's desk_status shows %+v", st.Summary)
	}
	w.advance(time.Minute)
	must(t, connect(t, url, ptr(agentClaims("house", "problems:read", "problems:plan"))), ToolSummary, in, &s)
	for _, c := range []struct {
		claims *caller.Claims
		want   string
	}{
		{ptr(agentClaims("house", "problems:read")), "needs the desk scope, or problems:read and problems:plan"},
		{ptr(agentClaims("house", "problems:plan")), "needs the desk scope, or problems:read and problems:plan"},
		{ptr(agentClaims("house2", "desk")), "isn't one of problem pub's house agents"},
		{&bobsClaude, "isn't one of problem pub's house agents"},
		{nil, "sign in"},
		{&deskClaims, "a summary comes from one of the problem's house agents, not a workload caller"},
	} {
		refused(t, connect(t, url, c.claims), ToolSummary, in, c.want)
	}

	people := connect(t, url, &caller.Claims{Sub: "olivia"})
	list, err := people.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range list.Tools {
		if tl.Name == ToolSummary {
			t.Fatal("a person is offered desk_summary")
		}
	}
	if in := people.InitializeResult().Instructions; strings.Contains(in, ToolSummary) {
		t.Errorf("a person's instructions name desk_summary: %s", in)
	}
	if in := connect(t, url, nil).InitializeResult().Instructions; !strings.Contains(in, ToolSummary) {
		t.Errorf("an agent's instructions don't name desk_summary: %s", in)
	}
}
