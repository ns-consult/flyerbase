package realtime

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

type whereverRTDoc struct {
	Path string
	Data map[string]any
	Seq  uint64
}

// whereverRTPG is a minimal in-memory Postgres wire server for
// realtime listener snapshot reads without requiring a Postgres server.
type whereverRTPG struct {
	mu      sync.Mutex
	docs    []whereverRTDoc
	applied uint64
}

func newWhereverRTPG(t *testing.T, docs []whereverRTDoc, applied uint64) (*whereverRTPG, *projection.Store) {
	t.Helper()
	s := &whereverRTPG{docs: slices.Clone(docs), applied: applied}
	cfg, err := pgxpool.ParseConfig("postgres://test@127.0.0.1/test?sslmode=disable&default_query_exec_mode=simple_protocol")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	cfg.ConnConfig.DialFunc = func(context.Context, string, string) (net.Conn, error) {
		client, peer := net.Pipe()
		wg.Go(func() { defer func() { _ = peer.Close() }(); s.serve(peer) })
		return client, nil
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close(); wg.Wait() })
	return s, &projection.Store{Pool: pool}
}

func (s *whereverRTPG) serve(c net.Conn) {
	be := pgproto3.NewBackend(c, c)
	msg, err := be.ReceiveStartupMessage()
	if err != nil {
		return
	}
	if _, ok := msg.(*pgproto3.SSLRequest); ok {
		if _, err := c.Write([]byte{'N'}); err != nil {
			return
		}
		if _, err := be.ReceiveStartupMessage(); err != nil {
			return
		}
	}
	for _, m := range []pgproto3.BackendMessage{
		&pgproto3.AuthenticationOk{},
		&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"},
		&pgproto3.ParameterStatus{Name: "standard_conforming_strings", Value: "on"},
		&pgproto3.ParameterStatus{Name: "DateStyle", Value: "ISO, MDY"},
		&pgproto3.ReadyForQuery{TxStatus: 'I'},
	} {
		be.Send(m)
	}
	if err := be.Flush(); err != nil {
		return
	}
	tx := byte('I')
	for {
		m, err := be.Receive()
		if err != nil {
			return
		}
		switch x := m.(type) {
		case *pgproto3.Terminate:
			return
		case *pgproto3.Query:
			tx = s.handle(be, strings.TrimSpace(x.String), tx)
			if err := be.Flush(); err != nil {
				return
			}
		}
	}
}

// whereverRTPlain is a query's SQL with the document path where the order goes by a
// key of it, so that this fixture works however documents are ordered: a key is
// a function of the path, whole or cut, and a bound has another byte for each
// slash, or is that in hex digits with two added to every other byte.
func whereverRTPlain(sql string) string {
	sql = whereverRTPlainKey.ReplaceAllString(sql, "path")
	return whereverRTPlainBound.ReplaceAllStringFunc(sql, func(lit string) string {
		bound := whereverRTPlainBound.FindStringSubmatch(lit)[1]
		if raw, err := hex.DecodeString(bound); err == nil && slices.Contains(raw, 1) {
			for i := range raw {
				if raw[i] != 1 {
					raw[i] -= 2
				}
			}
			bound = string(raw)
		}
		return "'" + strings.ReplaceAll(bound, "\x01", "/") + "'::text"
	})
}

var (
	whereverRTPlainKey   = regexp.MustCompile(`left\(fb_\w+\(path\), \d+\)|fb_\w+\(path\)`)
	whereverRTPlainBound = regexp.MustCompile(`'([^']*)' *::text\b`)
)

