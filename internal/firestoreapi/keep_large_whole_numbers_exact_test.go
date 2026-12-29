package firestoreapi_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/firestore"
	pb "cloud.google.com/go/firestore/apiv1/firestorepb"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go/jetstream"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/firestoreapi"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/realtime"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

type exactIntFSUnsignedTokens struct{}

func (exactIntFSUnsignedTokens) Verify(_ context.Context, token string) (json.RawMessage, error) {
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

type exactIntFSPG struct {
	ln   net.Listener
	js   jetstream.JetStream
	sc   subject.Scope
	log  *commitlog.Log
	pool *pgxpool.Pool

	mu    sync.Mutex
	sqls  []string
	nextQ *query.Query
	conns []net.Conn
}

func newExactIntFSPG(t *testing.T, js jetstream.JetStream, sc subject.Scope, l *commitlog.Log) *exactIntFSPG {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &exactIntFSPG{ln: ln, js: js, sc: sc, log: l}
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
	cfg.MaxConns = 6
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

func (p *exactIntFSPG) setNextQuery(q *query.Query) {
	p.mu.Lock()
	p.nextQ = q
	p.mu.Unlock()
}

func (p *exactIntFSPG) takeNextQuery() *query.Query {
	p.mu.Lock()
	defer p.mu.Unlock()
	q := p.nextQ
	p.nextQ = nil
	return q
}

func (p *exactIntFSPG) serveConn(c net.Conn) {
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
			txStatus = p.exec(b, strings.TrimSpace(m.String), txStatus)
			if err := b.Flush(); err != nil {
				return
			}
		}
	}
}

type exactIntFSDoc struct {
	path     string
	seq      uint64
	rawNew   []byte
	rawTypes []byte
	parsed   map[string]any
	types    map[string]string
}

