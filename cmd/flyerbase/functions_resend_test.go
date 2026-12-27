package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net"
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

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/tasks"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// These tests have what an environment has: a NATS server, the dispatcher's own program with its
// file of triggers, and functions that answer as a test wants. They go by what the command
// prints and by what the functions get.

// TestFailures runs each of them with an environment of its own. The dispatcher is built once.
func TestFailures(t *testing.T) {
	program := filepath.Join(t.TempDir(), "flyerbase-dispatcher")
	if out, err := exec.Command("go", "build", "-ldflags=-s -w", "-buildvcs=false", "-o", program, "../flyerbase-dispatcher").CombinedOutput(); err != nil {
		t.Fatalf("building the dispatcher: %v\n%s", err, out)
	}
	// The demo runs alone, so that what is printed meanwhile is the demo's.
	t.Run("demo", func(t *testing.T) { failuresDemo(newFailures(t, program, 1)) })
	t.Parallel()
	for _, test := range []struct {
		name string
		run  func(*failures)
	}{
		{"listed", failuresListed},
		{"shown", failuresShown},
		{"same-event", failuresSameEvent},
		{"on-its-way", failuresOnTheirWay},
		{"again", failuresAgain},
		{"refused", failuresRefused},
		{"function-gone", failuresFunctionGone},
		{"all-of-one", failuresAllOfOne},
		{"from-before", failuresFromBefore},
		{"settings", failuresSettings},
		{"in-order", failuresInOrder},
		{"changed", failuresChanged},
		{"elsewhere", failuresElsewhere},
		{"at-once", failuresAtOnce},
		{"apart", failuresApart},
		{"restart", failuresRestart},
		{"killed", failuresKilled},
		{"shards", failuresShards},
		{"schedule", failuresSchedule},
		{"kept", failuresKept},
		{"help", failuresHelp},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			shards := 1
			if test.name == "shards" {
				shards = 2
			}
			test.run(newFailures(t, program, shards))
		})
	}
}

// failures is an environment and the command.
type failures struct {
	*testing.T
	program string // the dispatcher
	nats    string
	js      jetstream.JetStream
	scope   subject.Scope
	log     *commitlog.Sharded
	secret  string // is in every event, and may be in nothing that is printed but one event
	file    string // the dispatcher's triggers
	extra   int    // how many random bytes an event has beside the rest

	mu       sync.Mutex
	triggers map[string]map[string]any
}

// newFailures makes one whose database has that many shards.
func newFailures(t *testing.T, program string, shards int) *failures {
	t.Helper()
	nc, js := testenv.NATS(t)
	f := &failures{T: t, program: program, nats: nc.ConnectedUrl(), js: js}
	return f.in("p-"+failuresWord(), "e-"+failuresWord(), shards)
}

// in is another environment on the same NATS server.
func (f *failures) in(project, env string, shards int) *failures {
	f.Helper()
	o := &failures{T: f.T, program: f.program, nats: f.nats, js: f.js, triggers: map[string]map[string]any{},
		file: filepath.Join(f.TempDir(), "triggers.json"), secret: "secret" + failuresWord(),
		scope: subject.Scope{Project: project, Env: env, Database: "default"}}
	var err error
	if o.log, err = commitlog.NewSharded(f.js, o.scope, shards, 0, 0); err != nil {
		f.Fatal(err)
	}
	if err := o.log.Ensure(f.Context(), 1); err != nil {
		f.Fatal(err)
	}
	return o
}

func failuresWord() string {
	b := make([]byte, 6)
	for i := range b {
		b[i] = "abcdefghijklmnopqrstuvwxyz"[rand.IntN(26)]
	}
	return string(b)
}

// function is one that events are delivered to.
type failuresFunction struct {
	name string
	url  string

	mu     sync.Mutex
	got    []failuresDelivery
	first  []func(http.ResponseWriter) // what it answers to the next ones, and only then
	status int
	slow   time.Duration
	hold   chan struct{} // it answers once this is closed
	now    int           // requests that wait for an answer
	most   int           // the most of them at one time
}

type failuresDelivery struct {
	header http.Header
	body   string
	at     time.Time
}

func (d failuresDelivery) id() string { return d.header.Get("Ce-Id") }

func (fn *failuresFunction) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	fn.mu.Lock()
	fn.got = append(fn.got, failuresDelivery{r.Header.Clone(), string(body), time.Now()})
	fn.now++
	fn.most = max(fn.most, fn.now)
	status, slow, hold := fn.status, fn.slow, fn.hold
	answer := func(w http.ResponseWriter) { w.WriteHeader(status) }
	if len(fn.first) > 0 {
		answer, fn.first = fn.first[0], fn.first[1:]
	}
	fn.mu.Unlock()
	defer func() { fn.mu.Lock(); fn.now--; fn.mu.Unlock() }()
	if hold != nil {
		select {
		case <-hold:
		case <-r.Context().Done():
			return
		}
	}
	time.Sleep(slow)
	answer(w)
}

// answers is what the function answers from now on.
func (fn *failuresFunction) answers(status int) {
	fn.mu.Lock()
	defer fn.mu.Unlock()
	fn.status = status
}

// holds lets the function answer nothing until the returned func is called.
func (fn *failuresFunction) holds(t testing.TB) (answer func()) {
	hold := make(chan struct{})
	fn.mu.Lock()
	fn.hold = hold
	fn.mu.Unlock()
	answer = sync.OnceFunc(func() {
		fn.mu.Lock()
		fn.hold = nil
		fn.mu.Unlock()
		close(hold)
	})
	t.Cleanup(answer)
	return answer
}

func (fn *failuresFunction) deliveries() []failuresDelivery {
	fn.mu.Lock()
	defer fn.mu.Unlock()
	return slices.Clone(fn.got)
}

// function makes one that answers status, with a trigger for the documents of a pattern.
func (f *failures) function(name, pattern string, status int, settings map[string]any) *failuresFunction {
	f.Helper()
	fn := &failuresFunction{name: name, status: status}
	srv := httptest.NewServer(fn)
	f.Cleanup(srv.Close)
	fn.url = srv.URL
	trigger := map[string]any{"name": name, "url": srv.URL, "maxDeliver": 1, "backoff": []string{"20ms"}, "timeout": "20s",
		"startAt": time.Now().Add(-time.Second)}
	if pattern != "" {
		filter, err := f.scope.DocumentPattern(pattern)
		if err != nil {
			f.Fatal(err)
		}
		trigger["stream"], trigger["filter"] = f.scope.Stream(), filter
	}
	maps.Copy(trigger, settings)
	f.trigger(name, trigger)
	return fn
}

// trigger puts one into the dispatcher's file, or takes it out.
func (f *failures) trigger(name string, is map[string]any) {
	f.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.triggers[name] = is; is == nil {
		delete(f.triggers, name)
	}
	list := []map[string]any{}
	for _, name := range slices.Sorted(maps.Keys(f.triggers)) {
		list = append(list, f.triggers[name])
	}
	b, err := json.Marshal(map[string]any{"triggers": list})
	if err != nil {
		f.Fatal(err)
	}
	if err := os.WriteFile(f.file+".new", b, 0o600); err != nil {
		f.Fatal(err)
	}
	if err := os.Rename(f.file+".new", f.file); err != nil {
		f.Fatal(err)
	}
}

// failuresSettled is how long after its consumer a trigger may take until everything about it is there,
// or gone.
const failuresSettled = 200 * time.Millisecond

// dispatcher starts one more. The returned func ends it as Kubernetes ends a pod.
func (f *failures) dispatcher(args ...string) (stop func()) {
	f.Helper()
	stop, _ = f.starts(args...)
	return stop
}

// starts does that too, and its second func ends the dispatcher as a machine that goes off does.
func (f *failures) starts(args ...string) (stop, kill func()) {
	f.Helper()
	cmd := exec.Command(f.program, append([]string{"-addr", "127.0.0.1:0", "-nats", f.nats, "-project", f.scope.Project, "-env", f.scope.Env,
		"-config", f.file, "-poll", "30ms", "-shards", strconv.Itoa(f.log.N())}, args...)...)
	var said bytes.Buffer
	cmd.Stdout, cmd.Stderr = &said, &said
	if err := cmd.Start(); err != nil {
		f.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	killed := false
	kill = func() {
		killed = true
		_ = cmd.Process.Kill()
		f.Logf("the dispatcher ended with %v", <-ended)
	}
	stop = sync.OnceFunc(func() {
		if !killed {
			_ = cmd.Process.Signal(syscall.SIGTERM)
			select {
			case err := <-ended:
				if err != nil {
					f.Errorf("the dispatcher ended with %v", err)
				}
			case <-time.After(30 * time.Second):
				_ = cmd.Process.Kill()
				f.Errorf("the dispatcher didn't end within 30 seconds, and then with %v", <-ended)
			}
		}
		if strings.Contains(said.String(), f.secret) {
			f.Error("the dispatcher's log has something of an event")
		}
		if f.Failed() {
			f.Logf("the dispatcher said:\n%s", said.String())
		}
	})
	f.Cleanup(stop)
	f.until("a dispatcher with every trigger", func() bool { return f.runs(f.names()...) })
	time.Sleep(failuresSettled)
	return stop, kill
}

// names is every trigger that the dispatcher should have.
func (f *failures) names() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Collect(maps.Keys(f.triggers))
}

