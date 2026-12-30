package dataapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

type fractionsStoredDoc struct {
	path       string
	collection string
	rawJSON    string
	data       map[string]any
	types      map[string]string
	seq        int64
}

// fractionsPG is a pure-Go loopback pgproto3 server answering projection.Store.Get
// and projection.Store.Query without Postgres or external network access.
type fractionsPG struct {
	mu   sync.RWMutex
	docs map[string]fractionsStoredDoc
	seq  int64
	ln   net.Listener
	pool *pgxpool.Pool
}

func newFractionsPG(t *testing.T) *fractionsPG {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	pg := &fractionsPG{
		docs: map[string]fractionsStoredDoc{},
		ln:   ln,
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go pg.serveConn(conn)
		}
	}()
	dsn := fmt.Sprintf("postgres://test@%s/test?sslmode=disable&default_query_exec_mode=simple_protocol", ln.Addr().String())
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		_ = ln.Close()
		t.Fatal(err)
	}
	pg.pool = pool
	t.Cleanup(func() {
		pool.Close()
		_ = ln.Close()
	})
	return pg
}

func (pg *fractionsPG) put(docPath, rawJSON string, types map[string]string) {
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
	var tc map[string]string
	if len(types) > 0 {
		tc = make(map[string]string, len(types))
		for k, v := range types {
			tc[k] = v
		}
	}
	pg.docs[docPath] = fractionsStoredDoc{
		path:       docPath,
		collection: path.Dir(docPath),
		rawJSON:    rawJSON,
		data:       m,
		types:      tc,
		seq:        pg.seq,
	}
}

func (pg *fractionsPG) serveConn(conn net.Conn) {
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

func (pg *fractionsPG) handleSQL(be *pgproto3.Backend, sql string) {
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
	// Single-document Store.Get query:
	// SELECT path, data, seq, deleted, create_time, update_time, types FROM documents WHERE path = '...'
	if strings.Contains(s, "deleted, create_time, update_time, types FROM documents WHERE path =") {
		_, rhs, _ := strings.Cut(s, "WHERE path =")
		target := fractionsUnquoteSQL(strings.TrimSpace(rhs))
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
			var typesBytes []byte
			if len(doc.types) > 0 {
				typesBytes, _ = json.Marshal(doc.types)
			}
			be.Send(&pgproto3.DataRow{Values: [][]byte{
				[]byte(doc.path),
				[]byte(doc.rawJSON),
				[]byte(strconv.FormatInt(doc.seq, 10)),
				[]byte("f"),
				ts,
				ts,
				typesBytes,
			}})
			be.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
		} else {
			be.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 0")})
		}
		be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		return
	}
	// Structured query from Store.Query:
	pg.mu.RLock()
	all := make([]fractionsStoredDoc, 0, len(pg.docs))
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
	var matched []fractionsStoredDoc
	for _, d := range all {
		if where == "" || fractionsEvalSQL(where, d) {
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
		var typesBytes []byte
		if len(d.types) > 0 {
			typesBytes, _ = json.Marshal(d.types)
		}
		be.Send(&pgproto3.DataRow{Values: [][]byte{
			[]byte(d.path),
			[]byte(d.rawJSON),
			[]byte(strconv.FormatInt(d.seq, 10)),
			ts,
			ts,
			typesBytes,
		}})
	}
	be.Send(&pgproto3.CommandComplete{CommandTag: []byte(fmt.Sprintf("SELECT %d", len(matched)))})
	be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
}

func fractionsUnquoteSQL(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimSpace(strings.TrimSuffix(s, "::jsonb"))
	s = strings.TrimSpace(strings.TrimSuffix(s, "::text"))
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		return strings.ReplaceAll(s[1:len(s)-1], "''", "'")
	}
	return s
}

