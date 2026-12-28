package desk

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/caller"
)

// A person lets an agent take so many tokens a day. At its limit it finishes what it has,
// and gets nothing new of any kind, on any problem, until that is a day old or its person
// raises the limit. Nobody else is held to it.
func TestLimit(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	mine := &auth.MyAgents{Agents: []auth.AgentSignIn{
		{ID: "s1", Client: "claude-code", LastUsedAt: w.now()}, {ID: "s2", Client: "claude-code-2", LastUsedAt: w.now().Add(-time.Hour)}}}
	at := w.devicesDesk(mine, &atomic.Value{})
	cs := connect(t, at, &asAlice)
	one, two := alices("claude-code"), alices("claude-code-2")
	usage := func(in DevicesIn) DeviceUsage {
		t.Helper()
		var out DevicesOut
		must(t, cs, ToolDevices, in, &out)
		for _, d := range out.Devices {
			if d.ID == "s2" && (d.Usage == nil || *d.Usage != DeviceUsage{}) {
				t.Fatalf("the other one: %+v", d.Usage)
			}
		}
		return *out.Devices[0].Usage
	}

	l := w.next(one)
	if _, err := w.desk.Heartbeat(ctx, one, l.Task, "", 300); err != nil {
		t.Fatal(err)
	}
	w.waitFor(w.desk.Data, "leases", "holder", "alice", 1)
	if got := usage(DevicesIn{LimitClient: "claude-code", Limit: 1000}); got != (DeviceUsage{Took: 300, Limit: 1000}) {
		t.Fatalf("it has %+v", got)
	}
	giveBack := func(l Lease, tokens int64) {
		t.Helper()
		if _, err := w.desk.Release(ctx, one, l.Task, WhyOther, "Something else.", tokens); err != nil {
			t.Fatal(err)
		}
		w.written("releases/" + l.attemptID())
		w.advance(2 * time.Minute)
	}
	giveBack(l, 600)
	l = w.next(one)
	giveBack(l, 0) // it doesn't say
	if got := usage(DevicesIn{}); got != (DeviceUsage{Took: 600, Untold: 1, Limit: 1000}) {
		t.Fatalf("it has %+v", got)
	}
	l = w.next(one)
	if _, err := w.desk.Heartbeat(ctx, one, l.Task, "", 400); err != nil {
		t.Fatal(err)
	}
	if again := w.next(one); again.Task != l.Task {
		t.Fatalf("at its limit it has %s, not %s", again.Task, l.Task)
	}
	giveBack(l, 450)
	first := w.now().Add(-6 * time.Minute) // when the 600 ended

	giveAny := func(c Caller) error {
		_, err := giveOne(ctx, w.desk, Assistant{Person: c.Person, Agent: c.Agent, Model: c.Model}, "p1", func() (string, error) { return "t1", nil },
			func(string) (Visit, time.Time) { return Visit{Did: DidTakeTests, Task: "t1"}, time.Time{} })
		return err
	}
	free := first.Add(24*time.Hour + time.Minute - time.Nanosecond).Truncate(time.Minute)
	says := "over budget: claude-code has taken 1050 of the 1000 tokens that its person lets it take in 24 hours; it gets new work from " +
		free.Format("2006-01-02 15:04Z") + " on, or once its person raises the limit under Your devices. What it holds, it can finish"
	isRefused := func(err error) {
		t.Helper()
		if !errors.Is(err, ErrOverBudget) || !noneNow(err) || err.Error() != says {
			t.Fatalf("at its limit it gets %v\nwant %s", err, says)
		}
	}
	isRefused(giveAny(one))
	_, err := w.desk.Next(ctx, one, "p1")
	isRefused(err)
	if _, err := w.desk.WriteNext(ctx, one, "p1", ""); err == nil {
		t.Fatal("it gets tests to write")
	}
	agent := own{"claude-code", "alice", "claude-opus-5-6"}.claims()
	refused(t, connect(t, at, &agent), ToolWorkNext, WorkIn{Problem: "p1"}, says)
	if got := usage(DevicesIn{}); got.Took != 1050 || !got.MoreAt.Equal(free) {
		t.Fatalf("it has %+v, not free from %s", got, free)
	}
	// Its person's other agent goes on, and other people's.
	if l := w.next(two); l.Task == "" {
		t.Fatal("the other one gets nothing")
	}
	w.next(bob)

	// It counts at once when the limit is raised, and when it is taken off.
	usage(DevicesIn{LimitClient: "claude-code", Limit: 1051})
	if err := giveAny(one); err != nil {
		t.Fatal(err)
	}
	usage(DevicesIn{LimitClient: "claude-code", Limit: 1000})
	isRefused(giveAny(one))
	w.advance(free.Add(-time.Minute).Sub(w.now()))
	isRefused(giveAny(one))
	w.advance(time.Minute)
	if err := giveAny(one); err != nil {
		t.Fatalf("a day later: %v", err)
	}
	if got := usage(DevicesIn{LimitClient: "claude-code"}); got.Limit != 0 {
		t.Fatalf("without a limit: %+v", got)
	}

	refused(t, cs, ToolDevices, DevicesIn{LimitClient: "codex", Limit: 5}, "no agent of yours is signed in as codex")
	refused(t, cs, ToolDevices, DevicesIn{LimitClient: "claude-code", Limit: -1}, "tokens -1")
	refused(t, cs, ToolDevices, DevicesIn{Limit: 5}, "a limit goes with limitClient")
	refused(t, cs, ToolDevices, DevicesIn{LimitClient: "claude-code", Remove: "s1"}, "a limit goes with limitClient")
	// An agent can't raise its own.
	for _, c := range []*caller.Claims{&agent, nil} {
		if res, err := connect(t, at, c).CallTool(ctx, &mcp.CallToolParams{Name: ToolDevices, Arguments: DevicesIn{LimitClient: "claude-code"}}); err == nil && !res.IsError {
			t.Fatalf("%+v set a limit", c)
		}
	}
}

type noLimitsYet struct{ next http.RoundTripper }

func (n noLimitsYet) RoundTrip(r *http.Request) (*http.Response, error) {
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	if strings.Contains(r.URL.Path, "/limits/") || bytes.Contains(body, []byte(`"collection":"limits"`)) {
		return &http.Response{StatusCode: http.StatusForbidden, Body: io.NopCloser(strings.NewReader("denied")), Header: http.Header{}, Request: r}, nil
	}
	return n.next.RoundTrip(r)
}

// A desk that is up before the rules that know limits gives out work as before, and says
// that it can't keep a limit.
func TestLimitBeforeItsRules(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.desk.Data.HTTP = &http.Client{Transport: noLimitsYet{http.DefaultTransport}}
	if l := w.next(alices("claude-code")); l.Task == "" {
		t.Fatal("it gets nothing")
	}
	devices := []Device{{Client: "claude-code", Agent: alices("claude-code").Agent}}
	if err := w.desk.limitsOn(ctx, "alice", devices, w.now()); err != nil || devices[0].Usage != nil {
		t.Fatalf("%+v, %v", devices, err)
	}
	if err := w.desk.setLimit(ctx, "alice", "claude-code", 5); err == nil || !strings.Contains(err.Error(), "can't keep limits yet") {
		t.Fatal(err)
	}
}
