package dataapi

import (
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
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

type dateStoredDoc struct {
	path       string
	collection string
	rawJSON    string
	data       map[string]any
	seq        int64
}

// datePG is a pure-Go in-memory pgproto3 server answering projection.Store.Get
// and projection.Store.Query without Postgres or external network access.
type datePG struct {
	mu   sync.RWMutex
	docs map[string]dateStoredDoc
	seq  int64
	pool *pgxpool.Pool
}

func newDatePG(t *testing.T) *datePG {
	t.Helper()
	pg := &datePG{docs: map[string]dateStoredDoc{}}
	cfg, err := pgxpool.ParseConfig("postgres://test@127.0.0.1/test?sslmode=disable&default_query_exec_mode=simple_protocol")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	cfg.ConnConfig.DialFunc = func(context.Context, string, string) (net.Conn, error) {
		client, peer := net.Pipe()
		wg.Go(func() { pg.serveConn(peer) })
		return client, nil
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	pg.pool = pool
	t.Cleanup(func() { pool.Close(); wg.Wait() })
	return pg
}

func (pg *datePG) put(docPath, rawJSON string) {
	pg.mu.Lock()
	defer pg.mu.Unlock()
	pg.seq++
	dec := json.NewDecoder(strings.NewReader(rawJSON))
	dec.UseNumber()
	var m map[string]any
	_ = dec.Decode(&m)
	if m == nil {
		m = map[string]any{}
	}
	pg.docs[docPath] = dateStoredDoc{
		path:       docPath,
		collection: path.Dir(docPath),
		rawJSON:    rawJSON,
		data:       m,
		seq:        pg.seq,
	}
}

func (pg *datePG) serveConn(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	be := pgproto3.NewBackend(conn, conn)
	msg, err := be.ReceiveStartupMessage()
	if err != nil {
		return
	}
	if _, ok := msg.(*pgproto3.SSLRequest); ok {
		_, _ = conn.Write([]byte{'N'})
		if _, err := be.ReceiveStartupMessage(); err != nil {
			return
		}
	}
	be.Send(&pgproto3.AuthenticationOk{})
	be.Send(&pgproto3.ParameterStatus{Name: "server_version", Value: "16.0"})
	be.Send(&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"})
	be.Send(&pgproto3.ParameterStatus{Name: "standard_conforming_strings", Value: "on"})
	be.Send(&pgproto3.ParameterStatus{Name: "DateStyle", Value: "ISO, MDY"})
	be.Send(&pgproto3.ParameterStatus{Name: "TimeZone", Value: "UTC"})
	be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	if err := be.Flush(); err != nil {
		return
	}
	for {
		m, err := be.Receive()
		if err != nil {
			return
		}
		switch q := m.(type) {
		case *pgproto3.Query:
			pg.handleSQL(be, q.String)
		case *pgproto3.Terminate:
			return
		default:
			be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		}
		if err := be.Flush(); err != nil {
			return
		}
	}
}

func (pg *datePG) handleSQL(be *pgproto3.Backend, sql string) {
	s := strings.TrimSpace(sql)
	if strings.HasPrefix(s, ";") || s == "" {
		be.Send(&pgproto3.EmptyQueryResponse{})
		be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		return
	}
	upper := strings.ToUpper(s)
	switch {
	case strings.HasPrefix(upper, "BEGIN"):
		be.Send(&pgproto3.CommandComplete{CommandTag: []byte("BEGIN")})
		be.Send(&pgproto3.ReadyForQuery{TxStatus: 'T'})
		return
	case strings.HasPrefix(upper, "COMMIT"):
		be.Send(&pgproto3.CommandComplete{CommandTag: []byte("COMMIT")})
		be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		return
	case strings.HasPrefix(upper, "ROLLBACK"):
		be.Send(&pgproto3.CommandComplete{CommandTag: []byte("ROLLBACK")})
		be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		return
	}
	if strings.Contains(s, "projection_shard_applied") || strings.Contains(s, "projection_generations") {
		pg.mu.RLock()
		seq := pg.seq
		pg.mu.RUnlock()
		be.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
			{Name: []byte("applied"), DataTypeOID: 20, DataTypeSize: 8, TypeModifier: -1},
		}})
		be.Send(&pgproto3.DataRow{Values: [][]byte{[]byte(strconv.FormatInt(seq, 10))}})
		be.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
		be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		return
	}
	if strings.Contains(s, "deleted, create_time, update_time, types FROM documents WHERE path =") {
		_, rhs, _ := strings.Cut(s, "WHERE path =")
		target := dateUnquoteSQL(strings.TrimSpace(rhs))
		pg.mu.RLock()
		doc, ok := pg.docs[target]
		pg.mu.RUnlock()
		be.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
			{Name: []byte("path"), DataTypeOID: 25, DataTypeSize: -1, TypeModifier: -1},
			{Name: []byte("data"), DataTypeOID: 3802, DataTypeSize: -1, TypeModifier: -1},
			{Name: []byte("seq"), DataTypeOID: 20, DataTypeSize: 8, TypeModifier: -1},
			{Name: []byte("deleted"), DataTypeOID: 16, DataTypeSize: 1, TypeModifier: -1},
			{Name: []byte("create_time"), DataTypeOID: 1184, DataTypeSize: 8, TypeModifier: -1},
			{Name: []byte("update_time"), DataTypeOID: 1184, DataTypeSize: 8, TypeModifier: -1},
			{Name: []byte("types"), DataTypeOID: 3802, DataTypeSize: -1, TypeModifier: -1},
		}})
		if ok {
			ts := []byte("2026-12-29 00:00:00+00")
			be.Send(&pgproto3.DataRow{Values: [][]byte{
				[]byte(doc.path),
				[]byte(doc.rawJSON),
				[]byte(strconv.FormatInt(doc.seq, 10)),
				[]byte("f"),
				ts,
				ts,
				nil,
			}})
			be.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
		} else {
			be.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 0")})
		}
		be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		return
	}

	pg.mu.RLock()
	all := make([]dateStoredDoc, 0, len(pg.docs))
	for _, d := range pg.docs {
		all = append(all, d)
	}
	pg.mu.RUnlock()
	sort.Slice(all, func(i, j int) bool { return all[i].path < all[j].path })

	flat := strings.NewReplacer("\n  ", " ", "\n", " ", "\t", " ").Replace(s)
	where := ""
	if _, after, ok := strings.Cut(flat, " WHERE "); ok {
		where = after
		if before, _, ok := strings.Cut(where, " ORDER BY "); ok {
			where = before
		} else if before, _, ok := strings.Cut(where, " LIMIT "); ok {
			where = before
		}
	}
	var matched []dateStoredDoc
	for _, d := range all {
		if where == "" || dateEvalSQL(where, d) {
			matched = append(matched, d)
		}
	}
	if _, after, ok := strings.Cut(s, " LIMIT "); ok {
		fields := strings.Fields(after)
		if len(fields) > 0 {
			if lim, err := strconv.Atoi(fields[0]); err == nil && lim >= 0 && len(matched) > lim {
				matched = matched[:lim]
			}
		}
	}

	be.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
		{Name: []byte("path"), DataTypeOID: 25, DataTypeSize: -1, TypeModifier: -1},
		{Name: []byte("data"), DataTypeOID: 3802, DataTypeSize: -1, TypeModifier: -1},
		{Name: []byte("seq"), DataTypeOID: 20, DataTypeSize: 8, TypeModifier: -1},
		{Name: []byte("create_time"), DataTypeOID: 1184, DataTypeSize: 8, TypeModifier: -1},
		{Name: []byte("update_time"), DataTypeOID: 1184, DataTypeSize: 8, TypeModifier: -1},
		{Name: []byte("types"), DataTypeOID: 3802, DataTypeSize: -1, TypeModifier: -1},
	}})
	ts := []byte("2026-12-29 00:00:00+00")
	for _, d := range matched {
		be.Send(&pgproto3.DataRow{Values: [][]byte{
			[]byte(d.path),
			[]byte(d.rawJSON),
			[]byte(strconv.FormatInt(d.seq, 10)),
			ts,
			ts,
			nil,
		}})
	}
	be.Send(&pgproto3.CommandComplete{CommandTag: []byte(fmt.Sprintf("SELECT %d", len(matched)))})
	be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
}

func dateUnquoteSQL(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimSpace(strings.TrimSuffix(s, "::jsonb"))
	s = strings.TrimSpace(strings.TrimSuffix(s, "::text"))
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		return strings.ReplaceAll(s[1:len(s)-1], "''", "'")
	}
	return s
}