func (s *whereverRTPG) handle(be *pgproto3.Backend, q string, tx byte) byte {
	q = whereverRTPlain(q)
	up := strings.ToUpper(q)
	switch {
	case strings.HasPrefix(up, "BEGIN"):
		be.Send(&pgproto3.CommandComplete{CommandTag: []byte("BEGIN")})
		be.Send(&pgproto3.ReadyForQuery{TxStatus: 'T'})
		return 'T'
	case strings.HasPrefix(up, "COMMIT"), strings.HasPrefix(up, "ROLLBACK"):
		tag := "COMMIT"
		if strings.HasPrefix(up, "ROLLBACK") {
			tag = "ROLLBACK"
		}
		be.Send(&pgproto3.CommandComplete{CommandTag: []byte(tag)})
		be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		return 'I'
	case strings.Contains(q, "FROM projection_generations"):
		s.mu.Lock()
		app := s.applied
		s.mu.Unlock()
		fields := []pgproto3.FieldDescription{{Name: []byte("applied"), DataTypeOID: 20, DataTypeSize: 8}}
		row := [][]byte{[]byte(strconv.FormatUint(app, 10))}
		if strings.Contains(q, "projection_shard_applied") { // the shards' numbers too, and there are none
			for _, name := range []string{"shards", "seqs"} {
				fields = append(fields, pgproto3.FieldDescription{Name: []byte(name), DataTypeOID: 1016, DataTypeSize: -1})
				row = append(row, []byte("{}"))
			}
		}
		be.Send(&pgproto3.RowDescription{Fields: fields})
		be.Send(&pgproto3.DataRow{Values: row})
		be.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
		be.Send(&pgproto3.ReadyForQuery{TxStatus: tx})
		return tx
	case strings.Contains(q, "FROM documents"):
		s.mu.Lock()
		docs := slices.Clone(s.docs)
		s.mu.Unlock()
		matched := whereverRTFilter(docs, q)
		slices.SortFunc(matched, func(a, b whereverRTDoc) int { return strings.Compare(a.Path, b.Path) })
		if strings.Contains(q, `ORDER BY path COLLATE "C" DESC`) {
			slices.Reverse(matched)
		}
		if _, raw, ok := strings.Cut(q, " LIMIT "); ok {
			if n, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && n > 0 && n < len(matched) {
				matched = matched[:n]
			}
		}
		be.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
			{Name: []byte("path"), DataTypeOID: 25, DataTypeSize: -1, Format: 0},
			{Name: []byte("data"), DataTypeOID: 3802, DataTypeSize: -1, Format: 0},
			{Name: []byte("seq"), DataTypeOID: 20, DataTypeSize: 8, Format: 0},
			{Name: []byte("create_time"), DataTypeOID: 1184, DataTypeSize: 8, Format: 0},
			{Name: []byte("update_time"), DataTypeOID: 1184, DataTypeSize: 8, Format: 0},
			{Name: []byte("types"), DataTypeOID: 3802, DataTypeSize: -1, Format: 0},
		}})
		now := "2026-12-29 12:00:00+00"
		for _, d := range matched {
			raw, _ := json.Marshal(d.Data)
			be.Send(&pgproto3.DataRow{Values: [][]byte{
				[]byte(d.Path), raw, []byte(strconv.FormatUint(d.Seq, 10)), []byte(now), []byte(now), nil,
			}})
		}
		be.Send(&pgproto3.CommandComplete{CommandTag: []byte(fmt.Sprintf("SELECT %d", len(matched)))})
		be.Send(&pgproto3.ReadyForQuery{TxStatus: tx})
		return tx
	default:
		be.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Message: "unsupported SQL: " + q})
		be.Send(&pgproto3.ReadyForQuery{TxStatus: tx})
		return tx
	}
}

// whereverRTFilter narrows snapshot docs by fb_group and any userId equality
// present in the compiled WHERE clause (defense-in-depth mayList also runs).
func whereverRTFilter(docs []whereverRTDoc, q string) []whereverRTDoc {
	var wantGroup string
	for _, pat := range []string{"collection_group = '", "fb_group(collection) = '"} {
		if idx := strings.Index(q, pat); idx >= 0 {
			rest := q[idx+len(pat):]
			if end := strings.IndexByte(rest, '\''); end >= 0 {
				wantGroup = rest[:end]
				break
			}
		}
	}
	var wantUser string
	for _, pat := range []string{`data @> '{"userId":"`, `data @>  '{"userId":"`} {
		if idx := strings.Index(q, pat); idx >= 0 {
			rest := q[idx+len(pat):]
			if end := strings.IndexByte(rest, '"'); end >= 0 {
				wantUser = rest[:end]
				break
			}
		}
	}
	var out []whereverRTDoc
	for _, d := range docs {
		if wantGroup != "" && path.Base(path.Dir(d.Path)) != wantGroup {
			continue
		}
		if wantUser != "" && d.Data["userId"] != wantUser {
			continue
		}
		out = append(out, d)
	}
	return out
}

type whereverRTFixture struct {
	pg     *whereverRTPG
	t      *testing.T
	client *http.Client
	api    *dataapi.API
}

// Real HTTP streams and WebSocket upgrades. A connection in memory (bufconn) isn't
// enough: its read deadlines go off late, and that now and then ends a request.
func whereverHTTP(t *testing.T, h http.Handler) *http.Client {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "tcp", ln.Addr().String())
	}}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport}
}