// runs says whether the dispatcher has taken up each of these triggers.
func (f *failures) runs(names ...string) bool {
	f.Helper()
	streams := []string{subject.EnvStream(f.scope.Project, f.scope.Env, "TASKS"), subject.EnvStream(f.scope.Project, f.scope.Env, "SCHEDULES")}
	for _, l := range f.log.Logs {
		streams = append(streams, l.Shard.Stream())
	}
	for _, name := range names {
		if !slices.ContainsFunc(streams, func(stream string) bool {
			_, err := f.js.Consumer(f.Context(), stream, name)
			if err != nil {
				_, err = f.js.Consumer(f.Context(), stream, name+"_s1") // the last shard's
			}
			return err == nil
		}) {
			return false
		}
	}
	return true
}

// write puts a document's event into the log.
func (f *failures) write(path string, hops int) *event.Event {
	f.Helper()
	doc := map[string]any{"mail": f.secret + "@example.com", "n": rand.IntN(1e6), "words": "grün, 緑"}
	if f.extra > 0 {
		b := make([]byte, f.extra)
		for i := range b {
			b[i] = byte(rand.IntN(256))
		}
		doc["file"] = base64.StdEncoding.EncodeToString(b)
	}
	ev, err := event.New(event.DocumentCreated, "documents/"+path, event.Origin{Source: "//test/" + failuresWord(), AuthType: event.AuthUser, AuthID: failuresWord(),
		TraceParent: "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"}, event.DocumentData{New: doc})
	if err != nil {
		f.Fatal(err)
	}
	if hops > 0 {
		ev.Hops, ev.CausationID = hops, event.NewID()
	}
	if _, err := f.log.Append(f.Context(), path, commitlog.Any, ev); err != nil {
		f.Fatal(err)
	}
	return ev
}

// path is a new document's of a collection. It has the secret in it, too.
func (f *failures) path(collection string) string {
	return collection + "/" + f.secret + "-" + failuresWord()
}

// run is flyerbase functions COMMAND ARGS.
func (f *failures) run(command string, args ...string) (string, error) {
	f.Helper()
	var out strings.Builder
	err := functionsCmd(slices.Concat([]string{command, "-nats", f.nats, "-project", f.scope.Project, "-env", f.scope.Env}, args), &out)
	one := command == "failed" && len(args) > 0 && !strings.HasPrefix(args[len(args)-1], "-") && !slices.Contains(args, "-function")
	if all := fmt.Sprint(out.String(), err); !one && strings.Contains(all, f.secret) {
		f.Errorf("%s %v prints something of an event: %s", command, args, all)
	}
	return out.String(), err
}

func (f *failures) must(command string, args ...string) string {
	f.Helper()
	out, err := f.run(command, args...)
	if err != nil {
		f.Fatalf("flyerbase functions %s %s: %v", command, strings.Join(args, " "), err)
	}
	return out
}

// failure is one as the command prints it for programs.
type failure struct {
	ID        string          `json:"id"`
	Function  string          `json:"function"`
	FailedAt  time.Time       `json:"failedAt"`
	Reason    string          `json:"reason"`
	Status    *int            `json:"status"`
	Attempts  int             `json:"attempts"`
	SentAgain bool            `json:"sentAgain"`
	Event     json.RawMessage `json:"event"`
}

func (x failure) status() int {
	if x.Status == nil {
		return 0
	}
	return *x.Status
}

// list is every failure, or those of one function.
func (f *failures) list(function string) []failure {
	f.Helper()
	args := []string{"-json"}
	if function != "" {
		args = append(args, "-function", function)
	}
	out := f.must("failed", args...)
	var list []failure
	if err := json.Unmarshal([]byte(out), &list); err != nil || list == nil {
		f.Fatalf("failed %v prints %q, want a JSON array: %v", args, out, err)
	}
	return list
}

// until waits for something that takes a moment.
func (f *failures) until(what string, is func() bool) {
	f.Helper()
	f.within(20*time.Second, what, is)
}

// within waits for something that may take longer.
func (f *failures) within(long time.Duration, what string, is func() bool) {
	f.Helper()
	for end := time.Now().Add(long); !is(); time.Sleep(15 * time.Millisecond) {
		if time.Now().After(end) {
			out, err := f.run("failed")
			f.Fatalf("after %s: not %s. The list is\n%s%v", long, what, out, err)
		}
	}
}

// failed waits until a function has n failures, and returns them.
func (f *failures) failed(fn *failuresFunction, n int) []failure {
	f.Helper()
	var list []failure
	f.until(fmt.Sprintf("%d failures of %s", n, fn.name), func() bool { list = f.list(fn.name); return len(list) == n })
	return list
}

// one is the only failure of a function.
func (f *failures) one(fn *failuresFunction) failure {
	f.Helper()
	return f.failed(fn, 1)[0]
}

// gets waits until a function got n deliveries in all.
func (f *failures) gets(fn *failuresFunction, n int) []failuresDelivery {
	f.Helper()
	f.until(fmt.Sprintf("%d deliveries to %s", n, fn.name), func() bool { return len(fn.deliveries()) >= n })
	return fn.deliveries()
}

// quiet checks that a function has got n deliveries, and gets no more for a while.
func (f *failures) quiet(fn *failuresFunction, n int, why string) {
	f.Helper()
	time.Sleep(250 * time.Millisecond)
	if got := len(fn.deliveries()); got != n {
		f.Errorf("%s got %d deliveries, want %d: %s", fn.name, got, n, why)
	}
}

// enqueue puts a task into a queue.
func (f *failures) enqueue(queue string) tasks.Enqueued {
	f.Helper()
	env := tasks.Env{JS: f.js, Project: f.scope.Project, Env: f.scope.Env}
	if err := env.Ensure(f.Context()); err != nil {
		f.Fatal(err)
	}
	put, err := env.Enqueue(f.Context(), queue, tasks.Task{ID: f.secret + "-" + failuresWord(), Data: map[string]any{"mail": f.secret}},
		event.Origin{Source: "//test", AuthType: event.AuthSystem, AuthID: "test"})
	if err != nil {
		f.Fatal(err)
	}
	return put
}

// raw puts something into the log that is no event.
func (f *failures) raw(path, body string) {
	f.Helper()
	to, err := f.scope.Document(path)
	if err != nil {
		f.Fatal(err)
	}
	if _, err := f.js.Publish(f.Context(), to, []byte(body)); err != nil {
		f.Fatal(err)
	}
}

func failuresListed(f *failures) {
	const documents, odd = "orders/{id}", "odd/{id}"
	mail := f.function("fn-mail", documents, http.StatusUnprocessableEntity, nil)
	extra := f.function("fn-mail-copy", documents, http.StatusServiceUnavailable, map[string]any{"maxDeliver": 3})
	stock := f.function("stock", documents, 0, map[string]any{"maxDeliver": 2, "url": "http://127.0.0.1:1"}) // nobody is there
	fine := f.function("fn-fine", documents, http.StatusNoContent, nil)
	strange := f.function("fn-odd", odd, http.StatusOK, nil)
	thumbs := f.function("fn-thumbs", "", http.StatusBadRequest, map[string]any{"queue": "thumbs"})
	f.dispatcher()
	from := time.Now().Truncate(time.Second) // a time to the second will do
	f.write(f.path("orders"), 0)
	f.enqueue("thumbs")
	f.write(f.path("odd"), event.MaxHops)
	f.raw(f.path("odd"), "{"+f.secret)
	f.until("six failures", func() bool { return len(f.list("")) == 6 })
	time.Sleep(1100 * time.Millisecond) // so that the last one is the newest to the second, too
	f.write(f.path("orders"), 0)
	var all []failure
	f.until("nine failures", func() bool { all = f.list(""); return len(all) == 9 })

	type kind struct {
		function, reason string
		status, attempts int
	}
	got, ids := map[kind]int{}, map[string]bool{}
	for i, x := range all {
		k := kind{x.Function, x.Reason, x.status(), x.Attempts}
		if x.Reason == "unparseable" || x.Reason == "too-many-hops" {
			k.attempts = 0 // the function never saw these
		}
		got[k]++
		ids[x.ID] = true
		if x.ID == "" || strings.ContainsAny(x.ID, " \t\n") {
			f.Errorf("the id %q isn't one word", x.ID)
		}
		if x.FailedAt.Before(from) || x.FailedAt.After(time.Now()) || i > 0 && x.FailedAt.After(all[i-1].FailedAt) {
			f.Errorf("%s failed at %s: want a time after %s, and the newest first", x.Function, x.FailedAt, from)
		}
		if (x.Status == nil) != (k.status == 0) {
			f.Errorf("%s has the status %d in it, and got no answer", x.Function, k.status)
		}
		if x.SentAgain || x.Event != nil {
			f.Errorf("the list has %+v", x)
		}
	}
	if want := map[kind]int{
		{"fn-mail", "rejected", 422, 1}: 2, {"fn-mail-copy", "retries-exhausted", 503, 3}: 2, {"stock", "retries-exhausted", 0, 2}: 2,
		{"fn-thumbs", "rejected", 400, 1}: 1, {"fn-odd", "unparseable", 0, 0}: 1, {"fn-odd", "too-many-hops", 0, 0}: 1,
	}; !maps.Equal(got, want) || len(ids) != 9 {
		f.Errorf("the list has %v with %d ids, want %v with one each", got, len(ids), want)
	}
	if out := f.must("failed", "-json"); regexp.MustCompile(`"failedAt": *"[^"]*[^Z"]"`).MatchString(out) {
		f.Errorf("a time isn't in UTC: %s", out)
	}

	// For people: a line for each, in the same order.
	lines := failuresLines(f.must("failed"), all)
	if len(lines) != len(all) {
		f.Fatalf("the list for people has %d lines that begin with a failure's id, want %d:\n%s", len(lines), len(all), strings.Join(lines, ""))
	}
	for i, x := range all {
		if strings.Fields(lines[i])[0] != x.ID {
			f.Errorf("line %d of the list for people is %q, want the one of %s", i+1, lines[i], x.ID)
		}
		want := []string{x.Function, x.Reason}
		if x.Status != nil {
			want = append(want, strconv.Itoa(*x.Status))
		}
		if x.Reason != "unparseable" && x.Reason != "too-many-hops" {
			want = append(want, strconv.Itoa(x.Attempts))
		}
		for _, w := range want {
			if !failuresWordIn(strings.TrimPrefix(lines[i], x.ID), w) {
				f.Errorf("the list for people says %q, which doesn't have %q", lines[i], w)
			}
		}
		if !strings.Contains(lines[i], x.FailedAt.UTC().Format("2006-01-02T15:04:05")) || strings.Contains(lines[i], "sent again") {
			f.Errorf("the list for people says %q of what failed at %s", lines[i], x.FailedAt)
		}
	}

	// One function's only: fn-mail isn't fn-mail-copy.
	for _, fn := range []*failuresFunction{mail, extra, stock, strange, thumbs, fine} {
		var want []string
		for _, x := range all {
			if x.Function == fn.name {
				want = append(want, x.ID)
			}
		}
		var has []string
		for _, x := range f.list(fn.name) {
			has = append(has, x.ID)
		}
		if !slices.Equal(has, want) {
			f.Errorf("-function %s lists %v, want %v", fn.name, has, want)
		}
		people := failuresLines(f.must("failed", "-function", fn.name), all)
		if !slices.EqualFunc(people, want, func(line, id string) bool { return strings.Fields(line)[0] == id }) {
			f.Errorf("-function %s says %q, want %v", fn.name, people, want)
		}
	}
	if n := len(fine.deliveries()); n != 2 {
		f.Errorf("the function that works got %d events, want 2", n)
	}
	if out, err := functionsRun(f, "failed", "-env", "e-"+failuresWord()); err == nil {
		f.Errorf("an environment that isn't there has the failures %q", out)
	}
	if out, err := functionsRun(f, "failed", "-env", f.scope.Env, "-nats", "nats://127.0.0.1:1"); err == nil {
		f.Errorf("without a NATS server there are the failures %q", out)
	}
}