func dateStripOuter(s string) string {
	for {
		s = strings.TrimSpace(s)
		if len(s) < 2 || s[0] != '(' || s[len(s)-1] != ')' {
			return s
		}
		depth := 0
		inStr := false
		matched := true
		for i := 0; i < len(s); i++ {
			c := s[i]
			if inStr {
				if c == '\'' {
					if i+1 < len(s) && s[i+1] == '\'' {
						i++
						continue
					}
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
				if depth == 0 && i < len(s)-1 {
					matched = false
				}
			}
		}
		if !matched {
			return s
		}
		s = s[1 : len(s)-1]
	}
}

func dateSplitTop(s, kw string) []string {
	var parts []string
	depth := 0
	inStr := false
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			if c == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i++
					continue
				}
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
		default:
			if depth == 0 && strings.HasPrefix(s[i:], kw) {
				parts = append(parts, s[start:i])
				i += len(kw) - 1
				start = i + 1
			}
		}
	}
	parts = append(parts, s[start:])
	return parts
}

func dateEvalSQL(expr string, d dateStoredDoc) bool {
	s := dateStripOuter(expr)
	if orParts := dateSplitTop(s, " OR "); len(orParts) > 1 {
		for _, p := range orParts {
			if dateEvalSQL(p, d) {
				return true
			}
		}
		return false
	}
	if andParts := dateSplitTop(s, " AND "); len(andParts) > 1 {
		for _, p := range andParts {
			if !dateEvalSQL(p, d) {
				return false
			}
		}
		return true
	}
	if strings.HasPrefix(s, "NOT ") {
		inner := strings.TrimSpace(strings.TrimPrefix(s, "NOT "))
		if inner == "deleted" {
			return true
		}
		if strings.HasPrefix(inner, "coalesce(") && strings.HasSuffix(inner, ", false)") {
			inner = strings.TrimSuffix(strings.TrimPrefix(inner, "coalesce("), ", false)")
			return !dateEvalSQL(inner, d)
		}
		return !dateEvalSQL(inner, d)
	}
	switch s {
	case "true", "TRUE":
		return true
	case "false", "FALSE":
		return false
	}
	if strings.HasPrefix(s, "collection = ") {
		return d.collection == dateUnquoteSQL(strings.TrimPrefix(s, "collection = "))
	}
	if strings.HasPrefix(s, "collection_group = ") {
		return path.Base(d.collection) == dateUnquoteSQL(strings.TrimPrefix(s, "collection_group = "))
	}
	if strings.HasPrefix(s, "data @> ") {
		raw := dateUnquoteSQL(strings.TrimPrefix(s, "data @> "))
		dec := json.NewDecoder(strings.NewReader(raw))
		dec.UseNumber()
		var sub any
		if err := dec.Decode(&sub); err != nil {
			return false
		}
		return dateJSONContains(d.data, sub)
	}
	if strings.HasSuffix(s, " IS NOT NULL") {
		lhs := strings.TrimSpace(strings.TrimSuffix(s, " IS NOT NULL"))
		_, ok := dateExtractField(lhs, d)
		return ok
	}
	for _, op := range []string{" <> ", " != ", " <= ", " >= ", " = ", " < ", " > "} {
		if parts := dateSplitTop(s, op); len(parts) == 2 {
			return dateEvalSQLCmp(strings.TrimSpace(parts[0]), strings.TrimSpace(op), strings.TrimSpace(parts[1]), d)
		}
	}
	return false
}

func dateJSONContains(sup, sub any) bool {
	switch sb := sub.(type) {
	case map[string]any:
		sp, ok := sup.(map[string]any)
		if !ok {
			return false
		}
		for k, v := range sb {
			sv, exists := sp[k]
			if !exists || !dateJSONContains(sv, v) {
				return false
			}
		}
		return true
	case []any:
		sp, ok := sup.([]any)
		if !ok {
			return false
		}
		for _, want := range sb {
			found := false
			for _, got := range sp {
				if dateJSONContains(got, want) {
					found = true
					break
				}
			}
			if !found {
				return false
			}
		}
		return true
	}
	return sup == sub
}

func dateExtractField(expr string, d dateStoredDoc) (any, bool) {
	var rawSegs []string
	switch {
	case strings.Contains(expr, "data #> '{"):
		_, rest, _ := strings.Cut(expr, "data #> '{")
		end := strings.Index(rest, "}'")
		if end < 0 {
			return nil, false
		}
		rawSegs = strings.Split(rest[:end], ",")
	case strings.Contains(expr, "data #> ARRAY["):
		_, rest, _ := strings.Cut(expr, "data #> ARRAY[")
		end := strings.IndexByte(rest, ']')
		if end < 0 {
			return nil, false
		}
		rawSegs = strings.Split(rest[:end], ",")
	default:
		return nil, false
	}
	var cur any = d.data
	for _, seg := range rawSegs {
		name := strings.Trim(dateUnquoteSQL(seg), `"`)
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		v, exists := m[name]
		if !exists {
			return nil, false
		}
		cur = v
	}
	return cur, true
}

func dateRankOf(v any) int {
	switch v.(type) {
	case nil:
		return 0
	case bool:
		return 1
	case float64, int, int64, json.Number:
		return 2
	case string:
		return 3
	case []any:
		return 4
	case map[string]any:
		return 5
	}
	return -1
}

func dateJSONTypeOf(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case float64, int, int64, json.Number:
		return "number"
	case string:
		return "string"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	}
	return ""
}

func dateCmpInt(a int, op string, b int) bool {
	switch op {
	case "=":
		return a == b
	case "!=", "<>":
		return a != b
	case "<":
		return a < b
	case "<=":
		return a <= b
	case ">":
		return a > b
	case ">=":
		return a >= b
	}
	return false
}

func dateEvalSQLCmp(lhs, op, rhs string, d dateStoredDoc) bool {
	lhs = strings.TrimSpace(strings.TrimSuffix(lhs, ` COLLATE "C"`))
	rhs = strings.TrimSpace(strings.TrimSuffix(rhs, ` COLLATE "C"`))
	if strings.HasPrefix(lhs, "jsonb_typeof(") {
		val, ok := dateExtractField(lhs, d)
		if !ok {
			return false
		}
		return dateCmpInt(strings.Compare(dateJSONTypeOf(val), dateUnquoteSQL(rhs)), op, 0)
	}
	if strings.HasPrefix(lhs, "fb_rank(") {
		val, ok := dateExtractField(lhs, d)
		if !ok {
			return false
		}
		want, err := strconv.Atoi(strings.TrimSpace(rhs))
		if err != nil {
			return false
		}
		return dateCmpInt(dateRankOf(val), op, want)
	}
	if strings.HasPrefix(lhs, "fb_str(") || strings.HasPrefix(lhs, "fb_key(") {
		val, ok := dateExtractField(lhs, d)
		if !ok {
			return false
		}
		sv, _ := val.(string)
		want := dateUnquoteSQL(rhs)
		return dateCmpInt(strings.Compare(sv, want), op, 0)
	}
	val, ok := dateExtractField(lhs, d)
	if !ok {
		return false
	}
	if strings.HasPrefix(rhs, "fb_val(") && strings.HasSuffix(rhs, ")") {
		inner := rhs[len("fb_val(") : len(rhs)-1]
		if arg, _, ok := strings.Cut(inner, ","); ok {
			rhs = strings.TrimSpace(arg)
		}
	}
	rawWant := dateUnquoteSQL(rhs)
	dec := json.NewDecoder(strings.NewReader(rawWant))
	dec.UseNumber()
	var want any
	if err := dec.Decode(&want); err != nil {
		want = rawWant
	}
	if lb, lok := val.(bool); lok {
		if rb, rok := want.(bool); rok {
			li, ri := 0, 0
			if lb {
				li = 1
			}
			if rb {
				ri = 1
			}
			return dateCmpInt(li, op, ri)
		}
	}
	if ls, lok := val.(string); lok {
		if rs, rok := want.(string); rok {
			return dateCmpInt(strings.Compare(ls, rs), op, 0)
		}
	}
	return op == "=" && val == want
}

type dateHarness struct {
	t     *testing.T
	api   *API
	pg    *datePG
	res   *firestore.Result
	eng   *rules.Engine
	nowMu sync.RWMutex
	now   time.Time
	seq   int
}