func newWhereverRTFixture(t *testing.T, initial []whereverRTDoc, ruleLines ...string) *whereverRTFixture {
	t.Helper()
	ns, err := server.NewServer(&server.Options{DontListen: true, JetStream: true, StoreDir: t.TempDir(), NoLog: true, NoSigs: true})
	if err != nil {
		t.Fatal(err)
	}
	go ns.Start()
	t.Cleanup(ns.Shutdown)
	if !ns.ReadyForConnections(10 * time.Second) {
		t.Fatal("JetStream unavailable")
	}
	nc, err := nats.Connect(nats.DefaultURL, nats.InProcessServer(ns))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	l := &commitlog.Log{JS: js, Scope: scope}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	src := "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n" +
		strings.Join(ruleLines, "\n") + "\n  }\n}\n"
	res, err := firestore.Translate(src, firestore.DefaultOptions())
	if err != nil {
		t.Fatalf("Translate: %v", err)
	}
	if r := res.Report; len(r.Issues) > 0 || r.Translated != r.Allows {
		t.Fatalf("untranslated rules:\n%s", r.Markdown())
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	pg, st := newWhereverRTPG(t, nil, 0)
	api := &dataapi.API{
		Log:                l,
		Store:              st,
		Rules:              rules.New(rs),
		Firestore:          m,
		AllowUnindexed:     true,
		Source:             "//test/wherever-rt",
		TrustPayloadHeader: true,
	}
	gw := &Gateway{API: api, JS: js, Scope: scope, Heartbeat: time.Hour}
	mux := http.NewServeMux()
	mux.Handle("/v1/documents/", api.Handler())
	mux.Handle("/", gw.Handler())
	f := &whereverRTFixture{t: t, pg: pg, api: api, client: whereverHTTP(t, mux)}
	t.Cleanup(gw.End)
	// Seed initial documents through the real commit log and mirror them in pg so
	// snapshot ReadAt matches the commit log sequence.
	for _, d := range initial {
		f.write(whereverToken(map[string]any{"sub": "seed", "kind": "workload"}), http.MethodPost, d.Path, d.Data)
	}
	return f
}

func whereverToken(claims map[string]any) string {
	b, _ := json.Marshal(claims)
	return base64.RawURLEncoding.EncodeToString(b)
}

func (f *whereverRTFixture) write(tok, method, docPath string, body map[string]any) {
	f.t.Helper()
	raw, _ := json.Marshal(body)
	ctx, cancel := context.WithTimeout(f.t.Context(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, "http://fixture/v1/documents/"+docPath, bytes.NewReader(raw))
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(dataapi.PayloadHeader, tok)
	resp, err := f.client.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if resp.StatusCode/100 != 2 {
		f.t.Fatalf("%s %s: HTTP %d %v", method, docPath, resp.StatusCode, out)
	}
	v, _ := out["version"].(float64)
	// Keep the projection current for live listeners that refill a limited window.
	name, _, _ := strings.Cut(docPath, "?")
	pg := f.pg
	pg.mu.Lock()
	defer pg.mu.Unlock()
	pg.applied = uint64(v)
	doc := whereverRTDoc{Path: name, Data: body, Seq: pg.applied}
	if method == http.MethodPatch {
		for i, prev := range pg.docs {
			if prev.Path == name {
				doc.Data = maps.Clone(prev.Data)
				maps.Copy(doc.Data, body)
				pg.docs[i] = doc
				return
			}
		}
		f.t.Fatalf("patch of missing fixture document %s", name)
	}
	pg.docs = append(pg.docs, doc)
}

type whereverSSE struct {
	t      *testing.T
	resp   *http.Response
	cancel context.CancelFunc
	events chan whereverSSEEvent
}

type whereverSSEEvent struct {
	id   string
	name string
	data string
}

func (f *whereverRTFixture) openSSE(tok, rawQuery string) (*whereverSSE, int) {
	return f.openSSEResume(tok, rawQuery, "")
}

func (f *whereverRTFixture) openSSEResume(tok, rawQuery, lastID string) (*whereverSSE, int) {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(f.t.Context(), 15*time.Second)
	u := "http://fixture/v1/listen?" + url.Values{"query": {rawQuery}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		cancel()
		f.t.Fatal(err)
	}
	if tok != "" {
		req.Header.Set(dataapi.PayloadHeader, tok)
	}
	if lastID != "" {
		req.Header.Set("Last-Event-ID", lastID)
	}
	resp, err := f.client.Do(req)
	if err != nil {
		cancel()
		f.t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		cancel()
		return nil, resp.StatusCode
	}
	s := &whereverSSE{t: f.t, resp: resp, cancel: cancel, events: make(chan whereverSSEEvent, 32)}
	go func() {
		defer close(s.events)
		sc := bufio.NewScanner(resp.Body)
		var ev whereverSSEEvent
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "":
				if ev.name != "" {
					s.events <- ev
					ev = whereverSSEEvent{}
				}
			case strings.HasPrefix(line, "id: "):
				ev.id = strings.TrimPrefix(line, "id: ")
			case strings.HasPrefix(line, "event: "):
				ev.name = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				ev.data = strings.TrimPrefix(line, "data: ")
			}
		}
	}()
	f.t.Cleanup(func() {
		cancel()
		_ = resp.Body.Close()
	})
	return s, resp.StatusCode
}

