package dataapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

type claimDocsEnv struct {
	t   *testing.T
	api *API
	pg  *claimQueryPG
	srv *httptest.Server
	res *firestore.Result
}

func newClaimDocsEnv(t *testing.T, rulesBody string) *claimDocsEnv {
	t.Helper()
	_, js := testenv.NATS(t)
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	src := "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n" + rulesBody + "\n  }\n}\n"
	res, err := firestore.Translate(src, firestore.DefaultOptions())
	if err != nil {
		t.Fatalf("Translate failed: %v\n%s", err, src)
	}
	if r := res.Report; len(r.Issues) > 0 || r.Translated != r.Allows {
		t.Fatalf("rules not translated in full (%d/%d):\n%s\n%s", r.Translated, r.Allows, r.Markdown(), src)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatalf("LoadDir failed: %v\n%s\n%s", err, res.Schema, res.Policies)
	}
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	pg := newClaimQueryPG(t, nil)
	api := &API{
		Log: l, Store: &projection.Store{Pool: pg.pool}, Rules: rules.New(rs), Firestore: m,
		Source: "//test/claim", TrustPayloadHeader: true, AllowUnindexed: true,
	}
	srv := httptest.NewServer(api.Handler())
	t.Cleanup(srv.Close)
	return &claimDocsEnv{t: t, api: api, pg: pg, srv: srv, res: res}
}

func (e *claimDocsEnv) seed(path string, doc map[string]any) {
	e.t.Helper()
	raw, err := json.Marshal(doc)
	if err != nil {
		e.t.Fatal(err)
	}
	e.pg.putDoc(path, string(raw))
	ctx, cancel := context.WithTimeout(e.t.Context(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, e.srv.URL+"/v1/documents/"+path, bytes.NewReader(raw))
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set(PayloadHeader, token(Claims{Sub: "svc", Kind: "workload"}))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		e.t.Fatalf("seed %s: %d %s", path, resp.StatusCode, body)
	}
}

func (e *claimDocsEnv) do(uid string, claims map[string]any, method, urlPath string, body any) (int, string) {
	e.t.Helper()
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			e.t.Fatal(err)
		}
		r = bytes.NewReader(raw)
	}
	ctx, cancel := context.WithTimeout(e.t.Context(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, e.srv.URL+urlPath, r)
	if err != nil {
		e.t.Fatal(err)
	}
	if uid != "" {
		req.Header.Set(PayloadHeader, token(Claims{Sub: uid, FirebaseUID: uid, Token: claims}))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	said, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode, string(said)
}

func (e *claimDocsEnv) check(label, uid string, claims map[string]any, method, urlPath string, body any, wantAllow bool) {
	e.t.Helper()
	status, said := e.do(uid, claims, method, urlPath, body)
	if status == http.StatusBadRequest {
		e.t.Fatalf("%s: got HTTP 400 %s (wrong-form claim must never fail the request with 400)", label, said)
	}
	gotAllow := status/100 == 2
	if !gotAllow && status != http.StatusForbidden {
		e.t.Fatalf("%s: unexpected status %d %s", label, status, said)
	}
	if gotAllow != wantAllow {
		e.t.Fatalf("%s: allowed=%v (status %d %s), want %v", label, gotAllow, status, said, wantAllow)
	}
}

type claimRow struct {
	path  string
	owner string
	data  string
}

type claimQueryPG struct {
	ln    net.Listener
	pool  *pgxpool.Pool
	mu    sync.Mutex
	rows  []claimRow
	docs  map[string]string
	conns []net.Conn
}

func newClaimQueryPG(t *testing.T, rows []claimRow) *claimQueryPG {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	docs := map[string]string{}
	for _, r := range rows {
		docs[r.path] = r.data
	}
	p := &claimQueryPG{ln: ln, rows: rows, docs: docs}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			p.mu.Lock()
			p.conns = append(p.conns, c)
			p.mu.Unlock()
			go p.serveConn(c)
		}
	}()
	cfg, err := pgxpool.ParseConfig("postgres://test@" + ln.Addr().String() + "/test?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	cfg.MaxConns = 4
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	p.pool = pool
	t.Cleanup(func() {
		pool.Close()
		_ = ln.Close()
		p.mu.Lock()
		for _, c := range p.conns {
			_ = c.Close()
		}
		p.mu.Unlock()
	})
	return p
}

func (p *claimQueryPG) putDoc(path, raw string) {
	p.mu.Lock()
	p.docs[path] = raw
	p.mu.Unlock()
}

func (p *claimQueryPG) setRows(rows []claimRow) {
	p.mu.Lock()
	p.rows = rows
	for _, r := range rows {
		p.docs[r.path] = r.data
	}
	p.mu.Unlock()
}

