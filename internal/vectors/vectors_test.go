package vectors

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/modelgw"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

var scope = subject.Scope{Project: "demo", Env: "dev", Database: "default"}

func TestSpec(t *testing.T) {
	s := Spec{Collection: "events", Fields: []string{"title", "venue.name", "tags"}, Model: "embeddings", Dimensions: 64}
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	doc := map[string]any{"title": " Jazz night ", "venue": map[string]any{"name": "Blue Lantern"},
		"tags": []any{"music", 3.5, map[string]any{"x": 1}}, "owner": "alice"}
	if got := s.Text(doc); got != "Jazz night\nBlue Lantern\nmusic, 3.5" {
		t.Errorf("text %q", got)
	}
	if got := s.Text(map[string]any{"venue": "not a map"}); got != "" {
		t.Errorf("text of nothing %q", got)
	}
	other := s
	other.Model = "embeddings-v2"
	if s.ID() == other.ID() || s.Table() == other.Table() {
		t.Error("a new model must be a new generation")
	}
	for _, bad := range []Spec{
		{Collection: "a/b", Fields: []string{"t"}, Model: "m", Dimensions: 1},
		{Collection: "e", Model: "m", Dimensions: 1},
		{Collection: "e", Fields: []string{"t;drop"}, Model: "m", Dimensions: 1},
		{Collection: "e", Fields: []string{"t"}, Dimensions: 1},
		{Collection: "e", Fields: []string{"t"}, Model: "m"},
	} {
		if bad.Validate() == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
	if Literal([]float32{1, -0.5, 0.25}) != "[1,-0.5,0.25]" {
		t.Error(Literal([]float32{1, -0.5, 0.25}))
	}
}

// gateway is the real model gateway with the hash provider, behind HTTP,
// counting the texts it embeds.
func gateway(t *testing.T, dims int) (*GatewayEmbedder, *atomic.Int32) {
	g := &modelgw.Gateway{
		Models:    map[string]v1alpha1.ModelSpec{"embeddings": {Provider: "hash", Model: "hash-1", Dimensions: dims}},
		Providers: map[string]modelgw.Provider{"hash": modelgw.Hash{}}, Budget: &modelgw.MemoryBudget{},
		Auth: caller.Authenticator{TrustPayloadHeader: true},
	}
	var texts atomic.Int32
	h := g.Handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct{ Input []string }
		_ = json.Unmarshal(raw, &body)
		texts.Add(int32(len(body.Input))) //nolint:gosec // small
		r.Body = io.NopCloser(bytes.NewReader(raw))
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	claims, _ := json.Marshal(caller.Claims{Sub: "system:serviceaccount:fb-demo-dev:flyerbase-data", Kind: "workload"})
	return &GatewayEmbedder{URL: srv.URL, Model: "embeddings", Auth: func(r *http.Request) error {
		r.Header.Set(caller.PayloadHeader, base64.RawURLEncoding.EncodeToString(claims))
		return nil
	}}, &texts
}

type env struct {
	log   *commitlog.Log
	store *Store
	emb   *GatewayEmbedder
	texts *atomic.Int32
	t     *testing.T
}

func setup(t *testing.T) *env {
	pool := testenv.Postgres(t)
	_, js := testenv.NATS(t)
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	emb, texts := gateway(t, 64)
	return &env{log: l, store: &Store{Pool: pool}, emb: emb, texts: texts, t: t}
}

// run starts an indexer and returns a function that waits until it has
// applied seq.
func (e *env) run(spec Spec) func(seq uint64) {
	var mu sync.Mutex
	var applied uint64
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	ix := &Indexer{JS: e.log.JS, Scope: scope, Store: e.store, Spec: spec, Embed: e.emb,
		OnApplied: func(seq uint64, _ int) { mu.Lock(); applied = max(applied, seq); mu.Unlock() }}
	go func() { done <- ix.Run(ctx) }()
	e.t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			e.t.Error(err)
		}
	})
	return func(seq uint64) {
		e.t.Helper()
		for range 200 {
			mu.Lock()
			a := applied
			mu.Unlock()
			if a >= seq {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		e.t.Fatalf("indexer did not reach %d", seq)
	}
}

func (e *env) write(typ, path string, expect uint64, data map[string]any) uint64 {
	e.t.Helper()
	ev, _ := event.New(typ, "documents/"+path, event.Origin{Source: "//test", AuthType: event.AuthUser, AuthID: "alice"},
		event.DocumentData{New: data})
	seq, err := e.log.Append(context.Background(), path, expect, ev)
	if err != nil {
		e.t.Fatal(err)
	}
	return seq
}

func (e *env) nearest(spec Spec, q string) []Hit {
	e.t.Helper()
	// Straight to the hash provider, so queries are not counted as indexing.
	res, err := modelgw.Hash{}.Embed(context.Background(), v1alpha1.ModelSpec{Dimensions: spec.Dimensions},
		modelgw.EmbedRequest{Input: []string{q}})
	if err != nil {
		e.t.Fatal(err)
	}
	hits, err := e.store.Nearest(context.Background(), spec, res.Vectors[0], 10)
	if err != nil {
		e.t.Fatal(err)
	}
	return hits
}

func paths(h []Hit) []string {
	out := make([]string, len(h))
	for i := range h {
		out[i] = h[i].Path
	}
	return out
}

func TestIndexer(t *testing.T) {
	e := setup(t)
	spec := Spec{Collection: "events", Fields: []string{"title", "venue"}, Model: "embeddings", Dimensions: 64}
	e.write(event.DocumentCreated, "events/jazz", 0, map[string]any{"title": "Jazz night", "venue": "Blue Lantern"})
	e.write(event.DocumentCreated, "events/poetry", 0, map[string]any{"title": "Poetry slam", "venue": "Library"})
	e.write(event.DocumentCreated, "events/empty", 0, map[string]any{"owner": "alice"})
	e.write(event.DocumentCreated, "venues/jazz", 0, map[string]any{"title": "Jazz night"})
	last := e.write(event.DocumentCreated, "events/market", 0, map[string]any{"title": "Farmers market", "venue": "Town square"})
	wait := e.run(spec)
	wait(last)

	if got := paths(e.nearest(spec, "jazz at the blue lantern")); len(got) != 3 || got[0] != "events/jazz" {
		t.Fatalf("nearest %v: want 3 events docs, events/jazz first", got)
	}
	if n := e.texts.Load(); n != 3 {
		t.Errorf("embedded %d texts, want 3", n)
	}

	// An update that leaves the embedded fields alone is not re-embedded;
	// one that changes them is.
	seq := e.write(event.DocumentUpdated, "events/jazz", 1, map[string]any{"title": "Jazz night", "venue": "Blue Lantern", "status": "ok"})
	wait(seq)
	if n := e.texts.Load(); n != 3 {
		t.Errorf("unchanged text re-embedded: %d", n)
	}
	seq = e.write(event.DocumentUpdated, "events/poetry", 2, map[string]any{"title": "Jazz brunch", "venue": "Blue Lantern"})
	wait(seq)
	if got := paths(e.nearest(spec, "jazz brunch")); got[0] != "events/poetry" {
		t.Errorf("after update: %v", got)
	}

	// A delete leaves a tombstone that search skips, and so does an
	// erasure (ADR-0014).
	seq = e.write(event.DocumentDeleted, "events/jazz", seq-1, nil)
	wait(seq)
	gone := e.write(event.DocumentCreated, "events/gone", 0, map[string]any{"title": "Jazz night"})
	wait(gone)
	seq = e.write(event.DocumentErased, "events/gone", gone, nil)
	wait(seq)
	for _, p := range paths(e.nearest(spec, "jazz night")) {
		if p == "events/jazz" || p == "events/gone" {
			t.Errorf("%s still found", p)
		}
	}
	applied, _ := e.store.Applied(context.Background(), spec)
	if applied < seq {
		t.Errorf("applied %d, want %d", applied, seq)
	}

	// A changed spec is a new generation, built from the start of the log
	// beside the old one, which is untouched.
	v2 := Spec{Collection: "events", Fields: []string{"title"}, Model: "embeddings", Dimensions: 64}
	e.run(v2)(seq)
	if got := paths(e.nearest(v2, "farmers market")); len(got) != 2 || got[0] != "events/market" {
		t.Errorf("v2: %v", got)
	}
	if got := e.nearest(spec, "farmers market"); len(got) != 2 {
		t.Errorf("v1 changed: %v", got)
	}
}

func TestReplayIsHarmless(t *testing.T) {
	e := setup(t)
	spec := Spec{Collection: "events", Fields: []string{"title"}, Model: "embeddings", Dimensions: 64}
	if err := e.store.Migrate(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	embed := func(texts []string) ([][]float32, error) { return e.emb.Embed(context.Background(), texts) }
	ctx := context.Background()
	if _, err := e.store.apply(ctx, spec, []row{{path: "events/a", seq: 5, text: "new title"}}, 5, embed); err != nil {
		t.Fatal(err)
	}
	// An older event for the same path, redelivered, changes nothing.
	if _, err := e.store.apply(ctx, spec, []row{{path: "events/a", seq: 3, text: "old title"}}, 3, embed); err != nil {
		t.Fatal(err)
	}
	if got := e.nearest(spec, "new title"); len(got) != 1 || got[0].Distance > 1e-4 {
		t.Errorf("replay overwrote the newer row: %+v", got)
	}
	if _, err := e.store.apply(ctx, spec, []row{{path: "events/a", seq: 4}}, 4, embed); err != nil {
		t.Fatal(err)
	}
	if got := e.nearest(spec, "new title"); len(got) != 1 {
		t.Errorf("an older delete removed the newer row: %+v", got)
	}
	if _, err := e.store.Nearest(ctx, spec, []float32{1}, 1); err == nil {
		t.Error("a query vector of the wrong length was accepted")
	}
}

func TestLoadSpecs(t *testing.T) {
	specs, err := LoadSpecs(strings.NewReader(`[
		{"collection": "events", "fields": ["title"], "model": "embeddings", "dimensions": 768},
		{"collection": "events", "fields": ["title", "venue"], "model": "embeddings", "dimensions": 768}]`))
	if err != nil || len(specs) != 2 {
		t.Fatalf("%v %v", specs, err)
	}
	for _, bad := range []string{
		`{"collection": "events"}`,
		`[{"collection": "events", "fields": ["title"], "model": "m", "dimensions": 8, "extra": 1}]`,
		`[{"collection": "events", "fields": [], "model": "m", "dimensions": 8}]`,
		`[{"collection": "e", "fields": ["t"], "model": "m", "dimensions": 8}, {"collection": "e", "fields": ["t"], "model": "m", "dimensions": 8}]`,
	} {
		if _, err := LoadSpecs(strings.NewReader(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

// TestShardedIndexers indexes a four-shard database with one indexer per
// shard into one generation (ADR-0013): every shard's documents are
// found, each indexer reads only its shard, and the single-stream applied
// sequence is left alone.
func TestShardedIndexers(t *testing.T) {
	pool := testenv.Postgres(t)
	_, js := testenv.NATS(t)
	ctx := context.Background()
	const n = 4
	sh, err := commitlog.NewSharded(js, scope, n, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := sh.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	emb, texts := gateway(t, 64)
	store := &Store{Pool: pool}
	spec := Spec{Collection: "events", Fields: []string{"title"}, Model: "embeddings", Dimensions: 64}
	titles := []string{"Jazz night", "Poetry slam", "Farmers market", "Chess club", "Film screening", "Book swap", "Salsa class", "Open mic"}
	heads := map[int]uint64{}
	for i, title := range titles {
		p := fmt.Sprintf("events/e%d", i)
		ev, _ := event.New(event.DocumentCreated, "documents/"+p, event.Origin{Source: "//test", AuthType: event.AuthUser, AuthID: "alice"},
			event.DocumentData{New: map[string]any{"title": title}})
		v, err := sh.Append(ctx, p, 0, ev)
		if err != nil {
			t.Fatal(err)
		}
		heads[v.Shard] = max(heads[v.Shard], v.Seq)
	}
	if len(heads) < 2 {
		t.Fatalf("%d events landed in %d shard(s)", len(titles), len(heads))
	}
	var mu sync.Mutex
	applied := map[int]uint64{}
	shards, _ := scope.Shards(n)
	for _, s := range shards {
		ictx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		ix := &Indexer{JS: js, Scope: scope, Shard: s, Store: store, Spec: spec, Embed: emb,
			OnApplied: func(seq uint64, _ int) { mu.Lock(); applied[s.K] = max(applied[s.K], seq); mu.Unlock() }}
		go func() { done <- ix.Run(ictx) }()
		t.Cleanup(func() {
			cancel()
			if err := <-done; err != nil {
				t.Error(err)
			}
		})
	}
	deadline := time.Now().Add(10 * time.Second)
	for k, seq := range heads {
		for {
			mu.Lock()
			a := applied[k]
			mu.Unlock()
			if a >= seq {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("shard %d indexer at %d, want %d", k, a, seq)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	if got := texts.Load(); got != int32(len(titles)) {
		t.Errorf("embedded %d texts, want %d (each once)", got, len(titles))
	}
	e := &env{store: store, t: t}
	if got := paths(e.nearest(spec, "jazz night")); len(got) != len(titles) || got[0] != "events/e0" {
		t.Errorf("nearest: %v, want all %d events with events/e0 first", got, len(titles))
	}
	if a, _ := store.Applied(ctx, spec); a != 0 {
		t.Errorf("generation applied = %d, want 0 for a sharded database", a)
	}
}