func (s *whereverSSE) next() whereverSSEEvent {
	s.t.Helper()
	select {
	case ev, ok := <-s.events:
		if !ok {
			s.t.Fatal("SSE stream closed unexpectedly")
		}
		return ev
	case <-time.After(10 * time.Second):
		s.t.Fatal("timed out waiting for SSE event")
	}
	return whereverSSEEvent{}
}

func TestWhereverQueryListenerSSE(t *testing.T) {
	initial := []whereverRTDoc{
		{Path: "feedback/top-a", Data: map[string]any{"userId": "alice", "score": 1}},
		{Path: "sessions/s1/feedback/f1", Data: map[string]any{"userId": "alice", "score": 2}},
		{Path: "sessions/s1/feedback/f2", Data: map[string]any{"userId": "bob", "score": 3}},
	}
	f := newWhereverRTFixture(t, initial,
		`match /{path=**}/feedback/{id} {`,
		`  allow list: if request.auth != null && resource.data.userId == request.auth.uid;`,
		`  allow create, update, delete: if true;`,
		`}`,
		// Overlapping fixed-location match must NOT widen live collection group events!
		`match /sessions/{s}/feedback/{id} {`,
		`  allow list: if true;`,
		`}`,
	)
	aliceTok := whereverToken(map[string]any{"sub": "alice"})
	workTok := whereverToken(map[string]any{"sub": "worker", "kind": "workload"})

	// Alice opens SSE collection group listener.
	aliceStream, status := f.openSSE(aliceTok, `{"collectionGroup":"feedback","limit":10}`)
	if status != http.StatusOK {
		t.Fatalf("alice listen: HTTP %d, want 200", status)
	}
	ev := aliceStream.next()
	if ev.name != "snapshot" {
		t.Fatalf("expected snapshot, got %+v", ev)
	}
	var snap Snapshot
	if err := json.Unmarshal([]byte(ev.data), &snap); err != nil {
		t.Fatal(err)
	}
	gotSnap := make([]string, len(snap.Documents))
	for i, d := range snap.Documents {
		gotSnap[i] = d.Path
	}
	slices.Sort(gotSnap)
	if want := []string{"feedback/top-a", "sessions/s1/feedback/f1"}; !slices.Equal(gotSnap, want) {
		t.Fatalf("alice snapshot = %v, want %v", gotSnap, want)
	}

	// Workload opens SSE listener and gets all 3 initial docs.
	workStream, status := f.openSSE(workTok, `{"collectionGroup":"feedback","limit":10}`)
	if status != http.StatusOK {
		t.Fatalf("workload listen: HTTP %d, want 200", status)
	}
	wev := workStream.next()
	var wSnap Snapshot
	if err := json.Unmarshal([]byte(wev.data), &wSnap); err != nil {
		t.Fatal(err)
	}
	if len(wSnap.Documents) != 3 {
		t.Fatalf("workload snapshot got %d docs, want 3", len(wSnap.Documents))
	}

	// The delegated agent sees only Alice's last path, even though Bob's
	// path sorts higher and an overlapping fixed-place rule allows it.
	agentTok := whereverToken(map[string]any{"sub": "helper", "kind": "agent", "obo": "alice"})
	agentStream, status := f.openSSE(agentTok, `{"collectionGroup":"feedback","orderBy":[{"field":"__name__","direction":"desc"}],"limit":1}`)
	if status != http.StatusOK {
		t.Fatalf("agent listen: HTTP %d", status)
	}
	agentEvent := agentStream.next()
	var agentSnap Snapshot
	if err := json.Unmarshal([]byte(agentEvent.data), &agentSnap); err != nil {
		t.Fatal(err)
	}
	if agentEvent.name != "snapshot" || len(agentSnap.Documents) != 1 || agentSnap.Documents[0].Path != "sessions/s1/feedback/f1" {
		t.Fatalf("agent snapshot: %+v, want only f1", agentEvent)
	}

	// Live write for Bob in sessions/s1/feedback: workload sees it, Alice must NOT!
	f.write(workTok, http.MethodPost, "sessions/s1/feedback/z-bob-live", map[string]any{"userId": "bob", "score": 9})
	// Live write for Alice in a 3-level subcollection: both Alice and workload see it!
	f.write(workTok, http.MethodPost, "orgs/o1/sessions/s2/feedback/alice-deep", map[string]any{"userId": "alice", "score": 4})

	// Alice's VERY NEXT event must be alice-deep (not z-bob-live!).
	ev = aliceStream.next()
	var ch Change
	if err := json.Unmarshal([]byte(ev.data), &ch); err != nil {
		t.Fatal(err)
	}
	if ev.name != "change" || ch.Type != Added || ch.Path != "orgs/o1/sessions/s2/feedback/alice-deep" {
		t.Fatalf("alice live event = %s %+v, want added orgs/o1/sessions/s2/feedback/alice-deep", ev.name, ch)
	}

	// Workload receives BOTH z-bob-live and alice-deep.
	wPaths := make([]string, 0, 2)
	for range 2 {
		wev = workStream.next()
		var wch Change
		if err := json.Unmarshal([]byte(wev.data), &wch); err != nil {
			t.Fatal(err)
		}
		wPaths = append(wPaths, wch.Path)
	}
	slices.Sort(wPaths)
	if want := []string{"orgs/o1/sessions/s2/feedback/alice-deep", "sessions/s1/feedback/z-bob-live"}; !slices.Equal(wPaths, want) {
		t.Errorf("workload live changes = %v, want %v", wPaths, want)
	}

	// Updating alice-deep so userId becomes "bob" removes it from Alice's view.
	f.write(workTok, http.MethodPatch, "orgs/o1/sessions/s2/feedback/alice-deep?updateMask=userId", map[string]any{"userId": "bob"})
	ev = aliceStream.next()
	if err := json.Unmarshal([]byte(ev.data), &ch); err != nil {
		t.Fatal(err)
	}
	if ev.name != "change" || ch.Type != Removed || ch.Path != "orgs/o1/sessions/s2/feedback/alice-deep" {
		t.Errorf("alice removal event = %s %+v, want removed orgs/o1/sessions/s2/feedback/alice-deep", ev.name, ch)
	}
	// A matching document above the window displaces f1. The earlier Bob
	// write must never enter that window.
	f.write(workTok, http.MethodPost, "sessions/s2/feedback/new", map[string]any{"userId": "alice"})
	want := map[string]string{"sessions/s1/feedback/f1": Removed, "sessions/s2/feedback/new": Added}
	for range 2 {
		event := agentStream.next()
		var change Change
		if err := json.Unmarshal([]byte(event.data), &change); err != nil {
			t.Fatal(err)
		}
		if kind, ok := want[change.Path]; event.name != "change" || !ok || kind != change.Type {
			t.Fatalf("unexpected delegated event %+v, remaining %v", event, want)
		}
		delete(want, change.Path)
	}

}

