package firestoreapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/firestore"
	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/realtime"
	"github.com/ns-consult/flyerbase/internal/ruledata"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

var scope = subject.Scope{Project: "acme", Env: "dev", Database: "default"}

// unsignedTokens is the emulator's verifier: a JWT's payload, unchecked.
type unsignedTokens struct{}

func (unsignedTokens) Verify(_ context.Context, token string) (json.RawMessage, error) {
	payload := token
	if parts := strings.Split(token, "."); len(parts) == 3 {
		payload = parts[1]
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(payload, "="))
	if err != nil || !json.Valid(raw) {
		return nil, errors.New("not a JWT")
	}
	return raw, nil
}

type stack struct {
	grpcAddr string
	// grpcAddr2 is a second replica of the service, with options.replica2.
	grpcAddr2 string
	http      *httptest.Server
	// http2 is the second replica's REST and WebChannel server.
	http2 *httptest.Server
	calls *calls
	// data is the Data API's URL.
	data string
	// pool is the projection's database.
	pool *pgxpool.Pool
}

// calls records the Data API requests the service makes.
type calls struct {
	mu  sync.Mutex
	log []string
}

func (c *calls) reset() {
	c.mu.Lock()
	c.log = nil
	c.mu.Unlock()
}

func (c *calls) get() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.log)
}

// start runs a Data API and realtime gateway in process, with this
// package's server in front, and points the Firestore Go client at it the
// way the Firebase emulators are reached.
func start(t *testing.T) stack {
	t.Helper()
	return startWith(t, options{verifier: unsignedTokens{}, emulator: true})
}

type options struct {
	verifier        caller.TokenVerifier
	appCheck        caller.AppCheckVerifier
	requireAppCheck bool
	emulator        bool
	// replica2 starts a second replica of the service.
	replica2 bool
	// hold delays the projection until it is closed.
	hold chan struct{}
	// natsTxns shares open transactions between the replicas in NATS.
	natsTxns bool
	// peers tells the replicas each other's addresses, so WebChannel
	// requests reach the replica holding their session.
	peers bool
	// transport carries the service's Data API calls.
	transport http.RoundTripper
	// maxDocuments is the gateway's MaxDocuments.
	maxDocuments int
}

