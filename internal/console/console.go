// Package console is the Flyerbase console: a web page for people that shows
// one project env at a glance. It leads with swarms of agents (who is in
// them, what they are working on, what they have spent and what they are
// doing right now) and shows the health of every Flyerbase service beside
// them. See docs/console.md.
//
// Everything it shows is read, not stored: swarm manifests from the same
// files the model gateway loads, sessions from the agents stream, the board
// from the commit log, budgets from the gateway's key-value bucket, and
// service health from the Kubernetes API. The console writes nothing.
package console

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/agent"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/modelgw"
	"github.com/ns-consult/flyerbase/internal/siteauth"
	"github.com/ns-consult/flyerbase/internal/subject"
)

//go:embed ui
var ui embed.FS

// Server serves the console page and the JSON it reads.
type Server struct {
	Project, Env, Database string
	// Shards is the commit log's shard count (chart data.shards).
	Shards int
	// Namespace is the env's namespace, where its services and Functions run.
	Namespace string
	Swarms    []*v1alpha1.Swarm
	JS        jetstream.JetStream
	// Budget is the model gateway's budget bucket; nil hides spend.
	Budget modelgw.BudgetStore
	// Kube lists Deployments and Functions; nil hides service health.
	Kube dynamic.Interface
	// Stopping, when closed, ends the live feeds, which would go on for as
	// long as a page is open. Nil never does.
	Stopping <-chan struct{}
	// History is how many of the latest agent events a swarm page reads to
	// build its session list. Zero means 2000.
	History int
	// Launch lets people start and stop swarm runs from the page
	// (ADR-0015). The run controller (Runs) must be running too.
	Launch bool
	// BoardLog is the commit log the console posts hand-added tasks to;
	// nil turns adding tasks off. The run controller's log.
	BoardLog *commitlog.Sharded
	// Site is sign-in for a console on the internet (docs/console.md, "On
	// the internet"). With it, only a signed-in owner may change things and
	// everyone else gets a stripped, read-only view (access.go). Nil means
	// the console is only reachable inside the cluster.
	Site *siteauth.Site
	// Desk is flyerbase-desk's URL; the console serves its public paths
	// under /desk/ (desk.go). Nil serves none.
	Desk *url.URL
	// Visits is the counter of a public website's visitors: the console
	// passes its page views on and shows owners the numbers (visits.go).
	// Nil counts and shows none.
	Visits *Visits
	// Now is the clock (nil: time.Now).
	Now func() time.Time
}

var (
	deploymentsGVR = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	functionsGVR   = schema.GroupVersionResource{Group: "flyerbase.dev", Version: "v1alpha1", Resource: "functions"}
)

// Handler is the console's HTTP API and page.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	page, _ := fs.Sub(ui, "ui")
	mux.Handle("GET /", http.FileServerFS(page))
	mux.HandleFunc("GET /api/overview", s.overview)
	mux.HandleFunc("GET /api/swarms/{name}", s.swarm)
	mux.HandleFunc("GET /api/swarms/{name}/live", s.live)
	mux.HandleFunc("POST /api/swarms/{name}/runs", s.launch)
	mux.HandleFunc("POST /api/runs/{run}/stop", s.stopRun)
	mux.HandleFunc("POST /api/swarms/{name}/tasks", s.addTask)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	if s.Visits != nil {
		mux.Handle("POST /count", s.countHandler())
		mux.HandleFunc("GET /api/admin/visits", s.adminOnly(s.visits))
	}
	if s.Site != nil {
		s.Site.Handle(mux)
	}
	if s.Desk == nil {
		return securityHeaders(ownPages(mux))
	}
	// Outside the console's headers: the desk's pages set their own.
	all := http.NewServeMux()
	all.Handle("/desk/", s.deskHandler(s.Desk))
	all.Handle("/", securityHeaders(ownPages(mux)))
	return all
}

