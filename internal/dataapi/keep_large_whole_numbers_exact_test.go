package dataapi_test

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

	cedar "github.com/cedar-policy/cedar-go/types"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// exactIntPG is a minimal in-process Postgres wire backend backed by the commit
// log, so dataapi.API.Get and dataapi.API.Query run through projection.Store
// without an external Postgres instance.
type exactIntPG struct {
	ln   net.Listener
	js   jetstream.JetStream
	sc   subject.Scope
	log  *commitlog.Log
	pool *pgxpool.Pool

	mu        sync.Mutex
	sqls      []string
	nextQuery *query.Query
	conns     []net.Conn
}

func newExactIntPG(t *testing.T, js jetstream.JetStream, sc subject.Scope, l *commitlog.Log) *exactIntPG {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &exactIntPG{ln: ln, js: js, sc: sc, log: l}
	go p.serve()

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

func (p *exactIntPG) serve() {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.mu.Lock()
		p.conns = append(p.conns, c)
		p.mu.Unlock()
		go p.handleConn(c)
	}
}

func (p *exactIntPG) recordSQL(s string) {
	p.mu.Lock()
	p.sqls = append(p.sqls, s)
	p.mu.Unlock()
}

func (p *exactIntPG) lastSQL() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.sqls) == 0 {
		return ""
	}
	return p.sqls[len(p.sqls)-1]
}

func (p *exactIntPG) setNextQuery(q *query.Query) {
	p.mu.Lock()
	p.nextQuery = q
	p.mu.Unlock()
}

func (p *exactIntPG) takeNextQuery() *query.Query {
	p.mu.Lock()
	defer p.mu.Unlock()
	q := p.nextQuery
	p.nextQuery = nil
	return q
}

func (p *exactIntPG) handleConn(c net.Conn) {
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
			txStatus = p.execQuery(b, strings.TrimSpace(m.String), txStatus)
			if err := b.Flush(); err != nil {
				return
			}
		}
	}
}

func (p *exactIntPG) execQuery(b *pgproto3.Backend, sql string, txStatus byte) byte {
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

	p.recordSQL(sql)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if strings.Contains(sql, "projection_generations") {
		applied := p.lastSeq(ctx)
		b.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
			{Name: []byte("applied"), DataTypeOID: 20, DataTypeSize: 8, Format: 0},
		}})
		b.Send(&pgproto3.DataRow{Values: [][]byte{[]byte(strconv.FormatUint(applied, 10))}})
		b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
		b.Send(&pgproto3.ReadyForQuery{TxStatus: txStatus})
		return txStatus
	}

	// Store.Get selects path, data, seq, deleted, create_time, update_time, types.
	if strings.Contains(sql, "deleted") && strings.Contains(sql, "WHERE path = ") {
		docPath := exactIntSQLStringAfter(sql, "WHERE path = ")
		b.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
			{Name: []byte("path"), DataTypeOID: 25, DataTypeSize: -1, Format: 0},
			{Name: []byte("data"), DataTypeOID: 3802, DataTypeSize: -1, Format: 0},
			{Name: []byte("seq"), DataTypeOID: 20, DataTypeSize: 8, Format: 0},
			{Name: []byte("deleted"), DataTypeOID: 16, DataTypeSize: 1, Format: 0},
			{Name: []byte("create_time"), DataTypeOID: 1184, DataTypeSize: 8, Format: 0},
			{Name: []byte("update_time"), DataTypeOID: 1184, DataTypeSize: 8, Format: 0},
			{Name: []byte("types"), DataTypeOID: 3802, DataTypeSize: -1, Format: 0},
		}})
		ev, seq, ok, err := p.log.Latest(ctx, docPath)
		if err == nil && ok {
			rawNew, rawTypes := exactIntRawDocData(ev)
			b.Send(&pgproto3.DataRow{Values: [][]byte{
				[]byte(docPath),
				rawNew,
				[]byte(strconv.FormatUint(seq, 10)),
				[]byte("f"),
				nil,
				nil,
				rawTypes,
			}})
			b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
		} else {
			b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 0")})
		}
		b.Send(&pgproto3.ReadyForQuery{TxStatus: txStatus})
		return txStatus
	}

	// Store.Query selects 6 fixed columns plus one per field order.
	nCols := exactIntCountSelectCols(sql)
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
		fields = append(fields, pgproto3.FieldDescription{Name: []byte(fmt.Sprintf("ord_%d", i-6)), DataTypeOID: 3802, DataTypeSize: -1, Format: 0})
	}
	b.Send(&pgproto3.RowDescription{Fields: fields})

	docs := p.liveDocs(ctx)
	q := p.takeNextQuery()
	var matched []exactIntStoredDoc
	for _, d := range docs {
		if q != nil {
			if !q.Scope(d.path) || !query.Match(*q, query.Document{Path: d.path, Data: d.parsed, Types: d.types}) {
				continue
			}
		}
		matched = append(matched, d)
	}
	if q != nil {
		slices.SortFunc(matched, func(a, b exactIntStoredDoc) int {
			c, _ := query.Compare(*q, query.Document{Path: a.path, Data: a.parsed, Types: a.types}, query.Document{Path: b.path, Data: b.parsed, Types: b.types})
			return c
		})
		if q.Limit > 0 && len(matched) > q.Limit {
			matched = matched[:q.Limit]
		}
	}
	for _, d := range matched {
		row := [][]byte{
			[]byte(d.path),
			d.rawNew,
			[]byte(strconv.FormatUint(d.seq, 10)),
			nil,
			nil,
			d.rawTypes,
		}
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

type exactIntStoredDoc struct {
	path     string
	seq      uint64
	rawNew   []byte
	rawTypes []byte
	parsed   map[string]any
	types    map[string]string
}

func (p *exactIntPG) lastSeq(ctx context.Context) uint64 {
	st, err := p.js.Stream(ctx, p.sc.Stream())
	if err != nil {
		return 0
	}
	info, err := st.Info(ctx)
	if err != nil {
		return 0
	}
	return info.State.LastSeq
}

func (p *exactIntPG) liveDocs(ctx context.Context) []exactIntStoredDoc {
	st, err := p.js.Stream(ctx, p.sc.Stream())
	if err != nil {
		return nil
	}
	info, err := st.Info(ctx)
	if err != nil || info.State.LastSeq == 0 {
		return nil
	}
	byPath := map[string]exactIntStoredDoc{}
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
		rawNew, rawTypes := exactIntRawDocData(&ev)
		var parsed map[string]any
		dec := json.NewDecoder(bytes.NewReader(rawNew))
		dec.UseNumber()
		_ = dec.Decode(&parsed)
		var ts map[string]string
		if len(rawTypes) > 0 {
			_ = json.Unmarshal(rawTypes, &ts)
		}
		byPath[docPath] = exactIntStoredDoc{
			path: docPath, seq: seq, rawNew: rawNew, rawTypes: rawTypes, parsed: parsed, types: ts,
		}
	}
	out := make([]exactIntStoredDoc, 0, len(byPath))
	for _, d := range byPath {
		out = append(out, d)
	}
	return out
}