func (p *claimQueryPG) serveConn(c net.Conn) {
	defer func() { _ = c.Close() }()
	b := pgproto3.NewBackend(c, c)
	for {
		msg, err := b.ReceiveStartupMessage()
		if err != nil {
			return
		}
		switch msg.(type) {
		case *pgproto3.SSLRequest:
			if _, err := c.Write([]byte{'N'}); err != nil {
				return
			}
			continue
		case *pgproto3.StartupMessage:
		default:
			return
		}
		break
	}
	b.Send(&pgproto3.AuthenticationOk{})
	b.Send(&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"})
	b.Send(&pgproto3.ParameterStatus{Name: "standard_conforming_strings", Value: "on"})
	b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	if err := b.Flush(); err != nil {
		return
	}
	txStatus := byte('I')
	for {
		msg, err := b.Receive()
		if err != nil {
			return
		}
		switch m := msg.(type) {
		case *pgproto3.Terminate:
			return
		case *pgproto3.Query:
			sql := strings.TrimSpace(m.String)
			upper := strings.ToUpper(sql)
			switch {
			case strings.HasPrefix(upper, "BEGIN"):
				txStatus = 'T'
				b.Send(&pgproto3.CommandComplete{CommandTag: []byte("BEGIN")})
			case strings.HasPrefix(upper, "COMMIT"):
				txStatus = 'I'
				b.Send(&pgproto3.CommandComplete{CommandTag: []byte("COMMIT")})
			case strings.HasPrefix(upper, "ROLLBACK"):
				txStatus = 'I'
				b.Send(&pgproto3.CommandComplete{CommandTag: []byte("ROLLBACK")})
			case strings.Contains(sql, "projection_generations"):
				b.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
					{Name: []byte("applied"), DataTypeOID: 20, DataTypeSize: 8, Format: 0},
				}})
				b.Send(&pgproto3.DataRow{Values: [][]byte{[]byte("0")}})
				b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
			case strings.Contains(sql, "deleted") && strings.Contains(sql, "WHERE path = "):
				b.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
					{Name: []byte("path"), DataTypeOID: 25, DataTypeSize: -1, Format: 0},
					{Name: []byte("data"), DataTypeOID: 3802, DataTypeSize: -1, Format: 0},
					{Name: []byte("seq"), DataTypeOID: 20, DataTypeSize: 8, Format: 0},
					{Name: []byte("deleted"), DataTypeOID: 16, DataTypeSize: 1, Format: 0},
					{Name: []byte("create_time"), DataTypeOID: 1184, DataTypeSize: 8, Format: 0},
					{Name: []byte("update_time"), DataTypeOID: 1184, DataTypeSize: 8, Format: 0},
					{Name: []byte("types"), DataTypeOID: 3802, DataTypeSize: -1, Format: 0},
				}})
				sent := 0
				if _, rest, ok := strings.Cut(sql, "WHERE path = "); ok {
					rest = strings.TrimSpace(rest)
					rest = strings.TrimPrefix(rest, "E")
					if strings.HasPrefix(rest, "'") {
						if docPath, _, ok := strings.Cut(rest[1:], "'"); ok {
							p.mu.Lock()
							raw, found := p.docs[docPath]
							p.mu.Unlock()
							if found {
								b.Send(&pgproto3.DataRow{Values: [][]byte{
									[]byte(docPath),
									[]byte(raw),
									[]byte("1"),
									[]byte("f"),
									nil,
									nil,
									[]byte("{}"),
								}})
								sent = 1
							}
						}
					}
				}
				b.Send(&pgproto3.CommandComplete{CommandTag: []byte(fmt.Sprintf("SELECT %d", sent))})
			default:
				b.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
					{Name: []byte("path"), DataTypeOID: 25, DataTypeSize: -1, Format: 0},
					{Name: []byte("data"), DataTypeOID: 3802, DataTypeSize: -1, Format: 0},
					{Name: []byte("seq"), DataTypeOID: 20, DataTypeSize: 8, Format: 0},
					{Name: []byte("create_time"), DataTypeOID: 1184, DataTypeSize: 8, Format: 0},
					{Name: []byte("update_time"), DataTypeOID: 1184, DataTypeSize: 8, Format: 0},
					{Name: []byte("types"), DataTypeOID: 3802, DataTypeSize: -1, Format: 0},
				}})
				sent := 0
				p.mu.Lock()
				rows := append([]claimRow(nil), p.rows...)
				p.mu.Unlock()
				for i, row := range rows {
					coll := strings.SplitN(row.path, "/", 2)[0]
					if !strings.Contains(sql, coll) {
						continue
					}
					if strings.Contains(sql, "owner") && row.owner != "" && !strings.Contains(sql, row.owner) {
						continue
					}
					b.Send(&pgproto3.DataRow{Values: [][]byte{
						[]byte(row.path),
						[]byte(row.data),
						[]byte(fmt.Sprintf("%d", i+1)),
						nil,
						nil,
						[]byte("{}"),
					}})
					sent++
				}
				b.Send(&pgproto3.CommandComplete{CommandTag: []byte(fmt.Sprintf("SELECT %d", sent))})
			}
			b.Send(&pgproto3.ReadyForQuery{TxStatus: txStatus})
			if err := b.Flush(); err != nil {
				return
			}
		}
	}
}

