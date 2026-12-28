package main

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dispatch"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/tasks"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// These tests check flyerbase functions status the way a person meets it: an environment has
// a NATS server, the dispatcher's own program with its file of triggers, and functions that
// answer as a test wants. They go by what the command prints, and by what the functions get.
//
// -json prints a list of objects, or one object for one function, with these fields:
//
//	name           the function's trigger, such as fn-mail
//	waiting        how many events wait for it
//	working        how many it is working on right now
//	retried        how many of those were tried before
//	lastFinished   when it last finished one, RFC 3339; null or left out if it hasn't
//	failed         how many are on its list of failed events
//	oldestWaiting  when the oldest event that waits for it was written, RFC 3339; null or
//	               left out if none waits
//	dispatcher     true if a running dispatcher hands out its events
//
// and for one function also listensTo, timeLimit (as Go writes a duration, such as 1m30s),
// attempts and atOnce.

// TestSeeHowFar runs each with an environment of its own. The dispatcher is built once.
func TestSeeHowFar(t *testing.T) {
	program := filepath.Join(t.TempDir(), "flyerbase-dispatcher")
	if out, err := exec.Command("go", "build", "-ldflags=-s -w", "-buildvcs=false", "-o", program, "../flyerbase-dispatcher").CombinedOutput(); err != nil {
		t.Fatalf("building the dispatcher: %v\n%s", err, out)
	}
	// The demo runs alone, so that what is printed meanwhile is the demo's.
	t.Run("demo", func(t *testing.T) { seeHowFarDemo(newSeeHowFar(t, program, 1)) })
	t.Parallel()
	for _, test := range []struct {
		name   string
		run    func(*seeHowFar)
		shards int
	}{
		{"counts", seeHowFarCounts, 1},
		{"oldest", seeHowFarOldest, 1},
		{"one", seeHowFarOne, 1},
		{"fail-over", seeHowFarFailOver, 1},
		{"no-dispatcher", seeHowFarNoDispatcher, 1},
		{"none", seeHowFarNone, 1},
		{"unknown", seeHowFarUnknown, 1},
		{"only-functions", seeHowFarOnlyFunctions, 1},
		{"queues-and-schedules", seeHowFarQueuesAndSchedules, 1},
		{"shards", seeHowFarShards, 2},
		{"shard-age", seeHowFarShardAge, 4},
		{"reads-only", seeHowFarReadsOnly, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			test.run(newSeeHowFar(t, program, test.shards))
		})
	}
}

// seeHowFar is an environment and the command.
type seeHowFar struct {
	*testing.T
	program string // the dispatcher
	nats    string
	js      jetstream.JetStream
	scope   subject.Scope
	log     *commitlog.Sharded
	secret  string // is in every event, and may be in nothing that is printed
	file    string // the dispatcher's triggers

	mu       sync.Mutex
	triggers map[string]map[string]any
	holds    []func() // let every function that holds answer
}

// seeHowFarMark is in the events that a function fails on the first time.
const seeHowFarMark = "fail-the-first-time"

func newSeeHowFar(t *testing.T, program string, shards int) *seeHowFar {
	t.Helper()
	nc, js := testenv.NATS(t)
	h := &seeHowFar{T: t, program: program, nats: nc.ConnectedUrl(), js: js}
	return h.in("p-"+seeHowFarWord(), "e-"+seeHowFarWord(), shards)
}

// in is another environment on the same NATS server.
func (h *seeHowFar) in(project, env string, shards int) *seeHowFar {
	h.Helper()
	o := &seeHowFar{T: h.T, program: h.program, nats: h.nats, js: h.js, triggers: map[string]map[string]any{},
		file: filepath.Join(h.TempDir(), "triggers.json"), secret: "secret" + seeHowFarWord(),
		scope: subject.Scope{Project: project, Env: env, Database: "default"}}
	var err error
	if o.log, err = commitlog.NewSharded(h.js, o.scope, shards, 0, 0); err != nil {
		h.Fatal(err)
	}
	if err := o.log.Ensure(h.Context(), 1); err != nil {
		h.Fatal(err)
	}
	o.writeTriggers()
	return o
}

// seeHowFarWord is made of letters, of another length each time.
func seeHowFarWord() string {
	b := make([]byte, 5+rand.IntN(4))
	for i := range b {
		b[i] = "abcdefghijklmnopqrstuvwxyz"[rand.IntN(26)]
	}
	return string(b)
}

// seeHowFarName is a function's trigger as the controller names it, sometimes with digits.
func seeHowFarName() string {
	name := "fn-" + seeHowFarWord()
	if rand.IntN(2) == 0 {
		name += "-" + strconv.Itoa(2+rand.IntN(97))
	}
	return name
}

// seeHowFarFunction is one that events are delivered to.
type seeHowFarFunction struct {
	name string

	mu     sync.Mutex
	status int // what it answers; 0 holds every event until it is let go
	hold   chan struct{}
	tries  map[string]int // by event id
	got    []seeHowFarDelivery
}

type seeHowFarDelivery struct {
	id, attempt, body string
}

func (fn *seeHowFarFunction) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	id := r.Header.Get("Ce-Id")
	fn.mu.Lock()
	fn.got = append(fn.got, seeHowFarDelivery{id, r.Header.Get("Flyerbase-Delivery-Attempt"), string(body)})
	fn.tries[id]++
	first := fn.tries[id] == 1
	status, hold := fn.status, fn.hold
	fn.mu.Unlock()
	if first && strings.Contains(string(body), seeHowFarMark) {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	if status == 0 {
		select {
		case <-hold:
		case <-r.Context().Done():
			return
		}
		status = http.StatusOK
	}
	w.WriteHeader(status)
}

func (fn *seeHowFarFunction) deliveries() []seeHowFarDelivery {
	fn.mu.Lock()
	defer fn.mu.Unlock()
	return slices.Clone(fn.got)
}