func fractionsStripOuter(s string) string {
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

func fractionsSplitTop(s, kw string) []string {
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

func fractionsEvalSQL(expr string, d fractionsStoredDoc) bool {
	s := fractionsStripOuter(expr)
	if orParts := fractionsSplitTop(s, " OR "); len(orParts) > 1 {
		for _, p := range orParts {
			if fractionsEvalSQL(p, d) {
				return true
			}
		}
		return false
	}
	if andParts := fractionsSplitTop(s, " AND "); len(andParts) > 1 {
		for _, p := range andParts {
			if !fractionsEvalSQL(p, d) {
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
			return !fractionsEvalSQL(inner, d)
		}
		return !fractionsEvalSQL(inner, d)
	}
	switch s {
	case "true", "TRUE":
		return true
	case "false", "FALSE":
		return false
	}
	if strings.HasPrefix(s, "collection = ") {
		want := fractionsUnquoteSQL(strings.TrimPrefix(s, "collection = "))
		return d.collection == want
	}
	if strings.HasPrefix(s, "collection_group = ") {
		want := fractionsUnquoteSQL(strings.TrimPrefix(s, "collection_group = "))
		return path.Base(d.collection) == want
	}
	if strings.HasPrefix(s, "starts_with(collection, ") {
		arg := strings.TrimSuffix(strings.TrimPrefix(s, "starts_with(collection, "), ")")
		return strings.HasPrefix(d.collection, fractionsUnquoteSQL(arg))
	}
	if strings.HasPrefix(s, "data @> ") {
		raw := fractionsUnquoteSQL(strings.TrimPrefix(s, "data @> "))
		dec := json.NewDecoder(strings.NewReader(raw))
		dec.UseNumber()
		var sub any
		if err := dec.Decode(&sub); err != nil {
			return false
		}
		return fractionsJSONContains(d.data, sub)
	}
	if strings.HasSuffix(s, " IS NOT NULL") {
		lhs := strings.TrimSpace(strings.TrimSuffix(s, " IS NOT NULL"))
		_, ok := fractionsExtractField(lhs, d)
		return ok
	}
	for _, op := range []string{" <> ", " != ", " <= ", " >= ", " = ", " < ", " > "} {
		if parts := fractionsSplitTop(s, op); len(parts) == 2 {
			return fractionsEvalSQLCmp(strings.TrimSpace(parts[0]), strings.TrimSpace(op), strings.TrimSpace(parts[1]), d)
		}
	}
	return false
}

func fractionsJSONContains(sup, sub any) bool {
	switch sb := sub.(type) {
	case map[string]any:
		sp, ok := sup.(map[string]any)
		if !ok {
			return false
		}
		for k, v := range sb {
			sv, exists := sp[k]
			if !exists || !fractionsJSONContains(sv, v) {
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
				if fractionsJSONContains(got, want) {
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
	if lf, ok1 := fractionsToFloat(sup); ok1 {
		if rf, ok2 := fractionsToFloat(sub); ok2 {
			return lf == rf
		}
	}
	return sup == sub
}

func fractionsExtractField(expr string, d fractionsStoredDoc) (any, bool) {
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
		name := strings.Trim(fractionsUnquoteSQL(seg), `"`)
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

func fractionsRankOf(v any) int {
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

func fractionsJSONTypeOf(v any) string {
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

func fractionsToFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	}
	return 0, false
}

func fractionsDecodeRHS(rhs string) any {
	s := strings.TrimSpace(rhs)
	isFBVal := false
	if strings.HasPrefix(s, "fb_val(") && strings.HasSuffix(s, ")") {
		isFBVal = true
		inner := s[len("fb_val(") : len(s)-1]
		if arg, _, ok := strings.Cut(inner, ","); ok {
			s = strings.TrimSpace(arg)
		}
	} else if strings.HasPrefix(s, "fb_key(") && strings.HasSuffix(s, ")") {
		inner := s[len("fb_key(") : len(s)-1]
		if arg, _, ok := strings.Cut(inner, ","); ok {
			s = strings.TrimSpace(arg)
		}
	}
	rawWant := fractionsUnquoteSQL(s)
	dec := json.NewDecoder(strings.NewReader(rawWant))
	dec.UseNumber()
	var want any
	if err := dec.Decode(&want); err != nil {
		want = rawWant
	}
	if isFBVal {
		if _, isStr := want.(string); isStr {
			return nil
		}
	}
	return want
}

func fractionsEvalSQLCmp(lhs, op, rhs string, d fractionsStoredDoc) bool {
	lhs = strings.TrimSpace(strings.TrimSuffix(lhs, ` COLLATE "C"`))
	rhs = strings.TrimSpace(strings.TrimSuffix(rhs, ` COLLATE "C"`))
	if strings.HasPrefix(lhs, "jsonb_typeof(") {
		val, ok := fractionsExtractField(lhs, d)
		if !ok {
			return false
		}
		got := fractionsJSONTypeOf(val)
		want := fractionsUnquoteSQL(rhs)
		return fractionsCmpInt(strings.Compare(got, want), op, 0)
	}
	if strings.HasPrefix(lhs, "fb_rank(") {
		val, ok := fractionsExtractField(lhs, d)
		if !ok {
			return false
		}
		r := fractionsRankOf(val)
		want, err := strconv.Atoi(strings.TrimSpace(rhs))
		if err != nil {
			return false
		}
		return fractionsCmpInt(r, op, want)
	}
	if strings.HasPrefix(lhs, "fb_str(") || strings.HasPrefix(lhs, "fb_key(") {
		val, ok := fractionsExtractField(lhs, d)
		if !ok {
			return false
		}
		sv, _ := val.(string)
		want := fractionsUnquoteSQL(rhs)
		if strings.HasPrefix(rhs, "fb_key(") {
			if ws, ok := fractionsDecodeRHS(rhs).(string); ok {
				want = ws
			} else {
				want = ""
			}
		}
		return fractionsCmpInt(strings.Compare(sv, want), op, 0)
	}
	val, ok := fractionsExtractField(lhs, d)
	if !ok {
		return false
	}
	want := fractionsDecodeRHS(rhs)
	if strings.HasPrefix(lhs, "fb_val(") {
		if _, isStr := val.(string); isStr {
			val = nil
		}
	}
	if lf, lok := fractionsToFloat(val); lok {
		if rf, rok := fractionsToFloat(want); rok {
			return fractionsCmpFloat(lf, op, rf)
		}
	}
	if ls, lok := val.(string); lok {
		if rs, rok := want.(string); rok {
			return fractionsCmpInt(strings.Compare(ls, rs), op, 0)
		}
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
			return fractionsCmpInt(li, op, ri)
		}
	}
	if op == "!=" || op == "<>" {
		return val != want
	}
	return op == "=" && val == want
}

func fractionsCmpInt(a int, op string, b int) bool {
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

func fractionsCmpFloat(a float64, op string, b float64) bool {
	if math.IsNaN(a) || math.IsNaN(b) {
		return op == "!=" || op == "<>"
	}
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

// fractionsHarness wires a real Data API (with NATS commitlog, loopback pgproto3
// store, and imported Firestore rules) for fast end-to-end HTTP tests.
type fractionsHarness struct {
	t   *testing.T
	api *API
	pg  *fractionsPG
	srv *httptest.Server
	res *firestore.Result
	eng *rules.Engine
	seq int
}

func newFractionsHarness(t *testing.T, ruleBody string) *fractionsHarness {
	t.Helper()
	_, js := testenv.NATS(t)
	l := &commitlog.Log{JS: js, Scope: scope}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	pg := newFractionsPG(t)
	st := &projection.Store{Pool: pg.pool}
	h := &fractionsHarness{
		t:  t,
		pg: pg,
		api: &API{
			Log:                l,
			Store:              st,
			Source:             "//test/fractions",
			TrustPayloadHeader: true,
			AllowUnindexed:     true,
		},
	}
	h.use(ruleBody)
	h.srv = httptest.NewServer(h.api.Handler())
	t.Cleanup(h.srv.Close)
	return h
}

func (h *fractionsHarness) use(ruleBody string) {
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
	eng.Loader = projection.RulesLoader{Store: h.api.Store, Collections: colls}
	h.res, h.eng = res, eng
	h.api.Rules, h.api.Firestore = eng, m
}

func (h *fractionsHarness) requireFullTranslation() {
	h.t.Helper()
	if r := h.res.Report; len(r.Issues) != 0 || r.Translated != r.Allows {
		h.t.Fatalf("expected full translation, got:\n%s", r.Markdown())
	}
}

func (h *fractionsHarness) nextID(prefix string) string {
	h.seq++
	return fmt.Sprintf("%s%d", prefix, h.seq)
}

func fractionsClaimsHeader(sub, customRawJSON string) string {
	if customRawJSON == "" {
		b, _ := json.Marshal(Claims{Sub: sub})
		return base64.RawURLEncoding.EncodeToString(b)
	}
	raw := fmt.Sprintf(`{"sub":%q,"claims":%s}`, sub, customRawJSON)
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func fractionsWorkloadHeader() string {
	b, _ := json.Marshal(Claims{Sub: "srv", Kind: "workload"})
	return base64.RawURLEncoding.EncodeToString(b)
}

func (h *fractionsHarness) doRaw(jwtHeader, method, urlPath, rawBody string) (int, string) {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(h.t.Context(), 15*time.Second)
	defer cancel()
	var body io.Reader
	if rawBody != "" {
		body = bytes.NewBufferString(rawBody)
	}
	req, err := http.NewRequestWithContext(ctx, method, h.srv.URL+urlPath, body)
	if err != nil {
		h.t.Fatal(err)
	}
	if jwtHeader != "" {
		req.Header.Set(PayloadHeader, jwtHeader)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	said, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(said)
}

// seedStore puts a document into the loopback projection store (for GET, get()
// lookups, and POST /v1/query) without writing through the commit log.
func (h *fractionsHarness) seedStore(docPath, rawDataJSON string, types map[string]string) {
	h.t.Helper()
	h.pg.put(docPath, rawDataJSON, types)
}

func (h *fractionsHarness) seed(docPath, rawDataJSON string, types map[string]string) {
	h.t.Helper()
	typesPart := ""
	if len(types) > 0 {
		tb, _ := json.Marshal(types)
		typesPart = fmt.Sprintf(`,"types":%s`, string(tb))
	}
	batch := fmt.Sprintf(`{"writes":[{"op":"set","path":%q,"data":%s%s}]}`, docPath, rawDataJSON, typesPart)
	st, said := h.doRaw(fractionsWorkloadHeader(), http.MethodPost, "/v1/batch", batch)
	if st != http.StatusOK {
		h.t.Fatalf("seed %s: HTTP %d %s", docPath, st, said)
	}
	h.pg.put(docPath, rawDataJSON, types)
}

func (h *fractionsHarness) batchCreate(jwtHeader, docPath, rawDataJSON string, types map[string]string) (int, string) {
	h.t.Helper()
	typesPart := ""
	if len(types) > 0 {
		tb, _ := json.Marshal(types)
		typesPart = fmt.Sprintf(`,"types":%s`, string(tb))
	}
	batch := fmt.Sprintf(`{"writes":[{"op":"create","path":%q,"data":%s%s}]}`, docPath, rawDataJSON, typesPart)
	return h.doRaw(jwtHeader, http.MethodPost, "/v1/batch", batch)
}

func (h *fractionsHarness) batchUpdate(jwtHeader, docPath, rawDataJSON string, mask []string, types map[string]string) (int, string) {
	h.t.Helper()
	mb, _ := json.Marshal(mask)
	typesPart := ""
	if len(types) > 0 {
		tb, _ := json.Marshal(types)
		typesPart = fmt.Sprintf(`,"types":%s`, string(tb))
	}
	batch := fmt.Sprintf(`{"writes":[{"op":"update","path":%q,"data":%s,"updateMask":%s%s}]}`, docPath, rawDataJSON, string(mb), typesPart)
	return h.doRaw(jwtHeader, http.MethodPost, "/v1/batch", batch)
}

// TestFractionsDemo prints what a person sees when importing and enforcing rules
// with fractions and number/int/float checks, then verifies every answer.
func TestFractionsDemo(t *testing.T) {
	ruleBody := `    match /reviews/{id} {
      allow create: if request.resource.data.rating is number && request.resource.data.rating <= 5;
      allow update: if request.resource.data.rate >= 0.5 && request.resource.data.rate is float;
      allow get: if resource.data.rating is int;
    }`
	h := newFractionsHarness(t, ruleBody)
	h.seed("reviews/int5", `{"rating":5,"rate":1.0}`, nil)
	h.seed("reviews/dbl5", `{"rating":5,"rate":1.0}`, map[string]string{"rating": "double", "rate": "double"})

	stC4, _ := h.doRaw("", http.MethodPost, "/v1/documents/reviews/c1", `{"rating":4}`)
	stC45, _ := h.doRaw("", http.MethodPost, "/v1/documents/reviews/c2", `{"rating":4.5}`)
	stC55, _ := h.doRaw("", http.MethodPost, "/v1/documents/reviews/c3", `{"rating":5.5}`)
	stCStr, _ := h.doRaw("", http.MethodPost, "/v1/documents/reviews/c4", `{"rating":"4"}`)

	stU05, _ := h.batchUpdate("", "reviews/int5", `{"rate":0.5}`, []string{"rate"}, nil)
	stU04, _ := h.batchUpdate("", "reviews/int5", `{"rate":0.4}`, []string{"rate"}, nil)
	stU5Dbl, _ := h.batchUpdate("", "reviews/int5", `{"rate":5}`, []string{"rate"}, map[string]string{"rate": "double"})
	stU5Int, _ := h.batchUpdate("", "reviews/int5", `{"rate":5}`, []string{"rate"}, nil)

	stGetInt5, _ := h.doRaw("", http.MethodGet, "/v1/documents/reviews/int5", "")
	stGetDbl5, _ := h.doRaw("", http.MethodGet, "/v1/documents/reviews/dbl5", "")

	r := h.res.Report
	t.Logf("import: %d/%d translated, %d issues", r.Translated, r.Allows, len(r.Issues))
	t.Logf("create rating=4     (is number && <= 5) -> HTTP %d", stC4)
	t.Logf("create rating=4.5   (is number && <= 5) -> HTTP %d", stC45)
	t.Logf("create rating=5.5   (is number && <= 5) -> HTTP %d", stC55)
	t.Logf("create rating=\"4\"   (is number && <= 5) -> HTTP %d", stCStr)
	t.Logf("update rate=0.5     (>= 0.5 && is float) -> HTTP %d", stU05)
	t.Logf("update rate=0.4     (>= 0.5 && is float) -> HTTP %d", stU04)
	t.Logf("update rate=5.0 dbl (>= 0.5 && is float) -> HTTP %d", stU5Dbl)
	t.Logf("update rate=5 int   (>= 0.5 && is float) -> HTTP %d", stU5Int)
	t.Logf("get rating=5 int    (is int)             -> HTTP %d", stGetInt5)
	t.Logf("get rating=5.0 dbl  (is int)             -> HTTP %d", stGetDbl5)

	h.requireFullTranslation()
	checks := []struct {
		name string
		got  int
		want int
	}{
		{"create rating=4", stC4, http.StatusCreated},
		{"create rating=4.5", stC45, http.StatusCreated},
		{"create rating=5.5", stC55, http.StatusForbidden},
		{"create rating=string", stCStr, http.StatusForbidden},
		{"update rate=0.5", stU05, http.StatusOK},
		{"update rate=0.4", stU04, http.StatusForbidden},
		{"update rate=5.0 double", stU5Dbl, http.StatusOK},
		{"update rate=5 int", stU5Int, http.StatusForbidden},
		{"get rating=5 int", stGetInt5, http.StatusOK},
		{"get rating=5.0 double", stGetDbl5, http.StatusForbidden},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s: HTTP %d, want %d", c.name, c.got, c.want)
		}
	}
}

// TestFractionsTypeChecks checks is number, is int, and is float across new,
// stored, get()-read documents, nested fields, and claims, including 5.0 saved as double.
func TestFractionsTypeChecks(t *testing.T) {
	sfx := rand.IntN(9000) + 1000
	collNum := fmt.Sprintf("tnum%d", sfx)
	collInt := fmt.Sprintf("tint%d", sfx)
	collFlt := fmt.Sprintf("tflt%d", sfx)
	collRef := fmt.Sprintf("tref%d", sfx)
	fld := fmt.Sprintf("val_Num%d", sfx)

	ruleBody := fmt.Sprintf(`    match /%s/{id} {
      allow create: if request.resource.data.%s is number;
      allow get: if (resource.data.mode == 'doc' && resource.data.%s is number) || (resource.data.mode == 'ref' && request.auth.token.%s is number && get(/databases/$(database)/documents/%s/$(id)).data.%s is number);
      allow update: if request.resource.data.meta.%s is number && resource.data.%s is number;
    }
    match /%s/{id} {
      allow create: if request.resource.data.%s is int;
      allow get: if (resource.data.mode == 'doc' && resource.data.%s is int) || (resource.data.mode == 'ref' && request.auth.token.%s is int && get(/databases/$(database)/documents/%s/$(id)).data.%s is int);
      allow update: if request.resource.data.meta.%s is int && resource.data.%s is int;
    }
    match /%s/{id} {
      allow create: if request.resource.data.%s is float;
      allow get: if (resource.data.mode == 'doc' && resource.data.%s is float) || (resource.data.mode == 'ref' && request.auth.token.%s is float && get(/databases/$(database)/documents/%s/$(id)).data.%s is float);
      allow update: if request.resource.data.meta.%s is float && resource.data.%s is float;
    }
    match /%s/{id} {
      allow get: if true;
    }`,
		collNum, fld, fld, fld, collRef, fld, fld, fld,
		collInt, fld, fld, fld, collRef, fld, fld, fld,
		collFlt, fld, fld, fld, collRef, fld, fld, fld,
		collRef)

	h := newFractionsHarness(t, ruleBody)
	h.requireFullTranslation()

	type valCase struct {
		name      string
		rawVal    string
		isDouble  bool
		wantNum   bool
		wantInt   bool
		wantFloat bool
	}
	cases := []valCase{
		{"int_5", `5`, false, true, true, false},
		{"int_neg3", `-3`, false, true, true, false},
		{"int_0", `0`, false, true, true, false},
		{"double_5_0", `5`, true, true, false, true},
		{"double_0_0", `0`, true, true, false, true},
		{"frac_4_5", `4.5`, false, true, false, true},
		{"frac_neg0_25", `-0.25`, false, true, false, true},
		{"frac_marked_double", `4.5`, true, true, false, true},
		{"str_5", `"5"`, false, false, false, false},
		{"str_4_5", `"4.5"`, false, false, false, false},
		{"bool_true", `true`, false, false, false, false},
		{"null", `null`, false, false, false, false},
		{"list", `[4.5]`, false, false, false, false},
		{"map", `{"a":1}`, false, false, false, false},
	}

	colls := []struct {
		kind string
		coll string
		want func(valCase) bool
	}{
		{"number", collNum, func(c valCase) bool { return c.wantNum }},
		{"int", collInt, func(c valCase) bool { return c.wantInt }},
		{"float", collFlt, func(c valCase) bool { return c.wantFloat }},
	}

	for _, c := range cases {
		var typesMap map[string]string
		if c.isDouble {
			typesMap = map[string]string{fld: "double"}
		}
		rawDoc := fmt.Sprintf(`{%q:%s}`, fld, c.rawVal)
		rawGetDoc := fmt.Sprintf(`{"mode":"doc",%q:%s}`, fld, c.rawVal)

		for _, cl := range colls {
			want := cl.want(c)
			// 1. New document (create via /v1/batch so types map travels).
			st, said := h.batchCreate("", cl.coll+"/"+h.nextID("c"), rawDoc, typesMap)
			if got := st == http.StatusOK; got != want {
				t.Errorf("create %s is %s (%s): allow=%v (HTTP %d %s), want %v", c.name, cl.kind, rawDoc, got, st, said, want)
			}

			// 2. Stored document (GET via projection.Store with types).
			gid := h.nextID("g")
			h.seedStore(cl.coll+"/"+gid, rawGetDoc, typesMap)
			st, said = h.doRaw("", http.MethodGet, "/v1/documents/"+cl.coll+"/"+gid, "")
			if got := st == http.StatusOK; got != want {
				t.Errorf("get %s is %s: allow=%v (HTTP %d %s), want %v", c.name, cl.kind, got, st, said, want)
			}

			// 3. Nested field on update (representative int, double 5.0, fraction 4.5).
			if c.name == "int_5" || c.name == "double_5_0" || c.name == "frac_4_5" {
				uid := h.nextID("u")
				h.seed(cl.coll+"/"+uid, rawDoc, typesMap)
				var nestedTypes map[string]string
				if c.isDouble {
					nestedTypes = map[string]string{"meta." + fld: "double"}
				}
				updBody := fmt.Sprintf(`{"meta":{%q:%s}}`, fld, c.rawVal)
				st, said = h.batchUpdate("", cl.coll+"/"+uid, updBody, []string{"meta"}, nestedTypes)
				if got := st == http.StatusOK; got != want {
					t.Errorf("update nested %s is %s: allow=%v (HTTP %d %s), want %v", c.name, cl.kind, got, st, said, want)
				}
			}
		}

		// 4. get()-read document (via GET with mode=ref and matching claim).
		refID := h.nextID("r")
		h.seedStore(collRef+"/"+refID, rawDoc, typesMap)
		for _, cl := range colls {
			want := cl.want(c)
			h.seedStore(cl.coll+"/"+refID, `{"mode":"ref"}`, nil)
			goodClaim := `5`
			if cl.kind == "float" {
				goodClaim = `4.5`
			}
			hdr := fractionsClaimsHeader("alice", fmt.Sprintf(`{%q:%s}`, fld, goodClaim))
			st, said := h.doRaw(hdr, http.MethodGet, "/v1/documents/"+cl.coll+"/"+refID, "")
			if got := st == http.StatusOK; got != want {
				t.Errorf("get() doc %s is %s: allow=%v (HTTP %d %s), want %v", c.name, cl.kind, got, st, said, want)
			}
		}
	}

	// 5. Missing field fails closed for all three type checks.
	for _, cl := range colls {
		st, _ := h.batchCreate("", cl.coll+"/"+h.nextID("m"), `{}`, nil)
		if st == http.StatusOK {
			t.Errorf("missing field allowed for is %s", cl.kind)
		}
	}

	// 6. Claims themselves: 5 is number & int (not float); 4.5 is number & float (not int); "5" is none.
	for _, cl := range colls {
		refID := h.nextID("rc")
		var refTypes map[string]string
		refVal := `5`
		if cl.kind == "float" {
			refTypes = map[string]string{fld: "double"}
		}
		h.seedStore(collRef+"/"+refID, fmt.Sprintf(`{%q:%s}`, fld, refVal), refTypes)
		h.seedStore(cl.coll+"/"+refID, `{"mode":"ref"}`, nil)
		for _, cc := range []struct {
			raw  string
			want bool
		}{
			{`5`, cl.kind != "float"},
			{`-3`, cl.kind != "float"},
			{`4.5`, cl.kind != "int"},
			{`-0.25`, cl.kind != "int"},
			{`"5"`, false},
		} {
			hdr := fractionsClaimsHeader("bob", fmt.Sprintf(`{%q:%s}`, fld, cc.raw))
			st, said := h.doRaw(hdr, http.MethodGet, "/v1/documents/"+cl.coll+"/"+refID, "")
			got := st == http.StatusOK
			if got != cc.want {
				t.Errorf("claim %s is %s: allow=%v (HTTP %d %s), want %v", cc.raw, cl.kind, got, st, said, cc.want)
			}
		}
	}
}

// TestFractionsComparisons verifies all six comparison operators (==, !=, <, <=, >, >=)
// with 4.5, 5, 5.0, and 5.5 on both sides across new, stored, get(), and claim values.
func TestFractionsComparisons(t *testing.T) {
	sfx := rand.IntN(9000) + 1000
	ops := []struct {
		name string
		op   string
		eval func(a, b float64) bool
	}{
		{"eq", "==", func(a, b float64) bool { return a == b }},
		{"ne", "!=", func(a, b float64) bool { return a != b }},
		{"lt", "<", func(a, b float64) bool { return a < b }},
		{"le", "<=", func(a, b float64) bool { return a <= b }},
		{"gt", ">", func(a, b float64) bool { return a > b }},
		{"ge", ">=", func(a, b float64) bool { return a >= b }},
	}
	lits := []struct {
		name string
		src  string
		val  float64
	}{
		{"4_5", "4.5", 4.5},
		{"5", "5", 5.0},
		{"5_0", "5.0", 5.0},
		{"5_5", "5.5", 5.5},
	}

	// Build rules covering field op lit AND lit op field for all 6 ops and all 4 literals,
	// plus cross-source rules (new op stored, new op get(), stored op claim, get() op claim).
	var b strings.Builder
	for _, op := range ops {
		for _, lit := range lits {
			fmt.Fprintf(&b, "    match /lit_%s_%s_%d/{id} {\n", op.name, lit.name, sfx)
			fmt.Fprintf(&b, "      allow create: if request.resource.data.x %s %s;\n", op.op, lit.src)
			fmt.Fprintf(&b, "      allow get: if (resource.data.mode == 'lr' && resource.data.x %s %s) || (resource.data.mode == 'rl' && %s %s resource.data.x) || (resource.data.mode == 'claim' && %s %s request.auth.token.x);\n", op.op, lit.src, lit.src, op.op, lit.src, op.op)
			b.WriteString("    }\n")
		}
		fmt.Fprintf(&b, "    match /xsrc_%s_%d/{id} {\n", op.name, sfx)
		fmt.Fprintf(&b, "      allow create: if request.resource.data.x %s get(/databases/$(database)/documents/ref_%d/$(id)).data.x;\n", op.op, sfx)
		fmt.Fprintf(&b, "      allow update: if request.resource.data.x %s resource.data.x;\n", op.op)
		fmt.Fprintf(&b, "      allow get: if (resource.data.mode == 'sc' && resource.data.x %s request.auth.token.x) || (resource.data.mode == 'gc' && get(/databases/$(database)/documents/ref_%d/$(id)).data.x %s request.auth.token.x);\n", op.op, sfx, op.op)
		b.WriteString("    }\n")
	}
	fmt.Fprintf(&b, "    match /ref_%d/{id} { allow get: if true; }\n", sfx)
	// Negative fractions & >4 decimal places precision.
	fmt.Fprintf(&b, "    match /neg_%d/{id} {\n", sfx)
	fmt.Fprintf(&b, "      allow create: if request.resource.data.x >= -5.0 && request.resource.data.x < -4.5;\n")
	fmt.Fprintf(&b, "      allow update: if request.resource.data.x > 0.00001 && request.resource.data.x <= 0.00002;\n")
	fmt.Fprintf(&b, "      allow get: if request.auth.token.x >= -5.5 && request.auth.token.x < -4.5;\n")
	b.WriteString("    }\n")

	h := newFractionsHarness(t, b.String())
	h.requireFullTranslation()

	inputs := []struct {
		name     string
		raw      string
		isDouble bool
		val      float64
	}{
		{"4.5", `4.5`, false, 4.5},
		{"5", `5`, false, 5.0},
		{"5.0", `5`, true, 5.0},
		{"5.5", `5.5`, false, 5.5},
	}

	// 1. All 6 ops x 4 literals x 4 inputs on BOTH sides (field op lit & lit op field) + claims + new doc create.
	for _, op := range ops {
		for _, lit := range lits {
			coll := fmt.Sprintf("lit_%s_%s_%d", op.name, lit.name, sfx)
			claimDoc := h.nextID("cd")
			h.seedStore(coll+"/"+claimDoc, `{"mode":"claim"}`, nil)
			for _, in := range inputs {
				var tm map[string]string
				if in.isDouble {
					tm = map[string]string{"x": "double"}
				}
				wantLR := op.eval(in.val, lit.val)
				wantRL := op.eval(lit.val, in.val)

				// stored op lit (GET)
				gidLR := h.nextID("gl")
				h.seedStore(coll+"/"+gidLR, fmt.Sprintf(`{"mode":"lr","x":%s}`, in.raw), tm)
				st, said := h.doRaw("", http.MethodGet, "/v1/documents/"+coll+"/"+gidLR, "")
				if got := st == http.StatusOK; got != wantLR {
					t.Errorf("get %s %s %s: allow=%v (HTTP %d %s), want %v", in.name, op.op, lit.src, got, st, said, wantLR)
				}
				// lit op stored (GET)
				gidRL := h.nextID("gr")
				h.seedStore(coll+"/"+gidRL, fmt.Sprintf(`{"mode":"rl","x":%s}`, in.raw), tm)
				st, said = h.doRaw("", http.MethodGet, "/v1/documents/"+coll+"/"+gidRL, "")
				if got := st == http.StatusOK; got != wantRL {
					t.Errorf("get %s %s %s: allow=%v (HTTP %d %s), want %v", lit.src, op.op, in.name, got, st, said, wantRL)
				}
				// lit op claim (GET)
				if !in.isDouble {
					hdr := fractionsClaimsHeader("u1", fmt.Sprintf(`{"x":%s}`, in.raw))
					st, said = h.doRaw(hdr, http.MethodGet, "/v1/documents/"+coll+"/"+claimDoc, "")
					if got := st == http.StatusOK; got != wantRL {
						t.Errorf("get %s %s claim(%s): allow=%v (HTTP %d %s), want %v", lit.src, op.op, in.name, got, st, said, wantRL)
					}
				}
				// new doc create: test full matrix on literal 5 and 5.0 (fast, covers both int & float literals).
				if lit.name == "5" || lit.name == "5_0" {
					st, said = h.batchCreate("", coll+"/"+h.nextID("c"), fmt.Sprintf(`{"x":%s}`, in.raw), tm)
					if got := st == http.StatusOK; got != wantLR {
						t.Errorf("create %s %s %s: allow=%v (HTTP %d %s), want %v", in.name, op.op, lit.src, got, st, said, wantLR)
					}
				}
			}
			// Non-number and missing fail closed. Only != of a value of another kind isn't
			// asked: Firestore says yes to "5" != 5, and an import may refuse it or do the same.
			bads := []string{`{"mode":"lr"}`}
			if op.op != "!=" {
				bads = append(bads, `{"mode":"lr","x":"5"}`, `{"mode":"lr","x":true}`)
			}
			for _, bad := range bads {
				bid := h.nextID("b")
				h.seedStore(coll+"/"+bid, bad, nil)
				if st, _ := h.doRaw("", http.MethodGet, "/v1/documents/"+coll+"/"+bid, ""); st == http.StatusOK {
					t.Errorf("get %s %s %s unexpectedly allowed", bad, op.op, lit.src)
				}
			}
		}
	}

	// 2. Cross-source comparisons across all 6 ops: (4.5, 5), (5, 5.0), (5.0, 5), (5.5, 5), (5, 4.5).
	pairs := [][2]int{{0, 1}, {1, 2}, {2, 1}, {3, 1}, {1, 0}}
	for _, op := range ops {
		coll := fmt.Sprintf("xsrc_%s_%d", op.name, sfx)
		for _, pr := range pairs {
			a, bv := inputs[pr[0]], inputs[pr[1]]
			want := op.eval(a.val, bv.val)
			var tmA, tmB map[string]string
			if a.isDouble {
				tmA = map[string]string{"x": "double"}
			}
			if bv.isDouble {
				tmB = map[string]string{"x": "double"}
			}
			docA := fmt.Sprintf(`{"x":%s}`, a.raw)
			docB := fmt.Sprintf(`{"x":%s}`, bv.raw)

			// new op get()
			id := h.nextID("ng")
			h.seedStore(fmt.Sprintf("ref_%d/%s", sfx, id), docB, tmB)
			st, said := h.batchCreate("", coll+"/"+id, docA, tmA)
			if got := st == http.StatusOK; got != want {
				t.Errorf("new(%s) %s get(%s): allow=%v (HTTP %d %s), want %v", a.name, op.op, bv.name, got, st, said, want)
			}
			// new op stored
			uid := h.nextID("ns")
			h.seed(coll+"/"+uid, docB, tmB)
			st, said = h.batchUpdate("", coll+"/"+uid, docA, []string{"x"}, tmA)
			if got := st == http.StatusOK; got != want {
				t.Errorf("new(%s) %s stored(%s): allow=%v (HTTP %d %s), want %v", a.name, op.op, bv.name, got, st, said, want)
			}
			// stored op claim & get() op claim
			if !bv.isDouble {
				gid := h.nextID("sc")
				h.seedStore(coll+"/"+gid, fmt.Sprintf(`{"mode":"sc","x":%s}`, a.raw), tmA)
				hdr := fractionsClaimsHeader("u2", fmt.Sprintf(`{"x":%s}`, bv.raw))
				st, said = h.doRaw(hdr, http.MethodGet, "/v1/documents/"+coll+"/"+gid, "")
				if got := st == http.StatusOK; got != want {
					t.Errorf("stored(%s) %s claim(%s): allow=%v (HTTP %d %s), want %v", a.name, op.op, bv.name, got, st, said, want)
				}
				did := h.nextID("gc")
				h.seedStore(fmt.Sprintf("ref_%d/%s", sfx, did), docA, tmA)
				h.seedStore(coll+"/"+did, `{"mode":"gc"}`, nil)
				st, said = h.doRaw(hdr, http.MethodGet, "/v1/documents/"+coll+"/"+did, "")
				if got := st == http.StatusOK; got != want {
					t.Errorf("get(%s) %s claim(%s): allow=%v (HTTP %d %s), want %v", a.name, op.op, bv.name, got, st, said, want)
				}
			}
		}
	}

	// 3. Negative fractions and >4 decimal places precision.
	negColl := fmt.Sprintf("neg_%d", sfx)
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{`-5.5`, false},
		{`-5`, true},
		{`-4.75`, true},
		{`-4.5`, false},
	} {
		st, said := h.doRaw("", http.MethodPost, "/v1/documents/"+negColl+"/"+h.nextID("n"), fmt.Sprintf(`{"x":%s}`, tc.raw))
		if got := st == http.StatusCreated; got != tc.want {
			t.Errorf("neg %s in [-5.0, -4.5): allow=%v (HTTP %d %s), want %v", tc.raw, got, st, said, tc.want)
		}
	}
	pid := h.nextID("p")
	h.seed(negColl+"/"+pid, `{"x":0}`, nil)
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{`0.00001`, false},
		{`0.000015`, true},
		{`0.00002`, true},
		{`0.000021`, false},
	} {
		st, said := h.batchUpdate("", negColl+"/"+pid, fmt.Sprintf(`{"x":%s}`, tc.raw), []string{"x"}, nil)
		if got := st == http.StatusOK; got != tc.want {
			t.Errorf("precision %s in (0.00001, 0.00002]: allow=%v (HTTP %d %s), want %v", tc.raw, got, st, said, tc.want)
		}
	}
	ncid := h.nextID("nc")
	h.seedStore(negColl+"/"+ncid, `{"x":0}`, nil)
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{`-5.6`, false},
		{`-5.5`, true},
		{`-5`, true},
		{`-4.75`, true},
		{`-4.5`, false},
	} {
		hdr := fractionsClaimsHeader("uneg", fmt.Sprintf(`{"x":%s}`, tc.raw))
		st, said := h.doRaw(hdr, http.MethodGet, "/v1/documents/"+negColl+"/"+ncid, "")
		if got := st == http.StatusOK; got != tc.want {
			t.Errorf("neg claim %s in [-5.5, -4.5): allow=%v (HTTP %d %s), want %v", tc.raw, got, st, said, tc.want)
		}
	}
}

// TestFractionsLargeIntegers verifies exact comparisons and type checks for whole
// numbers past 2^53 (where float64 rounds distinct integers together).
func TestFractionsLargeIntegers(t *testing.T) {
	sfx := rand.IntN(9000) + 1000
	// Pick a random odd offset past 2^53 so values vary per run.
	base := int64(9007199254740992) + int64(rand.IntN(500))*4 // exact even multiple past 2^53
	plus1 := base + 1                                         // rounds to base in float64!
	plus3 := base + 3

	negBase := -base
	negMinus1 := negBase - 1
	ruleBody := fmt.Sprintf(`    match /big_%d/{id} {
      allow create: if request.resource.data.n is int && request.resource.data.n > %d && request.resource.data.n <= %d;
      allow update: if request.resource.data.n == resource.data.n && request.resource.data.n != %d;
      allow get: if resource.data.n == %d && get(/databases/$(database)/documents/bigref_%d/$(id)).data.n > resource.data.n;
      allow delete: if request.auth.token.n == %d && request.auth.token.n > %d;
    }
    match /negbig_%d/{id} {
      allow create: if request.resource.data.n is int && request.resource.data.n < %d && request.resource.data.n >= %d;
    }
    match /bigref_%d/{id} {
      allow get: if true;
    }`, sfx, base, plus3, base, plus1, sfx, plus1, base, sfx, negBase, negMinus1, sfx)

	h := newFractionsHarness(t, ruleBody)
	h.requireFullTranslation()

	coll := fmt.Sprintf("big_%d", sfx)
	refColl := fmt.Sprintf("bigref_%d", sfx)

	// Create: base (== base) must be refused, base+1 allowed, base+3 allowed, base+4 refused,
	// and base saved as double must fail `is int`.
	for _, tc := range []struct {
		name     string
		val      int64
		isDouble bool
		want     bool
	}{
		{"eq_base_refused", base, false, false},
		{"base_plus_1_allowed", plus1, false, true},
		{"base_plus_3_allowed", plus3, false, true},
		{"base_plus_4_refused", base + 4, false, false},
		{"base_plus_1_as_double_not_int", plus1, true, false},
	} {
		var tm map[string]string
		if tc.isDouble {
			tm = map[string]string{"n": "double"}
		}
		st, said := h.batchCreate("", coll+"/"+h.nextID("b"), fmt.Sprintf(`{"n":%d}`, tc.val), tm)
		if got := st == http.StatusOK; got != tc.want {
			t.Errorf("create %s (%d): allow=%v (HTTP %d %s), want %v", tc.name, tc.val, got, st, said, tc.want)
		}
	}

	// Update: stored base+1 compared with new base (must be != -> denied) vs new base+1 (allowed).
	uid := h.nextID("u")
	h.seed(coll+"/"+uid, fmt.Sprintf(`{"n":%d}`, plus1), nil)
	if st, said := h.doRaw("", http.MethodPatch, "/v1/documents/"+coll+"/"+uid+"?updateMask=n", fmt.Sprintf(`{"n":%d}`, base)); st == http.StatusOK {
		t.Errorf("update stored(%d) == new(%d) wrongly allowed: %s", plus1, base, said)
	}
	if st, said := h.doRaw("", http.MethodPatch, "/v1/documents/"+coll+"/"+uid+"?updateMask=n", fmt.Sprintf(`{"n":%d}`, plus1)); st != http.StatusOK {
		t.Errorf("update stored(%d) == new(%d) wrongly denied: HTTP %d %s", plus1, plus1, st, said)
	}

	// Get: stored base+1 compared with get() doc having base (not greater -> denied) vs base+3 (greater -> allowed).
	gidBad := h.nextID("gb")
	h.seed(coll+"/"+gidBad, fmt.Sprintf(`{"n":%d}`, plus1), nil)
	h.seed(refColl+"/"+gidBad, fmt.Sprintf(`{"n":%d}`, base), map[string]string{"n": "double"})
	if st, said := h.doRaw("", http.MethodGet, "/v1/documents/"+coll+"/"+gidBad, ""); st == http.StatusOK {
		t.Errorf("get ref(%d double) > stored(%d) wrongly allowed: %s", base, plus1, said)
	}
	gidOk := h.nextID("go")
	h.seed(coll+"/"+gidOk, fmt.Sprintf(`{"n":%d}`, plus1), nil)
	h.seed(refColl+"/"+gidOk, fmt.Sprintf(`{"n":%d}`, plus3), nil)
	if st, said := h.doRaw("", http.MethodGet, "/v1/documents/"+coll+"/"+gidOk, ""); st != http.StatusOK {
		t.Errorf("get ref(%d) > stored(%d) wrongly denied: HTTP %d %s", plus3, plus1, st, said)
	}

	// Delete: claim base (refused) vs claim base+1 (allowed).
	did := h.nextID("d")
	h.seed(coll+"/"+did, fmt.Sprintf(`{"n":%d}`, plus1), nil)
	hdrBase := fractionsClaimsHeader("u1", fmt.Sprintf(`{"n":%d}`, base))
	if st, said := h.doRaw(hdrBase, http.MethodDelete, "/v1/documents/"+coll+"/"+did, ""); st == http.StatusOK {
		t.Errorf("delete claim(%d) == %d wrongly allowed: %s", base, plus1, said)
	}
	hdrPlus1 := fractionsClaimsHeader("u1", fmt.Sprintf(`{"n":%d}`, plus1))
	if st, said := h.doRaw(hdrPlus1, http.MethodDelete, "/v1/documents/"+coll+"/"+did, ""); st != http.StatusOK {
		t.Errorf("delete claim(%d) == %d wrongly denied: HTTP %d %s", plus1, plus1, st, said)
	}

	// Negative whole numbers past -2^53: negBase-1 < negBase (allowed), negBase < negBase (denied), negBase-2 < negMinus1 (denied).
	negBigColl := fmt.Sprintf("negbig_%d", sfx)
	for _, tc := range []struct {
		val  int64
		want bool
	}{
		{negBase, false},
		{negMinus1, true},
		{negMinus1 - 1, false},
	} {
		st, said := h.batchCreate("", negBigColl+"/"+h.nextID("nb"), fmt.Sprintf(`{"n":%d}`, tc.val), nil)
		if got := st == http.StatusOK; got != tc.want {
			t.Errorf("negbig create %d in [%d, %d): allow=%v (HTTP %d %s), want %v", tc.val, negMinus1, negBase, got, st, said, tc.want)
		}
	}
}

// TestFractionsCalculations verifies that a rule calculating with a value that
// can have a fraction either gives Firestore's exact answer or is not counted as
// translated and is reported with its line.
func TestFractionsCalculations(t *testing.T) {
	cases := []struct {
		name     string
		cond     string
		allowDoc string
		denyDoc  string
	}{
		{"mul_int", "request.resource.data.price * 2 <= 9", `{"price":4.5}`, `{"price":4.6}`},
		{"add_fields", "request.resource.data.a + request.resource.data.b <= 5", `{"a":2.5,"b":2.5}`, `{"a":2.5,"b":2.6}`},
		{"mul_frac", "request.resource.data.price * 1.5 <= 9", `{"price":6}`, `{"price":6.1}`},
		{"sub_frac", "request.resource.data.total - request.resource.data.discount >= 0.5", `{"total":2,"discount":1.5}`, `{"total":1.9,"discount":1.5}`},
		{"div_frac", "request.resource.data.price / 2.0 <= 2.25", `{"price":4.5}`, `{"price":4.6}`},
	}

	h := newFractionsHarness(t, `    match /init/{id} { allow get: if true; }`)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Line 4 is match, line 5 is allow.
			const allowLine = 5
			coll := "calc_" + tc.name
			h.use(fmt.Sprintf("    match /%s/{id} {\n      allow create: if %s;\n    }", coll, tc.cond))
			r := h.res.Report
			if r.Translated == 1 && len(r.Issues) == 0 {
				if st, said := h.doRaw("", http.MethodPost, "/v1/documents/"+coll+"/"+h.nextID("ok"), tc.allowDoc); st != http.StatusCreated {
					t.Errorf("%s translated cleanly, but refused %s: HTTP %d %s", tc.cond, tc.allowDoc, st, said)
				}
				if st, said := h.doRaw("", http.MethodPost, "/v1/documents/"+coll+"/"+h.nextID("no"), tc.denyDoc); st != http.StatusForbidden {
					t.Errorf("%s translated cleanly, but allowed %s: HTTP %d %s", tc.cond, tc.denyDoc, st, said)
				}
				return
			}
			if r.Translated != 0 {
				t.Errorf("%s: translated=%d with issues %+v, want 0", tc.cond, r.Translated, r.Issues)
			}
			hasLine := false
			for _, is := range r.Issues {
				if is.Line == allowLine {
					hasLine = true
				}
			}
			if !hasLine {
				t.Errorf("%s: expected report issue on line %d, got %+v", tc.cond, allowLine, r.Issues)
			}
			// An untranslated allow must fail closed (never allow writes).
			if st, said := h.doRaw("", http.MethodPost, "/v1/documents/"+coll+"/"+h.nextID("u"), tc.allowDoc); st != http.StatusForbidden {
				t.Errorf("%s untranslated, expected HTTP 403, got %d %s", tc.cond, st, said)
			}
		})
	}
}

// TestFractionsListQuery checks that a list query whose rule compares a stored
// fraction either returns only the documents Firestore allows (never leaking
// disallowed docs and never silently dropping allowed fractions) or is refused.
func TestFractionsListQuery(t *testing.T) {
	sfx := rand.IntN(9000) + 1000
	coll := fmt.Sprintf("qitems%d", sfx)
	plainColl := fmt.Sprintf("qplain%d", sfx)

	h := newFractionsHarness(t, fmt.Sprintf(`    match /%s/{id} { allow list: if resource.data.rating <= 5; }
    match /%s/{id} { allow list: if resource.data.owner == request.auth.uid; }`, coll, plainColl))

	// Seed a mix of ints, fractions, 5.0 saved as double, and non-numbers.
	h.seedStore(coll+"/d_4", `{"rating":4}`, nil)
	h.seedStore(coll+"/d_4_5", `{"rating":4.5}`, nil)
	h.seedStore(coll+"/d_5", `{"rating":5}`, nil)
	h.seedStore(coll+"/d_5_dbl", `{"rating":5}`, map[string]string{"rating": "double"})
	h.seedStore(coll+"/d_5_5", `{"rating":5.5}`, nil)
	h.seedStore(coll+"/d_str", `{"rating":"3"}`, nil)
	h.seedStore(coll+"/d_missing", `{"other":1}`, nil)

	h.seedStore(plainColl+"/p1", `{"owner":"alice"}`, nil)
	h.seedStore(plainColl+"/p2", `{"owner":"bob"}`, nil)

	queryPaths := func(jwtHeader, targetColl string) (int, []string, string) {
		t.Helper()
		st, said := h.doRaw(jwtHeader, http.MethodPost, "/v1/query", fmt.Sprintf(`{"collection":%q,"limit":50}`, targetColl))
		if st != http.StatusOK {
			return st, nil, said
		}
		var out struct {
			Documents []struct {
				Path string `json:"path"`
			} `json:"documents"`
		}
		if err := json.Unmarshal([]byte(said), &out); err != nil {
			t.Fatalf("decode query response: %v (%s)", err, said)
		}
		paths := make([]string, len(out.Documents))
		for i, d := range out.Documents {
			paths[i] = d.Path
		}
		slices.Sort(paths)
		return st, paths, said
	}

	listCases := []struct {
		name string
		cond string
		want []string
	}{
		{"le_5", "resource.data.rating <= 5", []string{coll + "/d_4", coll + "/d_4_5", coll + "/d_5", coll + "/d_5_dbl"}},
		{"ge_4_5", "resource.data.rating >= 4.5", []string{coll + "/d_4_5", coll + "/d_5", coll + "/d_5_5", coll + "/d_5_dbl"}},
		{"ne_5", "resource.data.rating != 5", []string{coll + "/d_4", coll + "/d_4_5", coll + "/d_5_5"}},
		{"eq_4_5", "resource.data.rating == 4.5", []string{coll + "/d_4_5"}},
		{"float_le_5", "resource.data.rating is float && resource.data.rating <= 5", []string{coll + "/d_4_5", coll + "/d_5_dbl"}},
	}

	for _, tc := range listCases {
		t.Run(tc.name, func(t *testing.T) {
			h.use(fmt.Sprintf(`    match /%s/{id} { allow list: if %s; }
    match /%s/{id} { allow list: if resource.data.owner == request.auth.uid; }`, coll, tc.cond, plainColl))
			h.requireFullTranslation()

			st, got, said := queryPaths("", coll)
			switch st {
			case http.StatusForbidden:
				// Refusing a list query over a numeric rule is explicitly permitted.
			case http.StatusOK:
				slices.Sort(tc.want)
				if !slices.Equal(got, tc.want) {
					t.Errorf("%s: query returned %v, want %v (or HTTP 403)", tc.cond, got, tc.want)
				}
			default:
				t.Errorf("%s: unexpected HTTP %d %s", tc.cond, st, said)
			}

			// Unrelated non-fraction list queries must still work normally.
			stP, gotP, saidP := queryPaths(fractionsClaimsHeader("alice", ""), plainColl)
			if stP != http.StatusOK || !slices.Equal(gotP, []string{plainColl + "/p1"}) {
				t.Errorf("plain list query under %s: HTTP %d got %v (%s), want [%s/p1]", tc.cond, stP, gotP, saidP, plainColl)
			}
		})
	}
}

// TestFractionsUnchangedBehavior confirms that existing imported rule features
// (strings, size, booleans, timestamps, keys, update masks, integer literal math,
// and non-fraction list queries) continue to translate and enforce as before.
func TestFractionsUnchangedBehavior(t *testing.T) {
	ruleBody := `    match /articles/{id} {
      allow create: if request.auth != null
        && request.resource.data.title is string
        && request.resource.data.title.size() <= 8
        && request.resource.data.published is bool
        && request.resource.data.keys().hasOnly(['title', 'published', 'tag', 'code'])
        && request.resource.data.code == 3 + 4;
      allow update: if request.resource.data.diff(resource.data).affectedKeys().hasOnly(['published'])
        && request.resource.data.published == true;
      allow get: if resource.data.published == true && request.time < timestamp.date(2099, 1, 1);
      allow list: if request.query.limit <= 10 && resource.data.published == true;
    }`
	h := newFractionsHarness(t, ruleBody)
	h.requireFullTranslation()

	alice := fractionsClaimsHeader("alice", "")
	// Create valid article (with integer literal arithmetic 3 + 4 == 7).
	if st, said := h.doRaw(alice, http.MethodPost, "/v1/documents/articles/a1", `{"title":"hello","published":false,"tag":"go","code":7}`); st != http.StatusCreated {
		t.Fatalf("create valid article: HTTP %d %s", st, said)
	}
	// Wrong code (8 != 3 + 4) refused.
	if st, _ := h.doRaw(alice, http.MethodPost, "/v1/documents/articles/a2", `{"title":"hello","published":false,"tag":"go","code":8}`); st != http.StatusForbidden {
		t.Errorf("wrong code 8: HTTP %d, want 403", st)
	}
	// Title too long (> 8) refused.
	if st, _ := h.doRaw(alice, http.MethodPost, "/v1/documents/articles/a3", `{"title":"too-long-title","published":false,"tag":"go","code":7}`); st != http.StatusForbidden {
		t.Errorf("long title: HTTP %d, want 403", st)
	}
	// Guest refused.
	if st, _ := h.doRaw("", http.MethodPost, "/v1/documents/articles/a4", `{"title":"hello","published":false,"tag":"go","code":7}`); st != http.StatusForbidden {
		t.Errorf("guest create: HTTP %d, want 403", st)
	}
	// Update published allowed; updating title refused.
	if st, said := h.doRaw(alice, http.MethodPatch, "/v1/documents/articles/a1?updateMask=published", `{"published":true}`); st != http.StatusOK {
		t.Errorf("publish update: HTTP %d %s", st, said)
	}
	if st, _ := h.doRaw(alice, http.MethodPatch, "/v1/documents/articles/a1?updateMask=title", `{"title":"other"}`); st != http.StatusForbidden {
		t.Errorf("title update: HTTP %d, want 403", st)
	}
	// List query within limit returns only published article; limit > 10 refused.
	h.seed("articles/pub1", `{"title":"pub","published":true,"tag":"go","code":7}`, nil)
	h.seed("articles/draft1", `{"title":"dr","published":false,"tag":"go","code":7}`, nil)
	st, said := h.doRaw("", http.MethodPost, "/v1/query", `{"collection":"articles","limit":5}`)
	if st != http.StatusOK || !strings.Contains(said, "articles/pub1") || strings.Contains(said, "articles/draft1") {
		t.Errorf("list published: HTTP %d %s", st, said)
	}
	if st, _ := h.doRaw("", http.MethodPost, "/v1/query", `{"collection":"articles","limit":20}`); st != http.StatusForbidden {
		t.Errorf("list over limit 20: HTTP %d, want 403", st)
	}
}
