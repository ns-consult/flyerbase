package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/nats-io/nkeys"

	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/tasks"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// One of these tests runs the program itself: this test binary, which is flyerbase when it
// is started with queuesEnv.
const queuesEnv = "FLYERBASE_TEST_TASK_QUEUES"

func init() {
	if os.Getenv(queuesEnv) != "" {
		_ = os.Unsetenv(queuesEnv)
		main()
		os.Exit(0)
	}
}

// queuesWord makes up a word that begins so, another one at each call.
func queuesWord(begin string) string {
	b := []byte(begin)
	for range 5 + rand.IntN(5) {
		b = append(b, "abcdefghijkmnopqrstuvwxyz23456789"[rand.IntN(33)])
	}
	return string(b)
}

// queuesOdd is an id with every character that means something somewhere.
func queuesOdd() string {
	return " " + queuesWord("") + `.*>~ $/\"%2E%&<é日本#` + "\t" + queuesWord("") + " "
}

// queuesWorld is an environment with its stream of tasks.
type queuesWorld struct {
	t   *testing.T
	nc  *nats.Conn
	js  jetstream.JetStream
	url string
	env tasks.Env
	had map[uint64]bool // the messages that a function was given
}

func newQueuesWorld(t *testing.T) *queuesWorld {
	t.Helper()
	nc, js := testenv.NATS(t)
	t.Setenv("FLYERBASE_NATS_URL", "nats://127.0.0.1:1")
	w := &queuesWorld{t: t, nc: nc, js: js, url: nc.ConnectedUrl(), had: map[uint64]bool{}}
	w.env = tasks.Env{JS: js, Project: queuesWord("p"), Env: queuesWord("e")}
	w.ensure(w.env)
	// Another environment on the same server, whose tasks are none of ours.
	other := tasks.Env{JS: js, Project: w.env.Project, Env: queuesWord("other")}
	w.ensure(other)
	for _, delay := range []time.Duration{0, time.Hour} {
		if _, err := other.Enqueue(t.Context(), "elsewhere", tasks.Task{Data: 1, Delay: delay}, queuesOrigin()); err != nil {
			t.Fatal(err)
		}
	}
	return w
}

func queuesOrigin() event.Origin {
	return event.Origin{Source: "//" + queuesWord("source"), AuthType: event.AuthUser, AuthID: queuesWord("user-")}
}

func (w *queuesWorld) ensure(e tasks.Env) {
	w.t.Helper()
	if err := e.Ensure(w.t.Context()); err != nil {
		w.t.Fatal(err)
	}
}

// add puts a task into a queue, or plans it if there is a delay.
func (w *queuesWorld) add(queue, id string, delay time.Duration, data any) {
	w.t.Helper()
	if _, err := w.env.Enqueue(w.t.Context(), queue, tasks.Task{ID: id, Data: data, Delay: delay}, queuesOrigin()); err != nil {
		w.t.Fatal(err)
	}
}

func (w *queuesWorld) stream() jetstream.Stream {
	w.t.Helper()
	s, err := w.js.Stream(w.t.Context(), w.env.Stream())
	if err != nil {
		w.t.Fatal(err)
	}
	return s
}

// function has a trigger take the tasks of a queue, as the dispatcher sets it up.
func (w *queuesWorld) function(queue, trigger string, maxDeliver int, ackWait time.Duration) jetstream.Consumer {
	w.t.Helper()
	c, err := w.js.CreateOrUpdateConsumer(w.t.Context(), w.env.Stream(), jetstream.ConsumerConfig{Durable: trigger, FilterSubject: w.env.QueueSubject(queue),
		AckPolicy: jetstream.AckExplicitPolicy, AckWait: ackWait, MaxDeliver: maxDeliver, DeliverPolicy: jetstream.DeliverAllPolicy})
	if err != nil {
		w.t.Fatal(err)
	}
	return c
}

// take gives n tasks to the function. What it doesn't acknowledge is in progress.
func (w *queuesWorld) take(c jetstream.Consumer, n int) []jetstream.Msg {
	w.t.Helper()
	b, err := c.Fetch(n, jetstream.FetchMaxWait(10*time.Second))
	if err != nil {
		w.t.Fatal(err)
	}
	var out []jetstream.Msg
	for m := range b.Messages() {
		md, err := m.Metadata()
		if err != nil {
			w.t.Fatal(err)
		}
		w.had[md.Sequence.Stream] = true
		out = append(out, m)
	}
	if len(out) != n {
		w.t.Fatalf("the function got %d tasks, want %d", len(out), n)
	}
	return out
}

func (w *queuesWorld) done(m jetstream.Msg) {
	w.t.Helper()
	if err := m.DoubleAck(w.t.Context()); err != nil {
		w.t.Fatal(err)
	}
}

// queuesTask is a task as it is in the stream.
type queuesTask struct {
	queue, id, state, added, due string
	event                        []byte
}

// tasks reads all of them from the stream, message by message, in its order.
func (w *queuesWorld) tasks() []queuesTask {
	w.t.Helper()
	s := w.stream()
	info, err := s.Info(w.t.Context())
	if err != nil {
		w.t.Fatal(err)
	}
	var out []queuesTask
	for seq := max(info.State.FirstSeq, 1); seq <= info.State.LastSeq; seq++ {
		m, err := s.GetMsg(w.t.Context(), seq)
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			continue
		}
		if err != nil {
			w.t.Fatal(err)
		}
		toks := strings.Split(m.Subject, ".") // fb.P.E.task.q.QUEUE or fb.P.E.task.delay.QUEUE.ID
		var ev event.Event
		if err := json.Unmarshal(m.Data, &ev); err != nil {
			w.t.Fatal(err)
		}
		task := queuesTask{queue: toks[5], id: ev.ID, state: "waiting", added: m.Time.UTC().Format(time.RFC3339), event: m.Data}
		switch {
		case toks[4] == "delay":
			at, err := time.Parse("@at "+time.RFC3339, m.Header.Get("Nats-Schedule"))
			if err != nil {
				w.t.Fatal(err)
			}
			task.state, task.due = "planned", at.UTC().Format(time.RFC3339)
		case w.had[seq]:
			task.state = "inProgress"
		}
		out = append(out, task)
	}
	return out
}

func (w *queuesWorld) of(queue string) []queuesTask {
	w.t.Helper()
	return slices.DeleteFunc(w.tasks(), func(t queuesTask) bool { return t.queue != queue })
}

func queuesEscaped(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r < 0x20 || r >= 0x7f && r < 0xa0 || strings.ContainsRune("\u061c\u200e\u200f\u202a\u202b\u202c\u202d\u202e\u2066\u2067\u2068\u2069", r) {
			_, _ = fmt.Fprintf(&b, `\u%04x`, r)
		} else {
			_, _ = b.WriteRune(r)
		}
	}
	return b.String()
}

// line is the task's in the list of its queue.
func (t queuesTask) line() string {
	line := queuesEscaped(t.id) + "\t" + t.added
	if t.due != "" {
		line += "\tdue " + t.due
	}
	return line + "\n"
}

func queuesLines(ts []queuesTask) string {
	var b strings.Builder
	for _, t := range ts {
		_, _ = b.WriteString(t.line())
	}
	return b.String()
}

func (t queuesTask) json() map[string]any {
	m := map[string]any{"id": t.id, "state": t.state, "added": t.added}
	if t.due != "" {
		m["due"] = t.due
	}
	return m
}

type queuesRun struct {
	args        []string
	out, errout string
	err         error
}