func exactIntRawDocData(ev *event.Event) (rawNew, rawTypes []byte) {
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

func exactIntSQLStringAfter(sql, marker string) string {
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

func exactIntCountSelectCols(sql string) int {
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

type exactIntEnv struct {
	t   *testing.T
	srv *httptest.Server
	api *dataapi.API
	log *commitlog.Log
	pg  *exactIntPG
}

func newExactIntEnv(t *testing.T, schema, policies string, colTypes map[string]string) *exactIntEnv {
	t.Helper()
	_, js := testenv.NATS(t)
	sc := subject.Scope{Project: "acme", Env: "dev", Database: "default"}
	l := &commitlog.Log{JS: js, Scope: sc}
	if err := l.Ensure(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	pg := newExactIntPG(t, js, sc, l)
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/schema.cedarschema", []byte(schema), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/policies.cedar", []byte(policies), 0o600); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatalf("load rules: %v", err)
	}
	eng := rules.New(rs)
	api := &dataapi.API{
		Log: l, Store: &projection.Store{Pool: pg.pool}, Rules: eng, Types: colTypes,
		Source: "//flyerbase/test/exact-int", TrustPayloadHeader: true, AllowUnindexed: true,
	}
	baseHandler := api.Handler()
	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		baseHandler.ServeHTTP(w, r)
	})
	srv := httptest.NewServer(wrapped)
	t.Cleanup(srv.Close)
	return &exactIntEnv{t: t, srv: srv, api: api, log: l, pg: pg}
}

func exactIntOpenEnv(t *testing.T) *exactIntEnv {
	t.Helper()
	const schema = `
entity Collection;
entity User;
entity Doc in [Collection];
action "get", "list", "create", "update", "delete" appliesTo {
  principal: [User],
  resource: [Doc],
  context: {
    now: datetime,
    updateMask?: Set<String>,
    limit?: Long,
    approval?: String,
  }
};
`
	const policies = `permit(principal, action, resource);`
	return newExactIntEnv(t, schema, policies, map[string]string{"*": "Doc"})
}

func exactIntToken(sub string) string {
	b, _ := json.Marshal(dataapi.Claims{Sub: sub})
	return base64.RawURLEncoding.EncodeToString(b)
}

func (e *exactIntEnv) rawCall(method, urlPath, body string, headers map[string]string) (int, []byte) {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(e.t.Context(), 10*time.Second)
	defer cancel()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, e.srv.URL+urlPath, rd)
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set(dataapi.PayloadHeader, exactIntToken("alice"))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	out, err := io.ReadAll(res.Body)
	if err != nil {
		e.t.Fatal(err)
	}
	return res.StatusCode, out
}

func exactIntDecodeMap(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("decode %s: %v", string(raw), err)
	}
	return m
}

func exactIntWantNumber(t *testing.T, what string, got any, want string) {
	t.Helper()
	n, ok := got.(json.Number)
	if !ok {
		t.Fatalf("%s: got %T (%v), want JSON number %s", what, got, got, want)
	}
	if n.String() != want {
		t.Fatalf("%s: got %s, want %s", what, n.String(), want)
	}
}

func exactIntRandLarge(neg bool) int64 {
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

func exactIntEventNewMap(t *testing.T, e *exactIntEnv, docPath string) (rawNew map[string]any, rawOld map[string]any, ev *event.Event) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ev, _, ok, err := e.log.Latest(ctx, docPath)
	if err != nil || !ok {
		t.Fatalf("log.Latest(%s): ok=%v err=%v", docPath, ok, err)
	}
	m := exactIntDecodeMap(t, ev.Data)
	rawNew, _ = m["new"].(map[string]any)
	rawOld, _ = m["old"].(map[string]any)
	return rawNew, rawOld, ev
}

// TestKeepLargeWholeNumbersExactDemo prints a short before/after demonstration
// of writing and reading back 9007199254740993, MaxInt64, and an exact increment.
func TestKeepLargeWholeNumbersExactDemo(t *testing.T) {
	e := exactIntOpenEnv(t)

	putStatus, putBody := e.rawCall("PUT", "/v1/documents/a/b", `{"n": 9007199254740993}`, nil)
	fmt.Printf("> PUT /v1/documents/a/b {\"n\": 9007199254740993}\n%d\n", putStatus)
	if putStatus != http.StatusOK {
		t.Fatalf("PUT failed: %d %s", putStatus, putBody)
	}

	getStatus, getBody := e.rawCall("GET", "/v1/documents/a/b", "", nil)
	gotDoc := exactIntDecodeMap(t, getBody)
	gotData, _ := gotDoc["data"].(map[string]any)
	gotN := fmt.Sprint(gotData["n"])
	fmt.Printf("> GET /v1/documents/a/b\n%d {\"n\":%s}\n", getStatus, gotN)

	incReq := `{"writes":[{"op":"update","path":"a/b","transforms":[{"field":"n","op":"increment","value":1}]}]}`
	incStatus, incBody := e.rawCall("POST", "/v1/batch", incReq, nil)
	incObj := exactIntDecodeMap(t, incBody)
	var incRes any
	if ws, ok := incObj["writes"].([]any); ok && len(ws) == 1 {
		if trs, ok := ws[0].(map[string]any)["transformResults"].([]any); ok && len(trs) == 1 {
			incRes = trs[0]
		}
	}
	fmt.Printf("> POST /v1/batch increment n by 1\n%d n=%v\n", incStatus, incRes)

	if getStatus != http.StatusOK || gotN != "9007199254740993" {
		t.Fatalf("read back %q, want 9007199254740993", gotN)
	}
	if incStatus != http.StatusOK || fmt.Sprint(incRes) != "9007199254740994" {
		t.Fatalf("increment returned %v, want 9007199254740994", incRes)
	}
}

