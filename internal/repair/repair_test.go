package repair

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"

	"github.com/ns-consult/flyerbase/internal/event"
)

type logb struct {
	t     *testing.T
	seq   uint64
	slice []Logged
}

func (b *logb) add(typ, path string, auth event.AuthType, id, rev, cause string, before, after map[string]any) *event.Event {
	b.t.Helper()
	b.seq++
	e, err := event.New(typ, "documents/"+path, event.Origin{Source: "//t", AuthType: auth, AuthID: id, FunctionRevision: rev},
		map[string]any{"old": before, "new": after})
	if err != nil {
		b.t.Fatal(err)
	}
	e.PartitionKey = path
	if cause != "" {
		e.CausationID, e.Hops = cause, 1
	}
	b.slice = append(b.slice, Logged{Version: b.seq, Event: e})
	return e
}

func doc(kv ...any) map[string]any {
	m := map[string]any{}
	for i := 0; i < len(kv); i += 2 {
		m[kv[i].(string)] = kv[i+1]
	}
	return m
}

// fixedRevision answers each cause with the writes the fixed revision makes.
func fixedRevision(writes map[string][]Write) DryRunner {
	return func(_ context.Context, cause *event.Event) ([]Write, error) {
		ws, ok := writes[cause.ID]
		if !ok {
			return nil, errors.New("no answer")
		}
		return ws, nil
	}
}

func TestPlanCorrectsBadRevisionWrites(t *testing.T) {
	b := &logb{t: t}
	u1 := b.add(event.DocumentCreated, "events/e1", event.AuthUser, "alice", "", "", nil, doc("title", "Jazz"))
	u2 := b.add(event.DocumentCreated, "events/e2", event.AuthUser, "alice", "", "", nil, doc("title", "Market"))
	u3 := b.add(event.DocumentCreated, "events/e3", event.AuthUser, "alice", "", "", nil, doc("title", "5k"))
	// The bad revision writes a wrong summary for e1, a right one for e2,
	// a stray document for e3, and sends a message.
	bad1 := b.add(event.DocumentCreated, "summaries/e1", event.AuthWorkload, "publisher", "pub-7", u1.ID, nil, doc("title", "JAZZ", "seen", true))
	b.add(event.DocumentCreated, "summaries/e2", event.AuthWorkload, "publisher", "pub-7", u2.ID, nil, doc("title", "Market", "seen", true))
	stray := b.add(event.DocumentCreated, "strays/e3", event.AuthWorkload, "publisher", "pub-7", u3.ID, nil, doc("x", 1))
	msg, _ := event.New(event.MessageSendRequested, "topics/news", event.Origin{Source: "//t", AuthType: event.AuthWorkload,
		AuthID: "publisher", FunctionRevision: "pub-7"}, map[string]any{})
	msg.CausationID, msg.Hops = u1.ID, 1
	b.slice = append(b.slice, Logged{Version: 99, Event: msg})
	// The stable revision's writes are left alone.
	b.add(event.DocumentCreated, "summaries/old", event.AuthWorkload, "publisher", "pub-6", u1.ID, nil, doc("title", "x"))

	p := Planner{Revision: "pub-7", Function: "publisher", Fixed: fixedRevision(map[string][]Write{
		u1.ID: {{Method: "PATCH", Path: "summaries/e1", UpdateMask: "seen,title", Body: doc("seen", true, "title", "Jazz")}},
		u2.ID: {{Method: "PATCH", Path: "summaries/e2", UpdateMask: "seen,title", Body: doc("seen", true, "title", "Market")}},
		u3.ID: {{Method: "PATCH", Path: "summaries/e3", UpdateMask: "seen,title", Body: doc("seen", true, "title", "5k")}},
	})}
	plan, err := p.Plan(context.Background(), b.slice)
	if err != nil {
		t.Fatal(err)
	}
	if plan.BadWrites != 3 || plan.Causes != 3 {
		t.Fatalf("plan %+v", plan)
	}
	byPath := map[string]Correction{}
	for _, c := range plan.Corrections {
		byPath[c.Path] = c
	}
	if c := byPath["summaries/e1"]; c.Method != "PUT" || !reflect.DeepEqual(c.Body, doc("seen", true, "title", "Jazz")) ||
		c.IfMatch != 4 || c.BadEvent != bad1.ID || c.Cause != u1.ID || c.CorrelationID != u1.CorrelationID {
		t.Fatalf("e1 correction %+v", c)
	}
	if c := byPath["strays/e3"]; c.Method != "DELETE" || c.IfMatch != 6 || c.BadEvent != stray.ID {
		t.Fatalf("stray correction %+v", c)
	}
	if !reflect.DeepEqual(plan.Unchanged, []string{"summaries/e2"}) {
		t.Fatalf("unchanged %v", plan.Unchanged)
	}
	if len(plan.Conflicts) != 1 || plan.Conflicts[0].Path != "summaries/e3" {
		t.Fatalf("a write the bad revision missed, with no version to guard it, is for a human: %+v", plan.Conflicts)
	}
	if len(plan.SideEffects) != 1 || plan.SideEffects[0].EventID != msg.ID {
		t.Fatalf("side effects %+v", plan.SideEffects)
	}
	if len(plan.Corrections) != 2 {
		t.Fatalf("corrections %+v", plan.Corrections)
	}
}