// TestClaimDemo is a deterministic demonstration of how imported rules treat
// claims of another form across document operations and queries.
func TestClaimDemo(t *testing.T) {
	const rulesBody = `
    match /orders/{id} {
      allow get, list: if request.auth.uid == resource.data.owner
                       || 'orders:view' in request.auth.token.permissions;
      allow update: if request.auth.token.permissions.hasOnly(['orders:view']);
      allow delete: if !('orders:view' in request.auth.token.permissions);
    }
    match /sized/{id} {
      allow get: if request.auth.token.permissions.size() > 0;
    }
    match /roles/{id} {
      allow get: if request.auth.token.role != 'blocked';
    }
`
	env := newClaimDocsEnv(t, rulesBody)
	env.pg.setRows([]claimRow{
		{path: "orders/o1", owner: "alice", data: `{"owner":"alice","note":"a"}`},
		{path: "orders/o2", owner: "bob", data: `{"owner":"bob","note":"b"}`},
	})

	env.seed("orders/o1", map[string]any{"owner": "alice", "note": "a"})
	env.seed("sized/s1", map[string]any{"ok": true})
	env.seed("roles/r1", map[string]any{"ok": true})

	s1, _ := env.do("alice", map[string]any{"permissions": 7}, http.MethodGet, "/v1/documents/orders/o1", nil)
	s2, _ := env.do("bob", map[string]any{"permissions": []any{"orders:view", 7}}, http.MethodGet, "/v1/documents/orders/o1", nil)
	s3, _ := env.do("bob", map[string]any{"permissions": []any{"orders:view", 7}}, http.MethodPatch, "/v1/documents/orders/o1", map[string]any{"note": "b"})
	s4, _ := env.do("bob", map[string]any{"permissions": []any{"orders:view", 7}}, http.MethodGet, "/v1/documents/sized/s1", nil)
	s5, _ := env.do("bob", map[string]any{"permissions": "orders:view"}, http.MethodDelete, "/v1/documents/orders/o1", nil)
	s6, _ := env.do("bob", map[string]any{"role": 42}, http.MethodGet, "/v1/documents/roles/r1", nil)
	s7, _ := env.do("bob", map[string]any{"permissions": map[string]any{"orders:view": 1}}, http.MethodGet, "/v1/documents/orders/o1", nil)
	s8, qBody := env.do("alice", map[string]any{"permissions": 7}, http.MethodPost, "/v1/query", map[string]any{"collection": "orders"})

	fmt.Printf("GET orders/o1 (owner, permissions=7): %d\n", s1)
	fmt.Printf("GET orders/o1 (viewer, permissions=['orders:view',7]): %d\n", s2)
	fmt.Printf("PATCH orders/o1 (hasOnly(['orders:view']), permissions=['orders:view',7]): %d\n", s3)
	fmt.Printf("GET sized/s1 (size()>0, permissions=['orders:view',7]): %d\n", s4)
	fmt.Printf("DELETE orders/o1 (!('orders:view' in permissions), permissions='orders:view'): %d\n", s5)
	fmt.Printf("GET roles/r1 (role!='blocked', role=42): %d\n", s6)
	fmt.Printf("GET orders/o1 (in with map permissions={'orders:view':1}): %d\n", s7)
	fmt.Printf("POST /v1/query orders (owner, permissions=7): %d\n", s8)

	if s1 != http.StatusOK {
		t.Fatalf("owner get with numeric permissions = %d, want 200", s1)
	}
	if s2 != http.StatusOK {
		t.Fatalf("mixed list in = %d, want 200", s2)
	}
	if s3 != http.StatusForbidden {
		t.Fatalf("mixed list hasOnly = %d, want 403", s3)
	}
	if s4 != http.StatusOK {
		t.Fatalf("mixed list size() > 0 = %d, want 200", s4)
	}
	if s5 != http.StatusForbidden {
		t.Fatalf("non-list !in = %d, want 403", s5)
	}
	if s6 != http.StatusOK {
		t.Fatalf("number != string = %d, want 200", s6)
	}
	if s7 != http.StatusOK {
		t.Fatalf("map with in = %d, want 200", s7)
	}
	if s8 != http.StatusOK {
		t.Fatalf("owner query with numeric permissions = %d %s, want 200", s8, qBody)
	}
}