// failuresLines is the lines that begin with the id of a failure.
func failuresLines(out string, all []failure) []string {
	var lines []string
	for line := range strings.Lines(out) {
		if word := strings.Fields(line); len(word) > 0 && slices.ContainsFunc(all, func(x failure) bool { return x.ID == word[0] }) {
			lines = append(lines, line)
		}
	}
	return lines
}

// failuresWordIn says whether a text has a word, with a space or a sign around it.
func failuresWordIn(text, word string) bool {
	return regexp.MustCompile(`(^|[^\w-])` + regexp.QuoteMeta(word) + `([^\w-]|$)`).MatchString(text)
}

// functionsRun is flyerbase functions with other flags for where.
func functionsRun(f *failures, command string, args ...string) (string, error) {
	var out strings.Builder
	err := functionsCmd(slices.Concat([]string{command, "-nats", f.nats, "-project", f.scope.Project}, args), &out)
	return out.String(), err
}

func failuresShown(f *failures) {
	fn := f.function("fn-mail", "orders/{id}", http.StatusTeapot, nil)
	f.dispatcher()
	ev := f.write(f.path("orders"), 0)
	x := f.one(fn)
	first := x.ID
	want, err := json.Marshal(ev)
	if err != nil {
		f.Fatal(err)
	}
	var shown failure
	if out := f.must("failed", "-json", x.ID); json.Unmarshal([]byte(out), &shown) != nil || shown.ID != x.ID || shown.Function != "fn-mail" || shown.status() != http.StatusTeapot ||
		shown.Reason != "rejected" || shown.Attempts != 1 || !shown.FailedAt.Equal(x.FailedAt) || !failuresSameJSON(shown.Event, want) {
		f.Errorf("failed -json %s prints\n%s\nwant what the list has of it, and its event\n%s", x.ID, out, want)
	}
	out := f.must("failed", x.ID)
	for _, has := range []string{x.ID, "fn-mail", "rejected", "418", ev.ID, "documents/orders/" + f.secret, f.secret + "@example.com", "grün, 緑"} {
		if !strings.Contains(out, has) {
			f.Errorf("failed %s doesn't have %q:\n%s", x.ID, has, out)
		}
	}

	// What can't be read is shown as it is.
	const odd = "\"half\" of an {\n\tevent"
	f.raw(f.path("orders"), odd+f.secret)
	f.until("two failures", func() bool { return len(f.list("fn-mail")) == 2 })
	x = f.list("fn-mail")[0]
	var text string
	if out := f.must("failed", "-json", x.ID); json.Unmarshal([]byte(out), &shown) != nil || json.Unmarshal(shown.Event, &text) != nil || text != odd+f.secret {
		f.Errorf("failed -json %s prints\n%s\nwant the event %q as a text", x.ID, out, odd+f.secret)
	}
	if out := f.must("failed", x.ID); !strings.Contains(out, f.secret) || !strings.Contains(out, "of an {") {
		f.Errorf("failed %s doesn't have what came:\n%s", x.ID, out)
	}
	for _, command := range []string{"failed", "resend"} {
		if out, err := f.run(command, x.ID+"0nobody"); err == nil || !strings.Contains(err.Error(), x.ID+"0nobody") {
			f.Errorf("%s of an id that isn't there: %q, %v, want an error with the id", command, out, err)
		}
	}
	for _, args := range [][]string{{"resend"}, {"resend", "-function", ""}, {"resend", ""}, {"resend", "-function", "fn-mail", x.ID},
		{"failed", "-function", "fn-mail", x.ID}, {"resend", first, first}, {"failed", first, x.ID}, {"resend", "*"}, {"resend", ">"},
		{"failed", "-function", "*"}, {"failed", "-function", ">"}, {"failed", "-function", "fn-*"}, {"resend", "-function", "*"}, {"resend", "-function", ">"}, {"resend", "-function", "fn-*"}} {
		if out, err := f.run(args[0], args[1:]...); err == nil {
			f.Errorf("%q prints %q, want an error", args, out)
		}
	}
	f.quiet(fn, 1, "nothing was sent again")
}

func failuresSameJSON(a, b []byte) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && fmt.Sprint(x) == fmt.Sprint(y)
}

// failuresTraceparent is what a function's own telemetry goes on from.
var failuresTraceparent = regexp.MustCompile("^00-[0-9a-f]{32}-[0-9a-f]{16}-[0-9a-f]{2}$")

// same checks that an event came again as it was.
func (f *failures) same(first, again failuresDelivery) {
	f.Helper()
	if trace := again.header.Get("Traceparent"); !failuresTraceparent.MatchString(trace) {
		f.Errorf("the event came again with the traceparent %q, and the first time with %q", trace, first.header.Get("Traceparent"))
	}
	for _, d := range []*failuresDelivery{&first, &again} { // these are of a delivery, and not of the event
		d.header = d.header.Clone()
		d.header.Del("Traceparent")
		d.header.Del("Flyerbase-Delivery-Attempt")
	}
	if first.body != again.body || !maps.EqualFunc(first.header, again.header, slices.Equal) {
		f.Errorf("the event came again as\n%v\n%s\nand the first time as\n%v\n%s", again.header, again.body, first.header, first.body)
	}
}

func failuresSameEvent(f *failures) {
	mail := f.function("fn-mail", "orders/{id}", http.StatusInternalServerError, nil)
	stock := f.function("fn-stock", "orders/{id}", http.StatusBadRequest, nil)
	audit := f.function("fn-audit", "orders/{id}", http.StatusOK, nil)
	f.dispatcher()
	for n := range 3 {
		f.write(f.path("orders"), n) // each has more hops than the one before
	}
	before, others := f.failed(mail, 3), f.failed(stock, 3)
	f.gets(audit, 3)
	mail.answers(http.StatusOK)
	stock.answers(http.StatusOK)
	x := before[1]
	if out := f.must("resend", x.ID); !strings.Contains(out, x.ID) || !strings.Contains(out, "fn-mail") {
		f.Errorf("resend says %q, want what is sent, and to whom", out)
	}
	got := f.gets(mail, 4)
	first := slices.IndexFunc(got[:3], func(d failuresDelivery) bool { return d.id() == got[3].id() })
	if first < 0 {
		f.Fatalf("resend sent %v, which isn't one of the events that failed", got[3].header)
	}
	if a := got[3].header.Get("Flyerbase-Delivery-Attempt"); a != "1" {
		f.Errorf("the event that was sent again says it is attempt %q, want 1", a)
	}
	f.same(got[first], got[3])
	left := f.failed(mail, 2)
	if left[0].ID != before[0].ID || left[1].ID != before[2].ID {
		f.Errorf("%+v was sent again, and of %+v there is %+v left", x, before, left)
	}
	f.quiet(mail, 4, "one event was sent again, once")
	f.quiet(audit, 3, "it never failed")
	f.quiet(stock, 3, "it failed on the same event, and nobody sent that again")
	if now := f.list("fn-stock"); !slices.EqualFunc(now, others, func(a, b failure) bool { return a.ID == b.ID && !a.SentAgain }) {
		f.Errorf("fn-stock had the failures %+v, and has %+v now", others, now)
	}
	if out, err := f.run("resend", x.ID); err == nil || !strings.Contains(err.Error(), x.ID) {
		f.Errorf("resend of what the function has accepted: %q, %v, want an error with its id", out, err)
	}
}

