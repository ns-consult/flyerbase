package topics

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/dispatch"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/event/eventtest"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

type env struct {
	Env
	t   *testing.T
	srv *httptest.Server
	d   *dispatch.Dispatcher
}

func ruleset(t *testing.T, dir string) *rules.Engine {
	t.Helper()
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	return rules.New(rs)
}

func setup(t *testing.T, az caller.Authorizer) *env {
	t.Helper()
	_, js := testenv.NATS(t)
	e := &env{Env: Env{JS: js, Project: "demo", Env: "dev"}, t: t}
	if err := e.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eventtest.CheckStream(t, js, e.Stream(), nil) })
	stream, prefix := dispatch.DeadLetterNames("demo", "dev")
	if _, err := js.CreateOrUpdateStream(t.Context(), dispatch.DeadLetterConfig(stream, prefix, 1)); err != nil {
		t.Fatal(err)
	}
	e.d = &dispatch.Dispatcher{JS: js, DeadLetterStream: stream, DeadLetterPrefix: prefix}
	t.Cleanup(e.d.Stop)
	mux := http.NewServeMux()
	(&API{Env: e.Env, Rules: az, Source: "//test/topics", TrustPayloadHeader: true}).Register(mux)
	e.srv = httptest.NewServer(mux)
	t.Cleanup(e.srv.Close)
	return e
}