// ownPages keeps the pages of other sites and other subdomains away from
// /api/, reads too: a browser sends the owner's session cookie along from a
// subdomain, and a live feed costs a NATS consumer.
func ownPages(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") && !siteauth.SameOrigin(r) {
			http.Error(w, "cross-origin request refused", http.StatusForbidden)
			return
		}
		h.ServeHTTP(w, r)
	})
}

func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self'; script-src 'self'; connect-src 'self'; img-src 'self' data:; frame-ancestors 'none'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		h.ServeHTTP(w, r)
	})
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Server) findSwarm(name string) *v1alpha1.Swarm {
	for _, sw := range s.Swarms {
		if sw.Metadata.Name == name {
			return sw
		}
	}
	return nil
}

// Overview is the console's front page.
type Overview struct {
	Project string `json:"project"`
	Env     string `json:"env"`
	// Launch says whether this viewer may start and stop runs here.
	Launch bool `json:"launch"`
	// AddTasks says whether this viewer may add tasks to a board by hand.
	AddTasks bool `json:"addTasks,omitempty"`
	// Desk says the shared problems desk answers under desk/, for the page
	// to list its problems beside the swarms.
	Desk bool `json:"desk,omitempty"`
	// Visits says this viewer may see the website's visitor numbers, on the
	// admin page.
	Visits bool `json:"visits,omitempty"`
	// Viewer is who is looking and whether they may change things.
	Viewer    Viewer         `json:"viewer"`
	Namespace string         `json:"namespace"`
	Services  []Service      `json:"services"`
	Swarms    []SwarmSummary `json:"swarms"`
	// Errors are the parts that could not be read, such as the Kubernetes
	// API refusing a list. The rest of the page still shows.
	Errors []string `json:"errors,omitempty"`
}

// Service is one Deployment or Function of the env.
type Service struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	// State is ready, progressing, idle (a Function scaled to zero is
	// ready but has no pods) or down.
	State   string `json:"state"`
	Ready   int64  `json:"ready"`
	Desired int64  `json:"desired"`
	Detail  string `json:"detail,omitempty"`
	URL     string `json:"url,omitempty"`
}

// Budget is a swarm's shared token count for the current window.
type Budget struct {
	Used     int       `json:"used"`
	Limit    int       `json:"limit"`
	Window   string    `json:"window"`
	ResetsAt time.Time `json:"resetsAt"`
}

// SwarmSummary is one swarm on the front page.
type SwarmSummary struct {
	Name    string   `json:"name"`
	Members []string `json:"members"`
	Budget  *Budget  `json:"budget,omitempty"`
	MaxHops int      `json:"maxHops,omitempty"`
	// Ready is how many members' Functions are ready.
	Ready int            `json:"ready"`
	Board map[string]int `json:"board"`
	// Running counts the swarm's runs that have not finished.
	Running int `json:"running"`
}

func (s *Server) overview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	v := s.viewer(r)
	o := Overview{Project: s.Project, Env: s.Env, Launch: s.Launch && v.CanWrite, AddTasks: s.Launch && s.BoardLog != nil && v.CanWrite,
		Desk: s.Desk != nil, Visits: s.Visits != nil && v.CanWrite, Viewer: v, Namespace: s.Namespace, Services: []Service{}, Swarms: []SwarmSummary{}}
	svcs, err := s.services(ctx)
	if err != nil {
		o.Errors = append(o.Errors, err.Error())
	}
	o.Services = append(o.Services, svcs...)
	byName := map[string]Service{}
	for _, sv := range svcs {
		if sv.Kind == "Function" {
			byName[sv.Name] = sv
		}
	}
	runs, err := s.runs(r, "")
	if err != nil {
		o.Errors = append(o.Errors, err.Error())
	}
	for _, sw := range s.Swarms {
		sum := SwarmSummary{Name: sw.Metadata.Name, MaxHops: sw.Spec.MaxHops, Board: map[string]int{}}
		for _, m := range sw.Spec.Members {
			sum.Members = append(sum.Members, m.Agent)
			if f, ok := byName[m.Agent]; ok && f.State != "down" && f.State != "progressing" {
				sum.Ready++
			}
		}
		b, err := s.budget(ctx, sw)
		if err != nil {
			o.Errors = append(o.Errors, err.Error())
		}
		sum.Budget = b
		tasks, err := s.board(ctx, sw)
		if err != nil {
			o.Errors = append(o.Errors, err.Error())
		}
		for _, t := range tasks {
			sum.Board[t.Status]++
		}
		for _, run := range runs {
			if run.Spec.Swarm == sw.Metadata.Name && !v1alpha1.RunFinal(run.Status.Phase) {
				sum.Running++
			}
		}
		o.Swarms = append(o.Swarms, sum)
	}
	if s.public(r) {
		o = publicOverview(o)
	}
	writeJSON(w, o)
}