func (r queuesRun) String() string {
	return fmt.Sprintf("flyerbase tasks %q: error %v, it prints\n%s\nand on the error output\n%s", r.args, r.err, r.out, r.errout)
}

func queuesDo(args ...string) queuesRun {
	var out, errout bytes.Buffer
	err := tasksCmd(args, &out, &errout)
	return queuesRun{args, out.String(), errout.String(), err}
}

// do runs the command on this environment, with its flags somewhere.
func (w *queuesWorld) do(args ...string) queuesRun {
	w.t.Helper()
	flags := [][]string{{"-project", w.env.Project}, {"--env=" + w.env.Env}}
	w.t.Setenv("FLYERBASE_NATS_URL", w.url)
	if rand.IntN(2) == 0 {
		w.t.Setenv("FLYERBASE_NATS_URL", "nats://127.0.0.1:1")
		flags = append(flags, []string{"-nats", w.url})
	}
	args = slices.Clone(args)
	for _, f := range flags {
		at := rand.IntN(len(args) + 1)
		if at > 0 && args[at-1] == "-limit" {
			at--
		}
		if at > 0 && slices.Contains([]string{"-project", "-nats"}, args[at-1]) {
			at--
		}
		args = slices.Insert(args, at, f...)
	}
	r := queuesDo(args...)
	r.plain(w.t)
	return r
}

// plain wants nothing that a terminal acts on, however the command says something.
func (r queuesRun) plain(t *testing.T) {
	t.Helper()
	text := strings.ReplaceAll(r.out+r.errout+fmt.Sprint(r.err), "\n", "")
	if !slices.Contains(r.args, "-json") {
		text = strings.ReplaceAll(text, "\t", "")
	}
	if text != queuesEscaped(text) {
		t.Errorf("flyerbase tasks %q prints characters that a terminal acts on, not as escapes: %q", r.args, text)
	}
}

// fine wants no error and nothing on the error output.
func (w *queuesWorld) fine(args ...string) string {
	w.t.Helper()
	r := w.do(args...)
	if r.err != nil || r.errout != "" {
		w.t.Fatalf("%v\nwant no error, and nothing on the error output", r)
	}
	return r.out
}

// one is the object that a command prints with -json, and nothing else.
func (w *queuesWorld) one(args ...string) map[string]any {
	w.t.Helper()
	out := w.fine(slices.Insert(slices.Clone(args), rand.IntN(2), "-json")...)
	if strings.Count(out, "\n") != 1 || !strings.HasSuffix(out, "\n") {
		w.t.Fatalf("flyerbase tasks %q -json prints %q, want one line", args, out)
	}
	return queuesObject(w.t, out)
}

func queuesObject(t *testing.T, text string) map[string]any {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("%v: %s", err, text)
	}
	return m
}

func (r queuesRun) refused(t *testing.T, words ...string) {
	t.Helper()
	r.plain(t)
	if r.err == nil || r.out != "" {
		t.Errorf("%v\nwant an error, and nothing on the standard output", r)
		return
	}
	for _, word := range words {
		if !strings.Contains(r.err.Error(), word) {
			t.Errorf("%v\nwant an error with %q in it", r, word)
		}
	}
}

// queuesWant is what the list has to say of a queue.
type queuesWant struct {
	name                         string
	waiting, inProgress, planned int
	oldest, nextDue, function    string
}

func (w *queuesWorld) wants(functions map[string]string) []queuesWant {
	w.t.Helper()
	by := map[string]*queuesWant{}
	for _, t := range w.tasks() {
		q := by[t.queue]
		if q == nil {
			q = &queuesWant{name: t.queue, function: functions[t.queue]}
			by[t.queue] = q
		}
		switch t.state {
		case "waiting":
			if q.waiting++; q.waiting == 1 {
				q.oldest = t.added
			}
		case "inProgress":
			q.inProgress++
		default:
			if q.planned++; q.nextDue == "" || t.due < q.nextDue {
				q.nextDue = t.due
			}
		}
	}
	var out []queuesWant
	for _, q := range by {
		out = append(out, *q)
	}
	slices.SortFunc(out, func(a, b queuesWant) int { return cmp.Compare(a.name, b.name) })
	return out
}

// queuesNextSecond waits until the clock has another second.
func queuesNextSecond() {
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(1005 * time.Millisecond)))
}

var queuesColumns = regexp.MustCompile(`\s{2,}`)

// lists checks the list of all queues, for people and as JSON.
func (w *queuesWorld) lists(functions map[string]string) {
	w.t.Helper()
	want := w.wants(functions)
	or := func(s, none string) string {
		if s == "" {
			return none
		}
		return s
	}
	rows := [][]string{{"QUEUE", "WAITING", "OLDEST", "IN PROGRESS", "PLANNED", "NEXT DUE", "FUNCTION"}}
	objects := []any{}
	for _, q := range want {
		rows = append(rows, []string{q.name, strconv.Itoa(q.waiting), or(q.oldest, "-"), strconv.Itoa(q.inProgress), strconv.Itoa(q.planned), or(q.nextDue, "-"), or(q.function, "no function")})
		m := map[string]any{"name": q.name, "waiting": json.Number(strconv.Itoa(q.waiting)), "inProgress": json.Number(strconv.Itoa(q.inProgress)), "planned": json.Number(strconv.Itoa(q.planned))}
		for k, v := range map[string]string{"oldest": q.oldest, "nextDue": q.nextDue, "function": q.function} {
			if v != "" {
				m[k] = v
			}
		}
		objects = append(objects, m)
	}
	out := w.fine("list")
	var got [][]string
	at := -1 // where the last column begins
	for line := range strings.Lines(out) {
		cells := queuesColumns.Split(strings.TrimRight(line, " \n"), -1)
		got = append(got, cells)
		if i := strings.LastIndex(line, cells[len(cells)-1]); at >= 0 && i != at {
			w.t.Errorf("the columns aren't below each other:\n%s", out)
		} else {
			at = i
		}
	}
	if len(want) == 0 {
		rows = [][]string{{"no tasks"}}
	}
	if !reflect.DeepEqual(got, rows) {
		w.t.Errorf("list prints\n%s\nwant the columns\n%q", out, rows)
	}
	if m := w.one("list"); !reflect.DeepEqual(m, map[string]any{"queues": objects}) {
		w.t.Errorf("list -json prints %v, want the queues %v", m, objects)
	}
}