func failuresOnTheirWay(f *failures) {
	fn := f.function("fn-mail", "orders/{id}", http.StatusConflict, nil)
	f.dispatcher()
	f.dispatcher() // as after any update, there are two. Whichever is asked knows it
	f.write(f.path("orders"), 0)
	f.write(f.path("orders"), 0)
	before := f.failed(fn, 2)
	fn.answers(http.StatusAccepted)
	answer := fn.holds(f)
	for ask := range 12 {
		i := 1 - ask/6
		x := before[i] // the older one first, and then the other, too
		if ask%6 == 0 {
			f.must("resend", x.ID)
			f.gets(fn, 4-i)
		}
		now := f.failed(fn, 2)
		if on := now[i]; on.ID != x.ID || !on.SentAgain || on.Reason != x.Reason || on.status() != x.status() || !on.FailedAt.Equal(x.FailedAt) {
			f.Errorf("what is on its way is listed as %+v, and was %+v", on, x)
		}
		if now[0].ID != before[0].ID || now[0].SentAgain != (i == 0) {
			f.Errorf("%s was sent again, and %+v is listed", x.ID, now[0])
		}
		for line := range strings.Lines(f.must("failed")) {
			if word := strings.Fields(line); len(word) > 0 && (word[0] == before[0].ID || word[0] == before[1].ID) && strings.Contains(line, "sent again") != (i == 0 || word[0] == x.ID) {
				f.Errorf("%s was sent again, and the list for people says %q", x.ID, line)
			}
		}
		if out := f.must("failed", x.ID); !strings.Contains(out, "sent again") {
			f.Errorf("failed %s doesn't say that it was sent again:\n%s", x.ID, out)
		}
		if out, err := f.run("resend", x.ID); err == nil || !strings.Contains(err.Error(), "sent again") || !strings.Contains(err.Error(), x.ID) {
			f.Errorf("resend of what is on its way: %q, %v, want an error with its id that says it was sent again", out, err)
		}
	}
	if out, err := f.run("resend", "-function", "fn-mail"); err == nil {
		f.Errorf("resend of a function whose failures are all on their way: %q, want an error", out)
	}
	f.quiet(fn, 4, "what is on its way isn't sent twice")
	answer()
	f.failed(fn, 0)
	f.quiet(fn, 4, "both were accepted")
}

func failuresAgain(f *failures) {
	defer failuresNewest(f)
	fn := f.function("fn-mail", "orders/{id}", http.StatusConflict, map[string]any{"maxDeliver": 2})
	stop := f.dispatcher()
	f.write(f.path("orders"), 0)
	x := f.one(fn)

	sent := 1
	for n, next := range []struct {
		status, attempts int
		reason           string
	}{
		{http.StatusServiceUnavailable, 2, "retries-exhausted"}, {http.StatusGone, 1, "rejected"}, {http.StatusGone, 1, "rejected"}, {http.StatusTooManyRequests, 2, "retries-exhausted"},
	} {
		if n == 2 { // nor does the next dispatcher send anything by itself
			stop()
			f.dispatcher()
		}
		fn.answers(next.status)
		f.must("resend", x.ID)
		sent += next.attempts
		f.gets(fn, sent)
		var now failure
		f.until("back on the list as a failure", func() bool { now = f.one(fn); return !now.SentAgain })
		if now.ID != x.ID || now.Reason != next.reason || now.status() != next.status || now.Attempts != next.attempts || now.FailedAt.Before(x.FailedAt) {
			f.Errorf("%+v failed again with %+v, and the list has %+v", x, next, now)
		}
		x = now
		f.quiet(fn, sent, "nothing is sent again by itself")
	}
	fn.answers(http.StatusOK)
	f.must("resend", x.ID)
	got := f.gets(fn, sent+1)
	for _, again := range got[1:] {
		f.same(got[0], again)
	}
	f.failed(fn, 0)
	f.quiet(fn, sent+1, "the function has accepted it")
}

// failuresNewest has two failures, of which the older one fails once more: then it is the newest.
func failuresNewest(f *failures) {
	fn := f.function("fn-stock", "stock/{id}", http.StatusConflict, nil)
	f.until("a trigger", func() bool { return f.runs("fn-stock") })
	time.Sleep(failuresSettled)
	f.write(f.path("stock"), 0)
	older := f.one(fn)
	f.write(f.path("stock"), 0)
	newer := f.failed(fn, 2)[0]
	time.Sleep(1100 * time.Millisecond) // so that the last one is the newest to the second, too
	fn.answers(http.StatusGone)
	f.must("resend", older.ID)
	f.gets(fn, 3)
	var list []failure
	f.until("back on the list", func() bool {
		list = f.failed(fn, 2)
		return !list[0].SentAgain && !list[1].SentAgain
	})
	if list[0].ID != older.ID || list[1].ID != newer.ID || !list[0].FailedAt.After(list[1].FailedAt) || list[0].status() != http.StatusGone {
		f.Errorf("%s failed again after %s, and the list has %+v, want the newest first", older.ID, newer.ID, list)
	}
	lines := failuresLines(f.must("failed", "-function", "fn-stock"), list)
	if len(lines) != 2 || strings.Fields(lines[0])[0] != older.ID {
		f.Errorf("%s failed again after %s, and the list for people is %q, want the newest first", older.ID, newer.ID, lines)
	}
}

func failuresRefused(f *failures) {
	fn := f.function("fn-mail", "orders/{id}", http.StatusOK, nil)
	f.dispatcher()
	f.raw(f.path("orders"), `"`+f.secret+`"`)
	f.write(f.path("orders"), event.MaxHops)
	f.write(f.path("orders"), event.MaxHops-1) // one that may go on
	f.gets(fn, 1)
	list := f.failed(fn, 2)
	for _, x := range list {
		if out, err := f.run("resend", x.ID); err == nil || !strings.Contains(err.Error(), x.ID) || !strings.Contains(err.Error(), x.Reason) {
			f.Errorf("resend of what is %s: %q, %v, want an error with its id and that reason", x.Reason, out, err)
		}
	}
	if out, err := f.run("resend", "-function", "fn-mail"); err == nil || !strings.Contains(out+err.Error(), list[0].ID) || !strings.Contains(out+err.Error(), list[1].ID) {
		f.Errorf("resend of a function whose failures all can't go: %q, %v, want an error, and both ids", out, err)
	}
	for _, x := range f.list("fn-mail") {
		if x.SentAgain {
			f.Errorf("%+v can't be sent again, and the list says that it was", x)
		}
	}
	f.quiet(fn, 1, "the others can't be sent again")
}

func failuresFunctionGone(f *failures) {
	fn := f.function("fn-mail", "orders/{id}", http.StatusConflict, nil)
	other := f.function("fn-stock", "orders/{id}", http.StatusOK, nil)
	stop := f.dispatcher()
	for range 3 {
		f.write(f.path("orders"), 0)
	}
	list := f.failed(fn, 3)
	// One of them has failed again since, and one was accepted.
	f.must("resend", list[1].ID)
	f.gets(fn, 4)
	settled := func(what string, n int) (left []failure) {
		f.Helper()
		f.until(what, func() bool {
			left = f.list("fn-mail")
			return len(left) == n && !slices.ContainsFunc(left, func(x failure) bool { return x.SentAgain })
		})
		return left
	}
	settled("back on the list", 3)
	fn.answers(http.StatusOK)
	f.must("resend", list[2].ID)
	settled("accepted", 2)

	gone := func() {
		f.Helper()
		for _, args := range [][]string{{list[1].ID}, {"-function", "fn-mail"}} {
			if out, err := f.run("resend", args...); err == nil || !strings.Contains(err.Error(), "fn-mail") {
				f.Errorf("resend %v without the function: %q, %v, want an error that names it", args, out, err)
			}
		}
		if slices.ContainsFunc(f.list("fn-mail"), func(x failure) bool { return x.SentAgain }) {
			f.Errorf("there was no function to go to, and the list says that something was sent again: %+v", f.list("fn-mail"))
		}
	}
	f.trigger("fn-mail", nil)
	f.until("gone", func() bool { return !f.runs("fn-mail") })
	time.Sleep(failuresSettled)
	gone()
	settled("both still there", 2)

	// It is back at another address, for the events that come from now on.
	moved := f.function("fn-mail", "orders/{id}", http.StatusOK, map[string]any{"startAt": time.Now()})
	f.until("back", func() bool { return f.runs("fn-mail") })
	f.quiet(moved, 0, "neither what was refused goes by itself later, nor what was sent again before")
	f.must("resend", list[0].ID)
	f.gets(moved, 1)
	if left := f.failed(moved, 1); left[0].ID != list[1].ID {
		f.Errorf("%s was sent again, and %s is left", list[0].ID, left[0].ID)
	}
	// It goes while no dispatcher runs, so the next one has never seen it.
	stop()
	f.trigger("fn-mail", nil)
	f.dispatcher()
	gone()
	settled("still there", 1)
	f.quiet(moved, 1, "the last one never went")
	f.quiet(fn, 5, "it isn't there any more")
	f.quiet(other, 3, "it never failed")
}

