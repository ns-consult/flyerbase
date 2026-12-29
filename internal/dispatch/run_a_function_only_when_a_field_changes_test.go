package dispatch_test

// Tests of the task run-a-function-only-when-a-field-changes: a document
// trigger in triggers.json with fields gets an update only when one of
// those fields is different after it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/config"
	"github.com/ns-consult/flyerbase/internal/dispatch"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/schedule"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/tasks"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// runAFunctionOnlyWhenAFieldChangesBench is one project env with a commit
// log, a dead letter stream, a dispatcher that loads triggers.json the way
// flyerbase-dispatcher does, and one function that records what it gets.
type runAFunctionOnlyWhenAFieldChangesBench struct {
	t       *testing.T
	js      jetstream.JetStream
	d       *dispatch.Dispatcher
	shards  int
	appendf func(ctx context.Context, path string, ev *event.Event) error
	srv     *httptest.Server
	running []dispatch.Trigger

	mu     sync.Mutex
	calls  []runAFunctionOnlyWhenAFieldChangesCall
	refuse map[string]bool // event ids that the function answers 500
}

type runAFunctionOnlyWhenAFieldChangesCall struct {
	trigger, id, typ string
}

const (
	runAFunctionOnlyWhenAFieldChangesDLQ    = "FB_DEMO_DEV_DLQ"
	runAFunctionOnlyWhenAFieldChangesDLQPfx = "fb.demo.dev.dlq"
)

var runAFunctionOnlyWhenAFieldChangesScope = subject.Scope{Project: "demo", Env: "dev", Database: "default"}

func runAFunctionOnlyWhenAFieldChangesNewBench(t *testing.T, shards int) *runAFunctionOnlyWhenAFieldChangesBench {
	t.Helper()
	return runAFunctionOnlyWhenAFieldChangesBenchFor(t, shards, runAFunctionOnlyWhenAFieldChangesScope)
}

func runAFunctionOnlyWhenAFieldChangesBenchFor(t *testing.T, shards int, scope subject.Scope) *runAFunctionOnlyWhenAFieldChangesBench {
	t.Helper()
	_, js := testenv.NATS(t)
	ctx := context.Background()
	b := &runAFunctionOnlyWhenAFieldChangesBench{t: t, js: js, shards: shards, refuse: map[string]bool{}}
	if shards > 1 {
		logs, err := commitlog.NewSharded(js, scope, shards, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := logs.Ensure(ctx, 1); err != nil {
			t.Fatal(err)
		}
		b.appendf = func(ctx context.Context, path string, ev *event.Event) error {
			_, err := logs.Append(ctx, path, commitlog.Any, ev)
			return err
		}
	} else {
		l := &commitlog.Log{JS: js, Scope: scope}
		if err := l.Ensure(ctx, 1); err != nil {
			t.Fatal(err)
		}
		b.appendf = func(ctx context.Context, path string, ev *event.Event) error {
			_, err := l.Append(ctx, path, commitlog.Any, ev)
			return err
		}
	}
	if _, err := js.CreateOrUpdateStream(ctx, dispatch.DeadLetterConfig(runAFunctionOnlyWhenAFieldChangesDLQ,
		runAFunctionOnlyWhenAFieldChangesDLQPfx, 1)); err != nil {
		t.Fatal(err)
	}
	b.d = &dispatch.Dispatcher{JS: js, DeadLetterStream: runAFunctionOnlyWhenAFieldChangesDLQ,
		DeadLetterPrefix: runAFunctionOnlyWhenAFieldChangesDLQPfx}
	t.Cleanup(b.d.Stop)
	b.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		b.mu.Lock()
		id := r.Header.Get("Ce-Id")
		b.calls = append(b.calls, runAFunctionOnlyWhenAFieldChangesCall{
			trigger: r.Header.Get("Flyerbase-Trigger"), id: id, typ: r.Header.Get("Ce-Type")})
		status := http.StatusOK
		if b.refuse[id] {
			status = http.StatusInternalServerError
		}
		b.mu.Unlock()
		w.WriteHeader(status)
	}))
	t.Cleanup(b.srv.Close)
	return b
}

// load reads raw as flyerbase-dispatcher reads its triggers.json, and applies
// it. Any step may refuse it.
func (b *runAFunctionOnlyWhenAFieldChangesBench) load(raw string) error {
	b.t.Helper()
	raw = strings.ReplaceAll(raw, "URL", b.srv.URL)
	ts, err := dispatch.ParseConfig([]byte(raw))
	if err != nil {
		return err
	}
	ts, _ = dispatch.WithSchedules(schedule.Env{JS: b.js, Project: "demo", Env: "dev"}, ts)
	if ts, err = dispatch.WithQueues(tasks.Env{JS: b.js, Project: "demo", Env: "dev"}, ts); err != nil {
		return err
	}
	if ts, err = dispatch.WithShards("demo", "dev", b.shards, ts); err != nil {
		return err
	}
	if err := b.d.Apply(context.Background(), ts); err != nil {
		return err
	}
	b.running = ts
	return nil
}

func (b *runAFunctionOnlyWhenAFieldChangesBench) mustLoad(raw string) {
	b.t.Helper()
	if err := b.load(raw); err != nil {
		b.t.Fatalf("triggers.json refused: %v\n%s", err, raw)
	}
}