func (p *exactIntFSPG) exec(b *pgproto3.Backend, sql string, txStatus byte) byte {
	upper := strings.ToUpper(sql)
	switch {
	case strings.HasPrefix(upper, "BEGIN"):
		b.Send(&pgproto3.CommandComplete{CommandTag: []byte("BEGIN")})
		b.Send(&pgproto3.ReadyForQuery{TxStatus: 'T'})
		return 'T'
	case strings.HasPrefix(upper, "COMMIT"):
		b.Send(&pgproto3.CommandComplete{CommandTag: []byte("COMMIT")})
		b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		return 'I'
	case strings.HasPrefix(upper, "ROLLBACK"):
		b.Send(&pgproto3.CommandComplete{CommandTag: []byte("ROLLBACK")})
		b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		return 'I'
	}

	p.mu.Lock()
	p.sqls = append(p.sqls, sql)
	p.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if strings.Contains(sql, "projection_generations") {
		var applied uint64
		if st, err := p.js.Stream(ctx, p.sc.Stream()); err == nil {
			if info, err := st.Info(ctx); err == nil {
				applied = info.State.LastSeq
			}
		}
		b.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
			{Name: []byte("applied"), DataTypeOID: 20, DataTypeSize: 8, Format: 0},
		}})
		b.Send(&pgproto3.DataRow{Values: [][]byte{[]byte(strconv.FormatUint(applied, 10))}})
		b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
		b.Send(&pgproto3.ReadyForQuery{TxStatus: txStatus})
		return txStatus
	}

	if strings.Contains(sql, "deleted") && strings.Contains(sql, "WHERE path = ") {
		docPath := exactIntFSUnquoteAfter(sql, "WHERE path = ")
		b.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
			{Name: []byte("path"), DataTypeOID: 25, DataTypeSize: -1, Format: 0},
			{Name: []byte("data"), DataTypeOID: 3802, DataTypeSize: -1, Format: 0},
			{Name: []byte("seq"), DataTypeOID: 20, DataTypeSize: 8, Format: 0},
			{Name: []byte("deleted"), DataTypeOID: 16, DataTypeSize: 1, Format: 0},
			{Name: []byte("create_time"), DataTypeOID: 1184, DataTypeSize: 8, Format: 0},
			{Name: []byte("update_time"), DataTypeOID: 1184, DataTypeSize: 8, Format: 0},
			{Name: []byte("types"), DataTypeOID: 3802, DataTypeSize: -1, Format: 0},
		}})
		if ev, seq, ok, err := p.log.Latest(ctx, docPath); err == nil && ok {
			rawNew, rawTypes := exactIntFSRawDoc(ev)
			b.Send(&pgproto3.DataRow{Values: [][]byte{
				[]byte(docPath), rawNew, []byte(strconv.FormatUint(seq, 10)), []byte("f"), nil, nil, rawTypes,
			}})
			b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
		} else {
			b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 0")})
		}
		b.Send(&pgproto3.ReadyForQuery{TxStatus: txStatus})
		return txStatus
	}

	nCols := exactIntFSCountCols(sql)
	if nCols < 6 {
		nCols = 6
	}
	fields := []pgproto3.FieldDescription{
		{Name: []byte("path"), DataTypeOID: 25, DataTypeSize: -1, Format: 0},
		{Name: []byte("data"), DataTypeOID: 3802, DataTypeSize: -1, Format: 0},
		{Name: []byte("seq"), DataTypeOID: 20, DataTypeSize: 8, Format: 0},
		{Name: []byte("create_time"), DataTypeOID: 1184, DataTypeSize: 8, Format: 0},
		{Name: []byte("update_time"), DataTypeOID: 1184, DataTypeSize: 8, Format: 0},
		{Name: []byte("types"), DataTypeOID: 3802, DataTypeSize: -1, Format: 0},
	}
	for i := 6; i < nCols; i++ {
		fields = append(fields, pgproto3.FieldDescription{Name: []byte(fmt.Sprintf("o%d", i)), DataTypeOID: 3802, DataTypeSize: -1, Format: 0})
	}
	b.Send(&pgproto3.RowDescription{Fields: fields})

	docs := p.liveDocs(ctx)
	q := p.takeNextQuery()
	var matched []exactIntFSDoc
	for _, d := range docs {
		if q != nil {
			if !q.Scope(d.path) || !query.Match(*q, query.Document{Path: d.path, Data: d.parsed, Types: d.types}) {
				continue
			}
		}
		matched = append(matched, d)
	}
	if q != nil {
		slices.SortFunc(matched, func(a, b exactIntFSDoc) int {
			c, _ := query.Compare(*q, query.Document{Path: a.path, Data: a.parsed, Types: a.types}, query.Document{Path: b.path, Data: b.parsed, Types: b.types})
			return c
		})
		if q.StartAt != "" || q.StartAfter != "" {
			tok := q.StartAt
			inclusive := true
			if tok == "" {
				tok = q.StartAfter
				inclusive = false
			}
			if cur, err := query.DecodeCursor(tok); err == nil {
				curData := map[string]any{}
				curTypes := map[string]string{}
				for i, o := range q.FieldOrders() {
					if i < len(cur.Values) {
						dec := json.NewDecoder(bytes.NewReader(cur.Values[i]))
						dec.UseNumber()
						var v any
						_ = dec.Decode(&v)
						curData[o.Field] = v
						if slices.Contains(cur.Doubles, i) {
							curTypes[o.Field] = "double"
						}
					}
				}
				curDoc := query.Document{Path: cur.Path, Data: curData, Types: curTypes}
				var kept []exactIntFSDoc
				for _, d := range matched {
					c, _ := query.Compare(*q, query.Document{Path: d.path, Data: d.parsed, Types: d.types}, curDoc)
					if (inclusive && c >= 0) || (!inclusive && c > 0) {
						kept = append(kept, d)
					}
				}
				matched = kept
			}
		}
		if q.Limit > 0 && len(matched) > q.Limit {
			matched = matched[:q.Limit]
		}
	}
	for _, d := range matched {
		row := [][]byte{[]byte(d.path), d.rawNew, []byte(strconv.FormatUint(d.seq, 10)), nil, nil, d.rawTypes}
		for i := 6; i < nCols; i++ {
			var ordRaw []byte
			if q != nil && i-6 < len(q.FieldOrders()) {
				if v, ok := query.Lookup(d.parsed, q.FieldOrders()[i-6].Field); ok {
					ordRaw, _ = json.Marshal(v)
				}
			}
			row = append(row, ordRaw)
		}
		b.Send(&pgproto3.DataRow{Values: row})
	}
	b.Send(&pgproto3.CommandComplete{CommandTag: []byte(fmt.Sprintf("SELECT %d", len(matched)))})
	b.Send(&pgproto3.ReadyForQuery{TxStatus: txStatus})
	return txStatus
}

func (p *exactIntFSPG) liveDocs(ctx context.Context) []exactIntFSDoc {
	st, err := p.js.Stream(ctx, p.sc.Stream())
	if err != nil {
		return nil
	}
	info, err := st.Info(ctx)
	if err != nil || info.State.LastSeq == 0 {
		return nil
	}
	byPath := map[string]exactIntFSDoc{}
	for seq := info.State.FirstSeq; seq <= info.State.LastSeq; seq++ {
		msg, err := st.GetMsg(ctx, seq)
		if err != nil {
			continue
		}
		_, docPath, err := subject.ParseDocument(msg.Subject)
		if err != nil {
			continue
		}
		var ev event.Event
		if err := json.Unmarshal(msg.Data, &ev); err != nil {
			continue
		}
		if event.Removes(ev.Type) {
			delete(byPath, docPath)
			continue
		}
		rawNew, rawTypes := exactIntFSRawDoc(&ev)
		var parsed map[string]any
		dec := json.NewDecoder(bytes.NewReader(rawNew))
		dec.UseNumber()
		_ = dec.Decode(&parsed)
		var ts map[string]string
		if len(rawTypes) > 0 {
			_ = json.Unmarshal(rawTypes, &ts)
		}
		byPath[docPath] = exactIntFSDoc{path: docPath, seq: seq, rawNew: rawNew, rawTypes: rawTypes, parsed: parsed, types: ts}
	}
	out := make([]exactIntFSDoc, 0, len(byPath))
	for _, d := range byPath {
		out = append(out, d)
	}
	return out
}

