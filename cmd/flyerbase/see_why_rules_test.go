package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// A synchronized writer also lets the slow-output test pause a terminal.
type seeWhyRulesOutput struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	blocked chan struct{}
	resume  chan struct{}
	once    sync.Once
}

func (o *seeWhyRulesOutput) Write(p []byte) (int, error) {
	if o.blocked != nil {
		o.once.Do(func() { close(o.blocked); <-o.resume })
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.Write(p)
}

func (o *seeWhyRulesOutput) text() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.String()
}

type seeWhyRulesWatch struct {
	t                   *testing.T
	nc                  *nats.Conn
	js                  jetstream.JetStream
	project, env, topic string
	out, errOut         seeWhyRulesOutput
	done                chan error
}

func newSeeWhyRules(t *testing.T) *seeWhyRulesWatch {
	nc, js := testenv.NATS(t)
	p := fmt.Sprintf("app%d", rand.IntN(100000))
	e := fmt.Sprintf("live%d", rand.IntN(100000))
	return &seeWhyRulesWatch{t: t, nc: nc, js: js, project: p, env: e, topic: "fb." + p + "." + e + ".decisions", done: make(chan error, 1)}
}

// Use the same serializer as the production log sink. The timestamp is
// deliberately far from the clock on the machine running the command.
type seeWhyRulesCapture struct{ ev *event.Event }

func (c *seeWhyRulesCapture) Publish(_ context.Context, _ string, ev *event.Event) error {
	c.ev = ev
	return nil
}

func (w *seeWhyRulesWatch) wire(who, action, on string, yes bool, policies, issues []string) []byte {
	w.t.Helper()
	c := new(seeWhyRulesCapture)
	sink := rules.LogSink{Pub: c, Subject: w.topic, Source: "//flyerbase/projects/" + w.project + "/envs/" + w.env + "/rules"}
	req := rules.Request{Subject: rules.Ref{Type: "User", ID: who}, Action: action,
		Resource: rules.Ref{Type: "Post", ID: on, Properties: map[string]any{"body": "private-doc-value"}},
		Context:  map[string]any{"client": "mobile-" + on, "flags": []any{"trial", true}}}
	sink.Record(w.t.Context(), req, rules.Decision{ID: event.NewID(), Revision: "revision-" + who, Allow: yes, Reasons: policies, Errors: issues})
	if c.ev == nil {
		w.t.Fatal("missing decision fixture")
	}
	c.ev.Time = time.Date(2023, 5, 2, 17, 42, 31, 0, time.UTC)
	b, err := rules.MarshalEvent(c.ev)
	if err != nil {
		w.t.Fatal(err)
	}
	return b
}

func (w *seeWhyRulesWatch) post(topic string, b []byte) {
	w.t.Helper()
	if err := w.nc.Publish(topic, b); err != nil {
		w.t.Fatal(err)
	}
}

func (w *seeWhyRulesWatch) args(flags ...string) []string {
	if w.project == "demo" {
		return append([]string{"watch", "-env", w.env, "-nats", w.nc.ConnectedUrl()}, flags...)
	}
	return append([]string{"watch", "-project", w.project, "-env", w.env, "-nats", w.nc.ConnectedUrl()}, flags...)
}

func seeWhyRulesMentions(text string, words ...string) bool {
	for _, s := range words {
		if strings.Contains(strings.ToLower(text), s) {
			return true
		}
	}
	return false
}

func (w *seeWhyRulesWatch) ready() {
	w.t.Helper()
	limit := time.NewTimer(10 * time.Second)
	defer limit.Stop()
	for !strings.Contains(w.errOut.text(), "\n") {
		select {
		case err := <-w.done:
			w.t.Fatalf("ended before watching: %v: %s", err, w.errOut.text())
		case <-limit.C:
			w.t.Fatal("no startup line")
		case <-time.After(5 * time.Millisecond):
		}
	}
	if !seeWhyRulesMentions(w.errOut.text(), "live", "now", "earlier", "past", "history", "new decisions", "previous", "future") {
		w.t.Fatalf("startup must explain live-only results: %q", w.errOut.text())
	}
}