// function makes one that answers status (0: holds), with a trigger for the documents of a
// pattern, or for what settings say.
func (h *seeHowFar) function(name, pattern string, status int, settings map[string]any) *seeHowFarFunction {
	h.Helper()
	fn := &seeHowFarFunction{name: name, status: status, hold: make(chan struct{}), tries: map[string]int{}}
	srv := httptest.NewServer(fn)
	h.Cleanup(srv.Close)
	release := sync.OnceFunc(func() { close(fn.hold) })
	h.Cleanup(release)
	h.mu.Lock()
	h.holds = append(h.holds, release)
	h.mu.Unlock()
	trigger := map[string]any{"name": name, "url": srv.URL}
	if pattern != "" {
		filter, err := h.scope.DocumentPattern(pattern)
		if err != nil {
			h.Fatal(err)
		}
		trigger["stream"], trigger["filter"] = h.scope.Stream(), filter
	}
	maps.Copy(trigger, settings)
	h.mu.Lock()
	h.triggers[name] = trigger
	h.mu.Unlock()
	h.writeTriggers()
	return fn
}

// holding is how a function that holds events is set up: they wait for it as long as a test runs.
func holding(concurrency, maxDeliver int) map[string]any {
	return map[string]any{"concurrency": concurrency, "maxDeliver": maxDeliver, "backoff": []string{"20ms"}, "timeout": "10m"}
}

// writeTriggers puts the triggers into the dispatcher's file.
func (h *seeHowFar) writeTriggers() {
	h.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	list := []map[string]any{}
	for _, name := range slices.Sorted(maps.Keys(h.triggers)) {
		list = append(list, h.triggers[name])
	}
	b, err := json.Marshal(map[string]any{"triggers": list})
	if err != nil {
		h.Fatal(err)
	}
	if err := os.WriteFile(h.file+".new", b, 0o600); err != nil {
		h.Fatal(err)
	}
	if err := os.Rename(h.file+".new", h.file); err != nil {
		h.Fatal(err)
	}
}

// dispatcher starts one, and waits until it has every trigger. The returned func ends it as
// Kubernetes ends a pod.
func (h *seeHowFar) dispatcher() (stop func()) {
	h.Helper()
	cmd := exec.Command(h.program, "-addr", "127.0.0.1:0", "-nats", h.nats, "-project", h.scope.Project, "-env", h.scope.Env,
		"-config", h.file, "-poll", "30ms", "-shards", strconv.Itoa(h.log.N()))
	var said strings.Builder
	var saidMu sync.Mutex
	cmd.Stdout = seeHowFarWriter{&said, &saidMu}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		h.Fatal(err)
	}
	ended := make(chan struct{})
	go func() { _ = cmd.Wait(); close(ended) }()
	stop = sync.OnceFunc(func() {
		h.mu.Lock()
		holds := slices.Clone(h.holds)
		h.mu.Unlock()
		for _, release := range holds {
			release()
		}
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-ended:
		case <-time.After(30 * time.Second):
			_ = cmd.Process.Kill()
			<-ended
			h.Errorf("the dispatcher didn't end within 30 seconds")
		}
		if h.Failed() {
			saidMu.Lock()
			h.Logf("the dispatcher said:\n%s", said.String())
			saidMu.Unlock()
		}
	})
	h.Cleanup(stop)
	h.until("a dispatcher with every trigger", h.ready)
	time.Sleep(200 * time.Millisecond)
	return stop
}

type seeHowFarWriter struct {
	b  *strings.Builder
	mu *sync.Mutex
}