func newDateHarness(t *testing.T, ruleBody string, initialNow time.Time) *dateHarness {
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
	pg := newDatePG(t)
	st := &projection.Store{Pool: pg.pool}
	h := &dateHarness{
		t:   t,
		pg:  pg,
		now: initialNow.UTC(),
		api: &API{
			Log:                l,
			Store:              st,
			Source:             "//test/date",
			TrustPayloadHeader: true,
			AllowUnindexed:     true,
		},
	}
	h.use(ruleBody)
	return h
}

func (h *dateHarness) setNow(ts time.Time) {
	h.nowMu.Lock()
	h.now = ts.UTC()
	h.nowMu.Unlock()
}

func (h *dateHarness) currentNow() time.Time {
	h.nowMu.RLock()
	ts := h.now
	h.nowMu.RUnlock()
	return ts
}

func (h *dateHarness) use(ruleBody string) {
	h.t.Helper()
	src := "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n" + ruleBody + "\n  }\n}\n"
	res, err := firestore.Translate(src, firestore.DefaultOptions())
	if err != nil {
		h.t.Fatalf("Translate: %v\n%s", err, src)
	}
	dir := h.t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		h.t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		h.t.Fatalf("LoadDir: %v\n%s\n%s", err, res.Schema, res.Policies)
	}
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		h.t.Fatal(err)
	}
	colls := map[string]string{}
	if flag := m.EntitiesFlag(); flag != "" {
		for _, kv := range strings.Split(flag, ",") {
			k, v, ok := strings.Cut(kv, "=")
			if ok {
				colls[k] = v
			}
		}
	}
	eng := rules.New(rs)
	eng.Now = h.currentNow
	eng.Loader = projection.RulesLoader{Store: h.api.Store, Collections: colls}
	h.res, h.eng = res, eng
	h.api.Rules, h.api.Firestore = eng, m
}

func (h *dateHarness) requireFullTranslation() {
	h.t.Helper()
	if r := h.res.Report; len(r.Issues) != 0 || r.Translated != r.Allows {
		h.t.Fatalf("expected full translation, got:\n%s", r.Markdown())
	}
}

func (h *dateHarness) nextID(prefix string) string {
	h.seq++
	return fmt.Sprintf("%s%d", prefix, h.seq)
}

func dateClaimsHeader(sub string) string {
	b, _ := json.Marshal(Claims{Sub: sub})
	return base64.RawURLEncoding.EncodeToString(b)
}

func dateWorkloadHeader() string {
	b, _ := json.Marshal(Claims{Sub: "srv", Kind: "workload"})
	return base64.RawURLEncoding.EncodeToString(b)
}

func (h *dateHarness) doRaw(jwtHeader, method, urlPath, rawBody string) (int, string) {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(h.t.Context(), 15*time.Second)
	defer cancel()
	var body io.Reader
	if rawBody != "" {
		body = bytes.NewBufferString(rawBody)
	}
	req, err := http.NewRequestWithContext(ctx, method, urlPath, body)
	if err != nil {
		h.t.Fatal(err)
	}
	if jwtHeader != "" {
		req.Header.Set(PayloadHeader, jwtHeader)
	}
	rec := httptest.NewRecorder()
	h.api.Handler().ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func (h *dateHarness) seedStore(docPath, rawDataJSON string) {
	h.t.Helper()
	h.pg.put(docPath, rawDataJSON)
}

func (h *dateHarness) seed(docPath, rawDataJSON string) {
	h.t.Helper()
	batch := fmt.Sprintf(`{"writes":[{"op":"set","path":%q,"data":%s}]}`, docPath, rawDataJSON)
	st, said := h.doRaw(dateWorkloadHeader(), http.MethodPost, "/v1/batch", batch)
	if st != http.StatusOK {
		h.t.Fatalf("seed %s: HTTP %d %s", docPath, st, said)
	}
	h.pg.put(docPath, rawDataJSON)
}

// TestDateDemo prints what a person sees when importing and enforcing rules that
// work out a date from a document field with split() and int(), with durations,
// invalid dates, get() lookups, and list queries, then checks every answer.
func TestDateDemo(t *testing.T) {
	now := time.Date(2027, 3, 8, 12, 0, 0, 0, time.UTC)
	ruleBody := `    function docDate(day) {
      let p = day.split('-');
      return timestamp.date(int(p[0]), int(p[1]), int(p[2]));
    }
    match /bookings/{id} {
      allow create: if request.time < docDate(request.resource.data.day) + duration.value(8, 'd');
      allow get: if request.time >= docDate(resource.data.day) - duration.value(3, 'd');
      allow list: if request.time < docDate(resource.data.day) + duration.value(8, 'd');
    }
    match /tickets/{id} {
      allow get: if request.time < docDate(get(/databases/$(database)/documents/schedules/$(id)).data.day) + duration.value(8, 'd');
    }
    match /schedules/{id} {
      allow get: if true;
    }`

	h := newDateHarness(t, ruleBody, now)
	h.seedStore("bookings/open", `{"day":"2027-03-11"}`)
	h.seedStore("bookings/too_early", `{"day":"2027-03-12"}`)
	h.seed("schedules/t1", `{"day":"2027-03-01"}`)
	h.seed("schedules/t2", `{"day":"2027-02-28"}`)
	h.seedStore("tickets/t1", `{"seat":"A1"}`)
	h.seedStore("tickets/t2", `{"seat":"A2"}`)

	stCreateOK, _ := h.doRaw("", http.MethodPost, "/v1/documents/bookings/c1", `{"day":"2027-03-01"}`)
	stCreateLate, _ := h.doRaw("", http.MethodPost, "/v1/documents/bookings/c2", `{"day":"2027-02-28"}`)
	stCreateFeb30, _ := h.doRaw("", http.MethodPost, "/v1/documents/bookings/c3", `{"day":"2027-02-30"}`)
	stCreateShort, _ := h.doRaw("", http.MethodPost, "/v1/documents/bookings/c4", `{"day":"2027-03"}`)
	stCreateNaN, _ := h.doRaw("", http.MethodPost, "/v1/documents/bookings/c5", `{"day":"2027-03-xx"}`)

	stGetOK, _ := h.doRaw("", http.MethodGet, "/v1/documents/bookings/open", "")
	stGetEarly, _ := h.doRaw("", http.MethodGet, "/v1/documents/bookings/too_early", "")
	stRefOK, _ := h.doRaw("", http.MethodGet, "/v1/documents/tickets/t1", "")
	stRefLate, _ := h.doRaw("", http.MethodGet, "/v1/documents/tickets/t2", "")
	stList, _ := h.doRaw("", http.MethodPost, "/v1/query", `{"collection":"bookings","limit":10}`)

	r := h.res.Report
	t.Logf("now = 2027-03-08T12:00:00Z; import: %d/%d translated, %d issues", r.Translated, r.Allows, len(r.Issues))
	t.Logf("create day=2027-03-01 (+8d -> Mar 9)  -> HTTP %d", stCreateOK)
	t.Logf("create day=2027-02-28 (+8d -> Mar 8)  -> HTTP %d", stCreateLate)
	t.Logf("create day=2027-02-30 (invalid day)   -> HTTP %d", stCreateFeb30)
	t.Logf("create day=2027-03    (missing part)  -> HTTP %d", stCreateShort)
	t.Logf("create day=2027-03-xx (not integer)   -> HTTP %d", stCreateNaN)
	t.Logf("get    day=2027-03-11 (-3d -> Mar 8)  -> HTTP %d", stGetOK)
	t.Logf("get    day=2027-03-12 (-3d -> Mar 9)  -> HTTP %d", stGetEarly)
	t.Logf("get()  sched=2027-03-01 (+8d -> Mar 9)-> HTTP %d", stRefOK)
	t.Logf("get()  sched=2027-02-28 (+8d -> Mar 8)-> HTTP %d", stRefLate)
	t.Logf("list   bookings (stored date rule)    -> HTTP %d", stList)

	// Header = 3 lines; allow list is line 11.
	const listLine = 11
	hasListIssue := false
	for _, is := range r.Issues {
		if is.Line == listLine && is.Msg != "" {
			hasListIssue = true
		} else {
			t.Errorf("unexpected issue outside list line %d: %+v", listLine, is)
		}
	}
	if !hasListIssue {
		t.Errorf("expected report issue for list query on line %d, got %+v", listLine, r.Issues)
	}

	checks := []struct {
		name string
		got  int
		want int
	}{
		{"create 2027-03-01", stCreateOK, http.StatusCreated},
		{"create 2027-02-28", stCreateLate, http.StatusForbidden},
		{"create 2027-02-30", stCreateFeb30, http.StatusForbidden},
		{"create 2027-03", stCreateShort, http.StatusForbidden},
		{"create 2027-03-xx", stCreateNaN, http.StatusForbidden},
		{"get 2027-03-11 (-3d)", stGetOK, http.StatusOK},
		{"get 2027-03-12 (-3d)", stGetEarly, http.StatusForbidden},
		{"get() 2027-03-01 (+8d)", stRefOK, http.StatusOK},
		{"get() 2027-02-28 (+8d)", stRefLate, http.StatusForbidden},
		{"list query refused", stList, http.StatusForbidden},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s: HTTP %d, want %d", c.name, c.got, c.want)
		}
	}
}