func TestWhereverQueryListenerWebSocket(t *testing.T) {
	initial := []whereverRTDoc{
		{Path: "sessions/s1/audit-events2/f1", Data: map[string]any{"userId": "alice"}},
		{Path: "sessions/s1/audit-events2/f2", Data: map[string]any{"userId": "bob"}},
	}
	f := newWhereverRTFixture(t, initial,
		`match /{tree=**}/audit-events2/{eventID} { allow list: if request.auth != null && resource.data.userId == request.auth.uid && request.query.limit <= 7; allow write: if true; }`,
		`match /sessions/{s}/notes/{id} { allow list: if true; }`,
		`match /sessions/{s}/audit-events2/{id} { allow list: if true; }`,
	)
	aliceTok := whereverToken(map[string]any{"sub": "alice"})
	workTok := whereverToken(map[string]any{"sub": "worker", "kind": "workload"})

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws://fixture/v1/connect", &websocket.DialOptions{HTTPClient: f.client})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })

	if err := wsjson.Write(ctx, conn, ClientMessage{Type: "auth", Token: aliceTok}); err != nil {
		t.Fatal(err)
	}
	var m ServerMessage
	if err := wsjson.Read(ctx, conn, &m); err != nil || m.Type != "authenticated" {
		t.Fatalf("auth reply = %+v err=%v", m, err)
	}

	// Listen to audit-events2 (leading wildcard -> allowed) and notes (fixed-only -> error).
	if err := wsjson.Write(ctx, conn, ClientMessage{Type: "listen", ID: "fb", Query: json.RawMessage(`{"collectionGroup":"audit-events2","limit":7}`)}); err != nil {
		t.Fatal(err)
	}
	if err := wsjson.Write(ctx, conn, ClientMessage{Type: "listen", ID: "nt", Query: json.RawMessage(`{"collectionGroup":"notes","limit":7}`)}); err != nil {
		t.Fatal(err)
	}

	gotFB, gotNTErr := false, false
	for range 2 {
		if err := wsjson.Read(ctx, conn, &m); err != nil {
			t.Fatal(err)
		}
		switch m.Target {
		case "fb":
			if m.Type != "snapshot" {
				t.Fatalf("fb message = %+v, want snapshot", m)
			}
			raw, _ := json.Marshal(m.Data)
			var snap Snapshot
			_ = json.Unmarshal(raw, &snap)
			if len(snap.Documents) != 1 || snap.Documents[0].Path != "sessions/s1/audit-events2/f1" {
				t.Errorf("fb snapshot = %+v, want only f1", snap.Documents)
			}
			gotFB = true
		case "nt":
			if m.Type != "error" {
				t.Errorf("nt message = %+v, want error for fixed-only group", m)
			}
			gotNTErr = true
		}
	}
	if !gotFB || !gotNTErr {
		t.Fatalf("gotFB=%v gotNTErr=%v", gotFB, gotNTErr)
	}

	// Live write: Bob's is skipped, Alice's arrives on target "fb".
	f.write(workTok, http.MethodPost, "sessions/s2/audit-events2/bob-2", map[string]any{"userId": "bob"})
	f.write(workTok, http.MethodPost, "sessions/s2/audit-events2/alice-2", map[string]any{"userId": "alice"})
	if err := wsjson.Read(ctx, conn, &m); err != nil {
		t.Fatal(err)
	}
	d, _ := m.Data.(map[string]any)
	if m.Type != "change" || m.Target != "fb" || d["type"] != Added || d["path"] != "sessions/s2/audit-events2/alice-2" {
		t.Errorf("ws live change = %+v, want added sessions/s2/audit-events2/alice-2", m)
	}
}