func (w seeHowFarWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

// ready says whether a dispatcher has taken up every trigger.
func (h *seeHowFar) ready() bool {
	h.Helper()
	dlq, _ := dispatch.DeadLetterNames(h.scope.Project, h.scope.Env)
	if _, err := h.js.Stream(h.Context(), dlq); err != nil {
		return false
	}
	streams := []string{subject.EnvStream(h.scope.Project, h.scope.Env, "TASKS"), subject.EnvStream(h.scope.Project, h.scope.Env, "SCHEDULES")}
	for _, l := range h.log.Logs {
		streams = append(streams, l.Shard.Stream())
	}
	h.mu.Lock()
	names := slices.Collect(maps.Keys(h.triggers))
	h.mu.Unlock()
	has := func(consumer string) bool {
		return slices.ContainsFunc(streams, func(stream string) bool { _, err := h.js.Consumer(h.Context(), stream, consumer); return err == nil })
	}
	for _, name := range names {
		// A document trigger has a consumer for each shard, if there is more than one.
		shards := h.log.N() > 1
		for k := range h.log.N() {
			shards = shards && has(name+"_s"+strconv.Itoa(k))
		}
		if !shards && !has(name) {
			return false
		}
		if _, err := h.js.Consumer(h.Context(), dlq, name); err != nil {
			return false
		}
	}
	return true
}

// write puts a document's event into the log, with the secret in its path and in its data.
func (h *seeHowFar) write(collection string, marked bool) {
	h.Helper()
	h.writePath(collection+"/"+h.secret+"-"+seeHowFarWord(), marked)
}

func (h *seeHowFar) writePath(path string, marked bool) {
	h.Helper()
	doc := map[string]any{"mail": h.secret + "@example.com", "n": rand.IntN(1e6), "words": "grün, 緑"}
	if marked {
		doc["note"] = seeHowFarMark
	}

	ev, err := event.New(event.DocumentCreated, "documents/"+path, event.Origin{Source: "//test/" + seeHowFarWord(), AuthType: event.AuthUser,
		AuthID: seeHowFarWord()}, event.DocumentData{New: doc})
	if err != nil {
		h.Fatal(err)
	}
	if _, err := h.log.Append(h.Context(), path, commitlog.Any, ev); err != nil {
		h.Fatal(err)
	}
}

// writes puts n events of a collection into the log.
func (h *seeHowFar) writes(collection string, n int) {
	h.Helper()
	for range n {
		h.write(collection, false)
	}
}

// enqueue puts a task into a queue.
func (h *seeHowFar) enqueue(queue string) {
	h.Helper()
	env := tasks.Env{JS: h.js, Project: h.scope.Project, Env: h.scope.Env}
	if err := env.Ensure(h.Context()); err != nil {
		h.Fatal(err)
	}
	if _, err := env.Enqueue(h.Context(), queue, tasks.Task{Data: map[string]any{"mail": h.secret}},
		event.Origin{Source: "//test", AuthType: event.AuthSystem, AuthID: "test"}); err != nil {
		h.Fatal(err)
	}
}

// run is flyerbase functions status ARGS, for this environment. Nothing that it prints may hold
// anything of an event.
func (h *seeHowFar) run(args ...string) (string, error) {
	h.Helper()
	type result struct {
		out string
		err error
	}
	done := make(chan result, 1)
	all := slices.Concat([]string{"status", "-nats", h.nats, "-project", h.scope.Project, "-env", h.scope.Env}, args)
	go func() {
		var out strings.Builder
		err := functionsCmd(all, &out)
		done <- result{out.String(), err}
	}()
	select {
	case r := <-done:
		if said := fmt.Sprint(r.out, r.err); strings.Contains(said, h.secret) || strings.Contains(said, "@example.com") || strings.Contains(said, "緑") {
			h.Errorf("status %q prints something of an event: %s", args, said)
		}
		return r.out, r.err
	case <-time.After(time.Minute):
		h.Fatalf("flyerbase functions status %s: no answer within a minute", strings.Join(args, " "))
		return "", nil
	}
}

func (h *seeHowFar) must(args ...string) string {
	h.Helper()
	out, err := h.run(args...)
	if err != nil {
		h.Fatalf("flyerbase functions status %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

// seeHowFarStatus is a function as -json prints it.
type seeHowFarStatus struct {
	Name          string  `json:"name"`
	Waiting       int     `json:"waiting"`
	Working       int     `json:"working"`
	Retried       int     `json:"retried"`
	LastFinished  *string `json:"lastFinished"`
	Failed        int     `json:"failed"`
	OldestWaiting *string `json:"oldestWaiting"`
	Dispatcher    bool    `json:"dispatcher"`
	ListensTo     string  `json:"listensTo"`
	TimeLimit     string  `json:"timeLimit"`
	Attempts      int     `json:"attempts"`
	AtOnce        int     `json:"atOnce"`
}

func (s seeHowFarStatus) counts() string {
	return fmt.Sprintf("waiting %d, working %d, retried %d, failed %d", s.Waiting, s.Working, s.Retried, s.Failed)
}

// at is a time that -json prints, or the zero time for none.
func (h *seeHowFar) at(field string, s *string) time.Time {
	h.Helper()
	if s == nil || *s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, *s)
	if err != nil || t.IsZero() {
		h.Fatalf("%s is %q, want a time in RFC 3339: %v", field, *s, err)
	}
	return t
}

// list is every function, by name, as -json prints them.
func (h *seeHowFar) list(args ...string) map[string]seeHowFarStatus {
	h.Helper()
	out := h.must(append([]string{"-json"}, args...)...)
	return h.parseList(out)
}

func (h *seeHowFar) parseList(out string) map[string]seeHowFarStatus {
	h.Helper()
	var list []seeHowFarStatus
	if err := json.Unmarshal([]byte(out), &list); err != nil || list == nil {
		h.Fatalf("status -json prints %q, want a JSON array: %v", out, err)
	}
	by := map[string]seeHowFarStatus{}
	for _, s := range list {
		if _, twice := by[s.Name]; twice {
			h.Fatalf("status -json has %s twice:\n%s", s.Name, out)
		}
		by[s.Name] = s
	}
	return by
}

// one is a function as -json prints it alone.
func (h *seeHowFar) one(name string) seeHowFarStatus {
	h.Helper()
	out := h.must("-json", name)
	var s seeHowFarStatus
	if err := json.Unmarshal([]byte(out), &s); err != nil {
		h.Fatalf("status -json %s prints %q, want a JSON object: %v", name, out, err)
	}
	if s.Name != name {
		h.Fatalf("status -json %s prints the name %q", name, s.Name)
	}
	return s
}

// until waits, but not for ever, and then shows what the command printed.
func (h *seeHowFar) until(what string, is func() bool) {
	h.Helper()
	for end := time.Now().Add(30 * time.Second); !is(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			out, err := h.run()
			js, jerr := h.run("-json")
			h.Fatalf("after 30s: not %s. The command prints\n%s%v\n%s%v", what, out, err, js, jerr)
		}
	}
}

// names is the names of a list, sorted.
func seeHowFarNames(by map[string]seeHowFarStatus) []string {
	return slices.Sorted(maps.Keys(by))
}

func (h *seeHowFar) sameNames(by map[string]seeHowFarStatus, want ...string) {
	h.Helper()
	slices.Sort(want)
	if got := seeHowFarNames(by); !slices.Equal(got, want) {
		h.Fatalf("status lists %q, want %q", got, want)
	}
}

// seeHowFarWordIn says whether a name stands in a text as a whole, not as part of another.
func seeHowFarWordIn(text, word string) bool {
	return regexp.MustCompile(`(^|[^a-zA-Z0-9_-])` + regexp.QuoteMeta(word) + `($|[^a-zA-Z0-9_-])`).MatchString(text)
}

// lineOf is the only line of a list that names the function.
func (h *seeHowFar) lineOf(out, name string) string {
	h.Helper()
	var lines []string
	for line := range strings.SplitSeq(out, "\n") {
		if seeHowFarWordIn(line, name) {
			lines = append(lines, line)
		}
	}
	if len(lines) != 1 {
		h.Fatalf("status prints %d lines with %s, want 1:\n%s", len(lines), name, out)
	}
	return lines[0]
}

// seeHowFarTokens is the words and numbers of a line.
func seeHowFarTokens(line string) []string {
	return strings.FieldsFunc(line, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune(",;:()[]|=/", r)
	})
}

// shows checks that a line has each of these numbers or words.
func (h *seeHowFar) shows(line string, what ...string) {
	h.Helper()
	tokens := seeHowFarTokens(line)
	for _, w := range what {
		if !slices.Contains(tokens, w) {
			h.Errorf("the line %q doesn't show %s", line, w)
		}
	}
}

func seeHowFarDemo(h *seeHowFar) {
	mail := h.function("fn-mail", "orders/{id}", 0, holding(3, 5))
	h.function("fn-welcome", "people/{id}", http.StatusBadRequest, nil)
	h.function("fn-thumbnails", "", http.StatusOK, map[string]any{"queue": "thumbnails"})
	h.dispatcher()
	h.writes("orders", 5)
	h.write("people", false)
	h.enqueue("thumbnails")
	h.enqueue("thumbnails")
	time.Sleep(time.Second) // what follows can't wait for the command, which may not be there yet
	ages := regexp.MustCompile(`\b\d+(\.\d+)?(ns|µs|us|ms|s|m|h)(\d+(\.\d+)?(ns|µs|us|ms|s|m|h))*\b`)
	times := regexp.MustCompile(`\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:?\d{2})?`)
	show := func(args ...string) (string, error) {
		out, err := h.run(args...)
		said := times.ReplaceAllString(out, "<time>")
		said = ages.ReplaceAllString(said, "<age>")
		said = strings.NewReplacer(h.scope.Project, "demo", h.scope.Env, "dev").Replace(said)
		fmt.Printf("$ %s\n%s", strings.Join(append([]string{"flyerbase functions status"}, args...), " "), said)
		if err != nil {
			fmt.Printf("error: %v\n", err)
		}
		fmt.Println()
		return out, err
	}
	out, err := show()
	if err != nil {
		h.Fatal("flyerbase functions status doesn't print how far the functions are")
	}
	h.shows(h.lineOf(out, "fn-mail"), "2", "3")
	h.lineOf(out, "fn-thumbnails")
	h.shows(h.lineOf(out, "fn-welcome"), "1")
	one, err := show(mail.name)
	if err != nil || !seeHowFarWordIn(one, "fn-mail") || seeHowFarWordIn(one, "fn-thumbnails") {
		h.Fatal("flyerbase functions status fn-mail doesn't print that function alone")
	}
	h.shows(one, "5", "3")
}

// seeHowFarCounts: what waits, what a function works on, what was tried before, what it finished
// and what failed, for each function.
func seeHowFarCounts(h *seeHowFar) {
	behindAtOnce, behindWaits := 2+rand.IntN(3), 1+rand.IntN(4)
	behind := h.function(seeHowFarName(), "orders/{id}", 0, holding(behindAtOnce, 3))
	doneN := 1 + rand.IntN(3)
	done := h.function(seeHowFarName(), "receipts/{id}", http.StatusOK, nil)
	refusedN := 1 + rand.IntN(4)
	refused := h.function(seeHowFarName(), "people/{id}", http.StatusUnprocessableEntity, nil)
	retriedN := 2 + rand.IntN(3)
	retriedMarked := 1 + rand.IntN(retriedN)
	retried := h.function(seeHowFarName(), "stock/{id}", 0, holding(10, 4))
	idle := h.function(seeHowFarName(), "idle/{id}", http.StatusOK, nil)
	h.dispatcher()

	for _, s := range h.list() {
		if s.Waiting+s.Working+s.Retried+s.Failed != 0 || s.LastFinished != nil && *s.LastFinished != "" || !s.Dispatcher {
			h.Fatalf("before any event, %s has %s, last finished %v, dispatcher %v", s.Name, s.counts(), s.LastFinished, s.Dispatcher)
		}
	}
	// The line for an idle function changes when it finishes a delivery,
	// even though every counter goes back to zero.
	beforeDelivery := strings.Join(strings.Fields(h.lineOf(h.must(), done.name)), " ")
	start := time.Now()
	h.writes("orders", behindAtOnce+behindWaits)
	h.writes("receipts", doneN)
	h.writes("people", refusedN)
	marks := make([]bool, retriedN)
	for i := range retriedMarked {
		marks[i] = true
	}
	rand.Shuffle(len(marks), func(i, j int) { marks[i], marks[j] = marks[j], marks[i] })
	for _, m := range marks {
		h.write("stock", m)
	}
	want := map[string]seeHowFarStatus{
		behind.name:  {Waiting: behindWaits, Working: behindAtOnce},
		done.name:    {},
		refused.name: {Failed: refusedN},
		retried.name: {Working: retriedN, Retried: retriedMarked},
		idle.name:    {},
	}
	var by map[string]seeHowFarStatus
	h.until("the counts of every function", func() bool {
		by = h.list()
		for name, w := range want {
			if g := by[name]; g.counts() != w.counts() {
				return false
			}
		}
		return len(done.deliveries()) == doneN
	})
	h.sameNames(by, behind.name, done.name, refused.name, retried.name, idle.name)
	for name, s := range by {
		if !s.Dispatcher {
			h.Errorf("%s: no dispatcher, while one runs", name)
		}
	}
	if at := h.at("lastFinished", by[done.name].LastFinished); at.Before(start.Truncate(time.Second)) || at.After(time.Now().Add(time.Second)) {
		h.Errorf("%s last finished one at %v, want after %v", done.name, at, start)
	}
	for _, fn := range []*seeHowFarFunction{behind, retried, idle} {
		if at := h.at("lastFinished", by[fn.name].LastFinished); !at.IsZero() {
			h.Errorf("%s has finished none, but status says it last finished one at %v", fn.name, at)
		}
	}
	if at := h.at("oldestWaiting", by[behind.name].OldestWaiting); at.IsZero() {
		h.Errorf("%s has %d events waiting, but no oldest", behind.name, behindWaits)
	}
	for _, fn := range []*seeHowFarFunction{done, refused, retried, idle} {
		if at := h.at("oldestWaiting", by[fn.name].OldestWaiting); !at.IsZero() {
			h.Errorf("nothing waits for %s, but status says the oldest is from %v", fn.name, at)
		}
	}

	out := h.must()
	h.shows(h.lineOf(out, behind.name), strconv.Itoa(behindWaits), strconv.Itoa(behindAtOnce))
	h.shows(h.lineOf(out, refused.name), strconv.Itoa(refusedN))
	h.shows(h.lineOf(out, retried.name), strconv.Itoa(retriedN), strconv.Itoa(retriedMarked))
	afterDelivery := strings.Join(strings.Fields(h.lineOf(out, done.name)), " ")
	if beforeDelivery == afterDelivery {
		h.Errorf("no change in the text for %s after completing work: %s", done.name, afterDelivery)
	}
	h.lineOf(out, idle.name)
	finished := h.at("lastFinished", by[done.name].LastFinished).Truncate(time.Second)
	// Allow reports with only second precision. A fresh report of an idle
	// function should preserve the completion time, even in a new second.
	time.Sleep(1100 * time.Millisecond)
	for _, snapshot := range []seeHowFarStatus{h.list()[done.name], h.one(done.name)} {
		later := h.at("lastFinished", snapshot.LastFinished).Truncate(time.Second)
		if !later.Equal(finished) {
			h.Errorf("last finish moved from %s to %s while idle", finished, later)
		}
	}

	// One function alone says the same.
	for name, w := range want {
		if g := h.one(name); g.counts() != w.counts() || !g.Dispatcher {
			h.Errorf("status -json %s has %s, dispatcher %v; want %s", name, g.counts(), g.Dispatcher, w.counts())
		}
	}
	h.shows(h.must(behind.name), strconv.Itoa(behindWaits), strconv.Itoa(behindAtOnce))
}

// seeHowFarOldest: the oldest event that waits is the one written first of those that the
// function hasn't got yet.
func seeHowFarOldest(h *seeHowFar) {
	fn := h.function(seeHowFarName(), "orders/{id}", 0, holding(1, 3))
	h.dispatcher()
	h.write("orders", false)
	h.until("the first event on its way", func() bool { s := h.list()[fn.name]; return s.Working == 1 && s.Waiting == 0 })
	if at := h.at("oldestWaiting", h.list()[fn.name].OldestWaiting); !at.IsZero() {
		h.Errorf("nothing waits, but status says the oldest is from %v", at)
	}
	time.Sleep(1100 * time.Millisecond)
	before := time.Now()
	h.write("orders", false)
	after := time.Now()
	time.Sleep(1100 * time.Millisecond)
	h.writes("orders", 1+rand.IntN(3))
	var s seeHowFarStatus
	h.until("events waiting", func() bool { s = h.list()[fn.name]; return s.Working == 1 && s.Waiting >= 2 })
	for _, got := range []seeHowFarStatus{s, h.one(fn.name)} {
		at := h.at("oldestWaiting", got.OldestWaiting)
		if at.Before(before.Truncate(time.Second)) || at.After(after) {
			h.Errorf("the oldest event that waits was written between %v and %v, status says at %v", before, after, at)
		}
	}
	h.mu.Lock()
	release := h.holds[0]
	h.mu.Unlock()
	release()
	h.until("nothing waiting", func() bool { s = h.list()[fn.name]; return s.Working == 0 && s.Waiting == 0 })
	if at := h.at("oldestWaiting", s.OldestWaiting); !at.IsZero() {
		h.Errorf("nothing waits any more, but status says the oldest is from %v", at)
	}
}

// seeHowFarOne: one function with what it listens to, its time limit, how often it is tried
// and how many run at once.
func seeHowFarOne(h *seeHowFar) {
	collection, other, queue := seeHowFarWord(), seeHowFarWord()+"x", seeHowFarWord()+"_"+seeHowFarWord()
	limit := time.Duration(40+rand.IntN(56)) * time.Second
	attempts, atOnce := 2+rand.IntN(8), 11+rand.IntN(20)
	fn := h.function(seeHowFarName(), collection+"/{id}", http.StatusOK,
		map[string]any{"timeout": limit.String(), "maxDeliver": attempts, "concurrency": atOnce})
	plain := h.function(seeHowFarName(), other+"/{id}", http.StatusOK, nil)
	queued := h.function(seeHowFarName(), "", http.StatusOK, map[string]any{"queue": queue, "maxDeliver": 1 + attempts})
	h.dispatcher()
	h.writes(collection, 2)
	h.until("both delivered", func() bool { return len(fn.deliveries()) == 2 })

	s := h.one(fn.name)
	if !strings.Contains(s.ListensTo, collection) || strings.Contains(s.ListensTo, other) {
		h.Errorf("%s listens to %s, status says %q", fn.name, collection, s.ListensTo)
	}
	if s.TimeLimit != limit.String() || s.Attempts != attempts || s.AtOnce != atOnce {
		h.Errorf("%s: time limit %q, attempts %d, at once %d; want %s, %d, %d", fn.name, s.TimeLimit, s.Attempts, s.AtOnce, limit, attempts, atOnce)
	}
	if !s.Dispatcher || s.counts() != (seeHowFarStatus{}).counts() {
		h.Errorf("%s: %s, dispatcher %v", fn.name, s.counts(), s.Dispatcher)
	}
	p := h.one(plain.name)
	if !strings.Contains(p.ListensTo, other) || p.TimeLimit != "30s" || p.Attempts != 5 || p.AtOnce != 20 {
		h.Errorf("%s has the dispatcher's defaults: listens to %s, 30s, 5 attempts, 20 at once; status says %q, %q, %d, %d",
			plain.name, other, p.ListensTo, p.TimeLimit, p.Attempts, p.AtOnce)
	}
	q := h.one(queued.name)
	if !strings.Contains(q.ListensTo, queue) || q.Attempts != 1+attempts {
		h.Errorf("%s listens to the queue %s and tries %d times; status says %q, %d", queued.name, queue, 1+attempts, q.ListensTo, q.Attempts)
	}

	out := h.must(fn.name)
	if !strings.Contains(out, collection) || seeHowFarWordIn(out, plain.name) || seeHowFarWordIn(out, queued.name) {
		h.Errorf("status %s prints another function, or not what it listens to:\n%s", fn.name, out)
	}
	h.shows(out, limit.String(), strconv.Itoa(attempts), strconv.Itoa(atOnce))
	out = h.must(plain.name)
	h.shows(out, "30s", "5", "20")
}

// seeHowFarFailOver: -fail-over N ends with an error if more than N events wait for a function.
func seeHowFarFailOver(h *seeHowFar) {
	a := h.function(seeHowFarName(), "orders/{id}", http.StatusOK, nil)
	b := h.function(seeHowFarName(), "stock/{id}", http.StatusOK, nil)
	h.dispatcher()()
	aWaits := 1 + rand.IntN(3)
	bWaits := aWaits + 2 + rand.IntN(3)
	h.writes("orders", aWaits)
	h.writes("stock", bWaits)
	h.until("events waiting", func() bool {
		by := h.list()
		return by[a.name].Waiting == aWaits && by[b.name].Waiting == bWaits
	})
	over := func(n int, args ...string) (string, error) {
		return h.run(append([]string{"-fail-over", strconv.Itoa(n)}, args...)...)
	}

	h.must() // without -fail-over, however many wait
	for _, n := range []int{bWaits, bWaits + 1 + rand.IntN(200)} {
		if out, err := over(n); err != nil {
			h.Errorf("-fail-over %d, with %d and %d waiting: %v", n, aWaits, bWaits, err)
		} else {
			h.lineOf(out, a.name)
			h.lineOf(out, b.name)
		}
	}
	out, err := over(bWaits - 1)
	if err == nil || !strings.Contains(err.Error(), b.name) || strings.Contains(err.Error(), a.name) {
		h.Errorf("-fail-over %d, with %d waiting for %s and %d for %s: the error is %v, want one that names %s alone",
			bWaits-1, bWaits, b.name, aWaits, a.name, err, b.name)
	}
	h.lineOf(out, a.name)
	h.lineOf(out, b.name)
	if _, err := over(aWaits - 1); err == nil || !strings.Contains(err.Error(), a.name) || !strings.Contains(err.Error(), b.name) {
		h.Errorf("-fail-over %d, with %d and %d waiting: the error is %v, want one that names both", aWaits-1, aWaits, bWaits, err)
	}
	out, err = over(bWaits-1, "-json")
	if err == nil {
		h.Errorf("-json -fail-over %d, with %d waiting: no error", bWaits-1, bWaits)
	}
	h.sameNames(h.parseList(out), a.name, b.name)

	// For one function, only its own count matters.
	if _, err := over(aWaits, a.name); err != nil {
		h.Errorf("-fail-over %d %s, with %d waiting: %v", aWaits, a.name, aWaits, err)
	}
	if _, err := over(aWaits-1, a.name); err == nil || !strings.Contains(err.Error(), a.name) {
		h.Errorf("-fail-over %d %s, with %d waiting: the error is %v", aWaits-1, a.name, aWaits, err)
	}
	if _, err := over(bWaits-1, a.name); err != nil {
		h.Errorf("-fail-over %d %s, with %d waiting for it: %v", bWaits-1, a.name, aWaits, err)
	}
	if _, err := h.run("-fail-over", "many"); err == nil {
		h.Error("-fail-over many: no error")
	}
}

// seeHowFarNoDispatcher: a function whose events nobody hands out is marked so.
func seeHowFarNoDispatcher(h *seeHowFar) {
	a := h.function(seeHowFarName(), "orders/{id}", http.StatusOK, nil)
	b := h.function(seeHowFarName(), "", http.StatusOK, map[string]any{"queue": seeHowFarWord()})
	stop := h.dispatcher()
	runs := func(want bool) func() bool {
		return func() bool {
			by := h.list()
			return by[a.name].Dispatcher == want && by[b.name].Dispatcher == want && h.one(a.name).Dispatcher == want
		}
	}
	h.until("a dispatcher for both", runs(true))
	out := h.must()
	for _, fn := range []*seeHowFarFunction{a, b} {
		if line := h.lineOf(out, fn.name); strings.Contains(strings.ToLower(line), "no dispatcher") {
			h.Errorf("a dispatcher runs, and status says %q", line)
		}
	}
	stop()
	h.until("no dispatcher for either", runs(false))
	out = h.must()
	for _, fn := range []*seeHowFarFunction{a, b} {
		if line := h.lineOf(out, fn.name); !strings.Contains(strings.ToLower(line), "no dispatcher") {
			h.Errorf("no dispatcher runs, and status says %q", line)
		}
	}
	if one := h.must(a.name); !strings.Contains(strings.ToLower(one), "no dispatcher") {
		h.Errorf("no dispatcher runs, and status %s says\n%s", a.name, one)
	}
	h.dispatcher()
	h.until("a dispatcher for both again", runs(true))
}

// seeHowFarNone: an environment without functions says so.
func seeHowFarNone(h *seeHowFar) {
	h.dispatcher()
	out := h.must()
	if !strings.Contains(strings.ToLower(out), "no functions") {
		h.Errorf("an environment without functions: status prints %q", out)
	}
	if by := h.list(); len(by) != 0 {
		h.Errorf("status -json lists %q", seeHowFarNames(by))
	}
	if out, err := h.run("fn-" + seeHowFarWord()); err == nil {
		h.Errorf("a function in an environment without any: no error, and\n%s", out)
	}
}

// seeHowFarUnknown: a name that isn't there is an error that says which names there are.
func seeHowFarUnknown(h *seeHowFar) {
	a := h.function(seeHowFarName(), "orders/{id}", http.StatusOK, nil)
	b := h.function(seeHowFarName(), "", http.StatusOK, map[string]any{"queue": seeHowFarWord()})
	h.dispatcher()
	h.projection()
	missing := seeHowFarName()
	for _, name := range []string{missing, a.name + "x", a.name[:len(a.name)-1], "projection-g1"} {
		out, err := h.run(name)
		if err == nil || !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), a.name) || !strings.Contains(err.Error(), b.name) {
			h.Errorf("status %q: the error is %v, want one that names it, %s and %s", name, err, a.name, b.name)
		}
		if name == missing && err != nil && strings.Contains(err.Error(), "projection-g1") {
			h.Errorf("status %q: the error names projection-g1 as a function: %v", name, err)
		}
		if seeHowFarWordIn(out, a.name) || seeHowFarWordIn(out, b.name) {
			h.Errorf("status %q prints\n%s", name, out)
		}
	}
	for _, name := range []string{"", " ", "*", ">", "fn-*", a.name + ".>", a.name + " ", " " + a.name, strings.ToUpper(a.name), "fn-grün", "../" + a.name, a.name + "\n"} {
		out, err := h.run(name)
		if err == nil {
			h.Errorf("status %q: no error", name)
		}
		if seeHowFarWordIn(out, a.name) || seeHowFarWordIn(out, b.name) {
			h.Errorf("status %q prints\n%s", name, out)
		}
	}
	h.sameNames(h.list(), a.name, b.name)
}