func TestKeepLargeWholeNumbersExactWritesAndEvents(t *testing.T) {
	e := exactIntOpenEnv(t)
	rPos := exactIntRandLarge(false)
	rNeg := exactIntRandLarge(true)
	rPosStr := strconv.FormatInt(rPos, 10)
	rNegStr := strconv.FormatInt(rNeg, 10)

	// Nested payload with both limits, neighbors, odd numbers above 2^53, nested
	// maps, lists, maps inside lists, and odd/quoted field names.
	payload := fmt.Sprintf(`{
		"over": 9007199254740993,
		"even": 9007199254740992,
		"negOver": -9007199254740993,
		"max": 9223372036854775807,
		"min": -9223372036854775808,
		"rPos": %s,
		"rNeg": %s,
		"nested": {"a.b": 9223372036854775806, "ünï": -9223372036854775807},
		"list": [9007199254740993, -9223372036854775808, 9223372036854775807],
		"mapsInList": [{"id": %s, "inner": [{"k": -9223372036854775808}]}]
	}`, rPosStr, rNegStr, rPosStr)

	checkDoc := func(label, docPath string) {
		t.Helper()
		st, body := e.rawCall("GET", "/v1/documents/"+docPath, "", nil)
		if st != http.StatusOK {
			t.Fatalf("%s GET %s: %d %s", label, docPath, st, body)
		}
		got := exactIntDecodeMap(t, body)["data"].(map[string]any)
		checkFields := func(where string, m map[string]any) {
			t.Helper()
			exactIntWantNumber(t, where+".over", m["over"], "9007199254740993")
			exactIntWantNumber(t, where+".even", m["even"], "9007199254740992")
			exactIntWantNumber(t, where+".negOver", m["negOver"], "-9007199254740993")
			exactIntWantNumber(t, where+".max", m["max"], "9223372036854775807")
			exactIntWantNumber(t, where+".min", m["min"], "-9223372036854775808")
			exactIntWantNumber(t, where+".rPos", m["rPos"], rPosStr)
			exactIntWantNumber(t, where+".rNeg", m["rNeg"], rNegStr)
			nested := m["nested"].(map[string]any)
			exactIntWantNumber(t, where+".nested.a.b", nested["a.b"], "9223372036854775806")
			exactIntWantNumber(t, where+".nested.ünï", nested["ünï"], "-9223372036854775807")
			list := m["list"].([]any)
			exactIntWantNumber(t, where+".list[0]", list[0], "9007199254740993")
			exactIntWantNumber(t, where+".list[1]", list[1], "-9223372036854775808")
			exactIntWantNumber(t, where+".list[2]", list[2], "9223372036854775807")
			mil := m["mapsInList"].([]any)
			entry := mil[0].(map[string]any)
			exactIntWantNumber(t, where+".mapsInList[0].id", entry["id"], rPosStr)
			inner := entry["inner"].([]any)[0].(map[string]any)
			exactIntWantNumber(t, where+".mapsInList[0].inner[0].k", inner["k"], "-9223372036854775808")
		}
		checkFields(label+" GET", got)

		evNew, _, ev := exactIntEventNewMap(t, e, docPath)
		checkFields(label+" event.Data", evNew)

		// Event.Document() must also round-trip exact numbers.
		dd, err := ev.Document()
		if err != nil {
			t.Fatalf("%s ev.Document: %v", label, err)
		}
		remarshaled, err := json.Marshal(dd.New)
		if err != nil {
			t.Fatalf("%s marshal dd.New: %v", label, err)
		}
		checkFields(label+" ev.Document()", exactIntDecodeMap(t, remarshaled))

		if got, ok := ev.Attribute("data.new.over"); !ok || got != "9007199254740993" {
			t.Fatalf("%s Attribute(data.new.over)=%q ok=%v, want 9007199254740993", label, got, ok)
		}
		if got, ok := ev.Attribute("data.new.min"); !ok || got != "-9223372036854775808" {
			t.Fatalf("%s Attribute(data.new.min)=%q ok=%v, want -9223372036854775808", label, got, ok)
		}
	}

	// 1. Create (POST)
	if st, b := e.rawCall("POST", "/v1/documents/docs/created", payload, nil); st != http.StatusCreated {
		t.Fatalf("create: %d %s", st, b)
	}
	checkDoc("create", "docs/created")

	// 2. Set (PUT)
	if st, b := e.rawCall("PUT", "/v1/documents/docs/set", payload, nil); st != http.StatusOK {
		t.Fatalf("set: %d %s", st, b)
	}
	checkDoc("set", "docs/set")

	// 3. Update (PATCH) preserving sibling large numbers and recording exact Old in event.
	if st, b := e.rawCall("PATCH", "/v1/documents/docs/set?updateMask=over,nested.%60a.b%60",
		`{"over": 9007199254740995, "nested": {"a.b": 9223372036854775807}}`, nil); st != http.StatusOK {
		t.Fatalf("patch: %d %s", st, b)
	}
	evNew, evOld, _ := exactIntEventNewMap(t, e, "docs/set")
	exactIntWantNumber(t, "patch event.new.over", evNew["over"], "9007199254740995")
	exactIntWantNumber(t, "patch event.old.over", evOld["over"], "9007199254740993")
	exactIntWantNumber(t, "patch event.new.min (untouched)", evNew["min"], "-9223372036854775808")
	exactIntWantNumber(t, "patch event.new.nested.a.b", evNew["nested"].(map[string]any)["a.b"], "9223372036854775807")
	exactIntWantNumber(t, "patch event.new.nested.ünï (untouched)", evNew["nested"].(map[string]any)["ünï"], "-9223372036854775807")

	// 4. Batch (create + merge)
	batchBody := fmt.Sprintf(`{"writes":[
		{"op":"create","path":"docs/batched","data":%s},
		{"op":"merge","path":"docs/merged","data":{"a":{"x":9007199254740993,"y":-9223372036854775808}}}
	]}`, payload)
	if st, b := e.rawCall("POST", "/v1/batch", batchBody, nil); st != http.StatusOK {
		t.Fatalf("batch: %d %s", st, b)
	}
	checkDoc("batch", "docs/batched")
	st, body := e.rawCall("GET", "/v1/documents/docs/merged", "", nil)
	if st != http.StatusOK {
		t.Fatalf("get merged: %d %s", st, body)
	}
	mergedA := exactIntDecodeMap(t, body)["data"].(map[string]any)["a"].(map[string]any)
	exactIntWantNumber(t, "merge a.x", mergedA["x"], "9007199254740993")
	exactIntWantNumber(t, "merge a.y", mergedA["y"], "-9223372036854775808")

	// 5. Transaction (reads + writes)
	st, b := e.rawCall("GET", "/v1/documents/docs/created", "", nil)
	if st != http.StatusOK {
		t.Fatalf("get created: %d %s", st, b)
	}
	ver := exactIntDecodeMap(t, b)["version"].(json.Number).String()
	txBody := fmt.Sprintf(`{"reads":[{"path":"docs/created","version":%s}],"writes":[{"op":"set","path":"docs/tx","data":%s}]}`, ver, payload)
	if st, b := e.rawCall("POST", "/v1/transactions/commit", txBody, nil); st != http.StatusOK {
		t.Fatalf("transaction: %d %s", st, b)
	}
	checkDoc("transaction", "docs/tx")

	// 6. Unchanged-write detection must distinguish 9007199254740992 from 9007199254740993.
	st, b1 := e.rawCall("PUT", "/v1/documents/docs/diff", `{"n": 9007199254740992}`, nil)
	if st != http.StatusOK {
		t.Fatalf("put diff 1: %d %s", st, b1)
	}
	v1 := exactIntDecodeMap(t, b1)["version"].(json.Number).String()
	st, b2 := e.rawCall("PUT", "/v1/documents/docs/diff", `{"n": 9007199254740993}`, nil)
	if st != http.StatusOK {
		t.Fatalf("put diff 2: %d %s", st, b2)
	}
	v2 := exactIntDecodeMap(t, b2)["version"].(json.Number).String()
	if v1 == v2 {
		t.Fatalf("PUT changing 9007199254740992 to 9007199254740993 was skipped as unchanged (version stayed %s)", v1)
	}
	st, b3 := e.rawCall("PUT", "/v1/documents/docs/diff", `{"n": 9007199254740993}`, nil)
	if st != http.StatusOK {
		t.Fatalf("put diff 3: %d %s", st, b3)
	}
	v3 := exactIntDecodeMap(t, b3)["version"].(json.Number).String()
	if v3 != v2 {
		t.Fatalf("identical PUT of 9007199254740993 unexpectedly wrote new version %s != %s", v3, v2)
	}
}

