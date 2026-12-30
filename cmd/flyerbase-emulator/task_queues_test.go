package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/dispatch"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	"github.com/ns-consult/flyerbase/internal/tasks"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

const tqEnvFlag = "FLYERBASE_TEST_TASK_QUEUES_MAIN"

func init() {
	if os.Getenv(tqEnvFlag) != "" {
		main()
		os.Exit(0)
	}
}

func tqRand(prefix string) string {
	return prefix + strconv.Itoa(1000+rand.IntN(900000))
}

func tqToken(t *testing.T, claims map[string]any) string {
	t.Helper()
	b, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// tqRulesDir is a ruleset with four kinds of queues: allowedQueue is for users
// with the role worker, allowedQueue-public for guests, allowedQueue-gated for
// users whose own document notes/{uid} says {"open": true}, and all others are
// for workloads and agents only.
func tqRulesDir(t *testing.T, allowedQueue string) string {
	t.Helper()
	dir := t.TempDir()
	schema := `entity User = {
  roles: Set<String>,
  emailVerified: Bool,
  uid?: Note,
};
entity Guest;
entity Agent = {
  roles: Set<String>,
};
entity Workload = {
  roles: Set<String>,
};
entity Collection;
entity Note in [Collection] = {
  text?: String,
  open?: Bool,
};
entity TaskQueue;

type RequestContext = {
  now: datetime,
  updateMask?: Set<String>,
  limit?: Long,
};

action get, list, create, update, delete appliesTo {
  principal: [User, Agent, Workload, Guest],
  resource: [Note],
  context: RequestContext,
};

action enqueue appliesTo {
  principal: [User, Agent, Workload, Guest],
  resource: [TaskQueue],
  context: RequestContext,
};
`
	policy := fmt.Sprintf(`permit (principal is Workload, action == Action::"enqueue", resource);
permit (principal is Agent, action == Action::"enqueue", resource);
permit (principal is User, action == Action::"enqueue", resource == TaskQueue::%q)
when { principal.roles.contains("worker") };
permit (principal is Guest, action == Action::"enqueue", resource == TaskQueue::%q);
permit (principal is User, action == Action::"enqueue", resource == TaskQueue::%q)
when { principal has uid && principal.uid has open && principal.uid.open };
permit (principal is User, action in [Action::"get", Action::"create", Action::"update"], resource is Note);
`, allowedQueue, allowedQueue+"-public", allowedQueue+"-gated")
	if err := os.WriteFile(filepath.Join(dir, "schema.cedarschema"), []byte(schema), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "rules.cedar"), []byte(policy), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

type tqEmulator struct {
	t       *testing.T
	cmd     *exec.Cmd
	stderr  bytes.Buffer
	ended   chan struct{}
	exitErr error
	apiURL  string
	natsURL string
	project string
	env     string
}

func startTQEmulator(t *testing.T, rulesDir string, extra ...string) *tqEmulator {
	t.Helper()
	pgAddr := natsAddressServe(t, "127.0.0.1", natsAddressPostgres)
	pgURL := "postgres://u@" + pgAddr + "/x?sslmode=disable"
	args := []string{
		"-addr", "127.0.0.1:0",
		"-pg", pgURL,
	}
	if rulesDir != "" {
		args = append(args, "-rules", rulesDir, "-types", "notes=Note")
	}
	args = append(args, extra...)

	e := &tqEmulator{t: t}
	e.cmd = exec.CommandContext(t.Context(), os.Args[0], args...)
	e.cmd.Env = append(os.Environ(), tqEnvFlag+"=1", "GORACE=atexit_sleep_ms=0")
	e.cmd.Stderr = &e.stderr
	r, w := io.Pipe()
	e.cmd.Stdout = w
	lines := make(chan string, 32)
	go func() {
		defer close(lines)
		for s := bufio.NewScanner(r); s.Scan(); {
			lines <- s.Text()
		}
	}()
	if err := e.cmd.Start(); err != nil {
		t.Fatalf("start emulator: %v", err)
	}
	e.ended = make(chan struct{})
	go func() {
		e.exitErr = e.cmd.Wait()
		_ = w.Close()
		close(e.ended)
	}()
	t.Cleanup(func() {
		e.stop()
	})

	var got []string
	deadline := time.After(60 * time.Second)
	for len(got) < 3 {
		select {
		case line, ok := <-lines:
			if !ok {
				<-e.ended
				t.Fatalf("emulator exited early (%v):\nstdout=%q\nstderr=%s", e.exitErr, got, e.stderr.String())
			}
			got = append(got, line)
		case <-deadline:
			_ = e.cmd.Process.Kill()
			<-e.ended
			t.Fatalf("emulator did not print ready lines within 60s (got %q):\n%s", got, e.stderr.String())
		}
	}
	e.apiURL = got[0]
	var ok bool
	e.natsURL, ok = strings.CutPrefix(got[1], "export FLYERBASE_NATS_URL=")
	if !ok || e.natsURL == "" {
		t.Fatalf("second line missing FLYERBASE_NATS_URL: %q", got[1])
	}
	// The project and the environment are those that it prints.
	words := strings.Fields(got[2])
	for i := range len(words) - 1 {
		switch words[i] {
		case "-project":
			e.project = words[i+1]
		case "-env":
			e.env = words[i+1]
		}
	}
	if e.project == "" || e.env == "" {
		t.Fatalf("third line has no -project and -env: %q", got[2])
	}
	return e
}

func (e *tqEmulator) stop() {
	if e.cmd == nil || e.cmd.Process == nil {
		return
	}
	select {
	case <-e.ended:
		return
	default:
	}
	_ = e.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-e.ended:
	case <-time.After(10 * time.Second):
		_ = e.cmd.Process.Kill()
		<-e.ended
	}
	e.cmd = nil
}

func (e *tqEmulator) enqueue(t *testing.T, tok, queue, body string) (int, map[string]any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.apiURL+"/v1/queues/"+queue+"/tasks", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/queues/%s/tasks: %v", queue, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out
}

func (e *tqEmulator) connectTasks(t *testing.T) (*nats.Conn, jetstream.JetStream, tasks.Env) {
	t.Helper()
	nc, err := nats.Connect(e.natsURL)
	if err != nil {
		t.Fatalf("nats connect %s: %v", e.natsURL, err)
	}
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	return nc, js, tasks.Env{JS: js, Project: e.project, Env: e.env, Replicas: 1}
}

func startTQDispatcher(t *testing.T, nc *nats.Conn, js jetstream.JetStream, env tasks.Env, triggers []dispatch.Trigger) {
	t.Helper()
	t.Cleanup(tqDispatch(t, nc, js, env, triggers))
}

// tqDispatch hands out tasks as flyerbase-dispatcher does, until stop is called.
func tqDispatch(t *testing.T, nc *nats.Conn, js jetstream.JetStream, env tasks.Env, triggers []dispatch.Trigger) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	setupCtx, setupCancel := context.WithTimeout(ctx, 10*time.Second)
	defer setupCancel()
	dlqStream, dlqPrefix := dispatch.DeadLetterNames(env.Project, env.Env)
	if _, err := js.CreateOrUpdateStream(setupCtx, dispatch.DeadLetterConfig(dlqStream, dlqPrefix, 1)); err != nil {
		cancel()
		t.Fatalf("create dlq stream: %v", err)
	}
	ts, err := dispatch.WithQueues(env, triggers)
	if err != nil {
		cancel()
		t.Fatalf("WithQueues: %v", err)
	}
	d := &dispatch.Dispatcher{
		JS:               js,
		DeadLetterStream: dlqStream,
		DeadLetterPrefix: dlqPrefix,
		Tasks:            env,
	}
	if err := d.Apply(ctx, ts); err != nil {
		cancel()
		t.Fatalf("dispatcher apply: %v", err)
	}
	return func() {
		cancel()
		nc.Close()
		d.Stop()
	}
}