// TestClaimIsolationEveryForm checks every claim form (list, text, number,
// bool, null, map, missing) placed where another form is expected (list, text,
// number, bool, and nested inside another claim), across get, create, update,
// delete, unrelated rules, ||, &&, and !.
func TestClaimIsolationEveryForm(t *testing.T) {
	perm := fmt.Sprintf("perm-%d", rand.IntN(9000)+1000)
	team := fmt.Sprintf("team-%d", rand.IntN(9000)+1000)
	owner := fmt.Sprintf("owner-%d", rand.IntN(9000)+1000)
	other := fmt.Sprintf("other-%d", rand.IntN(9000)+1000)

	rulesBody := fmt.Sprintf(`
    match /signedin/{id} {
      allow get, create, update, delete: if request.auth != null;
    }
    match /by_list/{id} {
      allow get, delete: if request.auth.uid == resource.data.owner || '%s' in request.auth.token.perms;
      allow create: if request.auth.uid == request.resource.data.owner || '%s' in request.auth.token.perms;
      allow update: if request.auth.uid == resource.data.owner || '%s' in request.auth.token.perms;
    }
    match /by_text/{id} {
      allow get: if request.auth.uid == resource.data.owner || request.auth.token.team == '%s';
      allow update: if request.auth.uid == resource.data.owner && request.auth.token.team == '%s';
    }
    match /by_num/{id} {
      allow get: if request.auth.uid == resource.data.owner || request.auth.token.level > 2;
      allow update: if request.auth.uid == resource.data.owner && request.auth.token.level > 2;
    }
    match /by_bool/{id} {
      allow get: if request.auth.uid == resource.data.owner || request.auth.token.vip;
      allow update: if !request.auth.token.banned;
      allow delete: if request.auth.uid == resource.data.owner || !request.auth.token.banned;
    }
    match /by_nested/{id} {
      allow get: if request.auth.uid == resource.data.owner || request.auth.token.org.team == '%s';
      allow create: if request.auth.uid == request.resource.data.owner || request.auth.token.org.level > 2;
      allow update: if request.auth.uid == resource.data.owner || request.auth.token.org.vip;
      allow delete: if request.auth.uid == resource.data.owner || '%s' in request.auth.token.org.perms;
    }
`, perm, perm, perm, team, team, team, perm)

	env := newClaimDocsEnv(t, rulesBody)
	env.seed("signedin/s1", map[string]any{"v": 1})
	env.seed("by_list/d1", map[string]any{"owner": owner, "v": 1})
	env.seed("by_text/d1", map[string]any{"owner": owner, "v": 1})
	env.seed("by_num/d1", map[string]any{"owner": owner, "v": 1})
	env.seed("by_bool/d1", map[string]any{"owner": owner, "v": 1})
	env.seed("by_nested/d1", map[string]any{"owner": owner, "v": 1})

	type form struct {
		name    string
		present bool
		val     any
	}
	forms := []form{
		{"list", true, []any{"x", 1}},
		{"text", true, "wrong"},
		{"number", true, 99},
		{"bool", true, false},
		{"null", true, nil},
		{"map", true, map[string]any{"k": "v"}},
		{"missing", false, nil},
	}

	makeClaims := func(key string, f form) map[string]any {
		if !f.present {
			return map[string]any{}
		}
		return map[string]any{key: f.val}
	}

	// 1. Every wrong form in perms/team/level/vip/banned/org must NOT break unrelated signedin rules.
	for i, f := range forms {
		allBad := map[string]any{}
		if f.present {
			allBad["perms"] = f.val
			allBad["team"] = f.val
			allBad["level"] = f.val
			allBad["vip"] = f.val
			allBad["banned"] = f.val
			allBad["org"] = f.val
		}
		env.check("signedin get/"+f.name, other, allBad, http.MethodGet, "/v1/documents/signedin/s1", nil, true)
		cPath := fmt.Sprintf("/v1/documents/signedin/c%d", i)
		env.check("signedin create/"+f.name, other, allBad, http.MethodPost, cPath, map[string]any{"v": i}, true)
		env.check("signedin update/"+f.name, other, allBad, http.MethodPatch, cPath, map[string]any{"v": i + 10}, true)
		env.check("signedin delete/"+f.name, other, allBad, http.MethodDelete, cPath, nil, true)
	}

	// 2. Expecting list (`perms`): every non-matching form lets owner in via ||, keeps other out.
	for i, f := range forms {
		cl := makeClaims("perms", f)
		env.check("by_list get owner/"+f.name, owner, cl, http.MethodGet, "/v1/documents/by_list/d1", nil, true)
		env.check("by_list get other/"+f.name, other, cl, http.MethodGet, "/v1/documents/by_list/d1", nil, false)
		cPath := fmt.Sprintf("/v1/documents/by_list/n%d", i)
		env.check("by_list create owner/"+f.name, owner, cl, http.MethodPost, cPath, map[string]any{"owner": owner}, true)
		env.check("by_list create other/"+f.name, other, cl, http.MethodPost, cPath+"x", map[string]any{"owner": owner}, false)
		env.check("by_list update owner/"+f.name, owner, cl, http.MethodPatch, cPath, map[string]any{"v": 2}, true)
		env.check("by_list delete other/"+f.name, other, cl, http.MethodDelete, cPath, nil, false)
		env.check("by_list delete owner/"+f.name, owner, cl, http.MethodDelete, cPath, nil, true)
	}

	// 3. Expecting text (`team`): || lets owner in; && denies even owner when wrong form.
	for _, f := range forms {
		cl := makeClaims("team", f)
		env.check("by_text get owner/"+f.name, owner, cl, http.MethodGet, "/v1/documents/by_text/d1", nil, true)
		env.check("by_text get other/"+f.name, other, cl, http.MethodGet, "/v1/documents/by_text/d1", nil, false)
		env.check("by_text update && owner/"+f.name, owner, cl, http.MethodPatch, "/v1/documents/by_text/d1", map[string]any{"v": 2}, false)
	}
	env.check("by_text update && owner/matching", owner, map[string]any{"team": team}, http.MethodPatch, "/v1/documents/by_text/d1", map[string]any{"v": 3}, true)

	// 4. Expecting number (`level > 2`): non-number forms (list, text, bool, null, map, missing) isolated.
	for _, f := range forms {
		if f.name == "number" {
			continue // 99 > 2 is valid
		}
		cl := makeClaims("level", f)
		env.check("by_num get owner/"+f.name, owner, cl, http.MethodGet, "/v1/documents/by_num/d1", nil, true)
		env.check("by_num get other/"+f.name, other, cl, http.MethodGet, "/v1/documents/by_num/d1", nil, false)
		env.check("by_num update && owner/"+f.name, owner, cl, http.MethodPatch, "/v1/documents/by_num/d1", map[string]any{"v": 2}, false)
	}
	env.check("by_num get other/valid", other, map[string]any{"level": 5}, http.MethodGet, "/v1/documents/by_num/d1", nil, true)
	env.check("by_num get other/low", other, map[string]any{"level": 2}, http.MethodGet, "/v1/documents/by_num/d1", nil, false)

	// 5. Expecting bool (`vip` and `!banned`): non-bool forms (including 0, "", null) MUST say no for !banned!
	for _, f := range forms {
		if f.name == "bool" {
			continue
		}
		clVip := makeClaims("vip", f)
		env.check("by_bool get owner/"+f.name, owner, clVip, http.MethodGet, "/v1/documents/by_bool/d1", nil, true)
		env.check("by_bool get other/"+f.name, other, clVip, http.MethodGet, "/v1/documents/by_bool/d1", nil, false)
		clBan := makeClaims("banned", f)
		env.check("by_bool !banned/"+f.name, other, clBan, http.MethodPatch, "/v1/documents/by_bool/d1", map[string]any{"v": 2}, false)
		env.check("by_bool owner || !banned/"+f.name, owner, clBan, http.MethodGet, "/v1/documents/by_bool/d1", nil, true)
	}
	env.check("by_bool !banned/0", other, map[string]any{"banned": 0}, http.MethodPatch, "/v1/documents/by_bool/d1", map[string]any{"v": 2}, false)
	env.check("by_bool !banned/false", other, map[string]any{"banned": false}, http.MethodPatch, "/v1/documents/by_bool/d1", map[string]any{"v": 3}, true)
	env.check("by_bool !banned/true", other, map[string]any{"banned": true}, http.MethodPatch, "/v1/documents/by_bool/d1", map[string]any{"v": 4}, false)

	// 6. Nested claims (`org.team`, `org.level`, `org.vip`, `org.perms`): both wrong inner form and wrong outer form.
	for i, f := range forms {
		// Wrong outer `org` (skip map since map is tested via inner forms).
		if f.name != "map" {
			clOuter := makeClaims("org", f)
			env.check("nested outer get owner/"+f.name, owner, clOuter, http.MethodGet, "/v1/documents/by_nested/d1", nil, true)
			env.check("nested outer get other/"+f.name, other, clOuter, http.MethodGet, "/v1/documents/by_nested/d1", nil, false)
			cPath := fmt.Sprintf("/v1/documents/by_nested/o%d", i)
			env.check("nested outer create owner/"+f.name, owner, clOuter, http.MethodPost, cPath, map[string]any{"owner": owner}, true)
			env.check("nested outer update owner/"+f.name, owner, clOuter, http.MethodPatch, cPath, map[string]any{"v": 2}, true)
			env.check("nested outer delete owner/"+f.name, owner, clOuter, http.MethodDelete, cPath, nil, true)
		}
		// Wrong inner fields inside `org`.
		inner := map[string]any{}
		if f.present {
			inner["team"] = f.val
			if f.name != "number" {
				inner["level"] = f.val
			}
			inner["vip"] = f.val
			inner["perms"] = f.val
		}
		clInner := map[string]any{"org": inner}
		env.check("nested inner get owner/"+f.name, owner, clInner, http.MethodGet, "/v1/documents/by_nested/d1", nil, true)
		env.check("nested inner get other/"+f.name, other, clInner, http.MethodGet, "/v1/documents/by_nested/d1", nil, false)
		cPath := fmt.Sprintf("/v1/documents/by_nested/i%d", i)
		env.check("nested inner create owner/"+f.name, owner, clInner, http.MethodPost, cPath, map[string]any{"owner": owner}, true)
		env.check("nested inner create other/"+f.name, other, clInner, http.MethodPost, cPath+"x", map[string]any{"owner": owner}, false)
		env.check("nested inner update owner/"+f.name, owner, clInner, http.MethodPatch, cPath, map[string]any{"v": 2}, true)
		env.check("nested inner delete other/"+f.name, other, clInner, http.MethodDelete, cPath, nil, false)
		env.check("nested inner delete owner/"+f.name, owner, clInner, http.MethodDelete, cPath, nil, true)
	}
	env.check("nested valid other", other, map[string]any{"org": map[string]any{"team": team}}, http.MethodGet, "/v1/documents/by_nested/d1", nil, true)
	env.check("nested valid mixed perms", other, map[string]any{"org": map[string]any{"perms": []any{perm, 7}}}, http.MethodDelete, "/v1/documents/by_nested/d1", nil, true)
}