// projection is a durable consumer of the documents, as the projection keeps one: it is no function.
func (h *seeHowFar) projection() {
	h.Helper()
	if _, err := h.js.CreateOrUpdateConsumer(h.Context(), h.log.Logs[0].Shard.Stream(), jetstream.ConsumerConfig{
		Durable: "projection-g1", AckPolicy: jetstream.AckAllPolicy, DeliverPolicy: jetstream.DeliverAllPolicy, MaxAckPending: 20000, AckWait: 30 * time.Second,
	}); err != nil {
		h.Fatal(err)
	}
}

// seeHowFarOnlyFunctions: only this environment's functions are listed, and nothing else that reads
// its events.
func seeHowFarOnlyFunctions(h *seeHowFar) {
	shared := seeHowFarName()
	a := h.function(shared, "orders/{id}", http.StatusOK, nil)
	b := h.function(seeHowFarName(), "stock/{id}", http.StatusOK, nil)
	h.projection()
	other := h.in(h.scope.Project, h.scope.Env+"-x", 1)
	oa := other.function(shared, "orders/{id}", http.StatusOK, nil)
	oz := other.function(seeHowFarName(), "orders/{id}", http.StatusOK, nil)
	other.projection()
	other.dispatcher()()
	h.dispatcher()()
	aWaits := 1 + rand.IntN(3)
	oWaits := aWaits + 1 + rand.IntN(3)
	h.writes("orders", aWaits)
	other.writes("orders", oWaits)
	h.until("events waiting in both", func() bool {
		return h.list()[a.name].Waiting == aWaits && other.list()[oa.name].Waiting == oWaits
	})
	by := h.list()
	h.sameNames(by, a.name, b.name)
	if by[b.name].Waiting != 0 {
		h.Errorf("%s: %s, want nothing waiting", b.name, by[b.name].counts())
	}
	o := other.list()
	other.sameNames(o, oa.name, oz.name)
	if o[oz.name].Waiting != oWaits {
		h.Errorf("%s in the other environment: %s, want %d waiting", oz.name, o[oz.name].counts(), oWaits)
	}
	out := h.must()
	if strings.Contains(out, "projection") || seeHowFarWordIn(out, oz.name) {
		h.Errorf("status prints what is no function of this environment:\n%s", out)
	}
	h.shows(h.lineOf(out, a.name), strconv.Itoa(aWaits))
	if s := h.one(a.name); s.Waiting != aWaits {
		h.Errorf("status -json %s: %s, want %d waiting", a.name, s.counts(), aWaits)
	}
}

