package jobs

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/event/eventtest"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// cluster is one that the test moves on by hand.
type cluster struct {
	mu      sync.Mutex
	places  map[string]Place
	data    map[string]string
	runs    int   // how often it was given a run
	refuses error // what it says to a new run
	before  func()
}

func newCluster() *cluster { return &cluster{places: map[string]Place{}, data: map[string]string{}} }

func (c *cluster) List(context.Context) ([]Place, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []Place
	for _, p := range c.places {
		out = append(out, p)
	}
	return out, nil
}

func (c *cluster) Run(_ context.Context, job, id, data string) error {
	if c.before != nil {
		c.before()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.refuses != nil {
		return c.refuses
	}
	c.runs++
	if _, ok := c.places[key(job, id)]; !ok {
		c.places[key(job, id)], c.data[key(job, id)] = Place{Job: job, ID: id, State: Pending}, data
	}
	return nil
}

func (c *cluster) Cancel(_ context.Context, job, id string) error {
	c.set(job, id, func(p *Place) { p.Cancel = true })
	return nil
}

func (c *cluster) set(job, id string, change func(*Place)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if p, ok := c.places[key(job, id)]; ok {
		change(&p)
		c.places[key(job, id)] = p
	}
}

func (c *cluster) get(job, id string) (Place, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p, ok := c.places[key(job, id)]
	return p, ok
}

type env struct {
	Env
	t   *testing.T
	srv *httptest.Server
}

func setup(t *testing.T) *env {
	t.Helper()
	_, js := testenv.NATS(t)
	e := &env{Env: Env{JS: js, Project: "demo", Env: "dev"}, t: t}
	if err := e.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eventtest.CheckStream(t, js, e.Stream(), nil) })
	rs, err := rules.LoadDir("testdata/ruleset")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	(&API{Env: e.Env, Rules: rules.New(rs), Source: "//test/jobs", TrustPayloadHeader: true}).Register(mux)
	e.srv = httptest.NewServer(mux)
	t.Cleanup(e.srv.Close)
	return e
}

var (
	service = &caller.Claims{Sub: "exports", Kind: "workload"}
	analyst = &caller.Claims{Sub: "ana", Roles: []string{"analyst"}}
)

func (e *env) call(claims *caller.Claims, method, path, body string) (int, Run) {
	e.t.Helper()
	req, _ := http.NewRequest(method, e.srv.URL+"/v1/jobs/"+path, strings.NewReader(body))
	if claims != nil {
		b, _ := json.Marshal(claims)
		req.Header.Set(caller.PayloadHeader, base64.RawURLEncoding.EncodeToString(b))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	var r Run
	if resp.StatusCode < 300 {
		if err := json.Unmarshal(b, &r); err != nil {
			e.t.Fatalf("%s: %v", b, err)
		}
	}
	return resp.StatusCode, r
}

func (e *env) run(c Cluster) {
	ctx, cancel := context.WithCancel(e.t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := (&Runner{Env: e.Env, Cluster: c, Every: 20 * time.Millisecond}).Run(ctx); !errors.Is(err, context.Canceled) {
			e.t.Errorf("runner: %v", err)
		}
	}()
	e.t.Cleanup(func() { cancel(); <-done })
}

func (e *env) until(job, id string, want State) Run {
	e.t.Helper()
	var r Run
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		var status int
		if status, r = e.call(service, "GET", job+"/runs/"+id, ""); status == 200 && r.State == want {
			return r
		}
	}
	e.t.Fatalf("run %s is %+v, want %s", id, r, want)
	return r
}

// ends are the events of the ends of runs so far.
func (e *env) ends() []event.Event {
	e.t.Helper()
	s, err := e.JS.Stream(e.t.Context(), e.Stream())
	if err != nil {
		e.t.Fatal(err)
	}
	info, err := s.Info(e.t.Context())
	if err != nil {
		e.t.Fatal(err)
	}
	var out []event.Event
	for seq := uint64(1); seq <= info.State.LastSeq; seq++ {
		m, err := s.GetMsg(e.t.Context(), seq)
		if err != nil {
			e.t.Fatal(err)
		}
		var ev event.Event
		if err := json.Unmarshal(m.Data, &ev); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, ev)
	}
	return out
}