func startWith(t *testing.T, o options) stack {
	t.Helper()
	pool := testenv.Postgres(t)
	_, js := testenv.NATS(t)
	ctx, cancel := context.WithCancel(context.Background())
	l := &commitlog.Log{JS: js, Scope: scope}
	st := &projection.Store{Pool: pool}
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if o.hold != nil {
			select {
			case <-o.hold:
			case <-ctx.Done():
				return
			}
		}
		_ = (&projection.Materializer{JS: js, Scope: scope, Store: st, Gen: 1}).Run(ctx)
	}()
	rs, err := rules.LoadDir("testdata/ruleset")
	if err != nil {
		t.Fatal(err)
	}
	eng := rules.New(rs)
	types := map[string]string{"cities": "Doc", "counters": "Doc", "notes": "Doc"}
	eng.Loader = ruledata.Loader{Log: l, Collections: map[string]string{"Doc": "cities"}}
	api := &dataapi.API{Log: l, Store: st, Rules: eng, Types: types, Source: "//flyerbase/test",
		Verifier: o.verifier, AppCheck: o.appCheck, RequireAppCheck: o.requireAppCheck, AllowUnindexed: true}
	gw := &realtime.Gateway{API: api, JS: js, Scope: scope, Heartbeat: time.Hour, MaxDocuments: o.maxDocuments}
	// The Data API and realtime gateway on their own URLs, as in the env
	// chart. The Data API's requests are recorded.
	cl := &calls{}
	data := api.Handler()
	fb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cl.mu.Lock()
		cl.log = append(cl.log, r.Method+" "+r.URL.Path)
		cl.mu.Unlock()
		data.ServeHTTP(w, r)
	}))
	rt := httptest.NewServer(gw.Handler())

	var txns TxnStore
	if o.natsTxns {
		nt, err := NewNATSTxns(ctx, js, "FIRESTORE_TXNS")
		if err != nil {
			t.Fatal(err)
		}
		txns = nt
	}
	var hc *http.Client
	if o.transport != nil {
		hc = &http.Client{Transport: o.transport}
	}
	hs, hs2 := httptest.NewUnstartedServer(nil), httptest.NewUnstartedServer(nil)
	cfg := func(self string) Config {
		c := Config{Flyerbase: fb.URL, Realtime: rt.URL, Emulator: o.emulator, Txns: txns, HTTP: hc}
		if o.peers {
			c.Self = self
			c.Peers = func(context.Context) ([]string, error) {
				return []string{hs.Listener.Addr().String(), hs2.Listener.Addr().String()}, nil
			}
		}
		return c
	}
	srv := New(cfg(hs.Listener.Addr().String()))
	g := grpc.NewServer(ServerOptions()...)
	srv.Register(g)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = g.Serve(lis) }()
	hs.Config.Handler = srv.HTTPHandler()
	hs.Start()
	addr2 := ""
	g2 := grpc.NewServer(ServerOptions()...)
	var http2 *httptest.Server
	if o.replica2 {
		srv2 := New(cfg(hs2.Listener.Addr().String()))
		srv2.Register(g2)
		hs2.Config.Handler = srv2.HTTPHandler()
		hs2.Start()
		http2 = hs2
		lis2, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		go func() { _ = g2.Serve(lis2) }()
		addr2 = lis2.Addr().String()
	}
	t.Cleanup(func() {
		g.Stop()
		g2.Stop()
		hs.Close()
		if http2 != nil {
			http2.Close()
		} else {
			_ = hs2.Listener.Close()
		}
		rt.CloseClientConnections()
		rt.Close()
		fb.Close()
		gw.Close()
		cancel()
		<-done
	})
	return stack{grpcAddr: lis.Addr().String(), grpcAddr2: addr2, http: hs, http2: http2, calls: cl, data: fb.URL, pool: pool}
}