// One of each: a queue that only waits, one that is only planned, one where tasks are in
// progress in every way that there is, and all of it at once.
func TestTaskQueuesList(t *testing.T) {
	w := newQueuesWorld(t)
	w.lists(nil)
	functions := map[string]string{}
	waits, planned, busy, all := queuesWord("w"), queuesWord("a")+"_x", queuesWord("k")+"-1", queuesWord("z")
	near := all + "-" + queuesWord("") // its name begins as another one's
	for i := range 2 + rand.IntN(4) {
		w.add(waits, queuesWord(""), 0, i)
	}
	w.lists(functions)
	queuesNextSecond() // for another second
	hours := rand.Perm(5)
	for i := range hours {
		w.add(planned, queuesWord(""), time.Duration(hours[i]+1)*time.Hour, i)
		w.add(all, queuesWord(""), time.Duration(5-hours[i])*time.Hour, i)
	}
	// One that was planned anew counts once, at its new time.
	again := queuesWord("again-")
	w.add(planned, again, 20*time.Minute, 1)
	w.replan(planned, again, 30*time.Minute)
	w.lists(functions)

	for i := range 9 + rand.IntN(3) {
		if i == 5 {
			queuesNextSecond() // so that the first that waits is younger than those in progress
		}
		w.add(busy, queuesWord(""), 0, i)
		w.add(all, queuesWord(""), 0, i)
		w.add(near, queuesWord(""), 0, i)
	}
	functions[all] = queuesWord("")
	// Given to a function for the last time, and never finished: neither waits any more, nor is it on its way.
	given := w.function(all, functions[all], 1, 200*time.Millisecond)
	w.take(given, 2)
	w.lists(functions)
	w.listsOne(all, functions[all], 100)
	functions[busy] = "fn-" + queuesWord("")
	c := w.function(busy, functions[busy], 5, time.Hour)
	ms := w.take(c, 5)
	w.done(ms[0])
	w.done(ms[3])
	if err := ms[1].NakWithDelay(time.Hour); err != nil { // it failed, and is tried again later
		t.Fatal(err)
	}
	queuesNextSecond()
	w.add(busy, queuesWord(""), 0, 1)
	w.add(waits, queuesWord(""), 0, 1)
	w.lists(functions)
	deadline := time.Now().Add(20 * time.Second)
	for info, err := given.Info(t.Context()); err != nil || info.NumAckPending != 0; info, err = given.Info(t.Context()) {
		if err != nil || time.Now().After(deadline) {
			t.Fatalf("NATS doesn't give up the tasks after the last attempt: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Those that nobody has at the moment aren't waiting for all that.
	w.lists(functions)
	for _, q := range []string{all, busy} {
		w.listsOne(q, functions[q], 100)
		seen := map[string]bool{}
		for _, t := range w.of(q) {
			if !seen[t.state] {
				seen[t.state] = true
				w.shows(q, t.id, 1)
			}
		}
	}
	for w.count(busy, "waiting") > 0 {
		w.take(c, 1)
	}
	w.lists(functions)
	for _, q := range []string{busy} {
		if err := w.stream().Purge(t.Context(), jetstream.WithPurgeSubject(w.env.QueueSubject(q))); err != nil {
			t.Fatal(err)
		}
	}
	w.lists(functions) // without the queue that has a function and no task
}

func (w *queuesWorld) count(queue, state string) (n int) {
	w.t.Helper()
	for _, t := range w.of(queue) {
		if t.state == state {
			n++
		}
	}
	return n
}

// replan plans a task that is planned already, as Enqueue does once its id is forgotten.
func (w *queuesWorld) replan(queue, id string, delay time.Duration) {
	w.t.Helper()
	s := w.stream()
	subj := strings.TrimSuffix(w.env.QueueSubject("x"), "q.x") + "delay." + queue + "." + subject.Escape(id)
	old, err := s.GetLastMsgForSubject(w.t.Context(), subj)
	if err != nil {
		w.t.Fatal(err)
	}
	m := &nats.Msg{Subject: subj, Data: old.Data, Header: nats.Header{}}
	m.Header.Set("Nats-Schedule", "@at "+time.Now().UTC().Add(delay).Format(time.RFC3339))
	m.Header.Set("Nats-Schedule-Target", w.env.QueueSubject(queue))
	if _, err := w.js.PublishMsg(w.t.Context(), m); err != nil {
		w.t.Fatal(err)
	}
}

// Whose tasks nobody takes, that one says so.
func TestTaskQueuesFunction(t *testing.T) {
	w := newQueuesWorld(t)
	a, b, idle := queuesWord("a"), queuesWord("b"), queuesWord("idle")
	functions := map[string]string{b: queuesWord("fn-"), idle: queuesWord("fn-")}
	w.add(a, "x", 0, 1)
	w.add(b, "x", time.Hour, 1)
	w.function(b, functions[b], 5, time.Hour)
	w.function(idle, functions[idle], 5, time.Hour)
	w.lists(functions)
	r := w.do("list", a)
	if r.err != nil || r.out != queuesLines(w.of(a)) || !strings.Contains(r.errout, "no function") || strings.Count(r.errout, "\n") != 1 {
		t.Errorf("%v\nwant the task, and that no function takes it", r)
	}
	if m := w.one("list", a); m["function"] != nil {
		t.Errorf("list %s -json says that %v takes its tasks", a, m["function"])
	}
	if out := w.fine("list", b); out != queuesLines(w.of(b)) {
		t.Errorf("list %s prints %q", b, out)
	}
	if out := w.fine("list", idle); out != "no tasks\n" {
		t.Errorf("list of a queue without a task prints %q", out)
	}
	if m, want := w.one("list", idle), map[string]any{"queue": idle, "function": functions[idle], "total": json.Number("0"), "tasks": []any{}}; !reflect.DeepEqual(m, want) {
		t.Errorf("list of a queue without a task prints %v, want %v", m, want)
	}
	w.do("show", idle, "x").refused(t, "x", "isn't there")
	// The function is taken away.
	if err := w.js.DeleteConsumer(t.Context(), w.env.Stream(), functions[b]); err != nil {
		t.Fatal(err)
	}
	delete(functions, b)
	w.lists(functions)
}

func (w *queuesWorld) listsOne(queue, function string, limit int, args ...string) {
	w.t.Helper()
	all := w.of(queue)
	some := all[:min(limit, len(all))]
	r := w.do(append([]string{"list", queue}, args...)...)
	if want := queuesLines(some); r.err != nil || r.out != want {
		w.t.Errorf("%v\nwant\n%s", r, want)
	}
	notes := slices.Collect(strings.Lines(r.errout))
	want := 0
	if len(all) > len(some) {
		if want++; !strings.Contains(r.errout, strconv.Itoa(len(all))) {
			w.t.Errorf("%v\nwant on the error output that there are %d", r, len(all))
		}
	}
	if function == "" {
		if want++; !strings.Contains(r.errout, "no function") {
			w.t.Errorf("%v\nwant on the error output that no function takes the tasks", r)
		}
	}
	if len(notes) != want {
		w.t.Errorf("%v\nwant %d lines on the error output", r, want)
	}
	tasks := []any{}
	for _, t := range some {
		tasks = append(tasks, t.json())
	}
	object := map[string]any{"queue": queue, "total": json.Number(strconv.Itoa(len(all))), "tasks": tasks}
	if function != "" {
		object["function"] = function
	}
	if m := w.one(append([]string{"list", queue}, args...)...); !reflect.DeepEqual(m, object) {
		w.t.Errorf("list %s -json prints\n%v\nwant\n%v", queue, m, object)
	}
}

func TestTaskQueuesOne(t *testing.T) {
	w := newQueuesWorld(t)
	queue, secret := queuesWord("q"), queuesWord("secret-")
	add := func(n int) {
		for range n {
			delay := time.Duration(rand.IntN(2)*(1+rand.IntN(100))) * time.Minute
			w.add(queue, queuesWord(""), delay, map[string]any{"to": secret})
			w.add(queue+"-2", queuesWord(""), delay, secret)
			w.add("2-"+queue, queuesWord(""), delay, secret)
		}
	}
	add(10)
	w.add(queue, "", 0, secret) // one with an id that Enqueue makes up
	w.add(queue, "soon", 1500*time.Millisecond, secret)
	w.listsOne(queue, "", 100)
	fn := queuesWord("fn-")
	c := w.function(queue, fn, 5, time.Hour)
	w.listsOne(queue, fn, 100)
	ms := w.take(c, 3)
	w.done(ms[1])
	w.listsOne(queue, fn, 100)
	// The planned one is due, and waits behind those that came before.
	deadline := time.Now().Add(20 * time.Second)
	for slices.ContainsFunc(w.of(queue), func(t queuesTask) bool { return t.id == "soon" && t.state == "planned" }) {
		if time.Now().After(deadline) {
			t.Fatal("NATS never puts the planned task into its queue")
		}
		time.Sleep(50 * time.Millisecond)
	}
	add(4)
	w.listsOne(queue, fn, 100)
	w.lists(map[string]string{queue: fn})
	for _, args := range [][]string{{"list", queue}, {"list", "-json", queue}, {"list"}, {"list", "-json"}, {"list", queue, "-limit", "3"}} {
		if r := w.do(args...); strings.Contains(r.String(), secret) || strings.Contains(r.String(), "user-") {
			t.Errorf("%v\nhas what is in a task, or who added it", r)
		}
	}
}

func TestTaskQueuesLimit(t *testing.T) {
	w := newQueuesWorld(t)
	queue, n := queuesWord("q"), 105+rand.IntN(20)
	for i := range n {
		w.add(queue, queuesWord(""), time.Duration(i%3/2)*time.Hour, i)
		if i == 98 || i == 99 {
			w.listsOne(queue, "", 100)
		}
		if i == 100 {
			w.listsOne(queue, "", 100)
		}
	}
	w.listsOne(queue, "", 100)
	w.function(queue, "fn", 5, time.Hour)
	for _, limit := range []int{1, 2, 100, n - 1, n, n + 1, 1000000} {
		w.listsOne(queue, "fn", limit, "-limit", strconv.Itoa(limit))
	}
}

// shows checks the tasks with an id, for people and as JSON.
func (w *queuesWorld) shows(queue, id string, n int) {
	w.t.Helper()
	some := slices.DeleteFunc(w.of(queue), func(t queuesTask) bool { return t.id != id })
	if len(some) != n {
		w.t.Fatalf("there are %d tasks with the id %q, want %d", len(some), id, n)
	}
	var text strings.Builder
	objects := []any{}
	for _, t := range some {
		_, _ = text.WriteString(t.line())
		ev := queuesObject(w.t, string(t.event))
		if err := dataPrint(&text, ev["data"], "  "); err != nil {
			w.t.Fatal(err)
		}
		m := t.json()
		m["event"] = ev
		objects = append(objects, m)
	}
	if out := w.fine("show", queue, id); out != text.String() {
		w.t.Errorf("show %s %q prints\n%s\nwant\n%s", queue, id, out, text.String())
	}
	if m, want := w.one("show", queue, id), map[string]any{"queue": queue, "tasks": objects}; !reflect.DeepEqual(m, want) {
		w.t.Errorf("show %s %q -json prints\n%v\nwant\n%v", queue, id, m, want)
	}
}

func TestTaskQueuesShow(t *testing.T) {
	w := newQueuesWorld(t)
	queue, id := queuesWord("q"), queuesWord("id-")
	data := json.RawMessage(`{"to": "` + queuesWord("") + `", "n": 9007199254740993, "x": 1.50, "a": [1, {"b": null}], "zip code": "<&>"}`)
	for i := range 5 {
		w.add(queue, queuesWord(""), time.Duration(i%2)*time.Hour, i)
	}
	w.add(queue, id, 0, data)
	w.add(queue, id+"0", 0, 1)
	w.add(queue, id+".x", time.Hour, 1)
	w.add(queue, strings.ToUpper(id), 0, 1)
	w.add(queue+"2", id, 0, "elsewhere")
	w.shows(queue, id, 1)
	w.shows(queue+"2", id, 1)
	w.shows(queue, id+".x", 1)
	for _, data := range []any{nil, "text\nwith\u202e\x1b[2J", []int{}, map[string]any{}, 12.5, false} {
		id := queuesWord("d-")
		w.add(queue, id, time.Duration(rand.IntN(2))*time.Hour, data)
		w.shows(queue, id, 1)
	}
	// A second task with the id, once the first is forgotten: that is after 10 minutes, or here when the message has no id.
	first := w.of(queue)
	for _, again := range first {
		if again.id == id {
			if _, err := w.js.Publish(t.Context(), w.env.QueueSubject(queue), bytes.Replace(again.event, []byte("1.50"), []byte("2.50"), 1)); err != nil {
				t.Fatal(err)
			}
		}
	}
	w.shows(queue, id, 2)
	subj := strings.TrimSuffix(w.env.QueueSubject("x"), "q.x") + "delay." + queue + "." + subject.Escape(id)
	m := &nats.Msg{Subject: subj, Data: first[5].event, Header: nats.Header{}}
	m.Header.Set("Nats-Schedule", "@at "+time.Now().UTC().Add(time.Hour).Format(time.RFC3339))
	m.Header.Set("Nats-Schedule-Target", w.env.QueueSubject(queue))
	for _, task := range first {
		if task.id == id {
			m.Data = task.event
		}
	}
	if _, err := w.js.PublishMsg(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	w.shows(queue, id, 3)
	// One that is planned, and after it one that waits.
	early := queuesWord("early-")
	w.add(queue, early, time.Hour, "first")
	all := w.of(queue)
	if _, err := w.js.Publish(t.Context(), w.env.QueueSubject(queue), bytes.Replace(all[len(all)-1].event, []byte("first"), []byte("second"), 1)); err != nil {
		t.Fatal(err)
	}
	if some := w.of(queue); some[len(some)-2].state != "planned" || some[len(some)-1].state != "waiting" {
		t.Fatal("the test has them in another order")
	}
	w.shows(queue, early, 2)
	// An id that looks like a flag.
	dash := "-json" + queuesWord("")
	w.add(queue, dash, 0, 1)
	args := []string{"-nats", w.url, "-project", w.env.Project, "-env", w.env.Env, "show", queue, "--", dash}
	some := w.of(queue)
	if r := queuesDo(args...); r.err != nil || !strings.HasPrefix(r.out, some[len(some)-1].line()) {
		t.Errorf("%v\nwant the task %s", r, dash)
	}
	c := w.function(queue, "fn", 5, time.Hour)
	w.take(c, w.count(queue, "waiting")-1)
	w.shows(queue, id, 3)
	w.shows(queue, early, 2)
	for w.count(queue, "waiting") > 0 {
		w.take(c, 1)
	}
	w.shows(queue, id, 3)
}

func TestTaskQueuesOddIDs(t *testing.T) {
	w := newQueuesWorld(t)
	queue := queuesWord("q")
	marks := "\x01\x7f\u0080\u009f\u061c\u200e\u200f\u202a\u202b\u202c\u202d\u202e\u2066\u2067\u2068\u2069"
	ids := []string{marks + queuesWord(""), queuesOdd(), queuesOdd(), "a\u202e" + queuesWord("") + "\u009b\x1b[2J\r\nb\x00\x7f\u2066", strings.Repeat("é", 250), ".", "..", "*", ">", "~", queue + "/x"}
	for i, id := range ids {
		w.add(queue, id, time.Duration(i%2)*time.Hour, i)
		w.add(queue+"-r", id, time.Duration((i+1)%2)*time.Hour, i)
	}
	for _, q := range []string{queue, queue + "-r"} {
		w.listsOne(q, "", 100)
		for _, id := range ids {
			w.shows(q, id, 1)
		}
	}
	gone := "\u202egone\x1b[2J" + queuesWord("") + marks
	w.do("show", queue, gone).refused(t, queuesEscaped(gone), "isn't there")
	w.do("show", queue, gone, "-json").refused(t, queuesEscaped(gone), "isn't there")
	// Other names in an error, whether they are refused or there is nothing of that name.
	odd := "\u202ex\x9b" + strings.ReplaceAll(marks, "\u0080", "")
	for _, args := range [][]string{{"list", odd}, {"show", odd, "x"}, {odd}, {"list", "-project", odd}, {"list", queue, "-env", odd}, {"show", queue, "x", "-env", odd}, {"list", queue, "-limit", odd}} {
		queuesDo(append([]string{"-nats", w.url}, args...)...).refused(t)
	}
}

// Whoever looks while tasks come and go changes nothing for them.
func TestTaskQueuesOnlyReads(t *testing.T) {
	w := newQueuesWorld(t)
	queue, alone := queuesWord("q"), queuesWord("alone")
	for i := range 6 {
		w.add(queue, fmt.Sprint("t", i), 0, i)
		w.add(alone, fmt.Sprint("t", i), time.Duration(i%2)*time.Hour, i)
	}
	c := w.function(queue, "fn", 5, time.Hour)
	w.take(c, 2)
	var mu sync.Mutex
	var asked []string
	sub, err := w.nc.Subscribe(">", func(m *nats.Msg) {
		mu.Lock()
		defer mu.Unlock()
		if !strings.HasPrefix(m.Subject, "_INBOX.") && !strings.HasPrefix(m.Subject, "$JS.EVENT.") {
			asked = append(asked, m.Subject)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.nc.Flush(); err != nil {
		t.Fatal(err)
	}
	state := func() string {
		t.Helper()
		info, err := w.stream().Info(t.Context(), jetstream.WithSubjectFilter(">"))
		if err != nil {
			t.Fatal(err)
		}
		ci, err := c.Info(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		ci.TimeStamp, info.TimeStamp = time.Time{}, time.Time{}
		var streams []string
		names := w.js.StreamNames(t.Context())
		for n := range names.Name() {
			streams = append(streams, n)
		}
		b, _ := json.Marshal([]any{info, ci.Delivered, ci.AckFloor, ci.NumAckPending, ci.NumPending, ci.NumWaiting, ci.Config, streams, info.State.Subjects})
		return string(b)
	}
	before := state()
	mu.Lock()
	asked = nil
	mu.Unlock()
	w.lists(map[string]string{queue: "fn"})
	w.listsOne(queue, "fn", 100)
	w.listsOne(alone, "", 2, "-limit", "2")
	w.shows(queue, "t0", 1)
	w.shows(alone, "t1", 1)
	w.do("show", queue, "nobody").refused(t, "nobody")
	w.do("list", queuesWord("nowhere")).refused(t, "isn't there")
	nowhere := queuesWord("p")
	queuesDo("list", "-nats", w.url, "-project", nowhere, "-env", w.env.Env).refused(t, nowhere, w.env.Env)
	if err := w.nc.Flush(); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	seen := slices.Clone(asked)
	mu.Unlock()
	if len(seen) == 0 {
		t.Error("the test sees no request")
	}
	for _, s := range seen {
		// Of all that a client can ask JetStream for, these only read.
		if !regexp.MustCompile(`^\$JS\.API\.(INFO$|STREAM\.(INFO|NAMES|LIST|MSG\.GET)|CONSUMER\.(INFO|NAMES|LIST)|DIRECT\.GET)(\.|$)`).MatchString(s) {
			t.Errorf("the command sends something to %s, which isn't just reading", s)
		}
	}
	_ = sub.Unsubscribe()
	if after := state(); after != before {
		t.Errorf("before, it was\n%s\nand now it is\n%s", before, after)
	}
	// The function goes on with the next task, and nothing comes twice.
	for i, m := range w.take(c, 4) {
		if md, _ := m.Metadata(); md.NumDelivered != 1 || !strings.Contains(string(m.Data()), fmt.Sprintf(`"id":"t%d"`, i+2)) {
			t.Errorf("the function gets %s, the attempt %d, want t%d for the first time", m.Data(), md.NumDelivered, i+2)
		}
	}
	// And a new function gets all of the queue that had none.
	w.take(w.function(alone, "fn-2", 5, time.Hour), 3)
}

// Tasks come and go while somebody looks, and that is no error.
func TestTaskQueuesMeanwhile(t *testing.T) {
	w := newQueuesWorld(t)
	queue := queuesWord("q")
	w.add(queue, "stays", 24*time.Hour, 1)
	ev, err := event.New(event.TaskDispatched, "tasks/"+queue, queuesOrigin(), 1)
	if err != nil {
		t.Fatal(err)
	}
	// All of these are due soon, some of them while a list is made.
	last := time.Now().UTC().Truncate(time.Second).Add(2 * time.Second)
	for i := range 500 {
		ev.ID = fmt.Sprint("soon", i)
		b, _ := json.Marshal(ev)
		m := &nats.Msg{Subject: strings.TrimSuffix(w.env.QueueSubject("x"), "q.x") + "delay." + queue + "." + ev.ID, Data: b, Header: nats.Header{}}
		m.Header.Set("Nats-Schedule", "@at "+last.Add(-time.Duration(i%2)*time.Second).Format(time.RFC3339))
		m.Header.Set("Nats-Schedule-Target", w.env.QueueSubject(queue))
		if _, err := w.js.PublishMsgAsync(m); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-w.js.PublishAsyncComplete():
	case <-time.After(time.Minute):
		t.Fatal("NATS takes too long")
	}
	c := w.function(queue, "fn", 5, time.Hour)
	stop, stopped := make(chan struct{}), make(chan error, 1)
	go func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				stopped <- nil
				return
			default:
			}
			for j := range 1 + i%3 {
				if _, err := w.env.Enqueue(context.Background(), queue, tasks.Task{ID: fmt.Sprintf("t%d-%d", i, j), Data: 1, Delay: time.Duration(j%2) * time.Second}, queuesOrigin()); err != nil {
					stopped <- err
					return
				}
			}
			b, err := c.FetchNoWait(3)
			if err != nil {
				stopped <- err
				return
			}
			for m := range b.Messages() {
				_ = m.Ack()
			}
			time.Sleep(time.Millisecond)
		}
	}()
	for i := range 12 {
		for _, args := range [][]string{{"list"}, {"list", queue}, {"show", queue, "stays"}} {
			if i%2 == 0 {
				args = append(args, "-json")
			}
			r := w.do(args...)
			if r.err != nil || args[0] == "show" && !strings.Contains(r.out, "stays") || len(args) == 1 && !strings.Contains(r.out, queue+"  ") {
				t.Errorf("while tasks come and go: %v", r)
			}
			if i%2 == 0 && r.err == nil {
				// Whatever it counts first: there are never fewer than none, nor more than ever were.
				m := queuesObject(t, r.out)
				counts := []any{m["total"]}
				qs, _ := m["queues"].([]any)
				for _, q := range qs {
					q, _ := q.(map[string]any)
					counts = append(counts, q["waiting"], q["inProgress"], q["planned"])
				}
				for _, c := range counts {
					if n, ok := c.(json.Number); ok {
						if n, err := n.Int64(); err != nil || n < 0 || n > 1000000 {
							t.Errorf("while tasks come and go, it counts %v: %s", c, r.out)
						}
					}
				}
			}
		}
	}
	close(stop)
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
}

// Between any two of the command's messages to NATS, all tasks of a queue can be gone.
func TestTaskQueuesGone(t *testing.T) {
	w := newQueuesWorld(t)
	stays, goes := queuesWord("stays"), queuesWord("goes")
	w.add(stays, "x", 0, 1)
	w.function(goes, "fn", 5, time.Hour)
	for _, args := range [][]string{{"list"}, {"list", "-json"}, {"list", goes}, {"list", goes, "-json"}} {
		for n := int64(1); ; n++ {
			for i := range 8 {
				w.add(goes, "", time.Duration(i%2)*time.Hour, i)
			}
			var sent atomic.Int64
			var failed atomic.Value
			address := queuesFront(t, w.url, func(from io.Reader, to io.Writer) {
				b := make([]byte, 1<<16)
				for {
					k, err := from.Read(b)
					if k > 0 && sent.Add(1) == n {
						for _, subj := range []string{w.env.QueueSubject(goes), strings.TrimSuffix(w.env.QueueSubject("x"), "q.x") + "delay." + goes + ".>"} {
							s, err := w.js.Stream(context.Background(), w.env.Stream())
							if err == nil {
								err = s.Purge(context.Background(), jetstream.WithPurgeSubject(subj))
							}
							if err != nil {
								failed.Store(err)
							}
						}
					}
					if _, werr := to.Write(b[:k]); err != nil || werr != nil {
						return
					}
				}
			}, func(from io.Reader, to io.Writer) { _, _ = io.Copy(to, from) })
			r := queuesDo(slices.Concat([]string{"-nats", address, "-project", w.env.Project, "-env", w.env.Env}, args)...)
			if err := failed.Load(); err != nil {
				t.Fatal(err)
			}
			if r.err != nil || r.out == "" || !slices.Contains(args, goes) && !strings.Contains(r.out, stays) {
				t.Errorf("the tasks are gone before message %d to NATS: %v\nwant no error", n, r)
			}
			if sent.Load() < n {
				break
			}
			if n > 1000 {
				t.Fatalf("flyerbase tasks %q sends more than 1000 messages for 9 tasks", args)
			}
		}
	}
}

func TestTaskQueuesMany(t *testing.T) {
	w := newQueuesWorld(t)
	queue := queuesWord("q")
	const n = 2000
	ev, err := event.New(event.TaskDispatched, "tasks/"+queue, queuesOrigin(), strings.Repeat("x", 2500))
	if err != nil {
		t.Fatal(err)
	}
	small, err := event.New(event.TaskDispatched, "tasks/"+queue, queuesOrigin(), 1)
	if err != nil {
		t.Fatal(err)
	}
	// Before them in the stream are those of another queue.
	older := queuesWord("older")
	for i := range n {
		ev.ID = fmt.Sprint("o", i)
		b, _ := json.Marshal(ev)
		if _, err := w.js.PublishAsync(w.env.QueueSubject(older), b); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-w.js.PublishAsyncComplete():
	case <-time.After(time.Minute):
		t.Fatal("NATS takes too long")
	}
	first := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	least := rand.IntN(n)
	for i := range n {
		ev.ID = fmt.Sprint("t", i)
		b, _ := json.Marshal(ev)
		if _, err := w.js.PublishAsync(w.env.QueueSubject(queue), b); err != nil {
			t.Fatal(err)
		}
		due := first.Add(time.Duration(1+rand.IntN(5000)) * time.Second)
		if i == least {
			due = first
		}
		small.ID = ev.ID
		b, _ = json.Marshal(small)
		m := &nats.Msg{Subject: strings.TrimSuffix(w.env.QueueSubject("x"), "q.x") + "delay." + queue + "." + ev.ID, Data: b, Header: nats.Header{}}
		m.Header.Set("Nats-Schedule", "@at "+due.Format(time.RFC3339))
		m.Header.Set("Nats-Schedule-Target", w.env.QueueSubject(queue))
		if _, err := w.js.PublishMsgAsync(m); err != nil {
			t.Fatal(err)
		}
		if i%1000 == 999 {
			select {
			case <-w.js.PublishAsyncComplete():
			case <-time.After(time.Minute):
				t.Fatal("NATS takes too long")
			}
		}
	}
	w.take(w.function(queue, "fn", 5, time.Hour), 5)
	address, read := queuesCounted(t, w.url)
	within := func(limit time.Duration, args ...string) map[string]any {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), limit)
		defer cancel()
		done := make(chan map[string]any, 1)
		go func() {
			r := queuesDo(append(args, "-json", "-nats", address, "-project", w.env.Project, "-env", w.env.Env)...)
			if r.err != nil {
				t.Error(r)
				r.out = "{}"
			}
			done <- queuesObject(t, r.out)
		}()
		select {
		case m := <-done:
			return m
		case <-ctx.Done():
			t.Fatalf("flyerbase tasks %q takes more than %s with %d tasks", args, limit, 2*n)
			return nil
		}
	}
	m := within(30*time.Second, "list")
	if some := read.Load(); some > 4<<20 {
		t.Errorf("list reads %d MB from NATS, want no more of the waiting tasks than the oldest of each queue", some>>20)
	}
	qs, _ := m["queues"].([]any)
	at := slices.IndexFunc(qs, func(q any) bool { return q.(map[string]any)["name"] == queue })
	if len(qs) != 2 || at < 0 {
		t.Fatalf("list prints %d queues, want 2, and %s among them", len(qs), queue)
	}
	q := qs[at].(map[string]any)
	for k, want := range map[string]any{"waiting": json.Number(strconv.Itoa(n - 5)), "inProgress": json.Number("5"), "planned": json.Number(strconv.Itoa(n)), "nextDue": first.Format(time.RFC3339)} {
		if q[k] != want {
			t.Errorf("list says %s %v, want %v", k, q[k], want)
		}
	}
	// It reads the tasks that it prints, not all of them.
	before := read.Load()
	m = within(30*time.Second, "list", queue, "-limit", "7")
	if got, _ := m["tasks"].([]any); len(got) != 7 || m["total"] != json.Number(strconv.Itoa(2*n)) {
		t.Errorf("list -limit 7 prints %d tasks, and the total %v, want %d", len(got), m["total"], 2*n)
	}
	if some := read.Load() - before; some > 4<<20 {
		t.Errorf("list -limit 7 reads %d MB from NATS", some>>20)
	}
	if got, _ := within(time.Minute, "show", queue, fmt.Sprint("t", n-1))["tasks"].([]any); len(got) != 2 {
		t.Errorf("show prints %d tasks, want 2", len(got))
	}
}

// More queues and functions than NATS tells of in one answer, with every sign that a name can have.
func TestTaskQueuesManyQueues(t *testing.T) {
	w := newQueuesWorld(t)
	w.env.Project, w.env.Env = queuesWord("p-")+"-1", queuesWord("e")+"-x"
	w.ensure(w.env)
	functions := map[string]string{}
	for i := range 300 {
		queue := fmt.Sprintf("%s%s%s%d", queuesWord(""), []string{"-", "_", "--", ""}[i%4], queuesWord(""), i)
		w.add(queue, "x", time.Duration(i%3)*time.Hour, i)
		if i%50 != 7 {
			functions[queue] = "fn-" + queue
			w.function(queue, functions[queue], 5, time.Hour)
		}
	}
	w.lists(functions)
	for i, queue := range slices.Sorted(maps.Keys(functions)) {
		if i%60 != 0 {
			continue
		}
		if m := w.one("list", queue); m["function"] != functions[queue] || m["total"] != json.Number("1") {
			t.Errorf("list %s says %v, want one task and the function %s", queue, m, functions[queue])
		}
	}
	long := strings.Repeat("q", 100)
	w.add(long, "x", 0, 1)
	if out := w.fine("show", long, "x"); !strings.HasPrefix(out, queuesLines(w.of(long))) {
		t.Errorf("show of a task in a queue with a long name prints %q", out)
	}
}

// queuesCounted is an address in front of a NATS server, and how many bytes have come from there.
func queuesCounted(t *testing.T, address string) (string, *atomic.Int64) {
	t.Helper()
	n := new(atomic.Int64)
	return queuesFront(t, address, func(from io.Reader, to io.Writer) { _, _ = io.Copy(to, from) },
		func(from io.Reader, to io.Writer) { _, _ = io.Copy(io.MultiWriter(to, queuesCounter{n}), from) }), n
}

// queuesFront is an address in front of a NATS server, with what brings the bytes there and back.
func queuesFront(t *testing.T, address string, there, back func(from io.Reader, to io.Writer)) string {
	t.Helper()
	front, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = front.Close() })
	go func() {
		for {
			from, err := front.Accept()
			if err != nil {
				return
			}
			to, err := net.Dial("tcp", strings.TrimPrefix(address, "nats://"))
			if err != nil {
				_ = from.Close()
				continue
			}
			go func() { there(from, to); _ = to.Close() }()
			go func() { back(to, from); _ = from.Close() }()
		}
	}()
	return "nats://" + front.Addr().String()
}

type queuesCounter struct{ n *atomic.Int64 }

func (c queuesCounter) Write(b []byte) (int, error) { c.n.Add(int64(len(b))); return len(b), nil }

func TestTaskQueuesNotThere(t *testing.T) {
	w := newQueuesWorld(t)
	queue, nowhere := queuesWord("q"), queuesWord("nowhere")
	w.do("list", queue).refused(t, queue, "isn't there")
	w.do("show", queue, "x").refused(t, "isn't there")
	w.add(queue, "x", 0, 1)
	w.add(queue, "p", time.Hour, 1)
	w.shows(queue, "x", 1)
	for _, args := range [][]string{{"list", nowhere}, {"list", nowhere, "-json"}, {"list", queue[:len(queue)-1]}, {"list", queue + "x"}, {"list", "elsewhere"}} {
		w.do(args...).refused(t, args[1], "isn't there")
	}
	w.do("show", nowhere, "x").refused(t, nowhere, "isn't there")
	for _, id := range []string{nowhere, "X", "xx", "*", ">", "p.p"} {
		w.do("show", queue, id).refused(t, id, "isn't there")
		w.do("show", queue, id, "-json").refused(t, id, "isn't there")
	}
	for _, args := range [][]string{{"list"}, {"list", "-json"}, {"list", queue}, {"show", queue, "x"}} {
		queuesDo(append([]string{"-nats", w.url, "-project", nowhere, "-env", w.env.Env}, args...)...).refused(t, nowhere, w.env.Env)
		queuesDo(append([]string{"-nats", w.url, "-project", w.env.Project, "-env", nowhere}, args...)...).refused(t, nowhere, w.env.Project)
	}
	// The names of these come to the same name of a stream, and still it is another environment.
	near := tasks.Env{JS: w.js, Project: nowhere + "-x", Env: "y"}
	w.ensure(near)
	if _, err := near.Enqueue(t.Context(), queue, tasks.Task{ID: "x", Data: 1}, queuesOrigin()); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"list"}, {"list", "-json"}, {"list", queue}, {"list", queue, "-json"}, {"show", queue, "x"}} {
		if r := queuesDo(append([]string{"-nats", w.url, "-project", near.Project, "-env", near.Env}, args...)...); r.err != nil {
			t.Errorf("%v\nwant no error", r)
		}
		queuesDo(append([]string{"-nats", w.url, "-project", nowhere, "-env", "x-y"}, args...)...).refused(t, nowhere, "x-y")
		queuesDo(append([]string{"-nats", w.url, "-project", near.Project, "-env", "Y"}, args...)...).refused(t, near.Project, "Y")
	}
	// Nor is a task that is done.
	c := w.function(queue, "fn", 5, time.Hour)
	w.done(w.take(c, 1)[0])
	w.do("show", queue, "x").refused(t, "x", "isn't there")
	w.shows(queue, "p", 1)
}