func exactIntFSRawDoc(ev *event.Event) (rawNew, rawTypes []byte) {
	var raw struct {
		New   json.RawMessage `json:"new"`
		Types json.RawMessage `json:"types"`
	}
	_ = json.Unmarshal(ev.Data, &raw)
	if len(raw.New) == 0 || string(raw.New) == "null" {
		rawNew = []byte("{}")
	} else {
		rawNew = raw.New
	}
	if len(raw.Types) > 0 && string(raw.Types) != "null" {
		rawTypes = raw.Types
	}
	return rawNew, rawTypes
}

func exactIntFSUnquoteAfter(sql, marker string) string {
	_, rest, ok := strings.Cut(sql, marker)
	if !ok {
		return ""
	}
	rest = strings.TrimSpace(rest)
	if len(rest) < 2 || rest[0] != '\'' {
		return ""
	}
	var out strings.Builder
	for i := 1; i < len(rest); i++ {
		if rest[i] == '\'' {
			if i+1 < len(rest) && rest[i+1] == '\'' {
				out.WriteByte('\'')
				i++
				continue
			}
			break
		}
		out.WriteByte(rest[i])
	}
	return out.String()
}

func exactIntFSCountCols(sql string) int {
	upper := strings.ToUpper(sql)
	fromIdx := strings.Index(upper, " FROM ")
	if fromIdx < 0 || !strings.HasPrefix(upper, "SELECT ") {
		return 6
	}
	cols := sql[len("SELECT "):fromIdx]
	count, depth, inStr := 1, 0, false
	for i := 0; i < len(cols); i++ {
		c := cols[i]
		if inStr {
			if c == '\'' {
				inStr = false
			}
			continue
		}
		switch c {
		case '\'':
			inStr = true
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				count++
			}
		}
	}
	return count
}

type exactIntFSStack struct {
	sdk  *firestore.Client
	grpc pb.FirestoreClient
	rest *httptest.Server
	db   string
	root string
}

func newExactIntFSStack(t *testing.T) exactIntFSStack {
	t.Helper()
	_, js := testenv.NATS(t)
	sc := subject.Scope{Project: "acme", Env: "dev", Database: "default"}
	l := &commitlog.Log{JS: js, Scope: sc}
	if err := l.Ensure(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	pg := newExactIntFSPG(t, js, sc, l)

	dir := t.TempDir()
	const schema = `
entity Collection;
entity User;
entity Doc in [Collection];
action "get", "list", "create", "update", "delete" appliesTo {
  principal: [User],
  resource: [Doc],
  context: { now: datetime, updateMask?: Set<String>, limit?: Long, approval?: String }
};
`
	if err := os.WriteFile(dir+"/schema.cedarschema", []byte(schema), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/policies.cedar", []byte(`permit(principal, action, resource);`), 0o600); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	api := &dataapi.API{
		Log: l, Store: &projection.Store{Pool: pg.pool}, Rules: rules.New(rs),
		Types: map[string]string{"*": "Doc"}, Source: "//flyerbase/test/fs-exact",
		Verifier: exactIntFSUnsignedTokens{}, AllowUnindexed: true,
	}
	baseData := api.Handler()
	dataHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/query" {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			var qr dataapi.QueryRequest
			dec := json.NewDecoder(bytes.NewReader(body))
			dec.UseNumber()
			if dec.Decode(&qr) == nil {
				if nq, err := qr.Normalize(); err == nil {
					pg.setNextQuery(&nq)
				}
			}
		}
		baseData.ServeHTTP(w, r)
	})
	dataSrv := httptest.NewServer(dataHandler)

	gw := &realtime.Gateway{API: api, JS: js, Scope: sc, Heartbeat: time.Hour}
	baseRT := gw.Handler()
	rtHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rawQ := r.URL.Query().Get("query"); rawQ != "" {
			var q query.Query
			dec := json.NewDecoder(strings.NewReader(rawQ))
			dec.UseNumber()
			if dec.Decode(&q) == nil {
				if nq, err := q.Normalize(); err == nil {
					pg.setNextQuery(&nq)
				}
			}
		}
		baseRT.ServeHTTP(w, r)
	})
	rtSrv := httptest.NewServer(rtHandler)

	fsSrv := firestoreapi.New(firestoreapi.Config{
		Flyerbase: dataSrv.URL,
		Realtime:  rtSrv.URL,
		Emulator:  true,
	})
	gs := grpc.NewServer()
	fsSrv.Register(gs)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = gs.Serve(ln) }()
	restSrv := httptest.NewServer(fsSrv.HTTPHandler())

	conn, err := grpc.NewClient(ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	sdkClient, err := firestore.NewClient(t.Context(), "test-proj",
		option.WithGRPCConn(conn),
		option.WithoutAuthentication(),
	)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_ = sdkClient.Close()
		_ = conn.Close()
		restSrv.Close()
		gs.Stop()
		_ = ln.Close()
		rtSrv.CloseClientConnections()
		rtSrv.Close()
		gw.Close()
		dataSrv.Close()
	})

	db := "projects/test-proj/databases/(default)"
	return exactIntFSStack{
		sdk:  sdkClient,
		grpc: pb.NewFirestoreClient(conn),
		rest: restSrv,
		db:   db,
		root: db + "/documents",
	}
}

