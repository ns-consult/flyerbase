package dataapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/openapi/openapitest"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/ruledata"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

const testShards = 4

// setupSharded is setup for a database with four shards: one
// materializer per shard into one generation (ADR-0013).
func setupSharded(t *testing.T) fixture {
	t.Helper()
	pool := testenv.Postgres(t)
	_, js := testenv.NATS(t)
	ctx, cancel := context.WithCancel(context.Background())
	sh, err := commitlog.NewSharded(js, scope, testShards, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := sh.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	st := &projection.Store{Pool: pool}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	shards, _ := scope.Shards(testShards)
	done := make(chan struct{}, testShards)
	for _, s := range shards {
		go func() {
			_ = (&projection.Materializer{JS: js, Scope: scope, Store: st, Gen: 1, Shard: s}).Run(ctx)
			done <- struct{}{}
		}()
	}
	t.Cleanup(func() {
		cancel()
		for range testShards {
			<-done
		}
	})
	rs, err := rules.LoadDir("../rules/testdata/ruleset")
	if err != nil {
		t.Fatal(err)
	}
	eng := rules.New(rs)
	eng.Loader = ruledata.Loader{Shards: sh, Collections: map[string]string{"Post": "posts"}}
	api := &API{Shards: sh, Store: st, Rules: eng, Types: types, Source: "//flyerbase/projects/acme/envs/dev/databases/default", TrustPayloadHeader: true}
	srv := httptest.NewServer(openapitest.DataAPI(t, api.Handler()))
	t.Cleanup(srv.Close)
	return fixture{srv: srv, api: api}
}

func (f fixture) postJSON(t *testing.T, who, path string, body any) (int, map[string]any) {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, f.srv.URL+path, bytes.NewReader(b))
	req.Header.Set(PayloadHeader, token(Claims{Sub: who}))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

// otherShardPost is a post id in a different shard from posts/a.
func otherShardPost(t *testing.T) string {
	t.Helper()
	ka, _ := subject.ShardOf("posts/a", testShards)
	for i := range 100 {
		p := fmt.Sprintf("posts/b%d", i)
		if k, _ := subject.ShardOf(p, testShards); k != ka {
			return p
		}
	}
	t.Fatal("no other shard")
	return ""
}

// TestShardedDataAPI serves a four-shard database over HTTP: documents
// in different shards are written, read with minVersion and updated with
// If-Match through one-number versions that carry their shard; a batch
// within one document's tree commits; batches and transactions across
// shards are bad requests; queries see every shard.
func TestShardedDataAPI(t *testing.T) {
	f := setupSharded(t)
	ver := func(out map[string]any) uint64 { return uint64(out["version"].(float64)) }
	b := otherShardPost(t)

	st, out := f.do(t, call{who: "alice", method: "POST", path: "posts/a", body: post("alice", "public", true)})
	if st != 201 {
		t.Fatalf("create a: %d %v", st, out)
	}
	va := ver(out)
	st, out = f.do(t, call{who: "alice", method: "POST", path: b, body: post("alice", "public", true)})
	if st != 201 {
		t.Fatalf("create b: %d %v", st, out)
	}
	vb := ver(out)
	ka, _ := subject.ShardOf("posts/a", testShards)
	kb, _ := subject.ShardOf(b, testShards)
	if got := commitlog.DecodeVersion(va, testShards); got != (commitlog.Version{Shard: ka, Seq: 1}) {
		t.Errorf("version of posts/a decodes as %v, want shard %d seq 1", got, ka)
	}
	if got := commitlog.DecodeVersion(vb, testShards); got != (commitlog.Version{Shard: kb, Seq: 1}) {
		t.Errorf("version of %s decodes as %v, want shard %d seq 1", b, got, kb)
	}

	// Read your writes on each shard, and the read's version is the write's.
	for p, v := range map[string]uint64{"posts/a": va, b: vb} {
		st, out = f.do(t, call{who: "alice", method: "GET", path: fmt.Sprintf("%s?minVersion=%d", p, v)})
		if st != 200 || ver(out) != v {
			t.Errorf("GET %s: %d %v, want version %d", p, st, out, v)
		}
	}

	// If-Match with the current version updates; with b's version (another
	// shard) it conflicts.
	st, out = f.do(t, call{who: "alice", method: "PATCH", path: "posts/a?updateMask=title", ifMatch: fmt.Sprintf("%q", fmt.Sprint(vb)), body: map[string]any{"title": "x"}})
	if st != 409 {
		t.Errorf("If-Match of another shard's version: %d %v, want 409", st, out)
	}
	st, out = f.do(t, call{who: "alice", method: "PATCH", path: "posts/a?updateMask=title", ifMatch: fmt.Sprintf("%q", fmt.Sprint(va)), body: map[string]any{"title": "x"}})
	if st != 200 || ver(out) <= va {
		t.Fatalf("If-Match update: %d %v", st, out)
	}
	va2 := ver(out)

	// A batch in one document's tree commits; across shards it is refused.
	comment := map[string]any{"op": "create", "path": "posts/a/comments/c1", "data": post("alice", "public", true)}
	st, out = f.postJSON(t, "alice", "/v1/batch", map[string]any{"writes": []any{
		map[string]any{"op": "update", "path": "posts/a", "data": map[string]any{"title": "y"}, "ifVersion": va2},
		comment,
	}})
	if st != 200 {
		t.Fatalf("same-shard batch: %d %v", st, out)
	}
	c1 := commitlog.DecodeVersion(ver(out["writes"].([]any)[1].(map[string]any)), testShards)
	st, out = f.postJSON(t, "alice", "/v1/batch", map[string]any{"writes": []any{
		map[string]any{"op": "update", "path": "posts/a", "data": map[string]any{"title": "z"}},
		map[string]any{"op": "update", "path": b, "data": map[string]any{"title": "z"}},
	}})
	if st != 400 {
		t.Errorf("cross-shard batch: %d %v, want 400", st, out)
	}
	st, out = f.postJSON(t, "alice", "/v1/transactions/commit", map[string]any{
		"reads":  []any{map[string]any{"path": b, "version": vb}},
		"writes": []any{map[string]any{"op": "update", "path": "posts/a", "data": map[string]any{"title": "z"}}},
	})
	if st != 400 {
		t.Errorf("transaction reading another shard: %d %v, want 400", st, out)
	}
	// A read version that names another shard can never match, even with
	// the document's own sequence.
	wrong := commitlog.Version{Shard: kb, Seq: c1.Seq}.Encode(testShards)
	st, out = f.postJSON(t, "alice", "/v1/transactions/commit", map[string]any{
		"reads":  []any{map[string]any{"path": "posts/a/comments/c1", "version": wrong}},
		"writes": []any{map[string]any{"op": "update", "path": "posts/a", "data": map[string]any{"title": "z"}}},
	})
	if st != 409 {
		t.Errorf("read at another shard's version: %d %v, want 409", st, out)
	}

	// Queries read every shard's documents.
	st, out = f.postJSON(t, "alice", "/v1/query", map[string]any{"collection": "posts", "minVersion": vb, "limit": 10, "where": []any{map[string]any{"field": "owner", "op": "==", "value": "alice"}}})
	if st != 200 {
		t.Fatalf("query: %d %v", st, out)
	}
	if docs := out["documents"].([]any); len(docs) != 2 {
		t.Errorf("query returned %d posts, want 2: %v", len(docs), docs)
	}
}