type queuesShut struct{}

var errQueuesShut = errors.New("nobody reads this")

func (queuesShut) Write([]byte) (int, error) { return 0, errQueuesShut }

func TestTaskQueuesRefuses(t *testing.T) {
	w := newQueuesWorld(t)
	w.add("q", "x", 0, 1)
	w.add("q", "y", 0, 1)
	w.shows("q", "x", 1)
	for _, args := range [][]string{
		{}, {""}, {"q"}, {"List"}, {"lists"}, {"list", "q", "x"}, {"list", ""}, {"list", "Q"}, {"list", "a.b"}, {"list", "*"}, {"list", ">"}, {"list", "q "}, {"list", strings.Repeat("q", 101)},
		{"show"}, {"show", "q"}, {"show", "q", ""}, {"show", "q", "x", "y"}, {"show", "", "x"}, {"show", "*", "x"}, {"show", "Q", "x"}, {"run", "q", "x"}, {"delete", "q", "x"},
		{"list", "q", "-limit", "0"}, {"list", "q", "-limit", "-1"}, {"list", "q", "-limit", ""}, {"list", "q", "-limit", "x"}, {"list", "q", "-limit", "1.5"}, {"list", "-limit", "5"}, {"show", "q", "x", "-limit", "5"}, {"list", "-limit", "100"},
		{"list", "-project", ""}, {"list", "-env", ""}, {"list", "-project", "a.b"}, {"list", "-env", "*"}, {"list", "-env", ">"}, {"list", "-project", "a b"}, {"list", "q", "-env", "a.>"}, {"list", "-nothing"},
	} {
		// With an address where nothing listens, it would be that which is wrong.
		r := queuesDo(append([]string{"-nats", "nats://127.0.0.1:1"}, args...)...)
		r.refused(t)
		if r.err != nil && (errors.Is(r.err, nats.ErrNoServers) || strings.Contains(r.err.Error(), nats.ErrNoServers.Error())) {
			t.Errorf("%v\nwant it refused without asking anybody", r)
		}
	}
	for _, args := range [][]string{{"list"}, {"list", "q"}, {"show", "q", "x"}} {
		queuesDo(append([]string{"-nats", "nats://127.0.0.1:1"}, args...)...).refused(t, "nats")
		secret := queuesWord("")
		for _, at := range []string{"nats://me:" + secret + "@127.0.0.1:1", "nats://" + secret + "@127.0.0.1:1", "nats://me:" + secret + "@127.0.0.1:x", "nats://me:" + secret + "@[::1", "nats://me:" + secret + "%zz@127.0.0.1:1"} {
			for _, by := range []string{"flag", "environment"} {
				some := args
				if t.Setenv("FLYERBASE_NATS_URL", at); by == "flag" {
					t.Setenv("FLYERBASE_NATS_URL", w.url)
					some = append([]string{"-nats", at}, args...)
				}
				r := queuesDo(some...)
				r.refused(t, "nats")
				if strings.Contains(fmt.Sprint(r.err, r.errout), secret) {
					t.Errorf("%v\nhas the password in it", r)
				}
			}
		}
		for _, more := range [][]string{{}, {"-json"}} {
			all := slices.Concat([]string{"-nats", w.url, "-project", w.env.Project, "-env", w.env.Env}, args, more)
			if err := tasksCmd(all, queuesShut{}, &bytes.Buffer{}); !errors.Is(err, errQueuesShut) {
				t.Errorf("flyerbase tasks %q, with an output that nobody reads: %v, want its error", all, err)
			}
		}
	}
	// Without -nats and the variable, it is the usual address.
	if front, err := net.Listen("tcp", "127.0.0.1:4222"); err == nil {
		var asked atomic.Int64
		go func() {
			for {
				c, err := front.Accept()
				if err != nil {
					return
				}
				asked.Add(1)
				_ = c.Close()
			}
		}()
		t.Setenv("FLYERBASE_NATS_URL", "")
		if err := os.Unsetenv("FLYERBASE_NATS_URL"); err != nil {
			t.Fatal(err)
		}
		for i, args := range [][]string{{"list"}, {"list", "q"}, {"show", "q", "x"}} {
			queuesDo(args...).refused(t, "nats")
			if asked.Load() <= int64(i) {
				t.Errorf("flyerbase tasks %q, without an address, doesn't ask at 127.0.0.1:4222", args)
			}
		}
		_ = front.Close()
	}
	var out bytes.Buffer
	if err := tasksCmd([]string{"-nats", w.url, "-project", w.env.Project, "-env", w.env.Env, "list", "q"}, &out, queuesShut{}); !errors.Is(err, errQueuesShut) || out.Len() > 0 {
		t.Errorf("nobody can be told that no function takes the tasks: %v, and it prints %q, want just the error", err, out.String())
	}
	w.function("q", "fn", 5, time.Hour)
	if err := tasksCmd([]string{"-nats", w.url, "-project", w.env.Project, "-env", w.env.Env, "list", "q", "-limit", "1"}, &out, queuesShut{}); !errors.Is(err, errQueuesShut) || out.Len() > 0 {
		t.Errorf("nobody can be told that there are more: %v, and it prints %q, want just the error", err, out.String())
	}
}