// TestClaimMixedListAndNonList verifies exact Firestore behavior for mixed
// lists and non-lists with in, !in, hasAny, hasAll, hasOnly, and size(), and
// confirms map claims with in fail closed.
func TestClaimMixedListAndNonList(t *testing.T) {
	a := fmt.Sprintf("a-%d", rand.IntN(9000)+1000)
	b := fmt.Sprintf("b-%d", rand.IntN(9000)+1000)
	c := fmt.Sprintf("c-%d", rand.IntN(9000)+1000)
	uid := fmt.Sprintf("u-%d", rand.IntN(9000)+1000)

	rulesBody := fmt.Sprintf(`
    match /op_in/{id} {
      allow get: if '%s' in request.auth.token.tags;
      allow update: if !('%s' in request.auth.token.tags);
    }
    match /op_any/{id} {
      allow get: if request.auth.token.tags.hasAny(['%s', '%s']);
      allow update: if !request.auth.token.tags.hasAny(['%s', '%s']);
    }
    match /op_all/{id} {
      allow get: if request.auth.token.tags.hasAll(['%s', '%s']);
      allow update: if !request.auth.token.tags.hasAll(['%s', '%s']);
    }
    match /op_only/{id} {
      allow get: if request.auth.token.tags.hasOnly(['%s']);
      allow update: if !request.auth.token.tags.hasOnly(['%s']);
    }
    match /op_size/{id} {
      allow get: if request.auth.token.tags.size() > 0;
      allow update: if request.auth.token.tags.size() == 0;
      allow delete: if !(request.auth.token.tags.size() > 0);
    }
`, a, a, a, b, a, b, a, b, a, b, a, a)

	env := newClaimDocsEnv(t, rulesBody)
	for _, col := range []string{"op_in", "op_any", "op_all", "op_only", "op_size"} {
		env.seed(col+"/d1", map[string]any{"v": 1})
	}

	type listCase struct {
		name                         string
		claims                       map[string]any
		inYes, notInYes              bool
		anyYes, notAnyYes            bool
		allYes, notAllYes            bool
		onlyYes, notOnlyYes          bool
		sizeGt0, sizeEq0, notSizeGt0 bool
	}
	cases := []listCase{
		{"mixed_[a,7]", map[string]any{"tags": []any{a, 7}}, true, false, true, false, false, true, false, true, true, false, false},
		{"mixed_[a,true]", map[string]any{"tags": []any{a, true}}, true, false, true, false, false, true, false, true, true, false, false},
		{"mixed_[a,null]", map[string]any{"tags": []any{a, nil}}, true, false, true, false, false, true, false, true, true, false, false},
		{"mixed_[a,b,7]", map[string]any{"tags": []any{a, b, 7}}, true, false, true, false, true, false, false, true, true, false, false},
		{"mixed_[c,7]", map[string]any{"tags": []any{c, 7}}, false, true, false, true, false, true, false, true, true, false, false},
		{"only_num_[7]", map[string]any{"tags": []any{7}}, false, true, false, true, false, true, false, true, true, false, false},
		{"pure_[a]", map[string]any{"tags": []any{a}}, true, false, true, false, false, true, true, false, true, false, false},
		{"empty_[]", map[string]any{"tags": []any{}}, false, true, false, true, false, true, true, false, false, true, true},
		// Non-lists: BOTH positive and negated MUST say no!
		{"text", map[string]any{"tags": a}, false, false, false, false, false, false, false, false, false, false, false},
		{"number", map[string]any{"tags": 7}, false, false, false, false, false, false, false, false, false, false, false},
		{"bool", map[string]any{"tags": true}, false, false, false, false, false, false, false, false, false, false, false},
		{"null", map[string]any{"tags": nil}, false, false, false, false, false, false, false, false, false, false, false},
		// Maps: `in` checks map keys as in Firestore; list-only methods still fail closed.
		{"map_with_key", map[string]any{"tags": map[string]any{a: 1}}, true, false, false, false, false, false, false, false, false, false, false},
		{"map_other_key", map[string]any{"tags": map[string]any{c: 1}}, false, true, false, false, false, false, false, false, false, false, false},
		{"missing", map[string]any{}, false, false, false, false, false, false, false, false, false, false, false},
	}

	for _, tc := range cases {
		env.check("in/"+tc.name, uid, tc.claims, http.MethodGet, "/v1/documents/op_in/d1", nil, tc.inYes)
		env.check("!in/"+tc.name, uid, tc.claims, http.MethodPatch, "/v1/documents/op_in/d1", map[string]any{"v": 2}, tc.notInYes)
		env.check("hasAny/"+tc.name, uid, tc.claims, http.MethodGet, "/v1/documents/op_any/d1", nil, tc.anyYes)
		env.check("!hasAny/"+tc.name, uid, tc.claims, http.MethodPatch, "/v1/documents/op_any/d1", map[string]any{"v": 2}, tc.notAnyYes)
		env.check("hasAll/"+tc.name, uid, tc.claims, http.MethodGet, "/v1/documents/op_all/d1", nil, tc.allYes)
		env.check("!hasAll/"+tc.name, uid, tc.claims, http.MethodPatch, "/v1/documents/op_all/d1", map[string]any{"v": 2}, tc.notAllYes)
		env.check("hasOnly/"+tc.name, uid, tc.claims, http.MethodGet, "/v1/documents/op_only/d1", nil, tc.onlyYes)
		env.check("!hasOnly/"+tc.name, uid, tc.claims, http.MethodPatch, "/v1/documents/op_only/d1", map[string]any{"v": 2}, tc.notOnlyYes)
		env.check("size>0/"+tc.name, uid, tc.claims, http.MethodGet, "/v1/documents/op_size/d1", nil, tc.sizeGt0)
		env.check("size==0/"+tc.name, uid, tc.claims, http.MethodPatch, "/v1/documents/op_size/d1", map[string]any{"v": 2}, tc.sizeEq0)
		env.seed("op_size/del", map[string]any{"v": 1})
		env.check("!(size>0)/"+tc.name, uid, tc.claims, http.MethodDelete, "/v1/documents/op_size/del", nil, tc.notSizeGt0)
	}
}