// TestTaskQueuesDemo shows flyerbase-emulator accepting a task on
// POST /v1/queues/{queue}/tasks, delivering it to a local function via the
// dispatcher, and denying queues when a ruleset has no enqueue action.
func TestTaskQueuesDemo(t *testing.T) {
	rulesDir := tqRulesDir(t, "emails")
	e := startTQEmulator(t, rulesDir)
	workerTok := tqToken(t, map[string]any{"sub": "alice", "roles": []string{"worker"}})

	arrived := make(chan string, 1)
	headers := make(chan http.Header, 1)
	fn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		headers <- r.Header
		arrived <- string(b)
		w.WriteHeader(http.StatusOK)
	}))
	defer fn.Close()

	nc, js, tEnv := e.connectTasks(t)
	startTQDispatcher(t, nc, js, tEnv, []dispatch.Trigger{{
		Name:  "send-email",
		Queue: "emails",
		URL:   fn.URL,
	}})

	st, out := e.enqueue(t, workerTok, "emails", `{"id":"welcome-1","data":{"to":"ada@example.test"}}`)
	fmt.Printf("POST /v1/queues/emails/tasks -> %d (id=%v)\n", st, out["id"])
	if st != http.StatusCreated {
		t.Fatalf("enqueue status=%d body=%v, want 201", st, out)
	}

	select {
	case body := <-arrived:
		fmt.Printf("local function received task: %s\n", strings.TrimSpace(body))
		h := <-headers
		for name, want := range map[string]string{
			"ce-id":       "welcome-1",
			"ce-type":     event.TaskDispatched,
			"ce-source":   "//flyerbase/projects/demo/envs/emulator/tasks",
			"ce-authtype": "user",
			"ce-authid":   "alice",
		} {
			if got := h.Get(name); got != want {
				t.Errorf("the function gets %s: %q, want %q", name, got, want)
			}
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for task delivery to local function")
	}

	// Quickstart ruleset has no enqueue action, so enqueue must be refused.
	eNo := startTQEmulator(t, "../../examples/quickstart/rules")
	stNo, _ := eNo.enqueue(t, workerTok, "emails", `{"data":{"to":"ada@example.test"}}`)
	fmt.Printf("ruleset without enqueue -> %d\n", stNo)
	if stNo != http.StatusForbidden {
		t.Fatalf("ruleset without enqueue: status=%d, want 403", stNo)
	}
}

// TestTaskQueuesRulesAndValidation checks enqueue rules (allowed, denied,
// guest, bad token, ruleset without enqueue) and request validation errors.
func TestTaskQueuesRulesAndValidation(t *testing.T) {
	t.Parallel()
	queue := tqRand("jobs_")
	otherQueue := tqRand("other_")
	e := startTQEmulator(t, tqRulesDir(t, queue))

	worker := tqToken(t, map[string]any{"sub": "alice", "roles": []string{"worker"}})
	viewer := tqToken(t, map[string]any{"sub": "bob", "roles": []string{"viewer"}})
	srvTok := tqToken(t, map[string]any{"sub": "backend", "kind": "workload", "roles": []string{"service"}})

	// Allowed user on allowed queue -> 201.
	st, out := e.enqueue(t, worker, queue, `{"data":{"n":1}}`)
	if st != http.StatusCreated || out["id"] == "" {
		t.Fatalf("worker enqueue on %s: status=%d body=%v", queue, st, out)
	}
	// Allowed user on disallowed queue -> 403.
	if st, _ := e.enqueue(t, worker, otherQueue, `{"data":{"n":1}}`); st != http.StatusForbidden {
		t.Errorf("worker enqueue on %s: status=%d, want 403", otherQueue, st)
	}
	// Workload allowed on any queue -> 201.
	if st, _ := e.enqueue(t, srvTok, otherQueue, `{"data":{"n":2}}`); st != http.StatusCreated {
		t.Errorf("workload enqueue on %s: status=%d, want 201", otherQueue, st)
	}
	// Disallowed role -> 403.
	if st, _ := e.enqueue(t, viewer, queue, `{"data":{"n":1}}`); st != http.StatusForbidden {
		t.Errorf("viewer enqueue: status=%d, want 403", st)
	}
	// Guest -> 403.
	if st, _ := e.enqueue(t, "", queue, `{"data":{"n":1}}`); st != http.StatusForbidden {
		t.Errorf("guest enqueue: status=%d, want 403", st)
	}
	// Invalid bearer token -> 401.
	if st, _ := e.enqueue(t, "not-valid-base64!!!", queue, `{"data":{"n":1}}`); st != http.StatusUnauthorized {
		t.Errorf("bad token enqueue: status=%d, want 401", st)
	}

	// Validation errors -> 400.
	for _, tc := range []struct {
		name string
		body string
	}{
		{"missing-data", `{}`},
		{"negative-delay", `{"data":{"x":1},"scheduleDelaySeconds":-5}`},
		{"both-delay-and-time", `{"data":{"x":1},"scheduleDelaySeconds":5,"scheduleTime":"2026-12-30T00:00:00Z"}`},
		{"too-far-ahead", `{"data":{"x":1},"scheduleDelaySeconds":3000000}`},
		{"bad-json", `{not json`},
	} {
		if st, _ := e.enqueue(t, worker, queue, tc.body); st != http.StatusBadRequest {
			t.Errorf("%s: status=%d, want 400", tc.name, st)
		}
	}

	// Ruleset without enqueue action denies everyone (user and workload).
	eNo := startTQEmulator(t, "../../examples/quickstart/rules")
	if st, _ := eNo.enqueue(t, worker, queue, `{"data":{"n":1}}`); st != http.StatusForbidden {
		t.Errorf("no-enqueue ruleset user: status=%d, want 403", st)
	}
	if st, _ := eNo.enqueue(t, srvTok, queue, `{"data":{"n":1}}`); st != http.StatusForbidden {
		t.Errorf("no-enqueue ruleset workload: status=%d, want 403", st)
	}
}