func TestWhereverQueryListenerRefused(t *testing.T) {
	f := newWhereverRTFixture(t, nil,
		`match /{path=**}/feedback/{id} { allow list: if request.auth != null; }`,
		`match /sessions/{s}/notes/{id} { allow list: if true; }`,
		`match /{path=**}/secret/{id} { allow list: if resource.data.a == resource.data.b; }`,
	)
	aliceTok := whereverToken(map[string]any{"sub": "alice"})

	// Positive anchor: feedback group listener succeeds (200).
	s, st := f.openSSE(aliceTok, `{"collectionGroup":"feedback","limit":10}`)
	if st != http.StatusOK {
		t.Fatalf("feedback listen: HTTP %d, want 200", st)
	}
	if ev := s.next(); ev.name != "snapshot" {
		t.Fatalf("feedback listen first event = %+v, want snapshot", ev)
	}

	// Fixed-only match, untranslatable rule, and unmatched group are all refused (403).
	for _, group := range []string{"notes", "secret", "other"} {
		_, st := f.openSSE(aliceTok, fmt.Sprintf(`{"collectionGroup":%q,"limit":10}`, group))
		if st != http.StatusForbidden {
			t.Errorf("listen collectionGroup %q: HTTP %d, want 403", group, st)
		}
	}
	work := whereverToken(map[string]any{"sub": "backend", "kind": "workload"})
	if _, st := f.openSSE(work, `{"collectionGroup":"notes","limit":10}`); st != http.StatusForbidden {
		t.Errorf("workload fixed-only listener: HTTP %d, want 403", st)
	}
	// Guest on auth-required feedback is also refused (403).
	if _, st := f.openSSE("", `{"collectionGroup":"feedback","limit":10}`); st != http.StatusForbidden {
		t.Errorf("guest listen feedback: HTTP %d, want 403", st)
	}
}