// TestClaimEqualityAndInequality verifies claim == lit, claim != lit,
// !(claim == lit), and !(claim != lit) for text, number, bool, and nested
// claims across every form, including missing claims saying no on both sides.
func TestClaimEqualityAndInequality(t *testing.T) {
	wantStr := fmt.Sprintf("val-%d", rand.IntN(9000)+1000)
	otherStr := fmt.Sprintf("alt-%d", rand.IntN(9000)+1000)
	wantNum := rand.IntN(500) + 10
	otherNum := wantNum + 7
	uid := fmt.Sprintf("u-%d", rand.IntN(9000)+1000)

	rulesBody := fmt.Sprintf(`
    match /eq_str/{id} {
      allow get: if request.auth.token.role == '%s';
      allow update: if request.auth.token.role != '%s';
      allow delete: if !(request.auth.token.role == '%s');
    }
    match /eq_num/{id} {
      allow get: if request.auth.token.tier == %d;
      allow update: if request.auth.token.tier != %d;
    }
    match /eq_bool/{id} {
      allow get: if request.auth.token.flag == true;
      allow update: if request.auth.token.flag != true;
    }
    match /eq_nested/{id} {
      allow get: if request.auth.token.org.role == '%s';
      allow update: if request.auth.token.org.role != '%s';
    }
`, wantStr, wantStr, wantStr, wantNum, wantNum, wantStr, wantStr)

	env := newClaimDocsEnv(t, rulesBody)
	for _, col := range []string{"eq_str", "eq_num", "eq_bool", "eq_nested"} {
		env.seed(col+"/d1", map[string]any{"v": 1})
	}

	type eqCase struct {
		name          string
		claims        map[string]any
		eqYes, neqYes bool
	}

	strCases := []eqCase{
		{"match", map[string]any{"role": wantStr}, true, false},
		{"other_text", map[string]any{"role": otherStr}, false, true},
		{"number", map[string]any{"role": 42}, false, true},
		{"bool", map[string]any{"role": true}, false, true},
		{"null", map[string]any{"role": nil}, false, true},
		{"list", map[string]any{"role": []any{wantStr}}, false, true},
		{"map", map[string]any{"role": map[string]any{"k": wantStr}}, false, true},
		{"missing", map[string]any{}, false, false},
	}
	for _, tc := range strCases {
		env.check("str ==/"+tc.name, uid, tc.claims, http.MethodGet, "/v1/documents/eq_str/d1", nil, tc.eqYes)
		env.check("str !=/"+tc.name, uid, tc.claims, http.MethodPatch, "/v1/documents/eq_str/d1", map[string]any{"v": 2}, tc.neqYes)
		env.seed("eq_str/del", map[string]any{"v": 1})
		env.check("!(str ==)/"+tc.name, uid, tc.claims, http.MethodDelete, "/v1/documents/eq_str/del", nil, tc.neqYes)
	}

	numCases := []eqCase{
		{"match", map[string]any{"tier": wantNum}, true, false},
		{"other_num", map[string]any{"tier": otherNum}, false, true},
		{"text", map[string]any{"tier": fmt.Sprintf("%d", wantNum)}, false, true},
		{"bool", map[string]any{"tier": true}, false, true},
		{"null", map[string]any{"tier": nil}, false, true},
		{"list", map[string]any{"tier": []any{wantNum}}, false, true},
		{"map", map[string]any{"tier": map[string]any{"n": wantNum}}, false, true},
		{"missing", map[string]any{}, false, false},
	}
	for _, tc := range numCases {
		env.check("num ==/"+tc.name, uid, tc.claims, http.MethodGet, "/v1/documents/eq_num/d1", nil, tc.eqYes)
		env.check("num !=/"+tc.name, uid, tc.claims, http.MethodPatch, "/v1/documents/eq_num/d1", map[string]any{"v": 2}, tc.neqYes)
	}

	boolCases := []eqCase{
		{"true", map[string]any{"flag": true}, true, false},
		{"false", map[string]any{"flag": false}, false, true},
		{"text", map[string]any{"flag": "true"}, false, true},
		{"number", map[string]any{"flag": 1}, false, true},
		{"null", map[string]any{"flag": nil}, false, true},
		{"list", map[string]any{"flag": []any{true}}, false, true},
		{"map", map[string]any{"flag": map[string]any{"v": true}}, false, true},
		{"missing", map[string]any{}, false, false},
	}
	for _, tc := range boolCases {
		env.check("bool ==/"+tc.name, uid, tc.claims, http.MethodGet, "/v1/documents/eq_bool/d1", nil, tc.eqYes)
		env.check("bool !=/"+tc.name, uid, tc.claims, http.MethodPatch, "/v1/documents/eq_bool/d1", map[string]any{"v": 2}, tc.neqYes)
	}

	nestedCases := []eqCase{
		{"match", map[string]any{"org": map[string]any{"role": wantStr}}, true, false},
		{"inner_num", map[string]any{"org": map[string]any{"role": 7}}, false, true},
		{"inner_null", map[string]any{"org": map[string]any{"role": nil}}, false, true},
		{"inner_missing", map[string]any{"org": map[string]any{}}, false, false},
		{"outer_nonmap", map[string]any{"org": "bad"}, false, false},
		{"outer_null", map[string]any{"org": nil}, false, false},
		{"outer_missing", map[string]any{}, false, false},
	}
	for _, tc := range nestedCases {
		env.check("nested ==/"+tc.name, uid, tc.claims, http.MethodGet, "/v1/documents/eq_nested/d1", nil, tc.eqYes)
		env.check("nested !=/"+tc.name, uid, tc.claims, http.MethodPatch, "/v1/documents/eq_nested/d1", map[string]any{"v": 2}, tc.neqYes)
	}
}