// TestTaskQueuesDelaysAndDuplicateID checks that scheduleDelaySeconds and
// scheduleTime hold tasks until their due time, and that a taken ID adds
// nothing and reports duplicate=true.
func TestTaskQueuesDelaysAndDuplicateID(t *testing.T) {
	t.Parallel()
	queue := tqRand("delay_")
	e := startTQEmulator(t, tqRulesDir(t, queue))
	worker := tqToken(t, map[string]any{"sub": "alice", "roles": []string{"worker"}})

	type delivery struct {
		id string
		at time.Time
	}
	var mu sync.Mutex
	var got []delivery
	fn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		tag, _ := payload["tag"].(string)
		mu.Lock()
		got = append(got, delivery{id: tag, at: time.Now()})
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer fn.Close()

	nc, js, tEnv := e.connectTasks(t)
	startTQDispatcher(t, nc, js, tEnv, []dispatch.Trigger{{
		Name:  "delay-fn",
		Queue: queue,
		URL:   fn.URL,
	}})

	start := time.Now()
	dupID := tqRand("dup-")
	// 1. scheduleDelaySeconds = 1.5s with an explicit ID.
	st1, out1 := e.enqueue(t, worker, queue, fmt.Sprintf(`{"id":%q,"scheduleDelaySeconds":1.5,"data":{"tag":"delay"}}`, dupID))
	if st1 != http.StatusCreated || out1["duplicate"] == true {
		t.Fatalf("first delayed enqueue: status=%d body=%v", st1, out1)
	}
	// 2. Duplicate ID adds nothing and says duplicate=true.
	st2, out2 := e.enqueue(t, worker, queue, fmt.Sprintf(`{"id":%q,"scheduleDelaySeconds":1.5,"data":{"tag":"delay-dup"}}`, dupID))
	if st2 != http.StatusCreated || out2["duplicate"] != true {
		t.Fatalf("duplicate enqueue: status=%d body=%v, want 201 with duplicate=true", st2, out2)
	}
	// 3. scheduleTime = now + 1.5s.
	due := start.Add(1500 * time.Millisecond).UTC().Format(time.RFC3339Nano)
	st3, out3 := e.enqueue(t, worker, queue, fmt.Sprintf(`{"scheduleTime":%q,"data":{"tag":"at-time"}}`, due))
	if st3 != http.StatusCreated {
		t.Fatalf("scheduleTime enqueue: status=%d body=%v", st3, out3)
	}
	if out2["pending"] != true {
		t.Errorf("duplicate of a task that waits: %v, want pending=true", out2)
	}

	// Wait until both arrive (max 12s).
	deadline := time.Now().Add(12 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond) // ensure duplicate does not arrive

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("delivered %d tasks (%v), want 2 (no duplicate)", len(got), got)
	}
	var tags []string
	for _, d := range got {
		tags = append(tags, d.id)
		if d.at.Sub(start) < 1450*time.Millisecond {
			t.Errorf("task %q arrived too early after %v (want >= 1.5s)", d.id, d.at.Sub(start))
		}
	}
	slices.Sort(tags)
	if !slices.Equal(tags, []string{"at-time", "delay"}) {
		t.Errorf("delivered tags = %v, want [at-time delay]", tags)
	}
	// The id of a task that has finished stays taken.
	for late := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		st, out := e.enqueue(t, worker, queue, fmt.Sprintf(`{"id":%q,"data":{"tag":"again"}}`, dupID))
		if st != http.StatusCreated || out["duplicate"] != true {
			t.Fatalf("the id of a finished task: status=%d body=%v, want 201 with duplicate=true", st, out)
		}
		if out["pending"] == nil {
			break
		}
		if time.Now().After(late) {
			t.Fatalf("the id of a finished task: %v, want no pending", out)
		}
	}
}

