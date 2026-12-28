package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/dispatch"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/tasks"
)

// These use the world of task_queues_test.go: an environment with its queues.

// removed is a task as `tasks delete -json` names it.
type removed struct{ id, state string }

func (w *queuesWorld) settings() string {
	w.t.Helper()
	info, err := w.stream().Info(w.t.Context())
	if err != nil {
		w.t.Fatal(err)
	}
	all := map[string]any{"": info.Config}
	list := w.stream().ListConsumers(w.t.Context())
	for c := range list.Info() {
		all[c.Name] = c.Config
	}
	if list.Err() != nil {
		w.t.Fatal(list.Err())
	}
	b, _ := json.Marshal(all)
	return string(b)
}

// takesOut runs the command, for one id or with -all, and wants that it takes out those tasks and
// says so, and that all else is as it was.
func (w *queuesWorld) takesOut(function, queue string, id *string) {
	w.t.Helper()
	before, settings := w.tasks(), w.settings()
	var gone, stay []queuesTask
	for _, t := range before {
		if t.queue == queue && (id == nil || t.id == *id) {
			gone = append(gone, t)
		} else {
			stay = append(stay, t)
		}
	}
	if id != nil && len(gone) == 0 {
		w.t.Fatalf("the test has no task %q", *id)
	}
	args := []string{"delete", queue}
	if id != nil {
		args = append(args, *id)
	} else {
		args = slices.Insert(args, rand.IntN(3), []string{"-all", "--all", "-all=true"}[rand.IntN(3)])
	}
	if rand.IntN(2) == 0 {
		objects := []any{}
		for _, t := range gone {
			objects = append(objects, map[string]any{"id": t.id, "state": t.state})
		}
		if m, want := w.one(args...), map[string]any{"queue": queue, "deleted": objects}; !reflect.DeepEqual(m, want) {
			w.t.Errorf("tasks %q -json prints\n%v\nwant\n%v", args, m, want)
		}
	} else {
		r := w.do(args...)
		want := fmt.Sprintf("%s\t%d deleted\n", queue, len(gone))
		if id != nil {
			want = strings.Repeat(queuesEscaped(*id)+"\tdeleted\n", len(gone))
		}
		if r.err != nil || r.out != want {
			w.t.Errorf("%v\nwant no error, and\n%s", r, want)
		}
		notes := slices.Collect(strings.Lines(r.errout))
		given := slices.DeleteFunc(slices.Clone(gone), func(t queuesTask) bool { return t.state != "inProgress" })
		if len(notes) != len(given) {
			w.t.Errorf("%v\nwant a line on the error output for each of the %d tasks that the function had been given", r, len(given))
		} else {
			for i, t := range given {
				if !strings.Contains(notes[i], queuesEscaped(t.id)) || !strings.Contains(notes[i], function) {
					w.t.Errorf("the error output says %q, want there the task %q and the function %s", notes[i], t.id, function)
				}
			}
		}
	}
	if after := w.tasks(); !reflect.DeepEqual(after, stay) {
		w.t.Errorf("tasks %q leaves\n%v\nwant\n%v", args, after, stay)
	}
	if now := w.settings(); now != settings {
		w.t.Errorf("tasks %q changes the stream or its consumers from\n%s\nto\n%s", args, settings, now)
	}
}

// again publishes a task's event once more, as a new task with its id after ten minutes.
func (w *queuesWorld) again(t queuesTask) {
	w.t.Helper()
	if _, err := w.js.Publish(w.t.Context(), w.env.QueueSubject(t.queue), t.event); err != nil {
		w.t.Fatal(err)
	}
}

func (w *queuesWorld) task(queue, id string) queuesTask {
	w.t.Helper()
	for _, t := range w.of(queue) {
		if t.id == id {
			return t
		}
	}
	w.t.Fatalf("there is no task %q in %s", id, queue)
	return queuesTask{}
}

func (w *queuesWorld) nothingComes(c jetstream.Consumer) {
	w.t.Helper()
	b, err := c.Fetch(10, jetstream.FetchMaxWait(400*time.Millisecond))
	if err != nil {
		w.t.Fatal(err)
	}
	for m := range b.Messages() {
		w.t.Errorf("the function gets %s", m.Data())
	}
}