// services lists the env's Deployments that are part of Flyerbase and its
// Functions (agents run as Functions).
func (s *Server) services(ctx context.Context) ([]Service, error) {
	if s.Kube == nil {
		return nil, nil
	}
	var out []Service
	var errs []error
	deps, err := s.Kube.Resource(deploymentsGVR).Namespace(s.Namespace).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/part-of=flyerbase"})
	if err != nil {
		errs = append(errs, fmt.Errorf("list deployments: %w", err))
	} else {
		for _, d := range deps.Items {
			out = append(out, deploymentService(d))
		}
	}
	fns, err := s.Kube.Resource(functionsGVR).Namespace(s.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		errs = append(errs, fmt.Errorf("list functions: %w", err))
	} else {
		for _, f := range fns.Items {
			out = append(out, functionService(f))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].Name < out[j].Name
	})
	return out, errors.Join(errs...)
}

func deploymentService(d unstructured.Unstructured) Service {
	desired, found, _ := unstructured.NestedInt64(d.Object, "spec", "replicas")
	if !found {
		desired = 1
	}
	ready, _, _ := unstructured.NestedInt64(d.Object, "status", "readyReplicas")
	sv := Service{Name: d.GetName(), Kind: "Deployment", Ready: ready, Desired: desired}
	switch {
	case desired == 0:
		sv.State, sv.Detail = "idle", "scaled to zero"
	case ready >= desired:
		sv.State = "ready"
	case ready > 0:
		sv.State, sv.Detail = "progressing", fmt.Sprintf("%d of %d replicas ready", ready, desired)
	default:
		sv.State = "down"
		sv.Detail = conditionMessage(d, "Available")
		if sv.Detail == "" {
			sv.Detail = "no replica is ready"
		}
	}
	return sv
}

func functionService(f unstructured.Unstructured) Service {
	sv := Service{Name: f.GetName(), Kind: "Function", Desired: 1}
	sv.URL, _, _ = unstructured.NestedString(f.Object, "status", "url")
	st, reason, msg := condition(f, "Ready")
	switch st {
	case "True":
		sv.State, sv.Ready = "ready", 1
	case "False":
		sv.State, sv.Detail = "down", strings.TrimSpace(reason+": "+msg)
	default:
		sv.State, sv.Detail = "progressing", msg
	}
	sv.Detail = strings.Trim(sv.Detail, ": ")
	return sv
}

func condition(u unstructured.Unstructured, typ string) (status, reason, message string) {
	conds, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, c := range conds {
		m, _ := c.(map[string]any)
		if m["type"] == typ {
			status, _ = m["status"].(string)
			reason, _ = m["reason"].(string)
			message, _ = m["message"].(string)
			return
		}
	}
	return "", "", ""
}

func conditionMessage(u unstructured.Unstructured, typ string) string {
	_, _, m := condition(u, typ)
	return m
}

func (s *Server) budget(ctx context.Context, sw *v1alpha1.Swarm) (*Budget, error) {
	if s.Budget == nil || sw.Spec.Budget.Tokens <= 0 {
		return nil, nil
	}
	now := s.now()
	w := sw.BudgetWindow()
	used, err := s.Budget.Used(ctx, modelgw.SwarmKey(sw, now))
	if err != nil {
		return nil, fmt.Errorf("swarm %s budget: %w", sw.Metadata.Name, err)
	}
	window := sw.Spec.Budget.Window
	if window == "" {
		window = strings.TrimSuffix(strings.TrimSuffix(w.String(), "0s"), "0m")
	}
	return &Budget{Used: used, Limit: sw.Spec.Budget.Tokens, Window: window, ResetsAt: now.Truncate(w).Add(w).UTC()}, nil
}