func exactIntFSAuthCtx(ctx context.Context) context.Context {
	return metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer owner"))
}

func exactIntFSVal(n int64) *pb.Value {
	return &pb.Value{ValueType: &pb.Value_IntegerValue{IntegerValue: n}}
}

func exactIntFSDbl(f float64) *pb.Value {
	return &pb.Value{ValueType: &pb.Value_DoubleValue{DoubleValue: f}}
}

func exactIntFSRandLarge(neg bool) int64 {
	const lo = int64(1)<<53 + 1
	const span = math.MaxInt64 - lo - 100
	n := lo + rand.Int64N(span)
	if n%2 == 0 {
		n++
	}
	if neg {
		return -n
	}
	return n
}

func TestKeepLargeWholeNumbersExactFirestoreWritesAndReads(t *testing.T) {
	s := newExactIntFSStack(t)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	gctx := exactIntFSAuthCtx(ctx)

	rPos := exactIntFSRandLarge(false)
	rNeg := exactIntFSRandLarge(true)

	docData := map[string]any{
		"over":    int64(9007199254740993),
		"even":    int64(9007199254740992),
		"negOver": int64(-9007199254740993),
		"max":     int64(math.MaxInt64),
		"min":     int64(math.MinInt64),
		"rPos":    rPos,
		"rNeg":    rNeg,
		"dbl":     float64(9007199254740992),
		"fiveDbl": float64(5.0),
		"nested":  map[string]any{"k": int64(math.MaxInt64 - 1)},
		"list":    []any{int64(9007199254740993), int64(math.MinInt64)},
		"mil":     []any{map[string]any{"id": rPos, "min": int64(math.MinInt64)}},
	}

	checkSnap := func(label string, path string) {
		t.Helper()
		snap, err := s.sdk.Doc(path).Get(gctx)
		if err != nil {
			t.Fatalf("%s Get %s: %v", label, path, err)
		}
		m := snap.Data()
		wantInt := func(k string, got any, want int64) {
			t.Helper()
			v, ok := got.(int64)
			if !ok || v != want {
				t.Fatalf("%s.%s: got %T (%v), want int64(%d)", label, k, got, got, want)
			}
		}
		wantInt("over", m["over"], 9007199254740993)
		wantInt("even", m["even"], 9007199254740992)
		wantInt("negOver", m["negOver"], -9007199254740993)
		wantInt("max", m["max"], math.MaxInt64)
		wantInt("min", m["min"], math.MinInt64)
		wantInt("rPos", m["rPos"], rPos)
		wantInt("rNeg", m["rNeg"], rNeg)
		if f, ok := m["dbl"].(float64); !ok || f != float64(9007199254740992) {
			t.Fatalf("%s.dbl: got %T (%v), want float64(9007199254740992)", label, m["dbl"], m["dbl"])
		}
		if f, ok := m["fiveDbl"].(float64); !ok || f != 5.0 {
			t.Fatalf("%s.fiveDbl: got %T (%v), want float64(5)", label, m["fiveDbl"], m["fiveDbl"])
		}
		wantInt("nested.k", m["nested"].(map[string]any)["k"], math.MaxInt64-1)
		xs := m["list"].([]any)
		wantInt("list[0]", xs[0], 9007199254740993)
		wantInt("list[1]", xs[1], math.MinInt64)
		mil := m["mil"].([]any)[0].(map[string]any)
		wantInt("mil[0].id", mil["id"], rPos)
		wantInt("mil[0].min", mil["min"], math.MinInt64)
	}

	// Create
	if _, err := s.sdk.Doc("notes/created").Create(gctx, docData); err != nil {
		t.Fatalf("Create: %v", err)
	}
	checkSnap("create", "notes/created")

	// Set
	if _, err := s.sdk.Doc("notes/set").Set(gctx, docData); err != nil {
		t.Fatalf("Set: %v", err)
	}
	checkSnap("set", "notes/set")

	// Update
	if _, err := s.sdk.Doc("notes/set").Update(gctx, []firestore.Update{{Path: "over", Value: int64(9007199254740995)}}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	snap, err := s.sdk.Doc("notes/set").Get(gctx)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := snap.Data()["over"].(int64); !ok || v != 9007199254740995 {
		t.Fatalf("after Update over: got %T (%v), want 9007199254740995", snap.Data()["over"], snap.Data()["over"])
	}
	if v, ok := snap.Data()["min"].(int64); !ok || v != math.MinInt64 {
		t.Fatalf("after Update untouched min: got %T (%v), want MinInt64", snap.Data()["min"], snap.Data()["min"])
	}

	// Batch (via BulkWriter + gRPC Commit)
	bw := s.sdk.BulkWriter(gctx)
	if _, err := bw.Set(s.sdk.Doc("notes/batch1"), docData); err != nil {
		t.Fatalf("BulkWriter Set: %v", err)
	}
	bw.End()
	checkSnap("batch", "notes/batch1")

	// Transaction
	if err := s.sdk.RunTransaction(gctx, func(_ context.Context, tx *firestore.Transaction) error {
		d, err := tx.Get(s.sdk.Doc("notes/created"))
		if err != nil {
			return err
		}
		if v, ok := d.Data()["over"].(int64); !ok || v != 9007199254740993 {
			return fmt.Errorf("tx.Get over = %T (%v)", d.Data()["over"], d.Data()["over"])
		}
		return tx.Set(s.sdk.Doc("notes/tx"), docData)
	}); err != nil {
		t.Fatalf("RunTransaction: %v", err)
	}
	checkSnap("tx", "notes/tx")

	// REST endpoint read & write (POST :commit + GET document)
	commitURL := s.rest.URL + "/v1/" + s.root + ":commit"
	restBody := fmt.Sprintf(`{"writes":[{"update":{"name":%q,"fields":{"n":{"integerValue":"9007199254740993"},"min":{"integerValue":"-9223372036854775808"}}}}]}`, s.root+"/notes/restdoc")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, commitURL, strings.NewReader(restBody))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer owner")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	rb, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("REST commit: %d %s", res.StatusCode, rb)
	}
	restURL := s.rest.URL + "/v1/" + s.root + "/notes/restdoc"
	greq, _ := http.NewRequestWithContext(ctx, http.MethodGet, restURL, nil)
	greq.Header.Set("Authorization", "Bearer owner")
	gres, err := http.DefaultClient.Do(greq)
	if err != nil {
		t.Fatal(err)
	}
	gb, _ := io.ReadAll(gres.Body)
	_ = gres.Body.Close()
	if gres.StatusCode != http.StatusOK || !strings.Contains(string(gb), `"9007199254740993"`) || !strings.Contains(string(gb), `"-9223372036854775808"`) {
		t.Fatalf("REST GET lost precision: %d %s", gres.StatusCode, gb)
	}
}

