package firestoreapi_test

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/firestoreapi"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/realtime"
	"github.com/ns-consult/flyerbase/internal/ruledata"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	"github.com/ns-consult/flyerbase/internal/subject"
)

const (
	missingDocTestProject = "demo-acme"
	missingDocTestDB      = "projects/" + missingDocTestProject + "/databases/(default)"
	missingDocTestRoot    = missingDocTestDB + "/documents"
)

// missingDocRandID generates a fully random lowercase identifier with no fixed
// prefix so no implementation can key off collection, field, or user names.
func missingDocRandID() string {
	const letters = "abcdefghijklmnopqrstuvwxyz"
	const alnum = "abcdefghijklmnopqrstuvwxyz0123456789"
	var b [12]byte
	b[0] = letters[rand.IntN(len(letters))]
	for i := 1; i < len(b); i++ {
		b[i] = alnum[rand.IntN(len(alnum))]
	}
	return string(b[:])
}

// missingDocPipeRW is an in-process http.ResponseWriter that streams directly
// to an io.PipeWriter with safe header snapshotting for race-free SSE and
// WebChannel tests without opening any TCP socket.
type missingDocPipeRW struct {
	mu          sync.Mutex
	header      http.Header
	snapHeader  http.Header
	status      int
	wroteHeader bool
	ready       chan struct{}
	pw          *io.PipeWriter
}

func (w *missingDocPipeRW) Header() http.Header { return w.header }

func (w *missingDocPipeRW) WriteHeader(code int) {
	w.mu.Lock()
	if !w.wroteHeader {
		w.wroteHeader = true
		w.status = code
		w.snapHeader = w.header.Clone()
		close(w.ready)
	}
	w.mu.Unlock()
}

func (w *missingDocPipeRW) Write(p []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	return w.pw.Write(p)
}

func (w *missingDocPipeRW) Flush() {
	w.WriteHeader(http.StatusOK)
}

func (w *missingDocPipeRW) finish() {
	w.WriteHeader(http.StatusOK)
	_ = w.pw.Close()
}

type missingDocPipeBody struct {
	*io.PipeReader
	cancel context.CancelFunc
}

func (b *missingDocPipeBody) Close() error {
	b.cancel()
	return b.PipeReader.Close()
}

type missingDocInProcRT struct {
	handler http.Handler
}

func (rt *missingDocInProcRT) RoundTrip(req *http.Request) (*http.Response, error) {
	pr, pw := io.Pipe()
	rw := &missingDocPipeRW{
		header: make(http.Header),
		ready:  make(chan struct{}),
		pw:     pw,
	}
	rctx, cancel := context.WithCancel(req.Context())
	sreq := req.Clone(rctx)
	if sreq.Body == nil {
		sreq.Body = http.NoBody
	}
	sreq.RequestURI = sreq.URL.RequestURI()
	go func() {
		defer rw.finish()
		defer cancel()
		rt.handler.ServeHTTP(rw, sreq)
	}()
	select {
	case <-rw.ready:
		rw.mu.Lock()
		st, hdr := rw.status, rw.snapHeader
		rw.mu.Unlock()
		return &http.Response{
			StatusCode: st,
			Status:     fmt.Sprintf("%d %s", st, http.StatusText(st)),
			Proto:      "HTTP/1.1",
			ProtoMajor: 1,
			ProtoMinor: 1,
			Header:     hdr,
			Body:       &missingDocPipeBody{PipeReader: pr, cancel: cancel},
			Request:    req,
		}, nil
	case <-req.Context().Done():
		cancel()
		_ = pr.Close()
		return nil, req.Context().Err()
	}
}

// missingDocRow is one live document in the in-memory Postgres projection.
type missingDocRow struct {
	path  string
	data  map[string]any
	types map[string]string
	seq   uint64
	ts    time.Time
}

// missingDocMemPG serves the Postgres wire protocol over net.Pipe so
// projection.Store works without Postgres or TCP sockets.
type missingDocMemPG struct {
	mu        sync.Mutex
	docs      map[string]missingDocRow
	getCounts map[string]int
	applied   uint64
}

func newMissingDocMemPG(t *testing.T) (*missingDocMemPG, *projection.Store) {
	t.Helper()
	s := &missingDocMemPG{
		docs:      map[string]missingDocRow{},
		getCounts: map[string]int{},
	}
	cfg, err := pgxpool.ParseConfig("postgres://test@127.0.0.1/test?sslmode=disable&default_query_exec_mode=simple_protocol")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	cfg.ConnConfig.DialFunc = func(context.Context, string, string) (net.Conn, error) {
		client, peer := net.Pipe()
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { _ = peer.Close() }()
			s.serve(peer)
		}()
		return client, nil
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		wg.Wait()
	})
	return s, &projection.Store{Pool: pool}
}

func (s *missingDocMemPG) gets(docPath string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.getCounts[docPath]
}

func (s *missingDocMemPG) applyEvent(docPath string, seq uint64, typ string, dd event.DocumentData, ts time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if typ == event.DocumentDeleted || typ == event.DocumentErased || dd.New == nil {
		delete(s.docs, docPath)
	} else {
		s.docs[docPath] = missingDocRow{
			path:  docPath,
			data:  dd.New,
			types: dd.Types,
			seq:   seq,
			ts:    ts,
		}
	}
	if seq > s.applied {
		s.applied = seq
	}
}

func (s *missingDocMemPG) serve(c net.Conn) {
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

var (
	missingDocSQLPathRe     = regexp.MustCompile(`WHERE\s+path\s*=\s*'((?:[^']|'')*)'`)
	missingDocSQLCollRe     = regexp.MustCompile(`collection\s*=\s*'((?:[^']|'')*)'`)
	missingDocSQLBoolTrueRe = regexp.MustCompile(`'\{"([a-z0-9_]+)":\s*true\}'`)
)

func missingDocUnquoteSQL(s string) string {
	return strings.ReplaceAll(s, "''", "'")
}

func (s *missingDocMemPG) handle(be *pgproto3.Backend, q string, tx byte) byte {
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
		if strings.Contains(q, "projection_shard_applied") {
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
	case strings.Contains(q, "FROM documents") && strings.Contains(q, "deleted,"):
		// Store.Get: SELECT path, data, seq, deleted, create_time, update_time, types FROM documents WHERE path = $1
		var docPath string
		if m := missingDocSQLPathRe.FindStringSubmatch(q); m != nil {
			docPath = missingDocUnquoteSQL(m[1])
		}
		s.mu.Lock()
		s.getCounts[docPath]++
		d, ok := s.docs[docPath]
		s.mu.Unlock()
		be.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
			{Name: []byte("path"), DataTypeOID: 25, DataTypeSize: -1},
			{Name: []byte("data"), DataTypeOID: 3802, DataTypeSize: -1},
			{Name: []byte("seq"), DataTypeOID: 20, DataTypeSize: 8},
			{Name: []byte("deleted"), DataTypeOID: 16, DataTypeSize: 1},
			{Name: []byte("create_time"), DataTypeOID: 1184, DataTypeSize: 8},
			{Name: []byte("update_time"), DataTypeOID: 1184, DataTypeSize: 8},
			{Name: []byte("types"), DataTypeOID: 3802, DataTypeSize: -1},
		}})
		count := 0
		if ok {
			raw, _ := json.Marshal(d.data)
			var rawTypes []byte
			if len(d.types) > 0 {
				rawTypes, _ = json.Marshal(d.types)
			}
			ts := d.ts.UTC().Format("2006-01-02 15:04:05.999999+00")
			be.Send(&pgproto3.DataRow{Values: [][]byte{
				[]byte(d.path), raw, []byte(strconv.FormatUint(d.seq, 10)), []byte("f"), []byte(ts), []byte(ts), rawTypes,
			}})
			count = 1
		}
		be.Send(&pgproto3.CommandComplete{CommandTag: []byte(fmt.Sprintf("SELECT %d", count))})
		be.Send(&pgproto3.ReadyForQuery{TxStatus: tx})
		return tx
	case strings.Contains(q, "FROM documents"):
		// Store.Query
		var wantColl string
		if m := missingDocSQLCollRe.FindStringSubmatch(q); m != nil {
			wantColl = missingDocUnquoteSQL(m[1])
		}
		var wantBoolField string
		if m := missingDocSQLBoolTrueRe.FindStringSubmatch(q); m != nil {
			wantBoolField = m[1]
		}
		s.mu.Lock()
		var matched []missingDocRow
		for _, d := range s.docs {
			if wantColl != "" && path.Dir(d.path) != wantColl {
				continue
			}
			if wantBoolField != "" {
				if v, ok := d.data[wantBoolField].(bool); !ok || !v {
					continue
				}
			}
			matched = append(matched, d)
		}
		s.mu.Unlock()
		slices.SortFunc(matched, func(a, b missingDocRow) int { return strings.Compare(a.path, b.path) })
		if _, raw, ok := strings.Cut(q, " LIMIT "); ok {
			if n, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && n > 0 && n < len(matched) {
				matched = matched[:n]
			}
		}
		be.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
			{Name: []byte("path"), DataTypeOID: 25, DataTypeSize: -1},
			{Name: []byte("data"), DataTypeOID: 3802, DataTypeSize: -1},
			{Name: []byte("seq"), DataTypeOID: 20, DataTypeSize: 8},
			{Name: []byte("create_time"), DataTypeOID: 1184, DataTypeSize: 8},
			{Name: []byte("update_time"), DataTypeOID: 1184, DataTypeSize: 8},
			{Name: []byte("types"), DataTypeOID: 3802, DataTypeSize: -1},
		}})
		for _, d := range matched {
			raw, _ := json.Marshal(d.data)
			var rawTypes []byte
			if len(d.types) > 0 {
				rawTypes, _ = json.Marshal(d.types)
			}
			ts := d.ts.UTC().Format("2006-01-02 15:04:05.999999+00")
			be.Send(&pgproto3.DataRow{Values: [][]byte{
				[]byte(d.path), raw, []byte(strconv.FormatUint(d.seq, 10)), []byte(ts), []byte(ts), rawTypes,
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

// missingDocVerifier verifies unsigned test tokens in the same shape as
// flyerbase-emulator -firestore-ruleset (for imported rules) or plain Cedar.
type missingDocVerifier struct {
	imported   bool
	ownerToken string
}

func (v missingDocVerifier) Verify(_ context.Context, token string) (json.RawMessage, error) {
	if v.ownerToken != "" && token == v.ownerToken {
		return json.RawMessage(`{"sub":"firebase-admin","kind":"workload"}`), nil
	}
	payload := token
	if parts := strings.Split(token, "."); len(parts) == 3 {
		payload = parts[1]
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(payload, "="))
	if err != nil || !json.Valid(raw) {
		return nil, errors.New("not a JWT")
	}
	if !v.imported {
		return raw, nil
	}
	var claims map[string]any
	if err := json.Unmarshal(raw, &claims); err != nil {
		return nil, err
	}
	if kind, _ := claims["kind"].(string); !strings.Contains(token, ".") && (kind == "workload" || kind == "agent") {
		return raw, nil
	}
	uid, _ := claims["sub"].(string)
	if uid == "" {
		uid, _ = claims["user_id"].(string)
	}
	out := map[string]any{
		"sub":          uid,
		"firebase_uid": uid,
		"token":        claims,
	}
	if roles, ok := claims["roles"]; ok {
		out["roles"] = roles
	}
	return json.Marshal(out)
}

func missingDocUserJWT(uid string, extra map[string]any) string {
	claims := map[string]any{"sub": uid, "user_id": uid}
	for k, v := range extra {
		claims[k] = v
	}
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	body, _ := json.Marshal(claims)
	return hdr + "." + base64.RawURLEncoding.EncodeToString(body) + "."
}

func missingDocWorkloadToken(id string) string {
	raw, _ := json.Marshal(map[string]any{"sub": id, "kind": "workload"})
	return base64.RawURLEncoding.EncodeToString(raw)
}

func missingDocAuthCtx(ctx context.Context, tok string) context.Context {
	if tok == "" {
		return ctx
	}
	return metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer "+tok))
}

type missingDocStackOpts struct {
	rulesLines  []string // Firestore rules match blocks (imported ruleset)
	noWorkloads bool     // import with Workloads: false
	cedarTypes  map[string]string
	cedarSchema string
	cedarPolicy string
	emulator    bool
	ownerToken  string
}

type missingDocStack struct {
	t           *testing.T
	scope       subject.Scope
	js          jetstream.JetStream
	log         *commitlog.Log
	pg          *missingDocMemPG
	api         *dataapi.API
	gwMu        sync.Mutex
	gw          *realtime.Gateway
	onListen    func()
	reqMu       sync.Mutex
	httpDocGets map[string]int
	httpListens map[string]int
	rtClient    *http.Client
	fsHTTP      *http.Client
	grpc        pb.FirestoreClient
	dataHTTP    *http.Client
	wsClient    *http.Client
}

func newMissingDocStack(t *testing.T, opts missingDocStackOpts) *missingDocStack {
	t.Helper()
	ns, err := server.NewServer(&server.Options{
		DontListen: true,
		JetStream:  true,
		StoreDir:   t.TempDir(),
		NoLog:      true,
		NoSigs:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	go ns.Start()
	t.Cleanup(ns.Shutdown)
	if !ns.ReadyForConnections(10 * time.Second) {
		t.Fatal("in-process NATS not ready")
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

	sc := subject.Scope{Project: "acme", Env: "dev", Database: "default"}
	l := &commitlog.Log{JS: js, Scope: sc}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}

	pg, store := newMissingDocMemPG(t)

	// Materialize commit log events into the in-memory Postgres projection.
	allDocs, err := sc.DocumentPattern("{path=**}")
	if err != nil {
		t.Fatal(err)
	}
	cons, err := js.CreateOrUpdateConsumer(ctx, sc.Stream(), jetstream.ConsumerConfig{
		DeliverPolicy: jetstream.DeliverAllPolicy,
		AckPolicy:     jetstream.AckExplicitPolicy,
		FilterSubject: allDocs,
	})
	if err != nil {
		t.Fatal(err)
	}
	cc, err := cons.Consume(func(msg jetstream.Msg) {
		meta, merr := msg.Metadata()
		if merr != nil {
			_ = msg.Ack()
			return
		}
		_, docPath, perr := subject.ParseDocument(msg.Subject())
		if perr != nil {
			_ = msg.Ack()
			return
		}
		var ev event.Event
		if uerr := json.Unmarshal(msg.Data(), &ev); uerr == nil {
			if dd, derr := ev.Document(); derr == nil {
				pg.applyEvent(docPath, meta.Sequence.Stream, ev.Type, dd, ev.Time)
			}
		}
		_ = msg.Ack()
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cc.Stop)

	imported := opts.cedarSchema == ""
	var eng *rules.Engine
	var manifest *firestore.Manifest
	if imported {
		src := "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n" +
			strings.Join(opts.rulesLines, "\n") + "\n  }\n}\n"
		topts := firestore.DefaultOptions()
		topts.Workloads = !opts.noWorkloads
		res, err := firestore.Translate(src, topts)
		if err != nil {
			t.Fatalf("Translate: %v\n%s", err, src)
		}
		if r := res.Report; len(r.Issues) > 0 || r.Translated != r.Allows {
			t.Fatalf("untranslated rules:\n%s\n%s", r.Markdown(), src)
		}
		dir := t.TempDir()
		if err := res.WriteDir(dir); err != nil {
			t.Fatal(err)
		}
		rs, err := rules.LoadDir(dir)
		if err != nil {
			t.Fatalf("LoadDir: %v", err)
		}
		manifest, err = firestore.LoadManifest(dir)
		if err != nil {
			t.Fatal(err)
		}
		eng = rules.New(rs)
		cols := map[string]string{}
		for _, typ := range manifest.Types {
			if typ.Collection != "" {
				cols[typ.Name] = typ.Collection
			}
		}
		eng.Loader = ruledata.Loader{Log: l, Collections: cols}
	} else {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "schema.cedarschema"), []byte(opts.cedarSchema), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "allow.cedar"), []byte(opts.cedarPolicy), 0o600); err != nil {
			t.Fatal(err)
		}
		rs, err := rules.LoadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		eng = rules.New(rs)
	}

	api := &dataapi.API{
		Log:            l,
		Store:          store,
		Rules:          eng,
		Firestore:      manifest,
		Types:          opts.cedarTypes,
		Source:         "//flyerbase/test-missing-doc",
		Verifier:       missingDocVerifier{imported: imported, ownerToken: opts.ownerToken},
		AllowUnindexed: true,
	}

	st := &missingDocStack{
		t:           t,
		scope:       sc,
		js:          js,
		log:         l,
		pg:          pg,
		api:         api,
		httpDocGets: map[string]int{},
		httpListens: map[string]int{},
	}
	st.gw = &realtime.Gateway{API: api, JS: js, Scope: sc, Heartbeat: time.Hour}

	dataHandler := api.Handler()
	backendHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v1/listen") || strings.HasPrefix(r.URL.Path, "/v1/connect") {
			if strings.HasPrefix(r.URL.Path, "/v1/listen") {
				if doc := strings.Trim(r.URL.Query().Get("doc"), "/"); doc != "" {
					st.reqMu.Lock()
					st.httpListens[doc]++
					st.reqMu.Unlock()
				}
			}
			st.gwMu.Lock()
			h := st.gw.Handler()
			hook := st.onListen
			st.onListen = nil
			st.gwMu.Unlock()
			if hook != nil && strings.HasPrefix(r.URL.Path, "/v1/listen") {
				hook()
			}
			h.ServeHTTP(w, r)
			return
		}
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/documents/") {
			doc := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/documents/"), "/")
			st.reqMu.Lock()
			st.httpDocGets[doc]++
			st.reqMu.Unlock()
		}
		dataHandler.ServeHTTP(w, r)
	})
	backendHTTP := &http.Client{Transport: &missingDocInProcRT{handler: backendHandler}}
	st.dataHTTP = &http.Client{Transport: &missingDocInProcRT{handler: dataHandler}}
	st.rtClient = backendHTTP

	fsSrv := firestoreapi.New(firestoreapi.Config{
		Flyerbase:  "http://inproc.flyerbase",
		Realtime:   "http://inproc.flyerbase",
		Emulator:   opts.emulator,
		OwnerToken: opts.ownerToken,
		HTTP:       backendHTTP,
	})
	st.fsHTTP = &http.Client{Transport: &missingDocInProcRT{handler: fsSrv.HTTPHandler()}}

	grpcLis := bufconn.Listen(1 << 20)
	g := grpc.NewServer(firestoreapi.ServerOptions()...)
	fsSrv.Register(g)
	go func() { _ = g.Serve(grpcLis) }()

	conn, err := grpc.NewClient(
		"passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return grpcLis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatal(err)
	}
	st.grpc = pb.NewFirestoreClient(conn)

	// The WebSocket server is on a real port. When it takes a connection over, net/http
	// sets a deadline and takes it back, and a bufconn can forget the second one.
	wsLis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	wsSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st.gwMu.Lock()
		h := st.gw.Handler()
		st.gwMu.Unlock()
		h.ServeHTTP(w, r)
	})}
	go func() { _ = wsSrv.Serve(wsLis) }()
	wsTr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "tcp", wsLis.Addr().String())
		},
	}
	st.wsClient = &http.Client{Transport: wsTr}

	t.Cleanup(func() {
		_ = conn.Close()
		g.Stop()
		_ = grpcLis.Close()
		wsTr.CloseIdleConnections()
		_ = wsSrv.Close()
		_ = wsLis.Close()
		st.gwMu.Lock()
		gw := st.gw
		st.gwMu.Unlock()
		gw.Close()
	})
	return st
}