func TestPlanReportsDocumentsChangedSince(t *testing.T) {
	b := &logb{t: t}
	u1 := b.add(event.DocumentCreated, "events/e1", event.AuthUser, "alice", "", "", nil, doc("title", "Jazz"))
	b.add(event.DocumentUpdated, "summaries/e1", event.AuthWorkload, "publisher", "pub-7", u1.ID, doc("title", "Jazz"), doc("title", "JAZZ"))
	b.add(event.DocumentUpdated, "summaries/e1", event.AuthUser, "bob", "", "", doc("title", "JAZZ"), doc("title", "Jazz!"))
	p := Planner{Revision: "pub-7", Fixed: fixedRevision(map[string][]Write{
		u1.ID: {{Method: "PATCH", Path: "summaries/e1", UpdateMask: "title", Body: doc("title", "Jazz")}},
	})}
	plan, err := p.Plan(context.Background(), b.slice)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Corrections) != 0 || len(plan.Conflicts) != 1 || plan.Conflicts[0].Path != "summaries/e1" {
		t.Fatalf("plan %+v", plan)
	}
}

func TestPlanRestoresWhatBadRevisionDeletedOrUpdated(t *testing.T) {
	b := &logb{t: t}
	u1 := b.add(event.DocumentCreated, "events/e1", event.AuthUser, "alice", "", "", nil, doc("t", 1))
	b.add(event.DocumentDeleted, "summaries/e1", event.AuthWorkload, "publisher", "pub-7", u1.ID, doc("title", "Jazz", "n", 2), nil)
	b.add(event.DocumentUpdated, "counts/all", event.AuthWorkload, "publisher", "pub-7", u1.ID, doc("n", 4), doc("n", 40))
	p := Planner{Revision: "pub-7", Fixed: fixedRevision(map[string][]Write{
		u1.ID: {{Method: "PATCH", Path: "counts/all", UpdateMask: "n", Body: doc("n", 5)}}, // fixed leaves the summary alone
	})}
	plan, err := p.Plan(context.Background(), b.slice)
	if err != nil {
		t.Fatal(err)
	}
	want := []Correction{
		{Path: "counts/all", Method: "PUT", Body: doc("n", float64(5)), IfMatch: 3},
		{Path: "summaries/e1", Method: "PUT", Body: doc("title", "Jazz", "n", float64(2)), IfMatch: 2},
	}
	if len(plan.Corrections) != 2 {
		t.Fatalf("%+v", plan)
	}
	for i, w := range want {
		c := plan.Corrections[i]
		if c.Path != w.Path || c.Method != w.Method || c.IfMatch != w.IfMatch || !same(c.Body, w.Body) {
			t.Fatalf("correction %d: %+v, want %+v", i, c, w)
		}
	}
}