func (e *env) post(claims *caller.Claims, topic, body string) (int, map[string]any) {
	e.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, e.srv.URL+"/v1/topics/"+topic+"/messages", bytes.NewBufferString(body))
	if claims != nil {
		b, _ := json.Marshal(claims)
		req.Header.Set(caller.PayloadHeader, base64.RawURLEncoding.EncodeToString(b))
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

// publish is a post that has to work; it returns the message's id.
func (e *env) publish(topic, body string) string {
	e.t.Helper()
	status, out := e.post(service, topic, body)
	id, _ := out["id"].(string)
	if status != http.StatusCreated || id == "" {
		e.t.Fatalf("publish %s: %d %v", body, status, out)
	}
	return id
}

func (e *env) messages() uint64 {
	e.t.Helper()
	s, err := e.JS.Stream(e.t.Context(), e.Stream())
	if err != nil {
		e.t.Fatal(err)
	}
	return s.CachedInfo().State.Msgs
}

var (
	service = &caller.Claims{Sub: "signup", Kind: "workload"}
	alice   = &caller.Claims{Sub: "alice"}
)

// function is a subscriber: it answers 500 while broken, and else 200.
type function struct {
	mu     sync.Mutex
	broken bool
	ids    []string // of each delivery
	last   Published
	time   string
	srv    *httptest.Server
}

func newFunction(t *testing.T) *function {
	f := &function{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.ids, f.time = append(f.ids, r.Header.Get("Ce-Id")), r.Header.Get("Ce-Time")
		f.last = Published{}
		if err := json.Unmarshal(b, &f.last); err != nil || r.Header.Get("Ce-Type") != event.TopicPublished {
			t.Errorf("%s: %s, %v", r.Header.Get("Ce-Type"), b, err)
		}
		if f.broken {
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *function) got() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.ids...)
}

func (f *function) setBroken(b bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.broken = b
}

func (e *env) trigger(name, topic string, f *function) dispatch.Trigger {
	return dispatch.Trigger{Name: name, Stream: e.Stream(), Filter: e.Subject(topic), Types: []string{event.TopicPublished},
		URL: f.srv.URL, MaxDeliver: 3, Backoff: []time.Duration{20 * time.Millisecond}}
}

func (e *env) apply(ts ...dispatch.Trigger) {
	e.t.Helper()
	if err := e.d.Apply(e.t.Context(), ts); err != nil {
		e.t.Fatal(err)
	}
}

// want waits for the deliveries, and sees that no other follows.
func want(t *testing.T, what string, f *function, ids ...string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for len(f.got()) < len(ids) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(150 * time.Millisecond)
	if got := f.got(); strings.Join(got, " ") != strings.Join(ids, " ") {
		t.Fatalf("%s got %v, want %v", what, got, ids)
	}
}

func TestEverySubscriberGetsEveryMessage(t *testing.T) {
	e := setup(t, ruleset(t, "testdata/ruleset"))
	mail, stats, other := newFunction(t), newFunction(t), newFunction(t)
	// Nobody subscribes yet: the message is stored, and nobody who comes gets it.
	early := e.publish("user.signed-up", `{"json":{"uid":"early"}}`)
	stats.setBroken(true)
	mailT, statsT, otherT := e.trigger("fn-mail", "user.signed-up", mail), e.trigger("fn-stats", "user.signed-up", stats), e.trigger("fn-other", "user", other)
	e.apply(mailT, statsT, otherT)

	id := e.publish("user.signed-up", `{"json":{"uid":"alice","n":12345678901234567890},"attributes":{"plan":"free"}}`)
	want(t, "mail", mail, id)
	want(t, "stats, which fails", stats, id, id, id) // the id stays
	want(t, "a subscriber of another topic", other)
	m := mail.last.Message
	if string(m.JSON) != `{"uid":"alice","n":12345678901234567890}` || m.Attributes["plan"] != "free" || m.MessageID != id ||
		mail.last.Topic != "user.signed-up" || time.Since(m.PublishTime) > time.Minute || m.PublishTime.Format(time.RFC3339Nano) != mail.time {
		t.Errorf("delivered %+v at %s", mail.last, mail.time)
	}

	// It is on the list of failed events, once, for the one that failed.
	stream, prefix := dispatch.DeadLetterNames("demo", "dev")
	failures := dispatch.Failures{JS: e.JS, Stream: stream, Prefix: prefix}
	list, err := failures.List(t.Context(), "")
	if err != nil || len(list) != 1 || list[0].Trigger != "fn-stats" || list[0].Attempts != 3 {
		t.Fatalf("failures %+v, %v", list, err)
	}
	stats.setBroken(false)
	if errs, err := failures.Resend(t.Context(), "fn-stats", list); err != nil || errs[0] != nil {
		t.Fatal(errs, err)
	}
	want(t, "stats, sent again", stats, id, id, id, id)
	want(t, "mail, after that", mail, id)

	// Bytes; and somebody who comes later can start from a time.
	raw := e.publish("user.signed-up", `{"data":"AAH/"}`)
	want(t, "mail", mail, id, raw)
	if m := mail.last.Message; !bytes.Equal(m.Data, []byte{0, 1, 255}) || m.JSON != nil {
		t.Errorf("delivered %+v", m)
	}
	late := newFunction(t)
	lateT := e.trigger("fn-late", "user.signed-up", late)
	lateT.StartAt, lateT.Ordered = time.Now().Add(-time.Hour), true
	e.apply(mailT, statsT, otherT, lateT)
	want(t, "late, from an hour ago", late, early, id, raw)
	want(t, "mail, at the end", mail, id, raw)
}

func TestPublishAPI(t *testing.T) {
	e := setup(t, ruleset(t, "testdata/ruleset"))
	if status, out := e.post(alice, "feedback", `{"json":null}`); status != http.StatusCreated {
		t.Errorf("alice: %d %v", status, out)
	}
	s, err := e.JS.Stream(t.Context(), e.Stream())
	if err != nil {
		t.Fatal(err)
	}
	msg, err := s.GetLastMsgForSubject(t.Context(), e.Subject("feedback"))
	if err != nil {
		t.Fatal(err)
	}
	var ev event.Event
	if err := json.Unmarshal(msg.Data, &ev); err != nil || ev.AuthType != event.AuthUser || ev.AuthID != "alice" ||
		ev.Source != "//test/topics" || ev.Subject != "topics/feedback" || !strings.Contains(string(ev.Data), `"json":null`) {
		t.Errorf("event %+v, %v: %s", ev, err, ev.Data)
	}
	big := map[string]string{}
	for i := range MaxAttributes + 1 {
		big[fmt.Sprint(i)] = "x"
	}
	many, _ := json.Marshal(map[string]any{"attributes": big})
	before := e.messages()
	for name, c := range map[string]struct {
		claims      *caller.Claims
		topic, body string
		want        int
	}{
		"a user, another topic":       {alice, "orders", `{"json":1}`, 403},
		"a guest":                     {nil, "feedback", `{"json":1}`, 403},
		"an empty message":            {service, "orders", `{}`, 400},
		"both payloads":               {service, "orders", `{"json":1,"data":"AA=="}`, 400},
		"an ordering key":             {service, "orders", `{"json":1,"orderingKey":"a"}`, 400},
		"not base64":                  {service, "orders", `{"data":"!"}`, 400},
		"an attribute that's no text": {service, "orders", `{"attributes":{"n":1}}`, 400},
		"an attribute without a name": {service, "orders", `{"attributes":{"":"x"}}`, 400},
		"a long attribute":            {service, "orders", `{"attributes":{"a":"` + strings.Repeat("x", MaxAttributeValue+1) + `"}}`, 400},
		"too many attributes":         {service, "orders", string(many), 400},
		"two messages":                {service, "orders", `{"json":1}{"json":2}`, 400},
		"a short name":                {service, "ab", `{"json":1}`, 400},
		"a wildcard":                  {service, "ord*", `{"json":1}`, 400},
		"a body over the limit":       {service, "orders", `{"json":"` + strings.Repeat("x", maxBody) + `"}`, 413},
	} {
		if status, out := e.post(c.claims, c.topic, c.body); status != c.want || out["error"] == nil {
			t.Errorf("%s: %d %v, want %d", name, status, out, c.want)
		}
	}
	if after := e.messages(); after != before {
		t.Errorf("%d messages were stored by refused requests", after-before)
	}
	// An event is larger than its message, and NATS takes it all the same.
	if status, out := e.post(service, "orders", `{"json":"`+strings.Repeat("x", maxBody-20)+`"}`); status != http.StatusCreated {
		t.Errorf("the largest message: %d %v", status, out)
	}
}

type brokenRules struct{ err error }

func (b brokenRules) Evaluate(context.Context, rules.Request) (rules.Decision, error) {
	return rules.Decision{}, b.err
}

// Without rules for topics, and without an answer from them, nothing goes in.
func TestTopicsAreClosed(t *testing.T) {
	for name, c := range map[string]struct {
		rules caller.Authorizer
		want  int
	}{
		"a ruleset without topics": {ruleset(t, "../rules/testdata/ruleset"), 403},
		"rules out of reach":       {brokenRules{fmt.Errorf("dial: %w", rules.ErrUnavailable)}, 503},
		"rules that fail":          {brokenRules{errors.New("boom")}, 500},
	} {
		e := setup(t, c.rules)
		if status, out := e.post(service, "orders", `{"json":1}`); status != c.want || e.messages() != 0 {
			t.Errorf("%s: %d %v, want %d", name, status, out, c.want)
		}
	}
}

// Messages stay for Retention, also when every subscriber has them.
func TestStreamKeepsMessages(t *testing.T) {
	c := Env{Project: "demo", Env: "dev", Replicas: 3}.StreamConfig()
	if c.Retention != jetstream.LimitsPolicy || c.MaxAge != 7*24*time.Hour || c.Replicas != 3 {
		t.Errorf("stream %+v", c)
	}
}