func TestKeepLargeWholeNumbersExactFirestoreTransforms(t *testing.T) {
	s := newExactIntFSStack(t)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	gctx := exactIntFSAuthCtx(ctx)

	commit := func(ws ...*pb.Write) *pb.CommitResponse {
		t.Helper()
		res, err := s.grpc.Commit(gctx, &pb.CommitRequest{Database: s.db, Writes: ws})
		if err != nil {
			t.Fatalf("Commit: %v", err)
		}
		return res
	}
	get := func(id string) *pb.Document {
		t.Helper()
		d, err := s.grpc.GetDocument(gctx, &pb.GetDocumentRequest{Name: s.root + "/tr/" + id})
		if err != nil {
			t.Fatalf("GetDocument %s: %v", id, err)
		}
		return d
	}
	setDoc := func(id string, v *pb.Value) *pb.Write {
		return &pb.Write{Operation: &pb.Write_Update{Update: &pb.Document{
			Name:   s.root + "/tr/" + id,
			Fields: map[string]*pb.Value{"n": v},
		}}}
	}
	trWrite := func(id string, ft *pb.DocumentTransform_FieldTransform) *pb.Write {
		return &pb.Write{
			Operation:        &pb.Write_Update{Update: &pb.Document{Name: s.root + "/tr/" + id}},
			UpdateMask:       &pb.DocumentMask{},
			UpdateTransforms: []*pb.DocumentTransform_FieldTransform{ft},
		}
	}

	inc := func(v *pb.Value) *pb.DocumentTransform_FieldTransform {
		return &pb.DocumentTransform_FieldTransform{
			FieldPath:     "n",
			TransformType: &pb.DocumentTransform_FieldTransform_Increment{Increment: v},
		}
	}
	maxTr := func(v *pb.Value) *pb.DocumentTransform_FieldTransform {
		return &pb.DocumentTransform_FieldTransform{
			FieldPath:     "n",
			TransformType: &pb.DocumentTransform_FieldTransform_Maximum{Maximum: v},
		}
	}
	minTr := func(v *pb.Value) *pb.DocumentTransform_FieldTransform {
		return &pb.DocumentTransform_FieldTransform{
			FieldPath:     "n",
			TransformType: &pb.DocumentTransform_FieldTransform_Minimum{Minimum: v},
		}
	}

	wantInt := func(label string, v *pb.Value, want int64) {
		t.Helper()
		iv, ok := v.GetValueType().(*pb.Value_IntegerValue)
		if !ok || iv.IntegerValue != want {
			t.Fatalf("%s: got %v, want IntegerValue(%d)", label, v, want)
		}
	}

	rOp := exactIntFSRandLarge(false)
	if rOp > math.MaxInt64-100 {
		rOp = math.MaxInt64 - 100
	}
	rNeg := exactIntFSRandLarge(true)

	// Test both single-write (direct path) and two-write-same-doc (fallback apply path).
	for _, twoWrites := range []bool{false, true} {
		mode := "direct"
		if twoWrites {
			mode = "fallback"
		}
		cases := []struct {
			name string
			init int64
			ft   *pb.DocumentTransform_FieldTransform
			want int64
		}{
			{"inc_over_2p53", 9007199254740992, inc(exactIntFSVal(1)), 9007199254740993},
			{"inc_big_operand", 1, inc(exactIntFSVal(9007199254740992)), 9007199254740993},
			{"inc_random", rOp, inc(exactIntFSVal(3)), rOp + 3},
			{"inc_clamp_max", math.MaxInt64, inc(exactIntFSVal(1)), math.MaxInt64},
			{"inc_clamp_min", math.MinInt64, inc(exactIntFSVal(-1)), math.MinInt64},
			{"inc_max_minus_1", math.MaxInt64, inc(exactIntFSVal(-1)), math.MaxInt64 - 1},
			{"inc_min_plus_1", math.MinInt64, inc(exactIntFSVal(1)), math.MinInt64 + 1},
			{"max_exact", rOp - 1, maxTr(exactIntFSVal(rOp)), rOp},
			{"min_exact", rOp, minTr(exactIntFSVal(rOp - 1)), rOp - 1},
		}
		for i, tc := range cases {
			id := fmt.Sprintf("%s_%d", mode, i)
			var trRes *pb.Value
			if twoWrites {
				res := commit(setDoc(id, exactIntFSVal(tc.init)), trWrite(id, tc.ft))
				trRes = res.GetWriteResults()[1].GetTransformResults()[0]
			} else {
				commit(setDoc(id, exactIntFSVal(tc.init)))
				res := commit(trWrite(id, tc.ft))
				trRes = res.GetWriteResults()[0].GetTransformResults()[0]
			}
			wantInt(mode+"/"+tc.name+" result", trRes, tc.want)
			wantInt(mode+"/"+tc.name+" stored", get(id).GetFields()["n"], tc.want)
		}
	}

	// Fallback maximum on a missing field with negative large integer must set the negative value, not 0.
	emptyDoc := &pb.Write{Operation: &pb.Write_Update{Update: &pb.Document{Name: s.root + "/tr/miss_max"}}}
	missMaxRes := commit(emptyDoc, trWrite("miss_max", maxTr(exactIntFSVal(rNeg))))
	wantInt("fallback/missing_max result", missMaxRes.GetWriteResults()[1].GetTransformResults()[0], rNeg)
	wantInt("fallback/missing_max stored", get("miss_max").GetFields()["n"], rNeg)

	// Nested field transform over Firestore endpoint.
	commit(&pb.Write{Operation: &pb.Write_Update{Update: &pb.Document{
		Name: s.root + "/tr/nested",
		Fields: map[string]*pb.Value{"stats": {ValueType: &pb.Value_MapValue{MapValue: &pb.MapValue{
			Fields: map[string]*pb.Value{"count": exactIntFSVal(rOp)},
		}}}},
	}}})
	nestedRes := commit(&pb.Write{
		Operation:  &pb.Write_Update{Update: &pb.Document{Name: s.root + "/tr/nested"}},
		UpdateMask: &pb.DocumentMask{},
		UpdateTransforms: []*pb.DocumentTransform_FieldTransform{{
			FieldPath:     "stats.count",
			TransformType: &pb.DocumentTransform_FieldTransform_Increment{Increment: exactIntFSVal(2)},
		}},
	})
	wantInt("nested increment result", nestedRes.GetWriteResults()[0].GetTransformResults()[0], rOp+2)

	// Mixed integer + double fraction yields DoubleValue.
	commit(setDoc("mix", exactIntFSVal(10)))
	res := commit(trWrite("mix", inc(exactIntFSDbl(0.5))))
	dv, ok := res.GetWriteResults()[0].GetTransformResults()[0].GetValueType().(*pb.Value_DoubleValue)
	if !ok || dv.DoubleValue != 10.5 {
		t.Fatalf("mixed increment result: got %v, want DoubleValue(10.5)", res.GetWriteResults()[0].GetTransformResults()[0])
	}

	arrVal := func(ns ...int64) *pb.Value {
		vals := make([]*pb.Value, len(ns))
		for i, n := range ns {
			vals[i] = exactIntFSVal(n)
		}
		return &pb.Value{ValueType: &pb.Value_ArrayValue{ArrayValue: &pb.ArrayValue{Values: vals}}}
	}
	wantArr := func(label string, v *pb.Value, want ...int64) {
		t.Helper()
		got := v.GetArrayValue().GetValues()
		if len(got) != len(want) {
			t.Fatalf("%s: got %v, want %v", label, v, want)
		}
		for i, n := range want {
			wantInt(fmt.Sprintf("%s[%d]", label, i), got[i], n)
		}
	}
	union := func(ns ...int64) *pb.DocumentTransform_FieldTransform {
		return &pb.DocumentTransform_FieldTransform{
			FieldPath: "xs",
			TransformType: &pb.DocumentTransform_FieldTransform_AppendMissingElements{
				AppendMissingElements: &pb.ArrayValue{Values: arrVal(ns...).GetArrayValue().GetValues()},
			},
		}
	}
	remove := func(ns ...int64) *pb.DocumentTransform_FieldTransform {
		return &pb.DocumentTransform_FieldTransform{
			FieldPath: "xs",
			TransformType: &pb.DocumentTransform_FieldTransform_RemoveAllFromArray{
				RemoveAllFromArray: &pb.ArrayValue{Values: arrVal(ns...).GetArrayValue().GetValues()},
			},
		}
	}

	// Direct list union/remove tell 9007199254740992 and 9007199254740993 apart.
	commit(&pb.Write{Operation: &pb.Write_Update{Update: &pb.Document{
		Name:   s.root + "/tr/arrd",
		Fields: map[string]*pb.Value{"xs": arrVal(9007199254740992)},
	}}})
	commit(&pb.Write{
		Operation:        &pb.Write_Update{Update: &pb.Document{Name: s.root + "/tr/arrd"}},
		UpdateMask:       &pb.DocumentMask{},
		UpdateTransforms: []*pb.DocumentTransform_FieldTransform{union(9007199254740993)},
	})
	wantArr("direct union", get("arrd").GetFields()["xs"], 9007199254740992, 9007199254740993)
	commit(&pb.Write{
		Operation:        &pb.Write_Update{Update: &pb.Document{Name: s.root + "/tr/arrd"}},
		UpdateMask:       &pb.DocumentMask{},
		UpdateTransforms: []*pb.DocumentTransform_FieldTransform{remove(9007199254740993)},
	})
	wantArr("direct remove", get("arrd").GetFields()["xs"], 9007199254740992)

	// One commit sets the list, then unions and removes 9007199254740993 (fallback path).
	commit(
		&pb.Write{Operation: &pb.Write_Update{Update: &pb.Document{
			Name:   s.root + "/tr/arrf",
			Fields: map[string]*pb.Value{"xs": arrVal(9007199254740992)},
		}}},
		&pb.Write{
			Operation:        &pb.Write_Update{Update: &pb.Document{Name: s.root + "/tr/arrf"}},
			UpdateMask:       &pb.DocumentMask{},
			UpdateTransforms: []*pb.DocumentTransform_FieldTransform{union(9007199254740993)},
		},
		&pb.Write{
			Operation:        &pb.Write_Update{Update: &pb.Document{Name: s.root + "/tr/arrf"}},
			UpdateMask:       &pb.DocumentMask{},
			UpdateTransforms: []*pb.DocumentTransform_FieldTransform{remove(9007199254740993)},
		},
	)
	wantArr("fallback union then remove", get("arrf").GetFields()["xs"], 9007199254740992)
}