func (s *missingDocStack) docGets(docPath string) (pgGets, httpGets int) {
	s.reqMu.Lock()
	httpGets = s.httpDocGets[docPath]
	s.reqMu.Unlock()
	return s.pg.gets(docPath), httpGets
}

func (s *missingDocStack) listenCount(docPath string) int {
	s.reqMu.Lock()
	defer s.reqMu.Unlock()
	return s.httpListens[docPath]
}

// assertNoReconnect verifies that a refusal on a healthy listener ended the
// target immediately without reconnecting /v1/listen.
func (s *missingDocStack) assertNoReconnect(t *testing.T, label, docPath string, before, maxDelta int) {
	t.Helper()
	if got := s.listenCount(docPath) - before; got > maxDelta {
		t.Fatalf("%s: opened %d /v1/listen streams (max %d); listener retried instead of ending on refusal", label, got, maxDelta)
	}
}

// assertNoPolling verifies that an open Firestore document listener does not
// repeatedly re-read the document while waiting idle or when unrelated writes
// advance the commit log.
func (s *missingDocStack) assertNoPolling(t *testing.T, label, docPath, noiseColl string) {
	t.Helper()
	pg0, http0 := s.docGets(docPath)
	time.Sleep(125 * time.Millisecond)
	if noiseColl != "" {
		s.serverPut(noiseColl+"/"+missingDocRandID(), map[string]any{"noise": true})
	}
	time.Sleep(125 * time.Millisecond)
	pg1, http1 := s.docGets(docPath)
	if pg1 > pg0 || http1 > http0 {
		t.Fatalf("%s: listener re-read %s while waiting (projection gets %d->%d, HTTP GETs %d->%d)",
			label, docPath, pg0, pg1, http0, http1)
	}
}

// swapGateway ends the current realtime gateway (causing open SSE streams to
// receive "expired") and installs a fresh gateway for subsequent reconnects.
// beforeNext runs on the first reconnect request before the new gateway serves
// it; the returned channel closes once that reconnect request has arrived.
func (s *missingDocStack) swapGateway(beforeNext func()) <-chan struct{} {
	s.t.Helper()
	arrived := make(chan struct{})
	s.gwMu.Lock()
	old := s.gw
	next := &realtime.Gateway{API: s.api, JS: s.js, Scope: s.scope, Heartbeat: time.Hour}
	s.gw = next
	s.onListen = func() {
		if beforeNext != nil {
			beforeNext()
		}
		close(arrived)
	}
	s.gwMu.Unlock()
	old.Close()
	return arrived
}

func (s *missingDocStack) serverPut(docPath string, data map[string]any) {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(s.t.Context(), 10*time.Second)
	defer cancel()
	ev, err := event.New(event.DocumentCreated, "documents/"+docPath, event.Origin{
		Source:   "//test",
		AuthType: event.AuthSystem,
	}, event.DocumentData{New: data})
	if err != nil {
		s.t.Fatal(err)
	}
	seq, err := s.log.Append(ctx, docPath, commitlog.Any, ev)
	if err != nil {
		s.t.Fatal(err)
	}
	if err := s.api.Store.WaitFor(ctx, seq, 5*time.Second); err != nil {
		s.t.Fatal(err)
	}
}

func (s *missingDocStack) serverUpdate(docPath string, data map[string]any) {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(s.t.Context(), 10*time.Second)
	defer cancel()
	ev, err := event.New(event.DocumentUpdated, "documents/"+docPath, event.Origin{
		Source:   "//test",
		AuthType: event.AuthSystem,
	}, event.DocumentData{New: data})
	if err != nil {
		s.t.Fatal(err)
	}
	seq, err := s.log.Append(ctx, docPath, commitlog.Any, ev)
	if err != nil {
		s.t.Fatal(err)
	}
	if err := s.api.Store.WaitFor(ctx, seq, 5*time.Second); err != nil {
		s.t.Fatal(err)
	}
}

func (s *missingDocStack) serverDelete(docPath string) {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(s.t.Context(), 10*time.Second)
	defer cancel()
	ev, err := event.New(event.DocumentDeleted, "documents/"+docPath, event.Origin{
		Source:   "//test",
		AuthType: event.AuthSystem,
	}, event.DocumentData{})
	if err != nil {
		s.t.Fatal(err)
	}
	seq, err := s.log.Append(ctx, docPath, commitlog.Any, ev)
	if err != nil {
		s.t.Fatal(err)
	}
	if err := s.api.Store.WaitFor(ctx, seq, 5*time.Second); err != nil {
		s.t.Fatal(err)
	}
}

// missingDocGRPCStream wraps a gRPC Listen stream with non-blocking receive and
// per-target matching helpers.
type missingDocGRPCStream struct {
	t      *testing.T
	st     pb.Firestore_ListenClient
	cancel context.CancelFunc
	ch     chan missingDocRecv
}

type missingDocRecv struct {
	resp *pb.ListenResponse
	err  error
}

func (s *missingDocStack) openGRPC(t *testing.T, tok string) *missingDocGRPCStream {
	t.Helper()
	ctx, cancel := context.WithTimeout(missingDocAuthCtx(t.Context(), tok), 15*time.Second)
	st, err := s.grpc.Listen(ctx)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	w := &missingDocGRPCStream{
		t:      t,
		st:     st,
		cancel: cancel,
		ch:     make(chan missingDocRecv, 128),
	}
	go func() {
		defer close(w.ch)
		for {
			r, err := st.Recv()
			w.ch <- missingDocRecv{resp: r, err: err}
			if err != nil {
				return
			}
		}
	}()
	t.Cleanup(cancel)
	return w
}

func (w *missingDocGRPCStream) addDoc(id int32, docPath string, resume []byte) {
	w.t.Helper()
	t := &pb.Target{
		TargetId: id,
		TargetType: &pb.Target_Documents{Documents: &pb.Target_DocumentsTarget{
			Documents: []string{missingDocTestRoot + "/" + docPath},
		}},
	}
	if len(resume) > 0 {
		t.ResumeType = &pb.Target_ResumeToken{ResumeToken: resume}
	}
	if err := w.st.Send(&pb.ListenRequest{
		Database:     missingDocTestDB,
		TargetChange: &pb.ListenRequest_AddTarget{AddTarget: t},
	}); err != nil {
		w.t.Fatal(err)
	}
}

func (w *missingDocGRPCStream) addQuery(id int32, coll string, limit int32) {
	w.t.Helper()
	sq := &pb.StructuredQuery{
		From: []*pb.StructuredQuery_CollectionSelector{{CollectionId: coll}},
	}
	if limit > 0 {
		sq.Limit = wrapperspb.Int32(limit)
	}
	t := &pb.Target{
		TargetId: id,
		TargetType: &pb.Target_Query{Query: &pb.Target_QueryTarget{
			Parent:    missingDocTestRoot,
			QueryType: &pb.Target_QueryTarget_StructuredQuery{StructuredQuery: sq},
		}},
	}
	if err := w.st.Send(&pb.ListenRequest{
		Database:     missingDocTestDB,
		TargetChange: &pb.ListenRequest_AddTarget{AddTarget: t},
	}); err != nil {
		w.t.Fatal(err)
	}
}

func (w *missingDocGRPCStream) next() *pb.ListenResponse {
	w.t.Helper()
	select {
	case m, ok := <-w.ch:
		if !ok {
			w.t.Fatal("gRPC listen stream closed unexpectedly")
		}
		if m.err != nil {
			w.t.Fatalf("gRPC listen stream error: %v", m.err)
		}
		return m.resp
	case <-time.After(3 * time.Second):
		w.t.Fatal("timed out waiting for gRPC ListenResponse")
		return nil
	}
}

func (w *missingDocGRPCStream) until(pred func(*pb.ListenResponse) bool) []*pb.ListenResponse {
	w.t.Helper()
	var got []*pb.ListenResponse
	for {
		r := w.next()
		got = append(got, r)
		if pred(r) {
			return got
		}
	}
}

func missingDocIsCurrent(id int32) func(*pb.ListenResponse) bool {
	return func(r *pb.ListenResponse) bool {
		tc := r.GetTargetChange()
		return tc.GetTargetChangeType() == pb.TargetChange_CURRENT && slices.Contains(tc.GetTargetIds(), id)
	}
}

func missingDocIsRemove(id int32) func(*pb.ListenResponse) bool {
	return func(r *pb.ListenResponse) bool {
		tc := r.GetTargetChange()
		return tc.GetTargetChangeType() == pb.TargetChange_REMOVE && slices.Contains(tc.GetTargetIds(), id)
	}
}

func missingDocIsCurrentOrRemove(id int32) func(*pb.ListenResponse) bool {
	return func(r *pb.ListenResponse) bool {
		return missingDocIsCurrent(id)(r) || missingDocIsRemove(id)(r)
	}
}

func missingDocAssertDenied(t *testing.T, label string, id int32, rs []*pb.ListenResponse) {
	t.Helper()
	var removed *pb.TargetChange
	for _, r := range rs {
		if dc := r.GetDocumentChange(); dc != nil && slices.Contains(dc.GetTargetIds(), id) {
			t.Errorf("%s: received unexpected DocumentChange before denial: %v", label, dc.GetDocument().GetName())
		}
		if dd := r.GetDocumentDelete(); dd != nil && slices.Contains(dd.GetRemovedTargetIds(), id) {
			t.Errorf("%s: received unexpected DocumentDelete before denial: %v", label, dd.GetDocument())
		}
		if tc := r.GetTargetChange(); tc != nil && slices.Contains(tc.GetTargetIds(), id) {
			switch tc.GetTargetChangeType() {
			case pb.TargetChange_CURRENT:
				t.Errorf("%s: target became CURRENT instead of permission-denied", label)
			case pb.TargetChange_REMOVE:
				removed = tc
			}
		}
	}
	if removed == nil {
		t.Fatalf("%s: no REMOVE received", label)
	}
	if got := codes.Code(removed.GetCause().GetCode()); got != codes.PermissionDenied {
		t.Fatalf("%s: REMOVE cause code = %v (%q), want PermissionDenied", label, got, removed.GetCause().GetMessage())
	}
}

