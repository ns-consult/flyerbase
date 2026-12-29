package dataapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	"github.com/ns-consult/flyerbase/internal/share"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// serverMoreRules has a collection with a rule, one whose rule says no to
// everybody, and one with a rule only for what is below its documents.
const serverMoreRules = `rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /posts/{id} {
      allow read, write: if request.auth != null && request.auth.uid == 'owner';
    }
    match /quiet/{id} {
      allow read, write: if false;
    }
    match /rooms/{room}/messages/{message} {
      allow read, write: if request.auth != null;
    }
  }
}
`

const serverNoMatch = "no match statement covers"

// serverMoreAPI is a Data API with serverMoreRules imported, and with own as a
// further policy of the team, if it isn't empty.
func serverMoreAPI(t *testing.T, workloads bool, own string) *API {
	t.Helper()
	_, js := testenv.NATS(t)
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	opts := firestore.DefaultOptions()
	opts.Workloads = workloads
	res, err := firestore.Translate(serverMoreRules, opts)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	if own != "" {
		if err := os.WriteFile(filepath.Join(dir, "own.cedar"), []byte(own), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, store := newServerDB(t)
	return &API{Log: l, Store: store, Rules: rules.New(rs), Firestore: m, Source: "//test/server-more", AllowUnindexed: true}
}

func serverWorkload() Principal {
	return Principal{AuthType: event.AuthWorkload, ID: serverRand("srv")}
}

// serverPlan asks what the rules add to a query on a collection.
func serverPlan(t *testing.T, a *API, p Principal, coll string, limit int) (rulesFilter, error) {
	t.Helper()
	pl, ok := a.Rules.(Planner)
	if !ok {
		t.Fatal("the rules can't plan")
	}
	return a.planFilter(t.Context(), pl, p, coll, limit)
}

// serverRefused fails unless err is the denial that a document without a rule
// has always had.
func serverRefused(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, ErrDenied) || !strings.Contains(err.Error(), serverNoMatch) {
		t.Errorf("%s: got %v, want a denial with %q", what, err, serverNoMatch)
	}
}

// serverStored is a document as the log has it, nil when there is none.
func serverStored(t *testing.T, a *API, path string) map[string]any {
	t.Helper()
	ev, _, there, err := a.Log.Current(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	if !there {
		return nil
	}
	d, err := ev.Document()
	if err != nil {
		t.Fatal(err)
	}
	return d.New
}

// serverPut puts {"n":1} at path without asking the rules.
func serverPut(t *testing.T, a *API, path string) {
	t.Helper()
	ev, err := event.New(event.DocumentCreated, "documents/"+path, event.Origin{
		Source: "//test", AuthType: event.AuthSystem, AuthID: "seed", Sensitivity: event.Internal,
	}, json.RawMessage(`{"new":{"n":1}}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Log.Append(t.Context(), path, 0, ev); err != nil {
		t.Fatal(err)
	}
}

// serverUsesAll lets a workload do everything with documents of coll.
func serverUsesAll(t *testing.T, a *API, coll string) {
	t.Helper()
	ctx, w := t.Context(), serverWorkload()
	one, two := coll+"/"+serverRand("a"), coll+"/"+serverRand("b")
	made, err := a.Create(ctx, w, one, map[string]any{"n": 1}, "")
	if err != nil {
		t.Errorf("a workload creates %s: %v", one, err)
		return
	}
	changed, err := a.Update(ctx, w, one, map[string]any{"n": 2}, []string{"n"}, made.Version, "")
	if err != nil {
		t.Errorf("a workload updates %s: %v", one, err)
	}
	for _, action := range []string{"get", "list"} {
		if _, ok, err := a.Allowed(ctx, w, action, one, map[string]any{"n": 2}, nil); err != nil || !ok {
			t.Errorf("a workload may %s %s: %v, %v, want yes", action, one, ok, err)
		}
	}
	if _, err := a.Commit(ctx, w, CommitRequest{
		Reads: []ReadVersion{{Path: one, Version: changed.Version}},
		Writes: []BatchWrite{
			{Op: "update", Path: one, Data: map[string]any{"n": 3}, UpdateMask: []string{"n"}},
			{Op: "set", Path: two, Data: map[string]any{"n": 4}},
		},
	}); err != nil {
		t.Errorf("a workload writes %s and %s in a transaction: %v", one, two, err)
	}
	if got := fmt.Sprint(serverStored(t, a, one), serverStored(t, a, two)); got != "map[n:3] map[n:4]" {
		t.Errorf("%s and %s are %s after the transaction", one, two, got)
	}
	if _, err := a.Delete(ctx, w, one, commitlog.Any, ""); err != nil {
		t.Errorf("a workload deletes %s: %v", one, err)
	}
	if serverStored(t, a, one) != nil {
		t.Errorf("%s is still there", one)
	}
	for _, limit := range []int{0, 7} { // a count, and a query
		if rf, err := serverPlan(t, a, w, coll, limit); err != nil || rf.pred != nil || len(rf.omitted) > 0 {
			t.Errorf("a workload lists %s with limit %d: %+v, %v, want everything", coll, limit, rf, err)
		}
	}
}

// serverUsesNothing refuses p everything about documents of coll.
func serverUsesNothing(t *testing.T, a *API, who string, p Principal, coll string) {
	t.Helper()
	ctx := t.Context()
	there, fresh := coll+"/"+serverRand("there"), coll+"/"+serverRand("fresh")
	serverPut(t, a, there)
	who += " on " + coll
	_, err := a.Create(ctx, p, fresh, map[string]any{"n": 2}, "")
	serverRefused(t, who+": create", err)
	_, err = a.Update(ctx, p, there, map[string]any{"n": 2}, []string{"n"}, commitlog.Any, "")
	serverRefused(t, who+": update", err)
	_, err = a.Delete(ctx, p, there, commitlog.Any, "")
	serverRefused(t, who+": delete", err)
	_, err = a.Commit(ctx, p, CommitRequest{Writes: []BatchWrite{
		{Op: "set", Path: fresh, Data: map[string]any{"n": 2}}, {Op: "delete", Path: there},
	}})
	serverRefused(t, who+": batch", err)
	for _, action := range []string{"get", "list"} {
		if _, ok, err := a.Allowed(ctx, p, action, there, map[string]any{"n": 1}, nil); err != nil || ok {
			t.Errorf("%s: may %s: %v, %v, want no", who, action, ok, err)
		}
	}
	_, err = a.Query(ctx, p, QueryRequest{Query: query.Query{Collection: coll, Limit: 5}})
	serverRefused(t, who+": query", err)
	_, err = a.Aggregate(ctx, p, AggregateRequest{
		Query:        query.Query{Collection: coll},
		Aggregations: []query.Aggregation{{Alias: "n", Op: "count"}, {Alias: "s", Op: "sum", Field: "n"}},
	})
	serverRefused(t, who+": count and sum", err)
	if got := serverStored(t, a, there); fmt.Sprint(got) != "map[n:1]" {
		t.Errorf("%s: %s is %v now", who, there, got)
	}
	if got := serverStored(t, a, fresh); got != nil {
		t.Errorf("%s: %s is there: %v", who, fresh, got)
	}
}

// TestServerBesideTheRules looks at documents without a rule that are near
// documents that have one: below them, above them, and with a name like theirs.
func TestServerBesideTheRules(t *testing.T) {
	a := serverMoreAPI(t, true, "")
	closed := serverMoreAPI(t, false, "")
	room := serverRand("r")
	for _, coll := range []string{
		"posts/" + serverRand("p") + "/audit",
		"posts/" + serverRand("p") + "/audit/" + serverRand("x") + "/steps",
		"quiet/" + serverRand("q") + "/notes",
		"rooms",                                                     // only its messages have a rule
		"rooms/" + room + "/files",                                  // beside them
		"rooms/" + room + "/messages/" + serverRand("m") + "/likes", // and below
		"post", "postsnew", "Posts",
	} {
		serverUsesAll(t, a, coll)
		serverUsesNothing(t, a, "a user", Principal{AuthType: event.AuthUser, ID: "owner", UID: "owner", Roles: []string{"admin"}}, coll)
		serverUsesNothing(t, closed, "a workload after -no-workloads", serverWorkload(), coll)
	}
}

// TestServerOnlyTheProjectsOwn has everybody who isn't a workload of this
// project, and a collection that is shared with another one.
func TestServerOnlyTheProjectsOwn(t *testing.T) {
	a := serverMoreAPI(t, true, "")
	coll := serverRand("notifications")
	set, err := share.Parse(fmt.Appendf(nil, `[{"name": "open", "collection": %q,
		"to": [{"project": "shop", "env": "prod", "issuer": "https://auth.example"}], "principals": ["user", "workload"]}]`, coll))
	if err != nil {
		t.Fatal(err)
	}
	a.Shares = share.NewLive(set)
	serverUsesAll(t, a, coll)

	name := serverRand("srv")
	claims := map[string]any{"kind": "workload", "workload": true, "admin": true}
	for who, p := range map[string]Principal{
		"a guest":                    {AuthType: event.AuthUnauthenticated},
		"a guest with an account":    {AuthType: event.AuthAnonymous, ID: name, UID: name, Token: claims},
		"a user who says otherwise":  {AuthType: event.AuthUser, ID: "workload", UID: "workload", Roles: []string{"admin", "workload", "service"}, Token: claims},
		"an agent":                   {AuthType: event.AuthAgent, ID: name, Roles: []string{"admin", "workload"}, Scopes: []string{"workload"}},
		"an agent for a user":        {AuthType: event.AuthAgent, ID: name, OnBehalfOf: "owner", OnBehalfRoles: []string{"admin"}},
		"an operator":                {AuthType: event.AuthOperator, ID: name, Roles: []string{"admin"}},
		"the system":                 {AuthType: event.AuthSystem, ID: name},
		"somebody of no known kind":  {ID: name, UID: name, Roles: []string{"admin"}},
		"a kind that is new to this": {AuthType: "robot", ID: name},
	} {
		serverUsesNothing(t, a, who, p, coll)
	}

	// Sharing lets the other project ask, and the rules still decide.
	for _, kind := range []event.AuthType{event.AuthWorkload, event.AuthUser} {
		id := "shop/prod/" + string(kind) + "/" + name
		p := Principal{AuthType: kind, ID: id, UID: id, Shared: &caller.Origin{Project: "shop", Env: "prod"}}
		who := "a " + string(kind) + " of another project"
		if err := a.SharedAccess(p, coll+"/x", "", ""); err != nil {
			t.Fatalf("%s isn't let in at all: %v", who, err)
		}
		for _, action := range []string{"get", "list"} {
			if _, ok, err := a.Allowed(t.Context(), p, action, coll+"/x", map[string]any{"n": 1}, nil); err != nil || ok {
				t.Errorf("%s: may %s: %v, %v, want no", who, action, ok, err)
			}
		}
		_, err := a.Query(t.Context(), p, QueryRequest{Query: query.Query{Collection: coll, Limit: 5}})
		serverRefused(t, who+": query", err)
		_, err = a.Aggregate(t.Context(), p, AggregateRequest{
			Query: query.Query{Collection: coll}, Aggregations: []query.Aggregation{{Alias: "n", Op: "count"}},
		})
		serverRefused(t, who+": count", err)
		if _, err := a.Create(t.Context(), p, coll+"/"+serverRand("x"), map[string]any{"n": 1}, ""); !errors.Is(err, ErrDenied) {
			t.Errorf("%s: create: got %v, want a denial", who, err)
		}
	}
}

// serverAsked writes down what the rules are asked.
type serverAsked struct {
	*rules.Engine
	mu    sync.Mutex
	asked []string
}

func (r *serverAsked) Evaluate(ctx context.Context, q rules.Request) (rules.Decision, error) {
	r.mu.Lock()
	r.asked = append(r.asked, q.Subject.Type+" "+q.Action+" "+q.Resource.ID)
	r.mu.Unlock()
	return r.Engine.Evaluate(ctx, q)
}

func (r *serverAsked) take() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.asked
	r.asked = nil
	return out
}

// TestServerStillAsksTheRules checks that nothing changes for a workload where
// a match statement does cover the document, whatever that one says.
func TestServerStillAsksTheRules(t *testing.T) {
	ctx, w := t.Context(), serverWorkload()
	var typ string
	probe := serverMoreAPI(t, true, "")
	for _, ti := range probe.Firestore.Types {
		if ti.Collection == "posts" {
			typ = ti.Name
		}
	}
	if typ == "" {
		t.Fatal("posts has no type")
	}
	// The team has its own prohibition for its servers.
	a := serverMoreAPI(t, true, fmt.Sprintf(`@id("keep-posts")
forbid (principal is Workload, action in [Action::"update", Action::"delete", Action::"list"], resource is %s);
`, typ))
	eng, ok := a.Rules.(*rules.Engine)
	if !ok {
		t.Fatalf("the rules are a %T", a.Rules)
	}
	seen := &serverAsked{Engine: eng}
	a.Rules = seen

	free, post := serverRand("jobs")+"/"+serverRand("j"), "posts/"+serverRand("p")
	if _, err := a.Create(ctx, w, free, map[string]any{"n": 1}, ""); err != nil {
		t.Fatalf("a workload creates %s, which has no rule: %v", free, err)
	}
	seen.take()

	if _, err := a.Create(ctx, w, post, map[string]any{"n": 1}, ""); err != nil {
		t.Fatalf("a workload creates %s: %v", post, err)
	}
	if got := seen.take(); !slices.Contains(got, "Workload create "+strings.TrimPrefix(post, "posts/")) {
		t.Errorf("the rules weren't asked about %s, only %q", post, got)
	}
	ev, _, _, err := a.Log.Current(ctx, post)
	if err != nil {
		t.Fatal(err)
	}
	if ev.RulesetRevision == "" {
		t.Errorf("the log doesn't say which rules let the workload create %s", post)
	}
	if _, err := a.Update(ctx, w, post, map[string]any{"n": 2}, []string{"n"}, commitlog.Any, ""); !errors.Is(err, ErrDenied) {
		t.Errorf("a workload updates a post past the prohibition: %v", err)
	}
	if _, err := a.Delete(ctx, w, post, commitlog.Any, ""); !errors.Is(err, ErrDenied) {
		t.Errorf("a workload deletes a post past the prohibition: %v", err)
	}
	if _, ok, err := a.Allowed(ctx, w, "list", post, map[string]any{"n": 1}, nil); err != nil || ok {
		t.Errorf("a workload lists a post past the prohibition: %v, %v", ok, err)
	}
	for _, limit := range []int{0, 7} {
		if rf, err := serverPlan(t, a, w, "posts", limit); !errors.Is(err, ErrDenied) {
			t.Errorf("a workload lists posts past the prohibition with limit %d: %+v, %v", limit, rf, err)
		}
	}
	// All of a batch or nothing, in either order.
	writes := []BatchWrite{
		{Op: "update", Path: free, Data: map[string]any{"n": 9}, UpdateMask: []string{"n"}},
		{Op: "delete", Path: post},
	}
	for range 2 {
		if _, err := a.Commit(ctx, w, CommitRequest{Writes: writes}); !errors.Is(err, ErrDenied) {
			t.Errorf("a batch with a write that is prohibited: %v", err)
		}
		slices.Reverse(writes)
	}
	if got := fmt.Sprint(serverStored(t, a, free), serverStored(t, a, post)); got != "map[n:1] map[n:1]" {
		t.Errorf("after refused batches %s and %s are %s", free, post, got)
	}
	if _, err := a.Commit(ctx, w, CommitRequest{Writes: []BatchWrite{
		{Op: "create", Path: "posts/" + serverRand("q"), Data: map[string]any{"n": 1}},
		{Op: "update", Path: free, Data: map[string]any{"n": 5}, UpdateMask: []string{"n"}},
	}}); err != nil {
		t.Errorf("a batch over a document with a rule and one without: %v", err)
	}
	if got := fmt.Sprint(serverStored(t, a, free)); got != "map[n:5]" {
		t.Errorf("%s is %s after the batch", free, got)
	}
	// A user's batch ends at the document without a rule.
	owner := Principal{AuthType: event.AuthUser, ID: "owner", UID: "owner"}
	mine := "posts/" + serverRand("o")
	_, err = a.Commit(ctx, owner, CommitRequest{Writes: []BatchWrite{
		{Op: "create", Path: mine, Data: map[string]any{"n": 1}}, {Op: "delete", Path: free},
	}})
	serverRefused(t, "a user's batch", err)
	if serverStored(t, a, mine) != nil || serverStored(t, a, free) == nil {
		t.Error("a part of the user's batch went through")
	}

	// A rule that says no to everybody is a rule.
	for _, workloads := range []bool{true, false} {
		q := serverMoreAPI(t, workloads, "")
		if _, err := q.Create(ctx, w, "quiet/"+serverRand("q"), map[string]any{"n": 1}, ""); (err == nil) != workloads {
			t.Errorf("a workload creates a quiet document, with workloads %v: %v", workloads, err)
		}
		if _, err := q.Create(ctx, owner, "quiet/"+serverRand("q"), map[string]any{"n": 1}, ""); !errors.Is(err, ErrDenied) || strings.Contains(err.Error(), serverNoMatch) {
			t.Errorf("a user creates a quiet document: %v, want the rule's own denial", err)
		}
	}
}

// serverRow is a document in the stand-in for the database.
type serverRow struct {
	path string
	data string
	seq  uint64
}

// serverDB answers the queries of projection.Store from rows.
type serverDB struct {
	ln net.Listener

	mu   sync.Mutex
	rows []serverRow
	sqls []string // of queries and aggregations
	open []net.Conn
}

func newServerDB(t *testing.T) (*serverDB, *projection.Store) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	db := &serverDB{ln: ln}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			db.mu.Lock()
			db.open = append(db.open, c)
			db.mu.Unlock()
			go db.serve(c)
		}
	}()
	cfg, err := pgxpool.ParseConfig("postgres://test@" + ln.Addr().String() + "/test?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = ln.Close()
		db.mu.Lock()
		for _, c := range db.open {
			_ = c.Close()
		}
		db.mu.Unlock()
		pool.Close()
	})
	return db, &projection.Store{Pool: pool}
}

func (db *serverDB) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	b := pgproto3.NewBackend(c, c)
	if _, err := b.ReceiveStartupMessage(); err != nil {
		return
	}
	b.Send(&pgproto3.AuthenticationOk{})
	b.Send(&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"})
	b.Send(&pgproto3.ParameterStatus{Name: "standard_conforming_strings", Value: "on"})
	b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	status := byte('I')
	for b.Flush() == nil {
		m, err := b.Receive()
		if err != nil {
			return
		}
		q, ok := m.(*pgproto3.Query)
		if !ok {
			return
		}
		switch word, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(q.String)), " "); word {
		case "begin":
			status = 'T'
			b.Send(&pgproto3.CommandComplete{CommandTag: []byte("BEGIN")})
		case "commit", "rollback":
			status = 'I'
			b.Send(&pgproto3.CommandComplete{CommandTag: []byte(strings.ToUpper(word))})
		default:
			db.answer(b, q.String)
		}
		b.Send(&pgproto3.ReadyForQuery{TxStatus: status})
	}
}

func (db *serverDB) answer(b *pgproto3.Backend, sql string) {
	db.mu.Lock()
	defer db.mu.Unlock()
	columns := func(oids ...uint32) {
		d := &pgproto3.RowDescription{}
		for i, oid := range oids {
			d.Fields = append(d.Fields, pgproto3.FieldDescription{Name: []byte("c" + strconv.Itoa(i)), DataTypeOID: oid, DataTypeSize: -1})
		}
		b.Send(d)
	}
	const text, integer, boolean, jsonb, when = 25, 20, 16, 3802, 1184
	switch {
	case strings.Contains(sql, "projection_generations"):
		columns(integer)
		b.Send(&pgproto3.DataRow{Values: [][]byte{[]byte("1000000")}})
	case strings.Contains(sql, "deleted, create_time"): // one document
		columns(text, jsonb, integer, boolean, when, when, jsonb)
		for _, r := range db.rows {
			if strings.Contains(sql, "'"+r.path+"'") {
				b.Send(&pgproto3.DataRow{Values: [][]byte{[]byte(r.path), []byte(r.data), []byte(strconv.FormatUint(r.seq, 10)), []byte("f"), nil, nil, nil}})
			}
		}
	case strings.Contains(sql, "FROM base"): // a count and a sum of n
		db.sqls = append(db.sqls, sql)
		sum := 0
		for _, r := range db.rows {
			var d struct{ N int }
			_ = json.Unmarshal([]byte(r.data), &d)
			sum += d.N
		}
		columns(integer, text)
		b.Send(&pgproto3.DataRow{Values: [][]byte{[]byte(strconv.Itoa(len(db.rows))), []byte(strconv.Itoa(sum))}})
	default:
		db.sqls = append(db.sqls, sql)
		columns(text, jsonb, integer, when, when, jsonb)
		for _, r := range db.rows {
			b.Send(&pgproto3.DataRow{Values: [][]byte{[]byte(r.path), []byte(r.data), []byte(strconv.FormatUint(r.seq, 10)), nil, nil, nil}})
		}
	}
	b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
}

func (db *serverDB) set(rows ...serverRow) {
	db.mu.Lock()
	defer db.mu.Unlock()
	db.rows = rows
}

func (db *serverDB) take() []string {
	db.mu.Lock()
	defer db.mu.Unlock()
	out := db.sqls
	db.sqls = nil
	return out
}

// TestServerOverHTTP sends the requests of a server to the Data API, and the
// same ones as somebody else.
func TestServerOverHTTP(t *testing.T) {
	db, store := newServerDB(t)
	start := func(workloads bool) (*API, *httptest.Server) {
		a := serverMoreAPI(t, workloads, "")
		a.Store, a.TrustPayloadHeader = store, true
		s := httptest.NewServer(a.Handler())
		t.Cleanup(s.Close)
		return a, s
	}
	a, open := start(true)
	noWorkloads, shut := start(false)
	send := func(s *httptest.Server, claims, method, path string, body any) (int, map[string]any) {
		t.Helper()
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(t.Context(), method, s.URL+path, bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		if claims != "" {
			req.Header.Set(PayloadHeader, base64.RawURLEncoding.EncodeToString([]byte(claims)))
		}
		res, err := s.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		out := map[string]any{}
		raw, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		_ = json.Unmarshal(raw, &out)
		return res.StatusCode, out
	}

	for _, coll := range []string{serverRand("notifications"), "posts/" + serverRand("p") + "/audit"} {
		one, two := coll+"/"+serverRand("a"), coll+"/"+serverRand("b")
		n, m := len(serverRand(""))+3, 1+len(coll)
		type ask struct {
			method, path string
			body         any
		}
		batch := map[string]any{"writes": []any{map[string]any{"op": "set", "path": two, "data": map[string]any{"n": m}}}}
		get := ask{"GET", "/v1/documents/" + one, nil}
		put := ask{"PUT", "/v1/documents/" + one, map[string]any{"n": n}}
		list := ask{"POST", "/v1/query", map[string]any{"collection": coll, "limit": 5}}
		count := ask{"POST", "/v1/aggregate", map[string]any{"collection": coll, "aggregations": []any{
			map[string]any{"op": "count", "alias": "n"}, map[string]any{"op": "sum", "field": "n", "alias": "s"},
		}}}
		together := ask{"POST", "/v1/batch", batch}
		transaction := ask{"POST", "/v1/transactions/commit", batch}
		change := ask{"PATCH", "/v1/documents/" + one + "?updateMask=n", map[string]any{"n": 1}}
		remove := ask{"DELETE", "/v1/documents/" + one, nil}

		server := `{"sub":"notifier","kind":"workload"}`
		do := func(x ask) map[string]any {
			t.Helper()
			code, out := send(open, server, x.method, x.path, x.body)
			if code/100 != 2 {
				t.Errorf("a workload: %s %s: %d %v", x.method, x.path, code, out)
			}
			return out
		}
		do(put)
		do(together)
		do(transaction)
		if got := fmt.Sprint(serverStored(t, a, one), serverStored(t, a, two)); got != fmt.Sprintf("map[n:%d] map[n:%d]", n, m) {
			t.Errorf("%s and %s are %s", one, two, got)
		}
		db.set(serverRow{one, fmt.Sprintf(`{"n":%d}`, n), 1}, serverRow{two, fmt.Sprintf(`{"n":%d}`, m), 2})
		if out := do(get); fmt.Sprint(out["data"]) != fmt.Sprintf("map[n:%d]", n) {
			t.Errorf("a workload gets %v", out)
		}

		// The database is asked for the whole collection: the same as without rules.
		db.take()
		q, err := query.Query{Collection: coll, Limit: 5}.Normalize()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Query(t.Context(), q, nil); err != nil {
			t.Fatal(err)
		}
		want := db.take()
		var paths []string
		docs, _ := do(list)["documents"].([]any)
		for _, d := range docs {
			doc, _ := d.(map[string]any)
			paths = append(paths, fmt.Sprint(doc["path"]))
		}
		if !slices.Equal(paths, []string{one, two}) {
			t.Errorf("a workload lists %q, want %s and %s", paths, one, two)
		}
		if got := db.take(); !slices.Equal(got, want) {
			t.Errorf("for a workload's query the database is asked %q, want %q", got, want)
		}
		if out := do(count); fmt.Sprint(out["result"]) != fmt.Sprintf("map[n:2 s:%d]", n+m) {
			t.Errorf("a workload counts %v, want 2 and %d", out, n+m)
		}
		if got := db.take(); len(got) != 1 || strings.Contains(strings.ToLower(got[0]), "false") {
			t.Errorf("for a workload's count the database is asked %q", got)
		}

		serverPut(t, noWorkloads, one)
		for who, c := range map[string]struct {
			s      *httptest.Server
			claims string
		}{
			"a guest":                        {open, ""},
			"a guest with an account":        {open, `{"sub":"g1","anonymous":true}`},
			"an admin":                       {open, `{"sub":"a1","roles":["admin"]}`},
			"a user who says workload":       {open, `{"sub":"u1","claims":{"kind":"workload"},"roles":["workload"]}`},
			"an agent":                       {open, `{"sub":"b1","kind":"agent"}`},
			"an agent for an admin":          {open, `{"sub":"b2","kind":"agent","obo":"a1","obo_roles":["admin"]}`},
			"a workload after -no-workloads": {shut, server},
		} {
			for _, x := range []ask{get, put, list, count, together, transaction, change, remove} {
				code, out := send(c.s, c.claims, x.method, x.path, x.body)
				if msg := fmt.Sprint(out["error"]); code != http.StatusForbidden || !strings.Contains(msg, serverNoMatch) {
					t.Errorf("%s: %s %s: %d %v, want 403 and %q", who, x.method, x.path, code, out, serverNoMatch)
				}
			}
		}
		if got := db.take(); len(got) != 0 {
			t.Errorf("the database was asked for somebody who may not know: %q", got)
		}
		if got := fmt.Sprint(serverStored(t, a, one), serverStored(t, a, two)); got != fmt.Sprintf("map[n:%d] map[n:%d]", n, m) {
			t.Errorf("after all the others %s and %s are %s", one, two, got)
		}
		if fmt.Sprint(serverStored(t, noWorkloads, one)) != "map[n:1]" || serverStored(t, noWorkloads, two) != nil {
			t.Error("after -no-workloads a workload wrote all the same")
		}
		do(change)
		if got := fmt.Sprint(serverStored(t, a, one)); got != "map[n:1]" {
			t.Errorf("%s is %s after the change", one, got)
		}
		do(remove)
		if serverStored(t, a, one) != nil {
			t.Errorf("%s is still there", one)
		}
	}
}

// TestServerDocs looks for the words about it in docs/rules-firestore.md: in
// one section -no-workloads, that it is about documents without a match, and
// that rules from before have to be imported again.
func TestServerDocs(t *testing.T) {
	b, err := os.ReadFile("../../docs/rules-firestore.md")
	if err != nil {
		t.Fatal(err)
	}
	again := regexp.MustCompile(`(?i)\bimport(ed|ing)?\b[^.]{0,60}\bagain\b|\bre-?import`)
	noMatch := regexp.MustCompile(`(?i)\b(no|without a|any) (match|rule)\b|\bunmatched\b|\bnot covered\b`)
	for _, section := range regexp.MustCompile(`(?m)^#+ `).Split(string(b), -1) {
		section = strings.Join(strings.Fields(section), " ")
		if strings.Contains(section, "-no-workloads") && again.MatchString(section) && noMatch.MatchString(section) {
			return
		}
	}
	t.Error("no section of docs/rules-firestore.md has -no-workloads, documents that no match statement covers, and that older rules have to be imported again")
}