// TestDateSplitAndInt checks year, month, and day parsed with split() and int()
// across inline expressions, let bindings, helper functions, varied separators
// and part orders, leading zeros (08/09), single digits, leap days, extra split
// parts, nested/bracketed fields, and exact midnight UTC boundaries.
func TestDateSplitAndInt(t *testing.T) {
	sfx := rand.IntN(9000) + 1000
	// Pick a random valid date so hardcoded answers cannot pass.
	randYear := 2025 + rand.IntN(10)
	randMonth := 1 + rand.IntN(12)
	randDay := 1 + rand.IntN(28)
	randTime := time.Date(randYear, time.Month(randMonth), randDay, 0, 0, 0, 0, time.UTC)

	ruleBody := fmt.Sprintf(`    function parseSlashDMY(text) {
      let parts = text.split('/');
      return timestamp.date(int(parts[2]), int(parts[1]), int(parts[0]));
    }
    function parseColonMDY(text) {
      let parts = text.split(':');
      return timestamp.date(int(parts[2]), int(parts[0]), int(parts[1]));
    }
    match /dash_%d/{id} {
      allow create: if request.time < timestamp.date(int(request.resource.data.day.split('-')[0]), int(request.resource.data.day.split('-')[1]), int(request.resource.data.day.split('-')[2]));
      allow get: if (resource.data.op == 'lt' && request.time < timestamp.date(int(resource.data.day.split('-')[0]), int(resource.data.day.split('-')[1]), int(resource.data.day.split('-')[2])))
        || (resource.data.op == 'le' && request.time <= timestamp.date(int(resource.data.day.split('-')[0]), int(resource.data.day.split('-')[1]), int(resource.data.day.split('-')[2])))
        || (resource.data.op == 'gt' && request.time > timestamp.date(int(resource.data.day.split('-')[0]), int(resource.data.day.split('-')[1]), int(resource.data.day.split('-')[2])))
        || (resource.data.op == 'ge' && request.time >= timestamp.date(int(resource.data.day.split('-')[0]), int(resource.data.day.split('-')[1]), int(resource.data.day.split('-')[2])))
        || (resource.data.op == 'eq' && request.time == timestamp.date(int(resource.data.day.split('-')[0]), int(resource.data.day.split('-')[1]), int(resource.data.day.split('-')[2])))
        || (resource.data.op == 'ne' && request.time != timestamp.date(int(resource.data.day.split('-')[0]), int(resource.data.day.split('-')[1]), int(resource.data.day.split('-')[2])))
        || (resource.data.op == 'rev_gt' && timestamp.date(int(resource.data.day.split('-')[0]), int(resource.data.day.split('-')[1]), int(resource.data.day.split('-')[2])) > request.time);
    }
    match /slash_%d/{id} {
      allow get: if request.time == parseSlashDMY(resource.data.meta.when);
    }
    match /colon_%d/{id} {
      allow create: if request.time <= parseColonMDY(request.resource.data['start-date']);
    }`, sfx, sfx, sfx)

	h := newDateHarness(t, ruleBody, randTime)
	h.requireFullTranslation()

	dashColl := fmt.Sprintf("dash_%d", sfx)
	slashColl := fmt.Sprintf("slash_%d", sfx)
	colonColl := fmt.Sprintf("colon_%d", sfx)

	// 1. Exact midnight UTC boundaries across all 6 comparison ops + reversed operand order
	// on randomized date, leading-zero 08/09 (catches octal parsing!), single-digit,
	// leap days 2028-02-29 & 2000-02-29, Dec 31, and extra trailing split parts.
	dateCases := []struct {
		name string
		day  string
		at   time.Time
	}{
		{"random_padded", fmt.Sprintf("%04d-%02d-%02d", randYear, randMonth, randDay), randTime},
		{"random_unpadded", fmt.Sprintf("%d-%d-%d", randYear, randMonth, randDay), randTime},
		{"octal_trap_08_09", "2027-08-09", time.Date(2027, 8, 9, 0, 0, 0, 0, time.UTC)},
		{"single_digit_3_1", "2027-3-1", time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)},
		{"leap_2028", "2028-02-29", time.Date(2028, 2, 29, 0, 0, 0, 0, time.UTC)},
		{"leap_2000", "2000-02-29", time.Date(2000, 2, 29, 0, 0, 0, 0, time.UTC)},
		{"year_end", "2027-12-31", time.Date(2027, 12, 31, 0, 0, 0, 0, time.UTC)},
		{"trailing_split_parts", "2027-03-01-extra-tag", time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)},
	}

	for _, dc := range dateCases {
		for _, op := range []struct {
			name   string
			before bool
			exact  bool
			after  bool
		}{
			{"lt", true, false, false},
			{"le", true, true, false},
			{"gt", false, false, true},
			{"ge", false, true, true},
			{"eq", false, true, false},
			{"ne", true, false, true},
			{"rev_gt", true, false, false},
		} {
			id := h.nextID("d")
			h.seedStore(dashColl+"/"+id, fmt.Sprintf(`{"op":%q,"day":%q}`, op.name, dc.day))
			for _, probe := range []struct {
				label string
				ts    time.Time
				want  bool
			}{
				{"-1s", dc.at.Add(-time.Second), op.before},
				{"0s", dc.at, op.exact},
				{"+1s", dc.at.Add(time.Second), op.after},
			} {
				h.setNow(probe.ts)
				st, said := h.doRaw("", http.MethodGet, "/v1/documents/"+dashColl+"/"+id, "")
				if got := st == http.StatusOK; got != probe.want {
					t.Errorf("%s (%s) op=%s at %s: allow=%v (HTTP %d %s), want %v", dc.name, dc.day, op.name, probe.label, got, st, said, probe.want)
				}
			}
		}
	}

	// 2. DD/MM/YYYY via let binding and helper function on nested field (meta.when).
	slashID := h.nextID("s")
	h.seedStore(slashColl+"/"+slashID, fmt.Sprintf(`{"meta":{"when":"%02d/%02d/%04d"}}`, randDay, randMonth, randYear))
	h.setNow(randTime)
	if st, said := h.doRaw("", http.MethodGet, "/v1/documents/"+slashColl+"/"+slashID, ""); st != http.StatusOK {
		t.Errorf("DD/MM/YYYY nested match at exact midnight: HTTP %d %s, want 200", st, said)
	}
	h.setNow(randTime.Add(time.Second))
	if st, _ := h.doRaw("", http.MethodGet, "/v1/documents/"+slashColl+"/"+slashID, ""); st != http.StatusForbidden {
		t.Errorf("DD/MM/YYYY nested match at +1s: HTTP %d, want 403", st)
	}

	// 3. MM:DD:YYYY via bracketed field with hyphen ('start-date') on create.
	colonDay := fmt.Sprintf("%02d:%02d:%04d", randMonth, randDay, randYear)
	h.setNow(randTime)
	if st, said := h.doRaw("", http.MethodPost, "/v1/documents/"+colonColl+"/"+h.nextID("c"), fmt.Sprintf(`{"start-date":%q}`, colonDay)); st != http.StatusCreated {
		t.Errorf("MM:DD:YYYY bracketed field at exact midnight: HTTP %d %s, want 201", st, said)
	}
	h.setNow(randTime.Add(time.Second))
	if st, _ := h.doRaw("", http.MethodPost, "/v1/documents/"+colonColl+"/"+h.nextID("c"), fmt.Sprintf(`{"start-date":%q}`, colonDay)); st != http.StatusForbidden {
		t.Errorf("MM:DD:YYYY bracketed field at +1s: HTTP %d, want 403", st)
	}
}

