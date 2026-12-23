package erasure

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/messaging"
	"github.com/ns-consult/flyerbase/internal/storage"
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
	blobs := &fakeBlobs{objs: map[string]string{"uploads/flyers/f3": "image/png", "uploads/users/u1/me.jpg": "image/jpeg", "uploads/users/u2/x.jpg": "image/jpeg"}}
	st := &storage.API{Blobs: blobs, JS: f.js, Project: scope.Project, Env: scope.Env, Source: "//test/storage"}
	if err := st.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	// The upload event of u1's own file, which finds it and gets scrubbed.
	upSubj, _ := subject.Object(scope.Project, scope.Env, "uploads", "users/u1/me.jpg")
	if _, err := f.js.Publish(ctx, upSubj, []byte(`{"type":"dev.flyerbase.object.v1.finalized","authid":"u1"}`)); err != nil {
		t.Fatal(err)
	}
	dir := &auth.Directory{JS: f.js, Project: scope.Project, Env: scope.Env, Source: "//test/auth"}
	if err := dir.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := dir.Create(ctx, &auth.User{UID: "u1", Providers: []auth.ProviderLink{{Issuer: "https://accounts.google.com", Subject: "g1"}}, CreatedAt: time.Now()}, o); err != nil {
		t.Fatal(err)
	}
	w := &Worker{Ledger: l, Eraser: f.er, Map: &Map{Store: f.store, Governance: personalMap}, Messaging: msg, Storage: st, Identity: dir}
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
	if _, ok := blobs.objs["uploads/users/u2/x.jpg"]; len(blobs.objs) != 1 || !ok {
		t.Errorf("objects left %v", blobs.objs)
	}
	if _, err := dir.Get(ctx, "u1"); !errors.Is(err, auth.ErrNotFound) || c.Identity != 2 {
		t.Errorf("identity: %v, %d events removed", err, c.Identity)
	}
	if c.Objects != 2 || slices.ContainsFunc(c.Residuals, func(r string) bool { return strings.Contains(r, "storage objects") }) {
		t.Errorf("completed objects %d, residuals %v", c.Objects, c.Residuals)
	}
	if c.Messaging != 2 || c.AgentSessions != 1 || c.Documents != 5 || !slices.Contains(c.Residuals, "unmapped collections: audit, posts, venues") {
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

// fakeBlobs is a store of key -> content type.
type fakeBlobs struct {
	mu   sync.Mutex
	objs map[string]string
}

func (b *fakeBlobs) Put(_ context.Context, key string, _ io.Reader, _ int64, ctype string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.objs[key] = ctype
	return nil
}

func (b *fakeBlobs) Head(_ context.Context, key string) (int64, string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ct, ok := b.objs[key]
	if !ok {
		return 0, "", storage.ErrNotFound
	}
	return 1, ct, nil
}

func (b *fakeBlobs) SignGet(context.Context, string, time.Duration) (string, error) { return "", nil }

func (b *fakeBlobs) Delete(_ context.Context, key string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.objs, key)
	return nil
}