// seeHowFarQueuesAndSchedules: task queues and schedules are in the list as well.
func seeHowFarQueuesAndSchedules(h *seeHowFar) {
	queue := seeHowFarWord()
	docs := h.function(seeHowFarName(), "orders/{id}", http.StatusOK, nil)
	queued := h.function(seeHowFarName(), "", http.StatusOK, map[string]any{"queue": queue})
	scheduled := h.function(seeHowFarName(), "", http.StatusOK, map[string]any{"schedule": map[string]any{"every": "1h"}})
	h.dispatcher()()
	tasksN, docsN := 1+rand.IntN(4), 1+rand.IntN(4)
	beforeTask := time.Now()
	h.enqueue(queue)
	afterTask := time.Now()
	for i := 1; i < tasksN; i++ {
		h.enqueue(queue)
	}
	h.writes("orders", docsN)
	var by map[string]seeHowFarStatus
	h.until("tasks and events waiting", func() bool {
		by = h.list()
		return by[queued.name].Waiting == tasksN && by[docs.name].Waiting == docsN
	})
	h.sameNames(by, docs.name, queued.name, scheduled.name)
	for _, snapshot := range []seeHowFarStatus{by[queued.name], h.one(queued.name)} {
		oldest := h.at("oldestWaiting", snapshot.OldestWaiting)
		if oldest.Before(beforeTask.Truncate(time.Second)) || oldest.After(afterTask) {
			h.Errorf("oldest task time %v, want first enqueue between %v and %v", oldest, beforeTask, afterTask)
		}
	}
	out := h.must()
	h.shows(h.lineOf(out, queued.name), strconv.Itoa(tasksN))
	h.lineOf(out, scheduled.name)
	if s := h.one(queued.name); s.Waiting != tasksN || !strings.Contains(s.ListensTo, queue) {
		h.Errorf("status -json %s: %s, listens to %q; want %d waiting, on %s", queued.name, s.counts(), s.ListensTo, tasksN, queue)
	}
	if s := h.one(scheduled.name); s.ListensTo == "" {
		h.Errorf("status -json %s doesn't say what it listens to", scheduled.name)
	}
}