// Task is one document on a swarm's board.
type Task struct {
	ID       string         `json:"id"`
	Topic    string         `json:"topic,omitempty"`
	Role     string         `json:"role,omitempty"`
	Status   string         `json:"status"`
	Author   string         `json:"author,omitempty"`
	PostedAt string         `json:"postedAt,omitempty"`
	Claim    map[string]any `json:"claim,omitempty"`
	Data     any            `json:"data,omitempty"`
	Result   any            `json:"result,omitempty"`
	Updated  time.Time      `json:"updated"`
	// Correlation is the causal chain of the task's latest write: a
	// swarm run's tasks carry the run's (ADR-0015).
	Correlation string `json:"correlation,omitempty"`
	// A lead's plan: the goal a task belongs to, the tasks it waits for
	// and its brief; on a goal, how many times the lead planned.
	Parent    string         `json:"parent,omitempty"`
	DependsOn []string       `json:"dependsOn,omitempty"`
	Brief     map[string]any `json:"brief,omitempty"`
	Rounds    int            `json:"rounds,omitempty"`
	// Stalls is the goal's run of setbacks; Stalled means its open tasks
	// are paused until the lead replans.
	Stalls  int  `json:"stalls,omitempty"`
	Stalled bool `json:"stalled,omitempty"`
	// Verification is the verifier's verdict; Findings its reason.
	Verification map[string]any `json:"verification,omitempty"`
	Findings     string         `json:"findings,omitempty"`
	// Attempts is how many earlier tries the task has had: rejected, or
	// whose claim lapsed.
	Attempts int `json:"attempts,omitempty"`
	// Rejected is how many of them the verifier sent back; the others'
	// claims lapsed. LastTry says which ended the latest one.
	Rejected int    `json:"rejected,omitempty"`
	LastTry  string `json:"lastTry,omitempty"`
	// Release is why a worker handed the task back.
	Release map[string]any `json:"release,omitempty"`
	// Tokens is what the latest attempt spent on model calls, recorded
	// when it was completed or released; AttemptTokens what each earlier
	// attempt spent (issue #351).
	Tokens        int   `json:"tokens,omitempty"`
	AttemptTokens []int `json:"attemptTokens,omitempty"`
}

// board reads the latest version of every document in the swarm's board
// collection from the commit log, across every shard.
func (s *Server) board(ctx context.Context, sw *v1alpha1.Swarm) ([]Task, error) {
	if s.JS == nil {
		return nil, nil
	}
	shards, err := subject.Scope{Project: s.Project, Env: s.Env, Database: s.Database}.Shards(max(s.Shards, 1))
	if err != nil {
		return nil, err
	}
	tasks := []Task{}
	for _, sh := range shards {
		filter, err := sh.DocumentPattern(sw.Spec.Board.Collection + "/{id}")
		if err != nil {
			return nil, err
		}
		msgs, err := drain(ctx, s.JS, sh.Stream(), jetstream.OrderedConsumerConfig{
			FilterSubjects: []string{filter}, DeliverPolicy: jetstream.DeliverLastPerSubjectPolicy,
		}, 0)
		if err != nil {
			return nil, fmt.Errorf("swarm %s board: %w", sw.Metadata.Name, err)
		}
		for _, m := range msgs {
			if t, ok := boardTask(m.Data()); ok {
				tasks = append(tasks, t)
			}
		}
	}
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].Updated.After(tasks[j].Updated) })
	return tasks, nil
}