// One task goes, wherever it is on its way, and no other one.
func TestTaskDeleteOne(t *testing.T) {
	w := newQueuesWorld(t)
	queue := queuesWord("q")
	ids := make([]string, 7)
	for i := range ids {
		ids[i] = queuesWord("id-")
		w.add(queue, ids[i], 0, i)
	}
	held, failed, last, twice := ids[0], ids[1], ids[2], ids[3]
	planned := queuesWord("p-")
	w.add(queue, planned, time.Hour, 1)
	for _, near := range []string{planned + ".x", planned + "0", strings.ToUpper(planned)} {
		w.add(queue, near, time.Hour, 1)
	}
	for _, near := range []string{held + "0", strings.ToUpper(held), held[:len(held)-1]} {
		w.add(queue, near, 0, 1)
	}
	for _, other := range []string{queue + "2", queue + "-2", "2-" + queue} {
		for _, id := range []string{held, planned} {
			w.add(other, id, 0, "elsewhere")
		}
		w.add(other, planned+"-later", time.Hour, "elsewhere")
	}
	// Two that are there with one id: one that is planned, and one that waits.
	w.add(queue, "both", time.Hour, 1)
	w.again(w.task(queue, "both"))
	w.takesOut("", queue, &planned)
	w.takesOut("", queue, &ids[6]) // one that waits, and no function takes them
	fn := queuesWord("fn-")
	c := w.function(queue, fn, 5, time.Hour)
	ms := w.take(c, 4)
	if err := ms[1].NakWithDelay(200 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
	w.again(w.task(queue, twice)) // in progress once, and waiting once
	for _, id := range []string{"both", held, failed, twice} {
		w.takesOut(fn, queue, &id)
	}
	// That their attempts end now changes nothing.
	for _, end := range []func() error{ms[0].Nak, func() error { return ms[3].DoubleAck(t.Context()) }} {
		if err := end(); err != nil {
			t.Fatal(err)
		}
	}
	w.takesOut(fn, queue, &last)
	left := w.of(queue)
	waiting := slices.DeleteFunc(slices.Clone(left), func(t queuesTask) bool { return t.state != "waiting" })
	for i, m := range w.take(c, len(waiting)) {
		if !bytes.Equal(m.Data(), waiting[i].event) {
			t.Errorf("the function gets %s, want %s", m.Data(), waiting[i].event)
		}
		w.done(m)
	}
	w.nothingComes(c)
	if got := w.of(queue); len(got) != 4-1 {
		t.Errorf("there are %d tasks left, want the 3 that are planned", len(got))
	}
}

// After its last attempt a task that failed is still in the queue, until this.
func TestTaskDeleteGivenUp(t *testing.T) {
	w := newQueuesWorld(t)
	queue, fn := queuesWord("q"), queuesWord("fn-")
	for i := range 4 {
		w.add(queue, fmt.Sprint("t", i), 0, i)
	}
	c := w.function(queue, fn, 1, 100*time.Millisecond)
	w.take(c, 2)
	deadline := time.Now().Add(20 * time.Second)
	for info, err := c.Info(t.Context()); err != nil || info.NumAckPending != 0; info, err = c.Info(t.Context()) {
		if err != nil || time.Now().After(deadline) {
			t.Fatalf("NATS doesn't give up the tasks after the last attempt: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	id := "t0"
	w.takesOut(fn, queue, &id)
	w.takesOut(fn, queue, nil)
	w.nothingComes(c)
}

// A queue is emptied, and the function goes on with what comes next.
func TestTaskDeleteAll(t *testing.T) {
	w := newQueuesWorld(t)
	queue := queuesWord("q")
	for i := range 103 + rand.IntN(5) { // more than list prints
		for _, q := range []string{queue, queue + "-2"} {
			w.add(q, queuesWord(""), time.Duration(i%3/2)*time.Hour, i)
		}
	}
	fn := queuesWord("fn-")
	c := w.function(queue, fn, 5, time.Hour)
	w.function(queue+"-2", fn+"-2", 5, time.Hour)
	ms := w.take(c, 5)
	if err := ms[1].Nak(); err != nil {
		t.Fatal(err)
	}
	w.takesOut(fn, queue, nil)
	w.takesOut(fn, queue, nil) // there is none now, and that is no error
	if out := w.fine("delete", queue, "-all"); out != queue+"\t0 deleted\n" {
		t.Errorf("delete -all of an empty queue prints %q", out)
	}
	if m, want := w.one("delete", queue, "-all"), map[string]any{"queue": queue, "deleted": []any{}}; !reflect.DeepEqual(m, want) {
		t.Errorf("delete -all -json of an empty queue prints %v, want %v", m, want)
	}
	w.nothingComes(c)
	w.add(queue, "next", 0, 1)
	if m := w.take(c, 1)[0]; !strings.Contains(string(m.Data()), `"next"`) {
		t.Errorf("the function gets %s, want the task that came after that", m.Data())
	}
	// Queues that nobody takes from: one that only waits, and one that is only planned.
	for i, delay := range []time.Duration{0, time.Hour} {
		alone := fmt.Sprint(queue, "-alone", i)
		w.add(alone, "x", delay, 1)
		w.add(alone, "y", delay, 1)
		w.takesOut("", alone, nil)
		w.do("delete", alone, "-all").refused(t, alone, "isn't there")
	}
}

func TestTaskDeleteOddIDs(t *testing.T) {
	w := newQueuesWorld(t)
	queue, secret := queuesWord("q"), queuesWord("secret-")
	ids := []string{queuesOdd(), queuesOdd(), "a\u202e\u009b\x1b[2J\r\nb\x00\x7f\u2066" + queuesWord(""), strings.Repeat("é", 250), ".", "..", "*", ">", "~", "a", "A", "a.b", "%2E", queue + "/x"}
	for i, id := range ids {
		w.add(queue, id, time.Duration(i%2)*time.Hour, secret)
		w.add(queue+"-r", id, time.Duration((i+1)%2)*time.Hour, map[string]any{secret: 1})
	}
	fn := queuesWord("fn-")
	w.take(w.function(queue, fn, 5, time.Hour), 4)
	for _, i := range rand.Perm(len(ids)) {
		w.takesOut(fn, queue, &ids[i])
		w.takesOut("", queue+"-r", &ids[i])
	}
	// Ids that look like flags stand after two dashes.
	flags := []string{"-all", "-json", "--", "-" + queuesWord("")}
	for _, id := range append(flags, "stays") {
		w.add(queue, id, 0, secret)
	}
	at := []string{"-nats", w.url, "-project", w.env.Project, "-env", w.env.Env}
	for i, id := range flags {
		r := queuesDo(append(slices.Clone(at), "delete", queue, "--", id)...)
		if r.err != nil || r.out != id+"\tdeleted\n" || r.errout != "" || len(w.of(queue)) != len(flags)-i {
			t.Errorf("%v\nwant that %q alone is deleted", r, id)
		}
	}
	w.add(queue, "again", 0, secret)
	for _, args := range [][]string{{"delete", queue, "stays"}, {"delete", queue, "-all", "-json"}, {"delete", queue, "stays"}, {"delete", queue, "stays", "-json"}} {
		if r := w.do(args...); strings.Contains(r.String(), secret) || strings.Contains(r.String(), "user-") {
			t.Errorf("%v\nhas what was in a task, or who added it", r)
		}
	}
}

func TestTaskDeleteMany(t *testing.T) {
	w := newQueuesWorld(t)
	queue := queuesWord("q")
	const n = 1000
	ev, err := event.New(event.TaskDispatched, "tasks/"+queue, queuesOrigin(), strings.Repeat("x", 1000))
	if err != nil {
		t.Fatal(err)
	}
	var want []any
	for i := range n {
		for _, q := range []string{queue + "-2", queue} {
			ev.ID = fmt.Sprint("t", i)
			b, _ := json.Marshal(ev)
			if _, err := w.js.PublishAsync(w.env.QueueSubject(q), b); err != nil {
				t.Fatal(err)
			}
			ev.ID = fmt.Sprint("p", i)
			b, _ = json.Marshal(ev)
			m := &nats.Msg{Subject: strings.TrimSuffix(w.env.QueueSubject("x"), "q.x") + "delay." + q + "." + ev.ID, Data: b, Header: nats.Header{}}
			m.Header.Set("Nats-Schedule", "@at "+time.Now().UTC().Add(time.Hour).Format(time.RFC3339))
			m.Header.Set("Nats-Schedule-Target", w.env.QueueSubject(q))
			if _, err := w.js.PublishMsgAsync(m); err != nil {
				t.Fatal(err)
			}
		}
		if i != n-1 {
			want = append(want, map[string]any{"id": fmt.Sprint("t", i), "state": "waiting"})
		}
		want = append(want, map[string]any{"id": fmt.Sprint("p", i), "state": "planned"})
		if i%500 == 499 {
			select {
			case <-w.js.PublishAsyncComplete():
			case <-time.After(time.Minute):
				t.Fatal("NATS takes too long")
			}
		}
	}
	start := time.Now()
	last := fmt.Sprint("t", n-1)
	if out := w.fine("delete", queue, last); out != last+"\tdeleted\n" {
		t.Errorf("delete of the last one prints %q", out)
	}
	if m := w.one("delete", queue, "-all"); !reflect.DeepEqual(m["deleted"], want) {
		got, _ := m["deleted"].([]any)
		t.Errorf("delete -all -json names %d tasks, want %d, the oldest first", len(got), len(want))
	}
	if took := time.Since(start); took > time.Minute {
		t.Errorf("this took %s", took)
	}
	info, err := w.stream().Info(t.Context(), jetstream.WithSubjectFilter(">"))
	if err != nil {
		t.Fatal(err)
	}
	if len(info.State.Subjects) != 1+n || info.State.Subjects[w.env.QueueSubject(queue+"-2")] != n || info.State.Msgs != 2*n {
		t.Errorf("%d messages are left, on %d subjects, want all of the other queue and none else", info.State.Msgs, len(info.State.Subjects))
	}
}

// deleteFront is an address in front of a NATS server that calls between before it hands on the
// client's nth request to JetStream, once all requests before it have their answers. It says how
// many requests there were.
func deleteFront(t *testing.T, address string, n int, between func()) (string, func() int) {
	t.Helper()
	var mu sync.Mutex
	asked, open := 0, map[string]bool{}
	settled := sync.NewCond(&mu)
	// message copies one message of the protocol: a line, and what belongs to it.
	message := func(r *bufio.Reader, before func(line []string)) ([]byte, error) {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return nil, err
		}
		words := strings.Fields(string(line))
		if len(words) > 0 && slices.Contains([]string{"PUB", "HPUB", "MSG", "HMSG"}, strings.ToUpper(words[0])) {
			size, err := strconv.Atoi(words[len(words)-1])
			if err != nil {
				return nil, err
			}
			rest := make([]byte, size+2)
			if _, err := io.ReadFull(r, rest); err != nil {
				return nil, err
			}
			line = append(line, rest...)
			before(words)
		}
		return line, nil
	}
	pump := func(from io.Reader, to io.Writer, before func([]string)) {
		r := bufio.NewReader(from)
		for {
			m, err := message(r, before)
			if err != nil {
				return
			}
			if _, err := to.Write(m); err != nil {
				return
			}
		}
	}
	at := queuesFront(t, address, func(from io.Reader, to io.Writer) {
		pump(from, to, func(words []string) {
			if !strings.HasPrefix(words[1], "$JS.API.") || len(words) < 4 {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if asked++; asked == n {
				for len(open) > 0 {
					settled.Wait()
				}
				mu.Unlock()
				between()
				mu.Lock()
			}
			open[words[2]] = true
		})
	}, func(from io.Reader, to io.Writer) {
		pump(from, to, func(words []string) {
			mu.Lock()
			defer mu.Unlock()
			delete(open, words[1])
			settled.Broadcast()
		})
	})
	return at, func() int { mu.Lock(); defer mu.Unlock(); return asked }
}

func (r queuesRun) removed(t *testing.T) []removed {
	t.Helper()
	list, ok := queuesObject(t, r.out)["deleted"].([]any)
	if !ok {
		t.Fatalf("%v\nwant the list deleted", r)
	}
	var out []removed
	for _, one := range list {
		m, _ := one.(map[string]any)
		out = append(out, removed{fmt.Sprint(m["id"]), fmt.Sprint(m["state"])})
	}
	return out
}

// Between any two of the command's requests the function gets a task, or is done with one, or
// somebody adds two. What it names is what it took out, no more and no less.
func TestTaskDeleteMeanwhile(t *testing.T) {
	w := newQueuesWorld(t)
	for _, what := range []string{"gets", "done", "new"} {
		for _, id := range []string{"-all", "held", "next"} {
			if what == "new" && id != "-all" {
				continue
			}
			for n := 1; ; n++ {
				queue := queuesWord("q")
				w.add(queue, "held", 0, 1)
				w.add(queue, "next", 0, 1)
				w.add(queue, "x", 0, 1)
				w.add(queue, "p", time.Hour, 1)
				c := w.function(queue, "fn-"+queue, 5, time.Hour)
				held := w.take(c, 1)[0]
				there := func() (ids []string) {
					for _, t := range w.of(queue) {
						ids = append(ids, t.id)
					}
					return ids
				}
				given, done, begun := []string{"held"}, "", false
				at, asked := deleteFront(t, w.url, n, func() {
					before := there()
					begun = len(before) < 4 && id == "-all"
					switch what {
					case "gets":
						b, err := c.FetchNoWait(1)
						if err != nil {
							t.Error(err)
							return
						}
						for m := range b.Messages() {
							var ev event.Event
							_ = json.Unmarshal(m.Data(), &ev)
							given = append(given, ev.ID)
						}
					case "done":
						if err := held.DoubleAck(t.Context()); err != nil {
							t.Error(err)
						}
						if slices.Contains(before, "held") {
							done = "held"
						}
					case "new":
						w.add(queue, "new", 0, 1)
						w.add(queue, "newp", time.Hour, 1)
					}
				})
				r := queuesDo("-nats", at, "-project", w.env.Project, "-env", w.env.Env, "delete", "-json", queue, id)
				happened := asked() >= n
				left := there()
				switch {
				case done == "held" && id == "held":
					r.refused(t, "held", "isn't there")
				case r.err != nil:
					t.Errorf("%s, before request %d: %v\nwant no error", what, n, r)
				default:
					want := []string{id}
					if id == "-all" {
						want = []string{"held", "next", "x", "p"}
						if what == "new" && happened {
							want = append(want, "new", "newp")
						}
						want = slices.DeleteFunc(want, func(id string) bool { return id == done || slices.Contains(left, id) })
					}
					var got []string
					for _, one := range r.removed(t) {
						got = append(got, one.id)
						if slices.Contains(given, one.id) && one.state != "inProgress" {
							t.Errorf("%s, before request %d: %v\nwant %s in progress, since the function had been given it", what, n, r, one.id)
						}
					}
					if !slices.Equal(got, want) {
						t.Errorf("%s, before request %d: the command says that it took out %q, want %q, which it did", what, n, got, want)
					}
					for _, first := range []string{"held", "next", "x", "p"} {
						if id == "-all" && slices.Contains(left, first) {
							t.Errorf("%s, before request %d: %s is still there after delete -all", what, n, first)
						}
					}
				}
				if begun && what == "new" && (!slices.Contains(left, "new") || !slices.Contains(left, "newp")) {
					t.Errorf("tasks that came when delete -all was at work already, before request %d, are gone too: there are %q", n, left)
				}
				if err := w.stream().Purge(t.Context()); err != nil {
					t.Fatal(err)
				}
				if !happened {
					if n < 4 {
						t.Fatalf("the test sees only %d requests", n-1)
					}
					break
				}
			}
		}
	}
}

// A planned task comes due between any two of the command's requests: then it is in the queue as a
// new message, and has to go all the same.
func TestTaskDeleteDue(t *testing.T) {
	w := newQueuesWorld(t)
	var wg sync.WaitGroup
	defer wg.Wait()
	for _, id := range []string{"soon", "-all"} {
		try := func(n int, delay time.Duration) func() int {
			e := tasks.Env{JS: w.js, Project: queuesWord("p"), Env: "e"}
			w.ensure(e)
			for _, task := range []tasks.Task{{ID: "first", Data: 1}, {ID: "soon", Data: 1, Delay: delay}, {ID: "later", Data: 1, Delay: time.Hour}} {
				if _, err := e.Enqueue(t.Context(), "q", task, queuesOrigin()); err != nil {
					t.Fatal(err)
				}
			}
			s, err := w.js.Stream(t.Context(), e.Stream())
			if err != nil {
				t.Fatal(err)
			}
			planned := strings.TrimSuffix(e.QueueSubject("x"), "q.x") + "delay.q.soon"
			at, asked := deleteFront(t, w.url, n, func() {
				for range 1000 {
					if _, err := s.GetLastMsgForSubject(t.Context(), planned); errors.Is(err, jetstream.ErrMsgNotFound) {
						return
					}
					time.Sleep(5 * time.Millisecond)
				}
				t.Error("the planned task never comes due")
			})
			run := func() {
				r := queuesDo("-nats", at, "-project", e.Project, "-env", e.Env, "delete", "q", "-json", id)
				if r.err != nil {
					t.Errorf("the task comes due before request %d: %v\nwant no error", n, r)
					return
				}
				want := []string{"soon"}
				if id == "-all" {
					want = []string{"first", "later", "soon"}
				}
				var got []string
				for _, one := range r.removed(t) {
					got = append(got, one.id)
				}
				slices.Sort(got)
				if !slices.Equal(got, want) {
					t.Errorf("the task comes due before request %d of %q: the command names %q, want %q", n, r.args, got, want)
				}
				info, err := s.Info(t.Context())
				if err != nil {
					t.Error(err)
				} else if left := 3 - len(want); int(info.State.Msgs) != left {
					t.Errorf("the task comes due before request %d of %q: %d tasks are left, want %d", n, r.args, info.State.Msgs, left)
				}
			}
			if n == 0 {
				run()
			} else {
				wg.Go(run)
			}
			return asked
		}
		for n := range try(0, time.Hour)() {
			try(n+1, time.Second)
		}
	}
}

// The function that a real dispatcher calls isn't called again for a task that is gone.
func TestTaskDeleteFunction(t *testing.T) {
	w := newQueuesWorld(t)
	queue := queuesWord("q")
	calls, answer := make(chan string, 100), make(chan int, 100)
	fn := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		calls <- r.Header.Get("Ce-Id")
		select {
		case status := <-answer:
			rw.WriteHeader(status)
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(fn.Close)
	name := queuesWord("fn-")
	d := &dispatch.Dispatcher{JS: w.js}
	t.Cleanup(d.Stop)
	t.Cleanup(func() { close(answer) })
	err := d.Apply(t.Context(), []dispatch.Trigger{{Name: name, URL: fn.URL, Queue: queue, Stream: w.env.Stream(), Filter: w.env.QueueSubject(queue), Concurrency: 1, MaxAckPending: 1,
		MaxDeliver: 50, Backoff: []time.Duration{50 * time.Millisecond}, Timeout: 20 * time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	call := func(want string) {
		t.Helper()
		select {
		case got := <-calls:
			if got != want {
				t.Fatalf("the function is called with %s, want %s", got, want)
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("the function isn't called with %s", want)
		}
	}
	w.add(queue, "bad", 0, 1)
	call("bad")
	answer <- http.StatusInternalServerError
	call("bad") // it keeps failing
	r := w.do("delete", queue, "bad")
	if r.err != nil || r.out != "bad\tdeleted\n" || !strings.Contains(r.errout, "bad") || !strings.Contains(r.errout, name) {
		t.Errorf("%v\nwant that bad is deleted, and that %s may be working on it", r, name)
	}
	answer <- http.StatusInternalServerError
	time.Sleep(300 * time.Millisecond)
	w.add(queue, "good", 0, 1)
	call("good")
	answer <- http.StatusOK
	deadline := time.Now().Add(20 * time.Second)
	for len(w.of(queue)) > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("there are still %v", w.of(queue))
		}
		time.Sleep(10 * time.Millisecond)
	}
	w.do("delete", queue, "good").refused(t, "good", "isn't there")
	// As today, an id is remembered for a while.
	if got, err := w.env.Enqueue(t.Context(), queue, tasks.Task{ID: "bad", Data: 1}, queuesOrigin()); err != nil || !got.Duplicate {
		t.Errorf("a new task with the id of the one that was taken out: %+v, %v, want it dropped", got, err)
	}
}

func TestTaskDeleteNotThere(t *testing.T) {
	w := newQueuesWorld(t)
	queue, nowhere := queuesWord("q"), queuesWord("nowhere")
	id := "x"
	w.add(queue, id, 0, 1)
	w.add(queue, "p", time.Hour, 1)
	w.add(queue, "stays", 0, 1)
	w.takesOut("", queue, &id)
	idle := queuesWord("idle")
	w.function(idle, "fn-"+idle, 5, time.Hour)
	// Another environment whose stream has the same name as that of one that isn't there.
	near := tasks.Env{JS: w.js, Project: nowhere + "-x", Env: "y"}
	w.ensure(near)
	for _, delay := range []time.Duration{0, time.Hour} {
		if _, err := near.Enqueue(t.Context(), queue, tasks.Task{ID: fmt.Sprint("n", delay), Data: 1, Delay: delay}, queuesOrigin()); err != nil {
			t.Fatal(err)
		}
	}
	before := w.tasks()
	odd := "\u202egone\x1b[2J" + queuesWord("")
	for _, id := range []string{"x", "X", "stay", "stays2", "*", ">", "p.p", "P", odd} {
		w.do("delete", queue, id).refused(t, queuesEscaped(id), "isn't there")
		w.do("delete", "-json", queue, id).refused(t, queuesEscaped(id), "isn't there")
	}
	w.do("delete", idle, "x").refused(t, "x", "isn't there")
	for _, q := range []string{nowhere, queue + "x", queue[:len(queue)-1], "elsewhere"} {
		for _, args := range [][]string{{"delete", q, "stays"}, {"delete", q, "-all"}, {"delete", q, "-all", "-json"}} {
			w.do(args...).refused(t, q, "isn't there")
		}
	}
	for _, args := range [][]string{{"delete", queue, "-all"}, {"delete", queue, "n0s"}, {"delete", queue, "-all", "-json"}} {
		queuesDo(append([]string{"-nats", w.url, "-project", nowhere, "-env", "x-y"}, args...)...).refused(t, nowhere, "x-y")
		queuesDo(append([]string{"-nats", w.url, "-project", nowhere, "-env", w.env.Env}, args...)...).refused(t, nowhere, w.env.Env)
	}
	if after := w.tasks(); !reflect.DeepEqual(after, before) {
		t.Errorf("there are now\n%v\nwant\n%v", after, before)
	}
	s, err := w.js.Stream(t.Context(), near.Stream())
	if err != nil {
		t.Fatal(err)
	}
	if info := s.CachedInfo(); info.State.Msgs != 2 {
		t.Errorf("the other environment has %d tasks left, want 2", info.State.Msgs)
	}
}

func TestTaskDeleteRefuses(t *testing.T) {
	w := newQueuesWorld(t)
	for _, id := range []string{"x", "y", "-all"} {
		w.add("q", id, 0, 1)
	}
	w.add("q", "p", time.Hour, 1)
	before := w.tasks()
	for _, args := range [][]string{
		{"delete"}, {"delete", "-all"}, {"delete", "q"}, {"delete", "q", "-all=false"}, {"delete", "q", ""}, {"delete", "q", "", "-all"}, {"delete", "q", "x", "-all"}, {"delete", "-all", "q", "x"},
		{"delete", "q", "x", "y"}, {"delete", "q", "q", "-all"}, {"delete", "", "x"}, {"delete", "", "-all"}, {"delete", "*", "-all"}, {"delete", ">", "-all"}, {"delete", "Q", "x"}, {"delete", "q.x", "-all"},
		{"delete", "q", "-all", "-limit", "1"}, {"delete", "q", "x", "-limit", "1"}, {"delete", "q", "-all=x"}, {"delete", "q", "x", "-force"}, {"Delete", "q", "x"}, {"remove", "q", "x"}, {"q", "-all"}, {"-all"},
		{"list", "-all"}, {"list", "q", "-all"}, {"show", "q", "x", "-all"}, {"show", "q", "-all"},
		{"delete", "q", "-all", "-project", ""}, {"delete", "q", "-all", "-env", "*"}, {"delete", "q", "x", "-env", "a.>"},
	} {
		// With an address where nothing listens, it would be that which is wrong.
		r := queuesDo(append([]string{"-nats", "nats://127.0.0.1:1"}, args...)...)
		r.refused(t)
		if r.err != nil && strings.Contains(r.err.Error(), nats.ErrNoServers.Error()) {
			t.Errorf("%v\nwant it refused without asking anybody", r)
		}
		queuesDo(append([]string{"-nats", w.url, "-project", w.env.Project, "-env", w.env.Env}, args...)...).refused(t)
	}
	if after := w.tasks(); !reflect.DeepEqual(after, before) {
		t.Fatalf("there are now\n%v\nwant\n%v", after, before)
	}
	secret := queuesWord("")
	for _, args := range [][]string{{"delete", "q", "x"}, {"delete", "q", "-all"}} {
		r := queuesDo(append([]string{"-nats", "nats://me:" + secret + "@127.0.0.1:1"}, args...)...)
		if r.refused(t, "nats"); strings.Contains(fmt.Sprint(r.err)+r.errout, secret) {
			t.Errorf("%v\nhas the password in the error", r)
		}
	}
	// NATS refuses it, here since the stream lets nobody delete.
	locked := tasks.Env{JS: w.js, Project: queuesWord("p"), Env: "e"}
	config := locked.StreamConfig()
	config.DenyDelete, config.DenyPurge = true, true
	if _, err := w.js.CreateStream(t.Context(), config); err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"waits", "planned"} {
		if _, err := locked.Enqueue(t.Context(), "q", tasks.Task{ID: id, Data: 1, Delay: time.Duration(i) * time.Hour}, queuesOrigin()); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"waits", "planned", "-all"} {
		r := queuesDo("-nats", w.url, "-project", locked.Project, "-env", locked.Env, "delete", "q", id)
		if r.refused(t, "nats"); r.err != nil && strings.Contains(r.err.Error(), "isn't there") {
			t.Errorf("%v\nwant the error that NATS gives", r)
		}
	}
	// It goes, and nobody can be told.
	flags := []string{"-nats", w.url, "-project", w.env.Project, "-env", w.env.Env, "delete", "q"}
	if err := tasksCmd(append(slices.Clone(flags), "x"), queuesShut{}, &bytes.Buffer{}); !errors.Is(err, errQueuesShut) {
		t.Errorf("with an output that nobody reads: %v, want its error", err)
	}
	if err := tasksCmd(append(slices.Clone(flags), "-json", "y"), queuesShut{}, &bytes.Buffer{}); !errors.Is(err, errQueuesShut) {
		t.Errorf("with an output that nobody reads, as JSON: %v, want its error", err)
	}
	w.take(w.function("q", "fn", 5, time.Hour), 1)
	if err := tasksCmd(append(slices.Clone(flags), "-all"), &bytes.Buffer{}, queuesShut{}); !errors.Is(err, errQueuesShut) {
		t.Errorf("nobody can be told that the function may be working on one: %v, want the output's error", err)
	}
}

// The program itself, its help and its docs.
func TestTaskDeleteProgram(t *testing.T) {
	w := newQueuesWorld(t)
	w.env.Project, w.env.Env = "demo", "dev"
	w.ensure(w.env)
	w.add("thumbnails", "photo-42", 0, 1)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, int) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), exe, args...)
		cmd.Env = append(os.Environ(), queuesEnv+"=1", "GORACE=atexit_sleep_ms=0", "FLYERBASE_NATS_URL="+w.url)
		out, err := cmd.CombinedOutput()
		if err != nil && cmd.ProcessState == nil {
			t.Fatal(err)
		}
		return string(out), cmd.ProcessState.ExitCode()
	}
	if out, exit := run("tasks", "delete", "thumbnails", "photo-42"); exit != 0 || out != "photo-42\tdeleted\n" {
		t.Errorf("exit status %d, %q", exit, out)
	}
	if out, exit := run("tasks", "delete", "thumbnails", "photo-42"); exit != 1 || !strings.Contains(out, "isn't there") {
		t.Errorf("for a task that is gone, exit status %d, %q", exit, out)
	}
	help := queuesDo("-h")
	if help.err != nil {
		t.Errorf("flyerbase tasks -h: %v", help.err)
	}
	for _, word := range []string{"list", "show", "delete", "-all", "-limit", "-json", "-nats", "-project", "-env"} {
		if !strings.Contains(help.out+help.errout, word) {
			t.Errorf("flyerbase tasks -h doesn't name %s", word)
		}
	}
	docs, err := os.ReadFile(filepath.Join(queuesRepo, "docs", "functions.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(docs), "\n### Task queues\n")
	section, _, _ = strings.Cut(section, "\n## ")
	_, section, found := strings.Cut(section, "flyerbase tasks delete thumbnails photo-42\n")
	if !found || !strings.Contains(section, "flyerbase tasks delete thumbnails -all\n") {
		t.Error("docs/functions.md, under Task queues, doesn't show both ways to delete")
	}
	if !regexp.MustCompile(`(?i)\b(10|ten)\s+minutes`).MatchString(section) {
		t.Error("docs/functions.md doesn't say, below that, for how long the id of a task that was taken out is dropped")
	}
	if !regexp.MustCompile(`(?i)failed\]?\s+events?`).MatchString(section) {
		t.Error("docs/functions.md doesn't say, below that, what becomes of a task whose running attempt fails for good")
	}
}

func TestTaskDeleteDemo(t *testing.T) {
	w := newQueuesWorld(t)
	for i := range 4 {
		w.add("thumbnails", fmt.Sprint("photo-", 41+i), 0, map[string]any{"file": fmt.Sprintf("flyers/%d.png", 41+i)})
	}
	w.add("thumbnails", "photo-99", 26*time.Hour, map[string]any{"file": "flyers/99.png"})
	w.take(w.function("thumbnails", "fn-thumbnails", 5, time.Hour), 2)
	runs := []struct {
		args        []string
		out, errout string
		left        int
	}{
		{[]string{"delete", "thumbnails", "photo-42"}, "photo-42\tdeleted\n", "photo-42", 4},
		{[]string{"delete", "thumbnails", "photo-99"}, "photo-99\tdeleted\n", "", 3},
		{[]string{"delete", "thumbnails", "-all"}, "thumbnails\t3 deleted\n", "photo-41", 0},
		{[]string{"list"}, "no tasks\n", "", 0},
	}
	for _, run := range runs {
		r := w.do(run.args...)
		if testing.Verbose() {
			fmt.Printf("$ flyerbase tasks %s\n%s%s", strings.Join(run.args, " "), r.out, r.errout)
		}
		if r.err != nil || r.out != run.out || !strings.Contains(r.errout, run.errout) || (r.errout == "") != (run.errout == "") {
			t.Errorf("%v\nwant %q, and on the error output %q", r, run.out, run.errout)
		}
		if left := w.of("thumbnails"); len(left) != run.left {
			t.Errorf("after %q, %d tasks are left, want %d", run.args, len(left), run.left)
		}
	}
}