// seeHowFarShards: a function of a database with shards is one function.
func seeHowFarShards(h *seeHowFar) {
	a := h.function(seeHowFarName(), "orders/{id}", http.StatusOK, nil)
	b := h.function(seeHowFarName(), "stock/{id}", http.StatusOK, nil)
	refused := h.function(seeHowFarName(), "people/{id}", http.StatusBadRequest, nil)
	stop := h.dispatcher()
	refusedN := 2 + rand.IntN(4)
	h.writes("people", refusedN)
	h.until("every event of the refused failed", func() bool { return h.list()[refused.name].Failed == refusedN })
	stop()
	aN, bN := 3+rand.IntN(5), 1+rand.IntN(3)
	h.writes("orders", aN)
	h.writes("stock", bN)
	var by map[string]seeHowFarStatus
	h.until("events waiting", func() bool {
		by = h.list()
		return by[a.name].Waiting == aN && by[b.name].Waiting == bN
	})
	h.sameNames(by, a.name, b.name, refused.name)
	if s := h.one(a.name); s.Waiting != aN {
		h.Errorf("status -json %s: %s, want %d waiting", a.name, s.counts(), aN)
	}
	out := h.must()
	h.shows(h.lineOf(out, a.name), strconv.Itoa(aN))
	h.shows(h.lineOf(out, refused.name), strconv.Itoa(refusedN))
	if strings.Contains(out, "_s0") || strings.Contains(out, "_s1") {
		h.Errorf("status prints the shards as functions:\n%s", out)
	}
	if _, err := h.run(a.name); err != nil {
		h.Errorf("status %s: %v", a.name, err)
	}
}