// TestTaskQueuesInspectAndDelete verifies that the emulator's printed NATS
// address, project, and env work with tasks.Look (used by flyerbase tasks) to
// list, show, and delete tasks.
func TestTaskQueuesInspectAndDelete(t *testing.T) {
	t.Parallel()
	queue := tqRand("inspect_")
	proj := tqRand("p")
	envName := "local"
	e := startTQEmulator(t, tqRulesDir(t, queue), "-project", proj, "-env", envName)
	worker := tqToken(t, map[string]any{"sub": "alice", "roles": []string{"worker"}})

	id1 := tqRand("t1-")
	id2 := tqRand("t2-")
	if st, _ := e.enqueue(t, worker, queue, fmt.Sprintf(`{"id":%q,"data":{"v":"one"}}`, id1)); st != http.StatusCreated {
		t.Fatalf("enqueue id1: status=%d", st)
	}
	if st, _ := e.enqueue(t, worker, queue, fmt.Sprintf(`{"id":%q,"scheduleDelaySeconds":60,"data":{"v":"two"}}`, id2)); st != http.StatusCreated {
		t.Fatalf("enqueue id2: status=%d", st)
	}

	_, _, tEnv := e.connectTasks(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	look, err := tEnv.Look(ctx)
	if err != nil {
		t.Fatalf("Look: %v", err)
	}

	queues, err := look.Queues(ctx)
	if err != nil {
		t.Fatalf("Queues: %v", err)
	}
	if !slices.ContainsFunc(queues, func(q tasks.Queue) bool { return q.Name == queue && q.Total() == 2 }) {
		t.Fatalf("Queues = %+v, want queue %q with total 2", queues, queue)
	}

	_, found, err := look.Find(ctx, queue, id1)
	if err != nil || len(found) != 1 || found[0].ID != id1 {
		t.Fatalf("Find(%s) = (%+v, %v), want 1 task", id1, found, err)
	}

	if _, _, err := look.Delete(ctx, queue, id1); err != nil {
		t.Fatalf("Delete(%s): %v", id1, err)
	}
	_, remaining, err := look.Tasks(ctx, queue, 10)
	if err != nil {
		t.Fatalf("Tasks after delete: %v", err)
	}
	if len(remaining) != 1 || remaining[0].ID != id2 {
		t.Fatalf("remaining tasks after delete = %+v, want only %q", remaining, id2)
	}
}

// TestTaskQueuesFailureRetryAndDeadLetter verifies that a failing local
// function is retried and then set aside in the dead-letter stream.
func TestTaskQueuesFailureRetryAndDeadLetter(t *testing.T) {
	t.Parallel()
	queue := tqRand("fail_")
	e := startTQEmulator(t, tqRulesDir(t, queue))
	worker := tqToken(t, map[string]any{"sub": "alice", "roles": []string{"worker"}})

	var attempts atomic.Int32
	fn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer fn.Close()

	nc, js, tEnv := e.connectTasks(t)
	startTQDispatcher(t, nc, js, tEnv, []dispatch.Trigger{{
		Name:       "failing-fn",
		Queue:      queue,
		URL:        fn.URL,
		MaxDeliver: 3,
		Backoff:    []time.Duration{40 * time.Millisecond, 40 * time.Millisecond},
	}})

	if st, _ := e.enqueue(t, worker, queue, `{"data":{"boom":true}}`); st != http.StatusCreated {
		t.Fatalf("enqueue failing task: status=%d", st)
	}

	dlqStream, _ := dispatch.DeadLetterNames(e.project, e.env)
	deadline := time.Now().Add(12 * time.Second)
	var dlqMsgs uint64
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		st, err := js.Stream(ctx, dlqStream)
		if err == nil {
			if info, err := st.Info(ctx); err == nil {
				dlqMsgs = info.State.Msgs
			}
		}
		cancel()
		if dlqMsgs >= 1 && attempts.Load() >= 3 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if attempts.Load() != 3 {
		t.Errorf("attempts = %d, want 3", attempts.Load())
	}
	if dlqMsgs != 1 {
		t.Errorf("dead-letter stream %s has %d msgs, want 1", dlqStream, dlqMsgs)
	}
}

// TestTaskQueuesPersistAcrossRestartWithData verifies that waiting tasks
// survive an emulator restart when -data is set.
func TestTaskQueuesPersistAcrossRestartWithData(t *testing.T) {
	t.Parallel()
	queue := tqRand("persist_")
	dataDir := t.TempDir()
	rulesDir := tqRulesDir(t, queue)
	worker := tqToken(t, map[string]any{"sub": "alice", "roles": []string{"worker"}})

	id1 := tqRand("keep-")
	e1 := startTQEmulator(t, rulesDir, "-data", dataDir)
	if st, out := e1.enqueue(t, worker, queue, fmt.Sprintf(`{"id":%q,"scheduleDelaySeconds":60,"data":{"keep":true}}`, id1)); st != http.StatusCreated {
		t.Fatalf("first run enqueue: status=%d body=%v", st, out)
	}
	e1.stop()

	e2 := startTQEmulator(t, rulesDir, "-data", dataDir)
	_, _, tEnv := e2.connectTasks(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	look, err := tEnv.Look(ctx)
	if err != nil {
		t.Fatalf("Look after restart: %v", err)
	}
	_, found, err := look.Find(ctx, queue, id1)
	if err != nil || len(found) != 1 || found[0].ID != id1 {
		t.Fatalf("waiting task %q after restart: found=%+v err=%v", id1, found, err)
	}
	// Re-enqueuing the same id after restart must still report duplicate=true.
	stDup, outDup := e2.enqueue(t, worker, queue, fmt.Sprintf(`{"id":%q,"scheduleDelaySeconds":60,"data":{"keep":true}}`, id1))
	if stDup != http.StatusCreated || outDup["duplicate"] != true {
		t.Errorf("duplicate after restart: status=%d body=%v, want 201 duplicate=true", stDup, outDup)
	}
}

// TestTaskQueuesUnchangedDocuments checks that normal document writes and reads
// continue to work alongside task queues in flyerbase-emulator.
func TestTaskQueuesUnchangedDocuments(t *testing.T) {
	t.Parallel()
	e := startTQEmulator(t, tqRulesDir(t, "emails"))
	alice := tqToken(t, map[string]any{"sub": "alice", "roles": []string{"worker"}})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPut, e.apiURL+"/v1/documents/notes/n1", strings.NewReader(`{"text":"hello"}`))
	req.Header.Set("Authorization", "Bearer "+alice)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PUT note: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		t.Errorf("PUT note status=%d, want 200/201", resp.StatusCode)
	}
}

// tqClaims reads a token as the emulator does: unsigned.
type tqClaims struct{}

func (tqClaims) Verify(_ context.Context, token string) (json.RawMessage, error) {
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || !json.Valid(raw) {
		return nil, errors.New("not a token")
	}
	return raw, nil
}

// tqAnswer is what one of the two servers says.
type tqAnswer struct {
	status    int
	header    http.Header
	body      map[string]any
	raw       string
	sent, got time.Time
}

func tqPost(t *testing.T, base, tok, queue, body string, header http.Header) tqAnswer {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/queues/"+queue+"/tasks", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	for name, values := range header {
		req.Header[name] = values
	}
	a := tqAnswer{sent: time.Now()}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/queues/%.80s/tasks: %v", queue, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	a.got, a.status, a.header, a.raw = time.Now(), resp.StatusCode, resp.Header, string(raw)
	_ = json.Unmarshal(raw, &a.body)
	return a
}

// tqStored is the newest task that waits in a queue, as it is stored, without
// its time and without an id that was made up for it.
func tqStored(t *testing.T, env tasks.Env, queue string, named bool) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	s, err := env.JS.Stream(ctx, env.Stream())
	if err != nil {
		t.Fatalf("stream of the tasks: %v", err)
	}
	m, err := s.GetLastMsgForSubject(ctx, env.QueueSubject(queue))
	if err != nil {
		t.Fatalf("no task waits in %s: %v", queue, err)
	}
	var ev map[string]any
	if err := json.Unmarshal(m.Data, &ev); err != nil {
		t.Fatal(err)
	}
	delete(ev, "time")
	if !named {
		delete(ev, "id")
		delete(ev, "correlationid")
	}
	return ev
}