func TestPlanCauseNotReplayed(t *testing.T) {
	b := &logb{t: t}
	b.add(event.DocumentCreated, "summaries/e1", event.AuthWorkload, "publisher", "pub-7", "missing-cause", nil, doc("x", 1))
	plan, err := Planner{Revision: "pub-7", Fixed: fixedRevision(nil)}.Plan(context.Background(), b.slice)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Conflicts) != 1 || plan.NotReplayed["missing-cause"] == "" {
		t.Fatalf("%+v", plan)
	}
}

func TestAfter(t *testing.T) {
	at, other := "2026-05-01T10:00:00.000000Z", "2026-06-01T10:00:00.000000Z"
	was := state{doc("a", 1, "m", doc("x", 1, "y", at, "z", at)), map[string]string{"m.y": "timestamp", "m.z": "timestamp"}}
	for name, c := range map[string]struct {
		write Write
		want  state
	}{
		"fields in maps": {Write{Method: "PATCH", UpdateMask: "m.x,a,gone", Body: doc("m", doc("x", 9))},
			state{doc("m", doc("x", 9, "y", at, "z", at)), was.types}},
		"fields by their paths": {Write{Method: "PATCH", UpdateMask: "m.x,m.y", Body: doc("m.x", 9, "m.y", other), Types: map[string]string{"m.y": "timestamp"}},
			state{doc("a", 1, "m", doc("x", 9, "y", other, "z", at)), was.types}},
		"a time as a text": {Write{Method: "PATCH", UpdateMask: "m.y", Body: doc("m.y", other)},
			state{doc("a", 1, "m", doc("x", 1, "y", other, "z", at)), map[string]string{"m.z": "timestamp"}}},
		"no mask": {Write{Method: "PATCH", Body: doc("m", 2)}, state{doc("a", 1, "m", 2), nil}},
		"put":     {Write{Method: "PUT", Body: doc("b", at), Types: map[string]string{"b": "timestamp"}}, state{doc("b", at), map[string]string{"b": "timestamp"}}},
		"delete":  {Write{Method: "DELETE"}, state{}},
	} {
		if got, err := was.after(c.write); err != nil || !got.equal(c.want) {
			t.Errorf("%s: %+v %v, want %+v", name, got, err, c.want)
		}
	}
	if _, err := was.after(Write{Method: "PATCH", UpdateMask: "a", Body: doc("a", at), Types: map[string]string{"b": "timestamp"}}); err == nil {
		t.Error("a type outside the mask is taken")
	}
	if (state{doc: doc("n", json.Number("9007199254740993"))}).equal(state{doc: doc("n", json.Number("9007199254740992"))}) {
		t.Error("two large whole numbers are the same")
	}
	if !(state{doc: doc("n", json.Number("5.0"))}).equal(state{doc: doc("n", 5)}) {
		t.Error("5.0 isn't 5")
	}
}