// boardTask decodes a document event into a task; deleted documents and
// anything that is not a document event are left out.
func boardTask(raw []byte) (Task, bool) {
	var ev event.Event
	if json.Unmarshal(raw, &ev) != nil || ev.Type == event.DocumentDeleted {
		return Task{}, false
	}
	var d event.DocumentData
	if json.Unmarshal(ev.Data, &d) != nil || d.New == nil {
		return Task{}, false
	}
	id := ev.Subject
	if i := strings.LastIndex(id, "/"); i >= 0 {
		id = id[i+1:]
	}
	t := Task{ID: id, Updated: ev.Time, Data: d.New["data"], Result: d.New["result"], Correlation: ev.CorrelationID}
	t.Topic, _ = d.New["topic"].(string)
	t.Role, _ = d.New["role"].(string)
	t.Status, _ = d.New["status"].(string)
	t.Author, _ = d.New["author"].(string)
	t.PostedAt, _ = d.New["postedAt"].(string)
	t.Claim, _ = d.New["claim"].(map[string]any)
	t.Parent, _ = d.New["parent"].(string)
	t.Brief, _ = d.New["brief"].(map[string]any)
	if r, ok := d.New["rounds"].(float64); ok {
		t.Rounds = int(r)
	}
	if r, ok := d.New["stalls"].(float64); ok {
		t.Stalls = int(r)
	}
	t.Stalled, _ = d.New["stalled"].(bool)
	if l, ok := d.New["dependsOn"].([]any); ok {
		for _, x := range l {
			if s, ok := x.(string); ok {
				t.DependsOn = append(t.DependsOn, s)
			}
		}
	}
	t.Verification, _ = d.New["verification"].(map[string]any)
	t.Findings, _ = t.Verification["findings"].(string)
	t.Release, _ = d.New["release"].(map[string]any)
	if n, ok := d.New["tokens"].(float64); ok {
		t.Tokens = int(n)
	}
	if l, ok := d.New["attempts"].([]any); ok {
		t.Attempts = len(l)
		for _, a := range l {
			m, _ := a.(map[string]any)
			n, _ := m["tokens"].(float64)
			if m["lapsed"] != nil {
				t.LastTry = "lapsed"
			} else {
				t.LastTry = agent.BoardRejected
				t.Rejected++
			}
			t.AttemptTokens = append(t.AttemptTokens, int(n))
		}
	}
	if t.Status == "" {
		t.Status = "note" // a post without a role is shared state, not a task
	}
	return t, true
}

// drain reads a consumer until it has nothing pending, keeping at most the
// last keep messages (0: all).
func drain(ctx context.Context, js jetstream.JetStream, stream string, cfg jetstream.OrderedConsumerConfig, keep int) ([]jetstream.Msg, error) {
	cons, err := js.OrderedConsumer(ctx, stream, cfg)
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	info, err := cons.Info(ctx)
	if err != nil {
		return nil, err
	}
	pending := info.NumPending
	var out []jetstream.Msg
	for pending > 0 {
		batch, err := cons.Fetch(500, jetstream.FetchMaxWait(time.Second))
		if err != nil {
			return nil, err
		}
		n := 0
		for m := range batch.Messages() {
			n++
			out = append(out, m)
			if md, err := m.Metadata(); err == nil {
				pending = md.NumPending
			}
		}
		if err := batch.Error(); err != nil && !errors.Is(err, jetstream.ErrNoMessages) {
			return nil, err
		}
		if n == 0 {
			break
		}
		if keep > 0 && len(out) > keep {
			out = out[len(out)-keep:]
		}
	}
	return out, nil
}

// SwarmDetail is one swarm's page.
type SwarmDetail struct {
	Name     string             `json:"name"`
	Spec     v1alpha1.SwarmSpec `json:"spec"`
	Budget   *Budget            `json:"budget,omitempty"`
	Members  []Member           `json:"members"`
	Board    []Task             `json:"board"`
	Sessions []Session          `json:"sessions"`
	Runs     []RunView          `json:"runs"`
	Errors   []string           `json:"errors,omitempty"`
}

// Member is one agent of a swarm.
type Member struct {
	Agent    string   `json:"agent"`
	Roles    []string `json:"roles,omitempty"`
	Function *Service `json:"function,omitempty"`
	Active   int      `json:"active"`
	Done     int      `json:"done"`
	Failed   int      `json:"failed"`
	Tokens   int      `json:"tokens"`
	LastSeen string   `json:"lastSeen,omitempty"`
}