// seeHowFarState is what a dispatcher reads: the durable consumers and the streams.
func (h *seeHowFar) state() string {
	h.Helper()
	var lines []string
	names := h.js.StreamNames(h.Context())
	for name := range names.Name() {
		s, err := h.js.Stream(h.Context(), name)
		if err != nil {
			h.Fatal(err)
		}
		st := s.CachedInfo().State
		lines = append(lines, fmt.Sprintf("stream %s: %d messages, last %d", name, st.Msgs, st.LastSeq))
		consumers := s.ListConsumers(h.Context())
		for c := range consumers.Info() {
			if c.Config.Durable == "" {
				continue
			}
			lines = append(lines, fmt.Sprintf("  %s: pending %d, on its way %d, redelivered %d, delivered %d, acked %d",
				c.Name, c.NumPending, c.NumAckPending, c.NumRedelivered, c.Delivered.Stream, c.AckFloor.Stream))
		}
		if err := consumers.Err(); err != nil {
			h.Fatal(err)
		}
	}
	if err := names.Err(); err != nil {
		h.Fatal(err)
	}
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}

// seeHowFarReadsOnly: the command takes no event away and starts nothing.
func seeHowFarReadsOnly(h *seeHowFar) {
	queue := seeHowFarWord()
	docs := h.function(seeHowFarName(), "orders/{id}", http.StatusOK, nil)
	queued := h.function(seeHowFarName(), "", http.StatusOK, map[string]any{"queue": queue})
	scheduled := h.function(seeHowFarName(), "", http.StatusOK, map[string]any{"schedule": map[string]any{"every": "1h"}})
	h.dispatcher()()
	docsN, tasksN := 2+rand.IntN(4), 1+rand.IntN(3)
	h.writes("orders", docsN)
	for range tasksN {
		h.enqueue(queue)
	}
	h.until("events waiting", func() bool {
		by := h.list()
		return by[docs.name].Waiting == docsN && by[queued.name].Waiting == tasksN
	})
	before := h.state()
	for range 2 {
		h.must()
		h.list()
		for _, fn := range []*seeHowFarFunction{docs, queued, scheduled} {
			h.must(fn.name)
			h.one(fn.name)
		}
		if _, err := h.run("-fail-over", "0"); err == nil {
			h.Error("-fail-over 0 with events waiting: no error")
		}
	}
	if after := h.state(); after != before {
		h.Fatalf("status changed what the dispatcher reads. Before:\n%s\nAfter:\n%s", before, after)
	}
	if len(scheduled.deliveries()) != 0 {
		h.Errorf("status started %s", scheduled.name)
	}

	// Each event comes to its function once, as if nobody had looked.
	h.dispatcher()
	h.until("every event delivered", func() bool {
		return len(docs.deliveries()) >= docsN && len(queued.deliveries()) >= tasksN
	})
	time.Sleep(300 * time.Millisecond)
	for fn, n := range map[*seeHowFarFunction]int{docs: docsN, queued: tasksN} {
		got := fn.deliveries()
		ids := map[string]bool{}
		for _, d := range got {
			ids[d.id] = true
			if d.attempt != "1" {
				h.Errorf("%s got %s at attempt %s, after status looked at it", fn.name, d.id, d.attempt)
			}
		}
		if len(got) != n || len(ids) != n {
			h.Errorf("%s got %d deliveries of %d events, want each of %d once", fn.name, len(got), len(ids), n)
		}
	}
	if len(scheduled.deliveries()) != 0 {
		h.Errorf("status started %s", scheduled.name)
	}
}