// typed adds the types of an event's values to it.
func typed(t *testing.T, e *event.Event, types map[string]string) *event.Event {
	t.Helper()
	d := map[string]any{}
	if err := json.Unmarshal(e.Data, &d); err != nil {
		t.Fatal(err)
	}
	d["types"] = types
	var err error
	if e.Data, err = json.Marshal(d); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestPlanKeepsTypes(t *testing.T) {
	at := "2026-05-01T10:00:00.000000Z"
	times := map[string]string{"at": "timestamp"}
	b := &logb{t: t}
	made := typed(t, b.add(event.DocumentCreated, "events/e1", event.AuthUser, "alice", "", "", nil, doc("at", at, "n", 1)), times)
	// The bad revision wrote the whole document back and lost the type; the title is right.
	b.add(event.DocumentUpdated, "events/e1", event.AuthWorkload, "publisher", "pub-7", made.ID, doc("at", at, "n", 1), doc("at", at, "n", 1, "title", "Jazz"))
	fixed := fixedRevision(map[string][]Write{made.ID: {{Method: "PATCH", Path: "events/e1", UpdateMask: "title", Body: doc("title", "Jazz")}}})
	check := func(name string, p Planner, slice []Logged) {
		t.Helper()
		plan, err := p.Plan(context.Background(), slice)
		if err != nil {
			t.Fatal(err)
		}
		if len(plan.Corrections) != 1 || !reflect.DeepEqual(plan.Corrections[0].Types, times) || plan.Corrections[0].IfMatch != 2 {
			t.Errorf("%s: %+v", name, plan)
		}
	}
	check("whole slice", Planner{Revision: "pub-7", Fixed: fixed}, b.slice)

	later := b.slice[1:]
	causes := func(context.Context, string) (*event.Event, error) { return made, nil }
	check("slice that begins later", Planner{Revision: "pub-7", Fixed: fixed, Causes: causes,
		Before: func(_ context.Context, versions map[string]uint64) (map[string]*event.Event, error) {
			if !reflect.DeepEqual(versions, map[string]uint64{"events/e1": 2}) {
				t.Errorf("asked for %v", versions)
			}
			return map[string]*event.Event{"events/e1": made}, nil
		}}, later)

	gone := func(context.Context, map[string]uint64) (map[string]*event.Event, error) { return nil, nil }
	plan, err := Planner{Revision: "pub-7", Fixed: fixed, Causes: causes, Before: gone}.Plan(context.Background(), later)
	if err != nil || len(plan.Corrections) != 0 || len(plan.Conflicts) != 1 {
		t.Errorf("the change before is gone: %+v %v", plan, err)
	}
}

func TestApplierSendsTypes(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = r.Method + " " + r.URL.Path + " " + r.Header.Get("If-Match") + r.Header.Get("Ce-Causationid") + " " + string(b)
		_, _ = io.WriteString(w, `{"writes":[{"path":"a/1","version":9}]}`)
	}))
	defer srv.Close()
	rs := Applier{DataURL: srv.URL}.Apply(context.Background(), []Correction{{Path: "a/1", Method: "PUT", Body: doc("at", "x"),
		Types: map[string]string{"at": "timestamp"}, IfMatch: 4, BadEvent: "bad-1", CorrelationID: "corr", Hops: 1}})
	if want := `POST /v1/batch bad-1 {"writes":[{"data":{"at":"x"},"ifVersion":4,"op":"set","path":"a/1","types":{"at":"timestamp"}}]}`; got != want {
		t.Errorf("sent %s, want %s", got, want)
	}
	if rs[0].Status != "applied" || rs[0].Version != 9 {
		t.Errorf("%+v", rs)
	}
}

func TestApplierSendsGuardedCorrections(t *testing.T) {
	var mu sync.Mutex
	var seen []*http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		seen = append(seen, r)
		mu.Unlock()
		if r.Header.Get("If-Match") == `"7"` {
			w.WriteHeader(http.StatusConflict)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"version": 12})
	}))
	defer srv.Close()
	res := Applier{DataURL: srv.URL, Token: "tok"}.Apply(context.Background(), []Correction{
		{Path: "summaries/e 1", Method: "PUT", Body: doc("a", 1), IfMatch: 4, BadEvent: "bad-1", CorrelationID: "corr", Hops: 1},
		{Path: "strays/e3", Method: "DELETE", IfMatch: 7, BadEvent: "bad-2"},
	})
	if res[0].Status != "applied" || res[0].Version != 12 || res[1].Status != "conflict" {
		t.Fatalf("%+v", res)
	}
	r := seen[0]
	if r.Method != "PUT" || r.URL.EscapedPath() != "/v1/documents/summaries/e%201" || r.Header.Get("If-Match") != `"4"` ||
		r.Header.Get("Authorization") != "Bearer tok" || r.Header.Get("Ce-Causationid") != "bad-1" ||
		r.Header.Get("Ce-Correlationid") != "corr" || r.Header.Get("Ce-Hops") != "1" {
		t.Fatalf("request %s %s %v", r.Method, r.URL, r.Header)
	}
}