// missingDocWCSession drives a browser WebChannel Listen session in process.
type missingDocWCSession struct {
	t      *testing.T
	http   *http.Client
	sid    string
	rid    int
	ofs    int
	cancel context.CancelFunc
	ch     chan missingDocWCMsg
}

type missingDocWCMsg struct {
	resp   *pb.ListenResponse
	closed bool
	err    error
}

const missingDocWCChannel = "http://inproc.firestore/google.firestore.v1.Firestore/Listen/channel"

var missingDocWCSIDRe = regexp.MustCompile(`\["c","([^"]+)"`)

func missingDocWCTargetJSON(id int32, docPath string, resume []byte) string {
	target := map[string]any{
		"documents": map[string]any{"documents": []string{missingDocTestRoot + "/" + docPath}},
		"targetId":  id,
	}
	if len(resume) > 0 {
		target["resumeToken"] = base64.StdEncoding.EncodeToString(resume)
	}
	b, _ := json.Marshal(map[string]any{
		"database":  missingDocTestDB,
		"addTarget": target,
	})
	return string(b)
}

func (s *missingDocStack) openWebChannel(t *testing.T, tok string, id int32, docPath string, resume []byte) *missingDocWCSession {
	t.Helper()
	form := url.Values{
		"count":         {"1"},
		"ofs":           {"0"},
		"req0___data__": {missingDocWCTargetJSON(id, docPath, resume)},
	}
	if tok != "" {
		form.Set("headers", "Authorization:Bearer "+tok+"\r\n")
	}
	q := url.Values{"VER": {"8"}, "RID": {"1"}, "CVER": {"22"}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, missingDocWCChannel+"?"+q.Encode(), strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := s.fsHTTP.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	m := missingDocWCSIDRe.FindSubmatch(body)
	if res.StatusCode != http.StatusOK || m == nil {
		t.Fatalf("WebChannel open: %d %s", res.StatusCode, body)
	}
	sid := string(m[1])

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	bcQ := url.Values{"VER": {"8"}, "RID": {"rpc"}, "SID": {sid}, "AID": {"0"}, "TYPE": {"xmlhttp"}}
	bcReq, err := http.NewRequestWithContext(ctx, http.MethodGet, missingDocWCChannel+"?"+bcQ.Encode(), nil)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	bcRes, err := s.fsHTTP.Do(bcReq)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if bcRes.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(bcRes.Body)
		_ = bcRes.Body.Close()
		cancel()
		t.Fatalf("WebChannel back channel: %d %s", bcRes.StatusCode, b)
	}
	ws := &missingDocWCSession{
		t:      t,
		http:   s.fsHTTP,
		sid:    sid,
		rid:    1,
		ofs:    1,
		cancel: cancel,
		ch:     make(chan missingDocWCMsg, 128),
	}
	go func() {
		defer close(ws.ch)
		defer func() { _ = bcRes.Body.Close() }()
		rd := bufio.NewReader(bcRes.Body)
		for {
			line, err := rd.ReadString('\n')
			if err != nil {
				if !errors.Is(err, io.EOF) && ctx.Err() == nil {
					ws.ch <- missingDocWCMsg{err: err}
				}
				return
			}
			n, err := strconv.Atoi(strings.TrimSpace(line))
			if err != nil {
				ws.ch <- missingDocWCMsg{err: fmt.Errorf("bad WebChannel chunk length %q: %w", line, err)}
				return
			}
			chunk := make([]byte, n)
			if _, err := io.ReadFull(rd, chunk); err != nil {
				if ctx.Err() == nil {
					ws.ch <- missingDocWCMsg{err: err}
				}
				return
			}
			var arrs [][]json.RawMessage
			if err := json.Unmarshal(chunk, &arrs); err != nil {
				ws.ch <- missingDocWCMsg{err: fmt.Errorf("bad WebChannel chunk %s: %w", chunk, err)}
				return
			}
			for _, pair := range arrs {
				if len(pair) != 2 {
					continue
				}
				var elems []json.RawMessage
				if err := json.Unmarshal(pair[1], &elems); err != nil {
					continue
				}
				for _, el := range elems {
					var ctrl string
					if json.Unmarshal(el, &ctrl) == nil {
						if ctrl == "close" {
							ws.ch <- missingDocWCMsg{closed: true}
						}
						continue
					}
					var resp pb.ListenResponse
					if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(el, &resp); err == nil {
						ws.ch <- missingDocWCMsg{resp: &resp}
					}
				}
			}
		}
	}()
	t.Cleanup(ws.terminate)
	return ws
}