func failuresAllOfOne(f *failures) {
	fn := f.function("fn-mail", "orders/{id}", http.StatusConflict, nil)
	other := f.function("fn-stock", "orders/{id}", http.StatusConflict, nil)
	f.dispatcher()
	for range 5 {
		f.write(f.path("orders"), 0)
	}
	f.raw(f.path("orders"), "")
	f.write(f.path("orders"), event.MaxHops)
	var list, stuck []failure
	for _, x := range f.failed(fn, 7) {
		if x.Reason == "rejected" {
			list = append(list, x)
		} else {
			stuck = append(stuck, x)
		}
	}
	f.failed(other, 7)
	fn.answers(http.StatusOK)
	answer := fn.holds(f)
	f.must("resend", list[2].ID)
	f.gets(fn, 6)
	out, err := f.run("resend", "-function", "fn-mail")
	if err != nil {
		f.Errorf("resend of all, of which some go: %v", err)
	}
	for _, x := range slices.Concat(list, stuck) {
		if !failuresWordIn(out, x.ID) {
			f.Errorf("resend of all doesn't name %s, which goes, or can't:\n%s", x.ID, out)
		}
		if x.Reason != "rejected" && !strings.Contains(out, x.Reason) {
			f.Errorf("resend of all doesn't say that %s can't be sent again since it is %s:\n%s", x.ID, x.Reason, out)
		}
	}
	answer()
	got := f.gets(fn, 10)
	ids := map[string]int{}
	for _, d := range got {
		ids[d.id()]++
	}
	if len(ids) != 5 || slices.ContainsFunc(slices.Collect(maps.Values(ids)), func(n int) bool { return n != 2 }) {
		f.Errorf("the function got %v, want each of 5 events twice", ids)
	}
	left := f.failed(fn, 2)
	if left[0].ID != stuck[0].ID || left[1].ID != stuck[1].ID || left[0].SentAgain || left[1].SentAgain {
		f.Errorf("what can't be sent again is listed as %+v, and was %+v", left, stuck)
	}
	f.quiet(fn, 10, "each was sent again once")
	f.quiet(other, 5, "it was another function's failures that were sent again")
	if n := len(f.list("fn-stock")); n != 7 {
		f.Errorf("fn-stock has %d failures, want its 7", n)
	}
	for _, name := range []string{"fn-nobody", "*", ">", "fn-*"} {
		if out, err := f.run("resend", "-function", name); err == nil {
			f.Errorf("resend -function %s says %q, want an error", name, out)
		}
		if out, _ := f.run("failed", "-function", name); len(failuresLines(out, left)) != 0 {
			f.Errorf("failed -function %s says\n%s", name, out)
		}
	}
	f.quiet(other, 5, "nobody named fn-stock")
}

// failuresFromBefore has what the dispatcher left before anything could be sent again.
func failuresFromBefore(f *failures) {
	project, env := f.scope.Project, f.scope.Env
	prefix := "fb." + project + "." + env + ".dlq"
	if _, err := f.js.CreateStream(f.Context(), jetstream.StreamConfig{Name: subject.EnvStream(project, env, "DLQ"), Subjects: []string{prefix + ".>"},
		Storage: jetstream.FileStorage, Replicas: 1, MaxAge: 14 * 24 * time.Hour, Duplicates: 2 * time.Minute}); err != nil {
		f.Fatal(err)
	}
	type old struct {
		id  string
		seq string
	}
	leave := func(function, stream string, seq int, id string) old {
		ev, err := event.New(event.DocumentUpdated, "documents/"+f.path("orders"), event.Origin{Source: "//test", AuthType: event.AuthUser, AuthID: "alice"},
			event.DocumentData{New: map[string]any{"mail": f.secret}})
		if err != nil {
			f.Fatal(err)
		}
		if id != "" {
			ev.ID = id
		}
		m := nats.NewMsg(prefix + "." + function)
		if m.Data, err = json.Marshal(ev); err != nil {
			f.Fatal(err)
		}
		for k, v := range map[string]string{"Trigger": function, "Reason": "rejected", "Status": "404", "Attempts": "1", "Source-Stream": stream, "Source-Sequence": strconv.Itoa(seq)} {
			m.Header.Set("Flyerbase-"+k, v)
		}
		m.Header.Set(nats.MsgIdHdr, fmt.Sprintf("%s-%d", function, seq))
		if stream != f.scope.Stream() {
			m.Header.Del(nats.MsgIdHdr) // more than two minutes ago
		}
		if _, err := f.js.PublishMsgAsync(m); err != nil {
			f.Fatal(err)
		}
		return old{ev.ID, strconv.Itoa(seq)}
	}
	// The trigger was one of the storage before, and its sequence went over the same numbers.
	want := map[string]map[old]int{"fn-mail": {}, "fn-bulk": {}}
	first := leave("fn-mail", f.scope.Stream(), 4711, "")
	want["fn-mail"][first]++
	want["fn-mail"][leave("fn-mail", subject.EnvStream(project, env, "STORAGE"), 4711, "")]++
	want["fn-mail"][leave("fn-mail", f.scope.Stream(), 4712, first.id)]++ // the same event, once more
	const bulk = 1030
	for n := range bulk {
		want["fn-bulk"][leave("fn-bulk", f.scope.Stream(), 5000+n, "")]++
	}
	select {
	case <-f.js.PublishAsyncComplete():
	case <-time.After(30 * time.Second):
		f.Fatal("the old failures aren't stored after 30 seconds")
	}
	if n := len(f.list("")); n != bulk+3 {
		f.Errorf("before there is a new dispatcher the list has %d failures, want %d", n, bulk+3)
	}

	fast := map[string]any{"concurrency": 64}
	functions := []*failuresFunction{f.function("fn-mail", "orders/{id}", http.StatusOK, fast), f.function("fn-bulk", "orders/{id}", http.StatusOK, fast)}
	f.dispatcher()
	all := f.list("")
	ids := map[string]bool{}
	for _, x := range all {
		ids[x.ID] = true
		if x.Reason != "rejected" || x.status() != 404 || x.Attempts != 1 || time.Since(x.FailedAt) > time.Minute {
			f.Errorf("the list has %+v of a failure from before", x)
		}
	}
	if len(all) != bulk+3 || len(ids) != bulk+3 {
		f.Fatalf("the list has %d failures with %d ids, want %d", len(all), len(ids), bulk+3)
	}
	f.quiet(functions[0], 0, "nothing is sent again by itself")
	for _, fn := range functions {
		f.must("resend", "-function", fn.name)
		f.failed(fn, 0)
		got := map[old]int{}
		for _, d := range fn.deliveries() {
			got[old{d.id(), d.header.Get("Flyerbase-Stream-Sequence")}]++
		}
		if !maps.Equal(got, want[fn.name]) {
			f.Errorf("%s got %d events, some with another id or place on their stream than they had, or not once. want %d", fn.name, len(got), len(want[fn.name]))
		}
	}
}

// failuresSettings has functions that need their settings: what comes again keeps to them.
func failuresSettings(f *failures) {
	two := f.function("fn-two", "orders/{id}", http.StatusConflict, map[string]any{"concurrency": 2})
	row := f.function("fn-row", "orders/{id}", http.StatusConflict, map[string]any{"ordered": true})
	rate := f.function("fn-rate", "orders/{id}", http.StatusConflict, map[string]any{"rateLimit": 5})
	tries := f.function("fn-tries", "orders/{id}", http.StatusBadGateway, map[string]any{"maxDeliver": 3, "backoff": []string{"20ms", "700ms"}})
	late := f.function("fn-late", "orders/{id}", http.StatusOK, map[string]any{"timeout": "150ms"})
	late.slow = 400 * time.Millisecond
	f.dispatcher()
	const n = 10
	for range n {
		f.write(f.path("orders"), 0)
	}
	for fn, had := range map[*failuresFunction]int{two: n, row: n, rate: n, tries: 3 * n, late: n} {
		f.failed(fn, n)
		if got := len(fn.deliveries()); got != had {
			f.Fatalf("%s got %d deliveries before anything was sent again, want %d", fn.name, got, had)
		}
	}
	for _, fn := range []*failuresFunction{two, row} {
		fn.mu.Lock()
		fn.status, fn.slow, fn.most = http.StatusOK, 30*time.Millisecond, 0
		fn.mu.Unlock()
	}
	rate.answers(http.StatusOK)
	for _, fn := range []*failuresFunction{two, row, rate} {
		f.must("resend", "-function", fn.name)
	}
	f.must("resend", f.list("fn-late")[0].ID)
	x := f.list("fn-tries")[0]
	f.must("resend", x.ID)
	f.gets(tries, 3*n+2)
	time.Sleep(50 * time.Millisecond)
	if between := f.list("fn-tries"); len(tries.deliveries()) != 3*n+2 || len(between) != n || between[0].ID != x.ID || !between[0].SentAgain {
		f.Errorf("between its second try and its last %+v is listed as %+v", x, between)
	}

	f.failed(two, 0)
	f.failed(row, 0)
	if two.most > 2 {
		f.Errorf("%d events at one time were sent again to a function that takes 2", two.most)
	}
	if row.most > 1 {
		f.Errorf("%d events at one time were sent again to a function that takes them one by one", row.most)
	}
	inOrder := row.deliveries()
	for i := range n {
		if a, b := inOrder[i].id(), inOrder[n+i].id(); a != b {
			f.Errorf("event %d in the log was sent again out of order", i)
		}
	}
	f.failed(rate, 0)
	if again := rate.deliveries()[n:]; again[n-1].at.Sub(again[0].at) < 700*time.Millisecond {
		f.Errorf("a function that takes 5 a second got %d within %s", n, again[n-1].at.Sub(again[0].at))
	}
	again := f.gets(tries, 3*n+3)[3*n:]
	for i, d := range again {
		if a := d.header.Get("Flyerbase-Delivery-Attempt"); a != strconv.Itoa(i+1) {
			f.Errorf("try %d says it is attempt %s", i+1, a)
		}
	}
	if wait := again[2].at.Sub(again[1].at); wait < 650*time.Millisecond {
		f.Errorf("the third try came %s after the second, want the 700 ms of the trigger", wait)
	}
	for _, fn := range []*failuresFunction{tries, late} {
		f.until("failed again", func() bool {
			list := f.failed(fn, n)
			x = list[0]
			return !slices.ContainsFunc(list, func(x failure) bool { return x.SentAgain })
		})
		if want := map[*failuresFunction]failure{tries: {Attempts: 3, Status: new(int)}, late: {Attempts: 1}}[fn]; x.Reason != "retries-exhausted" || x.Attempts != want.Attempts || (x.Status == nil) != (want.Status == nil) {
			f.Errorf("%s failed again as %+v", fn.name, x)
		}
	}
	f.quiet(tries, 3*n+3, "after its tries it waits for somebody")
}