func (w *seeWhyRulesWatch) start(flags ...string) {
	w.t.Helper()
	go func() { w.done <- rulesCmd(w.args(flags...), &w.out, &w.errOut) }()
	w.ready()
}

func (w *seeWhyRulesWatch) finish(within time.Duration, n int) []string {
	w.t.Helper()
	select {
	case err := <-w.done:
		if err != nil {
			w.t.Fatalf("watch: %v %s", err, w.errOut.text())
		}
	case <-time.After(within):
		w.t.Fatalf("watch still running after %v", within)
	}
	out := w.out.text()
	if out == "" && n == 0 {
		return nil
	}
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != n || strings.Contains(out+w.errOut.text(), "private-doc-value") {
		w.t.Fatalf("want %d decision lines, got %.400q", n, out)
	}
	for _, line := range lines {
		if strings.IndexFunc(line, func(r rune) bool { return unicode.IsControl(r) && r != '\t' }) >= 0 {
			w.t.Fatalf("unescaped control in %.200q", line)
		}
	}
	return lines
}

func seeWhyRulesHas(t *testing.T, line string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if p == "yes" || p == "no" {
			if !regexp.MustCompile("\\b" + p + "\\b").MatchString(line) {
				t.Errorf("%q does not contain verdict %q", line, p)
			}
			continue
		}
		if !strings.Contains(line, p) {
			t.Errorf("%q does not include %q", line, p)
		}
	}
}

func TestSeeWhyRulesDemo(t *testing.T) {
	w := newSeeWhyRules(t)
	w.project, w.env, w.topic = "demo", "prod", "fb.demo.prod.decisions"
	fmt.Println("flyerbase rules watch -env prod -limit 2")
	w.start("-limit", "2", "-for", "20s")
	w.post(w.topic, w.wire("bob", "read", "news", true, []string{"read-news"}, nil))
	w.post(w.topic, w.wire("bob", "update", "news", false, nil, nil))
	lines := w.finish(7*time.Second, 2)
	fmt.Println(strings.Join(lines, "\n"))
	seeWhyRulesHas(t, lines[0], "17:42:31", "yes", "User::bob", "read", "Post::news", "read-news")
	seeWhyRulesHas(t, lines[1], "17:42:31", "no", "User::bob", "update", "Post::news")
	if !seeWhyRulesMentions(lines[1], "no policy", "no policies", "none", "implicit", "default deny", "no matching") {
		t.Errorf("missing explanation for refusal: %q", lines[1])
	}
}