// TestClaimQuery verifies POST /v1/query with imported rules when the caller
// has claims of another form, mixed lists, map claims, or nested claims.
func TestClaimQuery(t *testing.T) {
	perm := fmt.Sprintf("orders:view:%d", rand.IntN(9000)+1000)
	blocked := fmt.Sprintf("blocked-%d", rand.IntN(9000)+1000)
	alice := fmt.Sprintf("alice-%d", rand.IntN(9000)+1000)
	bob := fmt.Sprintf("bob-%d", rand.IntN(9000)+1000)

	rulesBody := fmt.Sprintf(`
    match /orders/{id} {
      allow list: if resource.data.owner == request.auth.uid
                  || '%s' in request.auth.token.permissions;
    }
    match /roles/{id} {
      allow list: if request.auth.token.role != '%s';
    }
    match /nested/{id} {
      allow list: if resource.data.owner == request.auth.uid
                  || request.auth.token.org.level > 2;
    }
`, perm, blocked)

	env := newClaimDocsEnv(t, rulesBody)
	env.pg.setRows([]claimRow{
		{path: "orders/o1", owner: alice, data: fmt.Sprintf(`{"owner":%q}`, alice)},
		{path: "orders/o2", owner: bob, data: fmt.Sprintf(`{"owner":%q}`, bob)},
		{path: "roles/r1", data: `{"ok":true}`},
		{path: "nested/n1", owner: alice, data: fmt.Sprintf(`{"owner":%q}`, alice)},
		{path: "nested/n2", owner: bob, data: fmt.Sprintf(`{"owner":%q}`, bob)},
	})

	queryPaths := func(label, uid string, claims map[string]any, coll string, wantStatus int) []string {
		t.Helper()
		status, body := env.do(uid, claims, http.MethodPost, "/v1/query", map[string]any{"collection": coll})
		if status != wantStatus {
			t.Fatalf("%s: got status %d %s, want %d", label, status, body, wantStatus)
		}
		if status != http.StatusOK {
			return nil
		}
		var resp struct {
			Documents []struct {
				Path string `json:"path"`
			} `json:"documents"`
		}
		if err := json.Unmarshal([]byte(body), &resp); err != nil {
			t.Fatalf("%s: decode response %s: %v", label, body, err)
		}
		paths := make([]string, len(resp.Documents))
		for i, d := range resp.Documents {
			paths[i] = d.Path
		}
		return paths
	}

	// Owner gets own doc even with non-matching permissions (number, text, map without perm, null, bool).
	for name, val := range map[string]any{
		"number": 7,
		"text":   perm,
		"map":    map[string]any{"other": 1},
		"null":   nil,
		"bool":   true,
	} {
		got := queryPaths("orders owner/"+name, alice, map[string]any{"permissions": val}, "orders", http.StatusOK)
		if len(got) != 1 || got[0] != "orders/o1" {
			t.Fatalf("orders owner/%s: got %v, want [orders/o1]", name, got)
		}
	}
	// Mixed list [perm, 7] grants full collection access to bob.
	got := queryPaths("orders mixed list", bob, map[string]any{"permissions": []any{perm, 7}}, "orders", http.StatusOK)
	if len(got) != 2 {
		t.Fatalf("orders mixed list: got %v, want 2 docs", got)
	}
	// Map claim {perm: 1} finds perm among map keys and grants bob access to both orders.
	got = queryPaths("orders map claim", bob, map[string]any{"permissions": map[string]any{perm: 1}}, "orders", http.StatusOK)
	if len(got) != 2 {
		t.Fatalf("orders map claim: got %v, want 2 docs", got)
	}
	// Map claim without perm only lets bob see his own order.
	got = queryPaths("orders map claim other key", bob, map[string]any{"permissions": map[string]any{"other": 1}}, "orders", http.StatusOK)
	if len(got) != 1 || got[0] != "orders/o2" {
		t.Fatalf("orders map claim other key: got %v, want [orders/o2]", got)
	}

	// role != blocked: number allowed, blocked refused, missing refused.
	got = queryPaths("roles number", bob, map[string]any{"role": 42}, "roles", http.StatusOK)
	if len(got) != 1 || got[0] != "roles/r1" {
		t.Fatalf("roles number: got %v, want [roles/r1]", got)
	}
	queryPaths("roles blocked", bob, map[string]any{"role": blocked}, "roles", http.StatusForbidden)
	queryPaths("roles missing", bob, map[string]any{}, "roles", http.StatusForbidden)

	// Nested claim wrong form isolated in query.
	got = queryPaths("nested wrong inner", alice, map[string]any{"org": map[string]any{"level": "high"}}, "nested", http.StatusOK)
	if len(got) != 1 || got[0] != "nested/n1" {
		t.Fatalf("nested wrong inner: got %v, want [nested/n1]", got)
	}
	got = queryPaths("nested non-map outer", alice, map[string]any{"org": 5}, "nested", http.StatusOK)
	if len(got) != 1 || got[0] != "nested/n1" {
		t.Fatalf("nested non-map outer: got %v, want [nested/n1]", got)
	}
}