// TestTaskQueuesAnswersAsOnTheCluster sends each request to the emulator and
// to the endpoint of flyerbase-data with the same rules, project and
// environment, and wants the same answer and the same stored task.
func TestTaskQueuesAnswersAsOnTheCluster(t *testing.T) {
	t.Parallel()
	queue, project := tqRand("same_"), tqRand("p")
	dir := tqRulesDir(t, queue)
	e := startTQEmulator(t, dir, "-project", project, "-env", "local")
	_, _, emulated := e.connectTasks(t)

	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, js := testenv.NATS(t)
	cluster := tasks.Env{JS: js, Project: project, Env: "local", Replicas: 1}
	if err := cluster.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	(&tasks.API{Env: cluster, Rules: rules.New(rs), Verifier: tqClaims{},
		Source: "//flyerbase/projects/" + project + "/envs/local/tasks"}).Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	worker := tqToken(t, map[string]any{"sub": "alice", "roles": []string{"worker"}})
	viewer := tqToken(t, map[string]any{"sub": "bob", "roles": []string{"viewer"}})
	service := tqToken(t, map[string]any{"sub": "backend", "kind": "workload", "function_revision": "fn-7"})
	bot := func(obo string, roles ...string) string {
		return tqToken(t, map[string]any{"sub": "bot", "kind": "agent", "obo": obo, "obo_roles": roles, "agent_revision": "r3"})
	}
	other, public := tqRand("other_"), queue+"-public"
	id, wide := tqRand("id-"), strings.Repeat("é", 250)
	at := func(d time.Duration) string { return time.Now().Add(d).UTC().Format(time.RFC3339) }

	type ask struct {
		name, tok, queue, body string
		want                   int
		header                 http.Header
	}
	asks := []ask{
		{name: "worker", tok: worker, queue: queue, body: `{"data":{"n":1}}`, want: 201},
		{name: "worker, other queue", tok: worker, queue: other, body: `{"data":{"n":1}}`, want: 403},
		{name: "viewer", tok: viewer, queue: queue, body: `{"data":{"n":1}}`, want: 403},
		{name: "workload", tok: service, queue: other, body: `{"data":{"n":2}}`, want: 201},
		{name: "guest", queue: queue, body: `{"data":1}`, want: 403},
		{name: "guest, public queue", queue: public, body: `{"data":1}`, want: 201},
		{name: "worker, public queue", tok: worker, queue: public, body: `{"data":1}`, want: 403},
		{name: "agent for a worker", tok: bot("alice", "worker"), queue: queue, body: `{"data":{"by":"bot"}}`, want: 201},
		{name: "agent for somebody who may not", tok: bot("bob", "viewer"), queue: queue, body: `{"data":1}`, want: 403},
		{name: "agent for a worker, other queue", tok: bot("alice", "worker"), queue: other, body: `{"data":1}`, want: 403},
		{name: "trace", tok: worker, queue: queue, body: `{"data":{"n":3}}`, want: 201,
			header: http.Header{"Traceparent": {"00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"}}},

		{name: "token that is none", tok: "not-valid!!!", queue: queue, body: `{"data":1}`, want: 401},
		{name: "token of a guest, bad", tok: "%", queue: public, body: `{"data":1}`, want: 401},
		{name: "bad token before a bad body", tok: "%", queue: "Bad", body: `{`, want: 401},

		{name: "id", tok: worker, queue: queue, body: `{"id":"` + id + `","data":{"n":4}}`, want: 201},
		{name: "taken id", tok: worker, queue: queue, body: `{"id":"` + id + `","data":{"n":5}}`, want: 201},
		{name: "taken id, for later", tok: worker, queue: queue, body: `{"id":"` + id + `","data":1,"scheduleDelaySeconds":90}`, want: 201},
		{name: "same id, other queue", tok: service, queue: other, body: `{"id":"` + id + `","data":{"n":6}}`, want: 201},
		{name: "taken id, who may not", tok: viewer, queue: queue, body: `{"id":"` + id + `","data":{"n":5}}`, want: 403},
		{name: "odd id", tok: worker, queue: queue, body: `{"id":"a b.*>/ü\n%2F","data":0}`, want: 201},
		{name: "id of 500 bytes", tok: worker, queue: queue, body: `{"id":"` + wide + `","data":""}`, want: 201},
		{name: "id of 501 bytes", tok: worker, queue: queue, body: `{"id":"` + wide + `x","data":1}`, want: 400},

		{name: "null", tok: worker, queue: queue, body: `{"data":null}`, want: 201},
		{name: "false", tok: worker, queue: queue, body: `{"data":false,"more":1}`, want: 201},
		{name: "large number", tok: worker, queue: queue, body: `{"data":[9007199254740993, 1.50]}`, want: 201},
		{name: "no data", tok: worker, queue: queue, body: `{}`, want: 400},
		{name: "no body", tok: worker, queue: queue, want: 400},
		{name: "no JSON", tok: worker, queue: queue, body: `{not json`, want: 400},
		{name: "a list", tok: worker, queue: queue, body: `[1]`, want: 400},
		{name: "id that is a number", tok: worker, queue: queue, body: `{"id":7,"data":1}`, want: 400},
		{name: "more than a megabyte", tok: worker, queue: queue, body: `{"data":"` + strings.Repeat("x", 1<<20) + `"}`, want: 400},
		{name: "bad body, who may not", tok: viewer, queue: queue, body: `{}`, want: 400},

		{name: "delay", tok: worker, queue: queue, body: `{"data":1,"scheduleDelaySeconds":90.5}`, want: 201},
		{name: "time", tok: worker, queue: queue, body: `{"data":1,"scheduleTime":"` + at(2*time.Hour) + `"}`, want: 201},
		{name: "time that has passed", tok: worker, queue: queue, body: `{"data":{"n":8},"scheduleTime":"2020-02-03T04:05:06Z"}`, want: 201},
		{name: "30 days", tok: worker, queue: queue, body: `{"data":1,"scheduleDelaySeconds":2592000}`, want: 201},
		{name: "30 days and a second", tok: worker, queue: queue, body: `{"data":1,"scheduleDelaySeconds":2592001}`, want: 400},
		{name: "time in 29 days", tok: worker, queue: queue, body: `{"data":1,"scheduleTime":"` + at(29*24*time.Hour) + `"}`, want: 201},
		{name: "time in 31 days", tok: worker, queue: queue, body: `{"data":1,"scheduleTime":"` + at(31*24*time.Hour) + `"}`, want: 400},
		{name: "negative delay", tok: worker, queue: queue, body: `{"data":1,"scheduleDelaySeconds":-0.5}`, want: 400},
		{name: "delay and time", tok: worker, queue: queue, body: `{"data":1,"scheduleDelaySeconds":5,"scheduleTime":"` + at(time.Hour) + `"}`, want: 400},
		{name: "time that is none", tok: worker, queue: queue, body: `{"data":1,"scheduleTime":"tomorrow"}`, want: 400},
		{name: "taken id of a planned task", tok: worker, queue: queue, body: `{"id":"later","data":1,"scheduleDelaySeconds":100}`, want: 201},
		{name: "taken id of a planned task again", tok: worker, queue: queue, body: `{"id":"later","data":2}`, want: 201},
	}
	for _, name := range []string{"Jobs", "-jobs", "jobs_", "a.b", "a%20b", "a%2Fb", "%2A", strings.Repeat("q", 101)} {
		asks = append(asks, ask{name: "queue " + name, tok: service, queue: name, body: `{"data":1}`, want: 400})
	}
	asks = append(asks, ask{name: "queue with 100 letters", tok: service, queue: strings.Repeat("q", 100), body: `{"data":1}`, want: 201})

	for _, a := range asks {
		want := tqPost(t, srv.URL, a.tok, a.queue, a.body, a.header)
		got := tqPost(t, e.apiURL, a.tok, a.queue, a.body, a.header)
		if want.status != a.want {
			t.Fatalf("%s: flyerbase-data's endpoint says %d %s, and this test wants %d", a.name, want.status, want.raw, a.want)
		}
		if got.status != want.status {
			t.Errorf("%s: status=%d body=%.200s, want %d %.200s", a.name, got.status, got.raw, want.status, want.raw)
			continue
		}
		for _, h := range []string{"Content-Type", "WWW-Authenticate"} {
			if got.header.Get(h) != want.header.Get(h) {
				t.Errorf("%s: %s: %q, want %q", a.name, h, got.header.Get(h), want.header.Get(h))
			}
		}
		named := strings.Contains(a.body, `"id":`)
		if want.status == http.StatusCreated && !named {
			if id, _ := got.body["id"].(string); id == "" {
				t.Errorf("%s: body=%s, want an id", a.name, got.raw)
			}
			delete(got.body, "id")
			delete(want.body, "id")
		}
		// Planned times are a moment apart, since one is asked after the other.
		wantAt, _ := want.body["at"].(string)
		gotAt, _ := got.body["at"].(string)
		if wantAt != "" {
			w, _ := time.Parse(time.RFC3339, wantAt)
			g, err := time.Parse(time.RFC3339, gotAt)
			if d := g.Sub(w); err != nil || d < -time.Second || d > got.got.Sub(want.sent)+time.Second {
				t.Errorf("%s: at=%q, want about %q", a.name, gotAt, wantAt)
			}
			delete(want.body, "at")
			delete(got.body, "at")
		}
		if !reflect.DeepEqual(got.body, want.body) {
			t.Errorf("%s: body=%.300s, want %.300s", a.name, got.raw, want.raw)
		}
		if want.status == http.StatusCreated && wantAt == "" && want.body["duplicate"] == nil {
			w, g := tqStored(t, cluster, a.queue, named), tqStored(t, emulated, a.queue, named)
			if !reflect.DeepEqual(g, w) {
				t.Errorf("%s: the task is stored as\n%v, want\n%v", a.name, g, w)
			}
		}
	}

	// All in all the same tasks wait.
	for _, q := range []string{queue, other, public} {
		var n [2][]string
		for i, env := range []tasks.Env{cluster, emulated} {
			look, err := env.Look(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			_, found, err := look.Tasks(t.Context(), q, 100)
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range found {
				var ev struct {
					Data json.RawMessage `json:"data"`
				}
				if err := json.Unmarshal(f.Event, &ev); err != nil {
					t.Fatal(err)
				}
				n[i] = append(n[i], fmt.Sprintf("%s planned=%t", ev.Data, !f.Due.IsZero()))
			}
			slices.Sort(n[i])
		}
		if !slices.Equal(n[0], n[1]) {
			t.Errorf("in %s wait\n%q, want\n%q", q, n[1], n[0])
		}
	}
}

// TestTaskQueuesHoweverStarted starts the emulator with a split log, the check
// of its answers and the Firestore endpoint, and asks as a web page at another
// address does. A rule that reads a stored document sees it as it is now.
func TestTaskQueuesHoweverStarted(t *testing.T) {
	t.Parallel()
	worker := tqToken(t, map[string]any{"sub": "alice", "roles": []string{"worker"}})
	for name, flags := range map[string][]string{
		"plain":          nil,
		"split log":      {"-shards", "2"},
		"checks answers": {"-check-openapi"},
		"all of it":      {"-shards", "4", "-check-openapi", "-firestore", "127.0.0.1:0", "-firestore-http", "127.0.0.1:0", "-database", "second"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			queue := tqRand("any_")
			e := startTQEmulator(t, tqRulesDir(t, queue), flags...)
			page := http.Header{"Origin": {"http://localhost:" + strconv.Itoa(3000+rand.IntN(1000))}}
			for _, c := range []struct {
				tok, queue, body string
				want             int
			}{
				{worker, queue, `{"data":1}`, 201}, {worker, queue, `{"data":2,"scheduleDelaySeconds":60}`, 201},
				{worker, queue, `{}`, 400}, {"%", queue, `{"data":1}`, 401}, {worker, "other", `{"data":1}`, 403},
			} {
				a := tqPost(t, e.apiURL, c.tok, c.queue, c.body, page)
				if a.status != c.want {
					t.Errorf("%s in %s: status=%d body=%s, want %d", c.body, c.queue, a.status, a.raw, c.want)
				}
				if got := a.header.Get("Access-Control-Allow-Origin"); got != page.Get("Origin") && got != "*" {
					t.Errorf("a page at %s gets Access-Control-Allow-Origin %q with status %d", page.Get("Origin"), got, a.status)
				}
			}

			// What a browser asks before it sends the task.
			req, err := http.NewRequestWithContext(t.Context(), http.MethodOptions, e.apiURL+"/v1/queues/"+queue+"/tasks", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Origin", page.Get("Origin"))
			req.Header.Set("Access-Control-Request-Method", "POST")
			req.Header.Set("Access-Control-Request-Headers", "authorization,content-type")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			allowed := strings.ToLower(resp.Header.Get("Access-Control-Allow-Headers"))
			if o := resp.Header.Get("Access-Control-Allow-Origin"); resp.StatusCode/100 != 2 || (o != page.Get("Origin") && o != "*") ||
				!strings.Contains(resp.Header.Get("Access-Control-Allow-Methods"), "POST") ||
				!strings.Contains(allowed, "authorization") || !strings.Contains(allowed, "content-type") {
				t.Errorf("OPTIONS says %d with %v", resp.StatusCode, resp.Header)
			}

			// notes/alice opens the gated queue to alice and closes it again.
			gated := queue + "-gated"
			step := func(when string, want int) {
				t.Helper()
				if a := tqPost(t, e.apiURL, worker, gated, `{"data":1}`, nil); a.status != want {
					t.Errorf("a rule that reads a document, %s: status=%d body=%s, want %d", when, a.status, a.raw, want)
				}
			}
			step("which isn't there", http.StatusForbidden)
			for i, open := range []bool{true, false, true} {
				tqPutNote(t, e, worker, "alice", fmt.Sprintf(`{"text":"v%d","open":%t}`, i, open))
				if want := http.StatusForbidden; open {
					step("which says yes", http.StatusCreated)
				} else {
					step("which now says no", want)
				}
			}

			if slices.Contains(flags, "-check-openapi") {
				resp, err := http.Get(e.apiURL + mismatchesPath)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = resp.Body.Close() }()
				var out struct {
					Mismatches []string `json:"mismatches"`
				}
				if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || len(out.Mismatches) != 0 {
					t.Errorf("mismatches listed: %q (%v), want none", out.Mismatches, err)
				}
			}
		})
	}
}