func TestSeeWhyRulesLive(t *testing.T) {
	w := newSeeWhyRules(t)
	stream, err := w.js.CreateStream(t.Context(), jetstream.StreamConfig{Name: "DECISIONS", Storage: jetstream.MemoryStorage, Subjects: []string{w.topic}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.js.Publish(t.Context(), w.topic, w.wire("old", "get", "past", true, nil, nil)); err != nil {
		t.Fatal(err)
	}
	w.start("-limit", "2", "-for", "20s")
	for _, topic := range []string{"fb." + w.project + ".else.decisions", "fb.other." + w.env + ".decisions", w.topic + ".other"} {
		w.post(topic, w.wire("elsewhere", "create", "story", true, nil, nil))
	}
	name := fmt.Sprintf("member%d", rand.Uint64())
	reason := fmt.Sprintf("forbid%d", rand.Uint64())
	w.post(w.topic, w.wire(name, "delete", "notes", false, []string{reason, "second-reason"}, []string{"bad-field", "missing-key"}))
	w.post(w.topic, w.wire(name, "like", "notes", true, []string{"first", "second"}, nil))
	if _, err := w.js.Publish(t.Context(), w.topic, w.wire("later", "delete", "notes", false, nil, nil)); err != nil {
		t.Fatal(err)
	}
	lines := w.finish(7*time.Second, 2)
	seeWhyRulesHas(t, lines[0], "17:42:31", "no", "User::"+name, "delete", "Post::notes", reason, "second-reason", "bad-field", "missing-key")
	seeWhyRulesHas(t, lines[1], "yes", "User::"+name, "like", "Post::notes", "first", "second")
	info, err := stream.Info(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if info.State.Consumers != 0 || info.State.Msgs != 4 {
		t.Errorf("decision log changed: consumers=%d messages=%d", info.State.Consumers, info.State.Msgs)
	}
}

func TestSeeWhyRulesFilters(t *testing.T) {
	w := newSeeWhyRules(t)
	name := fmt.Sprintf("n%d", rand.Uint64())
	doc := fmt.Sprintf("note%d", rand.Uint64())
	w.start("-no", "-who", "User::"+name, "-action", "update", "-on", "Post::"+doc, "-limit", "2", "-for", "20s")
	for _, reason := range []string{"early", "late"} {
		w.post(w.topic, w.wire(name, "update", doc, true, []string{"allowed"}, nil))
		w.post(w.topic, w.wire(name+"x", "update", doc, false, []string{"wrong-subject"}, nil))
		w.post(w.topic, w.wire(name, "updateAll", doc, false, []string{"wrong-action"}, nil))
		w.post(w.topic, w.wire(name, "update", doc+"x", false, []string{"wrong-resource"}, nil))
		w.post(w.topic, w.wire(name, "update", doc, false, []string{reason}, nil))
	}
	got := w.finish(7*time.Second, 2)
	for i, s := range []string{"early", "late"} {
		seeWhyRulesHas(t, got[i], "User::"+name, "Post::"+doc, "update", s, "no")
	}
}

// A filter used alone must not implicitly require the others. Change both
// the limit and the event time, and ensure unmatched entries do not count.
func TestSeeWhyRulesSingles(t *testing.T) {
	for _, filter := range []string{"-who", "-action", "-on"} {
		w := newSeeWhyRules(t)
		name := fmt.Sprintf("member%d", rand.Uint64())
		action := fmt.Sprintf("share%d", rand.Uint64())
		item := fmt.Sprintf("note%d", rand.Uint64())
		want := map[string]string{"-who": "User::" + name, "-action": action, "-on": "Post::" + item}
		n := 3 + rand.IntN(4)
		w.start(filter, want[filter], "-limit", fmt.Sprint(n), "-for", "20s")
		stamp := time.Date(2022, 8, 4, 13, rand.IntN(60), rand.IntN(60), 0, time.UTC)
		for i := range n {
			w.post(w.topic, w.wire(name+"x", action+"x", item+"x", false, nil, nil))
			var ev event.Event
			b := w.wire(name, action, item, i%2 == 0, []string{fmt.Sprintf("rule%d", i)}, nil)
			if err := json.Unmarshal(b, &ev); err != nil {
				t.Fatal(err)
			}
			ev.Time = stamp.Add(time.Duration(i) * time.Second)
			b, err := rules.MarshalEvent(&ev)
			if err != nil {
				t.Fatal(err)
			}
			w.post(w.topic, b)
		}
		for i, line := range w.finish(7*time.Second, n) {
			seeWhyRulesHas(t, line, stamp.Add(time.Duration(i)*time.Second).Format("15:04:05"), "User::"+name, action, "Post::"+item, fmt.Sprintf("rule%d", i))
		}
	}
}

// Give different kinds the same ID, so comparing only the ID is insufficient.
// Encode the event in a non-UTC time zone and send an unrelated event on the
// same subject. Only actual decisions may count towards the output limit.
func TestSeeWhyRulesTypes(t *testing.T) {
	for _, machine := range []bool{false, true} {
		w := newSeeWhyRules(t)
		who := fmt.Sprintf("worker%d", rand.Uint64())
		on := fmt.Sprintf("invoice%d", rand.Uint64())
		args := []string{"-who", "Agent::" + who, "-on", "Invoice::" + on, "-action", "approve", "-no", "-limit", "1", "-for", "20s"}
		if machine {
			args = append(args, "-json")
		}
		w.start(args...)
		stamp := time.Date(2021, 10, 1, 1, 29, rand.IntN(60), 0, time.FixedZone("east", 19800))
		send := func(kind, subject, resource, action, policy string, yes bool) {
			c := new(seeWhyRulesCapture)
			sink := rules.LogSink{Pub: c, Subject: w.topic, Source: "//flyerbase/projects/" + w.project + "/envs/" + w.env + "/rules"}
			req := rules.Request{Subject: rules.Ref{Type: subject, ID: who}, Action: action, Resource: rules.Ref{Type: resource, ID: on}}
			sink.Record(t.Context(), req, rules.Decision{ID: event.NewID(), Revision: "bill", Allow: yes, Reasons: []string{policy}})
			if c.ev == nil {
				t.Fatal("missing test event")
			}
			c.ev.Type, c.ev.Time = kind, stamp
			b, err := rules.MarshalEvent(c.ev)
			if err != nil {
				t.Fatal(err)
			}
			w.post(w.topic, b)
		}
		send("example.other", "Agent", "Invoice", "approve", "unrelated", false)
		send(rules.DecisionMade, "User", "Invoice", "approve", "wrong-actor", false)
		send(rules.DecisionMade, "Agent", "Post", "approve", "wrong-document", false)
		send(rules.DecisionMade, "Agent", "Invoice", "approve", "permitted", true)
		send(rules.DecisionMade, "Agent", "Invoice", "refund", "wrong-action", false)
		send(rules.DecisionMade, "Agent", "Invoice", "approve", "right-policy", false)
		line := w.finish(7*time.Second, 1)[0]
		if !machine {
			seeWhyRulesHas(t, line, "Agent::"+who, "Invoice::"+on, "approve", "right-policy", "no", stamp.UTC().Format("15:04:05"))
			continue
		}
		var got struct {
			Time              time.Time
			Subject, Resource rules.Ref
			Decision          *bool
			Action            string
			Reasons           []string
		}
		if err := json.Unmarshal([]byte(line), &got); err != nil {
			t.Fatal(err)
		}
		_, offset := got.Time.Zone()
		if !got.Time.Equal(stamp) || offset != 0 || got.Subject.Type != "Agent" || got.Subject.ID != who || got.Resource.Type != "Invoice" || got.Resource.ID != on || got.Decision == nil || *got.Decision || got.Action != "approve" || !reflect.DeepEqual(got.Reasons, []string{"right-policy"}) {
			t.Fatalf("expected only the matching Agent/Invoice refusal in UTC, got %s", line)
		}
	}
}

func TestSeeWhyRulesJSON(t *testing.T) {
	w := newSeeWhyRules(t)
	w.start("-json", "-limit", "2", "-for", "20s")
	names := []string{fmt.Sprintf("reader%d", rand.Uint64()), "Renée"}
	for i, who := range names {
		w.post(w.topic, w.wire(who, "list", "photos", i == 0, []string{"list-" + who}, []string{"warning-" + who}))
	}
	for i, line := range w.finish(7*time.Second, 2) {
		var got map[string]any
		if err := json.Unmarshal([]byte(line), &got); err != nil {
			t.Fatalf("JSON line: %v %q", err, line)
		}
		who := names[i]
		want := map[string]any{"subject": map[string]any{"type": "User", "id": who}, "action": "list", "resource": map[string]any{"type": "Post", "id": "photos"}, "time": "2023-05-02T17:42:31Z", "decision": i == 0, "reasons": []any{"list-" + who}, "errors": []any{"warning-" + who}, "context": map[string]any{"client": "mobile-photos", "flags": []any{"trial", true}}, "rulesetRevision": "revision-" + who}
		for key, val := range want {
			if !reflect.DeepEqual(got[key], val) {
				t.Errorf("%s got %v, want %v", key, got[key], val)
			}
		}
	}
}

func TestSeeWhyRulesTerminal(t *testing.T) {
	w := newSeeWhyRules(t)
	w.start("-limit", "2", "-for", "20s")
	w.post(w.topic, w.wire("name\nend", "edit\rfinish", "doc\x1bnext", false, []string{"policy\nsecond"}, []string{"err\rmore"}))
	w.post(w.topic, w.wire("name end", "edit finish", "doc next", false, []string{"policy second"}, []string{"err more"}))
	lines := w.finish(7*time.Second, 2)
	line := lines[0]
	for _, part := range []string{"name end", "edit finish", "doc next", "policy second", "err more"} {
		if strings.Contains(line, part) || strings.Contains(line, strings.ReplaceAll(part, " ", "")) {
			t.Errorf("control in %q was replaced with a space or removed: %q", part, line)
		}
	}
	if line == lines[1] {
		t.Error("control characters and spaces produced identical text")
	}
	seeWhyRulesHas(t, line, "name", "end", "edit", "finish", "doc", "next", "policy", "second", "err", "more")
}

func TestSeeWhyRulesDuration(t *testing.T) {
	w := newSeeWhyRules(t)
	started := time.Now()
	w.start("-for", "500ms", "-limit", "10", "-no")
	w.post(w.topic, w.wire("alice", "read", "news", true, nil, nil))
	w.post(w.topic, w.wire("bob", "edit", "notes", false, nil, nil))
	lines := w.finish(5*time.Second, 1)
	if elapsed := time.Since(started); elapsed < 400*time.Millisecond {
		t.Errorf("ended early after %v", elapsed)
	}
	seeWhyRulesHas(t, lines[0], "User::bob", "edit", "Post::notes")
}

func TestSeeWhyRulesLoss(t *testing.T) {
	w := newSeeWhyRules(t)
	w.out.blocked = make(chan struct{})
	w.out.resume = make(chan struct{})
	release := sync.OnceFunc(func() { close(w.out.resume) })
	defer release()
	w.start("-for", "3s")
	// A general warning on startup is not evidence that this burst lost data.
	startup := w.errOut.text()
	b := w.wire("tester", "read", "clip", true, []string{"view"}, nil)
	w.post(w.topic, b)
	select {
	case <-w.out.blocked:
	case <-time.After(2 * time.Second):
		t.Fatal("first line not written live")
	}
	// A bounded local burst with output stalled must not hold up the publisher.
	for range 20000 {
		w.post(w.topic, b)
	}
	if err := w.nc.FlushTimeout(2 * time.Second); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	release()
	select {
	case err := <-w.done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("blocked output stopped the time limit")
	}
	if bytes.Count([]byte(w.out.text()), []byte("\n")) < 20001 && !seeWhyRulesMentions(strings.TrimPrefix(w.errOut.text(), startup), "miss", "drop", "lost", "skip", "gap", "loss", "behind") {
		t.Errorf("no warning about missing decisions: %s", w.errOut.text())
	}
}

func TestSeeWhyRulesInterrupt(t *testing.T) {
	// Only the isolated child receives Ctrl-C. Never signal the test runner.
	const key = "FLYERBASE_TEST_SEE_WHY_RULES"
	if args := os.Getenv(key); args != "" {
		if err := rulesCmd(strings.Split(args, " "), os.Stdout, os.Stderr); err != nil {
			t.Fatal(err)
		}
		return
	}
	w := newSeeWhyRules(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestSeeWhyRulesInterrupt$")
	cmd.Env = append(os.Environ(), key+"="+strings.Join(w.args(), " "))
	cmd.Stdout, cmd.Stderr = &w.out, &w.errOut
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { w.done <- cmd.Wait() }()
	w.ready()
	w.post(w.topic, w.wire("reader", "get", "notes", true, []string{"visible"}, nil))
	end := time.Now().Add(5 * time.Second)
	for !strings.Contains(w.out.text(), "visible") && time.Now().Before(end) {
		time.Sleep(5 * time.Millisecond)
	}
	if !strings.Contains(w.out.text(), "visible") {
		t.Fatal("no live decision before Ctrl-C")
	}
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-w.done:
		if err != nil {
			t.Fatalf("Ctrl-C: %v", err)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("watch did not stop after Ctrl-C")
	}
}
