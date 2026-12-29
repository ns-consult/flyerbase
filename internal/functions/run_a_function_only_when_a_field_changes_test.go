package functions

// Tests of the task run-a-function-only-when-a-field-changes, from the
// Function's side: trigger.document takes fields, which reach the dispatcher
// in triggers.json.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"sigs.k8s.io/yaml"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dispatch"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// runAFunctionOnlyWhenAFieldChangesRig runs Functions the way the controller
// and the dispatcher do: the trigger compiled, written to triggers.json, and
// that loaded by a dispatcher on a commit log.
type runAFunctionOnlyWhenAFieldChangesRig struct {
	t      *testing.T
	js     jetstream.JetStream
	log    *commitlog.Log
	d      *dispatch.Dispatcher
	srv    *httptest.Server
	names  []string
	mu     sync.Mutex
	gotIDs map[string][]string // by trigger
}

func runAFunctionOnlyWhenAFieldChangesNewRig(t *testing.T) *runAFunctionOnlyWhenAFieldChangesRig {
	t.Helper()
	_, js := testenv.NATS(t)
	scope := subject.Scope{Project: "demo", Env: "dev", Database: "default"}
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	r := &runAFunctionOnlyWhenAFieldChangesRig{t: t, js: js, log: l, d: &dispatch.Dispatcher{JS: js}, gotIDs: map[string][]string{}}
	t.Cleanup(r.d.Stop)
	r.srv = httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		r.mu.Lock()
		tr := req.Header.Get("Flyerbase-Trigger")
		r.gotIDs[tr] = append(r.gotIDs[tr], req.Header.Get("Ce-Id"))
		r.mu.Unlock()
	}))
	t.Cleanup(r.srv.Close)
	return r
}

// triggersJSON is what the controller writes for ready Functions fns.
func (r *runAFunctionOnlyWhenAFieldChangesRig) triggersJSON(fns ...*v1alpha1.Function) []byte {
	r.t.Helper()
	var fts []dispatch.FileTrigger
	for _, fn := range fns {
		ct, err := Compile("demo", "dev", fn.Name, fn.Spec.Trigger)
		if err != nil {
			r.t.Fatalf("Function %s: %v", fn.Name, err)
		}
		fn.Status.Trigger, fn.Status.URL = ct, r.srv.URL
		fts = append(fts, FileTrigger(fn))
	}
	raw, err := json.MarshalIndent(map[string]any{"triggers": fts}, "", "  ")
	if err != nil {
		r.t.Fatal(err)
	}
	return raw
}

// run has the dispatcher load raw as flyerbase-dispatcher does.
func (r *runAFunctionOnlyWhenAFieldChangesRig) run(raw []byte) {
	r.t.Helper()
	ts, err := dispatch.ParseConfig(raw)
	if err != nil {
		r.t.Fatalf("the dispatcher can't read triggers.json: %v\n%s", err, raw)
	}
	if ts, err = dispatch.WithShards("demo", "dev", 1, ts); err != nil {
		r.t.Fatal(err)
	}
	if err := r.d.Apply(context.Background(), ts); err != nil {
		r.t.Fatalf("the dispatcher refused triggers.json: %v\n%s", err, raw)
	}
	r.names = nil
	for _, tr := range ts {
		r.names = append(r.names, tr.Name)
	}
}

func (r *runAFunctionOnlyWhenAFieldChangesRig) write(typ, path string, data event.DocumentData) string {
	r.t.Helper()
	ev, err := event.New(typ, "documents/"+path, event.Origin{Source: "//test", AuthType: event.AuthUser, AuthID: "ana"}, data)
	if err != nil {
		r.t.Fatal(err)
	}
	if _, err := r.log.Append(context.Background(), path, commitlog.Any, ev); err != nil {
		r.t.Fatal(err)
	}
	return ev.ID
}