func tqPutNote(t *testing.T, e *tqEmulator, tok, id, body string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, e.apiURL+"/v1/documents/notes/"+id, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if raw, _ := io.ReadAll(resp.Body); resp.StatusCode/100 != 2 {
		t.Fatalf("PUT notes/%s: %d %s", id, resp.StatusCode, raw)
	}
}

// tqNobodyWaits waits until the log knows that no dispatcher asks for tasks any
// more. Until then it would give one to a dispatcher that is gone.
func tqNobodyWaits(t *testing.T, env tasks.Env) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	s, err := env.JS.Stream(ctx, env.Stream())
	if err != nil {
		t.Fatal(err)
	}
	for {
		asking := 0
		l := s.ListConsumers(ctx)
		for c := range l.Info() {
			asking += c.NumWaiting
		}
		if err := l.Err(); err != nil {
			t.Fatalf("a dispatcher that has stopped still asks for tasks (%d): %v", asking, err)
		}
		if asking == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestTaskQueuesArriveOnceAfterRestart stops an emulator with -data while tasks
// wait: one at once, one due while it is off, and one due afterwards. Each
// arrives once, and one that had arrived before doesn't come again.
func TestTaskQueuesArriveOnceAfterRestart(t *testing.T) {
	t.Parallel()
	queue := tqRand("again_")
	data, dir := t.TempDir(), tqRulesDir(t, queue)
	worker := tqToken(t, map[string]any{"sub": "alice", "roles": []string{"worker"}})
	var mu sync.Mutex
	var got []string
	seen := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Sorted(slices.Values(got))
	}
	fn := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, r.Header.Get("ce-id"))
	}))
	t.Cleanup(fn.Close)
	arrive := func(want ...string) {
		t.Helper()
		for late := time.Now().Add(30 * time.Second); !slices.Equal(seen(), want); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(late) {
				t.Fatalf("arrived: %q, want %q", seen(), want)
			}
		}
	}
	put := func(e *tqEmulator, id, more string) {
		t.Helper()
		if st, out := e.enqueue(t, worker, queue, fmt.Sprintf(`{"id":%q,"data":{"n":1}%s}`, id, more)); st != http.StatusCreated || out["duplicate"] != nil {
			t.Fatalf("enqueue %s: status=%d body=%v", id, st, out)
		}
	}
	flags := []string{"-data", data}
	if rand.IntN(2) == 0 {
		flags = append(flags, "-shards", "2")
	}

	// Beside the first run there is a dispatcher for a while.
	first := startTQEmulator(t, dir, flags...)
	triggers := []dispatch.Trigger{{Name: "fn", Queue: queue, URL: fn.URL}}
	put(first, "0-done", "")
	nc, js, env := first.connectTasks(t)
	stop := tqDispatch(t, nc, js, env, triggers)
	arrive("0-done")
	look, err := env.Look(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for late := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) { // until its receipt is in
		_, waiting, err := look.Tasks(t.Context(), queue, 10)
		if err == nil && len(waiting) == 0 {
			break
		}
		if time.Now().After(late) {
			t.Fatalf("the task that arrived still waits: %v, %v", waiting, err)
		}
	}
	stop()
	_, _, env = first.connectTasks(t)
	tqNobodyWaits(t, env)
	put(first, "1-waits", "")
	put(first, "2-due-while-off", `,"scheduleDelaySeconds":1`)
	put(first, "3-due-later", `,"scheduleDelaySeconds":5`)
	due := time.Now().Add(4900 * time.Millisecond)
	first.stop()
	time.Sleep(2200 * time.Millisecond)

	second := startTQEmulator(t, dir, flags...)
	nc, js, env = second.connectTasks(t)
	stop = tqDispatch(t, nc, js, env, triggers)
	defer stop()
	arrive("0-done", "1-waits", "2-due-while-off", "3-due-later")
	if time.Now().Before(due) {
		t.Errorf("the task that is due later arrives %s early", time.Until(due))
	}
	time.Sleep(500 * time.Millisecond)
	arrive("0-done", "1-waits", "2-due-while-off", "3-due-later")
	if st, out := second.enqueue(t, worker, queue, `{"id":"0-done","data":2}`); st != http.StatusCreated || out["duplicate"] != true {
		t.Errorf("the id of a task that arrived before the restart: status=%d body=%v, want duplicate=true", st, out)
	}
}