// failuresInOrder has a function that takes one event after the other. Whatever happens to one, the
// next one waits, also where two dispatchers run.
func failuresInOrder(f *failures) {
	fn := f.function("fn-row", "orders/{id}", http.StatusConflict, map[string]any{"ordered": true, "maxDeliver": 3})
	f.dispatcher()
	f.dispatcher()
	const n = 5
	for range n {
		f.write(f.path("orders"), 0)
	}
	f.failed(fn, n)
	fn.mu.Lock()
	fn.status, fn.most = http.StatusOK, 0
	fn.first = []func(http.ResponseWriter){
		func(w http.ResponseWriter) { w.WriteHeader(http.StatusOK) },
		func(w http.ResponseWriter) { w.WriteHeader(http.StatusBadGateway) },
		func(w http.ResponseWriter) { // it says itself how long to wait
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
		},
	}
	fn.mu.Unlock()
	f.must("resend", "-function", "fn-row")
	f.failed(fn, 0)
	got := fn.deliveries()
	var ids, want []string
	for i, d := range got[:n] {
		want = append(want, d.id())
		if i == 1 { // its first try, and one after each of the two that went wrong
			want = append(want, d.id(), d.id())
		}
	}
	for _, d := range got[n:] {
		ids = append(ids, d.id())
	}
	if !slices.Equal(ids, want) || fn.most != 1 {
		f.Errorf("a function that takes its events in order got %q again, %d at one time, want %q one by one", ids, fn.most, want)
	} else if wait := got[n+3].at.Sub(got[n+2].at); wait < 950*time.Millisecond {
		f.Errorf("the function said to wait for a second, and got the event again after %s", wait)
	}
}

// failuresChanged has a function that gets another address and other settings, as with every release.
func failuresChanged(f *failures) {
	start := time.Now().Add(-time.Second)
	was := f.function("fn-mail", "orders/{id}", http.StatusConflict, map[string]any{"startAt": start})
	f.dispatcher()
	f.write(f.path("orders"), 0)
	x := f.one(was)
	is := f.function("fn-mail", "orders/{id}", http.StatusServiceUnavailable, map[string]any{"startAt": start, "maxDeliver": 3})
	time.Sleep(failuresSettled)
	f.write(f.path("orders"), 0)
	f.gets(is, 3)
	f.failed(is, 2)
	time.Sleep(failuresSettled)
	f.must("resend", x.ID)
	got := f.gets(is, 6)
	if id := was.deliveries()[0].id(); got[3].id() != id || got[5].id() != id {
		f.Errorf("the function got %v, want the event %s again", got[3].header, id)
	}
	var list []failure
	f.until("failed again", func() bool {
		list = f.failed(is, 2)
		return !slices.ContainsFunc(list, func(x failure) bool { return x.SentAgain })
	})
	if now := list[0]; now.ID != x.ID || now.Attempts != 3 || now.status() != http.StatusServiceUnavailable || now.Reason != "retries-exhausted" {
		f.Errorf("%+v was sent to the function as it is now, and is listed as %+v", x, now)
	}
	f.quiet(is, 6, "its three tries are over")
	f.quiet(was, 1, "nothing goes where the function was before")
}

// failuresElsewhere has the same function in three environments of one server. What is done in one
// is nothing to the others.
func failuresElsewhere(f *failures) {
	places := []*failures{f, f.in(f.scope.Project, "e-"+failuresWord(), 1), f.in("p-"+failuresWord(), f.scope.Env, 1)}
	var fns []*failuresFunction
	var ids []string
	for _, p := range places {
		fn := p.function("fn-mail", "orders/{id}", http.StatusConflict, nil)
		p.dispatcher()
		p.write("orders/1", 0) // at the same place of each log
		fns, ids = append(fns, fn), append(ids, p.one(fn).ID)
	}
	same := func(when string, sent int) {
		f.Helper()
		for i, p := range places {
			if list := p.list(""); len(list) != 1 || list[0].ID != ids[i] || list[0].SentAgain != (i == sent) {
				f.Errorf("%s: environment %d has %+v, want %s", when, i, list, ids[i])
			}
		}
	}
	same("before", -1)
	for i, p := range places[:2] {
		fns[i].answers(http.StatusOK)
		answer := fns[i].holds(f)
		p.must("resend", ids[i])
		p.gets(fns[i], 2)
		if i == 0 {
			same("one is on its way", 0)
		}
		answer()
		p.failed(fns[i], 0)
	}
	p := places[2]
	if list := p.list(""); len(list) != 1 || list[0].ID != ids[2] || list[0].SentAgain {
		f.Errorf("two other environments sent theirs again, and this one has %+v", list)
	}
	p.trigger("fn-mail", nil)
	p.until("gone", func() bool { return !p.runs("fn-mail") })
	time.Sleep(failuresSettled)
	if out, err := p.run("resend", ids[2]); err == nil || !strings.Contains(err.Error(), "fn-mail") {
		f.Errorf("resend without the function, which others have: %q, %v, want an error that names it", out, err)
	}
	for i, n := range []int{2, 2, 1} {
		places[i].quiet(fns[i], n, "each sent its own again")
	}
}

// failuresAtOnce has several people who send the same again.
func failuresAtOnce(f *failures) {
	fn := f.function("fn-mail", "orders/{id}", http.StatusConflict, nil)
	f.dispatcher()
	const n = 12
	for range n {
		f.write(f.path("orders"), 0)
	}
	list := f.failed(fn, n)
	fn.answers(http.StatusOK)
	atOnce := func(times int, args ...string) (went int) {
		start, errs := make(chan struct{}), make(chan error, times)
		for range times {
			go func() {
				<-start
				errs <- functionsCmd(slices.Concat([]string{"resend", "-nats", f.nats, "-project", f.scope.Project, "-env", f.scope.Env}, args), io.Discard)
			}()
		}
		close(start)
		for range times {
			if <-errs == nil {
				went++
			}
		}
		return went
	}
	answer := fn.holds(f)
	if went := atOnce(8, list[0].ID); went != 1 {
		f.Errorf("one failure was sent again by %d of 8 at once, want 1", went)
	}
	f.gets(fn, n+1)
	f.quiet(fn, n+1, "it was sent again once")
	answer()
	f.failed(fn, n-1)
	if went := atOnce(4, "-function", "fn-mail"); went < 1 {
		f.Error("4 at once sent all again, and none could")
	}
	f.failed(fn, 0)
	f.quiet(fn, 2*n, "each was sent again once")
	ids := map[string]int{}
	for _, d := range fn.deliveries() {
		ids[d.id()]++
	}
	for id, times := range ids {
		if times != 2 {
			f.Errorf("event %s came %d times, want 2", id, times)
		}
	}
}

// failuresLine is a way to the NATS server on which nobody is first. Once it is told to, it holds back
// what each of its clients says until all of them have said something, or, if one has nothing to say, for
// a moment.
type failuresLine struct {
	url string

	mu      sync.Mutex
	clients int  // how many there are, or will be
	missing int  // of these, how many aren't there yet
	level   bool // nobody is first
	waiting int
	round   chan struct{}
}

// line is one to f's server, for so many clients.
func (f *failures) line(clients int, level bool) *failuresLine {
	f.Helper()
	at, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { _ = at.Close() })
	l := &failuresLine{url: "nats://" + at.Addr().String(), clients: clients, missing: clients, level: level, round: make(chan struct{})}
	to := strings.TrimPrefix(f.nats, "nats://")
	go func() {
		for {
			client, err := at.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("tcp", to)
			if err != nil {
				_ = client.Close()
				continue
			}
			l.mu.Lock()
			l.missing--
			l.mu.Unlock()
			go func() {
				_, _ = io.Copy(client, server)
				_ = client.Close()
			}()
			go l.says(client, server)
		}
	}()
	return l
}

