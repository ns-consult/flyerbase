package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/archive"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/realtime"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/storage"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// lossEnv is an environment's data services, which can be stopped and
// started again, in one process.
type lossEnv struct {
	t      *testing.T
	js     jetstream.JetStream
	scope  subject.Scope
	shards int
	st     *projection.Store
	s3     *storage.S3
	srv    *httptest.Server
	stop   func()
}

func (e *lossEnv) streams() []subject.Shard {
	if e.shards == 1 {
		return []subject.Shard{{Scope: e.scope, N: 1}}
	}
	all, err := e.scope.Shards(e.shards)
	if err != nil {
		e.t.Fatal(err)
	}
	return all
}

func (e *lossEnv) start(archiving bool) {
	t := e.t
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	api := &dataapi.API{Store: e.st, Types: map[string]string{"posts": "Post"}, Source: "//flyerbase/test",
		TrustPayloadHeader: true, AllowUnindexed: true}
	l := &commitlog.Log{JS: e.js, Scope: e.scope}
	api.Log = l
	if e.shards > 1 {
		sh, err := commitlog.NewSharded(e.js, e.scope, e.shards, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := sh.Ensure(ctx, 1); err != nil {
			t.Fatal(err)
		}
		api.Shards = sh
	} else if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir("../../internal/rules/testdata/ruleset")
	if err != nil {
		t.Fatal(err)
	}
	api.Rules = rules.New(rs)
	var done []chan struct{}
	run := func(f func()) {
		c := make(chan struct{})
		done = append(done, c)
		go func() { defer close(c); f() }()
	}
	run(func() {
		if err := (&projection.Supervisor{JS: e.js, Scope: e.scope, Store: e.st, Shards: e.shards, Poll: 50 * time.Millisecond,
			Archive: e.s3, ArchivePrefix: "log"}).Run(ctx); err != nil {
			t.Error(err)
		}
	})
	if archiving {
		for _, sh := range e.streams() {
			run(func() {
				if err := (&archive.Archiver{JS: e.js, Scope: e.scope, Shard: sh, Store: e.s3, Prefix: "log", MaxAge: 100 * time.Millisecond}).Run(ctx); err != nil {
					t.Error(err)
				}
			})
		}
	}
	gw := &realtime.Gateway{API: api, JS: e.js, Scope: e.scope, Heartbeat: time.Hour}
	mux := http.NewServeMux()
	mux.Handle("/v1/listen", gw.Handler())
	mux.Handle("/", api.Handler())
	e.srv = httptest.NewServer(mux)
	e.stop = func() {
		e.srv.CloseClientConnections()
		e.srv.Close()
		gw.Close()
		cancel()
		for _, c := range done {
			<-c
		}
		e.stop = func() {}
	}
	t.Cleanup(func() { e.stop() })
}

var alicePayload = base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"alice"}`))

func (e *lossEnv) call(method, path, ifMatch string, body any) (int, map[string]any) {
	e.t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(method, e.srv.URL+path, bytes.NewReader(b))
	req.Header.Set(dataapi.PayloadHeader, alicePayload)
	if ifMatch != "" {
		req.Header.Set("If-Match", ifMatch)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

// listen returns a listener's first event: its id, kind and paths.
func (e *lossEnv) listen(lastID string) (id, kind string, paths map[string]bool) {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	q := url.Values{"query": {`{"collection":"posts","limit":50}`}}.Encode()
	req, _ := http.NewRequestWithContext(ctx, "GET", e.srv.URL+"/v1/listen?"+q, nil)
	req.Header.Set(dataapi.PayloadHeader, alicePayload)
	if lastID != "" {
		req.Header.Set("Last-Event-ID", lastID)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	paths = map[string]bool{}
	sc := bufio.NewScanner(res.Body)
	for sc.Scan() && sc.Text() != "" {
		k, v, _ := strings.Cut(sc.Text(), ": ")
		switch k {
		case "id":
			id = v
		case "event":
			kind = v
		case "data":
			var d struct {
				Documents []struct{ Path string }
			}
			_ = json.Unmarshal([]byte(v), &d)
			for _, doc := range d.Documents {
				paths[doc.Path] = true
			}
		}
	}
	return id, kind, paths
}

// TestLogRestore loses every commit log stream of an environment and follows
// the runbook (docs/operations.md, "All NATS volumes lost").
func TestLogRestore(t *testing.T) {
	for _, shards := range []int{1, 4} {
		t.Run(fmt.Sprintf("%d shards", shards), func(t *testing.T) { lossAndRestore(t, shards) })
	}
}

func lossAndRestore(t *testing.T, shards int) {
	endpoint, key, secret := testenv.S3(t)
	pool := testenv.Postgres(t)
	nc, js := testenv.NATS(t)
	ctx := context.Background()
	bucket := fmt.Sprintf("fb-restore-%d", time.Now().UnixNano())
	e := &lossEnv{t: t, js: js, scope: subject.Scope{Project: "acme", Env: "prod", Database: "default"}, shards: shards,
		st: &projection.Store{Pool: pool},
		s3: storage.NewS3(storage.S3Config{Endpoint: endpoint, Bucket: bucket, AccessKey: key, SecretKey: secret})}
	if err := e.s3.EnsureBucket(ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	post := func(title string) map[string]any {
		return map[string]any{"owner": "alice", "visibility": "public", "published": true, "readers": []any{}, "title": title}
	}
	version := func(out map[string]any) string {
		v, _ := out["version"].(float64)
		return strconv.FormatFloat(v, 'f', -1, 64)
	}

	e.start(true)
	versions := map[string]string{}
	for i := range 20 {
		p := fmt.Sprintf("posts/p%d", i)
		code, out := e.call("POST", "/v1/documents/"+p, "", post("one"))
		if code >= 300 {
			t.Fatalf("create %s: %d %v", p, code, out)
		}
		if i%3 == 0 {
			if code, out = e.call("PATCH", "/v1/documents/"+p+"?updateMask=title", "", map[string]any{"title": "two"}); code >= 300 {
				t.Fatalf("update %s: %d %v", p, code, out)
			}
		}
		versions[p] = version(out)
	}
	heads := map[string]uint64{}
	for _, sh := range e.streams() {
		s, err := js.Stream(ctx, sh.Stream())
		if err != nil {
			t.Fatal(err)
		}
		heads[sh.Stream()] = s.CachedInfo().State.LastSeq
	}
	for name, head := range heads {
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			segs, err := archive.Segments(ctx, e.s3, "log", name)
			if err == nil && archive.HighWater(segs) >= head {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s wasn't archived to %d: %v, %v", name, head, segs, err)
			}
		}
	}
	e.stop()
	// Written after the last copy: gone with the log, but Postgres has it.
	e.start(false)
	code, out := e.call("POST", "/v1/documents/posts/lost", "", post("lost"))
	if code >= 300 {
		t.Fatalf("create posts/lost: %d %v", code, out)
	}
	lost := out["version"].(float64)
	if code, _ := e.call("GET", "/v1/documents/posts/lost?minVersion="+version(out), "", nil); code != 200 {
		t.Fatalf("posts/lost: %d", code)
	}
	resume, kind, paths := e.listen("")
	if kind != "snapshot" || !paths["posts/lost"] {
		t.Fatalf("listener before the loss: %s %v", kind, paths)
	}
	e.stop()
	for name := range heads {
		if err := js.DeleteStream(ctx, name); err != nil {
			t.Fatal(err)
		}
	}

	t.Setenv("S3_ACCESS_KEY_ID", key)
	t.Setenv("S3_SECRET_ACCESS_KEY", secret)
	n := strconv.Itoa(shards)
	args := []string{"restore", "-nats", nc.ConnectedUrl(), "-project", "acme", "-env", "prod", "-shards", n, "-replicas", "1",
		"-s3-endpoint", endpoint, "-s3-bucket", bucket, "-margin", "5000"}
	var stdout bytes.Buffer
	if err := logCmd(append(args, "-dry-run"), &stdout); err != nil || strings.Count(stdout.String(), "would write") != shards {
		t.Fatalf("dry run: %v\n%s", err, stdout.String())
	}
	stdout.Reset()
	if err := logCmd(args, &stdout); err != nil || strings.Count(stdout.String(), ": wrote") != shards {
		t.Fatalf("restore: %v\n%s", err, stdout.String())
	}
	if err := logCmd(args, &stdout); err == nil || !strings.Contains(err.Error(), "-replace") {
		t.Errorf("restoring a restored log: %v", err)
	}

	e.start(true)
	var schema string
	if err := pool.QueryRow(ctx, "SELECT current_schema()").Scan(&schema); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	uq := u.Query()
	uq.Set("search_path", schema)
	u.RawQuery = uq.Encode()
	if err := projectionCmd([]string{"-nats", nc.ConnectedUrl(), "-pg", u.String(), "-project", "acme", "-env", "prod", "-shards", n,
		"-timeout", "30s", "rebuild", "-force"}); err != nil {
		t.Fatalf("rebuild: %v", err)
	}

	// Before anything new is written, the newest state can be read.
	for p, v := range versions {
		if code, out := e.call("GET", "/v1/documents/"+p+"?consistency=strong", "", nil); code != 200 || version(out) != v {
			t.Errorf("%s: %d at version %s, want %s", p, code, version(out), v)
		}
	}
	if code, out := e.call("GET", "/v1/documents/posts/lost?consistency=strong", "", nil); code != 404 {
		t.Errorf("the lost document: %d %v", code, out)
	}
	if code, out := e.call("POST", "/v1/documents/posts/p1", "", post("again")); code != 409 {
		t.Errorf("a create over a restored document: %d %v", code, out)
	}
	if code, out := e.call("PATCH", "/v1/documents/posts/p2?updateMask=title", versions["posts/p1"], map[string]any{"title": "x"}); code != 412 && code != 409 {
		t.Errorf("If-Match on another version: %d %v", code, out)
	}
	code, out = e.call("PATCH", "/v1/documents/posts/p2?updateMask=title", versions["posts/p2"], map[string]any{"title": "x"})
	if code != 200 {
		t.Fatalf("If-Match on the restored version: %d %v", code, out)
	}
	if v := out["version"].(float64); v <= lost {
		t.Errorf("the first new version is %v, not after the lost %v", v, lost)
	}
	if code, out := e.call("GET", "/v1/documents/posts/p2?minVersion="+version(out), "", nil); code != 200 {
		t.Errorf("reading the update: %d %v", code, out)
	}
	// A listener that saw the lost write starts over from what is there.
	if _, kind, paths := e.listen(resume); kind != "snapshot" || paths["posts/lost"] || len(paths) != len(versions) {
		t.Errorf("listener after the restore: %s %v", kind, paths)
	}
}