// settle waits until every trigger has finished with every event.
func (r *runAFunctionOnlyWhenAFieldChangesRig) settle() {
	r.t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(30 * time.Second)
	for _, name := range r.names {
		for {
			if cons, err := r.js.Consumer(ctx, "FB_DEMO_DEV_DB_DEFAULT", name); err == nil {
				newest, nerr := runAFunctionOnlyWhenAFieldChangesNewest(ctx, r.js, "FB_DEMO_DEV_DB_DEFAULT", cons)
				info, ierr := cons.Info(ctx)
				if nerr == nil && ierr == nil && info.AckFloor.Stream >= newest && info.NumPending == 0 && info.NumAckPending == 0 {
					break
				}
			}
			if time.Now().After(deadline) {
				r.t.Fatalf("trigger %s hasn't finished with its events", name)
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

func (r *runAFunctionOnlyWhenAFieldChangesRig) got(trigger string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.gotIDs[trigger])
}

// runAFunctionOnlyWhenAFieldChangesFunction reads a Function as kubectl
// would send it, refusing what the Function's type doesn't have.
func runAFunctionOnlyWhenAFieldChangesFunction(t *testing.T, manifest string) *v1alpha1.Function {
	t.Helper()
	raw, err := yaml.YAMLToJSON([]byte(manifest))
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var fn v1alpha1.Function
	if err := dec.Decode(&fn); err != nil {
		t.Fatalf("a Function's trigger.document doesn't take fields: %v\n%s", err, manifest)
	}
	return &fn
}

// The story of the item: the mail function on an order runs when its
// status changes, and no longer when somebody edits the note.
func TestRunAFunctionOnlyWhenAFieldChangesDemo(t *testing.T) {
	r := runAFunctionOnlyWhenAFieldChangesNewRig(t)
	manifest := `apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata:
  name: order-mail
spec:
  image: registry.example/order-mail:1
  trigger:
    document:
      path: orders/{id}
      fields: [status]
`
	fmt.Print(manifest)
	var fn v1alpha1.Function // as the API server keeps it
	if err := yaml.Unmarshal([]byte(manifest), &fn); err != nil {
		t.Fatal(err)
	}
	r.run(r.triggersJSON(&fn))

	type m = map[string]any
	steps := []struct {
		show string
		typ  string
		data event.DocumentData
		runs bool
	}{
		{`create orders/o-1001 {"status": "new", "note": ""}`, event.DocumentCreated,
			event.DocumentData{New: m{"status": "new", "note": ""}}, true},
		{`update orders/o-1001 {"note": "call before delivery"}`, event.DocumentUpdated,
			event.DocumentData{Old: m{"status": "new", "note": ""}, New: m{"status": "new", "note": "call before delivery"}}, false},
		{`update orders/o-1001 {"status": "paid"}`, event.DocumentUpdated,
			event.DocumentData{Old: m{"status": "new", "note": "call before delivery"}, New: m{"status": "paid", "note": "call before delivery"}}, true},
		{`update orders/o-1001 {"status": "paid"} again`, event.DocumentUpdated,
			event.DocumentData{Old: m{"status": "paid", "note": "call before delivery"}, New: m{"status": "paid", "note": "call before delivery"},
				UpdateMask: []string{"status"}}, false},
		{`delete orders/o-1001`, event.DocumentDeleted,
			event.DocumentData{Old: m{"status": "paid", "note": "call before delivery"}}, true},
	}
	var wrong []string
	for _, s := range steps {
		before := len(r.got("fn-order-mail"))
		fmt.Printf("> %s\n", s.show)
		r.write(s.typ, "orders/o-1001", s.data)
		r.settle()
		ran := len(r.got("fn-order-mail")) > before
		if ran {
			fmt.Println("  order-mail runs")
		} else {
			fmt.Println("  order-mail doesn't run")
		}
		if ran != s.runs {
			wrong = append(wrong, s.show)
		}
	}
	if len(wrong) > 0 {
		t.Errorf("order-mail ran when it shouldn't, or didn't when it should, at: %q", wrong)
	}
}

// fields of a Function reach the dispatcher in triggers.json, under the
// same name, and hold back the updates that change none of them, with what
// events leaves out still left out. A Function without fields, or with an
// empty list, gets every write as before.
func TestRunAFunctionOnlyWhenAFieldChangesFunctionFields(t *testing.T) {
	r := runAFunctionOnlyWhenAFieldChangesNewRig(t)
	all := []string{"status", "address.city", "priority", "owner"}
	rand.Shuffle(len(all), func(i, j int) { all[i], all[j] = all[j], all[i] })
	watched, unwatched := all[:2], all[2:]
	manifest := func(name, extra string) string {
		return `apiVersion: flyerbase.dev/v1alpha1
kind: Function
metadata:
  name: ` + name + `
spec:
  image: registry.example/` + name + `:1
  trigger:
    document:
      path: orders/{id}
` + extra
	}
	list, _ := json.Marshal(watched)
	source := runAFunctionOnlyWhenAFieldChangesFunction(t, manifest("watch", "      fields: "+string(list)+"\n"))
	// A controller works with a snapshot. Reading a later revision into the
	// original object must leave the snapshot's watched fields intact.
	withFields := source.DeepCopy()
	updated, err := json.Marshal(unwatched)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`{"spec":{"trigger":{"document":{"fields":`+string(updated)+`}}}}`), source); err != nil {
		t.Fatal(err)
	}
	updatesOnly := runAFunctionOnlyWhenAFieldChangesFunction(t, manifest("watch-updates",
		"      events: [updated]\n      fields: "+string(list)+"\n"))
	empty := runAFunctionOnlyWhenAFieldChangesFunction(t, manifest("empty", "      fields: []\n"))
	plain := runAFunctionOnlyWhenAFieldChangesFunction(t, manifest("plain", ""))

	// Translating the field selection must preserve the delivery contract.
	withFields.Spec.Delivery.Concurrency = 3
	withFields.Spec.Delivery.MaxInFlight = 7
	updatesOnly.Spec.Delivery.Ordered = true
	updatesOnly.Spec.Delivery.MaxDeliver = 4
	raw := r.triggersJSON(withFields, updatesOnly, empty, plain)
	parsed, err := dispatch.ParseConfig(raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, tr := range parsed {
		switch tr.Name {
		case "fn-watch":
			if tr.Concurrency != 3 || tr.MaxAckPending != 7 {
				t.Errorf("delivery limits changed: %d concurrent, %d in flight", tr.Concurrency, tr.MaxAckPending)
			}
		case "fn-watch-updates":
			if !tr.Ordered || tr.MaxDeliver != 4 {
				t.Errorf("ordered=%v, attempts=%d, want true and 4", tr.Ordered, tr.MaxDeliver)
			}
		}
	}
	// The same controller also writes queue triggers, which have no document.
	queued := runAFunctionOnlyWhenAFieldChangesFunction(t, `{"metadata":{"name":"work"},"spec":{"trigger":{"task":{"queue":"jobs"}}}}`)
	queue, err := dispatch.ParseConfig(r.triggersJSON(queued))
	if err != nil || len(queue) != 1 || queue[0].Queue != "jobs" {
		t.Fatalf("queue trigger changed: %+v, %v", queue, err)
	}

	var file struct {
		Triggers []map[string]json.RawMessage `json:"triggers"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	for _, ft := range file.Triggers {
		var name string
		_ = json.Unmarshal(ft["name"], &name)
		var fields []string
		if f, ok := ft["fields"]; ok {
			if err := json.Unmarshal(f, &fields); err != nil {
				t.Errorf("%s: fields in triggers.json: %v", name, err)
			}
		}
		slices.Sort(fields)
		want := []string(nil)
		if name == "fn-watch" || name == "fn-watch-updates" {
			want = slices.Sorted(slices.Values(watched))
		}
		if !slices.Equal(fields, want) {
			t.Errorf("%s: fields in triggers.json are %q, want %q\n%s", name, fields, want, raw)
		}
	}
	r.run(raw)

	city := func(doc map[string]any, v any) {
		if v == nil {
			delete(doc, "address")
			return
		}
		doc["address"] = map[string]any{"city": v, "zip": "1010"}
	}
	set := func(doc map[string]any, field string, v any) {
		if field == "address.city" {
			city(doc, v)
			return
		}
		doc[field] = v
	}
	base := func() map[string]any {
		doc := map[string]any{"note": fmt.Sprintf("n%d", rand.IntN(1e6))}
		for _, f := range all {
			set(doc, f, fmt.Sprintf("%s-%d", f, rand.IntN(1e6)))
		}
		return doc
	}
	type expect struct {
		id                    string
		what                  string
		watch, updates, every bool
	}
	var writes []expect
	path := func() string { return fmt.Sprintf("orders/o%d", rand.IntN(1e9)) }
	for _, f := range watched {
		old := base()
		next := runAFunctionOnlyWhenAFieldChangesCopy(old)
		set(next, f, fmt.Sprintf("changed-%d", rand.IntN(1e6)))
		writes = append(writes, expect{r.write(event.DocumentUpdated, path(), event.DocumentData{Old: old, New: next}),
			f + " changes", true, true, true})
	}
	for _, f := range unwatched {
		old := base()
		next := runAFunctionOnlyWhenAFieldChangesCopy(old)
		set(next, f, fmt.Sprintf("changed-%d", rand.IntN(1e6)))
		writes = append(writes, expect{r.write(event.DocumentUpdated, path(), event.DocumentData{Old: old, New: next}),
			f + " changes", false, false, true})
	}
	old := base()
	writes = append(writes, expect{r.write(event.DocumentUpdated, path(), event.DocumentData{Old: old, New: runAFunctionOnlyWhenAFieldChangesCopy(old), UpdateMask: watched}),
		"the same values are written again", false, false, true})
	writes = append(writes, expect{r.write(event.DocumentCreated, path(), event.DocumentData{New: base()}),
		"an order is created", true, false, true})
	writes = append(writes, expect{r.write(event.DocumentCreated, path(), event.DocumentData{New: map[string]any{"note": "only"}}),
		"an order with only a note is created", false, false, true})
	writes = append(writes, expect{r.write(event.DocumentDeleted, path(), event.DocumentData{Old: base()}),
		"an order is deleted", true, false, true})
	writes = append(writes, expect{r.write(event.DocumentErased, path(), event.DocumentData{}),
		"an order is erased", true, false, true})
	r.settle()

	for _, w := range writes {
		for trigger, want := range map[string]bool{
			"fn-watch": w.watch, "fn-watch-updates": w.updates, "fn-empty": w.every, "fn-plain": w.every,
		} {
			if n := slices.Index(r.got(trigger), w.id); (n >= 0) != want {
				t.Errorf("%s: Function %s got it: %v, want %v (fields %q)", w.what, strings.TrimPrefix(trigger, "fn-"), n >= 0, want, watched)
			}
		}
	}
}

func runAFunctionOnlyWhenAFieldChangesCopy(m map[string]any) map[string]any {
	raw, _ := json.Marshal(m)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return out
}

// A Function with a field name that isn't valid isn't ready, with a message
// that names it; one with odd but valid names is.
func TestRunAFunctionOnlyWhenAFieldChangesFunctionRefusesBadFieldNames(t *testing.T) {
	compile := func(fields []string) error {
		raw, _ := json.Marshal(map[string]any{"document": map[string]any{"path": "orders/{id}", "fields": fields}})
		var tr v1alpha1.FunctionTrigger
		if err := json.Unmarshal(raw, &tr); err != nil {
			t.Fatal(err)
		}
		_, err := Compile("demo", "dev", fmt.Sprintf("f%d", rand.IntN(1000)), &tr)
		return err
	}
	for _, bad := range []string{"", "a..b", ".status", "status.", "a b", "`open", "1st", "x*", "`a`b"} {
		fields := []string{"status", bad}
		if rand.IntN(2) == 0 {
			fields[0], fields[1] = fields[1], fields[0]
		}
		err := compile(fields)
		switch {
		case err == nil:
			t.Errorf("fields %q accepted", fields)
		case !strings.Contains(strings.ToLower(err.Error()), "field"):
			t.Errorf("fields %q: the message doesn't say that a field is wrong: %v", fields, err)
		case bad != "" && !strings.Contains(err.Error(), bad) && !strings.Contains(err.Error(), fmt.Sprintf("%q", bad)):
			t.Errorf("fields %q: the message doesn't name %q: %v", fields, bad, err)
		}
	}
	good := []string{"status", "address.city", "`ship to`.city", "`größe`", "`v1.2`", "_x", "a-b"}
	rand.Shuffle(len(good), func(i, j int) { good[i], good[j] = good[j], good[i] })
	if err := compile(good); err != nil {
		t.Errorf("fields %q refused: %v", good, err)
	}
	if err := compile(nil); err != nil {
		t.Errorf("a document trigger without fields refused: %v", err)
	}
}

// The cluster keeps fields: the Function resource's schema has them, as a
// list of names, on a document trigger.
func TestRunAFunctionOnlyWhenAFieldChangesClusterKeepsFields(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "crds", "flyerbase.dev_functions.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var crd struct {
		Spec struct {
			Versions []struct {
				Name   string `json:"name"`
				Schema struct {
					OpenAPIV3Schema runAFunctionOnlyWhenAFieldChangesSchema `json:"openAPIV3Schema"`
				} `json:"schema"`
			} `json:"versions"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &crd); err != nil {
		t.Fatal(err)
	}
	if len(crd.Spec.Versions) == 0 {
		t.Fatal("the Function resource has no versions")
	}
	for _, v := range crd.Spec.Versions {
		s := v.Schema.OpenAPIV3Schema
		for _, p := range []string{"spec", "trigger", "document", "fields"} {
			next, ok := s.Properties[p]
			if !ok {
				t.Fatalf("version %s: the cluster drops %s of a Function: the schema has no such property", v.Name, p)
			}
			s = next
		}
		if s.Type != "array" || s.Items == nil || s.Items.Type != "string" {
			t.Errorf("version %s: fields of a document trigger are %q of %v, want a list of strings", v.Name, s.Type, s.Items)
		}
	}
}

type runAFunctionOnlyWhenAFieldChangesSchema struct {
	Type       string                                             `json:"type"`
	Properties map[string]runAFunctionOnlyWhenAFieldChangesSchema `json:"properties"`
	Items      *runAFunctionOnlyWhenAFieldChangesSchema           `json:"items"`
}