func TestKeepLargeWholeNumbersExactTransforms(t *testing.T) {
	e := exactIntOpenEnv(t)

	runBatchTransform := func(path, initialJSON, op, valJSON, idemKey string) (resVal any, storedVal any) {
		t.Helper()
		if initialJSON != "" {
			if st, b := e.rawCall("PUT", "/v1/documents/"+path, initialJSON, nil); st != http.StatusOK {
				t.Fatalf("seed %s: %d %s", path, st, b)
			}
		}
		req := fmt.Sprintf(`{"writes":[{"op":"update","path":%q,"transforms":[{"field":"n","op":%q,"value":%s}]}]}`, path, op, valJSON)
		hdrs := map[string]string{}
		if idemKey != "" {
			hdrs["Idempotency-Key"] = idemKey
		}
		st, body := e.rawCall("POST", "/v1/batch", req, hdrs)
		if st != http.StatusOK {
			t.Fatalf("%s(%s) on %s: %d %s", op, valJSON, initialJSON, st, body)
		}
		m := exactIntDecodeMap(t, body)
		tr := m["writes"].([]any)[0].(map[string]any)["transformResults"].([]any)[0]

		gst, gbody := e.rawCall("GET", "/v1/documents/"+path, "", nil)
		if gst != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, gst, gbody)
		}
		sv := exactIntDecodeMap(t, gbody)["data"].(map[string]any)["n"]
		return tr, sv
	}

	rBase := exactIntRandLarge(false)
	if rBase > math.MaxInt64-10 {
		rBase = math.MaxInt64 - 10
	}

	exactCases := []struct {
		name string
		init string
		op   string
		val  string
		want string
	}{
		{"inc_2p53_plus_1", `{"n": 9007199254740992}`, "increment", "1", "9007199254740993"},
		{"inc_odd_plus_2", `{"n": 9007199254740993}`, "increment", "2", "9007199254740995"},
		{"inc_neg_2p53_minus_1", `{"n": -9007199254740992}`, "increment", "-1", "-9007199254740993"},
		{"inc_random", fmt.Sprintf(`{"n": %d}`, rBase), "increment", "3", strconv.FormatInt(rBase+3, 10)},
		{"inc_missing_field", `{}`, "increment", "9007199254740993", "9007199254740993"},
		{"inc_non_number", `{"n": "text"}`, "increment", "9007199254740993", "9007199254740993"},
		// Exact boundaries & clamping at MaxInt64 / MinInt64:
		{"inc_reach_max", `{"n": 9223372036854775806}`, "increment", "1", "9223372036854775807"},
		{"inc_clamp_max_by_1", `{"n": 9223372036854775807}`, "increment", "1", "9223372036854775807"},
		{"inc_clamp_max_big", `{"n": 9223372036854775800}`, "increment", "100", "9223372036854775807"},
		{"inc_clamp_max_plus_max", `{"n": 9223372036854775807}`, "increment", "9223372036854775807", "9223372036854775807"},
		{"inc_max_minus_1", `{"n": 9223372036854775807}`, "increment", "-1", "9223372036854775806"},
		{"inc_reach_min", `{"n": -9223372036854775807}`, "increment", "-1", "-9223372036854775808"},
		{"inc_clamp_min_by_1", `{"n": -9223372036854775808}`, "increment", "-1", "-9223372036854775808"},
		{"inc_clamp_min_big", `{"n": -9223372036854775800}`, "increment", "-100", "-9223372036854775808"},
		{"inc_clamp_min_plus_min", `{"n": -9223372036854775808}`, "increment", "-9223372036854775808", "-9223372036854775808"},
		{"inc_min_plus_1", `{"n": -9223372036854775808}`, "increment", "1", "-9223372036854775807"},
		{"inc_max_plus_min", `{"n": 9223372036854775807}`, "increment", "-9223372036854775808", "-1"},
		// Exact maximum and minimum:
		{"max_cur_smaller", `{"n": 9007199254740992}`, "maximum", "9007199254740993", "9007199254740993"},
		{"max_cur_larger", `{"n": 9007199254740993}`, "maximum", "9007199254740992", "9007199254740993"},
		{"max_near_min", `{"n": -9223372036854775808}`, "maximum", "-9223372036854775807", "-9223372036854775807"},
		{"max_near_max", `{"n": 9223372036854775806}`, "maximum", "9223372036854775807", "9223372036854775807"},
		{"max_missing", `{}`, "maximum", "-9223372036854775808", "-9223372036854775808"},
		{"min_cur_smaller", `{"n": 9007199254740992}`, "minimum", "9007199254740993", "9007199254740992"},
		{"min_cur_larger", `{"n": 9007199254740993}`, "minimum", "9007199254740992", "9007199254740992"},
		{"min_near_min", `{"n": -9223372036854775807}`, "minimum", "-9223372036854775808", "-9223372036854775808"},
		{"min_near_max", `{"n": 9223372036854775807}`, "minimum", "9223372036854775806", "9223372036854775806"},
		{"min_missing", `{}`, "minimum", "9223372036854775807", "9223372036854775807"},
	}

	for i, tc := range exactCases {
		path := fmt.Sprintf("tr/c%d", i)
		tr, sv := runBatchTransform(path, tc.init, tc.op, tc.val, "")
		exactIntWantNumber(t, tc.name+" transformResult", tr, tc.want)
		exactIntWantNumber(t, tc.name+" stored", sv, tc.want)
		evNew, _, _ := exactIntEventNewMap(t, e, path)
		exactIntWantNumber(t, tc.name+" event", evNew["n"], tc.want)
	}

	// Nested field and multi-transform write in one batch.
	if st, b := e.rawCall("PUT", "/v1/documents/tr/nested", fmt.Sprintf(`{"stats":{"count":%d,"hi":%d}}`, rBase, rBase-1), nil); st != http.StatusOK {
		t.Fatalf("seed nested: %d %s", st, b)
	}
	multiReq := fmt.Sprintf(`{"writes":[{"op":"update","path":"tr/nested","transforms":[
		{"field":"stats.count","op":"increment","value":2},
		{"field":"stats.hi","op":"maximum","value":%d}
	]}]}`, rBase)
	if st, b := e.rawCall("POST", "/v1/batch", multiReq, nil); st != http.StatusOK {
		t.Fatalf("multi nested transform: %d %s", st, b)
	}
	stMulti, gMulti := e.rawCall("GET", "/v1/documents/tr/nested", "", nil)
	if stMulti != http.StatusOK {
		t.Fatalf("get nested: %d %s", stMulti, gMulti)
	}
	stats := exactIntDecodeMap(t, gMulti)["data"].(map[string]any)["stats"].(map[string]any)
	exactIntWantNumber(t, "nested stats.count", stats["count"], strconv.FormatInt(rBase+2, 10))
	exactIntWantNumber(t, "nested stats.hi", stats["hi"], strconv.FormatInt(rBase, 10))

	// Idempotent repeat of a transform must return the exact transformResult too.
	key := fmt.Sprintf("exact-int-idem-%x", rand.Uint64())
	tr1, _ := runBatchTransform("tr/idem", `{"n": 9007199254740992}`, "increment", "1", key)
	exactIntWantNumber(t, "idem first", tr1, "9007199254740993")
	req := `{"writes":[{"op":"update","path":"tr/idem","transforms":[{"field":"n","op":"increment","value":1}]}]}`
	st, body := e.rawCall("POST", "/v1/batch", req, map[string]string{"Idempotency-Key": key})
	if st != http.StatusOK {
		t.Fatalf("idem repeat: %d %s", st, body)
	}
	tr2 := exactIntDecodeMap(t, body)["writes"].([]any)[0].(map[string]any)["transformResults"].([]any)[0]
	exactIntWantNumber(t, "idem repeat", tr2, "9007199254740993")

	// Mixed whole + fraction: result is what it is today (float64 arithmetic).
	fracCases := []struct {
		name string
		init string
		op   string
		val  string
		want float64
	}{
		{"inc_int_plus_frac", `{"n": 10}`, "increment", "0.5", 10.5},
		{"inc_frac_plus_int", `{"n": 1.5}`, "increment", "2", 3.5},
		{"inc_large_plus_frac", `{"n": 9007199254740993}`, "increment", "0.5", float64(9007199254740993) + 0.5},
		{"max_int_vs_frac", `{"n": 10}`, "maximum", "10.5", 10.5},
		{"max_frac_vs_int", `{"n": 10.5}`, "maximum", "10", 10.5},
		{"min_int_vs_frac", `{"n": 10}`, "minimum", "9.5", 9.5},
		{"min_frac_vs_int", `{"n": 9.5}`, "minimum", "10", 9.5},
	}
	for i, tc := range fracCases {
		path := fmt.Sprintf("tr/f%d", i)
		tr, sv := runBatchTransform(path, tc.init, tc.op, tc.val, "")
		tf, err1 := tr.(json.Number).Float64()
		sf, err2 := sv.(json.Number).Float64()
		if err1 != nil || err2 != nil || tf != tc.want || sf != tc.want {
			t.Fatalf("%s: got result=%v stored=%v, want %v", tc.name, tr, sv, tc.want)
		}
	}

	// arrayUnion and arrayRemove tell 9007199254740992 and 9007199254740993 apart.
	if st, b := e.rawCall("PUT", "/v1/documents/tr/arr", `{"xs": [9007199254740992]}`, nil); st != http.StatusOK {
		t.Fatalf("seed arr: %d %s", st, b)
	}
	if st, b := e.rawCall("POST", "/v1/batch", `{"writes":[{"op":"update","path":"tr/arr","transforms":[{"field":"xs","op":"arrayUnion","value":[9007199254740993]}]}]}`, nil); st != http.StatusOK {
		t.Fatalf("arrayUnion: %d %s", st, b)
	}
	st, gbody := e.rawCall("GET", "/v1/documents/tr/arr", "", nil)
	if st != http.StatusOK {
		t.Fatalf("get arr: %d %s", st, gbody)
	}
	xs := exactIntDecodeMap(t, gbody)["data"].(map[string]any)["xs"].([]any)
	if len(xs) != 2 {
		t.Fatalf("arrayUnion merged 9007199254740993 into [9007199254740992]: got %v", xs)
	}
	exactIntWantNumber(t, "arrayUnion[0]", xs[0], "9007199254740992")
	exactIntWantNumber(t, "arrayUnion[1]", xs[1], "9007199254740993")

	if st, b := e.rawCall("POST", "/v1/batch", `{"writes":[{"op":"update","path":"tr/arr","transforms":[{"field":"xs","op":"arrayRemove","value":[9007199254740992]}]}]}`, nil); st != http.StatusOK {
		t.Fatalf("arrayRemove: %d %s", st, b)
	}
	_, gbody = e.rawCall("GET", "/v1/documents/tr/arr", "", nil)
	xs = exactIntDecodeMap(t, gbody)["data"].(map[string]any)["xs"].([]any)
	if len(xs) != 1 {
		t.Fatalf("arrayRemove of 9007199254740992 left %v, want [9007199254740993]", xs)
	}
	exactIntWantNumber(t, "arrayRemove[0]", xs[0], "9007199254740993")

	// A double field stays a rounded double after increment, maximum and minimum.
	if st, b := e.rawCall("POST", "/v1/batch", `{"writes":[{"op":"set","path":"tr/dbl","data":{"n":9007199254740992},"types":{"n":"double"}}]}`, nil); st != http.StatusOK {
		t.Fatalf("seed double: %d %s", st, b)
	}
	if st, b := e.rawCall("POST", "/v1/batch", `{"writes":[{"op":"update","path":"tr/dbl","transforms":[{"field":"n","op":"increment","value":1}]}]}`, nil); st != http.StatusOK {
		t.Fatalf("increment double: %d %s", st, b)
	} else {
		tr := exactIntDecodeMap(t, b)["writes"].([]any)[0].(map[string]any)["transformResults"].([]any)[0]
		exactIntWantNumber(t, "double increment result", tr, "9007199254740992")
	}
	st, gbody = e.rawCall("GET", "/v1/documents/tr/dbl", "", nil)
	if st != http.StatusOK {
		t.Fatalf("get double after increment: %d %s", st, gbody)
	}
	exactIntWantNumber(t, "double increment stored", exactIntDecodeMap(t, gbody)["data"].(map[string]any)["n"], "9007199254740992")

	if st, b := e.rawCall("POST", "/v1/batch", `{"writes":[{"op":"update","path":"tr/dbl","transforms":[{"field":"n","op":"maximum","value":9007199254740993}]}]}`, nil); st != http.StatusOK {
		t.Fatalf("maximum double: %d %s", st, b)
	}
	_, gbody = e.rawCall("GET", "/v1/documents/tr/dbl", "", nil)
	exactIntWantNumber(t, "double maximum stored", exactIntDecodeMap(t, gbody)["data"].(map[string]any)["n"], "9007199254740992")

	if st, b := e.rawCall("POST", "/v1/batch", `{"writes":[{"op":"update","path":"tr/dbl","transforms":[{"field":"n","op":"minimum","value":9007199254740993}]}]}`, nil); st != http.StatusOK {
		t.Fatalf("minimum double: %d %s", st, b)
	}
	_, gbody = e.rawCall("GET", "/v1/documents/tr/dbl", "", nil)
	exactIntWantNumber(t, "double minimum stored", exactIntDecodeMap(t, gbody)["data"].(map[string]any)["n"], "9007199254740992")
}