func TestRunToItsEnd(t *testing.T) {
	e, c := setup(t), newCluster()
	// Two dispatchers run beside each other.
	e.run(c)
	e.run(c)

	status, r := e.call(service, "POST", "export/runs", `{"id":"2026-12","data":{"month":12,"cost":"$(HOME)"}}`)
	if status != 201 || r.State != Pending || r.ID != "2026-12" || r.CreatedAt.IsZero() {
		t.Fatalf("start: %d %+v", status, r)
	}
	if status, again := e.call(service, "POST", "export/runs", `{"id":"2026-12"}`); status != 200 || !again.CreatedAt.Equal(r.CreatedAt) {
		t.Errorf("start again: %d %+v", status, again)
	}
	for i := 0; ; i++ {
		if _, ok := c.get("export", "2026-12"); ok {
			break
		}
		if i > 500 {
			t.Fatal("the cluster never got the run")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := c.data["export.2026-12"]; got != `{"month":12,"cost":"$(HOME)"}` {
		t.Errorf("data: %s", got)
	}
	began, ended := time.Now().UTC().Truncate(time.Second), time.Now().UTC().Truncate(time.Second).Add(3*time.Hour)
	c.set("export", "2026-12", func(p *Place) { p.State, p.StartedAt = Running, &began })
	if r := e.until("export", "2026-12", Running); r.StartedAt == nil || !r.StartedAt.Equal(began) || r.EndedAt != nil {
		t.Errorf("running: %+v", r)
	}
	if ends := e.ends(); len(ends) != 0 {
		t.Errorf("an end before the end: %v", ends)
	}
	c.set("export", "2026-12", func(p *Place) { p.State, p.EndedAt = Succeeded, &ended })
	if r := e.until("export", "2026-12", Succeeded); r.EndedAt == nil || !r.EndedAt.Equal(ended) {
		t.Errorf("succeeded: %+v", r)
	}
	time.Sleep(100 * time.Millisecond) // for the other dispatcher
	ends := e.ends()
	if len(ends) != 1 {
		t.Fatalf("%d events of one end", len(ends))
	}
	var f Finished
	if err := json.Unmarshal(ends[0].Data, &f); err != nil || f.Run != "2026-12" || f.State != Succeeded || ends[0].AuthID != "exports" {
		t.Errorf("the event says %+v, by %s: %v", f, ends[0].AuthID, err)
	}
	// Once it has ended, neither a cancel nor a start changes it.
	if status, r := e.call(service, "POST", "export/runs/2026-12/cancel", ""); status != 200 || r.State != Succeeded || r.CancelRequested {
		t.Errorf("cancel after the end: %d %+v", status, r)
	}
	if status, r := e.call(service, "POST", "export/runs", `{"id":"2026-12"}`); status != 200 || r.State != Succeeded {
		t.Errorf("start after the end: %d %+v", status, r)
	}
}

func TestCancel(t *testing.T) {
	e, c := setup(t), newCluster()
	// Before anybody has run it.
	_, r := e.call(service, "POST", "export/runs", "")
	if status, r := e.call(service, "POST", "export/runs/"+r.ID+"/cancel", ""); status != 200 || !r.CancelRequested || r.State != Pending {
		t.Fatalf("cancel: %d %+v", status, r)
	}
	e.run(c)
	e.until("export", r.ID, Canceled)
	if c.runs != 0 {
		t.Error("a canceled run was run")
	}
	// While it runs: it is canceled once the container is gone, not before.
	_, r = e.call(service, "POST", "export/runs", "{}")
	for i := 0; i < 500; i++ {
		if _, ok := c.get("export", r.ID); ok {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	c.set("export", r.ID, func(p *Place) { p.State = Running })
	e.until("export", r.ID, Running)
	e.call(service, "POST", "export/runs/"+r.ID+"/cancel", "")
	for i := 0; ; i++ {
		if p, _ := c.get("export", r.ID); p.Cancel {
			break
		}
		if i > 500 {
			t.Fatal("the cluster wasn't told")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if r := e.until("export", r.ID, Running); !r.CancelRequested {
		t.Errorf("on its way out: %+v", r)
	}
	c.set("export", r.ID, func(p *Place) { p.State = Canceled })
	e.until("export", r.ID, Canceled)
	if ends := e.ends(); len(ends) != 2 {
		t.Errorf("%d events of two ends", len(ends))
	}
}

// A run that is canceled, and written down as such, by one dispatcher while
// another one is just giving it to the cluster doesn't go on there.
func TestCancelWhileAnotherStartsIt(t *testing.T) {
	e, c := setup(t), newCluster()
	ctx := t.Context()
	if _, _, err := e.Start(ctx, "export", "a", nil, event.Origin{Source: "//test", AuthType: event.AuthSystem}); err != nil {
		t.Fatal(err)
	}
	kv, err := e.kv(ctx)
	if err != nil {
		t.Fatal(err)
	}
	was, err := read(ctx, kv, "export.a")
	if err != nil {
		t.Fatal(err)
	}
	rn := &Runner{Env: e.Env, Cluster: c}
	c.before = func() {
		c.before = nil
		if _, err := e.Cancel(ctx, "export", "a"); err != nil {
			t.Error(err)
		}
		now, err := read(ctx, kv, "export.a")
		if err != nil {
			t.Error(err)
		}
		if _, err := rn.step(ctx, kv, now, nil); err != nil {
			t.Error(err)
		}
	}
	if _, err := rn.step(ctx, kv, was, nil); err != nil {
		t.Fatal(err)
	}
	if p, ok := c.get("export", "a"); !ok || !p.Cancel {
		t.Errorf("the cluster goes on with it: %+v", p)
	}
}

func TestClusterTrouble(t *testing.T) {
	e, c := setup(t), newCluster()
	c.refuses = errors.New("no connection")
	e.run(c)
	e.call(service, "POST", "export/runs", `{"id":"a"}`)
	time.Sleep(100 * time.Millisecond)
	if _, r := e.call(service, "GET", "export/runs/a", ""); r.State != Pending {
		t.Errorf("without a cluster: %+v", r)
	}
	c.mu.Lock()
	c.refuses = nil
	c.mu.Unlock()
	for i := 0; i < 500; i++ {
		if _, ok := c.get("export", "a"); ok {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	c.set("export", "a", func(p *Place) { p.State = Running })
	e.until("export", "a", Running)
	// Somebody deletes it by hand.
	c.mu.Lock()
	c.places = map[string]Place{}
	c.mu.Unlock()
	if r := e.until("export", "a", Failed); r.Reason != "it was removed from the cluster" {
		t.Errorf("removed: %+v", r)
	}
}

func TestWhoMayDoWhat(t *testing.T) {
	e := setup(t)
	e.call(service, "POST", "export/runs", `{"id":"a"}`)
	for _, c := range []struct {
		who                *caller.Claims
		method, path, body string
		want               int
	}{
		{analyst, "POST", "export/runs", "", 201},
		{analyst, "GET", "export/runs/a", "", 200},
		{analyst, "POST", "export/runs/a/cancel", "", 403},
		{analyst, "POST", "import/runs", "", 403},
		{analyst, "GET", "import/runs/a", "", 403},
		{&caller.Claims{Sub: "bo"}, "POST", "export/runs", "", 403},
		{nil, "GET", "export/runs/a", "", 403},
		{service, "GET", "export/runs/b", "", 404},
		{service, "POST", "export/runs/b/cancel", "", 404},
		{service, "POST", "Export/runs", "", 400},
		{service, "POST", "export/runs", `{"id":"a/b"}`, 400},
		{service, "POST", "export/runs", `{"Data":1,"timeout":"1h"}`, 400},
		{service, "POST", "export/runs", `{} {}`, 400},
		{service, "POST", "export/runs", `{"data":"` + strings.Repeat("x", MaxData) + `"}`, 400},
		{service, "POST", "export/runs", `{"data":"` + strings.Repeat("x", 5*MaxData) + `"}`, 413},
	} {
		if got, _ := e.call(c.who, c.method, c.path, c.body); got != c.want {
			t.Errorf("%s %s %.40s: %d, want %d", c.method, c.path, c.body, got, c.want)
		}
	}
}

func TestRunsAreForgotten(t *testing.T) {
	e := setup(t)
	kv, err := e.kv(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	st, err := kv.Status(t.Context())
	if err != nil || st.TTL() != Retention {
		t.Errorf("runs are kept for %v (%v)", st.TTL(), err)
	}
}