// The first waiting document need not be in the first shard. Put one in
// each shard in a known order, then add a different number of later events.
func seeHowFarShardAge(h *seeHowFar) {
	coll := seeHowFarWord()
	fn := h.function(seeHowFarName(), coll+"/{id}", http.StatusOK, nil)
	h.dispatcher()()
	paths := make([]string, h.log.N())
	prefix := coll + "/" + h.secret + "-" + seeHowFarWord()
	for i := 0; i < 1000 && slices.Contains(paths, ""); i++ {
		path := prefix + strconv.Itoa(i)
		k, err := subject.ShardOf(path, h.log.N())
		if err != nil {
			h.Fatal(err)
		}
		paths[k] = path
	}
	if slices.Contains(paths, "") {
		h.Fatalf("could not choose a document for every shard")
	}
	first := 1 + rand.IntN(len(paths)-2)
	before := time.Now()
	h.writePath(paths[first], false)
	after := time.Now()
	time.Sleep(1100 * time.Millisecond)
	for i, path := range paths {
		if i != first {
			h.writePath(path, false)
		}
	}
	extra := 1 + rand.IntN(4)
	h.writes(coll, extra)
	n := len(paths) + extra
	for _, got := range []seeHowFarStatus{h.list()[fn.name], h.one(fn.name)} {
		at := h.at("oldestWaiting", got.OldestWaiting)
		if got.Waiting != n || at.Before(before.Truncate(time.Second)) || at.After(after) {
			h.Errorf("got %d waiting with oldest %s, want %d across all shards with oldest between %s and %s", got.Waiting, at, n, before, after)
		}
	}
	if _, err := h.run("-fail-over", strconv.Itoa(n-1), fn.name); err == nil || !strings.Contains(err.Error(), fn.name) {
		h.Errorf("all shards together exceed the threshold, got %v", err)
	}
}