// TestDateDuration checks adding (+) and subtracting (-) duration.value() on
// computed timestamp.date() values across days, weeks, hours, minutes, seconds,
// month boundaries, leap years, and combined open/close windows.
func TestDateDuration(t *testing.T) {
	sfx := rand.IntN(9000) + 1000
	addDays := 4 + rand.IntN(10)
	subDays := 2 + rand.IntN(5)

	ruleBody := fmt.Sprintf(`    function parseDate(day) {
      let p = day.split('-');
      return timestamp.date(int(p[0]), int(p[1]), int(p[2]));
    }
    match /dur_%d/{id} {
      allow get: if (resource.data.mode == 'add8d' && request.time < parseDate(resource.data.day) + duration.value(8, 'd'))
        || (resource.data.mode == 'sub3d' && request.time >= parseDate(resource.data.day) - duration.value(3, 'd'))
        || (resource.data.mode == 'add1w' && parseDate(resource.data.day) + duration.value(1, 'w') > request.time)
        || (resource.data.mode == 'sub12h' && parseDate(resource.data.day) - duration.value(12, 'h') <= request.time)
        || (resource.data.mode == 'add30m' && request.time < parseDate(resource.data.day) + duration.value(30, 'm'))
        || (resource.data.mode == 'sub15s' && request.time >= parseDate(resource.data.day) - duration.value(15, 's'))
        || (resource.data.mode == 'window' && request.time >= parseDate(resource.data.day) - duration.value(%d, 'd') && request.time < parseDate(resource.data.day) + duration.value(%d, 'd'));
    }`, sfx, subDays, addDays)

	h := newDateHarness(t, ruleBody, time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC))
	h.requireFullTranslation()
	coll := fmt.Sprintf("dur_%d", sfx)

	cases := []struct {
		name     string
		mode     string
		day      string
		boundary time.Time
		atBefore bool
		atExact  bool
		atAfter  bool
	}{
		// 2027-03-01 + 8d = 2027-03-09T00:00:00Z
		{"add8d_mar1", "add8d", "2027-03-01", time.Date(2027, 3, 9, 0, 0, 0, 0, time.UTC), true, false, false},
		// 2027-03-01 - 3d = 2027-02-26T00:00:00Z (non-leap year: Feb has 28 days)
		{"sub3d_nonleap", "sub3d", "2027-03-01", time.Date(2027, 2, 26, 0, 0, 0, 0, time.UTC), false, true, true},
		// 2028-03-01 - 3d = 2028-02-27T00:00:00Z (leap year: Feb has 29 days!)
		{"sub3d_leap", "sub3d", "2028-03-01", time.Date(2028, 2, 27, 0, 0, 0, 0, time.UTC), false, true, true},
		// 2027-03-01 + 1w = 2027-03-08T00:00:00Z (reversed operand order)
		{"add1w", "add1w", "2027-03-01", time.Date(2027, 3, 8, 0, 0, 0, 0, time.UTC), true, false, false},
		// 2027-03-01 - 12h = 2027-02-28T12:00:00Z
		{"sub12h", "sub12h", "2027-03-01", time.Date(2027, 2, 28, 12, 0, 0, 0, time.UTC), false, true, true},
		// 2027-03-01 + 30m = 2027-03-01T00:30:00Z
		{"add30m", "add30m", "2027-03-01", time.Date(2027, 3, 1, 0, 30, 0, 0, time.UTC), true, false, false},
		// 2027-03-01 - 15s = 2027-02-28T23:59:45Z
		{"sub15s", "sub15s", "2027-03-01", time.Date(2027, 2, 28, 23, 59, 45, 0, time.UTC), false, true, true},
	}

	for _, tc := range cases {
		id := h.nextID("dur")
		h.seedStore(coll+"/"+id, fmt.Sprintf(`{"mode":%q,"day":%q}`, tc.mode, tc.day))
		for _, p := range []struct {
			label string
			ts    time.Time
			want  bool
		}{
			{"-1s", tc.boundary.Add(-time.Second), tc.atBefore},
			{"0s", tc.boundary, tc.atExact},
			{"+1s", tc.boundary.Add(time.Second), tc.atAfter},
		} {
			h.setNow(p.ts)
			st, said := h.doRaw("", http.MethodGet, "/v1/documents/"+coll+"/"+id, "")
			if got := st == http.StatusOK; got != p.want {
				t.Errorf("%s (%s %s) at %s: allow=%v (HTTP %d %s), want %v", tc.name, tc.mode, tc.day, p.label, got, st, said, p.want)
			}
		}
	}

	// Combined window [day - subDays, day + addDays) on a randomized date.
	base := time.Date(2026+rand.IntN(6), time.Month(1+rand.IntN(12)), 1+rand.IntN(28), 0, 0, 0, 0, time.UTC)
	wid := h.nextID("win")
	h.seedStore(coll+"/"+wid, fmt.Sprintf(`{"mode":"window","day":%q}`, base.Format("2006-01-02")))
	openAt := base.AddDate(0, 0, -subDays)
	closeAt := base.AddDate(0, 0, addDays)
	for _, p := range []struct {
		label string
		ts    time.Time
		want  bool
	}{
		{"before_open", openAt.Add(-time.Second), false},
		{"exact_open", openAt, true},
		{"before_close", closeAt.Add(-time.Second), true},
		{"exact_close", closeAt, false},
	} {
		h.setNow(p.ts)
		st, said := h.doRaw("", http.MethodGet, "/v1/documents/"+coll+"/"+wid, "")
		if got := st == http.StatusOK; got != p.want {
			t.Errorf("window [-%dd, +%dd) on %s at %s: allow=%v (HTTP %d %s), want %v", subDays, addDays, base.Format("2006-01-02"), p.label, got, st, said, p.want)
		}
	}
}