func TestKeepLargeWholeNumbersExactQueryHTTP(t *testing.T) {
	e := exactIntOpenEnv(t)
	rPos := exactIntRandLarge(false)
	rPosStr := strconv.FormatInt(rPos, 10)

	for id, body := range map[string]string{
		"a": `{"n": 9007199254740992}`,
		"b": `{"n": 9007199254740993, "nested": {"k": -9223372036854775808}, "xs": [{"id": 9223372036854775807}]}`,
		"c": fmt.Sprintf(`{"n": %s}`, rPosStr),
	} {
		if st, b := e.rawCall("PUT", "/v1/documents/q/"+id, body, nil); st != http.StatusOK {
			t.Fatalf("seed q/%s: %d %s", id, st, b)
		}
	}

	// Equality query: verify the exact literal reaches SQL and exact JSON comes back.
	qBody := `{"collection":"q","where":[{"field":"n","op":"==","value":9007199254740993}]}`
	st, resp := e.rawCall("POST", "/v1/query", qBody, nil)
	if st != http.StatusOK {
		t.Fatalf("POST /v1/query ==: %d %s", st, resp)
	}
	if sql := e.pg.lastSQL(); !strings.Contains(sql, "9007199254740993") {
		t.Fatalf("POST /v1/query rounded filter value before SQL:\n%s", sql)
	}
	docs := exactIntDecodeMap(t, resp)["documents"].([]any)
	if len(docs) != 1 || docs[0].(map[string]any)["path"] != "q/b" {
		t.Fatalf("where n == 9007199254740993 returned %v, want only q/b", docs)
	}
	d := docs[0].(map[string]any)["data"].(map[string]any)
	exactIntWantNumber(t, "query answer n", d["n"], "9007199254740993")
	exactIntWantNumber(t, "query answer nested.k", d["nested"].(map[string]any)["k"], "-9223372036854775808")
	exactIntWantNumber(t, "query answer xs[0].id", d["xs"].([]any)[0].(map[string]any)["id"], "9223372036854775807")

	// Range & random value query: check SQL receives exact value and exact order comes back.
	qRange := fmt.Sprintf(`{"collection":"q","where":[{"field":"n","op":">","value":9007199254740992},{"field":"n","op":"<=","value":%s}],"orderBy":[{"field":"n","direction":"asc"}]}`, rPosStr)
	st, resp = e.rawCall("POST", "/v1/query", qRange, nil)
	if st != http.StatusOK {
		t.Fatalf("POST /v1/query range: %d %s", st, resp)
	}
	if sql := e.pg.lastSQL(); !strings.Contains(sql, rPosStr) {
		t.Fatalf("POST /v1/query rounded range value %s before SQL:\n%s", rPosStr, sql)
	}
	docs = exactIntDecodeMap(t, resp)["documents"].([]any)
	if len(docs) != 2 {
		t.Fatalf("range query returned %d docs, want 2: %v", len(docs), docs)
	}
	if docs[0].(map[string]any)["path"] != "q/b" || docs[1].(map[string]any)["path"] != "q/c" {
		t.Fatalf("range query order wrong: %v", docs)
	}
	exactIntWantNumber(t, "range doc 1 n", docs[1].(map[string]any)["data"].(map[string]any)["n"], rPosStr)

	// Composite OR filter with nested field and negative MinInt64.
	qOr := fmt.Sprintf(`{"collection":"q","where":[{"or":[{"field":"nested.k","op":"==","value":-9223372036854775808},{"field":"n","op":"==","value":%s}]}]}`, rPosStr)
	st, resp = e.rawCall("POST", "/v1/query", qOr, nil)
	if st != http.StatusOK {
		t.Fatalf("POST /v1/query or: %d %s", st, resp)
	}
	if sql := e.pg.lastSQL(); !strings.Contains(sql, "-9223372036854775808") || !strings.Contains(sql, rPosStr) {
		t.Fatalf("POST /v1/query rounded composite OR values before SQL:\n%s", sql)
	}
	docs = exactIntDecodeMap(t, resp)["documents"].([]any)
	if len(docs) != 2 {
		t.Fatalf("composite OR returned %d docs, want 2: %v", len(docs), docs)
	}

	// in, not-in and array-contains must keep the exact number in SQL arguments.
	qIn := `{"collection":"q","where":[{"field":"n","op":"in","value":[9007199254740993,1]}]}`
	st, resp = e.rawCall("POST", "/v1/query", qIn, nil)
	if st != http.StatusOK {
		t.Fatalf("POST /v1/query in: %d %s", st, resp)
	}
	if sql := e.pg.lastSQL(); !strings.Contains(sql, "9007199254740993") {
		t.Fatalf("POST /v1/query rounded in value before SQL:\n%s", sql)
	}
	docs = exactIntDecodeMap(t, resp)["documents"].([]any)
	if len(docs) != 1 || docs[0].(map[string]any)["path"] != "q/b" {
		t.Fatalf("where n in [9007199254740993, 1] returned %v, want only q/b", docs)
	}

	qNotIn := `{"collection":"q","where":[{"field":"n","op":"not-in","value":[9007199254740992]}]}`
	st, resp = e.rawCall("POST", "/v1/query", qNotIn, nil)
	if st != http.StatusOK {
		t.Fatalf("POST /v1/query not-in: %d %s", st, resp)
	}
	if sql := e.pg.lastSQL(); !strings.Contains(sql, "9007199254740992") {
		t.Fatalf("POST /v1/query rounded not-in value before SQL:\n%s", sql)
	}
	docs = exactIntDecodeMap(t, resp)["documents"].([]any)
	got := make([]string, len(docs))
	for i, d := range docs {
		got[i] = d.(map[string]any)["path"].(string)
	}
	slices.Sort(got)
	if !slices.Equal(got, []string{"q/b", "q/c"}) {
		t.Fatalf("where n not-in [9007199254740992] returned %v, want q/b and q/c", got)
	}

	qArr := `{"collection":"q","where":[{"field":"xs","op":"array-contains","value":{"id":9223372036854775807}}]}`
	st, resp = e.rawCall("POST", "/v1/query", qArr, nil)
	if st != http.StatusOK {
		t.Fatalf("POST /v1/query array-contains: %d %s", st, resp)
	}
	if sql := e.pg.lastSQL(); !strings.Contains(sql, "9223372036854775807") {
		t.Fatalf("POST /v1/query rounded array-contains value before SQL:\n%s", sql)
	}
}

