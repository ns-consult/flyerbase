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
		if c.Path != w.Path || c.Method != w.Method || c.IfMatch != w.IfMatch || !reflect.DeepEqual(clone(c.Body), w.Body) {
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

func TestApply(t *testing.T) {
	got := Apply(doc("a", 1, "m", doc("x", 1, "y", 2)), Write{Method: "PATCH", UpdateMask: "m.x,a,gone", Body: doc("m", doc("x", 9))})
	if !reflect.DeepEqual(got, doc("m", doc("x", float64(9), "y", float64(2)))) {
		t.Fatalf("%v", got)
	}
	if Apply(doc("a", 1), Write{Method: "DELETE"}) != nil {
		t.Fatal("delete")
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