// Session is one agent session, built from its events.
type Session struct {
	ID      string    `json:"id"`
	Agent   string    `json:"agent"`
	Started time.Time `json:"started"`
	Updated time.Time `json:"updated"`
	Turns   int       `json:"turns"`
	Tokens  int       `json:"tokens"`
	Tools   int       `json:"tools"`
	// Outcome is empty while the session runs.
	Outcome string `json:"outcome,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Shadow  bool   `json:"shadow,omitempty"`
	// Correlation is the causal chain the session ran in.
	Correlation string `json:"correlation,omitempty"`
}

func (s *Server) swarm(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sw := s.findSwarm(r.PathValue("name"))
	if sw == nil {
		http.Error(w, "no such swarm", http.StatusNotFound)
		return
	}
	d := SwarmDetail{Name: sw.Metadata.Name, Spec: sw.Spec, Members: []Member{}, Board: []Task{}, Sessions: []Session{}, Runs: []RunView{}}
	add := func(err error) {
		if err != nil {
			d.Errors = append(d.Errors, err.Error())
		}
	}
	b, err := s.budget(ctx, sw)
	add(err)
	d.Budget = b
	tasks, err := s.board(ctx, sw)
	add(err)
	if tasks != nil {
		d.Board = tasks
	}
	sessions, err := s.sessions(ctx, sw)
	add(err)
	if sessions != nil {
		d.Sessions = sessions
	}
	runs, err := s.runs(r, sw.Metadata.Name)
	add(err)
	if runs != nil {
		d.Runs = runs
	}
	svcs, err := s.services(ctx)
	add(err)
	for _, m := range sw.Spec.Members {
		mb := Member{Agent: m.Agent, Roles: m.Roles}
		for i := range svcs {
			if svcs[i].Kind == "Function" && svcs[i].Name == m.Agent {
				mb.Function = &svcs[i]
			}
		}
		var last time.Time
		for _, se := range d.Sessions {
			if se.Agent != m.Agent {
				continue
			}
			switch se.Outcome {
			case "":
				mb.Active++
			case agent.Done:
				mb.Done++
			default:
				mb.Failed++
			}
			mb.Tokens += se.Tokens
			if se.Updated.After(last) {
				last = se.Updated
			}
		}
		if !last.IsZero() {
			mb.LastSeen = last.UTC().Format(time.RFC3339)
		}
		d.Members = append(d.Members, mb)
	}
	if s.public(r) {
		d = publicSwarm(d, sw)
	}
	writeJSON(w, d)
}

func (s *Server) memberFilters(sw *v1alpha1.Swarm) []string {
	var f []string
	for _, m := range sw.Spec.Members {
		f = append(f, subject.AgentPrefix(s.Project, s.Env, m.Agent)+".session.>")
	}
	return f
}

// sessions rebuilds the members' recent sessions from the agents stream.
func (s *Server) sessions(ctx context.Context, sw *v1alpha1.Swarm) ([]Session, error) {
	if s.JS == nil {
		return nil, nil
	}
	keep := s.History
	if keep <= 0 {
		keep = 2000
	}
	stream := subject.EnvStream(s.Project, s.Env, "AGENTS")
	cfg := jetstream.OrderedConsumerConfig{FilterSubjects: s.memberFilters(sw), DeliverPolicy: jetstream.DeliverAllPolicy}
	// Start near the end of the stream: a swarm page wants what is
	// happening, not the whole history.
	if st, err := s.JS.Stream(ctx, stream); err == nil {
		if last := st.CachedInfo().State.LastSeq; last > uint64(keep)*4 {
			cfg.DeliverPolicy, cfg.OptStartSeq = jetstream.DeliverByStartSequencePolicy, last-uint64(keep)*4
		}
	}
	msgs, err := drain(ctx, s.JS, stream, cfg, keep)
	if err != nil {
		return nil, fmt.Errorf("swarm %s sessions: %w", sw.Metadata.Name, err)
	}
	byID := map[string]*Session{}
	for _, m := range msgs {
		s.applyAgentEvent(byID, m.Subject(), m.Data())
	}
	out := make([]Session, 0, len(byID))
	for _, se := range byID {
		if se.Outcome != agent.Ignored {
			out = append(out, *se)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Updated.After(out[j].Updated) })
	return out, nil
}

// applyAgentEvent folds one agents-stream event into the session it belongs
// to.
func (s *Server) applyAgentEvent(byID map[string]*Session, subj string, raw []byte) {
	agentName, session, ok := s.parseSessionSubject(subj)
	if !ok {
		return
	}
	var ev event.Event
	if json.Unmarshal(raw, &ev) != nil {
		return
	}
	key := agentName + "/" + session
	se := byID[key]
	if se == nil {
		se = &Session{ID: session, Agent: agentName, Started: ev.Time, Correlation: ev.CorrelationID}
		byID[key] = se
	}
	if ev.Time.After(se.Updated) {
		se.Updated = ev.Time
	}
	switch ev.Type {
	case event.AgentStep, event.AgentShadowStep:
		var st agent.Step
		if json.Unmarshal(ev.Data, &st) == nil {
			se.Turns = max(se.Turns, st.Turn)
			se.Tokens += st.Usage.Total()
		}
		se.Shadow = se.Shadow || ev.Type == event.AgentShadowStep
	case event.ToolCalled:
		se.Tools++
	case event.AgentSessionEnded:
		var e agent.Ended
		if json.Unmarshal(ev.Data, &e) == nil {
			se.Outcome, se.Reason, se.Shadow = e.Outcome, e.Reason, se.Shadow || e.Shadow
			if e.Turns > 0 {
				se.Turns = e.Turns
			}
			if e.Tokens > 0 {
				se.Tokens = e.Tokens
			}
		}
	}
}

// parseSessionSubject splits fb.{p}.{e}.agent.{agent}.session.{id}.
func (s *Server) parseSessionSubject(subj string) (agentName, session string, ok bool) {
	t := strings.Split(subj, ".")
	if len(t) != 7 || t[0] != subject.Root || t[1] != s.Project || t[2] != s.Env || t[3] != "agent" || t[5] != "session" {
		return "", "", false
	}
	a, err1 := subject.Unescape(t[4])
	id, err2 := subject.Unescape(t[6])
	if err1 != nil || err2 != nil {
		return "", "", false
	}
	return a, id, true
}

// Activity is one line of a swarm's live feed.
type Activity struct {
	Time    time.Time `json:"time"`
	Kind    string    `json:"kind"`
	Agent   string    `json:"agent,omitempty"`
	Session string    `json:"session,omitempty"`
	Text    string    `json:"text"`
	Task    *Task     `json:"task,omitempty"`
}

// live streams a swarm's activity as server-sent events: member sessions'
// steps, tool calls and ends, and every board change, as they happen.
func (s *Server) live(w http.ResponseWriter, r *http.Request) {
	sw := s.findSwarm(r.PathValue("name"))
	if sw == nil {
		http.Error(w, "no such swarm", http.StatusNotFound)
		return
	}
	fl, ok := w.(http.Flusher)
	if !ok || s.JS == nil {
		http.Error(w, "live feed unavailable", http.StatusServiceUnavailable)
		return
	}
	public := s.public(r)
	if public {
		if publicLive.Add(1) > maxPublicLive {
			publicLive.Add(-1)
			http.Error(w, "too many people watching right now, try again soon", http.StatusServiceUnavailable)
			return
		}
		defer publicLive.Add(-1)
	}
	agents := members(sw)
	ctx := r.Context()
	out := make(chan Activity, 64)
	var cancels []func()
	defer func() {
		for _, c := range cancels {
			c()
		}
	}()
	watch := func(stream string, filters []string, decode func(jetstream.Msg) (Activity, bool)) error {
		cons, err := s.JS.OrderedConsumer(ctx, stream, jetstream.OrderedConsumerConfig{FilterSubjects: filters, DeliverPolicy: jetstream.DeliverNewPolicy})
		if err != nil {
			return err
		}
		cc, err := cons.Consume(func(m jetstream.Msg) {
			if a, ok := decode(m); ok {
				select {
				case out <- a:
				case <-ctx.Done():
				}
			}
		})
		if err != nil {
			return err
		}
		cancels = append(cancels, cc.Stop)
		return nil
	}
	if err := watch(subject.EnvStream(s.Project, s.Env, "AGENTS"), s.memberFilters(sw), s.agentActivity); err != nil && !errors.Is(err, jetstream.ErrStreamNotFound) {
		if public {
			http.Error(w, "live feed unavailable", http.StatusBadGateway)
			return
		}
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	shards, _ := subject.Scope{Project: s.Project, Env: s.Env, Database: s.Database}.Shards(max(s.Shards, 1))
	for _, sh := range shards {
		f, err := sh.DocumentPattern(sw.Spec.Board.Collection + "/{id}")
		if err != nil {
			continue
		}
		if err := watch(sh.Stream(), []string{f}, boardActivity); err != nil && !errors.Is(err, jetstream.ErrStreamNotFound) {
			slog.Warn("console: board feed", "swarm", sw.Metadata.Name, "err", err)
		}
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = fmt.Fprint(w, ": live\n\n")
	fl.Flush()
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.Stopping:
			return // the browser connects again
		case <-ping.C:
			_, _ = fmt.Fprint(w, ": ping\n\n")
			fl.Flush()
		case a := <-out:
			if public {
				a = publicActivity(a, agents)
			}
			raw, _ := json.Marshal(a)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
			fl.Flush()
		}
	}
}

func (s *Server) agentActivity(m jetstream.Msg) (Activity, bool) {
	a, session, ok := s.parseSessionSubject(m.Subject())
	if !ok {
		return Activity{}, false
	}
	var ev event.Event
	if json.Unmarshal(m.Data(), &ev) != nil {
		return Activity{}, false
	}
	act := Activity{Time: ev.Time, Agent: a, Session: session}
	switch ev.Type {
	case event.AgentStep, event.AgentShadowStep:
		var st agent.Step
		_ = json.Unmarshal(ev.Data, &st)
		act.Kind = "step"
		act.Text = fmt.Sprintf("turn %d on %s, %d tokens (%s)", st.Turn, st.Model, st.Usage.Total(), st.StopReason)
	case event.ToolCalled:
		var c struct {
			Tool string `json:"tool"`
		}
		_ = json.Unmarshal(ev.Data, &c)
		act.Kind, act.Text = "tool", "called "+cmpOr(c.Tool, "a tool")
	case event.ToolReturned:
		return Activity{}, false // the call line is enough for people
	case event.AgentSessionEnded:
		var e agent.Ended
		_ = json.Unmarshal(ev.Data, &e)
		act.Kind = "ended"
		act.Text = fmt.Sprintf("session %s after %d turns, %d tokens", e.Outcome, e.Turns, e.Tokens)
		if e.Reason != "" {
			act.Text += ": " + e.Reason
		}
	default:
		act.Kind, act.Text = "event", strings.TrimPrefix(ev.Type, event.TypePrefix)
	}
	return act, true
}

func boardActivity(m jetstream.Msg) (Activity, bool) {
	var ev event.Event
	if json.Unmarshal(m.Data(), &ev) != nil {
		return Activity{}, false
	}
	t, ok := boardTask(m.Data())
	if !ok {
		return Activity{Time: ev.Time, Kind: "board", Text: "removed " + ev.Subject}, true
	}
	text := fmt.Sprintf("%s %q is %s", cmpOr(t.Role, "note"), cmpOr(t.Topic, t.ID), t.Status)
	act := Activity{Time: ev.Time, Kind: "board", Text: text, Task: &t, Agent: t.Author}
	if c := t.Claim; c != nil && t.Status == agent.BoardClaimed {
		act.Agent, _ = c["agent"].(string)
	}
	return act, true
}

func cmpOr(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}