func TestKeepLargeWholeNumbersExactRules(t *testing.T) {
	rRule := exactIntRandLarge(false)
	rRuleStr := strconv.FormatInt(rRule, 10)
	rRulePrevStr := strconv.FormatInt(rRule-1, 10)

	// 1. Cedar rules (both direct Engine and over HTTP via rules.Client).
	t.Run("cedar_direct_and_http", func(t *testing.T) {
		const schema = `
entity Collection;
entity User;
entity Item in [Collection] {
  n?: Long,
};
action "get", "list", "create", "update", "delete" appliesTo {
  principal: [User],
  resource: [Item],
  context: {
    now: datetime,
    updateMask?: Set<String>,
    limit?: Long,
    approval?: String,
  }
};
`
		policies := fmt.Sprintf(`
permit(principal, action == Action::"create", resource is Item)
when {
  resource has n && (resource.n == 9007199254740993 || resource.n == %s || resource.n == 9223372036854775807 || resource.n == -9223372036854775808)
};
permit(principal, action == Action::"get", resource is Item)
when {
  resource has n && resource.n > 9007199254740992
};
permit(principal, action == Action::"update", resource is Item)
when {
  resource has n && resource.n == 9007199254740993
};
`, rRuleStr)
		for _, overHTTP := range []bool{false, true} {
			name := "direct"
			if overHTTP {
				name = "http"
			}
			t.Run(name, func(t *testing.T) {
				e := newExactIntEnv(t, schema, policies, map[string]string{"items": "Item"})
				if overHTTP {
					rsrv := httptest.NewServer(rules.Handler(e.api.Rules.(*rules.Engine)))
					t.Cleanup(rsrv.Close)
					e.api.Rules = &rules.Client{BaseURL: rsrv.URL}
				}

				if st, b := e.rawCall("POST", "/v1/documents/items/bad", `{"n": 9007199254740992}`, nil); st != http.StatusForbidden {
					t.Fatalf("create 9007199254740992: %d %s, want 403", st, b)
				}
				if st, b := e.rawCall("POST", "/v1/documents/items/rbad", fmt.Sprintf(`{"n": %s}`, rRulePrevStr), nil); st != http.StatusForbidden {
					t.Fatalf("create %s: %d %s, want 403", rRulePrevStr, st, b)
				}
				if st, b := e.rawCall("POST", "/v1/documents/items/rok", fmt.Sprintf(`{"n": %s}`, rRuleStr), nil); st != http.StatusCreated {
					t.Fatalf("create %s: %d %s, want 201", rRuleStr, st, b)
				}
				if st, b := e.rawCall("POST", "/v1/documents/items/ok", `{"n": 9007199254740993}`, nil); st != http.StatusCreated {
					t.Fatalf("create 9007199254740993: %d %s, want 201", st, b)
				}
				if st, b := e.rawCall("POST", "/v1/documents/items/max", `{"n": 9223372036854775807}`, nil); st != http.StatusCreated {
					t.Fatalf("create MaxInt64: %d %s, want 201", st, b)
				}
				if st, b := e.rawCall("POST", "/v1/documents/items/min", `{"n": -9223372036854775808}`, nil); st != http.StatusCreated {
					t.Fatalf("create MinInt64: %d %s, want 201", st, b)
				}
				// GET checks resource.n > 9007199254740992 on the projected doc.
				if st, b := e.rawCall("GET", "/v1/documents/items/ok", "", nil); st != http.StatusOK {
					t.Fatalf("get ok: %d %s, want 200", st, b)
				}
				if st, b := e.rawCall("GET", "/v1/documents/items/min", "", nil); st != http.StatusForbidden {
					t.Fatalf("get min: %d %s, want 403", st, b)
				}
				// UPDATE checks stored resource.n == 9007199254740993 (from event.Document()).
				if st, b := e.rawCall("PATCH", "/v1/documents/items/ok?updateMask=n", `{"n": 9007199254740994}`, nil); st != http.StatusOK {
					t.Fatalf("update ok: %d %s, want 200", st, b)
				}
				if st, b := e.rawCall("PATCH", "/v1/documents/items/ok?updateMask=n", `{"n": 9007199254740995}`, nil); st != http.StatusForbidden {
					t.Fatalf("update after change to 9007199254740994: %d %s, want 403", st, b)
				}
			})
		}
	})

	// 2. Imported Firestore rules (comparing exact ints, bounds, and map equality).
	t.Run("firestore_rules", func(t *testing.T) {
		src := fmt.Sprintf(`rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /items/{id} {
      allow create: if request.resource.data.n == 9007199254740993
                    || request.resource.data.n == %s
                    || request.resource.data.n == 9223372036854775807
                    || request.resource.data.n < -9223372036854775807;
      allow update: if resource.data.n == 9007199254740993
                    && request.resource.data.n > resource.data.n
                    && request.resource.data.meta == resource.data.meta;
      allow get: if resource.data.n > 9007199254740992;
    }
  }
}`, rRuleStr)
		res, err := firestore.Translate(src, firestore.DefaultOptions())
		if err != nil {
			t.Fatalf("translate: %v", err)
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
		e := exactIntOpenEnv(t)
		eng := rules.New(rs)
		eng.Loader = exactIntRulesLoader{log: e.log, m: m}
		e.api.Rules = eng
		e.api.Firestore = m

		if st, b := e.rawCall("POST", "/v1/documents/items/f1", `{"n": 9007199254740992, "meta": {"id": 9007199254740993}}`, nil); st != http.StatusForbidden {
			t.Fatalf("fs create 9007199254740992: %d %s, want 403", st, b)
		}
		if st, b := e.rawCall("POST", "/v1/documents/items/f1", `{"n": 9007199254740993, "meta": {"id": 9007199254740993}}`, nil); st != http.StatusCreated {
			t.Fatalf("fs create 9007199254740993: %d %s, want 201", st, b)
		}
		if st, b := e.rawCall("POST", "/v1/documents/items/frbad", fmt.Sprintf(`{"n": %s}`, rRulePrevStr), nil); st != http.StatusForbidden {
			t.Fatalf("fs create %s: %d %s, want 403", rRulePrevStr, st, b)
		}
		if st, b := e.rawCall("POST", "/v1/documents/items/frok", fmt.Sprintf(`{"n": %s}`, rRuleStr), nil); st != http.StatusCreated {
			t.Fatalf("fs create %s: %d %s, want 201", rRuleStr, st, b)
		}
		if st, b := e.rawCall("POST", "/v1/documents/items/fmax", `{"n": 9223372036854775807}`, nil); st != http.StatusCreated {
			t.Fatalf("fs create MaxInt64: %d %s, want 201", st, b)
		}
		if st, b := e.rawCall("POST", "/v1/documents/items/fmaxm1", `{"n": 9223372036854775806}`, nil); st != http.StatusForbidden {
			t.Fatalf("fs create MaxInt64-1: %d %s, want 403", st, b)
		}
		if st, b := e.rawCall("POST", "/v1/documents/items/fmin", `{"n": -9223372036854775808}`, nil); st != http.StatusCreated {
			t.Fatalf("fs create MinInt64: %d %s, want 201", st, b)
		}
		if st, b := e.rawCall("POST", "/v1/documents/items/fminp1", `{"n": -9223372036854775807}`, nil); st != http.StatusForbidden {
			t.Fatalf("fs create MinInt64+1: %d %s, want 403", st, b)
		}
		if st, b := e.rawCall("GET", "/v1/documents/items/f1", "", nil); st != http.StatusOK {
			t.Fatalf("fs get 9007199254740993: %d %s, want 200", st, b)
		}
		// Update with meta.id changed from 9007199254740993 to 9007199254740992 must be denied.
		if st, b := e.rawCall("PATCH", "/v1/documents/items/f1?updateMask=n,meta", `{"n": 9007199254740994, "meta": {"id": 9007199254740992}}`, nil); st != http.StatusForbidden {
			t.Fatalf("fs update with rounded meta.id: %d %s, want 403", st, b)
		}
		// Update with n <= resource.data.n must be denied.
		if st, b := e.rawCall("PATCH", "/v1/documents/items/f1?updateMask=n", `{"n": 9007199254740992}`, nil); st != http.StatusForbidden {
			t.Fatalf("fs update with n=9007199254740992: %d %s, want 403", st, b)
		}
		// Update with n > resource.data.n and matching meta.id must be allowed.
		if st, b := e.rawCall("PATCH", "/v1/documents/items/f1?updateMask=n,meta", `{"n": 9007199254740994, "meta": {"id": 9007199254740993}}`, nil); st != http.StatusOK {
			t.Fatalf("fs update valid: %d %s, want 200", st, b)
		}
	})

	// 3. List rules compare large numbers exactly, in process and as a service.
	t.Run("list_query", func(t *testing.T) {
		const schema = `
entity Collection;
entity User;
entity Item in [Collection] {
  n?: Long,
};
action "get", "list", "create", "update", "delete" appliesTo {
  principal: [User],
  resource: [Item],
  context: {
    now: datetime,
    updateMask?: Set<String>,
    limit?: Long,
    approval?: String,
  }
};
`
		policies := `
permit(principal, action == Action::"create", resource is Item);
permit(principal, action == Action::"get", resource is Item);
permit(principal, action == Action::"list", resource is Item)
when { resource has n && resource.n == 9007199254740993 };
`
		for _, overHTTP := range []bool{false, true} {
			name := "direct"
			if overHTTP {
				name = "http"
			}
			t.Run(name, func(t *testing.T) {
				e := newExactIntEnv(t, schema, policies, map[string]string{"items": "Item"})
				if overHTTP {
					rsrv := httptest.NewServer(rules.Handler(e.api.Rules.(*rules.Engine)))
					t.Cleanup(rsrv.Close)
					e.api.Rules = &rules.Client{BaseURL: rsrv.URL}
				}
				if st, b := e.rawCall("POST", "/v1/documents/items/lo", `{"n": 9007199254740992}`, nil); st != http.StatusCreated {
					t.Fatalf("seed lo: %d %s", st, b)
				}
				if st, b := e.rawCall("POST", "/v1/documents/items/hi", `{"n": 9007199254740993}`, nil); st != http.StatusCreated {
					t.Fatalf("seed hi: %d %s", st, b)
				}
				st, resp := e.rawCall("POST", "/v1/query", `{"collection":"items"}`, nil)
				if st != http.StatusOK {
					t.Fatalf("list query: %d %s", st, resp)
				}
				if sql := e.pg.lastSQL(); !strings.Contains(sql, "9007199254740993") {
					t.Fatalf("list rule rounded 9007199254740993 before SQL:\n%s", sql)
				}
				docs := exactIntDecodeMap(t, resp)["documents"].([]any)
				if len(docs) != 1 || docs[0].(map[string]any)["path"] != "items/hi" {
					t.Fatalf("list query returned %v, want only items/hi", docs)
				}
				exactIntWantNumber(t, "list query n", docs[0].(map[string]any)["data"].(map[string]any)["n"], "9007199254740993")
			})
		}
	})
}

type exactIntRulesLoader struct {
	log *commitlog.Log
	m   *firestore.Manifest
}

func (l exactIntRulesLoader) Load(ctx context.Context, uid cedar.EntityUID) (*rules.Loaded, error) {
	for _, ti := range l.m.Types {
		if ti.Name != string(uid.Type) || ti.Collection == "" {
			continue
		}
		ev, _, ok, err := l.log.Latest(ctx, ti.Collection+"/"+string(uid.ID))
		if err != nil || !ok {
			return nil, err
		}
		dd, err := ev.Document()
		if err != nil {
			return nil, err
		}
		return &rules.Loaded{Attrs: dd.New, Parents: []cedar.EntityUID{cedar.NewEntityUID("Collection", cedar.String(ti.Collection))}}, nil
	}
	return nil, nil
}

func TestKeepLargeWholeNumbersExactUnchangedAndDocs(t *testing.T) {
	e := exactIntOpenEnv(t)

	// 1. 5.0 and 1e3 come back as 5 and 1000; fractions and numbers beyond int64 limits stay as today.
	body := `{
		"five": 5.0,
		"negFive": -5.0,
		"thousand": 1e3,
		"frac": 1.5,
		"bigFrac": 9007199254740993.5,
		"aboveMax": 9223372036854775808,
		"belowMin": -9223372036854775809
	}`
	if st, b := e.rawCall("PUT", "/v1/documents/keep/nums", body, nil); st != http.StatusOK {
		t.Fatalf("put nums: %d %s", st, b)
	}
	st, gbody := e.rawCall("GET", "/v1/documents/keep/nums", "", nil)
	if st != http.StatusOK {
		t.Fatalf("get nums: %d %s", st, gbody)
	}
	got := exactIntDecodeMap(t, gbody)["data"].(map[string]any)
	exactIntWantNumber(t, "5.0", got["five"], "5")
	exactIntWantNumber(t, "-5.0", got["negFive"], "-5")
	exactIntWantNumber(t, "1e3", got["thousand"], "1000")
	exactIntWantNumber(t, "1.5", got["frac"], "1.5")
	if f, err := got["bigFrac"].(json.Number).Float64(); err != nil || f != float64(9007199254740993.5) {
		t.Fatalf("bigFrac: got %v, want %v", got["bigFrac"], float64(9007199254740993.5))
	}
	if f, err := got["aboveMax"].(json.Number).Float64(); err != nil || f != math.Ldexp(1, 63) {
		t.Fatalf("aboveMax (MaxInt64+1): got %v, want float64(2^63)", got["aboveMax"])
	}
	if got["aboveMax"].(json.Number).String() == "9223372036854775807" {
		t.Fatal("aboveMax was wrongly clamped to MaxInt64")
	}
	if f, err := got["belowMin"].(json.Number).Float64(); err != nil || f != -math.Ldexp(1, 63) {
		t.Fatalf("belowMin (MinInt64-1): got %v, want float64(-2^63)", got["belowMin"])
	}
	if st, b := e.rawCall("PUT", "/v1/documents/keep/huge", `{"n": 1e400}`, nil); st != http.StatusBadRequest {
		t.Fatalf("put 1e400: %d %s, want 400", st, b)
	}
	if st, b := e.rawCall("GET", "/v1/documents/keep/huge", "", nil); st != http.StatusNotFound {
		t.Fatalf("get after refused 1e400: %d %s, want 404", st, b)
	}

	// 2. A field of type double is rounded as a double is (top-level, nested, and in a list).
	// Also geopoint with integer coordinates and non-finite doubles keep working.
	dblBatch := `{"writes":[{
		"op": "set",
		"path": "keep/typed",
		"data": {
			"d": 9007199254740993,
			"exact": 9007199254740993,
			"nested": {"d": 9007199254740993},
			"arr": [9007199254740993, 9007199254740993],
			"arrMaps": [{"d": 9007199254740993, "exact": 9007199254740993}],
			"inf": "Infinity",
			"loc": {"latitude": 10, "longitude": -20}
		},
		"types": {
			"d": "double",
			"nested.d": "double",
			"arr.0": "double",
			"arrMaps.0.d": "double",
			"inf": "double",
			"loc": "geopoint"
		}
	}]}`
	if st, b := e.rawCall("POST", "/v1/batch", dblBatch, nil); st != http.StatusOK {
		t.Fatalf("typed batch: %d %s", st, b)
	}
	st, gbody = e.rawCall("GET", "/v1/documents/keep/typed", "", nil)
	if st != http.StatusOK {
		t.Fatalf("get typed: %d %s", st, gbody)
	}
	td := exactIntDecodeMap(t, gbody)["data"].(map[string]any)
	exactIntWantNumber(t, "double d rounded", td["d"], "9007199254740992")
	exactIntWantNumber(t, "untyped exact kept", td["exact"], "9007199254740993")
	exactIntWantNumber(t, "nested double rounded", td["nested"].(map[string]any)["d"], "9007199254740992")
	arr := td["arr"].([]any)
	exactIntWantNumber(t, "arr[0] double rounded", arr[0], "9007199254740992")
	exactIntWantNumber(t, "arr[1] untyped exact", arr[1], "9007199254740993")
	arrMap := td["arrMaps"].([]any)[0].(map[string]any)
	exactIntWantNumber(t, "arrMaps[0].d double rounded", arrMap["d"], "9007199254740992")
	exactIntWantNumber(t, "arrMaps[0].exact untyped", arrMap["exact"], "9007199254740993")
	if td["inf"] != "Infinity" {
		t.Fatalf("inf: got %v, want Infinity", td["inf"])
	}

	// 3. Previously stored document with float notation in the log is still readable and untouched on unrelated updates.
	oldEv, err := event.New(event.DocumentCreated, "documents/keep/legacy", event.Origin{
		Source: "//flyerbase/test/exact-int", AuthType: event.AuthUser, AuthID: "alice", Sensitivity: event.Internal,
	}, json.RawMessage(`{"new":{"old":9.007199254740992e+15,"tag":"v1"}}`))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if _, err := e.log.Append(ctx, "keep/legacy", 0, oldEv); err != nil {
		t.Fatal(err)
	}
	if st, b := e.rawCall("PATCH", "/v1/documents/keep/legacy?updateMask=tag", `{"tag":"v2"}`, nil); st != http.StatusOK {
		t.Fatalf("patch legacy: %d %s", st, b)
	}
	st, gbody = e.rawCall("GET", "/v1/documents/keep/legacy", "", nil)
	if st != http.StatusOK {
		t.Fatalf("get legacy: %d %s", st, gbody)
	}
	leg := exactIntDecodeMap(t, gbody)["data"].(map[string]any)
	if leg["tag"] != "v2" {
		t.Fatalf("legacy tag: %v", leg)
	}
	if f, err := leg["old"].(json.Number).Float64(); err != nil || f != 9007199254740992 {
		t.Fatalf("legacy old field changed: %v", leg["old"])
	}

	// 4. Docs explain that JavaScript rounds large whole numbers, so the web SDK stays as it is.
	var combined strings.Builder
	for _, p := range []string{"../../docs/data-api.md", "../../sdk/web/README.md", "../../docs/firestore-api.md"} {
		b, err := os.ReadFile(p)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			t.Fatal(err)
		}
		combined.WriteString("\n")
		combined.Write(b)
	}
	text := strings.ToLower(combined.String())
	hasJS := strings.Contains(text, "javascript") || strings.Contains(text, "web sdk") || strings.Contains(text, "max_safe_integer")
	hasPrecision := strings.Contains(text, "9007199254740992") || strings.Contains(text, "9,007,199,254,740,992") ||
		strings.Contains(text, "9007199254740991") || strings.Contains(text, "9,007,199,254,740,991") ||
		strings.Contains(text, "2^53") || strings.Contains(text, "2⁵³") || strings.Contains(text, "max_safe_integer")
	hasRound := strings.Contains(text, "round") || strings.Contains(text, "precision") || strings.Contains(text, "exact")
	if !hasJS || !hasPrecision || !hasRound {
		t.Fatal("docs (docs/data-api.md or sdk/web/README.md) must note that JavaScript rounds large whole numbers above 2^53")
	}
}