func (l *failuresLine) says(client, server net.Conn) {
	b := make([]byte, 1<<16)
	for {
		n, err := client.Read(b)
		if l.isLevel() && err == nil && n < len(b) { // what it says in two pieces counts once
			_ = client.SetReadDeadline(time.Now().Add(5 * time.Millisecond))
			more, _ := client.Read(b[n:])
			n += more
			_ = client.SetReadDeadline(time.Time{})
		}
		if n > 0 {
			l.wait()
			_, _ = server.Write(b[:n])
		}
		if err != nil {
			l.mu.Lock()
			l.clients--
			l.release()
			l.mu.Unlock()
			_ = server.Close()
			return
		}
	}
}

func (l *failuresLine) isLevel() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.level
}

func (l *failuresLine) wait() {
	l.mu.Lock()
	if !l.level {
		l.mu.Unlock()
		return
	}
	round, patience := l.round, 100*time.Millisecond
	if l.missing > 0 {
		patience = 10 * time.Second
	}
	l.waiting++
	l.release()
	l.mu.Unlock()
	select {
	case <-round:
	case <-time.After(patience):
		l.mu.Lock()
		if l.round == round {
			l.waiting = l.clients
			l.release()
		}
		l.mu.Unlock()
	}
}

// release lets them all go if nobody is missing. Its caller has the lock.
func (l *failuresLine) release() {
	if l.waiting >= l.clients {
		close(l.round)
		l.round, l.waiting = make(chan struct{}), 0
	}
}

// failuresApart has several people who send the same again from machines of their own, and dispatchers on
// several nodes. None knows of the others but by the server, and what they ask of that is there at the same
// moment.
func failuresApart(f *failures) {
	fn := f.function("fn-mail", "orders/{id}", http.StatusConflict, nil)
	nodes := f.line(2, false)
	direct := f.nats
	f.nats = nodes.url
	f.dispatcher()
	f.dispatcher()
	f.nats = direct
	const n, people = 6, 3
	for range n {
		f.write(f.path("orders"), 0)
	}
	list := f.failed(fn, n)
	fn.answers(http.StatusOK)
	answer := fn.holds(f)
	self, err := os.Executable()
	if err != nil {
		f.Fatal(err)
	}
	// People at first, and then the dispatchers.
	for i, x := range list[:4] {
		went, said := make(chan bool, people), make(chan string, people)
		line := f.line(people, true)
		nodes.mu.Lock()
		nodes.level = i > 1
		nodes.mu.Unlock()
		for range people {
			go func() {
				if i > 1 {
					out, err := functionsRun(f, "resend", "-env", f.scope.Env, x.ID)
					said <- fmt.Sprint(out, err)
					went <- err == nil
					return
				}
				cmd := exec.CommandContext(f.Context(), self)
				cmd.Env = append(os.Environ(), "GORACE=atexit_sleep_ms=0",
					failuresArgs+"="+strings.Join([]string{"resend", "-nats", line.url, "-project", f.scope.Project, "-env", f.scope.Env, x.ID}, "\n"))
				out, err := cmd.CombinedOutput()
				said <- string(out)
				went <- err == nil
			}()
		}
		sent, all := 0, ""
		for range people {
			all += <-said + "\n"
			if <-went {
				sent++
			}
		}
		if sent != 1 {
			f.Errorf("%d people who know nothing of each other sent %s again at the same moment, and %d could, want 1:\n%s", people, x.ID, sent, all)
		}
	}
	nodes.mu.Lock()
	nodes.level = false
	nodes.mu.Unlock()
	answer()
	f.failed(fn, n-4)
	f.quiet(fn, n+4, "each was sent again once")
}

// failuresRestart ends the dispatcher while an event is on its way, as every update of it does.
func failuresRestart(f *failures) {
	fn := f.function("fn-mail", "orders/{id}", http.StatusConflict, nil) // which gets one attempt
	stop := f.dispatcher()
	f.write(f.path("orders"), 0)
	x := f.one(fn)
	fn.answers(http.StatusOK)
	answer := fn.holds(f)
	f.must("resend", x.ID)
	f.gets(fn, 2)
	stop()
	answer()
	if now := f.one(fn); now.ID != x.ID {
		f.Errorf("%+v is listed as %+v once its dispatcher has gone", x, now)
	}
	stop = f.dispatcher()
	// The next one delivers it again, or calls it a failure that can be sent again.
	f.until("accepted, or a failure", func() bool {
		list := f.list("fn-mail")
		return len(list) == 0 || !list[0].SentAgain
	})
	if list := f.list("fn-mail"); len(list) > 0 {
		if list[0].ID != x.ID || list[0].Reason != "retries-exhausted" {
			f.Errorf("%+v is listed as %+v after a restart", x, list[0])
		}
		f.must("resend", x.ID)
	}
	f.failed(fn, 0)
	f.same(fn.deliveries()[0], f.gets(fn, 3)[2])
	f.quiet(fn, 3, "it has been accepted")

	// While there is none, a failure is sent once the next one is there, or it can't be sent.
	fn.answers(http.StatusConflict)
	f.write(f.path("orders"), 0)
	x = f.one(fn)
	stop()
	fn.answers(http.StatusOK)
	out, err := f.run("resend", x.ID)
	if now := f.one(fn); now.ID != x.ID || now.SentAgain != (err == nil) {
		f.Errorf("without a dispatcher resend says %q, %v, and %+v is listed as %+v", out, err, x, now)
	}
	f.dispatcher()
	if err != nil {
		f.must("resend", x.ID)
	}
	f.failed(fn, 0)
	f.quiet(fn, 5, "it was sent again once")
}

// failuresKilled ends a dispatcher that has no time to put anything in order.
func failuresKilled(f *failures) {
	// One at a time, so that one is with the function then, and the others wait for it.
	fn := f.function("fn-mail", "orders/{id}", http.StatusConflict, map[string]any{"ordered": true, "timeout": "1s"})
	_, kill := f.starts()
	const n = 3
	for range n {
		f.write(f.path("orders"), 0)
	}
	before := f.failed(fn, n)
	fn.answers(http.StatusOK)
	answer := fn.holds(f)
	f.must("resend", "-function", "fn-mail")
	f.gets(fn, n+1)
	kill()
	so := len(fn.deliveries())
	answer()
	for i, x := range f.failed(fn, n) {
		if x.ID != before[i].ID {
			f.Errorf("the list was %+v, and has %+v once the dispatcher has gone", before, x)
		}
	}
	f.dispatcher()
	// The next one delivers them, or calls them failures that can be sent again.
	f.within(time.Minute, "accepted, or a failure", func() bool {
		return !slices.ContainsFunc(f.list("fn-mail"), func(x failure) bool { return x.SentAgain })
	})
	for _, x := range f.list("fn-mail") {
		f.must("resend", x.ID)
	}
	f.failed(fn, 0)
	f.quiet(fn, so+n, "each was accepted once")
	all := fn.deliveries()
	for i, first := range all[:n] {
		again := slices.IndexFunc(all[so:], func(d failuresDelivery) bool { return d.id() == first.id() })
		if again < 0 {
			f.Fatalf("event %d of %d was lost with the dispatcher: %v", i+1, n, first.header)
		}
		f.same(first, all[so+again])
	}
}

func failuresShards(f *failures) {
	fn := f.function("fn-mail", "orders/{id}", http.StatusConflict, nil)
	f.dispatcher()
	f.dispatcher() // and two of them
	const n = 8
	places := map[int]bool{}
	for len(places) < 2 || len(places) < n && f.log.N() > n {
		path := f.path("orders")
		k, err := subject.ShardOf(path, 2)
		if err != nil {
			f.Fatal(err)
		}
		if !places[k] {
			places[k] = true
			f.write(path, 0)
		}
	}
	for range n - 2 {
		f.write(f.path("orders"), 0)
	}
	list := f.failed(fn, n)
	fn.answers(http.StatusOK)
	f.must("resend", list[3].ID)
	f.failed(fn, n-1)
	f.must("resend", "-function", "fn-mail")
	f.failed(fn, 0)
	f.quiet(fn, 2*n, "each was sent again once, whatever the shards and the dispatchers")
	got := fn.deliveries()
	for _, again := range got[n:] {
		first := slices.IndexFunc(got[:n], func(d failuresDelivery) bool { return d.id() == again.id() })
		if first < 0 {
			f.Fatalf("%v never failed", again.header)
		}
		f.same(got[first], again)
	}

	fn.answers(http.StatusConflict)
	f.write(f.path("orders"), 0)
	x := f.one(fn)
	f.trigger("fn-mail", nil)
	f.until("gone", func() bool { return !f.runs("fn-mail") })
	time.Sleep(failuresSettled)
	if out, err := f.run("resend", x.ID); err == nil || !strings.Contains(err.Error(), "fn-mail") {
		f.Errorf("resend without the function: %q, %v, want an error that names it", out, err)
	}
}