func (wc *missingDocWCSession) addDoc(id int32, docPath string, resume []byte) {
	wc.t.Helper()
	wc.rid++
	form := url.Values{
		"count":         {"1"},
		"ofs":           {strconv.Itoa(wc.ofs)},
		"req0___data__": {missingDocWCTargetJSON(id, docPath, resume)},
	}
	wc.ofs++
	q := url.Values{"VER": {"8"}, "RID": {strconv.Itoa(wc.rid)}, "CVER": {"22"}, "SID": {wc.sid}}
	req, err := http.NewRequestWithContext(wc.t.Context(), http.MethodPost, missingDocWCChannel+"?"+q.Encode(), strings.NewReader(form.Encode()))
	if err != nil {
		wc.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := wc.http.Do(req)
	if err != nil {
		wc.t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK {
		wc.t.Fatalf("WebChannel addTarget: %d %s", res.StatusCode, body)
	}
}

func (wc *missingDocWCSession) terminate() {
	wc.cancel()
	q := url.Values{"VER": {"8"}, "SID": {wc.sid}, "TYPE": {"terminate"}}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, missingDocWCChannel+"?"+q.Encode(), nil)
	if err == nil {
		if res, err := wc.http.Do(req); err == nil {
			_ = res.Body.Close()
		}
	}
}

func (wc *missingDocWCSession) until(pred func(*pb.ListenResponse) bool) []*pb.ListenResponse {
	wc.t.Helper()
	var got []*pb.ListenResponse
	for {
		select {
		case m, ok := <-wc.ch:
			if !ok {
				wc.t.Fatalf("WebChannel back channel closed after %d responses", len(got))
			}
			if m.err != nil {
				wc.t.Fatalf("WebChannel error: %v", m.err)
			}
			if m.closed {
				wc.t.Fatalf("WebChannel session closed unexpectedly after %d responses", len(got))
			}
			if m.resp == nil {
				continue
			}
			got = append(got, m.resp)
			if pred(m.resp) {
				return got
			}
		case <-time.After(3 * time.Second):
			wc.t.Fatalf("timed out waiting for WebChannel response (got %d)", len(got))
		}
	}
}

// TestMissingDocListenDemo shows how a Firestore single-document listener asks
// imported rules about a missing document, an update that becomes refused, and
// a delete.
func TestMissingDocListenDemo(t *testing.T) {
	s := newMissingDocStack(t, missingDocStackOpts{
		rulesLines: []string{
			`match /notes/{id} { allow read: if resource.data.open == true; }`,
			`match /drafts/{id} { allow read: if resource == null || resource.data.open == true; }`,
		},
	})
	s.serverPut("notes/pub", map[string]any{"open": true})

	// 1. Guest listens to missing notes/secret (rules refuse resource == null).
	fmt.Println("> listen notes/secret (guest, missing)")
	w1 := s.openGRPC(t, "")
	w1.addDoc(1, "notes/secret", nil)
	rs1 := w1.until(missingDocIsCurrentOrRemove(1))
	last1 := rs1[len(rs1)-1].GetTargetChange()
	if last1.GetTargetChangeType() == pb.TargetChange_REMOVE && codes.Code(last1.GetCause().GetCode()) == codes.PermissionDenied {
		fmt.Println("  permission-denied")
	} else {
		fmt.Println("  CURRENT (doesn't exist)")
		t.Errorf("notes/secret (missing, guest): got %v, want permission-denied", last1)
	}
	w1.cancel()

	// 2. Guest listens to missing drafts/d1 (rules allow resource == null).
	fmt.Println("> listen drafts/d1 (guest, missing)")
	w2 := s.openGRPC(t, "")
	w2.addDoc(2, "drafts/d1", nil)
	rs2 := w2.until(missingDocIsCurrentOrRemove(2))
	if rs2[len(rs2)-1].GetTargetChange().GetTargetChangeType() != pb.TargetChange_CURRENT {
		fmt.Println("  permission-denied")
		t.Fatalf("drafts/d1 (missing, guest): got %v, want CURRENT", rs2[len(rs2)-1])
	}
	fmt.Println("  CURRENT (doesn't exist)")

	fmt.Println(`> create drafts/d1 {"open":true}`)
	s.serverPut("drafts/d1", map[string]any{"open": true})
	rs2Create := w2.until(func(r *pb.ListenResponse) bool {
		return r.GetDocumentChange() != nil || missingDocIsRemove(2)(r)
	})
	if dc := rs2Create[len(rs2Create)-1].GetDocumentChange(); dc == nil || !dc.GetDocument().GetFields()["open"].GetBooleanValue() {
		t.Fatalf("drafts/d1 create: got %v, want DocumentChange open=true", rs2Create[len(rs2Create)-1])
	}
	fmt.Println("  document drafts/d1 (open=true)")

	fmt.Println("> delete drafts/d1")
	s.serverDelete("drafts/d1")
	rs2Del := w2.until(func(r *pb.ListenResponse) bool {
		return r.GetDocumentDelete() != nil || missingDocIsRemove(2)(r)
	})
	if rs2Del[len(rs2Del)-1].GetDocumentDelete() == nil {
		fmt.Println("  permission-denied")
		t.Fatalf("drafts/d1 delete: got %v, want DocumentDelete", rs2Del[len(rs2Del)-1])
	}
	fmt.Println("  deleted drafts/d1")
	w2.cancel()

	// 3. Guest listens to existing notes/pub, then it is changed to a refused value.
	fmt.Println("> listen notes/pub (guest, existing)")
	beforeUpd := s.listenCount("notes/pub")
	w3 := s.openGRPC(t, "")
	w3.addDoc(3, "notes/pub", nil)
	rs3 := w3.until(missingDocIsCurrentOrRemove(3))
	sawPub := false
	for _, r := range rs3 {
		if r.GetDocumentChange().GetDocument().GetFields()["open"].GetBooleanValue() {
			sawPub = true
		}
	}
	if !sawPub {
		t.Fatalf("notes/pub initial: never saw document: %v", rs3)
	}
	fmt.Println("  document notes/pub (open=true)")

	fmt.Println(`> update notes/pub {"open":false}`)
	s.serverUpdate("notes/pub", map[string]any{"open": false})
	rs3Upd := w3.until(func(r *pb.ListenResponse) bool {
		return r.GetDocumentDelete() != nil || missingDocIsRemove(3)(r)
	})
	last3Upd := rs3Upd[len(rs3Upd)-1]
	if tc := last3Upd.GetTargetChange(); tc != nil && tc.GetTargetChangeType() == pb.TargetChange_REMOVE && codes.Code(tc.GetCause().GetCode()) == codes.PermissionDenied {
		fmt.Println("  permission-denied")
		s.assertNoReconnect(t, "demo notes/pub update refused", "notes/pub", beforeUpd, 1)
	} else {
		fmt.Println("  deleted notes/pub")
		t.Errorf("notes/pub update refused: got %v, want permission-denied", last3Upd)
	}
	w3.cancel()

	// 4. Guest listens to reopened notes/pub, then it is deleted (rules refuse resource == null).
	s.serverUpdate("notes/pub", map[string]any{"open": true})
	beforeDel := s.listenCount("notes/pub")
	w4 := s.openGRPC(t, "")
	w4.addDoc(4, "notes/pub", nil)
	w4.until(missingDocIsCurrent(4))

	fmt.Println("> delete notes/pub")
	s.serverDelete("notes/pub")
	rs4Del := w4.until(func(r *pb.ListenResponse) bool {
		return r.GetDocumentDelete() != nil || missingDocIsRemove(4)(r)
	})
	last4 := rs4Del[len(rs4Del)-1]
	if tc := last4.GetTargetChange(); tc != nil && tc.GetTargetChangeType() == pb.TargetChange_REMOVE && codes.Code(tc.GetCause().GetCode()) == codes.PermissionDenied {
		fmt.Println("  permission-denied")
		s.assertNoReconnect(t, "demo notes/pub delete refused", "notes/pub", beforeDel, 1)
	} else {
		fmt.Println("  deleted notes/pub")
		t.Errorf("notes/pub delete: got %v, want permission-denied", last4)
	}
	w4.cancel()
}

// TestMissingDocListenInitialRules checks initial single-document listens over
// gRPC against imported rules with resource == null, including unmatched paths,
// get vs list separation, wildcards, claims, cross-document exists(), empty
// documents, and absence of timer-based polling reads while waiting.
func TestMissingDocListenInitialRules(t *testing.T) {
	openColl := missingDocRandID()
	nullOrOpenColl := missingDocRandID()
	onlyNullColl := missingDocRandID()
	notNullColl := missingDocRandID()
	listOnlyColl := missingDocRandID()
	profColl := missingDocRandID()
	orgColl := missingDocRandID()
	itemSub := missingDocRandID()
	gatedColl := missingDocRandID()
	grantColl := missingDocRandID()
	unmatchedColl := missingDocRandID()
	unmatchedSub := missingDocRandID()
	anyColl := missingDocRandID()
	flagField := missingDocRandID()

	alice := missingDocRandID()
	bob := missingDocRandID()
	orgID := missingDocRandID()
	otherOrg := missingDocRandID()

	s := newMissingDocStack(t, missingDocStackOpts{
		rulesLines: []string{
			fmt.Sprintf(`match /%s/{id} { allow read: if resource.data.%s == true; }`, openColl, flagField),
			fmt.Sprintf(`match /%s/{id} { allow read: if resource == null || resource.data.%s == true; }`, nullOrOpenColl, flagField),
			fmt.Sprintf(`match /%s/{id} { allow get: if resource == null && request.auth != null; }`, onlyNullColl),
			fmt.Sprintf(`match /%s/{id} { allow get: if resource != null; }`, notNullColl),
			fmt.Sprintf(`match /%s/{id} { allow list: if true; }`, listOnlyColl),
			fmt.Sprintf(`match /%s/{id} { allow get: if true; }`, anyColl),
			fmt.Sprintf(`match /%s/{uid} { allow read: if request.auth != null && request.auth.uid == uid; }`, profColl),
			fmt.Sprintf(`match /%s/{org}/%s/{id} { allow get: if request.auth != null && request.auth.token.org == org; }`, orgColl, itemSub),
			fmt.Sprintf(`match /%s/{id} { allow get: if request.auth != null && exists(/databases/$(database)/documents/%s/$(request.auth.uid)); }`, gatedColl, grantColl),
			fmt.Sprintf(`match /%s/{id} { allow read: if false; }`, grantColl),
		},
	})
	s.serverPut(grantColl+"/"+alice, map[string]any{"ok": true})

	aliceTok := missingDocUserJWT(alice, map[string]any{"org": orgID})
	bobTok := missingDocUserJWT(bob, map[string]any{"org": otherOrg})

	// Cases that MUST be refused with PermissionDenied on a missing document.
	refused := []struct {
		name string
		tok  string
		path string
	}{
		{"resource.data flag guest", "", openColl + "/" + missingDocRandID()},
		{"resource.data flag user", aliceTok, openColl + "/" + missingDocRandID()},
		{"resource != null user", aliceTok, notNullColl + "/" + missingDocRandID()},
		{"list only (no get)", aliceTok, listOnlyColl + "/" + missingDocRandID()},
		{"resource == null && auth != null guest", "", onlyNullColl + "/" + missingDocRandID()},
		{"wildcard uid mismatch", bobTok, profColl + "/" + alice},
		{"wildcard uid guest", "", profColl + "/" + alice},
		{"nested claim mismatch", bobTok, orgColl + "/" + orgID + "/" + itemSub + "/" + missingDocRandID()},
		{"exists() without grant", bobTok, gatedColl + "/" + missingDocRandID()},
		{"unmatched top-level guest", "", unmatchedColl + "/" + missingDocRandID()},
		{"unmatched top-level user", aliceTok, unmatchedColl + "/" + missingDocRandID()},
		{"unmatched subcollection under matched parent", aliceTok, nullOrOpenColl + "/" + missingDocRandID() + "/" + unmatchedSub + "/" + missingDocRandID()},
	}
	for _, tc := range refused {
		t.Run("refused/"+tc.name, func(t *testing.T) {
			before := s.listenCount(tc.path)
			w := s.openGRPC(t, tc.tok)
			defer w.cancel()
			w.addDoc(1, tc.path, nil)
			rs := w.until(missingDocIsCurrentOrRemove(1))
			missingDocAssertDenied(t, tc.name, 1, rs)
			s.assertNoReconnect(t, tc.name, tc.path, before, 1)
		})
	}

	// Cases that MUST be allowed on a missing document and report once created.
	allowed := []struct {
		name       string
		tok        string
		path       string
		createData map[string]any
		expectDoc  bool
	}{
		{"resource == null || flag guest", "", nullOrOpenColl + "/" + missingDocRandID(), map[string]any{flagField: true, "tag": "g"}, true},
		{"resource == null || flag user", aliceTok, nullOrOpenColl + "/" + missingDocRandID(), map[string]any{flagField: true, "tag": "u"}, true},
		{"allow get true guest", "", anyColl + "/" + missingDocRandID(), map[string]any{"k": "v"}, true},
		{"resource == null && auth != null user", aliceTok, onlyNullColl + "/" + missingDocRandID(), nil, false},
		{"wildcard uid match", aliceTok, profColl + "/" + alice, map[string]any{"nick": "al"}, true},
		{"nested claim match", aliceTok, orgColl + "/" + orgID + "/" + itemSub + "/" + missingDocRandID(), map[string]any{"v": 7}, true},
		{"exists() with grant", aliceTok, gatedColl + "/" + missingDocRandID(), map[string]any{"v": 9}, true},
	}
	for _, tc := range allowed {
		t.Run("allowed/"+tc.name, func(t *testing.T) {
			w := s.openGRPC(t, tc.tok)
			defer w.cancel()
			w.addDoc(1, tc.path, nil)
			rs := w.until(missingDocIsCurrentOrRemove(1))
			for _, r := range rs {
				if r.GetDocumentChange() != nil {
					t.Fatalf("%s: unexpected DocumentChange for missing doc: %v", tc.name, r)
				}
			}
			if !missingDocIsCurrent(1)(rs[len(rs)-1]) {
				t.Fatalf("%s: got %v, want CURRENT", tc.name, rs[len(rs)-1])
			}
			if tc.expectDoc {
				s.serverPut(tc.path, tc.createData)
				got := w.until(func(r *pb.ListenResponse) bool {
					return r.GetDocumentChange() != nil || missingDocIsRemove(1)(r)
				})
				dc := got[len(got)-1].GetDocumentChange()
				if dc == nil {
					t.Fatalf("%s: expected DocumentChange after create, got %v", tc.name, got[len(got)-1])
				}
				if dc.GetDocument().GetName() != missingDocTestRoot+"/"+tc.path {
					t.Fatalf("%s: got doc %q, want %q", tc.name, dc.GetDocument().GetName(), missingDocTestRoot+"/"+tc.path)
				}
			}
		})
	}

	// An existing empty document ({}) is not null under resource != null, while
	// deleting it transitions to resource == null and must be refused.
	t.Run("empty document satisfies resource != null until deleted", func(t *testing.T) {
		doc := notNullColl + "/" + missingDocRandID()
		s.serverPut(doc, map[string]any{})
		before := s.listenCount(doc)
		w := s.openGRPC(t, aliceTok)
		defer w.cancel()
		w.addDoc(1, doc, nil)
		rs := w.until(missingDocIsCurrentOrRemove(1))
		if !missingDocIsCurrent(1)(rs[len(rs)-1]) {
			t.Fatalf("empty existing doc: got %v, want CURRENT", rs[len(rs)-1])
		}
		sawDoc := false
		for _, r := range rs {
			if dc := r.GetDocumentChange(); dc != nil && dc.GetDocument().GetName() == missingDocTestRoot+"/"+doc {
				sawDoc = true
			}
		}
		if !sawDoc {
			t.Fatalf("empty existing doc: never received DocumentChange: %v", rs)
		}
		s.serverDelete(doc)
		rsDel := w.until(func(r *pb.ListenResponse) bool {
			return r.GetDocumentDelete() != nil || missingDocIsRemove(1)(r)
		})
		missingDocAssertDenied(t, "empty doc delete refused", 1, rsDel)
		s.assertNoReconnect(t, "empty doc delete refused", doc, before, 1)
	})

	// Waiting on an allowed missing document must not poll the document on a timer.
	t.Run("waiting on missing document avoids extra document reads", func(t *testing.T) {
		doc := nullOrOpenColl + "/" + missingDocRandID()
		w := s.openGRPC(t, aliceTok)
		defer w.cancel()
		w.addDoc(1, doc, nil)
		rs := w.until(missingDocIsCurrentOrRemove(1))
		if !missingDocIsCurrent(1)(rs[len(rs)-1]) {
			t.Fatalf("initial missing doc: got %v, want CURRENT", rs[len(rs)-1])
		}
		s.assertNoPolling(t, "missing doc listen", doc, anyColl)

		s.serverPut(doc, map[string]any{flagField: true})
		got := w.until(func(r *pb.ListenResponse) bool {
			return r.GetDocumentChange() != nil || missingDocIsRemove(1)(r)
		})
		if got[len(got)-1].GetDocumentChange() == nil {
			t.Fatalf("expected DocumentChange after idle wait, got %v", got[len(got)-1])
		}
	})
}

// TestMissingDocListenDeleteAndCreate checks rule re-evaluation when a shown
// document is deleted or updated to a refused state, and when a document is
// created while a listener waits, ensuring immediate refusal without reconnects
// or timer-based polling.
func TestMissingDocListenDeleteAndCreate(t *testing.T) {
	openColl := missingDocRandID()
	mayMissColl := missingDocRandID()
	onlyNullColl := missingDocRandID()
	gatedColl := missingDocRandID()
	grantColl := missingDocRandID()
	noiseColl := missingDocRandID()
	flagField := missingDocRandID()
	alice := missingDocRandID()
	aliceTok := missingDocUserJWT(alice, nil)

	s := newMissingDocStack(t, missingDocStackOpts{
		rulesLines: []string{
			fmt.Sprintf(`match /%s/{id} { allow read: if resource.data.%s == true; }`, openColl, flagField),
			fmt.Sprintf(`match /%s/{id} { allow read: if resource == null || resource.data.%s == true; }`, mayMissColl, flagField),
			fmt.Sprintf(`match /%s/{id} { allow get: if resource == null; }`, onlyNullColl),
			fmt.Sprintf(`match /%s/{id} { allow get: if request.auth != null && exists(/databases/$(database)/documents/%s/$(request.auth.uid)); }`, gatedColl, grantColl),
			fmt.Sprintf(`match /%s/{id} { allow read: if false; }`, grantColl),
			fmt.Sprintf(`match /%s/{id} { allow read: if true; }`, noiseColl),
		},
	})

	t.Run("delete refused ends with permission-denied", func(t *testing.T) {
		doc := openColl + "/" + missingDocRandID()
		s.serverPut(doc, map[string]any{flagField: true})
		before := s.listenCount(doc)
		w := s.openGRPC(t, aliceTok)
		defer w.cancel()
		w.addDoc(1, doc, nil)
		w.until(missingDocIsCurrent(1))

		s.serverDelete(doc)
		rs := w.until(func(r *pb.ListenResponse) bool {
			return r.GetDocumentDelete() != nil || missingDocIsRemove(1)(r)
		})
		missingDocAssertDenied(t, "delete refused", 1, rs)
		s.assertNoReconnect(t, "delete refused", doc, before, 1)
	})

	t.Run("update shown document to refused ends with permission-denied", func(t *testing.T) {
		doc := openColl + "/" + missingDocRandID()
		s.serverPut(doc, map[string]any{flagField: true})
		before := s.listenCount(doc)
		w := s.openGRPC(t, aliceTok)
		defer w.cancel()
		w.addDoc(1, doc, nil)
		w.until(missingDocIsCurrent(1))
		s.assertNoPolling(t, "shown doc listen", doc, noiseColl)

		s.serverUpdate(doc, map[string]any{flagField: false})
		rs := w.until(func(r *pb.ListenResponse) bool {
			return r.GetDocumentDelete() != nil || missingDocIsRemove(1)(r)
		})
		missingDocAssertDenied(t, "update shown doc refused", 1, rs)
		s.assertNoReconnect(t, "update shown doc refused", doc, before, 1)
	})

	t.Run("update shown document to refused even when resource == null is allowed", func(t *testing.T) {
		doc := mayMissColl + "/" + missingDocRandID()
		s.serverPut(doc, map[string]any{flagField: true})
		before := s.listenCount(doc)
		w := s.openGRPC(t, aliceTok)
		defer w.cancel()
		w.addDoc(1, doc, nil)
		w.until(missingDocIsCurrent(1))

		s.serverUpdate(doc, map[string]any{flagField: false})
		rs := w.until(func(r *pb.ListenResponse) bool {
			return r.GetDocumentDelete() != nil || missingDocIsRemove(1)(r)
		})
		missingDocAssertDenied(t, "update shown doc refused (resource == null allowed)", 1, rs)
		s.assertNoReconnect(t, "update shown doc refused (resource == null allowed)", doc, before, 1)
	})

	t.Run("delete refused after exists() grant revoked", func(t *testing.T) {
		grant := grantColl + "/" + alice
		doc := gatedColl + "/" + missingDocRandID()
		s.serverPut(grant, map[string]any{"ok": true})
		s.serverPut(doc, map[string]any{"v": 1})
		before := s.listenCount(doc)
		w := s.openGRPC(t, aliceTok)
		defer w.cancel()
		w.addDoc(1, doc, nil)
		w.until(missingDocIsCurrent(1))

		s.serverDelete(grant)
		s.serverDelete(doc)
		rs := w.until(func(r *pb.ListenResponse) bool {
			return r.GetDocumentDelete() != nil || missingDocIsRemove(1)(r)
		})
		missingDocAssertDenied(t, "delete after grant revoked", 1, rs)
		s.assertNoReconnect(t, "delete after grant revoked", doc, before, 1)
	})

	t.Run("update refused after exists() grant revoked", func(t *testing.T) {
		grant := grantColl + "/" + alice
		doc := gatedColl + "/" + missingDocRandID()
		s.serverPut(grant, map[string]any{"ok": true})
		s.serverPut(doc, map[string]any{"v": 1})
		before := s.listenCount(doc)
		w := s.openGRPC(t, aliceTok)
		defer w.cancel()
		w.addDoc(1, doc, nil)
		w.until(missingDocIsCurrent(1))

		s.serverDelete(grant)
		s.serverUpdate(doc, map[string]any{"v": 2})
		rs := w.until(func(r *pb.ListenResponse) bool {
			return r.GetDocumentDelete() != nil || missingDocIsRemove(1)(r)
		})
		missingDocAssertDenied(t, "update after grant revoked", 1, rs)
		s.assertNoReconnect(t, "update after grant revoked", doc, before, 1)
	})

	t.Run("delete allowed reports delete and stays open", func(t *testing.T) {
		doc := mayMissColl + "/" + missingDocRandID()
		s.serverPut(doc, map[string]any{flagField: true, "step": 1})
		before := s.listenCount(doc)
		w := s.openGRPC(t, aliceTok)
		defer w.cancel()
		w.addDoc(1, doc, nil)
		w.until(missingDocIsCurrent(1))

		s.serverDelete(doc)
		rs := w.until(func(r *pb.ListenResponse) bool {
			return r.GetDocumentDelete() != nil || missingDocIsRemove(1)(r)
		})
		if dd := rs[len(rs)-1].GetDocumentDelete(); dd == nil || dd.GetDocument() != missingDocTestRoot+"/"+doc {
			t.Fatalf("expected DocumentDelete for %s, got %v", doc, rs[len(rs)-1])
		}

		// Recreate allowed: listener must still be alive and report it.
		s.serverPut(doc, map[string]any{flagField: true, "step": 2})
		rs2 := w.until(func(r *pb.ListenResponse) bool {
			return r.GetDocumentChange() != nil || missingDocIsRemove(1)(r)
		})
		if dc := rs2[len(rs2)-1].GetDocumentChange(); dc == nil || dc.GetDocument().GetFields()["step"].GetIntegerValue() != 2 {
			t.Fatalf("expected recreated doc step=2, got %v", rs2[len(rs2)-1])
		}

		// Delete again, then recreate as refused -> permission-denied without reconnect.
		s.serverDelete(doc)
		w.until(func(r *pb.ListenResponse) bool { return r.GetDocumentDelete() != nil })
		s.serverPut(doc, map[string]any{flagField: false, "step": 3})
		rs3 := w.until(func(r *pb.ListenResponse) bool {
			return r.GetDocumentChange() != nil || missingDocIsRemove(1)(r)
		})
		missingDocAssertDenied(t, "recreate refused after delete", 1, rs3)
		s.assertNoReconnect(t, "recreate refused after delete", doc, before, 1)
	})

	t.Run("create refused while waiting (resource == null || flag)", func(t *testing.T) {
		doc := mayMissColl + "/" + missingDocRandID()
		before := s.listenCount(doc)
		w := s.openGRPC(t, aliceTok)
		defer w.cancel()
		w.addDoc(1, doc, nil)
		rs := w.until(missingDocIsCurrentOrRemove(1))
		if !missingDocIsCurrent(1)(rs[len(rs)-1]) {
			t.Fatalf("initial missing doc: got %v, want CURRENT", rs[len(rs)-1])
		}
		s.assertNoPolling(t, "waiting before create refused", doc, noiseColl)

		s.serverPut(doc, map[string]any{flagField: false})
		rs2 := w.until(func(r *pb.ListenResponse) bool {
			return r.GetDocumentChange() != nil || missingDocIsRemove(1)(r)
		})
		missingDocAssertDenied(t, "create refused while waiting", 1, rs2)
		s.assertNoReconnect(t, "create refused while waiting", doc, before, 1)
	})

	t.Run("create refused while waiting (only resource == null)", func(t *testing.T) {
		doc := onlyNullColl + "/" + missingDocRandID()
		before := s.listenCount(doc)
		w := s.openGRPC(t, "")
		defer w.cancel()
		w.addDoc(1, doc, nil)
		rs := w.until(missingDocIsCurrentOrRemove(1))
		if !missingDocIsCurrent(1)(rs[len(rs)-1]) {
			t.Fatalf("initial missing doc: got %v, want CURRENT", rs[len(rs)-1])
		}

		// Empty document ({}) still exists, so resource == null is false.
		s.serverPut(doc, map[string]any{})
		rs2 := w.until(func(r *pb.ListenResponse) bool {
			return r.GetDocumentChange() != nil || missingDocIsRemove(1)(r)
		})
		missingDocAssertDenied(t, "create empty doc refused under resource == null only", 1, rs2)
		s.assertNoReconnect(t, "create empty doc refused under resource == null only", doc, before, 1)
	})
}

// TestMissingDocListenMultiplexAndWebChannel checks that other listeners on the
// same connection continue undisturbed across all denial triggers, over both
// gRPC and WebChannel (the browser's connection).
func TestMissingDocListenMultiplexAndWebChannel(t *testing.T) {
	openColl := missingDocRandID()
	mayMissColl := missingDocRandID()
	keepColl := missingDocRandID()
	unmatchedColl := missingDocRandID()
	flagField := missingDocRandID()
	alice := missingDocRandID()
	aliceTok := missingDocUserJWT(alice, nil)

	s := newMissingDocStack(t, missingDocStackOpts{
		rulesLines: []string{
			fmt.Sprintf(`match /%s/{id} { allow read: if resource.data.%s == true; }`, openColl, flagField),
			fmt.Sprintf(`match /%s/{id} { allow read: if resource == null || resource.data.%s == true; }`, mayMissColl, flagField),
			fmt.Sprintf(`match /%s/{id} { allow read: if true; }`, keepColl),
		},
	})

	t.Run("gRPC other targets continue", func(t *testing.T) {
		keepDoc := keepColl + "/" + missingDocRandID()
		delDoc := openColl + "/" + missingDocRandID()
		updDoc := openColl + "/" + missingDocRandID()
		updMayMissDoc := mayMissColl + "/" + missingDocRandID()
		waitDoc := mayMissColl + "/" + missingDocRandID()
		s.serverPut(keepDoc, map[string]any{"n": 1})
		s.serverPut(delDoc, map[string]any{flagField: true})
		s.serverPut(updDoc, map[string]any{flagField: true})
		s.serverPut(updMayMissDoc, map[string]any{flagField: true})

		w := s.openGRPC(t, aliceTok)
		defer w.cancel()

		// Target 1: healthy document listener.
		w.addDoc(1, keepDoc, nil)
		rs1 := w.until(missingDocIsCurrent(1))
		var lastRT time.Time
		if rt := rs1[len(rs1)-1].GetTargetChange().GetReadTime(); rt != nil {
			lastRT = rt.AsTime()
		}

		assertKeepAdvances := func(next int64) {
			t.Helper()
			s.serverUpdate(keepDoc, map[string]any{"n": next})
			sawDoc := false
			rs := w.until(func(r *pb.ListenResponse) bool {
				if dc := r.GetDocumentChange(); dc != nil && slices.Contains(dc.GetTargetIds(), 1) &&
					dc.GetDocument().GetFields()["n"].GetIntegerValue() == next {
					sawDoc = true
				}
				tc := r.GetTargetChange()
				return sawDoc && tc != nil && tc.GetTargetChangeType() == pb.TargetChange_NO_CHANGE &&
					len(tc.GetTargetIds()) == 0 && tc.GetReadTime() != nil
			})
			gotRT := rs[len(rs)-1].GetTargetChange().GetReadTime().AsTime()
			if !gotRT.After(lastRT) {
				t.Fatalf("stream readTime did not advance past %v (got %v)", lastRT, gotRT)
			}
			lastRT = gotRT
		}

		// Target 2: missing refused initially.
		w.addDoc(2, openColl+"/"+missingDocRandID(), nil)
		rs2 := w.until(missingDocIsCurrentOrRemove(2))
		missingDocAssertDenied(t, "gRPC mux initial refused", 2, rs2)
		assertKeepAdvances(2)

		// Target 3: missing unmatched initially.
		w.addDoc(3, unmatchedColl+"/"+missingDocRandID(), nil)
		rs3 := w.until(missingDocIsCurrentOrRemove(3))
		missingDocAssertDenied(t, "gRPC mux unmatched", 3, rs3)
		assertKeepAdvances(3)

		// Target 4: existing doc deleted -> refused.
		before4 := s.listenCount(delDoc)
		w.addDoc(4, delDoc, nil)
		w.until(missingDocIsCurrent(4))
		s.serverDelete(delDoc)
		rs4 := w.until(func(r *pb.ListenResponse) bool {
			return (r.GetDocumentDelete() != nil && slices.Contains(r.GetDocumentDelete().GetRemovedTargetIds(), 4)) ||
				missingDocIsRemove(4)(r)
		})
		missingDocAssertDenied(t, "gRPC mux delete refused", 4, rs4)
		s.assertNoReconnect(t, "gRPC mux delete refused", delDoc, before4, 1)
		assertKeepAdvances(4)

		// Target 5: missing doc allowed, then created as refused.
		before5 := s.listenCount(waitDoc)
		w.addDoc(5, waitDoc, nil)
		w.until(missingDocIsCurrent(5))
		s.serverPut(waitDoc, map[string]any{flagField: false})
		rs5 := w.until(func(r *pb.ListenResponse) bool {
			return (r.GetDocumentChange() != nil && slices.Contains(r.GetDocumentChange().GetTargetIds(), 5)) ||
				missingDocIsRemove(5)(r)
		})
		missingDocAssertDenied(t, "gRPC mux create refused", 5, rs5)
		s.assertNoReconnect(t, "gRPC mux create refused", waitDoc, before5, 1)
		assertKeepAdvances(5)

		// Target 6: existing doc updated to refused -> permission-denied.
		before6 := s.listenCount(updDoc)
		w.addDoc(6, updDoc, nil)
		w.until(missingDocIsCurrent(6))
		s.serverUpdate(updDoc, map[string]any{flagField: false})
		rs6 := w.until(func(r *pb.ListenResponse) bool {
			return (r.GetDocumentDelete() != nil && slices.Contains(r.GetDocumentDelete().GetRemovedTargetIds(), 6)) ||
				missingDocIsRemove(6)(r)
		})
		missingDocAssertDenied(t, "gRPC mux update refused", 6, rs6)
		s.assertNoReconnect(t, "gRPC mux update refused", updDoc, before6, 1)
		assertKeepAdvances(6)

		// Target 7: existing doc in resource == null collection updated to refused -> permission-denied.
		before7 := s.listenCount(updMayMissDoc)
		w.addDoc(7, updMayMissDoc, nil)
		w.until(missingDocIsCurrent(7))
		s.serverUpdate(updMayMissDoc, map[string]any{flagField: false})
		rs7 := w.until(func(r *pb.ListenResponse) bool {
			return (r.GetDocumentDelete() != nil && slices.Contains(r.GetDocumentDelete().GetRemovedTargetIds(), 7)) ||
				missingDocIsRemove(7)(r)
		})
		missingDocAssertDenied(t, "gRPC mux update refused (missing allowed)", 7, rs7)
		s.assertNoReconnect(t, "gRPC mux update refused (missing allowed)", updMayMissDoc, before7, 1)
		assertKeepAdvances(7)
	})

	t.Run("WebChannel browser connection", func(t *testing.T) {
		keepDoc := keepColl + "/" + missingDocRandID()
		delRefusedDoc := openColl + "/" + missingDocRandID()
		updRefusedDoc := openColl + "/" + missingDocRandID()
		updMayMissDoc := mayMissColl + "/" + missingDocRandID()
		waitRefusedDoc := mayMissColl + "/" + missingDocRandID()
		waitAllowedDoc := mayMissColl + "/" + missingDocRandID()
		s.serverPut(keepDoc, map[string]any{"n": 1})
		s.serverPut(delRefusedDoc, map[string]any{flagField: true})
		s.serverPut(updRefusedDoc, map[string]any{flagField: true})
		s.serverPut(updMayMissDoc, map[string]any{flagField: true})

		wc := s.openWebChannel(t, aliceTok, 10, keepDoc, nil)
		defer wc.terminate()
		wc.until(missingDocIsCurrent(10))

		assertWCKeep := func(next int64) {
			t.Helper()
			s.serverUpdate(keepDoc, map[string]any{"n": next})
			wc.until(func(r *pb.ListenResponse) bool {
				dc := r.GetDocumentChange()
				return dc != nil && slices.Contains(dc.GetTargetIds(), 10) &&
					dc.GetDocument().GetFields()["n"].GetIntegerValue() == next
			})
		}

		// Initial missing refused (matched + unmatched).
		wc.addDoc(11, openColl+"/"+missingDocRandID(), nil)
		rs11 := wc.until(missingDocIsCurrentOrRemove(11))
		missingDocAssertDenied(t, "WebChannel initial refused", 11, rs11)
		assertWCKeep(2)

		wc.addDoc(12, unmatchedColl+"/"+missingDocRandID(), nil)
		rs12 := wc.until(missingDocIsCurrentOrRemove(12))
		missingDocAssertDenied(t, "WebChannel unmatched refused", 12, rs12)
		assertWCKeep(3)

		// Delete refused on WebChannel.
		before13 := s.listenCount(delRefusedDoc)
		wc.addDoc(13, delRefusedDoc, nil)
		wc.until(missingDocIsCurrent(13))
		s.serverDelete(delRefusedDoc)
		rs13 := wc.until(func(r *pb.ListenResponse) bool {
			return (r.GetDocumentDelete() != nil && slices.Contains(r.GetDocumentDelete().GetRemovedTargetIds(), 13)) ||
				missingDocIsRemove(13)(r)
		})
		missingDocAssertDenied(t, "WebChannel delete refused", 13, rs13)
		s.assertNoReconnect(t, "WebChannel delete refused", delRefusedDoc, before13, 1)
		assertWCKeep(4)

		// Create refused while waiting on WebChannel.
		before14 := s.listenCount(waitRefusedDoc)
		wc.addDoc(14, waitRefusedDoc, nil)
		wc.until(missingDocIsCurrent(14))
		s.serverPut(waitRefusedDoc, map[string]any{flagField: false})
		rs14 := wc.until(func(r *pb.ListenResponse) bool {
			return (r.GetDocumentChange() != nil && slices.Contains(r.GetDocumentChange().GetTargetIds(), 14)) ||
				missingDocIsRemove(14)(r)
		})
		missingDocAssertDenied(t, "WebChannel create refused", 14, rs14)
		s.assertNoReconnect(t, "WebChannel create refused", waitRefusedDoc, before14, 1)
		assertWCKeep(5)

		// Missing allowed -> create allowed -> delete allowed on WebChannel.
		wc.addDoc(15, waitAllowedDoc, nil)
		rs15 := wc.until(missingDocIsCurrentOrRemove(15))
		if !missingDocIsCurrent(15)(rs15[len(rs15)-1]) {
			t.Fatalf("WebChannel allowed missing: got %v, want CURRENT", rs15[len(rs15)-1])
		}
		s.serverPut(waitAllowedDoc, map[string]any{flagField: true})
		wc.until(func(r *pb.ListenResponse) bool {
			dc := r.GetDocumentChange()
			return dc != nil && slices.Contains(dc.GetTargetIds(), 15)
		})
		s.serverDelete(waitAllowedDoc)
		rs15Del := wc.until(func(r *pb.ListenResponse) bool {
			return (r.GetDocumentDelete() != nil && slices.Contains(r.GetDocumentDelete().GetRemovedTargetIds(), 15)) ||
				missingDocIsRemove(15)(r)
		})
		if rs15Del[len(rs15Del)-1].GetDocumentDelete() == nil {
			t.Fatalf("WebChannel allowed delete: got %v, want DocumentDelete", rs15Del[len(rs15Del)-1])
		}
		assertWCKeep(6)

		// Update shown doc to refused on WebChannel (both openColl and mayMissColl).
		before16 := s.listenCount(updRefusedDoc)
		wc.addDoc(16, updRefusedDoc, nil)
		wc.until(missingDocIsCurrent(16))
		s.serverUpdate(updRefusedDoc, map[string]any{flagField: false})
		rs16 := wc.until(func(r *pb.ListenResponse) bool {
			return (r.GetDocumentDelete() != nil && slices.Contains(r.GetDocumentDelete().GetRemovedTargetIds(), 16)) ||
				missingDocIsRemove(16)(r)
		})
		missingDocAssertDenied(t, "WebChannel update refused", 16, rs16)
		s.assertNoReconnect(t, "WebChannel update refused", updRefusedDoc, before16, 1)
		assertWCKeep(7)

		before17 := s.listenCount(updMayMissDoc)
		wc.addDoc(17, updMayMissDoc, nil)
		wc.until(missingDocIsCurrent(17))
		s.serverUpdate(updMayMissDoc, map[string]any{flagField: false})
		rs17 := wc.until(func(r *pb.ListenResponse) bool {
			return (r.GetDocumentDelete() != nil && slices.Contains(r.GetDocumentDelete().GetRemovedTargetIds(), 17)) ||
				missingDocIsRemove(17)(r)
		})
		missingDocAssertDenied(t, "WebChannel update refused (missing allowed)", 17, rs17)
		s.assertNoReconnect(t, "WebChannel update refused (missing allowed)", updMayMissDoc, before17, 1)
		assertWCKeep(8)
	})
}

// TestMissingDocListenResumeAfterBreak checks listeners that come back after a
// break: client reconnects with a resume token (gRPC and WebChannel) and
// gateway-side expired reconnects.
func TestMissingDocListenResumeAfterBreak(t *testing.T) {
	openColl := missingDocRandID()
	mayMissColl := missingDocRandID()
	gatedColl := missingDocRandID()
	grantColl := missingDocRandID()
	flagField := missingDocRandID()
	alice := missingDocRandID()
	aliceTok := missingDocUserJWT(alice, nil)

	s := newMissingDocStack(t, missingDocStackOpts{
		rulesLines: []string{
			fmt.Sprintf(`match /%s/{id} { allow read: if resource.data.%s == true; }`, openColl, flagField),
			fmt.Sprintf(`match /%s/{id} { allow read: if resource == null || resource.data.%s == true; }`, mayMissColl, flagField),
			fmt.Sprintf(`match /%s/{id} { allow get: if request.auth != null && exists(/databases/$(database)/documents/%s/$(request.auth.uid)); }`, gatedColl, grantColl),
			fmt.Sprintf(`match /%s/{id} { allow read: if false; }`, grantColl),
		},
	})

	t.Run("gRPC resume after delete refused", func(t *testing.T) {
		doc := openColl + "/" + missingDocRandID()
		s.serverPut(doc, map[string]any{flagField: true})
		w1 := s.openGRPC(t, aliceTok)
		w1.addDoc(1, doc, nil)
		rs1 := w1.until(missingDocIsCurrent(1))
		tok := rs1[len(rs1)-1].GetTargetChange().GetResumeToken()
		if len(tok) == 0 {
			t.Fatal("CURRENT carried no resume token")
		}
		w1.cancel()

		s.serverDelete(doc)

		w2 := s.openGRPC(t, aliceTok)
		defer w2.cancel()
		w2.addDoc(1, doc, tok)
		rs2 := w2.until(missingDocIsCurrentOrRemove(1))
		missingDocAssertDenied(t, "gRPC resume after delete refused", 1, rs2)
	})

	t.Run("gRPC resume after update refused", func(t *testing.T) {
		doc := mayMissColl + "/" + missingDocRandID()
		s.serverPut(doc, map[string]any{flagField: true})
		w1 := s.openGRPC(t, aliceTok)
		w1.addDoc(1, doc, nil)
		rs1 := w1.until(missingDocIsCurrent(1))
		tok := rs1[len(rs1)-1].GetTargetChange().GetResumeToken()
		w1.cancel()

		s.serverUpdate(doc, map[string]any{flagField: false})

		w2 := s.openGRPC(t, aliceTok)
		defer w2.cancel()
		w2.addDoc(1, doc, tok)
		rs2 := w2.until(missingDocIsCurrentOrRemove(1))
		missingDocAssertDenied(t, "gRPC resume after update refused", 1, rs2)
	})

	t.Run("gRPC resume after create refused", func(t *testing.T) {
		doc := mayMissColl + "/" + missingDocRandID()
		w1 := s.openGRPC(t, aliceTok)
		w1.addDoc(1, doc, nil)
		rs1 := w1.until(missingDocIsCurrentOrRemove(1))
		if !missingDocIsCurrent(1)(rs1[len(rs1)-1]) {
			t.Fatalf("initial missing doc: got %v, want CURRENT", rs1[len(rs1)-1])
		}
		tok := rs1[len(rs1)-1].GetTargetChange().GetResumeToken()
		w1.cancel()

		s.serverPut(doc, map[string]any{flagField: false})

		w2 := s.openGRPC(t, aliceTok)
		defer w2.cancel()
		w2.addDoc(1, doc, tok)
		rs2 := w2.until(missingDocIsCurrentOrRemove(1))
		missingDocAssertDenied(t, "gRPC resume after create refused", 1, rs2)
	})

	t.Run("gRPC resume still missing allowed then created", func(t *testing.T) {
		doc := mayMissColl + "/" + missingDocRandID()
		w1 := s.openGRPC(t, aliceTok)
		w1.addDoc(1, doc, nil)
		rs1 := w1.until(missingDocIsCurrentOrRemove(1))
		if !missingDocIsCurrent(1)(rs1[len(rs1)-1]) {
			t.Fatalf("initial missing doc: got %v, want CURRENT", rs1[len(rs1)-1])
		}
		tok := rs1[len(rs1)-1].GetTargetChange().GetResumeToken()
		w1.cancel()

		w2 := s.openGRPC(t, aliceTok)
		defer w2.cancel()
		w2.addDoc(1, doc, tok)
		rs2 := w2.until(missingDocIsCurrentOrRemove(1))
		if !missingDocIsCurrent(1)(rs2[len(rs2)-1]) {
			t.Fatalf("resume still missing: got %v, want CURRENT", rs2[len(rs2)-1])
		}
		s.serverPut(doc, map[string]any{flagField: true})
		rs3 := w2.until(func(r *pb.ListenResponse) bool {
			return r.GetDocumentChange() != nil || missingDocIsRemove(1)(r)
		})
		if rs3[len(rs3)-1].GetDocumentChange() == nil {
			t.Fatalf("expected DocumentChange after resume+create, got %v", rs3[len(rs3)-1])
		}
	})

	t.Run("gRPC resume after delete allowed then create refused", func(t *testing.T) {
		doc := mayMissColl + "/" + missingDocRandID()
		s.serverPut(doc, map[string]any{flagField: true})
		w1 := s.openGRPC(t, aliceTok)
		w1.addDoc(1, doc, nil)
		rs1 := w1.until(missingDocIsCurrent(1))
		tok := rs1[len(rs1)-1].GetTargetChange().GetResumeToken()
		w1.cancel()

		s.serverDelete(doc)

		before2 := s.listenCount(doc)
		w2 := s.openGRPC(t, aliceTok)
		defer w2.cancel()
		w2.addDoc(1, doc, tok)
		rs2 := w2.until(missingDocIsCurrentOrRemove(1))
		if !missingDocIsCurrent(1)(rs2[len(rs2)-1]) {
			t.Fatalf("resume after allowed delete: got %v, want CURRENT", rs2[len(rs2)-1])
		}
		for _, r := range rs2 {
			if r.GetDocumentChange() != nil {
				t.Fatalf("resume after allowed delete: unexpected DocumentChange: %v", r)
			}
		}

		s.serverPut(doc, map[string]any{flagField: false})
		rs3 := w2.until(func(r *pb.ListenResponse) bool {
			return r.GetDocumentChange() != nil || missingDocIsRemove(1)(r)
		})
		missingDocAssertDenied(t, "create refused after resume+allowed delete", 1, rs3)
		s.assertNoReconnect(t, "create refused after resume+allowed delete", doc, before2, 1)
	})

	t.Run("WebChannel resume after delete refused", func(t *testing.T) {
		doc := openColl + "/" + missingDocRandID()
		s.serverPut(doc, map[string]any{flagField: true})
		wc1 := s.openWebChannel(t, aliceTok, 1, doc, nil)
		rs1 := wc1.until(missingDocIsCurrent(1))
		tok := rs1[len(rs1)-1].GetTargetChange().GetResumeToken()
		if len(tok) == 0 {
			t.Fatal("WebChannel CURRENT carried no resume token")
		}
		wc1.terminate()

		s.serverDelete(doc)

		wc2 := s.openWebChannel(t, aliceTok, 1, doc, tok)
		defer wc2.terminate()
		rs2 := wc2.until(missingDocIsCurrentOrRemove(1))
		missingDocAssertDenied(t, "WebChannel resume after delete refused", 1, rs2)
	})

	t.Run("WebChannel resume after update refused", func(t *testing.T) {
		doc := mayMissColl + "/" + missingDocRandID()
		s.serverPut(doc, map[string]any{flagField: true})
		wc1 := s.openWebChannel(t, aliceTok, 1, doc, nil)
		rs1 := wc1.until(missingDocIsCurrent(1))
		tok := rs1[len(rs1)-1].GetTargetChange().GetResumeToken()
		if len(tok) == 0 {
			t.Fatal("WebChannel CURRENT carried no resume token")
		}
		wc1.terminate()

		s.serverUpdate(doc, map[string]any{flagField: false})

		wc2 := s.openWebChannel(t, aliceTok, 1, doc, tok)
		defer wc2.terminate()
		rs2 := wc2.until(missingDocIsCurrentOrRemove(1))
		missingDocAssertDenied(t, "WebChannel resume after update refused", 1, rs2)
	})

	t.Run("WebChannel resume after create refused", func(t *testing.T) {
		doc := mayMissColl + "/" + missingDocRandID()
		wc1 := s.openWebChannel(t, aliceTok, 1, doc, nil)
		rs1 := wc1.until(missingDocIsCurrentOrRemove(1))
		if !missingDocIsCurrent(1)(rs1[len(rs1)-1]) {
			t.Fatalf("WebChannel initial missing doc: got %v, want CURRENT", rs1[len(rs1)-1])
		}
		tok := rs1[len(rs1)-1].GetTargetChange().GetResumeToken()
		if len(tok) == 0 {
			t.Fatal("WebChannel CURRENT carried no resume token")
		}
		wc1.terminate()

		s.serverPut(doc, map[string]any{flagField: false})

		wc2 := s.openWebChannel(t, aliceTok, 1, doc, tok)
		defer wc2.terminate()
		rs2 := wc2.until(missingDocIsCurrentOrRemove(1))
		missingDocAssertDenied(t, "WebChannel resume after create refused", 1, rs2)
	})

	t.Run("WebChannel resume while still missing then created and refused", func(t *testing.T) {
		doc := mayMissColl + "/" + missingDocRandID()
		wc1 := s.openWebChannel(t, aliceTok, 1, doc, nil)
		rs1 := wc1.until(missingDocIsCurrentOrRemove(1))
		if !missingDocIsCurrent(1)(rs1[len(rs1)-1]) {
			t.Fatalf("WebChannel initial missing doc: got %v, want CURRENT", rs1[len(rs1)-1])
		}
		tok := rs1[len(rs1)-1].GetTargetChange().GetResumeToken()
		if len(tok) == 0 {
			t.Fatal("WebChannel CURRENT carried no resume token")
		}
		wc1.terminate()

		before2 := s.listenCount(doc)
		wc2 := s.openWebChannel(t, aliceTok, 1, doc, tok)
		defer wc2.terminate()
		rs2 := wc2.until(missingDocIsCurrentOrRemove(1))
		if !missingDocIsCurrent(1)(rs2[len(rs2)-1]) {
			t.Fatalf("WebChannel resume still missing: got %v, want CURRENT", rs2[len(rs2)-1])
		}
		for _, r := range rs2 {
			if r.GetDocumentChange() != nil {
				t.Fatalf("WebChannel resume still missing: unexpected DocumentChange: %v", r)
			}
		}

		// Create allowed -> DocumentChange.
		s.serverPut(doc, map[string]any{flagField: true})
		rs3 := wc2.until(func(r *pb.ListenResponse) bool {
			return r.GetDocumentChange() != nil || missingDocIsRemove(1)(r)
		})
		if rs3[len(rs3)-1].GetDocumentChange() == nil {
			t.Fatalf("WebChannel resume still missing -> create: got %v, want DocumentChange", rs3[len(rs3)-1])
		}

		// Update to refused -> PermissionDenied without reconnect.
		s.serverUpdate(doc, map[string]any{flagField: false})
		rs4 := wc2.until(func(r *pb.ListenResponse) bool {
			return r.GetDocumentDelete() != nil || missingDocIsRemove(1)(r)
		})
		missingDocAssertDenied(t, "WebChannel resume still missing -> update refused", 1, rs4)
		s.assertNoReconnect(t, "WebChannel resume still missing -> update refused", doc, before2, 1)
	})

	t.Run("gateway break expired then delete refused", func(t *testing.T) {
		doc := openColl + "/" + missingDocRandID()
		s.serverPut(doc, map[string]any{flagField: true})
		w := s.openGRPC(t, aliceTok)
		defer w.cancel()
		w.addDoc(1, doc, nil)
		w.until(missingDocIsCurrent(1))

		// Delete happens strictly during the break, before the new gateway
		// serves the reconnect with Last-Event-ID.
		arrived := s.swapGateway(func() { s.serverDelete(doc) })
		select {
		case <-arrived:
		case <-time.After(3 * time.Second):
			t.Fatal("firestoreapi did not reconnect to new gateway")
		}

		rs := w.until(func(r *pb.ListenResponse) bool {
			return r.GetDocumentDelete() != nil || missingDocIsCurrentOrRemove(1)(r)
		})
		missingDocAssertDenied(t, "gateway expired reconnect after delete", 1, rs)
	})

	t.Run("gateway break expired then update refused during break", func(t *testing.T) {
		doc := mayMissColl + "/" + missingDocRandID()
		s.serverPut(doc, map[string]any{flagField: true})
		w := s.openGRPC(t, aliceTok)
		defer w.cancel()
		w.addDoc(1, doc, nil)
		w.until(missingDocIsCurrent(1))

		arrived := s.swapGateway(func() { s.serverUpdate(doc, map[string]any{flagField: false}) })
		select {
		case <-arrived:
		case <-time.After(3 * time.Second):
			t.Fatal("firestoreapi did not reconnect to new gateway")
		}

		rs := w.until(func(r *pb.ListenResponse) bool {
			return r.GetDocumentDelete() != nil || missingDocIsCurrentOrRemove(1)(r)
		})
		missingDocAssertDenied(t, "gateway expired reconnect after update refused", 1, rs)
	})

	t.Run("gateway break expired while still missing and grant revoked", func(t *testing.T) {
		grant := grantColl + "/" + alice
		doc := gatedColl + "/" + missingDocRandID()
		s.serverPut(grant, map[string]any{"ok": true})
		w := s.openGRPC(t, aliceTok)
		defer w.cancel()
		w.addDoc(1, doc, nil)
		rs1 := w.until(missingDocIsCurrentOrRemove(1))
		if !missingDocIsCurrent(1)(rs1[len(rs1)-1]) {
			t.Fatalf("initial missing doc with grant: got %v, want CURRENT", rs1[len(rs1)-1])
		}

		// Revoke grant while doc itself stays missing across the gateway break.
		arrived := s.swapGateway(func() { s.serverDelete(grant) })
		select {
		case <-arrived:
		case <-time.After(3 * time.Second):
			t.Fatal("firestoreapi did not reconnect to new gateway")
		}

		rs := w.until(func(r *pb.ListenResponse) bool {
			return missingDocIsRemove(1)(r) ||
				(r.GetTargetChange() != nil && r.GetTargetChange().GetTargetChangeType() == pb.TargetChange_NO_CHANGE && len(r.GetTargetChange().GetTargetIds()) == 1)
		})
		missingDocAssertDenied(t, "gateway expired reconnect while missing after grant revoked", 1, rs)
	})

	t.Run("gateway break expired then create refused after reconnect", func(t *testing.T) {
		doc := mayMissColl + "/" + missingDocRandID()
		before := s.listenCount(doc)
		w := s.openGRPC(t, aliceTok)
		defer w.cancel()
		w.addDoc(1, doc, nil)
		rs1 := w.until(missingDocIsCurrentOrRemove(1))
		if !missingDocIsCurrent(1)(rs1[len(rs1)-1]) {
			t.Fatalf("initial missing doc: got %v, want CURRENT", rs1[len(rs1)-1])
		}

		// Gateway expires while doc is still missing; wait until firestoreapi
		// has reconnected with Last-Event-ID and received the post-reconnect
		// sync token, THEN create a refused document.
		arrived := s.swapGateway(nil)
		select {
		case <-arrived:
		case <-time.After(3 * time.Second):
			t.Fatal("firestoreapi did not reconnect to new gateway")
		}
		w.until(func(r *pb.ListenResponse) bool {
			tc := r.GetTargetChange()
			return tc != nil && (tc.GetTargetChangeType() == pb.TargetChange_CURRENT ||
				(tc.GetTargetChangeType() == pb.TargetChange_NO_CHANGE && len(tc.GetTargetIds()) == 1 && len(tc.GetResumeToken()) > 0))
		})

		s.serverPut(doc, map[string]any{flagField: false})
		rs2 := w.until(func(r *pb.ListenResponse) bool {
			return r.GetDocumentChange() != nil || missingDocIsRemove(1)(r)
		})
		missingDocAssertDenied(t, "create refused after gateway expired reconnect", 1, rs2)
		s.assertNoReconnect(t, "create refused after gateway expired reconnect", doc, before, 2)
	})

	t.Run("gateway break expired then delete refused after reconnect", func(t *testing.T) {
		doc := openColl + "/" + missingDocRandID()
		s.serverPut(doc, map[string]any{flagField: true})
		before := s.listenCount(doc)
		w := s.openGRPC(t, aliceTok)
		defer w.cancel()
		w.addDoc(1, doc, nil)
		w.until(missingDocIsCurrent(1))

		arrived := s.swapGateway(nil)
		select {
		case <-arrived:
		case <-time.After(3 * time.Second):
			t.Fatal("firestoreapi did not reconnect to new gateway")
		}
		w.until(func(r *pb.ListenResponse) bool {
			tc := r.GetTargetChange()
			return tc != nil && (tc.GetTargetChangeType() == pb.TargetChange_CURRENT ||
				(tc.GetTargetChangeType() == pb.TargetChange_NO_CHANGE && len(tc.GetTargetIds()) == 1 && len(tc.GetResumeToken()) > 0))
		})

		s.serverDelete(doc)
		rs := w.until(func(r *pb.ListenResponse) bool {
			return r.GetDocumentDelete() != nil || missingDocIsRemove(1)(r)
		})
		missingDocAssertDenied(t, "delete refused after gateway expired reconnect", 1, rs)
		s.assertNoReconnect(t, "delete refused after gateway expired reconnect", doc, before, 2)
	})

	t.Run("gateway break expired then update refused after reconnect", func(t *testing.T) {
		doc := mayMissColl + "/" + missingDocRandID()
		s.serverPut(doc, map[string]any{flagField: true})
		before := s.listenCount(doc)
		w := s.openGRPC(t, aliceTok)
		defer w.cancel()
		w.addDoc(1, doc, nil)
		w.until(missingDocIsCurrent(1))

		arrived := s.swapGateway(nil)
		select {
		case <-arrived:
		case <-time.After(3 * time.Second):
			t.Fatal("firestoreapi did not reconnect to new gateway")
		}
		w.until(func(r *pb.ListenResponse) bool {
			tc := r.GetTargetChange()
			return tc != nil && (tc.GetTargetChangeType() == pb.TargetChange_CURRENT ||
				(tc.GetTargetChangeType() == pb.TargetChange_NO_CHANGE && len(tc.GetTargetIds()) == 1 && len(tc.GetResumeToken()) > 0))
		})

		s.serverUpdate(doc, map[string]any{flagField: false})
		rs := w.until(func(r *pb.ListenResponse) bool {
			return r.GetDocumentDelete() != nil || missingDocIsRemove(1)(r)
		})
		missingDocAssertDenied(t, "update refused after gateway expired reconnect", 1, rs)
		s.assertNoReconnect(t, "update refused after gateway expired reconnect", doc, before, 2)
	})
}

// TestMissingDocListenOwnerAndServer checks that Bearer owner in the emulator
// and a server workload permitted by the ruleset are unaffected (over both gRPC
// and WebChannel through create, update, and delete), while regular callers and
// workloads under -no-workloads are refused.
func TestMissingDocListenOwnerAndServer(t *testing.T) {
	lockedColl := missingDocRandID()
	unmatchedColl := missingDocRandID()
	alice := missingDocRandID()
	aliceTok := missingDocUserJWT(alice, nil)
	ownerSecret := missingDocRandID()
	srvTok := missingDocWorkloadToken(missingDocRandID())

	t.Run("emulator Bearer owner", func(t *testing.T) {
		s := newMissingDocStack(t, missingDocStackOpts{
			rulesLines: []string{
				fmt.Sprintf(`match /%s/{id} { allow read: if false; }`, lockedColl),
			},
			emulator:   true,
			ownerToken: ownerSecret,
		})

		// Regular user is refused on both locked and unmatched missing docs (gRPC and WebChannel).
		for _, p := range []string{lockedColl + "/" + missingDocRandID(), unmatchedColl + "/" + missingDocRandID()} {
			wu := s.openGRPC(t, aliceTok)
			wu.addDoc(1, p, nil)
			rs := wu.until(missingDocIsCurrentOrRemove(1))
			missingDocAssertDenied(t, "user gRPC on "+p, 1, rs)
			wu.cancel()

			wcu := s.openWebChannel(t, aliceTok, 1, p, nil)
			rsw := wcu.until(missingDocIsCurrentOrRemove(1))
			missingDocAssertDenied(t, "user WebChannel on "+p, 1, rsw)
			wcu.terminate()
		}

		// Bearer owner (gRPC) can listen to missing locked & unmatched docs,
		// see creates, updates, and deletes without permission-denied.
		for _, p := range []string{lockedColl + "/" + missingDocRandID(), unmatchedColl + "/" + missingDocRandID()} {
			w := s.openGRPC(t, "owner")
			w.addDoc(1, p, nil)
			rs := w.until(missingDocIsCurrentOrRemove(1))
			if !missingDocIsCurrent(1)(rs[len(rs)-1]) {
				t.Fatalf("Bearer owner missing %s: got %v, want CURRENT", p, rs[len(rs)-1])
			}
			s.serverPut(p, map[string]any{"secret": "yes"})
			rsC := w.until(func(r *pb.ListenResponse) bool {
				return r.GetDocumentChange() != nil || missingDocIsRemove(1)(r)
			})
			if rsC[len(rsC)-1].GetDocumentChange() == nil {
				t.Fatalf("Bearer owner create %s: got %v, want DocumentChange", p, rsC[len(rsC)-1])
			}
			s.serverUpdate(p, map[string]any{"secret": "updated"})
			rsU := w.until(func(r *pb.ListenResponse) bool {
				return r.GetDocumentChange() != nil || missingDocIsRemove(1)(r)
			})
			if dc := rsU[len(rsU)-1].GetDocumentChange(); dc == nil || dc.GetDocument().GetFields()["secret"].GetStringValue() != "updated" {
				t.Fatalf("Bearer owner update %s: got %v, want DocumentChange secret=updated", p, rsU[len(rsU)-1])
			}
			s.serverDelete(p)
			rsD := w.until(func(r *pb.ListenResponse) bool {
				return r.GetDocumentDelete() != nil || missingDocIsRemove(1)(r)
			})
			if rsD[len(rsD)-1].GetDocumentDelete() == nil {
				t.Fatalf("Bearer owner delete %s: got %v, want DocumentDelete", p, rsD[len(rsD)-1])
			}
			w.cancel()
		}

		// Bearer owner over WebChannel listens through missing, create, update,
		// and delete on both locked and unmatched documents.
		for _, p := range []string{lockedColl + "/" + missingDocRandID(), unmatchedColl + "/" + missingDocRandID()} {
			wc := s.openWebChannel(t, "owner", 1, p, nil)
			rs := wc.until(missingDocIsCurrentOrRemove(1))
			if !missingDocIsCurrent(1)(rs[len(rs)-1]) {
				t.Fatalf("WebChannel Bearer owner missing %s: got %v, want CURRENT", p, rs[len(rs)-1])
			}
			s.serverPut(p, map[string]any{"secret": "wc-created"})
			rsC := wc.until(func(r *pb.ListenResponse) bool {
				return r.GetDocumentChange() != nil || missingDocIsRemove(1)(r)
			})
			if dc := rsC[len(rsC)-1].GetDocumentChange(); dc == nil || dc.GetDocument().GetFields()["secret"].GetStringValue() != "wc-created" {
				t.Fatalf("WebChannel Bearer owner create %s: got %v, want DocumentChange", p, rsC[len(rsC)-1])
			}
			s.serverUpdate(p, map[string]any{"secret": "wc-updated"})
			rsU := wc.until(func(r *pb.ListenResponse) bool {
				return r.GetDocumentChange() != nil || missingDocIsRemove(1)(r)
			})
			if dc := rsU[len(rsU)-1].GetDocumentChange(); dc == nil || dc.GetDocument().GetFields()["secret"].GetStringValue() != "wc-updated" {
				t.Fatalf("WebChannel Bearer owner update %s: got %v, want DocumentChange", p, rsU[len(rsU)-1])
			}
			s.serverDelete(p)
			rsD := wc.until(func(r *pb.ListenResponse) bool {
				return r.GetDocumentDelete() != nil || missingDocIsRemove(1)(r)
			})
			if rsD[len(rsD)-1].GetDocumentDelete() == nil {
				t.Fatalf("WebChannel Bearer owner delete %s: got %v, want DocumentDelete", p, rsD[len(rsD)-1])
			}
			wc.terminate()
		}
	})

	t.Run("server workload with workloads allowed", func(t *testing.T) {
		s := newMissingDocStack(t, missingDocStackOpts{
			rulesLines: []string{
				fmt.Sprintf(`match /%s/{id} { allow read: if false; }`, lockedColl),
			},
		})
		for _, p := range []string{lockedColl + "/" + missingDocRandID(), unmatchedColl + "/" + missingDocRandID()} {
			w := s.openGRPC(t, srvTok)
			w.addDoc(1, p, nil)
			rs := w.until(missingDocIsCurrentOrRemove(1))
			if !missingDocIsCurrent(1)(rs[len(rs)-1]) {
				t.Fatalf("workload missing %s: got %v, want CURRENT", p, rs[len(rs)-1])
			}
			s.serverPut(p, map[string]any{"internal": true})
			rsC := w.until(func(r *pb.ListenResponse) bool {
				return r.GetDocumentChange() != nil || missingDocIsRemove(1)(r)
			})
			if rsC[len(rsC)-1].GetDocumentChange() == nil {
				t.Fatalf("workload create %s: got %v, want DocumentChange", p, rsC[len(rsC)-1])
			}
			s.serverUpdate(p, map[string]any{"internal": false})
			rsU := w.until(func(r *pb.ListenResponse) bool {
				return r.GetDocumentChange() != nil || missingDocIsRemove(1)(r)
			})
			if rsU[len(rsU)-1].GetDocumentChange() == nil {
				t.Fatalf("workload update %s: got %v, want DocumentChange", p, rsU[len(rsU)-1])
			}
			s.serverDelete(p)
			rsD := w.until(func(r *pb.ListenResponse) bool {
				return r.GetDocumentDelete() != nil || missingDocIsRemove(1)(r)
			})
			if rsD[len(rsD)-1].GetDocumentDelete() == nil {
				t.Fatalf("workload delete %s: got %v, want DocumentDelete", p, rsD[len(rsD)-1])
			}
			w.cancel()
		}
	})

	t.Run("server workload with -no-workloads is refused", func(t *testing.T) {
		s := newMissingDocStack(t, missingDocStackOpts{
			rulesLines: []string{
				fmt.Sprintf(`match /%s/{id} { allow read: if false; }`, lockedColl),
			},
			noWorkloads: true,
		})
		for _, p := range []string{lockedColl + "/" + missingDocRandID(), unmatchedColl + "/" + missingDocRandID()} {
			w := s.openGRPC(t, srvTok)
			w.addDoc(1, p, nil)
			rs := w.until(missingDocIsCurrentOrRemove(1))
			missingDocAssertDenied(t, "-no-workloads on "+p, 1, rs)
			w.cancel()
		}
	})
}

// TestMissingDocListenUnchangedSurfaces verifies that query listeners, Data
// API's own GET and realtime SSE/WebSocket listeners, and non-imported Cedar
// rulesets stay as they are, while the Firestore single-document listener
// enforces the imported rules.
func TestMissingDocListenUnchangedSurfaces(t *testing.T) {
	openColl := missingDocRandID()
	unmatchedColl := missingDocRandID()
	flagField := missingDocRandID()
	alice := missingDocRandID()
	aliceTok := missingDocUserJWT(alice, nil)

	s := newMissingDocStack(t, missingDocStackOpts{
		rulesLines: []string{
			fmt.Sprintf(`match /%s/{id} { allow read: if resource.data.%s == true; }`, openColl, flagField),
		},
	})

	// Contrast: Firestore single-doc listener on missing doc in openColl IS refused.
	t.Run("Firestore single-doc contrast", func(t *testing.T) {
		wCheck := s.openGRPC(t, aliceTok)
		defer wCheck.cancel()
		wCheck.addDoc(1, openColl+"/"+missingDocRandID(), nil)
		rsCheck := wCheck.until(missingDocIsCurrentOrRemove(1))
		missingDocAssertDenied(t, "Firestore single-doc contrast", 1, rsCheck)
	})

	t.Run("Firestore query listener stays as it is", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			limit int32
		}{
			{"with limit", 20},
			{"without limit", 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				w := s.openGRPC(t, aliceTok)
				defer w.cancel()
				w.addQuery(1, openColl, tc.limit)
				rs := w.until(missingDocIsCurrentOrRemove(1))
				if !missingDocIsCurrent(1)(rs[len(rs)-1]) {
					t.Fatalf("empty query listen: got %v, want CURRENT", rs[len(rs)-1])
				}

				// Denied doc created -> query stays open and ignores it; allowed doc created -> arrives.
				deniedDoc := openColl + "/" + missingDocRandID()
				allowedDoc := openColl + "/" + missingDocRandID()
				s.serverPut(deniedDoc, map[string]any{flagField: false})
				s.serverPut(allowedDoc, map[string]any{flagField: true})
				rsC := w.until(func(r *pb.ListenResponse) bool {
					return r.GetDocumentChange() != nil || missingDocIsRemove(1)(r)
				})
				dc := rsC[len(rsC)-1].GetDocumentChange()
				if dc == nil || dc.GetDocument().GetName() != missingDocTestRoot+"/"+allowedDoc {
					t.Fatalf("query create: got %v, want DocumentChange for %s", rsC[len(rsC)-1], allowedDoc)
				}

				// Update allowed doc to refused -> DocumentRemove (not permission-denied), stays open.
				s.serverUpdate(allowedDoc, map[string]any{flagField: false})
				rsUpdRem := w.until(func(r *pb.ListenResponse) bool {
					return r.GetDocumentRemove() != nil || missingDocIsRemove(1)(r)
				})
				if rsUpdRem[len(rsUpdRem)-1].GetDocumentRemove() == nil {
					t.Fatalf("query update to refused: got %v, want DocumentRemove", rsUpdRem[len(rsUpdRem)-1])
				}
				s.serverUpdate(allowedDoc, map[string]any{flagField: true})
				rsReAdd := w.until(func(r *pb.ListenResponse) bool {
					return r.GetDocumentChange() != nil || missingDocIsRemove(1)(r)
				})
				if rsReAdd[len(rsReAdd)-1].GetDocumentChange() == nil {
					t.Fatalf("query re-allowed: got %v, want DocumentChange", rsReAdd[len(rsReAdd)-1])
				}

				// Delete allowed doc -> DocumentRemove (not permission-denied), stays open.
				s.serverDelete(allowedDoc)
				rsRem := w.until(func(r *pb.ListenResponse) bool {
					return r.GetDocumentRemove() != nil || missingDocIsRemove(1)(r)
				})
				if rsRem[len(rsRem)-1].GetDocumentRemove() == nil {
					t.Fatalf("query delete: got %v, want DocumentRemove", rsRem[len(rsRem)-1])
				}

				// Query still delivers later allowed docs.
				allowedDoc2 := openColl + "/" + missingDocRandID()
				s.serverPut(allowedDoc2, map[string]any{flagField: true})
				rsC2 := w.until(func(r *pb.ListenResponse) bool {
					return r.GetDocumentChange() != nil || missingDocIsRemove(1)(r)
				})
				if dc2 := rsC2[len(rsC2)-1].GetDocumentChange(); dc2 == nil || dc2.GetDocument().GetName() != missingDocTestRoot+"/"+allowedDoc2 {
					t.Fatalf("query after delete: got %v, want DocumentChange for %s", rsC2[len(rsC2)-1], allowedDoc2)
				}
				s.serverDelete(allowedDoc2)
			})
		}
	})

	t.Run("Data API own GET stays 404", func(t *testing.T) {
		for _, p := range []string{openColl + "/" + missingDocRandID(), unmatchedColl + "/" + missingDocRandID()} {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://inproc.flyerbase/v1/documents/"+p, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+aliceTok)
			res, err := s.dataHTTP.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(res.Body)
			_ = res.Body.Close()
			if res.StatusCode != http.StatusNotFound {
				t.Fatalf("Data API GET %s: status %d (%s), want 404", p, res.StatusCode, body)
			}
		}
	})

	t.Run("Data API own SSE listener stays as it is", func(t *testing.T) {
		openSSE := func(docPath string) (*http.Response, *bufio.Reader, context.CancelFunc) {
			t.Helper()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://inproc.flyerbase/v1/listen?doc="+url.QueryEscape(docPath)+"&consistency=strong", nil)
			if err != nil {
				cancel()
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+aliceTok)
			res, err := s.rtClient.Do(req)
			if err != nil {
				cancel()
				t.Fatal(err)
			}
			if res.StatusCode != http.StatusOK {
				b, _ := io.ReadAll(res.Body)
				_ = res.Body.Close()
				cancel()
				t.Fatalf("direct SSE %s: status %d (%s), want 200", docPath, res.StatusCode, b)
			}
			return res, bufio.NewReader(res.Body), cancel
		}
		readSSE := func(rd *bufio.Reader) (evName string, data []byte) {
			t.Helper()
			for {
				line, err := rd.ReadString('\n')
				if err != nil {
					t.Fatalf("SSE read: %v", err)
				}
				line = strings.TrimSuffix(line, "\n")
				switch {
				case line == "":
					if evName != "" {
						return evName, data
					}
				case strings.HasPrefix(line, "event: "):
					evName = line[7:]
				case strings.HasPrefix(line, "data: "):
					data = append(data, line[6:]...)
				}
			}
		}

		// Missing doc on unmatched path -> 200 + empty snapshot.
		resU, rdU, cancelU := openSSE(unmatchedColl + "/" + missingDocRandID())
		ev, data := readSSE(rdU)
		if ev != "snapshot" || !strings.Contains(string(data), `"documents":[]`) {
			t.Fatalf("direct SSE unmatched missing: %s %s", ev, data)
		}
		cancelU()
		_ = resU.Body.Close()

		// Missing doc on openColl -> empty snapshot, denied create stays open,
		// update to true arrives, update to false sends removed (not error),
		// update back to true arrives, delete sends removed (not error).
		doc := openColl + "/" + missingDocRandID()
		res, rd, cancel := openSSE(doc)
		defer func() { cancel(); _ = res.Body.Close() }()
		ev, data = readSSE(rd)
		if ev != "snapshot" || !strings.Contains(string(data), `"documents":[]`) {
			t.Fatalf("direct SSE missing: %s %s", ev, data)
		}
		s.serverPut(doc, map[string]any{flagField: false})
		s.serverUpdate(doc, map[string]any{flagField: true})
		ev, data = readSSE(rd)
		if ev != "change" || !strings.Contains(string(data), `"type":"added"`) {
			t.Fatalf("direct SSE after denied create + allowed update: %s %s, want added", ev, data)
		}
		s.serverUpdate(doc, map[string]any{flagField: false})
		ev, data = readSSE(rd)
		if ev != "change" || !strings.Contains(string(data), `"type":"removed"`) {
			t.Fatalf("direct SSE update to refused: %s %s, want removed", ev, data)
		}
		s.serverUpdate(doc, map[string]any{flagField: true})
		ev, data = readSSE(rd)
		if ev != "change" || !strings.Contains(string(data), `"type":"added"`) {
			t.Fatalf("direct SSE update back to allowed: %s %s, want added", ev, data)
		}
		s.serverDelete(doc)
		ev, data = readSSE(rd)
		if ev != "change" || !strings.Contains(string(data), `"type":"removed"`) {
			t.Fatalf("direct SSE delete: %s %s, want removed", ev, data)
		}
	})

	t.Run("Data API own WebSocket listener stays as it is", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		conn, _, err := websocket.Dial(ctx, "ws://inproc/v1/connect", &websocket.DialOptions{
			HTTPClient: s.wsClient,
			HTTPHeader: http.Header{"Authorization": []string{"Bearer " + aliceTok}},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.CloseNow() }()

		doc := openColl + "/" + missingDocRandID()
		if err := wsjson.Write(ctx, conn, realtime.ClientMessage{Type: "listen", ID: "t1", Doc: doc}); err != nil {
			t.Fatal(err)
		}
		var msg realtime.ServerMessage
		if err := wsjson.Read(ctx, conn, &msg); err != nil {
			t.Fatal(err)
		}
		if msg.Type != "snapshot" || msg.Target != "t1" {
			t.Fatalf("WS missing snapshot: %+v", msg)
		}

		// Denied create stays open; update to true arrives; update to false sends
		// removed; update back to true arrives; delete sends removed.
		s.serverPut(doc, map[string]any{flagField: false})
		s.serverUpdate(doc, map[string]any{flagField: true})
		if err := wsjson.Read(ctx, conn, &msg); err != nil {
			t.Fatal(err)
		}
		if msg.Type != "change" || msg.Target != "t1" {
			t.Fatalf("WS after denied create + allowed update: %+v, want change", msg)
		}
		s.serverUpdate(doc, map[string]any{flagField: false})
		if err := wsjson.Read(ctx, conn, &msg); err != nil {
			t.Fatal(err)
		}
		if msg.Type != "change" || msg.Target != "t1" {
			t.Fatalf("WS update to refused: %+v, want change(removed)", msg)
		}
		s.serverUpdate(doc, map[string]any{flagField: true})
		if err := wsjson.Read(ctx, conn, &msg); err != nil {
			t.Fatal(err)
		}
		if msg.Type != "change" || msg.Target != "t1" {
			t.Fatalf("WS update back to allowed: %+v, want change(added)", msg)
		}
		s.serverDelete(doc)
		if err := wsjson.Read(ctx, conn, &msg); err != nil {
			t.Fatal(err)
		}
		if msg.Type != "change" || msg.Target != "t1" {
			t.Fatalf("WS delete: %+v, want change(removed)", msg)
		}
	})

	t.Run("non-imported Cedar ruleset stays as it is", func(t *testing.T) {
		cedarColl := missingDocRandID()
		cedarOther := missingDocRandID()
		cedarFlag := missingDocRandID()
		cs := newMissingDocStack(t, missingDocStackOpts{
			cedarTypes: map[string]string{cedarColl: "Doc"},
			emulator:   true,
			cedarSchema: fmt.Sprintf(`
entity User = { roles: Set<String> };
entity Guest;
entity Collection;
entity Doc in [Collection] = { %s?: Bool };
type RequestContext = { now: datetime, updateMask?: Set<String>, limit?: Long };
action get, list appliesTo { principal: [User, Guest], resource: [Doc], context: RequestContext };
action create, update, delete appliesTo { principal: [User, Guest], resource: [Doc], context: RequestContext };
`, cedarFlag),
			cedarPolicy: fmt.Sprintf(`
@id("open-read")
permit (principal, action == Action::"get", resource is Doc) when { resource has %s && resource.%s };
@id("admin-all")
permit (principal is User, action, resource is Doc) when { principal.roles.contains("admin") };
`, cedarFlag, cedarFlag),
		})
		userTok := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"` + missingDocRandID() + `","roles":[]}`))

		// Unmatched collection under plain Cedar still returns CURRENT on missing doc.
		wu := cs.openGRPC(t, userTok)
		wu.addDoc(1, cedarOther+"/"+missingDocRandID(), nil)
		rsU := wu.until(missingDocIsCurrentOrRemove(1))
		if !missingDocIsCurrent(1)(rsU[len(rsU)-1]) {
			t.Fatalf("plain Cedar unmatched missing: got %v, want CURRENT", rsU[len(rsU)-1])
		}
		wu.cancel()

		// Matched collection: missing -> CURRENT; denied create -> stays open;
		// allowed update -> DocumentChange; refused update -> DocumentDelete
		// (not permission-denied); allowed update -> DocumentChange; delete -> DocumentDelete.
		doc := cedarColl + "/" + missingDocRandID()
		w := cs.openGRPC(t, userTok)
		defer w.cancel()
		w.addDoc(1, doc, nil)
		rs := w.until(missingDocIsCurrentOrRemove(1))
		if !missingDocIsCurrent(1)(rs[len(rs)-1]) {
			t.Fatalf("plain Cedar missing: got %v, want CURRENT", rs[len(rs)-1])
		}
		cs.serverPut(doc, map[string]any{cedarFlag: false})
		cs.serverUpdate(doc, map[string]any{cedarFlag: true})
		rsC := w.until(func(r *pb.ListenResponse) bool {
			return r.GetDocumentChange() != nil || missingDocIsRemove(1)(r)
		})
		if rsC[len(rsC)-1].GetDocumentChange() == nil {
			t.Fatalf("plain Cedar create+update: got %v, want DocumentChange", rsC[len(rsC)-1])
		}
		cs.serverUpdate(doc, map[string]any{cedarFlag: false})
		rsUpd := w.until(func(r *pb.ListenResponse) bool {
			return r.GetDocumentDelete() != nil || missingDocIsRemove(1)(r)
		})
		if rsUpd[len(rsUpd)-1].GetDocumentDelete() == nil {
			t.Fatalf("plain Cedar update to refused: got %v, want DocumentDelete", rsUpd[len(rsUpd)-1])
		}
		cs.serverUpdate(doc, map[string]any{cedarFlag: true})
		rsC2 := w.until(func(r *pb.ListenResponse) bool {
			return r.GetDocumentChange() != nil || missingDocIsRemove(1)(r)
		})
		if rsC2[len(rsC2)-1].GetDocumentChange() == nil {
			t.Fatalf("plain Cedar update back to allowed: got %v, want DocumentChange", rsC2[len(rsC2)-1])
		}
		cs.serverDelete(doc)
		rsD := w.until(func(r *pb.ListenResponse) bool {
			return r.GetDocumentDelete() != nil || missingDocIsRemove(1)(r)
		})
		if rsD[len(rsD)-1].GetDocumentDelete() == nil {
			t.Fatalf("plain Cedar delete: got %v, want DocumentDelete", rsD[len(rsD)-1])
		}

		// WebChannel and Bearer owner under plain Cedar also stay unchanged.
		wc := cs.openWebChannel(t, userTok, 1, cedarColl+"/"+missingDocRandID(), nil)
		rsWC := wc.until(missingDocIsCurrentOrRemove(1))
		if !missingDocIsCurrent(1)(rsWC[len(rsWC)-1]) {
			t.Fatalf("plain Cedar WebChannel missing: got %v, want CURRENT", rsWC[len(rsWC)-1])
		}
		wc.terminate()

		wo := cs.openGRPC(t, "owner")
		wo.addDoc(1, cedarColl+"/"+missingDocRandID(), nil)
		rsO := wo.until(missingDocIsCurrentOrRemove(1))
		if !missingDocIsCurrent(1)(rsO[len(rsO)-1]) {
			t.Fatalf("plain Cedar Bearer owner missing: got %v, want CURRENT", rsO[len(rsO)-1])
		}
		wo.cancel()
	})
}
