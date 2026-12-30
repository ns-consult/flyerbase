package realtime_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/realtime"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

type claimEmptyPG struct {
	ln    net.Listener
	pool  *pgxpool.Pool
	mu    sync.Mutex
	conns []net.Conn
}

func newClaimEmptyPG(t *testing.T) *claimEmptyPG {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &claimEmptyPG{ln: ln}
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

func (p *claimEmptyPG) serveConn(c net.Conn) {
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
			case strings.Contains(sql, "deleted"):
				b.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
					{Name: []byte("path"), DataTypeOID: 25, DataTypeSize: -1, Format: 0},
					{Name: []byte("data"), DataTypeOID: 3802, DataTypeSize: -1, Format: 0},
					{Name: []byte("seq"), DataTypeOID: 20, DataTypeSize: 8, Format: 0},
					{Name: []byte("deleted"), DataTypeOID: 16, DataTypeSize: 1, Format: 0},
					{Name: []byte("create_time"), DataTypeOID: 1184, DataTypeSize: 8, Format: 0},
					{Name: []byte("update_time"), DataTypeOID: 1184, DataTypeSize: 8, Format: 0},
					{Name: []byte("types"), DataTypeOID: 3802, DataTypeSize: -1, Format: 0},
				}})
				b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 0")})
			default:
				b.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
					{Name: []byte("path"), DataTypeOID: 25, DataTypeSize: -1, Format: 0},
					{Name: []byte("data"), DataTypeOID: 3802, DataTypeSize: -1, Format: 0},
					{Name: []byte("seq"), DataTypeOID: 20, DataTypeSize: 8, Format: 0},
					{Name: []byte("create_time"), DataTypeOID: 1184, DataTypeSize: 8, Format: 0},
					{Name: []byte("update_time"), DataTypeOID: 1184, DataTypeSize: 8, Format: 0},
					{Name: []byte("types"), DataTypeOID: 3802, DataTypeSize: -1, Format: 0},
				}})
				b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 0")})
			}
			b.Send(&pgproto3.ReadyForQuery{TxStatus: txStatus})
			if err := b.Flush(); err != nil {
				return
			}
		}
	}
}

type claimSSEEvent struct {
	kind string
	data map[string]any
}

type claimSSEStream struct {
	events chan claimSSEEvent
	cancel context.CancelFunc
}

func claimOpenSSE(t *testing.T, rtURL, rawQuery, tok string) (*claimSSEStream, int, string) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rtURL+"/v1/listen?"+rawQuery, nil)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	req.Header.Set(dataapi.PayloadHeader, tok)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		cancel()
		return nil, res.StatusCode, string(b)
	}
	ch := make(chan claimSSEEvent, 64)
	go func() {
		defer close(ch)
		defer func() { _ = res.Body.Close() }()
		sc := bufio.NewScanner(res.Body)
		sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
		var kind string
		var data bytes.Buffer
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "":
				if kind != "" {
					var m map[string]any
					_ = json.Unmarshal(data.Bytes(), &m)
					ch <- claimSSEEvent{kind: kind, data: m}
				}
				kind = ""
				data.Reset()
			case strings.HasPrefix(line, "event: "):
				kind = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				if data.Len() > 0 {
					data.WriteByte('\n')
				}
				data.WriteString(strings.TrimPrefix(line, "data: "))
			}
		}
	}()
	t.Cleanup(cancel)
	return &claimSSEStream{events: ch, cancel: cancel}, http.StatusOK, ""
}

func (s *claimSSEStream) next(t *testing.T) claimSSEEvent {
	t.Helper()
	select {
	case ev, ok := <-s.events:
		if !ok {
			t.Fatal("SSE stream closed unexpectedly")
		}
		return ev
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for SSE event")
		return claimSSEEvent{}
	}
}