func client(t *testing.T, s stack) *firestore.Client {
	t.Helper()
	t.Setenv("FIRESTORE_EMULATOR_HOST", s.grpcAddr)
	c, err := firestore.NewClient(context.Background(), "demo-acme")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestGoClient(t *testing.T) {
	s := start(t)
	c := client(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// Types survive a round trip: an integer stays an integer, a whole
	// float stays a float, and timestamps and bytes keep their types.
	when := time.Date(2026, 12, 23, 4, 5, 6, 789000000, time.UTC)
	sf := c.Doc("cities/SF")
	if _, err := sf.Set(ctx, map[string]any{
		"name": "San Francisco", "pop": int64(870000), "area": 121.0,
		"founded": when, "seal": []byte{1, 2, 3}, "tags": []any{"west"},
		"loc": map[string]any{"lat": 37.77},
	}); err != nil {
		t.Fatal(err)
	}
	snap, err := sf.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := snap.Data()["pop"].(int64); !ok || v != 870000 {
		t.Errorf("pop = %#v, want int64 870000", snap.Data()["pop"])
	}
	if v, ok := snap.Data()["area"].(float64); !ok || v != 121 {
		t.Errorf("area = %#v, want float64 121", snap.Data()["area"])
	}
	if v, ok := snap.Data()["founded"].(time.Time); !ok || !v.Equal(when) {
		t.Errorf("founded = %#v, want %v", snap.Data()["founded"], when)
	}
	if v, ok := snap.Data()["seal"].([]byte); !ok || string(v) != "\x01\x02\x03" {
		t.Errorf("seal = %#v", snap.Data()["seal"])
	}
	if snap.UpdateTime.IsZero() || snap.CreateTime.IsZero() {
		t.Errorf("times = %v / %v, want set", snap.CreateTime, snap.UpdateTime)
	}

	// Update with field transforms and a merge.
	if _, err := sf.Update(ctx, []firestore.Update{
		{Path: "pop", Value: firestore.Increment(5)},
		{Path: "tags", Value: firestore.ArrayUnion("coast")},
		{Path: "seen", Value: firestore.ServerTimestamp},
		{Path: "loc.lng", Value: -122.42},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := sf.Set(ctx, map[string]any{"mayor": "Lurie"}, firestore.MergeAll); err != nil {
		t.Fatal(err)
	}
	snap, err = sf.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	d := snap.Data()
	if d["pop"] != int64(870005) || d["mayor"] != "Lurie" || d["name"] != "San Francisco" {
		t.Errorf("after update: %v", d)
	}
	if tags, _ := d["tags"].([]any); len(tags) != 2 {
		t.Errorf("tags = %v, want [west coast]", d["tags"])
	}
	if loc, _ := d["loc"].(map[string]any); loc["lng"] != -122.42 || loc["lat"] != 37.77 {
		t.Errorf("loc = %v", d["loc"])
	}
	if _, ok := d["seen"].(time.Time); !ok {
		t.Errorf("seen = %#v, want a timestamp", d["seen"])
	}

	// Preconditions: Create on an existing document fails.
	if _, err := sf.Create(ctx, map[string]any{"x": 1}); status.Code(err) != codes.AlreadyExists {
		t.Errorf("Create existing: %v, want AlreadyExists", err)
	}
	if _, err := c.Doc("cities/none").Update(ctx, []firestore.Update{{Path: "x", Value: 1}}); status.Code(err) != codes.NotFound {
		t.Errorf("Update missing: %v, want NotFound", err)
	}

	// Queries: filters, order, limit and cursors.
	for id, pop := range map[string]int64{"LA": 3800000, "SD": 1380000, "SJ": 970000} {
		if _, err := c.Doc("cities/"+id).Set(ctx, map[string]any{"name": id, "pop": pop}); err != nil {
			t.Fatal(err)
		}
	}
	names := func(q firestore.Query) []string {
		t.Helper()
		docs, err := q.Documents(ctx).GetAll()
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, d := range docs {
			out = append(out, d.Ref.ID)
		}
		return out
	}
	cities := c.Collection("cities")
	if got := strings.Join(names(cities.Where("pop", ">", 900000).OrderBy("pop", firestore.Desc).Limit(3)), ","); got != "LA,SD,SJ" {
		t.Errorf("query = %s, want LA,SD,SJ", got)
	}
	if got := strings.Join(names(cities.OrderBy("pop", firestore.Asc).StartAfter(970000)), ","); got != "SD,LA" {
		t.Errorf("startAfter = %s, want SD,LA", got)
	}
	agg, err := cities.NewAggregationQuery().WithCount("n").Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := countOf(t, agg["n"]); got != 4 {
		t.Errorf("count = %d, want 4", got)
	}

	// Transactions: concurrent increments all land.
	ctr := c.Doc("counters/c")
	errs := make(chan error, 4)
	for range 4 {
		go func() {
			errs <- c.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
				s, err := tx.Get(ctr)
				var n int64
				if err == nil {
					n, _ = s.Data()["n"].(int64)
				} else if status.Code(err) != codes.NotFound {
					return err
				}
				return tx.Set(ctr, map[string]any{"n": n + 1})
			})
		}()
	}
	for range 4 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	snap, err = ctr.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Data()["n"] != int64(4) {
		t.Errorf("counter = %v, want 4", snap.Data()["n"])
	}

	// Delete.
	if _, err := c.Doc("cities/SJ").Delete(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Doc("cities/SJ").Get(ctx); status.Code(err) != codes.NotFound {
		t.Errorf("get deleted: %v, want NotFound", err)
	}
}

func countOf(t *testing.T, v any) int64 {
	t.Helper()
	switch n := v.(type) {
	case int64:
		return n
	case interface{ GetIntegerValue() int64 }:
		return n.GetIntegerValue()
	}
	t.Fatalf("count is %T", v)
	return 0
}

func TestGoClientListen(t *testing.T) {
	s := start(t)
	c := client(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := c.Doc("notes/a").Set(ctx, map[string]any{"room": "x", "n": 1}); err != nil {
		t.Fatal(err)
	}
	it := c.Collection("notes").Where("room", "==", "x").Snapshots(ctx)
	defer it.Stop()
	next := func() *firestore.QuerySnapshot {
		t.Helper()
		qs, err := it.Next()
		if err != nil {
			t.Fatal(err)
		}
		return qs
	}
	// The first snapshot holds a (or is empty if the projection lags; the
	// write then arrives as a change).
	seen := map[string]bool{}
	want := func(ids ...string) {
		t.Helper()
		for {
			for _, k := range ids {
				if !seen[k] {
					goto more
				}
			}
			return
		more:
			qs := next()
			for _, ch := range qs.Changes {
				seen[ch.Doc.Ref.ID] = ch.Kind != firestore.DocumentRemoved
			}
		}
	}
	want("a")
	if _, err := c.Doc("notes/b").Set(ctx, map[string]any{"room": "x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Doc("notes/other").Set(ctx, map[string]any{"room": "y"}); err != nil {
		t.Fatal(err)
	}
	want("b")
	if seen["other"] {
		t.Error("listener saw a document outside the query")
	}
	if _, err := c.Doc("notes/a").Delete(ctx); err != nil {
		t.Fatal(err)
	}
	for seen["a"] {
		for _, ch := range next().Changes {
			seen[ch.Doc.Ref.ID] = ch.Kind != firestore.DocumentRemoved
		}
	}
}

// The REST mapping, which firebase/firestore/lite uses.
func TestREST(t *testing.T) {
	s := start(t)
	base := s.http.URL + "/v1/projects/demo-acme/databases/(default)/documents"
	do := func(method, url, body string) (int, map[string]any) {
		t.Helper()
		req, _ := http.NewRequest(method, url, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer owner")
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		raw, _ := io.ReadAll(res.Body)
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return res.StatusCode, out
	}
	code, out := do("POST", base+":commit", `{"writes":[{"update":{"name":"projects/demo-acme/databases/(default)/documents/notes/r1","fields":{"n":{"integerValue":"7"},"at":{"timestampValue":"2026-12-23T01:02:03.000004Z"}}}}]}`)
	if code != 200 {
		t.Fatalf("commit: %d %v", code, out)
	}
	code, out = do("GET", base+"/notes/r1", "")
	if code != 200 {
		t.Fatalf("get: %d %v", code, out)
	}
	f, _ := out["fields"].(map[string]any)
	if n, _ := f["n"].(map[string]any); n["integerValue"] != "7" {
		t.Errorf("n = %v", f["n"])
	}
	if at, _ := f["at"].(map[string]any); at["timestampValue"] != "2026-12-23T01:02:03.000004Z" {
		t.Errorf("at = %v", f["at"])
	}
	if code, _ = do("GET", base+"/notes/missing", ""); code != 404 {
		t.Errorf("missing: %d, want 404", code)
	}
	// Without a token there is no admin: the ruleset denies guests writes.
	req, _ := http.NewRequest("POST", base+":commit", strings.NewReader(`{"writes":[{"delete":"projects/demo-acme/databases/(default)/documents/notes/r1"}]}`))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != 403 && res.StatusCode != 401 {
		t.Errorf("%s", b)
		t.Errorf("guest delete: %d, want 401 or 403", res.StatusCode)
	}
}

func TestMapToken(t *testing.T) {
	admin := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"firebase-admin","roles":["admin"]}`))
	for _, c := range []struct {
		auth     string
		emulator bool
		want     string
	}{
		{"Bearer owner", true, admin},
		{"Bearer owner", false, "owner"},
		{"Bearer a.b.c", false, "a.b.c"},
		{"Bearer a.b.c", true, "a.b.c"},
		{"", true, ""},
		{"Basic x", true, ""},
	} {
		if got := mapToken(c.auth, c.emulator); got != c.want {
			t.Errorf("mapToken(%q, %v) = %q, want %q", c.auth, c.emulator, got, c.want)
		}
	}
}

// Writes go to the Data API as one batch with their masks, transforms and
// preconditions, and the types sidecar follows masked fields (#316).
func TestOneCallPerCommit(t *testing.T) {
	s := start(t)
	c := client(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	when := time.Date(2026, 12, 23, 1, 2, 3, 4000, time.UTC)
	doc := c.Doc("notes/one")
	if _, err := doc.Set(ctx, map[string]any{
		"at": when, "n": int64(1), "m": map[string]any{"t": when, "k": "v"}, "f": 2.5,
	}); err != nil {
		t.Fatal(err)
	}
	s.calls.reset()
	wr, err := doc.Update(ctx, []firestore.Update{
		{Path: "at", Value: "now a string"},
		{FieldPath: firestore.FieldPath{"m", "t"}, Value: firestore.Delete},
		{FieldPath: firestore.FieldPath{"a.b", "c d"}, Value: when},
		{Path: "n", Value: firestore.Increment(0.5)},
		{Path: "f", Value: firestore.Increment(1.5)},
		{Path: "seen", Value: firestore.ServerTimestamp},
		{Path: "tags", Value: firestore.ArrayUnion("x")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := s.calls.get(); !slices.Equal(got, []string{"POST /v1/batch"}) {
		t.Errorf("Data API calls %v, want one POST /v1/batch", got)
	}
	snap, err := doc.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	d := snap.Data()
	if d["at"] != "now a string" {
		t.Errorf("at = %#v: a masked field must lose its old type", d["at"])
	}
	if m, _ := d["m"].(map[string]any); len(m) != 1 || m["k"] != "v" {
		t.Errorf("m = %#v", d["m"])
	}
	if ab, _ := d["a.b"].(map[string]any); ab == nil || !ab["c d"].(time.Time).Equal(when) {
		t.Errorf("a.b = %#v", d["a.b"])
	}
	if d["n"] != 1.5 || d["f"] != 4.0 {
		t.Errorf("n = %#v, f = %#v; want 1.5 and the double 4", d["n"], d["f"])
	}
	seen, ok := d["seen"].(time.Time)
	if !ok || time.Since(seen) > time.Minute {
		t.Errorf("seen = %#v", d["seen"])
	}
	if tags, _ := d["tags"].([]any); len(tags) != 1 || tags[0] != "x" {
		t.Errorf("tags = %#v", d["tags"])
	}
	if !snap.UpdateTime.Equal(wr.UpdateTime) {
		t.Errorf("update time %v, write result %v", snap.UpdateTime, wr.UpdateTime)
	}

	// An update-time precondition that no longer holds.
	if _, err := doc.Update(ctx, []firestore.Update{{Path: "n", Value: 1}}, firestore.LastUpdateTime(wr.UpdateTime.Add(-time.Microsecond))); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("stale update time: %v, want FailedPrecondition", err)
	}
	if _, err := doc.Update(ctx, []firestore.Update{{Path: "n", Value: 1}}, firestore.LastUpdateTime(wr.UpdateTime)); err != nil {
		t.Errorf("current update time: %v", err)
	}
	// Merge creates the document and writes only the named fields.
	if _, err := c.Doc("notes/merged").Set(ctx, map[string]any{"a": map[string]any{"b": when, "c": 1}}, firestore.Merge([]string{"a", "b"})); err != nil {
		t.Fatal(err)
	}
	snap, err = c.Doc("notes/merged").Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if a, _ := snap.Data()["a"].(map[string]any); len(a) != 1 || !a["b"].(time.Time).Equal(when) {
		t.Errorf("merged = %#v", snap.Data())
	}

	// Two writes to one document in a commit apply in order, by the
	// read-and-write path.
	twice := c.Doc("notes/twice")
	if err := c.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		if err := tx.Set(twice, map[string]any{"n": 1}); err != nil {
			return err
		}
		return tx.Update(twice, []firestore.Update{{Path: "n", Value: firestore.Increment(1)}})
	}); err != nil {
		t.Fatal(err)
	}
	snap, err = c.Doc("notes/twice").Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Data()["n"] != int64(2) {
		t.Errorf("twice: n = %#v, want 2", snap.Data()["n"])
	}
}

// A write through one replica of the service is visible to a read through
// another at once (#318): reads are strong, so they wait for the
// projection to reach the commit log's head, even though the second
// replica never saw the write. The projection is held back to make the
// lag certain.
func TestStrongReadsAcrossReplicas(t *testing.T) {
	for _, read := range []string{"get", "query"} {
		t.Run(read, func(t *testing.T) {
			hold := make(chan struct{})
			s := startWith(t, options{verifier: unsignedTokens{}, emulator: true, replica2: true, hold: hold})
			a := client(t, s)
			b := client(t, stack{grpcAddr: s.grpcAddr2})
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			for _, id := range []string{"SF", "LA"} {
				if _, err := a.Doc("cities/"+id).Set(ctx, map[string]any{"state": "CA"}); err != nil {
					t.Fatal(err)
				}
			}
			time.AfterFunc(300*time.Millisecond, func() { close(hold) })
			if read == "get" {
				snap, err := b.Doc("cities/LA").Get(ctx)
				if err != nil {
					t.Fatalf("read through the other replica: %v", err)
				}
				if snap.Data()["state"] != "CA" {
					t.Fatalf("read %v", snap.Data())
				}
				return
			}
			docs, err := b.Collection("cities").Where("state", "==", "CA").Documents(ctx).GetAll()
			if err != nil {
				t.Fatal(err)
			}
			if len(docs) != 2 {
				t.Fatalf("query through the other replica: %d documents, want 2", len(docs))
			}
		})
	}
}

// OR filters, document ID filters and ordering by document ID (#319).
func TestOrAndDocumentID(t *testing.T) {
	s := start(t)
	c := client(t, s)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	for id, d := range map[string]map[string]any{
		"LA": {"state": "CA", "pop": int64(3800000)},
		"SF": {"state": "CA", "pop": int64(870000)},
		"NY": {"state": "NY", "pop": int64(8300000)},
		"TO": {"state": "ON", "pop": int64(2800000)},
		"BO": {"state": "MA", "pop": int64(650000)},
	} {
		if _, err := c.Doc("cities/"+id).Set(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	cities := c.Collection("cities")
	ids := func(q firestore.Query) string {
		t.Helper()
		docs, err := q.Documents(ctx).GetAll()
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, d := range docs {
			out = append(out, d.Ref.ID)
		}
		return strings.Join(out, ",")
	}
	for _, tc := range []struct {
		name string
		q    firestore.Query
		want string
	}{
		{"or", cities.WhereEntity(firestore.OrFilter{Filters: []firestore.EntityFilter{
			firestore.PropertyFilter{Path: "state", Operator: "==", Value: "NY"},
			firestore.PropertyFilter{Path: "pop", Operator: "<", Value: 700000},
		}}), "BO,NY"},
		{"and of or", cities.WhereEntity(firestore.AndFilter{Filters: []firestore.EntityFilter{
			firestore.PropertyFilter{Path: "state", Operator: "==", Value: "CA"},
			firestore.OrFilter{Filters: []firestore.EntityFilter{
				firestore.PropertyFilter{Path: "pop", Operator: ">", Value: 1000000},
				firestore.PropertyFilter{Path: "pop", Operator: "<", Value: 100},
			}},
		}}), "LA"},
		{"id ==", cities.Where(firestore.DocumentID, "==", cities.Doc("SF")), "SF"},
		{"id in", cities.Where(firestore.DocumentID, "in", []*firestore.DocumentRef{cities.Doc("TO"), cities.Doc("BO")}), "BO,TO"},
		{"id >", cities.Where(firestore.DocumentID, ">", cities.Doc("NY")), "SF,TO"},
		{"id desc", cities.OrderBy(firestore.DocumentID, firestore.Desc).Limit(3), "TO,SF,NY"},
		{"id desc after", cities.OrderBy(firestore.DocumentID, firestore.Desc).StartAfter("SF"), "NY,LA,BO"},
		{"field then id desc", cities.Where("state", "==", "CA").OrderBy("state", firestore.Asc).OrderBy(firestore.DocumentID, firestore.Desc), "SF,LA"},
	} {
		if got := ids(tc.q); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}

	// The SDKs other than Go send cursors with fewer values than orders:
	// those start before or after every document with that value, in the
	// order of the document ID tie-break.
	gc := grpcClient(t, s)
	octx := metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer owner"))
	partial := func(before bool, after bool) string {
		t.Helper()
		cur := &pb.Cursor{Values: []*pb.Value{{ValueType: &pb.Value_StringValue{StringValue: "CA"}}}, Before: before}
		sq := &pb.StructuredQuery{
			From: []*pb.StructuredQuery_CollectionSelector{{CollectionId: "cities"}},
			OrderBy: []*pb.StructuredQuery_Order{
				{Field: &pb.StructuredQuery_FieldReference{FieldPath: "state"}, Direction: pb.StructuredQuery_ASCENDING},
				{Field: &pb.StructuredQuery_FieldReference{FieldPath: "__name__"}, Direction: pb.StructuredQuery_DESCENDING},
			},
		}
		if after {
			sq.StartAt = cur
		} else {
			sq.EndAt = cur
		}
		rq, err := gc.RunQuery(octx, &pb.RunQueryRequest{Parent: root, QueryType: &pb.RunQueryRequest_StructuredQuery{StructuredQuery: sq}})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for {
			r, err := rq.Recv()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			if d := r.GetDocument(); d != nil {
				out = append(out, path.Base(d.GetName()))
			}
		}
		return strings.Join(out, ",")
	}
	for _, tc := range []struct {
		name          string
		before, start bool
		want          string
	}{
		{"start at", true, true, "SF,LA,BO,NY,TO"},
		{"start after", false, true, "BO,NY,TO"},
		{"end at", false, false, "SF,LA"},
		{"end before", true, false, ""},
	} {
		if got := partial(tc.before, tc.start); got != tc.want {
			t.Errorf("partial cursor %s: %q, want %q", tc.name, got, tc.want)
		}
	}

	// A listener on an OR query.
	it := cities.WhereEntity(firestore.OrFilter{Filters: []firestore.EntityFilter{
		firestore.PropertyFilter{Path: "state", Operator: "==", Value: "NY"},
		firestore.PropertyFilter{Path: "state", Operator: "==", Value: "ON"},
	}}).Snapshots(ctx)
	defer it.Stop()
	seen := map[string]bool{}
	wrote := false
	for !seen["MO"] {
		qs, err := it.Next()
		if err != nil {
			t.Fatal(err)
		}
		for _, ch := range qs.Changes {
			seen[ch.Doc.Ref.ID] = ch.Kind != firestore.DocumentRemoved
		}
		if !wrote && seen["NY"] && seen["TO"] {
			wrote = true
			if _, err := c.Doc("cities/MO").Set(ctx, map[string]any{"state": "ON"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if seen["LA"] || seen["SF"] || seen["BO"] {
		t.Errorf("listener saw documents outside the OR: %v", seen)
	}
}