// write appends a document event, as the Data API does, and returns its id.
// data is an event.DocumentData, or the event's data as raw JSON.
func (b *runAFunctionOnlyWhenAFieldChangesBench) write(typ, path string, data any) string {
	b.t.Helper()
	ev, err := event.New(typ, "documents/"+path, event.Origin{Source: "//test", AuthType: event.AuthUser, AuthID: "alice"}, data)
	if err != nil {
		b.t.Fatal(err)
	}
	if err := b.appendf(context.Background(), path, ev); err != nil {
		b.t.Fatal(err)
	}
	return ev.ID
}

// settle waits until every running trigger has handled every event: none
// waits, none is out with the function or waiting to be tried again.
func (b *runAFunctionOnlyWhenAFieldChangesBench) settle() {
	b.t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(30 * time.Second)
	for _, tr := range b.running {
		for {
			cons, err := b.js.Consumer(ctx, tr.Stream, tr.Name)
			if err == nil {
				newest, nerr := runAFunctionOnlyWhenAFieldChangesNewest(ctx, b.js, tr.Stream, cons)
				info, ierr := cons.Info(ctx)
				if nerr == nil && ierr == nil && info.AckFloor.Stream >= newest && info.NumPending == 0 && info.NumAckPending == 0 {
					break
				}
			}
			if time.Now().After(deadline) {
				b.t.Fatalf("trigger %s still has events that it hasn't finished with", tr.Name)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// runAFunctionOnlyWhenAFieldChangesNewest is the number of the newest event in a
// stream that a consumer gets. Right after an event is written, the
// consumer can still say for a moment that nothing waits for it.
func runAFunctionOnlyWhenAFieldChangesNewest(ctx context.Context, js jetstream.JetStream, stream string, cons jetstream.Consumer) (uint64, error) {
	s, err := js.Stream(ctx, stream)
	if err != nil {
		return 0, err
	}
	msg, err := s.GetLastMsgForSubject(ctx, cons.CachedInfo().Config.FilterSubject)
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return msg.Sequence, nil
}

// redelivered is how many events the running triggers tried more than once.
func (b *runAFunctionOnlyWhenAFieldChangesBench) redelivered() int {
	b.t.Helper()
	n := 0
	for _, tr := range b.running {
		cons, err := b.js.Consumer(context.Background(), tr.Stream, tr.Name)
		if err != nil {
			b.t.Fatal(err)
		}
		info, err := cons.Info(context.Background())
		if err != nil {
			b.t.Fatal(err)
		}
		n += info.NumRedelivered
	}
	return n
}

// failed is the ids of the events on the list of failed events.
func (b *runAFunctionOnlyWhenAFieldChangesBench) failed() []string {
	b.t.Helper()
	ctx := context.Background()
	s, err := b.js.Stream(ctx, runAFunctionOnlyWhenAFieldChangesDLQ)
	if err != nil {
		b.t.Fatal(err)
	}
	info, err := s.Info(ctx)
	if err != nil {
		b.t.Fatal(err)
	}
	var ids []string
	for seq := info.State.FirstSeq; info.State.Msgs > 0 && seq <= info.State.LastSeq; seq++ {
		m, err := s.GetMsg(ctx, seq)
		if err != nil {
			continue
		}
		var ev struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(m.Data, &ev)
		ids = append(ids, ev.ID)
	}
	return ids
}

// got is the ids that trigger's function got, in the order it got them.
func (b *runAFunctionOnlyWhenAFieldChangesBench) got(trigger string) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var ids []string
	for _, c := range b.calls {
		if c.trigger == trigger {
			ids = append(ids, c.id)
		}
	}
	return ids
}

func (b *runAFunctionOnlyWhenAFieldChangesBench) clear() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls = nil
}

// runAFunctionOnlyWhenAFieldChangesCase is one write and whether the
// function with fields gets it.
type runAFunctionOnlyWhenAFieldChangesCase struct {
	name string
	typ  string
	data any
	runs bool
}

// runAFunctionOnlyWhenAFieldChangesCheck writes each case to a document of
// its own and checks which of them trigger got, each once. Every trigger in
// all gets every case.
func runAFunctionOnlyWhenAFieldChangesCheck(t *testing.T, b *runAFunctionOnlyWhenAFieldChangesBench, coll, trigger string,
	all []string, cases []runAFunctionOnlyWhenAFieldChangesCase) {
	t.Helper()
	ids := make([]string, len(cases))
	for i, c := range cases {
		ids[i] = b.write(c.typ, fmt.Sprintf("%s/d%d-%d", coll, i, rand.IntN(1e6)), c.data)
	}
	b.settle()
	got := map[string]int{}
	for _, id := range b.got(trigger) {
		got[id]++
	}
	for i, c := range cases {
		switch n := got[ids[i]]; {
		case c.runs && n == 0:
			t.Errorf("%s: the function didn't run, and it should have", c.name)
		case !c.runs && n > 0:
			t.Errorf("%s: the function ran, and it shouldn't have", c.name)
		case n > 1:
			t.Errorf("%s: the function ran %d times", c.name, n)
		}
	}
	for _, other := range all {
		seen := map[string]int{}
		for _, id := range b.got(other) {
			seen[id]++
		}
		for i, c := range cases {
			if seen[ids[i]] != 1 {
				t.Errorf("%s: trigger %s got it %d times, and should get every write once", c.name, other, seen[ids[i]])
			}
		}
	}
	if n := b.redelivered(); n != 0 {
		t.Errorf("%d events were tried again", n)
	}
	if f := b.failed(); len(f) != 0 {
		t.Errorf("%d events are on the list of failed events: %v", len(f), f)
	}
}

// runAFunctionOnlyWhenAFieldChangesWord is a value made up anew in each run,
// with odd characters now and then.
func runAFunctionOnlyWhenAFieldChangesWord() string {
	odd := []string{"", " ", "ü", "📦", `a"b`, "line\nbreak", "tab\t", "`", "\\", "日本", "x.y", "null", "0"}
	return fmt.Sprintf("w%d%s", rand.IntN(1e6), odd[rand.IntN(len(odd))])
}

// runAFunctionOnlyWhenAFieldChangesTwoWords is two different made-up values.
func runAFunctionOnlyWhenAFieldChangesTwoWords() (string, string) {
	v := runAFunctionOnlyWhenAFieldChangesWord()
	for {
		if w := runAFunctionOnlyWhenAFieldChangesWord(); w != v {
			return v, w
		}
	}
}

func runAFunctionOnlyWhenAFieldChangesUpdate(old, next map[string]any, mask ...string) event.DocumentData {
	return event.DocumentData{Old: old, New: next, UpdateMask: mask}
}

func runAFunctionOnlyWhenAFieldChangesJSON(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

// An update reaches a function with fields only when one of them is
// different after it, compared as stored, with types. Functions without
// fields, or with an empty list, get every update as before.
func TestRunAFunctionOnlyWhenAFieldChangesUpdates(t *testing.T) {
	b := runAFunctionOnlyWhenAFieldChangesNewBench(t, 1)
	fields := []string{"status", "address.city"}
	rand.Shuffle(len(fields), func(i, j int) { fields[i], fields[j] = fields[j], fields[i] })
	b.mustLoad(`{"triggers": [
		{"name": "fn-mail", "stream": "FB_DEMO_DEV_DB_DEFAULT", "filter": "fb.demo.dev.db.default.doc.orders.*", "url": "URL",
		 "backoff": ["20ms"], "fields": ` + runAFunctionOnlyWhenAFieldChangesJSON(fields) + `},
		{"name": "fn-all", "stream": "FB_DEMO_DEV_DB_DEFAULT", "filter": "fb.demo.dev.db.default.doc.orders.*", "url": "URL",
		 "backoff": ["20ms"]},
		{"name": "fn-empty", "stream": "FB_DEMO_DEV_DB_DEFAULT", "filter": "fb.demo.dev.db.default.doc.orders.*", "url": "URL",
		 "backoff": ["20ms"], "fields": []}
	]}`)
	v, w := runAFunctionOnlyWhenAFieldChangesTwoWords()
	note1, note2 := runAFunctionOnlyWhenAFieldChangesTwoWords()
	zip1, zip2 := rand.IntN(1000), 1000+rand.IntN(1000)
	n := float64(rand.IntN(1000))
	long := int64(1)<<54 + 4*rand.Int64N(1000) // long and long+1 are the same float64
	up := runAFunctionOnlyWhenAFieldChangesUpdate
	type m = map[string]any
	upd := event.DocumentUpdated
	cases := []runAFunctionOnlyWhenAFieldChangesCase{
		{"the same status written again", upd, up(m{"status": v, "note": note1}, m{"status": v, "note": note1}, "status"), false},
		{"only the note changes", upd, up(m{"status": v, "note": note1}, m{"status": v, "note": note2}), false},
		{"the note changes and the update names status too", upd, up(m{"status": v, "note": note1}, m{"status": v, "note": note2}, "note", "status"), false},
		{"status changes", upd, up(m{"status": v, "note": note1}, m{"status": w, "note": note1}), true},
		{"status changes along with the note", upd, up(m{"status": v, "note": note1}, m{"status": w, "note": note2}, "note", "status"), true},
		{"status changes from text to the number it spells", upd, up(m{"status": fmt.Sprint(n)}, m{"status": n}), true},
		{"status changes from true to the text true", upd, up(m{"status": true}, m{"status": "true"}), true},
		{"status changes from 0 to false", upd, up(m{"status": 0.0}, m{"status": false}), true},
		{"status changes from a whole number to a fraction", upd, up(m{"status": n}, m{"status": n + 0.5}), true},
		{"the same number written again", upd, up(m{"status": n, "note": note1}, m{"status": n, "note": note2}), false},
		{"status comes", upd, up(m{"note": note1}, m{"note": note1, "status": v}), true},
		{"status goes", upd, up(m{"note": note1, "status": v}, m{"note": note1}), true},
		{"status comes as null", upd, up(m{"note": note1}, m{"note": note1, "status": nil}), true},
		{"a null status goes", upd, up(m{"note": note1, "status": nil}, m{"note": note1}), true},
		{"an empty status goes", upd, up(m{"note": note1, "status": ""}, m{"note": note1}), true},
		{"an empty status becomes null", upd, up(m{"status": ""}, m{"status": nil}), true},
		{"null stays null", upd, up(m{"status": nil, "note": note1}, m{"status": nil, "note": note2}), false},
		{"status changes from é to e and a combining accent", upd, up(m{"status": "caf\u00e9"}, m{"status": "cafe\u0301"}), true},
		{"status changes only in case", upd, up(m{"status": "Paid"}, m{"status": "paid"}), true},
		{"status gains a trailing space", upd, up(m{"status": v}, m{"status": v + " "}), true},
		{"the city stays and the zip changes", upd, up(m{"address": m{"city": v, "zip": zip1}}, m{"address": m{"city": v, "zip": zip2}}), false},
		{"the city changes", upd, up(m{"address": m{"city": v, "zip": zip1}}, m{"address": m{"city": w, "zip": zip1}}), true},
		{"the address comes with a city", upd, up(m{"note": note1}, m{"note": note1, "address": m{"city": v}}), true},
		{"the city comes into the address", upd, up(m{"address": m{"zip": zip1}}, m{"address": m{"zip": zip1, "city": v}}), true},
		{"the city goes from the address", upd, up(m{"address": m{"zip": zip1, "city": v}}, m{"address": m{"zip": zip1}}), true},
		{"the address becomes the text of its city", upd, up(m{"address": m{"city": v}}, m{"address": v}), true},
		{"an address without a city goes", upd, up(m{"address": m{"zip": zip1}, "note": note1}, m{"note": note1}), false},
		{"an address without a city comes", upd, up(m{"note": note1}, m{"note": note1, "address": m{"zip": zip1}}), false},
		{"a top-level field named address.city changes", upd, up(m{"address.city": v}, m{"address.city": w}), false},
		{"a status map gets another key", upd, up(m{"status": m{"code": v}}, m{"status": m{"code": v, "by": w}}), true},
		{"a status map changes deep inside", upd, up(m{"status": m{"code": m{"n": zip1}}}, m{"status": m{"code": m{"n": zip2}}}), true},
		{"a status map stays the same", upd, up(m{"status": m{"code": v, "by": w}, "note": note1}, m{"status": m{"code": v, "by": w}, "note": note2}), false},
		{"a status list changes order", upd, up(m{"status": []any{v, w}}, m{"status": []any{w, v}}), true},
		{"a status list gets longer", upd, up(m{"status": []any{v}}, m{"status": []any{v, v}}), true},
		{"a status list stays the same", upd, up(m{"status": []any{v, w}, "note": note1}, m{"status": []any{v, w}, "note": note2}), false},
		{"a status map is written with its keys in another order", upd, json.RawMessage(fmt.Sprintf(
			`{"old": {"status": {"a": %d, "b": %s}, "note": %s}, "new": {"note": %s, "status": {"b": %s, "a": %d}}}`,
			zip1, runAFunctionOnlyWhenAFieldChangesJSON(v), runAFunctionOnlyWhenAFieldChangesJSON(note1),
			runAFunctionOnlyWhenAFieldChangesJSON(note2), runAFunctionOnlyWhenAFieldChangesJSON(v), zip1)), false},
		{"the same status, written with other spacing", upd, json.RawMessage(
			`{"old":{"status":{"a":[1,2]},"note":"x"},"new":{ "status" : { "a" : [ 1 , 2 ] } , "note":"y"}}`), false},
		{"a long whole number status changes in its last digit", upd, json.RawMessage(fmt.Sprintf(
			`{"old": {"status": %d}, "new": {"status": %d}}`, long, long+1)), true},
		{"a long whole number status is written again", upd, json.RawMessage(fmt.Sprintf(
			`{"old": {"status": %d, "note": 1}, "new": {"status": %d, "note": 2}}`, long, long)), false},
	}
	runAFunctionOnlyWhenAFieldChangesCheck(t, b, "orders", "fn-mail", []string{"fn-all", "fn-empty"}, cases)
}

// A created document runs a function with fields if it has one of them, a
// deleted one if it had one, and an erased one always.
func TestRunAFunctionOnlyWhenAFieldChangesCreatesDeletesErases(t *testing.T) {
	b := runAFunctionOnlyWhenAFieldChangesNewBench(t, 1)
	fields := []string{"address.city", "status"}
	rand.Shuffle(len(fields), func(i, j int) { fields[i], fields[j] = fields[j], fields[i] })
	b.mustLoad(`{"triggers": [
		{"name": "fn-mail", "stream": "FB_DEMO_DEV_DB_DEFAULT", "filter": "fb.demo.dev.db.default.doc.orders.*", "url": "URL",
		 "backoff": ["20ms"], "fields": ` + runAFunctionOnlyWhenAFieldChangesJSON(fields) + `},
		{"name": "fn-all", "stream": "FB_DEMO_DEV_DB_DEFAULT", "filter": "fb.demo.dev.db.default.doc.orders.*", "url": "URL",
		 "backoff": ["20ms"]}
	]}`)
	v := runAFunctionOnlyWhenAFieldChangesWord()
	note := runAFunctionOnlyWhenAFieldChangesWord()
	zip := rand.IntN(1000)
	type m = map[string]any
	cr, del, er := event.DocumentCreated, event.DocumentDeleted, event.DocumentErased
	cases := []runAFunctionOnlyWhenAFieldChangesCase{
		{"an order is created with a status", cr, event.DocumentData{New: m{"status": v, "note": note}}, true},
		{"an order is created with an empty status", cr, event.DocumentData{New: m{"status": ""}}, true},
		{"an order is created with only a note", cr, event.DocumentData{New: m{"note": note}}, false},
		{"an order is created with an address without a city", cr, event.DocumentData{New: m{"address": m{"zip": zip}}}, false},
		{"an order is created with a city in its address", cr, event.DocumentData{New: m{"address": m{"city": v}}}, true},
		{"an order is created with a top-level field named address.city", cr, event.DocumentData{New: m{"address.city": v}}, false},
		{"an empty order is created", cr, nil, false},
		{"an order with a status is deleted", del, event.DocumentData{Old: m{"status": v, "note": note}}, true},
		{"an order with only a note is deleted", del, event.DocumentData{Old: m{"note": note}}, false},
		{"an order with a city in its address is deleted", del, event.DocumentData{Old: m{"address": m{"city": v, "zip": zip}}}, true},
		{"an order with an address without a city is deleted", del, event.DocumentData{Old: m{"address": m{"zip": zip}}}, false},
		{"an order is erased", er, nil, true},
		{"another order is erased", er, nil, true},
	}
	runAFunctionOnlyWhenAFieldChangesCheck(t, b, "orders", "fn-mail", []string{"fn-all"}, cases)
}

// What events leaves out stays out, with fields as well.
func TestRunAFunctionOnlyWhenAFieldChangesKeepsWhatEventsLeavesOut(t *testing.T) {
	b := runAFunctionOnlyWhenAFieldChangesNewBench(t, 1)
	b.mustLoad(`{"triggers": [
		{"name": "fn-created", "stream": "FB_DEMO_DEV_DB_DEFAULT", "filter": "fb.demo.dev.db.default.doc.orders.*", "url": "URL",
		 "backoff": ["20ms"], "types": ["dev.flyerbase.document.v1.created"], "fields": ["status"]},
		{"name": "fn-changed", "stream": "FB_DEMO_DEV_DB_DEFAULT", "filter": "fb.demo.dev.db.default.doc.orders.*", "url": "URL",
		 "backoff": ["20ms"], "types": ["dev.flyerbase.document.v1.updated", "dev.flyerbase.document.v1.deleted"], "fields": ["status"]}
	]}`)
	v, w := runAFunctionOnlyWhenAFieldChangesTwoWords()
	type m = map[string]any
	type write struct {
		name               string
		typ                string
		data               any
		created, changedOK bool
	}
	writes := []write{
		{"created with a status", event.DocumentCreated, event.DocumentData{New: m{"status": v}}, true, false},
		{"created without a status", event.DocumentCreated, event.DocumentData{New: m{"note": w}}, false, false},
		{"status changes", event.DocumentUpdated, event.DocumentData{Old: m{"status": v}, New: m{"status": w}}, false, true},
		{"only the note changes", event.DocumentUpdated, event.DocumentData{Old: m{"status": v, "note": v}, New: m{"status": v, "note": w}}, false, false},
		{"deleted with a status", event.DocumentDeleted, event.DocumentData{Old: m{"status": v}}, false, true},
		{"erased", event.DocumentErased, nil, false, false},
	}
	ids := make([]string, len(writes))
	for i, wr := range writes {
		ids[i] = b.write(wr.typ, fmt.Sprintf("orders/o%d-%d", i, rand.IntN(1e6)), wr.data)
	}
	b.settle()
	for name, want := range map[string]func(write) bool{
		"fn-created": func(w write) bool { return w.created },
		"fn-changed": func(w write) bool { return w.changedOK },
	} {
		got := b.got(name)
		for i, wr := range writes {
			if has := slices.Contains(got, ids[i]); has != want(wr) {
				t.Errorf("%s: %s got it: %v, want %v", wr.name, name, has, want(wr))
			}
		}
	}
	if f := b.failed(); len(f) != 0 {
		t.Errorf("%d events are on the list of failed events", len(f))
	}
}

// Events that a function with fields doesn't get count as done, and the
// order and limits of those it gets stay as they are: an ordered trigger
// delivers them in log order, and one that keeps failing is tried
// maxDeliver times and then is the only one on the list of failed events.
func TestRunAFunctionOnlyWhenAFieldChangesSkippedCountAsDone(t *testing.T) {
	b := runAFunctionOnlyWhenAFieldChangesNewBench(t, 1)
	b.mustLoad(`{"triggers": [
		{"name": "fn-ordered", "stream": "FB_DEMO_DEV_DB_DEFAULT", "filter": "fb.demo.dev.db.default.doc.orders.*", "url": "URL",
		 "ordered": true, "maxDeliver": 2, "backoff": ["20ms"], "fields": ["status"]}
	]}`)
	type m = map[string]any
	path := fmt.Sprintf("orders/o%d", rand.IntN(1e6))
	s := make([]string, 4)
	for i := range s {
		s[i] = fmt.Sprintf("s%d-%d", i, rand.IntN(1e6))
	}
	note := runAFunctionOnlyWhenAFieldChangesWord
	var want []string
	var skipped []string
	runs := func(id string) { want = append(want, id) }
	skip := func(id string) { skipped = append(skipped, id) }

	runs(b.write(event.DocumentCreated, path, event.DocumentData{New: m{"status": s[0]}}))
	skip(b.write(event.DocumentUpdated, path, event.DocumentData{Old: m{"status": s[0]}, New: m{"status": s[0], "note": note()}}))
	runs(b.write(event.DocumentUpdated, path, event.DocumentData{Old: m{"status": s[0]}, New: m{"status": s[1]}}))
	for range 3 + rand.IntN(4) {
		skip(b.write(event.DocumentUpdated, path, event.DocumentData{Old: m{"status": s[1], "note": note()},
			New: m{"status": s[1], "note": note()}}))
	}
	// The function fails on this one each time.
	ev, err := event.New(event.DocumentUpdated, "documents/"+path, event.Origin{Source: "//test", AuthType: event.AuthUser, AuthID: "alice"},
		event.DocumentData{Old: m{"status": s[1]}, New: m{"status": s[2]}})
	if err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	b.refuse[ev.ID] = true
	b.mu.Unlock()
	if err := b.appendf(context.Background(), path, ev); err != nil {
		t.Fatal(err)
	}
	want = append(want, ev.ID, ev.ID) // maxDeliver 2
	skip(b.write(event.DocumentUpdated, path, event.DocumentData{Old: m{"status": s[2]}, New: m{"status": s[2], "note": note()}, UpdateMask: []string{"status", "note"}}))
	runs(b.write(event.DocumentUpdated, path, event.DocumentData{Old: m{"status": s[2]}, New: m{"status": s[3]}}))
	skip(b.write(event.DocumentUpdated, path, event.DocumentData{Old: m{"status": s[3]}, New: m{"status": s[3]}, UpdateMask: []string{"status"}}))
	runs(b.write(event.DocumentDeleted, path, event.DocumentData{Old: m{"status": s[3]}}))

	b.settle()
	got := b.got("fn-ordered")
	if !slices.Equal(got, want) {
		t.Errorf("the function got %d deliveries, in this order:\n  %v\nwant %d, in log order:\n  %v", len(got), got, len(want), want)
	}
	for _, id := range skipped {
		if slices.Contains(got, id) {
			t.Errorf("an update that changed no field of the function's reached it: %s", id)
		}
	}
	if f := b.failed(); !slices.Equal(f, []string{ev.ID}) {
		t.Errorf("list of failed events: %v, want only the one that the function failed on, %s", f, ev.ID)
	}
	// The pending count of the consumer is 0 (settle): what was skipped
	// waits for nothing, and it doesn't come again later either.
	time.Sleep(150 * time.Millisecond)
	if again := b.got("fn-ordered"); len(again) != len(got) {
		t.Errorf("the function got %d more deliveries after all were done", len(again)-len(got))
	}
}

// Field names may have odd characters, written in backticks as in a query;
// a dot inside backticks is part of the name.
func TestRunAFunctionOnlyWhenAFieldChangesOddFieldNames(t *testing.T) {
	b := runAFunctionOnlyWhenAFieldChangesNewBench(t, 1)
	fields := []string{"`ship to`.city", "`größe`", "`v1.2`", "line_items", "x-y", "`a\\`b`"}
	rand.Shuffle(len(fields), func(i, j int) { fields[i], fields[j] = fields[j], fields[i] })
	b.mustLoad(`{"triggers": [
		{"name": "fn-odd", "stream": "FB_DEMO_DEV_DB_DEFAULT", "filter": "fb.demo.dev.db.default.doc.orders.*", "url": "URL",
		 "backoff": ["20ms"], "fields": ` + runAFunctionOnlyWhenAFieldChangesJSON(fields) + `}
	]}`)
	v, w := runAFunctionOnlyWhenAFieldChangesTwoWords()
	type m = map[string]any
	up := runAFunctionOnlyWhenAFieldChangesUpdate
	upd := event.DocumentUpdated
	cases := []runAFunctionOnlyWhenAFieldChangesCase{
		{"the city to ship to changes", upd, up(m{"ship to": m{"city": v}}, m{"ship to": m{"city": w}}), true},
		{"the street to ship to changes", upd, up(m{"ship to": m{"city": v, "street": v}}, m{"ship to": m{"city": v, "street": w}}), false},
		{"größe changes", upd, up(m{"größe": v}, m{"größe": w}), true},
		{"grosse changes", upd, up(m{"grosse": v, "größe": v}, m{"grosse": w, "größe": v}), false},
		{"the field named v1.2 changes", upd, up(m{"v1.2": v}, m{"v1.2": w}), true},
		{"field 2 of the map v1 changes", upd, up(m{"v1": m{"2": v}}, m{"v1": m{"2": w}}), false},
		{"the line items change order", upd, up(m{"line_items": []any{v, w}}, m{"line_items": []any{w, v}}), true},
		{"x-y comes", upd, up(m{"x": v}, m{"x": v, "x-y": w}), true},
		{"the field named a`b changes", upd, up(m{"a`b": v}, m{"a`b": w}), true},
		{"the field named a\\`b changes", upd, up(m{"a\\`b": v}, m{"a\\`b": w}), false},
	}
	runAFunctionOnlyWhenAFieldChangesCheck(t, b, "orders", "fn-odd", nil, cases)
}

// A field name that isn't valid is refused, with a message that names it,
// and the trigger doesn't run.
func TestRunAFunctionOnlyWhenAFieldChangesRefusesBadFieldNames(t *testing.T) {
	b := runAFunctionOnlyWhenAFieldChangesNewBench(t, 1)
	trigger := func(name string, fields any) string {
		return `{"triggers": [{"name": "` + name + `", "stream": "FB_DEMO_DEV_DB_DEFAULT",
			"filter": "fb.demo.dev.db.default.doc.orders.*", "url": "URL", "fields": ` + runAFunctionOnlyWhenAFieldChangesJSON(fields) + `}]}`
	}
	for i, bad := range []string{"", "a..b", ".status", "status.", "a b", "`open", "1st", "status.``", "`a`b", " status", "x*"} {
		name := fmt.Sprintf("fn-bad%d", i)
		fields := []string{"status", bad}
		if rand.IntN(2) == 0 {
			fields[0], fields[1] = fields[1], fields[0]
		}
		err := b.load(trigger(name, fields))
		switch {
		case err == nil:
			t.Errorf("fields %q accepted", fields)
			continue
		case !strings.Contains(strings.ToLower(err.Error()), "field"):
			t.Errorf("fields %q: the message doesn't say that a field is wrong: %v", fields, err)
		case bad != "" && !strings.Contains(err.Error(), bad) && !strings.Contains(err.Error(), fmt.Sprintf("%q", bad)):
			t.Errorf("fields %q: the message doesn't name %q: %v", fields, bad, err)
		}
		if _, cerr := b.js.Consumer(context.Background(), "FB_DEMO_DEV_DB_DEFAULT", name); !errors.Is(cerr, jetstream.ErrConsumerNotFound) {
			t.Errorf("fields %q: the trigger runs all the same (%v)", fields, cerr)
		}
	}
	// The same trigger with good names runs.
	good := []string{"status", "address.city", "`ship to`.city", "`größe`", "_x", "a-b"}
	if err := b.load(trigger("fn-good", good)); err != nil {
		t.Errorf("fields %q refused: %v", good, err)
	} else if _, err := b.js.Consumer(context.Background(), "FB_DEMO_DEV_DB_DEFAULT", "fn-good"); err != nil {
		t.Errorf("fields %q: the trigger doesn't run: %v", good, err)
	}
}

// fields with a storage, schedule, queue or flag trigger are refused, each
// with a message that says so; the same triggers without fields run.
func TestRunAFunctionOnlyWhenAFieldChangesRefusesFieldsOnOtherTriggers(t *testing.T) {
	b := runAFunctionOnlyWhenAFieldChangesNewBench(t, 1)
	ctx := context.Background()
	if err := (schedule.Env{JS: b.js, Project: "demo", Env: "dev"}).Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	if err := (tasks.Env{JS: b.js, Project: "demo", Env: "dev"}).Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	ce := config.Env{JS: b.js, Project: "demo", Env: "dev"}
	if err := ce.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	storage := subject.EnvStream("demo", "dev", "STORAGE")
	if _, err := b.js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{Name: storage, Subjects: []string{"fb.demo.dev.obj.>"}}); err != nil {
		t.Fatal(err)
	}
	field := runAFunctionOnlyWhenAFieldChangesJSON([]string{[]string{"status", "name", "size"}[rand.IntN(3)]})
	kinds := []struct{ kind, trigger string }{
		{"schedule", `"name": "fn-nightly", "schedule": {"every": "1h"}, "url": "URL"`},
		{"queue", `"name": "fn-queued", "queue": "mails", "url": "URL"`},
		{"storage", `"name": "fn-upload", "stream": "` + storage + `", "filter": "fb.demo.dev.obj.flyers.>",
			"types": ["dev.flyerbase.object.v1.finalized"], "url": "URL"`},
		{"storage without types", `"name": "fn-upload2", "stream": "` + storage + `", "filter": "fb.demo.dev.obj.flyers.>", "url": "URL"`},
		{"flag", `"name": "fn-flags", "stream": "` + ce.Stream() + `", "filter": "` + ce.Subject("*") + `",
			"types": ["dev.flyerbase.config.v1.updated"], "url": "URL"`},
		{"flag without types", `"name": "fn-flags2", "stream": "` + ce.Stream() + `", "filter": "` + ce.Subject("checkout") + `", "url": "URL"`},
	}
	rand.Shuffle(len(kinds), func(i, j int) { kinds[i], kinds[j] = kinds[j], kinds[i] })
	for _, k := range kinds {
		if err := b.load(`{"triggers": [{` + k.trigger + `}]}`); err != nil {
			t.Fatalf("%s trigger without fields refused: %v", k.kind, err)
		}
		err := b.load(`{"triggers": [{` + k.trigger + `, "fields": ` + field + `}]}`)
		switch {
		case err == nil:
			t.Errorf("%s trigger with fields accepted", k.kind)
		case !strings.Contains(strings.ToLower(err.Error()), "field"):
			t.Errorf("%s trigger with fields: the message doesn't say that fields are the matter: %v", k.kind, err)
		}
	}
}

// A changed triggers.json takes effect: fields added to a running trigger
// start to hold back updates, and taken away again they stop.
func TestRunAFunctionOnlyWhenAFieldChangesReload(t *testing.T) {
	b := runAFunctionOnlyWhenAFieldChangesNewBench(t, 1)
	trigger := func(fields string) string {
		return `{"triggers": [{"name": "fn-mail", "stream": "FB_DEMO_DEV_DB_DEFAULT", "filter": "fb.demo.dev.db.default.doc.orders.*",
			"url": "URL", "backoff": ["20ms"]` + fields + `}]}`
	}
	type m = map[string]any
	v, w := runAFunctionOnlyWhenAFieldChangesTwoWords()
	noteOnly := func() event.DocumentData {
		return event.DocumentData{Old: m{"status": v, "note": runAFunctionOnlyWhenAFieldChangesWord()},
			New: m{"status": v, "note": runAFunctionOnlyWhenAFieldChangesWord() + "!"}}
	}
	statusChange := event.DocumentData{Old: m{"status": v}, New: m{"status": w}}
	phases := []struct {
		name     string
		fields   string
		noteRuns bool
	}{
		{"without fields", "", true},
		{"with fields [status]", `, "fields": ["status"]`, false},
		{"with fields [note]", `, "fields": ["note"]`, true},
		{"with fields [status] again", `, "fields": ["status"]`, false},
		{"without fields again", "", true},
	}
	for _, p := range phases {
		b.mustLoad(trigger(p.fields))
		b.clear()
		note := b.write(event.DocumentUpdated, fmt.Sprintf("orders/o%d", rand.IntN(1e6)), noteOnly())
		status := b.write(event.DocumentUpdated, fmt.Sprintf("orders/o%d", rand.IntN(1e6)), statusChange)
		b.settle()
		got := b.got("fn-mail")
		if has := slices.Contains(got, note); has != p.noteRuns {
			t.Errorf("%s: a note-only update reached the function: %v, want %v", p.name, has, p.noteRuns)
		}
		if want := !strings.Contains(p.fields, "note"); slices.Contains(got, status) != want {
			t.Errorf("%s: a status change reached the function: %v, want %v", p.name, !want, want)
		}
	}
}

// On a database of several shards, each shard's trigger holds back the
// updates that change none of the fields.
func TestRunAFunctionOnlyWhenAFieldChangesSharded(t *testing.T) {
	b := runAFunctionOnlyWhenAFieldChangesNewBench(t, 4)
	b.mustLoad(`{"triggers": [
		{"name": "fn-mail", "stream": "FB_DEMO_DEV_DB_DEFAULT", "filter": "fb.demo.dev.db.default.doc.orders.*", "url": "URL",
		 "backoff": ["20ms"], "fields": ["status"]}
	]}`)
	if len(b.running) < 2 {
		t.Fatalf("%d triggers running, want one per shard", len(b.running))
	}
	type m = map[string]any
	var cases []runAFunctionOnlyWhenAFieldChangesCase
	for i := range 12 {
		v, w := runAFunctionOnlyWhenAFieldChangesTwoWords()
		if i%2 == 0 {
			cases = append(cases, runAFunctionOnlyWhenAFieldChangesCase{fmt.Sprintf("order %d: status changes", i),
				event.DocumentUpdated, event.DocumentData{Old: m{"status": v}, New: m{"status": w}}, true})
		} else {
			cases = append(cases, runAFunctionOnlyWhenAFieldChangesCase{fmt.Sprintf("order %d: only the note changes", i),
				event.DocumentUpdated, event.DocumentData{Old: m{"status": v, "note": v}, New: m{"status": v, "note": w}}, false})
		}
	}
	runAFunctionOnlyWhenAFieldChangesCheck(t, b, "orders", "fn-mail", nil, cases)
}

// A named database uses the same field paths as the default database. Change
// each watched leaf in turn, and vary siblings without moving the watched leaf.
func TestRunAFunctionOnlyWhenAFieldChangesNamedDatabase(t *testing.T) {
	type m = map[string]any
	for _, shards := range []int{1, 4} {
		scope := subject.Scope{Project: "demo", Env: "dev", Database: fmt.Sprintf("orders%d", rand.IntN(100000))}
		b := runAFunctionOnlyWhenAFieldChangesBenchFor(t, shards, scope)
		collection := fmt.Sprintf("items%d", rand.IntN(10000))
		pattern, err := scope.DocumentPattern(collection + "/{id}")
		if err != nil {
			t.Fatal(err)
		}
		fields := []string{"shipping.address.city", "shipping.address.`postal.code`"}
		for i := range 6 + rand.IntN(6) {
			fields = append(fields, fmt.Sprintf("extra%d_%d", i, rand.IntN(1000)))
		}
		trigger := map[string]any{"name": "fn-status", "stream": scope.Stream(), "filter": pattern, "url": "URL", "fields": fields}
		b.mustLoad(runAFunctionOnlyWhenAFieldChangesJSON(map[string]any{"triggers": []any{trigger}}))
		if len(b.running) != shards {
			t.Fatalf("want %d consumers for %s, got %d", shards, scope.Database, len(b.running))
		}
		v, w := runAFunctionOnlyWhenAFieldChangesTwoWords()
		doc := func(city, code, street any) m {
			return m{"shipping": m{"address": m{"city": city, "postal.code": code, "street": street}}}
		}
		old := doc(v, v, v)
		var cases []runAFunctionOnlyWhenAFieldChangesCase
		add := func(name string, next m, want bool) {
			cases = append(cases, runAFunctionOnlyWhenAFieldChangesCase{name, event.DocumentUpdated, event.DocumentData{Old: old, New: next}, want})
		}
		add("only a sibling changed", doc(v, v, w), false)
		add("city changed", doc(w, v, v), true)
		add("literal dotted leaf changed", doc(v, w, v), true)
		add("a nested null is still a value", doc(nil, v, v), true)
		for _, field := range fields[2:] {
			next := doc(v, v, v)
			next[field] = w
			add("added "+field, next, true)
		}
		cases = append(cases,
			runAFunctionOnlyWhenAFieldChangesCase{"only sibling present at creation", event.DocumentCreated, event.DocumentData{New: m{"shipping": m{"address": m{"street": w}}}}, false},
			runAFunctionOnlyWhenAFieldChangesCase{"nested leaf null at creation", event.DocumentCreated, event.DocumentData{New: m{"shipping": m{"address": m{"city": nil}}}}, true},
			runAFunctionOnlyWhenAFieldChangesCase{"last field present at deletion", event.DocumentDeleted, event.DocumentData{Old: m{fields[len(fields)-1]: nil}}, true},
		)
		runAFunctionOnlyWhenAFieldChangesCheck(t, b, collection, "fn-status", nil, cases)
	}
}