// tqBlocks are the code blocks of a page, with lines that end in \ joined.
func tqBlocks(page string) (blocks []string) {
	var in []string
	fence := ""
	for line := range strings.Lines(page) {
		trimmed := strings.TrimSpace(line)
		switch {
		case fence == "" && (strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~")):
			fence, in = trimmed[:3], nil
		case fence != "" && strings.HasPrefix(trimmed, fence):
			blocks = append(blocks, strings.ReplaceAll(strings.Join(in, ""), "\\\n", " "))
			fence = ""
		case fence != "":
			in = append(in, line)
		}
	}
	return blocks
}

// tqCommands are the commands in blocks that start a program: the values of
// its flags, by their names.
func tqCommands(blocks []string, program string) (found []map[string]string) {
	for _, b := range blocks {
		for line := range strings.Lines(b) {
			words := strings.Fields(line)
			at := slices.IndexFunc(words, func(w string) bool { return path.Base(w) == program })
			if at < 0 || strings.HasPrefix(words[0], "#") {
				continue
			}
			flags := map[string]string{}
			for i := at + 1; i < len(words); i++ {
				name, ok := strings.CutPrefix(words[i], "-")
				if !ok {
					break
				}
				name, value, given := strings.Cut(strings.TrimPrefix(name, "-"), "=")
				if !given && i+1 < len(words) && !strings.HasPrefix(words[i+1], "-") {
					i++
					value = words[i]
				}
				flags[name] = strings.Trim(value, `"'`)
			}
			found = append(found, flags)
		}
	}
	return found
}

// tqTriggers are the triggers files in blocks, read as the dispatcher does.
func tqTriggers(blocks []string) (found []dispatch.Trigger) {
	for _, b := range blocks {
		for i := range b {
			if b[i] != '{' {
				continue
			}
			var raw json.RawMessage
			if json.NewDecoder(strings.NewReader(b[i:])).Decode(&raw) != nil {
				continue
			}
			if ts, err := dispatch.ParseConfig(raw); err == nil {
				found = append(found, ts...)
			}
		}
	}
	return found
}

func tqOr(flags map[string]string, name, otherwise string) string {
	if v, ok := flags[name]; ok {
		return v
	}
	return otherwise
}

// tqDocsProblem says why somebody who follows these commands sees no task
// arrive.
func tqDocsProblem(code string, emulator, dispatcher map[string]string, trigger dispatch.Trigger) string {
	local := func(host string) bool { return host == "localhost" || host == "127.0.0.1" || host == "::1" }
	for flag, otherwise := range map[string][2]string{"project": {"demo", "demo"}, "env": {"emulator", "dev"}} {
		if e, d := tqOr(emulator, flag, otherwise[0]), tqOr(dispatcher, flag, otherwise[1]); e != d {
			return fmt.Sprintf("the emulator has -%s %s, and the dispatcher %s", flag, e, d)
		}
	}
	rulesDir := tqOr(emulator, "rules", tqOr(emulator, "firestore-ruleset", ""))
	if rulesDir == "" {
		return "the emulator is started without -rules"
	}
	if schemas, _ := filepath.Glob(filepath.Join("../..", rulesDir, "*.cedarschema")); len(schemas) > 0 {
		if raw, err := os.ReadFile(schemas[0]); err != nil || !strings.Contains(string(raw), "enqueue") {
			return "the rules in " + rulesDir + " let nobody put a task into a queue"
		}
	} else if !strings.Contains(code, "enqueue") {
		return "no rule with the action enqueue is shown"
	}
	// The dispatcher takes the address that the emulator prints, or both have
	// the same one written out.
	at := tqOr(dispatcher, "nats", "nats://127.0.0.1:4222")
	if !strings.HasPrefix(at, "$") {
		u, err := url.Parse(at)
		if err != nil || !local(u.Hostname()) || !strings.HasSuffix(tqOr(emulator, "nats", ""), ":"+u.Port()) {
			return "the dispatcher looks for tasks at " + at + ", and the emulator isn't started with that -nats"
		}
	} else if !strings.Contains(at, "FLYERBASE_NATS_URL") {
		return "the dispatcher's -nats " + at + " isn't what the emulator prints"
	}
	file := path.Base(tqOr(dispatcher, "config", ""))
	if file == "." || strings.Count(code, file) < 2 {
		return "the dispatcher's -config isn't the triggers file that is shown"
	}
	u, err := url.Parse(trigger.URL)
	if err != nil || trigger.Queue == "" || !local(u.Hostname()) || u.Port() == "" {
		return fmt.Sprintf("the trigger has the queue %q and the url %q, want a queue and an address on this computer", trigger.Queue, trigger.URL)
	}
	if tasks.ValidQueue(trigger.Queue) != nil {
		return "no queue can be called " + trigger.Queue
	}
	_, api, _ := net.SplitHostPort(tqOr(emulator, "addr", "127.0.0.1:8090"))
	_, health, _ := net.SplitHostPort(tqOr(dispatcher, "addr", ":8080"))
	if u.Port() == api || u.Port() == health || api == health {
		return fmt.Sprintf("two programs are at one port: emulator %s, dispatcher %s, function %s", api, health, u.Port())
	}
	if strings.Count(code, u.Port()) < 2 {
		return "nothing is started that listens at the trigger's url " + trigger.URL
	}
	for line := range strings.Lines(code) {
		if before, after, ok := strings.Cut(line, "/v1/queues/"+trigger.Queue+"/tasks"); ok && strings.Contains(before+after, `"data"`) &&
			(strings.HasSuffix(before, ":"+api) || strings.Contains(before, "$")) {
			return ""
		}
	}
	return "no command puts a task with data into the queue " + trigger.Queue + " at the emulator's port " + api
}

// TestTaskQueuesDocs reads the commands in the docs: one page has the whole
// way, and its parts fit together.
func TestTaskQueuesDocs(t *testing.T) {
	files, err := filepath.Glob("../../docs/*.md")
	if err != nil || len(files) == 0 {
		t.Fatalf("glob docs: %v", err)
	}
	var problems []string
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		blocks := tqBlocks(string(b))
		code := strings.Join(blocks, "\n")
		for _, e := range tqCommands(blocks, "flyerbase-emulator") {
			for _, d := range tqCommands(blocks, "flyerbase-dispatcher") {
				for _, trigger := range tqTriggers(blocks) {
					p := tqDocsProblem(code, e, d, trigger)
					if p == "" {
						return
					}
					if p = filepath.Base(f) + ": " + p; !slices.Contains(problems, p) {
						problems = append(problems, p)
					}
				}
			}
		}
	}
	t.Errorf("one page of docs/*.md has to show, in code blocks, how to start flyerbase-emulator, a triggers file with a queue and "+
		"a url on this computer, something that listens there, flyerbase-dispatcher with that file, and how to put a task in. Found: %q", problems)
}

