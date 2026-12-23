package erasure

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/messaging"
	"github.com/ns-consult/flyerbase/internal/subject"
)

var personalMap = map[string]dataapi.Governance{
	"users":    {Personal: &dataapi.Personal{Subject: "id"}},
	"comments": {Personal: &dataapi.Personal{Subject: "field:authorId"}},
	"flyers":   {Personal: &dataapi.Personal{Subject: "field:maker.uid", Objects: "uploads/flyers/{id}"}},
	"tags":     {Personal: &dataapi.Personal{Subject: "none"}},
	"audit":    {Sensitivity: event.Internal},
}

// seedPeople writes two users' data across mapped, "none" and unmapped
// collections and waits for the projection.
func seedPeople(t *testing.T, f fixture) {
	t.Helper()
	ctx := context.Background()
	for _, c := range []string{"users", "comments", "flyers", "tags", "audit", "venues"} {
		f.api.Types[c] = "Post" // the test rules allow alice's public posts
	}
	var last uint64
	for path, data := range map[string]map[string]any{
		"users/u1":              {"name": "Ann"},
		"users/u1/settings/s":   {"dark": true},
		"users/u10":             {"name": "Not Ann"}, // prefix of no u1 path
		"users/u2":              {"name": "Bo"},
		"comments/c1":           {"authorId": "u1", "text": "hi"},
		"comments/c1/likes/l1":  {"by": "u2"},
		"comments/c2":           {"authorId": "u2"},
		"comments/c3":           {"authorId": "u1x"},
		"flyers/f3":             {"maker": map[string]any{"uid": "u1"}},
		"flyers/f4":             {"maker": map[string]any{"uid": "u2"}},
		"flyers/f5":             {"maker": "u1"}, // not the mapped field
		"tags/t1":               {"by": "u1"},
		"audit/a1":              {"uid": "u1"},
		"venues/v1":             {"name": "Hall"},
		"posts/p1/comments/pc1": {"authorId": "u1"}, // under an unmapped top level
	} {
		doc := post(path)
		for k, v := range data {
			doc[k] = v
		}
		w, err := f.api.Create(ctx, alice, path, doc, "")
		if err != nil {
			t.Fatal(path, err)
		}
		last = max(last, w.Version)
	}
	if err := f.store.WaitFor(ctx, last, 10*time.Second); err != nil {
		t.Fatal(err)
	}
}

func TestMapUser(t *testing.T) {
	f := setup(t, 1)
	seedPeople(t, f)
	ctx := context.Background()
	got, err := Map{Store: f.store, Governance: personalMap}.User(ctx, "u1")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"comments/c1", "comments/c1/likes/l1", "flyers/f3", "users/u1", "users/u1/settings/s"}; !slices.Equal(got.Documents, want) {
		t.Errorf("documents %v, want %v", got.Documents, want)
	}
	if want := []string{"uploads/flyers/f3"}; !slices.Equal(got.Objects, want) {
		t.Errorf("objects %v, want %v", got.Objects, want)
	}
	if want := []string{"audit", "posts", "venues"}; !slices.Equal(got.Unmapped, want) {
		t.Errorf("unmapped %v, want %v", got.Unmapped, want)
	}
	none, err := Map{Store: f.store, Governance: personalMap}.User(ctx, "nobody")
	if err != nil || len(none.Documents) != 0 || none.Objects != nil {
		t.Errorf("nobody: %+v %v", none, err)
	}
	for _, bad := range []string{"", "users/u1"} {
		if _, err := (Map{Store: f.store}).User(ctx, bad); err == nil {
			t.Errorf("uid %q accepted", bad)
		}
	}
}

// A user request is planned through the map, erases what it finds, and
// reports objects and unmapped collections as residuals, by count and
// collection name only.
func TestWorkerErasesAUser(t *testing.T) {
	f := setup(t, 1)
	seedPeople(t, f)
	ctx := context.Background()
	l := ledger(f)
	if err := l.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	id, err := l.RequestUser(ctx, "ops", "u1")
	if err != nil {
		t.Fatal(err)
	}
	if err := (&Worker{Ledger: l, Eraser: f.er}).Process(ctx, id); err == nil || !strings.Contains(err.Error(), "personal data map") {
		t.Fatalf("worker without a map: %v", err)
	}
	msg := &messaging.Env{JS: f.js, Project: scope.Project, Env: scope.Env}
	if err := msg.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	o := event.Origin{Source: "//test", AuthType: event.AuthUser, AuthID: "u1"}
	if _, err := msg.Register(ctx, messaging.FCM, "phone", "u1", o); err != nil {
		t.Fatal(err)
	}
	if _, err := msg.Register(ctx, messaging.FCM, "other", "u2", o); err != nil {
		t.Fatal(err)
	}
	if _, err := f.js.CreateStream(ctx, jetstream.StreamConfig{Name: subject.EnvStream(scope.Project, scope.Env, "AGENTS"),
		Subjects: []string{subject.Root + "." + scope.Project + "." + scope.Env + ".agent.>"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.js.Publish(ctx, subject.AgentSession(scope.Project, scope.Env, "triage", "s1"), []byte(`{"onbehalfof":"u1"}`)); err != nil {
		t.Fatal(err)
	}
	w := &Worker{Ledger: l, Eraser: f.er, Map: &Map{Store: f.store, Governance: personalMap}, Messaging: msg}
	if err := w.Process(ctx, id); err != nil {
		t.Fatal(err)
	}
	evs := ledgerEvents(t, f.js, l, id)
	if len(evs) != 3 {
		t.Fatalf("ledger %v", types(evs))
	}
	var p Planned
	_ = json.Unmarshal(evs[1].Data, &p)
	if len(p.Documents) != 5 || len(p.Objects) != 1 || len(p.Unmapped) != 3 {
		t.Errorf("plan %+v", p)
	}
	var c Completed
	_ = json.Unmarshal(evs[2].Data, &c)
	if ids, _ := msg.UserTokens(ctx, "u1"); len(ids) != 0 {
		t.Errorf("u1 tokens left: %v", ids)
	}
	if ids, _ := msg.UserTokens(ctx, "u2"); len(ids) != 1 {
		t.Errorf("u2 tokens: %v", ids)
	}
	if c.Messaging != 2 || c.AgentSessions != 1 || c.Documents != 5 || !slices.Contains(c.Residuals, "1 storage objects (#292)") || !slices.Contains(c.Residuals, "unmapped collections: audit, posts, venues") {
		t.Errorf("completed %+v", c)
	}
	if strings.Contains(string(evs[2].Data), "u1") {
		t.Errorf("completed names the user: %s", evs[2].Data)
	}
	for _, path := range p.Documents {
		if _, err := f.api.Get(ctx, alice, path, 0); !errors.Is(err, dataapi.ErrNotFound) {
			t.Errorf("%s still readable: %v", path, err)
		}
	}
	for _, path := range []string{"users/u10", "users/u2", "comments/c2", "flyers/f5", "tags/t1"} {
		if _, err := f.api.Get(ctx, alice, path, 0); err != nil {
			t.Errorf("%s gone: %v", path, err)
		}
	}
}
