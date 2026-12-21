package flyertriage

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/modelgw"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/vectors"
)

// searchStack adds semantic search to the demo Data API: a vector index of
// events (title and venue) built by the indexer from the log, embedded by
// the real model gateway with the hash provider.
func searchStack(t *testing.T) (stack, func(seq uint64)) {
	s := dataStack(t)
	gw := &modelgw.Gateway{
		Models:    map[string]v1alpha1.ModelSpec{"embeddings": {Provider: "hash", Model: "hash-1", Dimensions: 64}},
		Providers: map[string]modelgw.Provider{"hash": modelgw.Hash{}}, Budget: &modelgw.MemoryBudget{},
		Auth: caller.Authenticator{TrustPayloadHeader: true},
	}
	gsrv := httptest.NewServer(gw.Handler())
	t.Cleanup(gsrv.Close)
	claims, _ := json.Marshal(caller.Claims{Sub: "flyerbase-vectors", Kind: "workload"})
	emb := &vectors.GatewayEmbedder{URL: gsrv.URL, Model: "embeddings", Auth: func(r *http.Request) error {
		r.Header.Set(caller.PayloadHeader, base64.RawURLEncoding.EncodeToString(claims))
		return nil
	}}
	spec := vectors.Spec{Collection: "events", Fields: []string{"title", "venue"}, Model: "embeddings", Dimensions: 64}
	vs := &vectors.Store{Pool: s.api.Store.Pool}
	s.api.Vectors = &dataapi.Search{Store: vs, Specs: map[string]vectors.Spec{"events": spec}, Embed: emb}

	applied := make(chan uint64, 100)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	ix := &vectors.Indexer{JS: s.log.JS, Scope: subject.Scope{Project: "demo", Env: "dev", Database: "default"},
		Store: vs, Spec: spec, Embed: emb, OnApplied: func(seq uint64, _ int) { applied <- seq }}
	go func() { done <- ix.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	var high uint64
	wait := func(seq uint64) {
		t.Helper()
		deadline := time.After(10 * time.Second)
		for high < seq {
			select {
			case high = <-applied:
			case <-deadline:
				t.Fatalf("indexer did not reach %d", seq)
			}
		}
	}
	return s, wait
}

func (s stack) search(t *testing.T, claims caller.Claims, body map[string]any) (int, dataapi.SearchResult) {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, s.srv.URL+"/v1/search", bytes.NewReader(b))
	cb, _ := json.Marshal(claims)
	req.Header.Set(caller.PayloadHeader, base64.RawURLEncoding.EncodeToString(cb))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var out dataapi.SearchResult
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func paths(r dataapi.SearchResult) []string {
	out := []string{}
	for _, d := range r.Documents {
		out = append(out, d.Path)
	}
	return out
}

// Retrieval is authorized like any read: search returns only documents the
// caller may list, and an agent acting for alice recalls only alice's.
func TestSearchFollowsTheRules(t *testing.T) {
	s, wait := searchStack(t)
	alice := caller.Claims{Sub: "alice"}
	bob := caller.Claims{Sub: "bob"}
	var last uint64
	for _, d := range []struct {
		who  caller.Claims
		path string
		doc  map[string]any
	}{
		{alice, "events/a-jazz", map[string]any{"owner": "alice", "status": "pending", "title": "Jazz night", "venue": "Blue Lantern"}},
		{alice, "events/a-poetry", map[string]any{"owner": "alice", "status": "pending", "title": "Poetry slam", "venue": "Library"}},
		{bob, "events/b-jazz", map[string]any{"owner": "bob", "status": "pending", "title": "Jazz night", "venue": "Blue Lantern"}},
	} {
		st, out := s.do(t, d.who, "POST", d.path, d.doc, nil)
		if st != 201 {
			t.Fatalf("create %s: %d %v", d.path, st, out)
		}
		last = max(last, uint64(out["version"].(float64)))
	}
	wait(last)

	q := map[string]any{"collection": "events", "text": "jazz at the blue lantern", "minVersion": last}
	st, res := s.search(t, alice, q)
	if st != 200 || len(res.Documents) != 2 || res.Documents[0].Path != "events/a-jazz" || res.Model != "embeddings" {
		t.Fatalf("alice: %d %v", st, paths(res))
	}
	if res.Documents[0].Distance > res.Documents[1].Distance || res.Documents[0].Data["title"] != "Jazz night" {
		t.Errorf("alice's results: %+v", res.Documents)
	}
	if _, res := s.search(t, bob, q); len(res.Documents) != 1 || res.Documents[0].Path != "events/b-jazz" {
		t.Errorf("bob: %v", paths(res))
	}
	// The checker reads every event.
	chk := caller.Claims{Sub: "flyer-checker", Kind: "agent", AgentRev: "flyer-checker-1", Scope: "events:read events:check"}
	if _, res := s.search(t, chk, map[string]any{"collection": "events", "text": "jazz", "limit": 2}); len(res.Documents) != 2 {
		t.Errorf("checker, limit 2: %v", paths(res))
	}
	// An agent acting for alice recalls what alice may see, nothing more.
	obo := caller.Claims{Sub: "flyer-extractor", Kind: "agent", AgentRev: "flyer-extractor-1", ActOnBehalf: "alice", Scope: "events:read", Hops: 1}
	if _, res := s.search(t, obo, q); len(res.Documents) != 2 || res.Documents[0].Path != "events/a-jazz" {
		t.Errorf("agent for alice: %v", paths(res))
	}

	for _, c := range []struct {
		body map[string]any
		want int
	}{
		{map[string]any{"collection": "events"}, 400},
		{map[string]any{"collection": "events", "text": "x", "limit": 51}, 400},
		{map[string]any{"collection": "events", "text": "x", "extra": true}, 400},
		{map[string]any{"collection": "approvals", "text": "x"}, 404},
	} {
		if st, _ := s.search(t, alice, c.body); st != c.want {
			t.Errorf("%v: %d, want %d", c.body, st, c.want)
		}
	}
}