// The program itself, signed in to a NATS that wants that, its help and its docs.
func TestTaskQueuesProgram(t *testing.T) {
	kp, err := nkeys.CreateUser()
	if err != nil {
		t.Fatal(err)
	}
	public, err := kp.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	seed, err := kp.Seed()
	if err != nil {
		t.Fatal(err)
	}
	s, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir(), NoLog: true, NoSigs: true, Nkeys: []*server.NkeyUser{{Nkey: public}}})
	if err != nil {
		t.Fatal(err)
	}
	go s.Start()
	t.Cleanup(s.Shutdown)
	if !s.ReadyForConnections(10 * time.Second) {
		t.Fatal("nats server not ready")
	}
	nc, err := nats.Connect(s.ClientURL(), nats.Nkey(public, kp.Sign))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	// The environment is the usual one, so no flag is needed.
	w := &queuesWorld{t: t, nc: nc, js: js, url: s.ClientURL(), env: tasks.Env{JS: js, Project: "demo", Env: "dev"}, had: map[uint64]bool{}}
	w.ensure(w.env)
	queue := queuesWord("q")
	w.add(queue, "a", 0, 1)
	w.add(queue, "b", time.Hour, 1)
	w.function(queue, "fn", 5, time.Hour)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	run := func(as string, args ...string) (stdout, stderr string, exit int) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), exe, args...)
		for _, kv := range os.Environ() {
			if !strings.HasPrefix(kv, "FLYERBASE_") {
				cmd.Env = append(cmd.Env, kv)
			}
		}
		cmd.Env = append(cmd.Env, queuesEnv+"=1", "GORACE=atexit_sleep_ms=0", "TZ=Asia/Tokyo", "FLYERBASE_NATS_URL="+w.url, "FLYERBASE_NATS_NKEY="+as)
		var out, errs bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errs
		if err := cmd.Run(); err != nil && cmd.ProcessState == nil {
			t.Fatal(err)
		}
		return out.String(), errs.String(), cmd.ProcessState.ExitCode()
	}
	if out, errs, exit := run(string(seed), "tasks", "list", queue); exit != 0 || out != queuesLines(w.of(queue)) || errs != "" {
		t.Errorf("exit status %d, %q, %q", exit, out, errs)
	}
	stamp := regexp.MustCompile(`[0-9]{4}-[0-9]{2}-[0-9]{2}T[^\s",]*`)
	for _, args := range [][]string{{"list"}, {"list", "-json"}, {"list", queue, "-json"}, {"show", queue, "a"}, {"show", queue, "b", "-json"}} {
		out, errs, exit := run(string(seed), append([]string{"tasks"}, args...)...)
		var known []string
		for _, t := range w.of(queue) {
			known = append(known, t.added, t.due)
		}
		if exit != 0 || errs != "" || !stamp.MatchString(out) {
			t.Errorf("%q: exit status %d, %q, %q", args, exit, out, errs)
		}
		out, _, _ = strings.Cut(out, `"event"`) // that one is as it is stored
		for _, at := range stamp.FindAllString(out, -1) {
			if !slices.Contains(known, at) {
				t.Errorf("%q in Tokyo prints the time %s, want it in UTC, one of %q", args, at, known)
			}
		}
	}
	if out, errs, exit := run("", "tasks", "list"); exit != 1 || out != "" || !strings.Contains(errs, "nats") {
		t.Errorf("without a sign-in: exit status %d, %q, %q", exit, out, errs)
	}
	out, errs, exit := run("", "tasks", "-h")
	if exit != 0 {
		t.Errorf("flyerbase tasks -h exits with %d", exit)
	}
	for _, word := range []string{"list", "show", "-limit", "-json", "-nats", "-project", "-env"} {
		if !strings.Contains(out+errs, word) {
			t.Errorf("flyerbase tasks -h doesn't name %s", word)
		}
	}
	out, errs, _ = run("", "-h")
	if !regexp.MustCompile(`(?m)^  tasks  `).MatchString(out + errs) {
		t.Error("flyerbase -h doesn't name tasks among the commands")
	}
	docs, err := os.ReadFile(filepath.Join(queuesRepo, "docs", "functions.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(docs), "\n### Task queues\n")
	section, _, _ = strings.Cut(section, "\n## ")
	for _, line := range []string{"flyerbase tasks list\n", "flyerbase tasks list thumbnails\n", "flyerbase tasks show thumbnails photo-42\n"} {
		if !strings.Contains(section, line) {
			t.Errorf("docs/functions.md, under Task queues, doesn't show %q", line)
		}
	}
}

// queuesRepo is the repository, from where the tests start.
var queuesRepo = func() string {
	dir, _ := os.Getwd()
	return filepath.Dir(filepath.Dir(dir))
}()

func TestTaskQueuesDemo(t *testing.T) {
	w := newQueuesWorld(t)
	for i := range 3 {
		w.add("thumbnails", fmt.Sprint("photo-", 41+i), 0, map[string]any{"file": fmt.Sprintf("flyers/%d.png", 41+i)})
	}
	w.add("reminders", "jazz-night", 26*time.Hour, map[string]any{"flyer": "jazz-night"})
	w.take(w.function("thumbnails", "fn-thumbnails", 5, time.Hour), 1)
	w.lists(map[string]string{"thumbnails": "fn-thumbnails"})
	w.listsOne("thumbnails", "fn-thumbnails", 100)
	w.listsOne("reminders", "", 100)
	w.shows("thumbnails", "photo-42", 1)
	if testing.Verbose() {
		for _, args := range [][]string{{"list"}, {"list", "thumbnails"}, {"list", "reminders"}, {"show", "thumbnails", "photo-42"}} {
			r := w.do(args...)
			fmt.Printf("$ flyerbase tasks %s\n%s%s", strings.Join(args, " "), r.out, r.errout)
		}
	}
}