func TestKeepLargeWholeNumbersExactFirestoreQueryAndListen(t *testing.T) {
	s := newExactIntFSStack(t)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	gctx := exactIntFSAuthCtx(ctx)

	seed := map[string]int64{
		"a-min": math.MinInt64,
		"b-92":  9007199254740992,
		"c-93":  9007199254740993,
		"d-94":  9007199254740994,
		"e-max": math.MaxInt64,
	}
	for id, n := range seed {
		if _, err := s.sdk.Doc("q/"+id).Set(gctx, map[string]any{"n": n, "nested": map[string]any{"id": n}}); err != nil {
			t.Fatalf("seed q/%s: %v", id, err)
		}
	}

	col := s.sdk.Collection("q")
	ids := func(ds []*firestore.DocumentSnapshot) []string {
		out := make([]string, len(ds))
		for i, d := range ds {
			out[i] = d.Ref.ID
		}
		return out
	}

	// 1. where n == 9007199254740993 finds c-93 and not b-92.
	ds, err := col.Where("n", "==", int64(9007199254740993)).Documents(gctx).GetAll()
	if err != nil {
		t.Fatalf("query ==: %v", err)
	}
	if !slices.Equal(ids(ds), []string{"c-93"}) {
		t.Fatalf("where n == 9007199254740993: got %v, want [c-93]", ids(ds))
	}
	if v, ok := ds[0].Data()["n"].(int64); !ok || v != 9007199254740993 {
		t.Fatalf("query == value: got %T (%v)", ds[0].Data()["n"], ds[0].Data()["n"])
	}

	// 2. Range, order, StartAfter, EndAt, EndBefore (tests firestoreapi pastEnd / compareValues).
	ds, err = col.Where("n", ">", int64(9007199254740992)).OrderBy("n", firestore.Asc).Documents(gctx).GetAll()
	if err != nil {
		t.Fatalf("query >: %v", err)
	}
	if !slices.Equal(ids(ds), []string{"c-93", "d-94", "e-max"}) {
		t.Fatalf("where n > 9007199254740992: got %v, want [c-93 d-94 e-max]", ids(ds))
	}

	ds, err = col.OrderBy("n", firestore.Asc).EndAt(int64(9007199254740992)).Documents(gctx).GetAll()
	if err != nil {
		t.Fatalf("query EndAt: %v", err)
	}
	if !slices.Equal(ids(ds), []string{"a-min", "b-92"}) {
		t.Fatalf("EndAt(9007199254740992): got %v, want [a-min b-92] (must exclude 9007199254740993)", ids(ds))
	}

	ds, err = col.OrderBy("n", firestore.Asc).EndBefore(int64(9007199254740993)).Documents(gctx).GetAll()
	if err != nil {
		t.Fatalf("query EndBefore: %v", err)
	}
	if !slices.Equal(ids(ds), []string{"a-min", "b-92"}) {
		t.Fatalf("EndBefore(9007199254740993): got %v, want [a-min b-92]", ids(ds))
	}

	ds, err = col.OrderBy("n", firestore.Asc).EndAt(float64(9007199254740992)).Documents(gctx).GetAll()
	if err != nil {
		t.Fatalf("query EndAt float64: %v", err)
	}
	if !slices.Equal(ids(ds), []string{"a-min", "b-92"}) {
		t.Fatalf("EndAt(float64(9007199254740992)): got %v, want [a-min b-92]", ids(ds))
	}

	ds, err = col.OrderBy("n", firestore.Asc).StartAt(int64(9007199254740993)).Documents(gctx).GetAll()
	if err != nil {
		t.Fatalf("query StartAt: %v", err)
	}
	if !slices.Equal(ids(ds), []string{"c-93", "d-94", "e-max"}) {
		t.Fatalf("StartAt(9007199254740993): got %v, want [c-93 d-94 e-max]", ids(ds))
	}

	ds, err = col.OrderBy("n", firestore.Asc).StartAfter(int64(9007199254740993)).Documents(gctx).GetAll()
	if err != nil {
		t.Fatalf("query StartAfter: %v", err)
	}
	if !slices.Equal(ids(ds), []string{"d-94", "e-max"}) {
		t.Fatalf("StartAfter(9007199254740993): got %v, want [d-94 e-max]", ids(ds))
	}

	// 3. Firestore Listen (both initial snapshot and live updates) must deliver exact int64 values,
	//    and EndAt on a Listen target must distinguish 9007199254740992 from 9007199254740993.
	docIt := s.sdk.Doc("q/c-93").Snapshots(gctx)
	defer docIt.Stop()
	docSnap, err := docIt.Next()
	if err != nil {
		t.Fatalf("doc listen initial: %v", err)
	}
	if v, ok := docSnap.Data()["n"].(int64); !ok || v != 9007199254740993 {
		t.Fatalf("doc listen snapshot n: got %T (%v), want int64(9007199254740993)", docSnap.Data()["n"], docSnap.Data()["n"])
	}
	if _, err := s.sdk.Doc("q/c-93").Set(gctx, map[string]any{"n": int64(math.MaxInt64), "nested": map[string]any{"id": int64(math.MinInt64)}}); err != nil {
		t.Fatalf("update for listen: %v", err)
	}
	for {
		snap, err := docIt.Next()
		if err != nil {
			t.Fatalf("doc listen change: %v", err)
		}
		if v, ok := snap.Data()["n"].(int64); ok && v == math.MaxInt64 {
			if nv, ok := snap.Data()["nested"].(map[string]any)["id"].(int64); !ok || nv != math.MinInt64 {
				t.Fatalf("doc listen change nested.id: got %T (%v), want MinInt64", snap.Data()["nested"].(map[string]any)["id"], snap.Data()["nested"].(map[string]any)["id"])
			}
			break
		}
	}

	qIt := col.OrderBy("n", firestore.Asc).EndAt(int64(9007199254740992)).Snapshots(gctx)
	defer qIt.Stop()
	qSnap, err := qIt.Next()
	if err != nil {
		t.Fatalf("query listen initial: %v", err)
	}
	qDocs, err := qSnap.Documents.GetAll()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids(qDocs), []string{"a-min", "b-92"}) {
		t.Fatalf("query listen EndAt(9007199254740992): got %v, want [a-min b-92]", ids(qDocs))
	}
	if v, ok := qDocs[0].Data()["n"].(int64); !ok || v != math.MinInt64 {
		t.Fatalf("query listen a-min: got %T (%v), want MinInt64", qDocs[0].Data()["n"], qDocs[0].Data()["n"])
	}
}