// failuresSchedule has the other two things that a function is called for: the time and a task.
func failuresSchedule(f *failures) {
	tick := f.function("fn-tick", "", http.StatusBadRequest, map[string]any{"schedule": map[string]any{"every": "1s"}})
	thumbs := f.function("fn-thumbs", "", http.StatusBadRequest, map[string]any{"queue": "thumbs"})
	f.dispatcher()
	f.enqueue("thumbs")
	for _, fn := range []*failuresFunction{thumbs, tick} {
		f.gets(fn, 1)
		fn.answers(http.StatusOK)
		f.until("a failure", func() bool { return len(f.list(fn.name)) > 0 })
		list := f.list(fn.name)
		x := list[len(list)-1]
		var shown failure
		var ev struct {
			ID   string    `json:"id"`
			Time time.Time `json:"time"`
		}
		came := fn.deliveries()[0].header
		if out := f.must("failed", "-json", x.ID); json.Unmarshal([]byte(out), &shown) != nil || json.Unmarshal(shown.Event, &ev) != nil || ev.ID != came.Get("Ce-Id") ||
			came.Get("Ce-Time") == "" || ev.Time.UTC().Format(time.RFC3339Nano) != failuresTime(f, came.Get("Ce-Time")) {
			f.Errorf("%s failed on the event %s of %s, and failed -json %s shows\n%s", fn.name, came.Get("Ce-Id"), came.Get("Ce-Time"), x.ID, out)
		}
		f.must("resend", x.ID)
		f.until("accepted", func() bool {
			return !slices.ContainsFunc(f.list(fn.name), func(now failure) bool { return now.ID == x.ID })
		})
		got := fn.deliveries()
		again := slices.IndexFunc(got[1:], func(d failuresDelivery) bool { return d.id() == got[0].id() })
		if again < 0 {
			f.Fatalf("what %s failed on had the id %s, and nothing came with that again", fn.name, got[0].id())
		}
		f.same(got[0], got[1+again])
	}
}

// failuresTime is a time in the one way in which Go writes it.
func failuresTime(f *failures, at string) string {
	f.Helper()
	is, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		f.Error(err)
	}
	return is.UTC().Format(time.RFC3339Nano)
}

// failuresKept looks at what is kept of an event: no longer than a failure is.
func failuresKept(f *failures) {
	f.extra = 60_000 // which nothing makes smaller
	fn := f.function("fn-mail", "orders/{id}", http.StatusConflict, nil)
	f.dispatcher()
	for range 4 {
		f.write(f.path("orders"), 0)
	}
	list := f.failed(fn, 4)
	f.must("resend", list[0].ID)
	f.gets(fn, 5)
	fn.answers(http.StatusOK)
	f.must("resend", list[1].ID)
	f.gets(fn, 6)
	f.failed(fn, 3)
	fn.holds(f)
	f.must("resend", list[2].ID)
	f.gets(fn, 7)
	f.trigger("fn-mail", nil)
	time.Sleep(100 * time.Millisecond)

	secret := []byte(f.secret)
	forms := [][]byte{secret}
	for shift := range 3 { // as base64, wherever it stands in what is encoded
		enc := base64.StdEncoding.EncodeToString(slices.Concat(make([]byte, shift), secret))
		forms = append(forms, []byte(enc[4:len(enc)-4]))
	}
	streams := 0
	names := f.js.ListStreams(f.Context())
	for info := range names.Info() {
		if info.Config.Name == f.scope.Stream() || info.State.Msgs == 0 {
			continue
		}
		if age := info.Config.MaxAge; info.State.Bytes > uint64(f.extra) && (age <= 0 || age > 14*24*time.Hour) {
			f.Errorf("the stream %s has %d bytes, as much as an event, and keeps them for %s (0 is for ever), want 14 days at most", info.Config.Name, info.State.Bytes, age)
		}
		s, err := f.js.Stream(f.Context(), info.Config.Name)
		if err != nil {
			f.Fatal(err)
		}
		for seq := info.State.FirstSeq; seq <= info.State.LastSeq; seq++ {
			m, err := s.GetMsg(f.Context(), seq)
			if err != nil {
				continue // deleted by now
			}
			all := slices.Concat([]byte(m.Subject), []byte(fmt.Sprint(m.Header)), m.Data)
			if !slices.ContainsFunc(forms, func(form []byte) bool { return bytes.Contains(all, form) }) {
				continue
			}
			streams++
			if age := info.Config.MaxAge; age <= 0 || age > 14*24*time.Hour {
				f.Errorf("the stream %s keeps what is in an event for %s (0 is for ever), want 14 days at most", info.Config.Name, age)
			}
			break
		}
	}
	if err := names.Err(); err != nil || streams == 0 {
		f.Errorf("%d streams have a failure, %v", streams, err)
	}
}

// failuresArgs is the variable with which this test's own program is flyerbase functions.
const failuresArgs = "FLYERBASE_TEST_FUNCTIONS_ARGS"

func init() {
	if args, ok := os.LookupEnv(failuresArgs); ok {
		os.Args = append([]string{"flyerbase", "functions"}, strings.Split(args, "\n")...)
		main()
		os.Exit(0)
	}
}

func failuresHelp(f *failures) {
	self, err := os.Executable()
	if err != nil {
		f.Fatal(err)
	}
	program := func(args ...string) (string, error) {
		cmd := exec.CommandContext(f.Context(), self)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.TempDir(), "TMPDIR=" + os.TempDir(), "TZ=Asia/Tokyo",
			failuresArgs + "=" + strings.Join(args, "\n"), "FLYERBASE_NATS_URL=" + f.nats}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	out, err := program("-h")
	for _, has := range []string{"failed", "resend", "conformance", "-function"} {
		if !strings.Contains(out, has) {
			f.Errorf("flyerbase functions -h doesn't name %s (%v):\n%s", has, err, out)
		}
	}
	docs, err := os.ReadFile(filepath.Join("..", "..", "docs", "functions.md"))
	if err != nil {
		f.Fatal(err)
	}
	for _, has := range []string{"flyerbase functions failed", "flyerbase functions resend"} {
		if !strings.Contains(string(docs), has) {
			f.Errorf("docs/functions.md doesn't have %q", has)
		}
	}
	// As a program of its own, with the address from its environment.
	fn := f.function("fn-mail", "orders/{id}", http.StatusConflict, nil)
	f.dispatcher()
	f.write(f.path("orders"), 0)
	x := f.one(fn)
	where := []string{"-project", f.scope.Project, "-env", f.scope.Env}
	at := x.FailedAt.UTC().Format("2006-01-02T15:04:05")
	if out, err := program(slices.Concat([]string{"failed"}, where)...); err != nil || !strings.Contains(out, x.ID) || !strings.Contains(out, at) {
		f.Errorf("flyerbase functions failed: %v\n%s\nwant %s, which failed at %s UTC", err, out, x.ID, at)
	}
	if out, err := program(slices.Concat([]string{"resend"}, where, []string{x.ID + "0"})...); err == nil {
		f.Errorf("flyerbase functions resend of an unknown id ends without an error:\n%s", out)
	}
	fn.answers(http.StatusOK)
	if out, err := program(slices.Concat([]string{"resend"}, where, []string{x.ID})...); err != nil {
		f.Errorf("flyerbase functions resend: %v\n%s", err, out)
	}
	f.failed(fn, 0)
}

// failuresDemo is shown to whoever approves the change. It prints the same each time: every time of a
// failure is one from the docs, and an id is as many letters as it has.
func failuresDemo(f *failures) {
	f.secret = "somebody" // whose mail isn't in what these commands print
	fn := f.function("fn-mail", "orders/{id}", http.StatusUnauthorized, nil)
	f.dispatcher()
	orders := []string{"1001", "1002"}
	for i, order := range orders {
		f.write("orders/"+order, 0)
		f.gets(fn, i+1)
		time.Sleep(200 * time.Millisecond)
	}
	at := regexp.MustCompile(`\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?Z`)
	var list []failure
	quiet, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		f.Fatal(err)
	}
	defer func() { _ = quiet.Close() }()
	run := func(args ...string) (string, error) {
		defer func(stderr *os.File) { os.Stderr = stderr }(os.Stderr)
		os.Stderr = quiet // where a command says what it knows, if it doesn't know these
		return f.run(args[0], args[1:]...)
	}
	show := func(args ...string) string {
		out, err := run(args...)
		if err != nil {
			said, _, _ := strings.Cut(err.Error(), "\n")
			out += said + "\n"
		}
		said := at.ReplaceAllString(out, "2027-01-03T08:00:00Z")
		for i, x := range list {
			said = regexp.MustCompile(`(?m)^`+regexp.QuoteMeta(x.ID)+`\b`).ReplaceAllString(said, strings.Repeat(string(rune('a'+i)), len(x.ID)))
		}
		fmt.Printf("$ flyerbase functions %s\n%s\n", strings.Join(args, " "), said)
		return out
	}
	fmt.Println("# fn-mail sends a mail for each order. Its key for the mail service has run out.")
	if out, err := run("failed", "-json"); err == nil {
		_ = json.Unmarshal([]byte(out), &list)
	}
	before := show("failed")
	fmt.Println("# It gets a new key.")
	fn.answers(http.StatusOK)
	show("resend", "-function", "fn-mail")
	time.Sleep(300 * time.Millisecond)
	after := show("failed")
	for _, order := range orders {
		var ids []string
		for _, d := range fn.deliveries() {
			if d.header.Get("Ce-Subject") == "documents/orders/"+order {
				ids = append(ids, d.id())
			}
		}
		came := fmt.Sprintf("%d times", len(ids))
		if len(ids) == 1 {
			came = "once"
		} else if len(ids) == 2 && ids[0] == ids[1] {
			came = "twice, as the same event"
		}
		fmt.Printf("fn-mail got order %s %s\n", order, came)
	}
	if n := len(failuresLines(before, list)); len(list) != 2 || n != 2 {
		f.Errorf("the list has %d failures, and %d lines of them, want 2", len(list), n)
	}
	if left := failuresLines(after, list); len(left) != 0 {
		f.Errorf("after both were sent again the list has %q", left)
	}
	f.failed(fn, 0)
	f.quiet(fn, 4, "each order came twice")
}