func claimToken(t *testing.T, uid string, custom map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(dataapi.Claims{Sub: uid, FirebaseUID: uid, Token: custom})
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

// TestClaimListener verifies that realtime document and query listeners with
// imported Firestore rules isolate claims of another form, allow mixed lists,
// enforce claim != literal, and never grant access that Firestore denies.
func TestClaimListener(t *testing.T) {
	_, js := testenv.NATS(t)
	sc := subject.Scope{Project: "acme", Env: "dev", Database: "default"}
	l := &commitlog.Log{JS: js, Scope: sc}
	if err := l.Ensure(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	pg := newClaimEmptyPG(t)

	perm := fmt.Sprintf("orders:view:%d", rand.IntN(9000)+1000)
	blocked := fmt.Sprintf("blocked-%d", rand.IntN(9000)+1000)
	alice := fmt.Sprintf("alice-%d", rand.IntN(9000)+1000)
	bob := fmt.Sprintf("bob-%d", rand.IntN(9000)+1000)

	rulesSrc := fmt.Sprintf(`rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /orders/{id} {
      allow get, list: if request.auth.uid == resource.data.owner
                       || '%s' in request.auth.token.permissions;
      allow create, update: if request.auth != null;
    }
    match /roles/{id} {
      allow get, list: if request.auth.token.role != '%s';
      allow create, update: if request.auth != null;
    }
  }
}
`, perm, blocked)

	res, err := firestore.Translate(rulesSrc, firestore.DefaultOptions())
	if err != nil {
		t.Fatalf("Translate: %v", err)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatalf("LoadDir: %v", err)
	}
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}

	api := &dataapi.API{
		Log: l, Store: &projection.Store{Pool: pg.pool}, Rules: rules.New(rs), Firestore: m,
		Source: "//flyerbase/test/rt-claim", TrustPayloadHeader: true, AllowUnindexed: true,
	}
	dataSrv := httptest.NewServer(api.Handler())
	gw := &realtime.Gateway{API: api, JS: js, Scope: sc, Heartbeat: time.Hour}
	rtSrv := httptest.NewServer(gw.Handler())
	t.Cleanup(func() {
		rtSrv.CloseClientConnections()
		rtSrv.Close()
		gw.Close()
		dataSrv.Close()
	})

	writerTok := claimToken(t, alice, nil)
	putDoc := func(path string, doc map[string]any) {
		t.Helper()
		raw, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, dataSrv.URL+"/v1/documents/"+path, bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(dataapi.PayloadHeader, writerTok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("PUT %s: %d %s", path, resp.StatusCode, body)
		}
	}

	// 1. Document listener: owner with wrong-form permissions (number) receives live update.
	ownerBadTok := claimToken(t, alice, map[string]any{"permissions": 7})
	ownerDocStream, status, body := claimOpenSSE(t, rtSrv.URL, "doc=orders/d1", ownerBadTok)
	if status != http.StatusOK {
		t.Fatalf("owner doc listen with numeric permissions: got %d %s, want 200", status, body)
	}
	if ev := ownerDocStream.next(t); ev.kind != "snapshot" {
		t.Fatalf("owner doc listen first event = %q, want snapshot", ev.kind)
	}

	// 2. Document listener: non-owner with mixed list [perm, 7] receives live update.
	mixedTok := claimToken(t, bob, map[string]any{"permissions": []any{perm, 7}})
	mixedDocStream, status, body := claimOpenSSE(t, rtSrv.URL, "doc=orders/d1", mixedTok)
	if status != http.StatusOK {
		t.Fatalf("mixed-list doc listen: got %d %s, want 200", status, body)
	}
	if ev := mixedDocStream.next(t); ev.kind != "snapshot" {
		t.Fatalf("mixed-list doc listen first event = %q, want snapshot", ev.kind)
	}

	// 3. Query listener: owner with text permissions opens 200 and gets only own doc, never bob's.
	ownerTextTok := claimToken(t, alice, map[string]any{"permissions": perm})
	ownerQueryStream, status, body := claimOpenSSE(t, rtSrv.URL, `query=%7B%22collection%22%3A%22orders%22%7D`, ownerTextTok)
	if status != http.StatusOK {
		t.Fatalf("owner query listen with text permissions: got %d %s, want 200", status, body)
	}
	if ev := ownerQueryStream.next(t); ev.kind != "snapshot" {
		t.Fatalf("owner query listen first event = %q, want snapshot", ev.kind)
	}

	// 4. Query listener: non-owner with map permissions {perm: 1} receives alice's doc too;
	// map permissions without perm must NOT receive alice's doc.
	mapTok := claimToken(t, bob, map[string]any{"permissions": map[string]any{perm: 1}})
	mapQueryStream, status, body := claimOpenSSE(t, rtSrv.URL, `query=%7B%22collection%22%3A%22orders%22%7D`, mapTok)
	if status != http.StatusOK {
		t.Fatalf("bob query listen with map permissions: got %d %s, want 200", status, body)
	}
	if ev := mapQueryStream.next(t); ev.kind != "snapshot" {
		t.Fatalf("bob query listen first event = %q, want snapshot", ev.kind)
	}

	mapOtherTok := claimToken(t, bob, map[string]any{"permissions": map[string]any{"other": 1}})
	mapOtherStream, status, body := claimOpenSSE(t, rtSrv.URL, `query=%7B%22collection%22%3A%22orders%22%7D`, mapOtherTok)
	if status != http.StatusOK {
		t.Fatalf("bob query listen with other map permissions: got %d %s, want 200", status, body)
	}
	if ev := mapOtherStream.next(t); ev.kind != "snapshot" {
		t.Fatalf("bob query listen with other map first event = %q, want snapshot", ev.kind)
	}

	// Write orders/d1 (owned by alice) then orders/d2 (owned by bob).
	putDoc("orders/d1", map[string]any{"owner": alice, "v": 1})
	putDoc("orders/d2", map[string]any{"owner": bob, "v": 2})

	if ev := ownerDocStream.next(t); ev.kind != "change" || ev.data["type"] != "added" || ev.data["path"] != "orders/d1" {
		t.Fatalf("owner doc stream got %+v, want change/added orders/d1", ev)
	}
	if ev := mixedDocStream.next(t); ev.kind != "change" || ev.data["type"] != "added" || ev.data["path"] != "orders/d1" {
		t.Fatalf("mixed-list doc stream got %+v, want change/added orders/d1", ev)
	}
	if ev := ownerQueryStream.next(t); ev.kind != "change" || ev.data["type"] != "added" || ev.data["path"] != "orders/d1" {
		t.Fatalf("owner query stream got %+v, want change/added orders/d1", ev)
	}
	// Bob's map permissions {perm: 1} match `perm in permissions`, so Bob sees orders/d1.
	if ev := mapQueryStream.next(t); ev.kind != "change" || ev.data["type"] != "added" || ev.data["path"] != "orders/d1" {
		t.Fatalf("bob map-permissions query stream got %+v, want change/added orders/d1", ev)
	}
	// Bob's map permissions {"other": 1} do not hold perm, so Bob only sees orders/d2.
	if ev := mapOtherStream.next(t); ev.kind != "change" || ev.data["type"] != "added" || ev.data["path"] != "orders/d2" {
		t.Fatalf("bob other-map-permissions query stream got %+v, want change/added orders/d2 (must not see orders/d1)", ev)
	}

	// 5. Query listener with claim != literal: numeric role allowed, missing role refused.
	numRoleTok := claimToken(t, bob, map[string]any{"role": 42})
	roleStream, status, body := claimOpenSSE(t, rtSrv.URL, `query=%7B%22collection%22%3A%22roles%22%7D`, numRoleTok)
	if status != http.StatusOK {
		t.Fatalf("roles query listen with numeric role: got %d %s, want 200", status, body)
	}
	if ev := roleStream.next(t); ev.kind != "snapshot" {
		t.Fatalf("roles query listen first event = %q, want snapshot", ev.kind)
	}
	putDoc("roles/r1", map[string]any{"ok": true})
	if ev := roleStream.next(t); ev.kind != "change" || ev.data["type"] != "added" || ev.data["path"] != "roles/r1" {
		t.Fatalf("roles query stream got %+v, want change/added roles/r1", ev)
	}

	missingRoleTok := claimToken(t, bob, map[string]any{})
	_, status, body = claimOpenSSE(t, rtSrv.URL, `query=%7B%22collection%22%3A%22roles%22%7D`, missingRoleTok)
	if status != http.StatusForbidden {
		t.Fatalf("roles query listen with missing role: got %d %s, want 403", status, body)
	}
}