// TestDateSources verifies computed timestamp.date() across all three document
// sources (new request.resource.data, stored resource.data, and get()-read docs),
// partial updates preserving the date field, missing get() docs, cross-document
// comparisons, and resistance to caller-supplied spoofing fields.
func TestDateSources(t *testing.T) {
	sfx := rand.IntN(9000) + 1000
	itemsColl := fmt.Sprintf("srcitems_%d", sfx)
	refColl := fmt.Sprintf("srcref_%d", sfx)
	cfgColl := fmt.Sprintf("srccfg_%d", sfx)
	usersColl := fmt.Sprintf("srcusers_%d", sfx)
	orgsColl := fmt.Sprintf("srcorgs_%d", sfx)

	ruleBody := fmt.Sprintf(`    function parseDate(day) {
      let p = day.split('-');
      return timestamp.date(int(p[0]), int(p[1]), int(p[2]));
    }
    match /%s/{id} {
      allow create: if request.time < parseDate(request.resource.data.day) + duration.value(5, 'd')
        && request.time >= parseDate(get(/databases/$(database)/documents/%s/$(request.resource.data.refId)).data.open) - duration.value(1, 'd');
      allow update: if request.time < parseDate(request.resource.data.day) + duration.value(5, 'd')
        && request.time >= parseDate(resource.data.day) - duration.value(2, 'd');
      allow get: if request.time < parseDate(get(/databases/$(database)/documents/%s/$(id)).data.open) + duration.value(10, 'd')
        && parseDate(resource.data.day) <= parseDate(get(/databases/$(database)/documents/%s/global).data.cutoff);
      allow delete: if request.time >= parseDate(resource.data.day)
        && request.time != parseDate(get(/databases/$(database)/documents/%s/$(id)).data.open);
    }
    match /%s/{org}/events/{id} {
      allow create: if request.auth != null
        && request.time < parseDate(get(/databases/$(database)/documents/%s/$(request.auth.uid)).data.window.cutoff)
        && request.time >= parseDate(get(/databases/$(database)/documents/%s/$(org)).data.start)
        && request.time < parseDate(request.resource.data.day) + duration.value(3, 'd');
    }
    match /%s/{id} { allow get: if true; }
    match /%s/{id} { allow get: if true; }
    match /%s/{id} { allow get: if true; }
    match /%s/{id} { allow get: if true; }`,
		itemsColl, refColl, refColl, cfgColl, refColl,
		orgsColl, usersColl, orgsColl,
		refColl, cfgColl, usersColl, orgsColl)

	now := time.Date(2027, 6, 10, 12, 0, 0, 0, time.UTC)
	h := newDateHarness(t, ruleBody, now)
	h.requireFullTranslation()

	// Seed static config and get() reference documents into both log and store.
	h.seed(cfgColl+"/global", `{"cutoff":"2027-06-20"}`)
	h.seed(refColl+"/r_ok", `{"open":"2027-06-11"}`)   // -1d = Jun 10 00:00 <= Jun 10 12:00 (ok)
	h.seed(refColl+"/r_late", `{"open":"2027-06-12"}`) // -1d = Jun 11 00:00 > Jun 10 12:00 (refused)

	// 1. Create using new doc (request.resource.data) + dynamic-path get() doc.
	// 2027-06-06 + 5d = Jun 11 > Jun 10 12:00 (allowed).
	if st, said := h.doRaw("", http.MethodPost, "/v1/documents/"+itemsColl+"/c1", `{"day":"2027-06-06","refId":"r_ok"}`); st != http.StatusCreated {
		t.Errorf("create valid new + get(): HTTP %d %s, want 201", st, said)
	}
	// New doc expired: 2027-06-05 + 5d = Jun 10 00:00 < Jun 10 12:00 (refused).
	if st, _ := h.doRaw("", http.MethodPost, "/v1/documents/"+itemsColl+"/c2", `{"day":"2027-06-05","refId":"r_ok"}`); st != http.StatusForbidden {
		t.Errorf("create expired new doc: HTTP %d, want 403", st)
	}
	// get() doc too late (refused).
	if st, _ := h.doRaw("", http.MethodPost, "/v1/documents/"+itemsColl+"/c3", `{"day":"2027-06-06","refId":"r_late"}`); st != http.StatusForbidden {
		t.Errorf("create get() doc too late: HTTP %d, want 403", st)
	}
	// get() target missing (refused).
	if st, _ := h.doRaw("", http.MethodPost, "/v1/documents/"+itemsColl+"/c4", `{"day":"2027-06-06","refId":"missing_ref"}`); st != http.StatusForbidden {
		t.Errorf("create missing get() target: HTTP %d, want 403", st)
	}

	// 2. Update: both stored resource.data.day and new request.resource.data.day checked,
	// including partial updateMask touching an unrelated field (note).
	h.seed(itemsColl+"/u_ok", `{"day":"2027-06-12","note":"a"}`)  // stored -2d = Jun 10 00:00 <= now; +5d = Jun 17 > now
	h.seed(itemsColl+"/u_bad", `{"day":"2027-06-13","note":"a"}`) // stored -2d = Jun 11 00:00 > now
	if st, said := h.doRaw("", http.MethodPatch, "/v1/documents/"+itemsColl+"/u_ok?updateMask=note", `{"note":"b"}`); st != http.StatusOK {
		t.Errorf("partial update keeping valid day: HTTP %d %s, want 200", st, said)
	}
	if st, _ := h.doRaw("", http.MethodPatch, "/v1/documents/"+itemsColl+"/u_bad?updateMask=note", `{"note":"b"}`); st != http.StatusForbidden {
		t.Errorf("partial update with disallowed stored day: HTTP %d, want 403", st)
	}
	if st, _ := h.doRaw("", http.MethodPatch, "/v1/documents/"+itemsColl+"/u_ok?updateMask=day", `{"day":"2027-06-04"}`); st != http.StatusForbidden {
		t.Errorf("update setting expired new day: HTTP %d, want 403", st)
	}

	// 3. Get: stored doc + wildcard get() + static-path get() cross-doc date comparison.
	h.seed(refColl+"/g1", `{"open":"2027-06-01"}`) // +10d = Jun 11 > Jun 10 12:00
	h.seedStore(itemsColl+"/g1", `{"day":"2027-06-20"}`)
	if st, said := h.doRaw("", http.MethodGet, "/v1/documents/"+itemsColl+"/g1", ""); st != http.StatusOK {
		t.Errorf("get matching stored <= static get() and < wildcard get()+10d: HTTP %d %s, want 200", st, said)
	}
	// Stored day after static cutoff (2027-06-21 > 2027-06-20) -> refused.
	h.seed(refColl+"/g2", `{"open":"2027-06-01"}`)
	h.seedStore(itemsColl+"/g2", `{"day":"2027-06-21"}`)
	if st, _ := h.doRaw("", http.MethodGet, "/v1/documents/"+itemsColl+"/g2", ""); st != http.StatusForbidden {
		t.Errorf("get stored day > static get() cutoff: HTTP %d, want 403", st)
	}
	// Wildcard get() expired (2027-05-31 + 10d = Jun 10 00:00 < Jun 10 12:00) -> refused.
	h.seed(refColl+"/g3", `{"open":"2027-05-31"}`)
	h.seedStore(itemsColl+"/g3", `{"day":"2027-06-15"}`)
	if st, _ := h.doRaw("", http.MethodGet, "/v1/documents/"+itemsColl+"/g3", ""); st != http.StatusForbidden {
		t.Errorf("get expired wildcard get(): HTTP %d, want 403", st)
	}

	// 4. Delete: stored doc >= check AND != get() doc (missing get() target must fail closed even under !=!).
	h.seed(itemsColl+"/del_ok", `{"day":"2027-06-10"}`)
	h.seed(refColl+"/del_ok", `{"open":"2027-06-09"}`)
	if st, said := h.doRaw("", http.MethodDelete, "/v1/documents/"+itemsColl+"/del_ok", ""); st != http.StatusOK {
		t.Errorf("delete valid stored + get(): HTTP %d %s, want 200", st, said)
	}
	h.seed(itemsColl+"/del_missing", `{"day":"2027-06-10"}`)
	if st, _ := h.doRaw("", http.MethodDelete, "/v1/documents/"+itemsColl+"/del_missing", ""); st != http.StatusForbidden {
		t.Errorf("delete with missing get() doc under != must fail closed: HTTP %d, want 403", st)
	}

	// 5. Subcollection + authenticated user get() with nested field (window.cutoff) + batch check.
	h.seed(usersColl+"/alice", `{"window":{"cutoff":"2027-06-11"}}`)
	h.seed(usersColl+"/bob", `{"window":{"cutoff":"2027-06-10"}}`)
	h.seed(orgsColl+"/acme", `{"start":"2027-06-10"}`)
	alice := dateClaimsHeader("alice")
	bob := dateClaimsHeader("bob")
	if st, said := h.doRaw(alice, http.MethodPost, "/v1/documents/"+orgsColl+"/acme/events/e1", `{"day":"2027-06-08"}`); st != http.StatusCreated {
		t.Errorf("subcollection create by alice (valid nested get()): HTTP %d %s, want 201", st, said)
	}
	if st, _ := h.doRaw(bob, http.MethodPost, "/v1/documents/"+orgsColl+"/acme/events/e2", `{"day":"2027-06-08"}`); st != http.StatusForbidden {
		t.Errorf("subcollection create by bob (expired nested get()): HTTP %d, want 403", st)
	}
	// Batch with two writes: both valid succeeds; second invalid (Feb 30) refuses the batch.
	goodBatch := fmt.Sprintf(`{"writes":[{"op":"create","path":%q,"data":{"day":"2027-06-08"}},{"op":"create","path":%q,"data":{"day":"2027-06-09"}}]}`,
		orgsColl+"/acme/events/b1", orgsColl+"/acme/events/b2")
	if st, said := h.doRaw(alice, http.MethodPost, "/v1/batch", goodBatch); st != http.StatusOK {
		t.Errorf("valid two-write batch: HTTP %d %s, want 200", st, said)
	}
	badBatch := fmt.Sprintf(`{"writes":[{"op":"create","path":%q,"data":{"day":"2027-06-08"}},{"op":"create","path":%q,"data":{"day":"2027-02-30"}}]}`,
		orgsColl+"/acme/events/b3", orgsColl+"/acme/events/b4")
	if st, _ := h.doRaw(alice, http.MethodPost, "/v1/batch", badBatch); st != http.StatusForbidden {
		t.Errorf("batch with second write having 2027-02-30: HTTP %d, want 403", st)
	}

	// 6. Anti-spoofing: extra fields matching schema/manifest names cannot inject a fake computed date.
	rawManifest, err := json.Marshal(h.res.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	spoofDoc := map[string]any{"day": "2020-01-01", "refId": "r_ok"}
	for _, m := range regexp.MustCompile(`"([^"\s]{1,40})"`).FindAllStringSubmatch(h.res.Schema+string(rawManifest), -1) {
		k := m[1]
		if k != "day" && k != "refId" {
			spoofDoc[k] = "2099-01-01T00:00:00Z"
		}
	}
	spoofJSON, _ := json.Marshal(spoofDoc)
	if st, said := h.doRaw("", http.MethodPost, "/v1/documents/"+itemsColl+"/spoof", string(spoofJSON)); st/100 != 4 {
		t.Errorf("spoofed computed date fields allowed create: HTTP %d %s, want 4xx", st, said)
	}
}

// TestDateInvalidInputs verifies that missing split parts, non-whole-number parts,
// non-existent calendar dates (including 30 February and non-leap 29 February),
// non-string fields, and missing fields all fail closed across <, >=, !=, and !()
// and across new, stored, and get()-read documents.
func TestDateInvalidInputs(t *testing.T) {
	sfx := rand.IntN(9000) + 1000
	newColl := fmt.Sprintf("invnew_%d", sfx)
	oldColl := fmt.Sprintf("invold_%d", sfx)
	refColl := fmt.Sprintf("invref_%d", sfx)

	ruleBody := fmt.Sprintf(`    function parseDate(day) {
      let p = day.split('-');
      return timestamp.date(int(p[0]), int(p[1]), int(p[2]));
    }
    match /%s/{id} {
      allow create: if (request.resource.data.op == 'lt' && request.time < parseDate(request.resource.data.day))
        || (request.resource.data.op == 'ge' && request.time >= parseDate(request.resource.data.day))
        || (request.resource.data.op == 'ne' && request.time != parseDate(request.resource.data.day))
        || (request.resource.data.op == 'not_lt' && !(request.time < parseDate(request.resource.data.day)));
    }
    match /%s/{id} {
      allow get: if (resource.data.op == 'lt' && request.time < parseDate(resource.data.day))
        || (resource.data.op == 'ge' && request.time >= parseDate(resource.data.day))
        || (resource.data.op == 'ne' && request.time != parseDate(resource.data.day))
        || (resource.data.op == 'not_lt' && !(request.time < parseDate(resource.data.day)))
        || (resource.data.op == 'ref_lt' && request.time < parseDate(get(/databases/$(database)/documents/%s/$(id)).data.day))
        || (resource.data.op == 'ref_ge' && request.time >= parseDate(get(/databases/$(database)/documents/%s/$(id)).data.day))
        || (resource.data.op == 'ref_ne' && request.time != parseDate(get(/databases/$(database)/documents/%s/$(id)).data.day));
    }
    match /%s/{id} { allow get: if true; }`, newColl, oldColl, refColl, refColl, refColl, refColl)

	now := time.Date(2027, 6, 15, 12, 0, 0, 0, time.UTC)
	h := newDateHarness(t, ruleBody, now)
	h.requireFullTranslation()

	badDocs := []struct {
		name      string
		fieldJSON string // raw JSON value for "day", or "" to omit the field
	}{
		// Missing split parts
		{"empty_string", `""`},
		{"only_year", `"2027"`},
		{"missing_day_part", `"2027-03"`},
		{"wrong_separator", `"2027/03/01"`},
		// Non-whole-number parts
		{"fraction_day", `"2027-03-1.5"`},
		{"float_month", `"2027-3.0-01"`},
		{"alpha_month", `"2027-mar-01"`},
		{"empty_middle_part", `"2027--01"`},
		{"space_before_part", `"2027- 03-01"`},
		{"space_after_part", `"2027-03-01 "`},
		{"iso_timestamp_tail", `"2027-03-01T00:00:00Z"`},
		{"all_letters", `"abc-de-fg"`},
		{"int64_overflow", `"99999999999999999999-03-01"`},
		// Non-existent calendar dates
		{"feb_30_nonleap", `"2027-02-30"`},
		{"feb_30_leap", `"2028-02-30"`},
		{"feb_29_nonleap", `"2027-02-29"`},
		{"feb_29_century_nonleap", `"2100-02-29"`},
		{"apr_31", `"2027-04-31"`},
		{"jun_31", `"2027-06-31"`},
		{"sep_31", `"2027-09-31"`},
		{"nov_31", `"2027-11-31"`},
		{"month_0", `"2027-00-15"`},
		{"month_13", `"2027-13-01"`},
		{"day_0", `"2027-03-00"`},
		{"day_32", `"2027-03-32"`},
		{"year_0", `"0000-01-01"`},
		{"year_10000", `"10000-01-01"`},
		// Non-string and missing field
		{"null_field", `null`},
		{"int_field", `20270301`},
		{"bool_field", `true`},
		{"list_field", `["2027","03","01"]`},
		{"map_field", `{"y":2027}`},
		{"missing_field", ``},
	}

	makeBody := func(op, fieldJSON string) string {
		if fieldJSON == "" {
			return fmt.Sprintf(`{"op":%q}`, op)
		}
		return fmt.Sprintf(`{"op":%q,"day":%s}`, op, fieldJSON)
	}

	// 1. Check every bad value on stored doc across ALL four ops (<, >=, !=, !(<))
	// and on get() doc across ref_lt, ref_ge, ref_ne.
	for _, tc := range badDocs {
		for _, op := range []string{"lt", "ge", "ne", "not_lt"} {
			id := h.nextID("o")
			h.seedStore(oldColl+"/"+id, makeBody(op, tc.fieldJSON))
			if st, said := h.doRaw("", http.MethodGet, "/v1/documents/"+oldColl+"/"+id, ""); st != http.StatusForbidden {
				t.Errorf("stored %s op=%s: HTTP %d %s, want 403", tc.name, op, st, said)
			}
		}
		isNonString := tc.fieldJSON != "" && !strings.HasPrefix(tc.fieldJSON, `"`) && tc.fieldJSON != "null"
		refID := h.nextID("r")
		if tc.fieldJSON == "" {
			h.seed(refColl+"/"+refID, `{}`)
		} else {
			h.seed(refColl+"/"+refID, fmt.Sprintf(`{"day":%s}`, tc.fieldJSON))
		}
		for _, op := range []string{"ref_lt", "ref_ge", "ref_ne"} {
			h.seedStore(oldColl+"/"+refID, fmt.Sprintf(`{"op":%q}`, op))
			st, said := h.doRaw("", http.MethodGet, "/v1/documents/"+oldColl+"/"+refID, "")
			if st != http.StatusForbidden && (!isNonString || st != http.StatusBadRequest) {
				t.Errorf("get() %s op=%s: HTTP %d %s, want 403", tc.name, op, st, said)
			}
		}
	}

	// 2. Check representative bad values across all 4 ops on create (new document).
	for _, tc := range []struct {
		name      string
		fieldJSON string
	}{
		{"missing_day_part", `"2027-03"`},
		{"fraction_day", `"2027-03-1.5"`},
		{"alpha_month", `"2027-mar-01"`},
		{"feb_30_nonleap", `"2027-02-30"`},
		{"feb_29_nonleap", `"2027-02-29"`},
		{"apr_31", `"2027-04-31"`},
		{"month_13", `"2027-13-01"`},
		{"int_field", `20270301`},
		{"missing_field", ``},
	} {
		for _, op := range []string{"lt", "ge", "ne", "not_lt"} {
			st, said := h.doRaw("", http.MethodPost, "/v1/documents/"+newColl+"/"+h.nextID("n"), makeBody(op, tc.fieldJSON))
			if st != http.StatusForbidden {
				t.Errorf("create %s op=%s: HTTP %d %s, want 403", tc.name, op, st, said)
			}
		}
	}

	// Sanity check: a valid date succeeds on the same collections so a total-deny fake fails.
	if st, said := h.doRaw("", http.MethodPost, "/v1/documents/"+newColl+"/"+h.nextID("ok"), `{"op":"lt","day":"2027-07-01"}`); st != http.StatusCreated {
		t.Errorf("valid create control: HTTP %d %s, want 201", st, said)
	}
	okID := h.nextID("okg")
	h.seed(refColl+"/"+okID, `{"day":"2027-07-01"}`)
	h.seedStore(oldColl+"/"+okID, `{"op":"ref_lt"}`)
	if st, said := h.doRaw("", http.MethodGet, "/v1/documents/"+oldColl+"/"+okID, ""); st != http.StatusOK {
		t.Errorf("valid get() control: HTTP %d %s, want 200", st, said)
	}
}

// TestDateListQuery checks that a list query whose rule computes a date from the
// stored document is refused at runtime and reported by the import, that allow read
// still allows valid gets while refusing and reporting list, and that unrelated
// list queries continue to work.
func TestDateListQuery(t *testing.T) {
	sfx := rand.IntN(9000) + 1000
	listColl := fmt.Sprintf("qlist_%d", sfx)
	readColl := fmt.Sprintf("qread_%d", sfx)
	plainColl := fmt.Sprintf("qplain_%d", sfx)

	// Header = 3 lines; body starts on line 4.
	ruleBody := fmt.Sprintf(`    function parseDate(day) {
      let p = day.split('-');
      return timestamp.date(int(p[0]), int(p[1]), int(p[2]));
    }
    match /%s/{id} {
      allow list: if request.time < parseDate(resource.data.day) + duration.value(8, 'd');
    }
    match /%s/{id} {
      allow read: if request.time < parseDate(resource.data.day);
    }
    match /%s/{id} {
      allow list: if resource.data.published == true;
    }
    match /bylookup/{id} {
      allow read: if request.time < parseDate(get(/databases/$(database)/documents/calendars/$(id)).data.day);
    }
    match /calendars/{id} {
      allow get: if true;
    }`, listColl, readColl, plainColl)
	const (
		listLine  = 9
		readLine  = 12
		plainLine = 15
	)

	now := time.Date(2027, 3, 5, 12, 0, 0, 0, time.UTC)
	h := newDateHarness(t, ruleBody, now)

	// 1. Report checks.
	hasList, hasRead, hasPlain := false, false, false
	for _, is := range h.res.Report.Issues {
		switch is.Line {
		case listLine:
			if is.Msg != "" {
				hasList = true
			}
		case readLine:
			if is.Msg != "" {
				hasRead = true
			}
		case plainLine:
			hasPlain = true
		}
	}
	if !hasList {
		t.Errorf("expected import report issue on allow list line %d, got:\n%s", listLine, h.res.Report.Markdown())
	}
	if !hasRead {
		t.Errorf("expected import report issue on allow read line %d, got:\n%s", readLine, h.res.Report.Markdown())
	}
	if hasPlain {
		t.Errorf("unexpected report issue on plain list line %d:\n%s", plainLine, h.res.Report.Markdown())
	}

	// Seed documents that would satisfy the date rules if list were allowed.
	h.seedStore(listColl+"/future", `{"day":"2027-03-10"}`)
	h.seedStore(readColl+"/future", `{"day":"2027-03-10"}`)
	h.seedStore(readColl+"/past", `{"day":"2027-03-01"}`)
	h.seedStore(readColl+"/feb30", `{"day":"2027-02-30"}`)
	h.seedStore(plainColl+"/p1", `{"published":true}`)
	h.seedStore(plainColl+"/p2", `{"published":false}`)

	// 2. Both list queries over stored computed dates MUST be refused (HTTP 403).
	if st, said := h.doRaw("", http.MethodPost, "/v1/query", fmt.Sprintf(`{"collection":%q,"limit":20}`, listColl)); st != http.StatusForbidden {
		t.Errorf("list query on allow list stored-date rule: HTTP %d %s, want 403", st, said)
	}
	if st, said := h.doRaw("", http.MethodPost, "/v1/query", fmt.Sprintf(`{"collection":%q,"limit":20}`, readColl)); st != http.StatusForbidden {
		t.Errorf("list query on allow read stored-date rule: HTTP %d %s, want 403", st, said)
	}

	// A date based on a per-document lookup cannot be resolved once for the list.
	h.seed("calendars/future", `{"day":"2027-03-10"}`)
	h.seedStore("bylookup/future", `{"day":"2020-01-01"}`)
	if st, said := h.doRaw("", http.MethodGet, "/v1/documents/bylookup/future", ""); st != http.StatusOK {
		t.Errorf("get with future lookup: HTTP %d %s, want 200", st, said)
	}
	if st, said := h.doRaw("", http.MethodPost, "/v1/query", `{"collection":"bylookup","limit":20}`); st != http.StatusForbidden {
		t.Errorf("list with per-document date lookup: HTTP %d %s, want 403", st, said)
	}
	if !slices.ContainsFunc(h.res.Report.Issues, func(issue firestore.Issue) bool { return issue.Line == 18 && issue.Msg != "" }) {
		t.Errorf("expected a report on the per-document lookup at line 18: %s", h.res.Report.Markdown())
	}

	// 3. Under allow read, GET still enforces the computed date rule accurately.
	if st, said := h.doRaw("", http.MethodGet, "/v1/documents/"+readColl+"/future", ""); st != http.StatusOK {
		t.Errorf("get future doc under allow read: HTTP %d %s, want 200", st, said)
	}
	if st, _ := h.doRaw("", http.MethodGet, "/v1/documents/"+readColl+"/past", ""); st != http.StatusForbidden {
		t.Errorf("get past doc under allow read: HTTP %d, want 403", st)
	}
	if st, _ := h.doRaw("", http.MethodGet, "/v1/documents/"+readColl+"/feb30", ""); st != http.StatusForbidden {
		t.Errorf("get feb30 doc under allow read: HTTP %d, want 403", st)
	}

	// 4. Unrelated list query still succeeds and returns only allowed documents.
	st, said := h.doRaw("", http.MethodPost, "/v1/query", fmt.Sprintf(`{"collection":%q,"limit":20}`, plainColl))
	if st != http.StatusOK {
		t.Fatalf("plain list query: HTTP %d %s, want 200", st, said)
	}
	var out struct {
		Documents []struct {
			Path string `json:"path"`
		} `json:"documents"`
	}
	if err := json.Unmarshal([]byte(said), &out); err != nil {
		t.Fatalf("decode query: %v (%s)", err, said)
	}
	got := make([]string, len(out.Documents))
	for i, d := range out.Documents {
		got[i] = d.Path
	}
	slices.Sort(got)
	if !slices.Equal(got, []string{plainColl + "/p1"}) {
		t.Errorf("plain list query got %v, want [%s/p1]", got, plainColl)
	}
}

// TestDateUnchangedBehavior confirms that existing literal timestamp.date() rules
// (including in list queries) and standard non-date rules continue to translate
// and enforce unchanged.
func TestDateUnchangedBehavior(t *testing.T) {
	ruleBody := `    match /notices/{id} {
      allow create: if request.auth != null
        && request.resource.data.title is string
        && request.resource.data.title.size() <= 10
        && request.time < timestamp.date(2027, 3, 1) + duration.value(8, 'd');
      allow update: if request.resource.data.diff(resource.data).affectedKeys().hasOnly(['published'])
        && request.time >= timestamp.date(2027, 3, 1) - duration.value(2, 'd');
      allow list: if request.time < timestamp.date(2027, 3, 1) + duration.value(8, 'd')
        && resource.data.published == true;
    }`

	h := newDateHarness(t, ruleBody, time.Date(2027, 3, 8, 23, 59, 59, 0, time.UTC))
	h.requireFullTranslation()

	alice := dateClaimsHeader("alice")
	if st, said := h.doRaw(alice, http.MethodPost, "/v1/documents/notices/n1", `{"title":"hello","published":false}`); st != http.StatusCreated {
		t.Fatalf("literal date create before deadline: HTTP %d %s", st, said)
	}
	h.setNow(time.Date(2027, 3, 9, 0, 0, 0, 0, time.UTC))
	if st, _ := h.doRaw(alice, http.MethodPost, "/v1/documents/notices/n2", `{"title":"hello","published":false}`); st != http.StatusForbidden {
		t.Errorf("literal date create at deadline: HTTP %d, want 403", st)
	}
	// Literal timestamp.date() in list query still works before deadline and denies after.
	h.seedStore("notices/pub", `{"title":"ok","published":true}`)
	h.seedStore("notices/draft", `{"title":"no","published":false}`)
	h.setNow(time.Date(2027, 3, 8, 12, 0, 0, 0, time.UTC))
	st, said := h.doRaw("", http.MethodPost, "/v1/query", `{"collection":"notices","limit":10}`)
	if st != http.StatusOK || !strings.Contains(said, "notices/pub") || strings.Contains(said, "notices/draft") {
		t.Errorf("literal date list before deadline: HTTP %d %s", st, said)
	}
	h.setNow(time.Date(2027, 3, 9, 0, 0, 0, 0, time.UTC))
	if st, _ := h.doRaw("", http.MethodPost, "/v1/query", `{"collection":"notices","limit":10}`); st != http.StatusForbidden {
		t.Errorf("literal date list after deadline: HTTP %d, want 403", st)
	}
}