// TestTaskQueuesWithImportedRules starts the emulator with an app's own
// Firestore rules. They have no queues, so nobody may use one, until somebody
// adds a rule for them; and a caller is who they are for the documents.
func TestTaskQueuesWithImportedRules(t *testing.T) {
	t.Parallel()
	res, err := firestore.Translate(`rules_version = '2';
service cloud.firestore { match /databases/{database}/documents {
  match /notes/{id} { allow read, write: if request.auth != null; }
}}`, firestore.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	dir, queue := t.TempDir(), tqRand("own_")
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	flags := []string{"-firestore-ruleset", dir}
	// A token of Firebase's has three parts, and a kind in it is a claim like
	// any other.
	jwt := func(claims map[string]any) string { return "e30." + tqToken(t, claims) + ".x" }
	alice, bob := tqRand("alice"), tqRand("bob")
	callers := []struct {
		name, tok     string
		before, after int
	}{
		{"alice", jwt(map[string]any{"sub": alice}), 403, 201},
		{"alice, named otherwise", jwt(map[string]any{"user_id": alice}), 403, 201},
		{"bob", jwt(map[string]any{"sub": bob}), 403, 403},
		{"bob, who says to be a server", jwt(map[string]any{"sub": bob, "kind": "workload"}), 403, 403},
		{"a server", tqToken(t, map[string]any{"sub": "backend", "kind": "workload"}), 403, 201},
		{"a guest", "", 403, 403},
		{"a bad token", "%", 401, 401},
	}
	e := startTQEmulator(t, "", flags...)
	for _, c := range callers {
		if a := tqPost(t, e.apiURL, c.tok, queue, `{"data":1}`, nil); a.status != c.before {
			t.Errorf("%s, rules without queues: status=%d body=%s, want %d", c.name, a.status, a.raw, c.before)
		}
	}

	schemaFile := filepath.Join(dir, "schema.cedarschema")
	schema, err := os.ReadFile(schemaFile)
	if err != nil {
		t.Fatal(err)
	}
	for file, text := range map[string]string{
		schemaFile: string(schema) + `
entity TaskQueue;
action enqueue appliesTo {
  principal: [User, Guest, Agent, Workload],
  resource: [TaskQueue],
  context: FirestoreContext,
};
`,
		filepath.Join(dir, "queues.cedar"): fmt.Sprintf(`permit (principal is Workload, action == Action::"enqueue", resource);
permit (principal is User, action == Action::"enqueue", resource == TaskQueue::%q)
when { principal has uid && principal.uid == %q };
`, queue, alice),
	} {
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	e = startTQEmulator(t, "", flags...)
	for _, c := range callers {
		if a := tqPost(t, e.apiURL, c.tok, queue, `{"data":1}`, nil); a.status != c.after {
			t.Errorf("%s, with a rule for the queue: status=%d body=%s, want %d", c.name, a.status, a.raw, c.after)
		}
	}
}