// TestClaimNativeCedarUnchanged verifies that rulesets not imported from
// Firestore (native Cedar) still reject schema-mismatched attributes as before.
func TestClaimNativeCedarUnchanged(t *testing.T) {
	_, js := testenv.NATS(t)
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	const schema = `
entity Collection;
entity Workload = {
  "roles": Set<String>,
};
entity User = {
  "roles": Set<String>,
  "emailVerified": Bool,
  "uid"?: String,
  "token"?: {
    "permissions"?: Set<String>,
  },
};
entity Item in [Collection];
action "get", "create" appliesTo {
  principal: [User, Workload],
  resource: [Item],
  context: { now: datetime }
};
`
	const policies = `
permit(principal is Workload, action, resource);
permit(principal, action == Action::"get", resource)
when { principal is User };
`
	if err := os.WriteFile(filepath.Join(dir, "schema.cedarschema"), []byte(schema), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "policies.cedar"), []byte(policies), 0o600); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	pg := newClaimQueryPG(t, []claimRow{
		{path: "items/i1", data: `{"v":1}`},
	})
	api := &API{
		Log: l, Store: &projection.Store{Pool: pg.pool}, Rules: rules.New(rs), Types: map[string]string{"items": "Item"},
		Source: "//test/claim-native", TrustPayloadHeader: true,
	}
	srv := httptest.NewServer(api.Handler())
	t.Cleanup(srv.Close)

	// Seed document as workload.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	putReq, err := http.NewRequestWithContext(ctx, http.MethodPut, srv.URL+"/v1/documents/items/i1", strings.NewReader(`{"v":1}`))
	if err != nil {
		t.Fatal(err)
	}
	putReq.Header.Set(PayloadHeader, token(Claims{Sub: "svc", Kind: "workload"}))
	resp, err := http.DefaultClient.Do(putReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("seed native doc: %d", resp.StatusCode)
	}

	// Valid native token succeeds.
	getReq, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/v1/documents/items/i1", nil)
	if err != nil {
		t.Fatal(err)
	}
	getReq.Header.Set(PayloadHeader, token(Claims{Sub: "alice", FirebaseUID: "alice", Token: map[string]any{"permissions": []any{"ok"}}}))
	resp, err = http.DefaultClient.Do(getReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("native Cedar valid token: got %d, want 200", resp.StatusCode)
	}

	// Native Cedar still rejects a token claim that violates its schema with HTTP 400.
	badReq, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/v1/documents/items/i1", nil)
	if err != nil {
		t.Fatal(err)
	}
	badReq.Header.Set(PayloadHeader, token(Claims{Sub: "alice", FirebaseUID: "alice", Token: map[string]any{"permissions": 7}}))
	resp, err = http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("native Cedar schema-mismatched token: got %d %s, want 400", resp.StatusCode, body)
	}
}
