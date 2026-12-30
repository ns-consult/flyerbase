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

type roleLookupStoredDoc struct {
	path       string
	collection string
	rawJSON    string
	data       map[string]any
	seq        int64
}

// roleLookupPG is a pure-Go in-memory pgproto3 backend over net.Pipe so tests
// run without binding 127.0.0.1 or requiring Postgres.
type roleLookupPG struct {
	mu   sync.RWMutex
	docs map[string]roleLookupStoredDoc
	seq  int64
	pool *pgxpool.Pool
}

func newRoleLookupPG(t *testing.T) *roleLookupPG {
	t.Helper()
	pg := &roleLookupPG{docs: map[string]roleLookupStoredDoc{}}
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

func (pg *roleLookupPG) put(docPath, rawJSON string) {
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
	pg.docs[docPath] = roleLookupStoredDoc{
		path:       docPath,
		collection: path.Dir(docPath),
		rawJSON:    rawJSON,
		data:       m,
		seq:        pg.seq,
	}
}

func (pg *roleLookupPG) serveConn(conn net.Conn) {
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

func (pg *roleLookupPG) handleSQL(be *pgproto3.Backend, sql string) {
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
		target := roleLookupUnquoteSQL(strings.TrimSpace(rhs))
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
	all := make([]roleLookupStoredDoc, 0, len(pg.docs))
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
	var matched []roleLookupStoredDoc
	for _, d := range all {
		if where == "" || roleLookupEvalSQL(where, d) {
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

func roleLookupUnquoteSQL(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimSpace(strings.TrimSuffix(s, "::jsonb"))
	s = strings.TrimSpace(strings.TrimSuffix(s, "::text"))
	escaped := false
	if len(s) >= 3 && (s[0] == 'E' || s[0] == 'e') && s[1] == '\'' && s[len(s)-1] == '\'' {
		s = s[1:]
		escaped = true
	}
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		inner := strings.ReplaceAll(s[1:len(s)-1], "''", "'")
		if escaped {
			inner = strings.ReplaceAll(inner, `\\`, `\`)
		}
		return inner
	}
	return s
}

func roleLookupStripOuter(s string) string {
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

func roleLookupSplitTop(s, kw string) []string {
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

func roleLookupEvalSQL(expr string, d roleLookupStoredDoc) bool {
	s := roleLookupStripOuter(expr)
	if orParts := roleLookupSplitTop(s, " OR "); len(orParts) > 1 {
		for _, p := range orParts {
			if roleLookupEvalSQL(p, d) {
				return true
			}
		}
		return false
	}
	if andParts := roleLookupSplitTop(s, " AND "); len(andParts) > 1 {
		for _, p := range andParts {
			if !roleLookupEvalSQL(p, d) {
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
			return !roleLookupEvalSQL(inner, d)
		}
		return !roleLookupEvalSQL(inner, d)
	}
	switch s {
	case "true", "TRUE":
		return true
	case "false", "FALSE":
		return false
	}
	if strings.HasPrefix(s, "collection = ") {
		return d.collection == roleLookupUnquoteSQL(strings.TrimPrefix(s, "collection = "))
	}
	if strings.HasPrefix(s, "collection_group = ") {
		return path.Base(d.collection) == roleLookupUnquoteSQL(strings.TrimPrefix(s, "collection_group = "))
	}
	if strings.HasPrefix(s, "data @> ") {
		raw := roleLookupUnquoteSQL(strings.TrimPrefix(s, "data @> "))
		dec := json.NewDecoder(strings.NewReader(raw))
		dec.UseNumber()
		var sub any
		if err := dec.Decode(&sub); err != nil {
			return false
		}
		return roleLookupJSONContains(d.data, sub)
	}
	if strings.HasSuffix(s, " IS NOT NULL") {
		lhs := strings.TrimSpace(strings.TrimSuffix(s, " IS NOT NULL"))
		_, ok := roleLookupExtractField(lhs, d)
		return ok
	}
	for _, op := range []string{" <> ", " != ", " <= ", " >= ", " = ", " < ", " > "} {
		if parts := roleLookupSplitTop(s, op); len(parts) == 2 {
			return roleLookupEvalSQLCmp(strings.TrimSpace(parts[0]), strings.TrimSpace(op), strings.TrimSpace(parts[1]), d)
		}
	}
	return false
}

func roleLookupJSONContains(sup, sub any) bool {
	switch sb := sub.(type) {
	case map[string]any:
		sp, ok := sup.(map[string]any)
		if !ok {
			return false
		}
		for k, v := range sb {
			sv, exists := sp[k]
			if !exists || !roleLookupJSONContains(sv, v) {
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
				if roleLookupJSONContains(got, want) {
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

func roleLookupParsePGArray(raw string) []string {
	var segs []string
	i := 0
	for i < len(raw) {
		if raw[i] == '"' {
			i++
			var b strings.Builder
			for i < len(raw) && raw[i] != '"' {
				if raw[i] == '\\' && i+1 < len(raw) {
					i++
				}
				b.WriteByte(raw[i])
				i++
			}
			if i < len(raw) && raw[i] == '"' {
				i++
			}
			segs = append(segs, b.String())
			if i < len(raw) && raw[i] == ',' {
				i++
			}
			continue
		}
		start := i
		for i < len(raw) && raw[i] != ',' {
			i++
		}
		segs = append(segs, raw[start:i])
		if i < len(raw) && raw[i] == ',' {
			i++
		}
	}
	return segs
}

func roleLookupExtractField(expr string, d roleLookupStoredDoc) (any, bool) {
	var segs []string
	switch {
	case strings.Contains(expr, "data #> E'{"):
		_, rest, _ := strings.Cut(expr, "data #> E'")
		end := strings.Index(rest, "}'")
		if end < 0 {
			return nil, false
		}
		lit := "E'" + rest[:end+2]
		unq := roleLookupUnquoteSQL(lit)
		unq = strings.TrimSuffix(strings.TrimPrefix(unq, "{"), "}")
		segs = roleLookupParsePGArray(unq)
	case strings.Contains(expr, "data #> '{"):
		_, rest, _ := strings.Cut(expr, "data #> '{")
		end := strings.Index(rest, "}'")
		if end < 0 {
			return nil, false
		}
		segs = roleLookupParsePGArray(rest[:end])
	case strings.Contains(expr, "data #> ARRAY["):
		_, rest, _ := strings.Cut(expr, "data #> ARRAY[")
		end := strings.IndexByte(rest, ']')
		if end < 0 {
			return nil, false
		}
		for _, p := range strings.Split(rest[:end], ",") {
			segs = append(segs, roleLookupUnquoteSQL(p))
		}
	default:
		return nil, false
	}
	var cur any = d.data
	for _, name := range segs {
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

func roleLookupRankOf(v any) int {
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

func roleLookupJSONTypeOf(v any) string {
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

func roleLookupToFloat(v any) (float64, bool) {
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

func roleLookupCmpInt(a int, op string, b int) bool {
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

func roleLookupEvalSQLCmp(lhs, op, rhs string, d roleLookupStoredDoc) bool {
	lhs = strings.TrimSpace(strings.TrimSuffix(lhs, ` COLLATE "C"`))
	rhs = strings.TrimSpace(strings.TrimSuffix(rhs, ` COLLATE "C"`))
	if strings.HasPrefix(lhs, "jsonb_typeof(") {
		val, ok := roleLookupExtractField(lhs, d)
		if !ok {
			return false
		}
		return roleLookupCmpInt(strings.Compare(roleLookupJSONTypeOf(val), roleLookupUnquoteSQL(rhs)), op, 0)
	}
	if strings.HasPrefix(lhs, "fb_rank(") {
		val, ok := roleLookupExtractField(lhs, d)
		if !ok {
			return false
		}
		want, err := strconv.Atoi(strings.TrimSpace(rhs))
		if err != nil {
			return false
		}
		return roleLookupCmpInt(roleLookupRankOf(val), op, want)
	}
	if strings.HasPrefix(lhs, "fb_str(") || strings.HasPrefix(lhs, "fb_key(") {
		val, ok := roleLookupExtractField(lhs, d)
		if !ok {
			return false
		}
		sv, _ := val.(string)
		want := roleLookupUnquoteSQL(rhs)
		return roleLookupCmpInt(strings.Compare(sv, want), op, 0)
	}
	val, ok := roleLookupExtractField(lhs, d)
	if !ok {
		return false
	}
	if strings.HasPrefix(rhs, "fb_val(") && strings.HasSuffix(rhs, ")") {
		inner := rhs[len("fb_val(") : len(rhs)-1]
		if arg, _, ok := strings.Cut(inner, ","); ok {
			rhs = strings.TrimSpace(arg)
		}
	}
	rawWant := roleLookupUnquoteSQL(rhs)
	dec := json.NewDecoder(strings.NewReader(rawWant))
	dec.UseNumber()
	var want any
	if err := dec.Decode(&want); err != nil {
		want = rawWant
	}
	if lf, lok := roleLookupToFloat(val); lok {
		if rf, rok := roleLookupToFloat(want); rok {
			cmp := 0
			switch {
			case lf < rf:
				cmp = -1
			case lf > rf:
				cmp = 1
			}
			return roleLookupCmpInt(cmp, op, 0)
		}
		return op == "!=" || op == "<>"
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
			return roleLookupCmpInt(li, op, ri)
		}
		return op == "!=" || op == "<>"
	}
	if ls, lok := val.(string); lok {
		if rs, rok := want.(string); rok {
			return roleLookupCmpInt(strings.Compare(ls, rs), op, 0)
		}
		return op == "!=" || op == "<>"
	}
	return op == "=" && val == want
}

type roleLookupHarness struct {
	t   *testing.T
	api *API
	pg  *roleLookupPG
	res *firestore.Result
	eng *rules.Engine
}

func newRoleLookupHarness(t *testing.T, ruleBody string) *roleLookupHarness {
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
	pg := newRoleLookupPG(t)
	st := &projection.Store{Pool: pg.pool}
	h := &roleLookupHarness{
		t:  t,
		pg: pg,
		api: &API{
			Log:                l,
			Store:              st,
			Source:             "//test/role-lookup",
			TrustPayloadHeader: true,
			AllowUnindexed:     true,
		},
	}
	h.use(ruleBody)
	return h
}

func (h *roleLookupHarness) use(ruleBody string) {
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
			if k, v, ok := strings.Cut(kv, "="); ok {
				colls[k] = v
			}
		}
	}
	eng := rules.New(rs)
	eng.Loader = projection.RulesLoader{Store: h.api.Store, Collections: colls}
	h.res, h.eng = res, eng
	h.api.Rules, h.api.Firestore = eng, m
}

func (h *roleLookupHarness) requireTranslated(allowApprox bool) {
	h.t.Helper()
	r := h.res.Report
	if r.Translated != r.Allows || r.Partial != 0 || r.Dropped != 0 {
		h.t.Fatalf("expected all allows translated (%d/%d):\n%s", r.Translated, r.Allows, r.Markdown())
	}
	for _, iss := range r.Issues {
		if !allowApprox || iss.Severity != firestore.SevApprox {
			h.t.Fatalf("unexpected import issue: %+v\n%s", iss, r.Markdown())
		}
	}
}

func roleLookupUserHeader(uid string, claims map[string]any) string {
	if uid == "" {
		return ""
	}
	b, _ := json.Marshal(Claims{Sub: uid, FirebaseUID: uid, Token: claims})
	return base64.RawURLEncoding.EncodeToString(b)
}

func roleLookupWorkloadHeader() string {
	b, _ := json.Marshal(Claims{Sub: "srv", Kind: "workload"})
	return base64.RawURLEncoding.EncodeToString(b)
}

func (h *roleLookupHarness) doRaw(header, method, urlPath, rawBody string) (int, string) {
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
	if header != "" {
		req.Header.Set(PayloadHeader, header)
	}
	rec := httptest.NewRecorder()
	h.api.Handler().ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func (h *roleLookupHarness) do(uid string, claims map[string]any, method, urlPath string, body any) (int, string) {
	h.t.Helper()
	raw := ""
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			h.t.Fatal(err)
		}
		raw = string(b)
	}
	return h.doRaw(roleLookupUserHeader(uid, claims), method, urlPath, raw)
}

func (h *roleLookupHarness) seed(docPath string, doc map[string]any) {
	h.t.Helper()
	b, err := json.Marshal(doc)
	if err != nil {
		h.t.Fatal(err)
	}
	h.seedRaw(docPath, string(b))
}

func (h *roleLookupHarness) seedRaw(docPath, rawJSON string) {
	h.t.Helper()
	code, resp := h.doRaw(roleLookupWorkloadHeader(), http.MethodPut, "/v1/documents/"+docPath, rawJSON)
	if code != http.StatusOK {
		h.t.Fatalf("seed %s: HTTP %d %s", docPath, code, resp)
	}
	h.pg.put(docPath, rawJSON)
}

func (h *roleLookupHarness) check(label, uid string, claims map[string]any, method, urlPath string, body any, wantAllow bool) {
	h.t.Helper()
	status, said := h.do(uid, claims, method, urlPath, body)
	if status == http.StatusBadRequest {
		h.t.Fatalf("%s: got HTTP 400 %s (expected allow/deny, never 400)", label, said)
	}
	gotAllow := status/100 == 2
	if !gotAllow && status != http.StatusForbidden {
		h.t.Fatalf("%s: unexpected status %d %s", label, status, said)
	}
	if gotAllow != wantAllow {
		h.t.Fatalf("%s: allowed=%v (HTTP %d %s), want %v", label, gotAllow, status, said, wantAllow)
	}
}

func (h *roleLookupHarness) queryDocs(label, uid string, claims map[string]any, coll string) (int, []string, string) {
	h.t.Helper()
	status, body := h.do(uid, claims, http.MethodPost, "/v1/query", map[string]any{"collection": coll, "limit": 50})
	if status != http.StatusOK {
		return status, nil, body
	}
	var resp struct {
		Documents []struct {
			Path string `json:"path"`
		} `json:"documents"`
	}
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		h.t.Fatalf("%s: decode query response %s: %v", label, body, err)
	}
	paths := make([]string, len(resp.Documents))
	for i, d := range resp.Documents {
		paths[i] = d.Path
	}
	slices.Sort(paths)
	return status, paths, body
}

// TestRoleLookupDemo prints what a person sees when importing and enforcing
// Firebase role-map rules, including dynamic keys, map.get defaults, nested
// member fields, claim maps, dotted keys, and list queries, then checks each.
func TestRoleLookupDemo(t *testing.T) {
	ruleBody := `    match /docs/{id} {
      allow update: if resource.data.roles[request.auth.uid] == 'editor';
      allow get: if resource.data.roles.get(request.auth.uid, '') in ['editor', 'viewer'];
      allow list: if resource.data.roles[request.auth.uid] == 'editor';
    }
    match /members/{id} {
      allow get: if resource.data.members[request.auth.uid].level >= 2;
    }
    match /orgs/{orgId}/notes/{id} {
      allow get: if request.auth.token.roles[orgId] == 'admin';
    }`

	h := newRoleLookupHarness(t, ruleBody)
	h.seed("docs/d1", map[string]any{"title": "v1", "roles": map[string]any{"alice": "editor", "bob": "viewer", "a.b": "editor"}})
	h.seed("docs/d2", map[string]any{"title": "v1", "roles": map[string]any{"a": map[string]any{"b": "editor"}}})
	h.seed("members/m1", map[string]any{"members": map[string]any{"alice": map[string]any{"level": 3}, "bob": map[string]any{"level": 1}}})
	h.seed("orgs/acme/notes/n1", map[string]any{"text": "secret"})

	stUpdAlice, _ := h.do("alice", nil, http.MethodPatch, "/v1/documents/docs/d1?updateMask=title", map[string]any{"title": "v2"})
	stUpdBob, _ := h.do("bob", nil, http.MethodPatch, "/v1/documents/docs/d1?updateMask=title", map[string]any{"title": "v2"})
	stUpdCarol, _ := h.do("carol", nil, http.MethodPatch, "/v1/documents/docs/d1?updateMask=title", map[string]any{"title": "v2"})
	stUpdDotTrap, _ := h.do("a.b", nil, http.MethodPatch, "/v1/documents/docs/d2?updateMask=title", map[string]any{"title": "v2"})
	stUpdDotOK, _ := h.do("a.b", nil, http.MethodPatch, "/v1/documents/docs/d1?updateMask=title", map[string]any{"title": "v3"})
	stGetBob, _ := h.do("bob", nil, http.MethodGet, "/v1/documents/docs/d1", nil)
	stGetCarol, _ := h.do("carol", nil, http.MethodGet, "/v1/documents/docs/d1", nil)
	stMemAlice, _ := h.do("alice", nil, http.MethodGet, "/v1/documents/members/m1", nil)
	stMemBob, _ := h.do("bob", nil, http.MethodGet, "/v1/documents/members/m1", nil)
	stOrgAdmin, _ := h.do("alice", map[string]any{"roles": map[string]any{"acme": "admin"}}, http.MethodGet, "/v1/documents/orgs/acme/notes/n1", nil)
	stOrgOther, _ := h.do("alice", map[string]any{"roles": map[string]any{"other": "admin"}}, http.MethodGet, "/v1/documents/orgs/acme/notes/n1", nil)
	stListAlice, listPaths, _ := h.queryDocs("list docs as alice", "alice", nil, "docs")

	r := h.res.Report
	t.Logf("import: %d/%d translated, %d dropped", r.Translated, r.Allows, r.Dropped)
	t.Logf("update docs/d1 as alice (editor)                -> HTTP %d", stUpdAlice)
	t.Logf("update docs/d1 as bob (viewer)                  -> HTTP %d", stUpdBob)
	t.Logf("update docs/d1 as carol (missing key)           -> HTTP %d", stUpdCarol)
	t.Logf("update docs/d2 as a.b (nested a.b trap)         -> HTTP %d", stUpdDotTrap)
	t.Logf("update docs/d1 as a.b (literal a.b key)         -> HTTP %d", stUpdDotOK)
	t.Logf("get    docs/d1 as bob (roles.get in list)       -> HTTP %d", stGetBob)
	t.Logf("get    docs/d1 as carol (roles.get default '')  -> HTTP %d", stGetCarol)
	t.Logf("get    members/m1 as alice (level 3 >= 2)       -> HTTP %d", stMemAlice)
	t.Logf("get    members/m1 as bob (level 1 >= 2)         -> HTTP %d", stMemBob)
	t.Logf("get    orgs/acme/notes/n1 as acme admin claim   -> HTTP %d", stOrgAdmin)
	t.Logf("get    orgs/acme/notes/n1 as other org claim    -> HTTP %d", stOrgOther)
	t.Logf("list   docs as alice                            -> HTTP %d %v", stListAlice, listPaths)

	h.requireTranslated(true)
	for _, c := range []struct {
		name      string
		got, want int
	}{
		{"update alice", stUpdAlice, http.StatusOK},
		{"update bob", stUpdBob, http.StatusForbidden},
		{"update carol", stUpdCarol, http.StatusForbidden},
		{"update a.b nested trap", stUpdDotTrap, http.StatusForbidden},
		{"update a.b literal key", stUpdDotOK, http.StatusOK},
		{"get bob", stGetBob, http.StatusOK},
		{"get carol", stGetCarol, http.StatusForbidden},
		{"member alice", stMemAlice, http.StatusOK},
		{"member bob", stMemBob, http.StatusForbidden},
		{"org admin", stOrgAdmin, http.StatusOK},
		{"org other", stOrgOther, http.StatusForbidden},
	} {
		if c.got != c.want {
			t.Errorf("%s: HTTP %d, want %d", c.name, c.got, c.want)
		}
	}
	if stListAlice == http.StatusOK {
		if !slices.Equal(listPaths, []string{"docs/d1"}) {
			t.Errorf("list docs as alice returned %v, want [docs/d1]", listPaths)
		}
	} else if stListAlice != http.StatusForbidden {
		t.Errorf("list docs as alice: HTTP %d, want 200 or 403", stListAlice)
	}
}

// TestRoleLookupMapAndKeySources verifies all four map sources (stored doc,
// proposed doc, claim, and get() doc, including nested and top-level maps) and
// all four key sources (request.auth.uid, claim, path wildcard/resource.id,
// and document text field), plus helper functions and partial updates.
func TestRoleLookupMapAndKeySources(t *testing.T) {
	roleEd := fmt.Sprintf("ed_%d", rand.IntN(9000)+1000)
	roleVw := fmt.Sprintf("vw_%d", rand.IntN(9000)+1000)
	uid := fmt.Sprintf("u_%d", rand.IntN(9000)+1000)
	otherUID := fmt.Sprintf("o_%d", rand.IntN(9000)+1000)
	org := fmt.Sprintf("org_%d", rand.IntN(9000)+1000)
	otherOrg := fmt.Sprintf("org2_%d", rand.IntN(9000)+1000)
	team := fmt.Sprintf("team_%d", rand.IntN(9000)+1000)
	proj := fmt.Sprintf("proj_%d", rand.IntN(9000)+1000)

	ruleBody := fmt.Sprintf(`    function hasRole(rsc, role) {
      return request.auth != null && rsc.data.roles[request.auth.uid] == role;
    }
    match /stored/{id} {
      allow update: if hasRole(resource, '%s')
                    && request.resource.data.roles[request.auth.uid] == resource.data.roles[request.auth.uid];
      allow get: if resource.data.access.roles[request.auth.uid] == '%s';
      allow delete: if resource.data[request.auth.uid] == '%s';
    }
    match /proposed/{id} {
      allow create: if request.resource.data.roles[request.auth.uid] == '%s';
      allow update: if request.resource.data.access.roles[request.auth.uid] == '%s';
    }
    match /proposedtop/{id} {
      allow create: if request.resource.data[request.auth.uid] == '%s';
    }
    match /byclaimkey/{id} {
      allow get: if resource.data.roles[request.auth.token.tenant] == '%s';
    }
    match /bypath/{orgId}/items/{itemId} {
      allow get: if request.auth.token.roles[orgId] == '%s';
      allow update: if request.auth.token.org.roles[itemId] == '%s';
      allow delete: if request.auth.token[orgId] == '%s';
    }
    match /bydocid/{id} {
      allow get: if request.auth.token.roles[resource.id] == '%s';
      allow create: if request.auth.token.roles[resource.id] == '%s';
    }
    match /byfield/{id} {
      allow get: if request.auth.token.roles[resource.data.teamKey] == '%s';
      allow create: if request.auth.token.roles[request.resource.data.teamKey] == '%s';
      allow update: if resource.data.roles[resource.data.teamKey] == '%s';
    }
    match /byget/{projId}/tasks/{id} {
      allow get: if get(/databases/$(database)/documents/projects/$(projId)).data.roles[request.auth.uid] == '%s';
      allow update: if get(/databases/$(database)/documents/projects/$(projId)).data.access.roles[request.auth.token.tenant] == '%s';
      allow delete: if get(/databases/$(database)/documents/projects/$(projId)).data[request.auth.uid] == '%s';
    }
    match /bygetfield/{id} {
      allow get: if get(/databases/$(database)/documents/projects/$(resource.data.projId)).data.roles[request.auth.uid] == '%s';
    }
    match /projects/{pid} {
      allow get: if false;
    }`,
		roleEd, roleEd, roleEd,
		roleEd, roleEd, roleEd,
		roleEd,
		roleEd, roleEd, roleEd,
		roleEd, roleEd,
		roleEd, roleEd, roleEd,
		roleEd, roleEd, roleEd,
		roleEd)

	h := newRoleLookupHarness(t, ruleBody)
	h.requireTranslated(false)

	// 1. Stored document: field, nested map, top-level map, and partial update / self-escalation guard.
	h.seed("stored/s1", map[string]any{
		"title":  "v1",
		"roles":  map[string]any{uid: roleEd, otherUID: roleVw},
		"access": map[string]any{"roles": map[string]any{uid: roleEd}},
		uid:      roleEd,
	})
	h.check("stored partial update allowed", uid, nil, http.MethodPatch, "/v1/documents/stored/s1?updateMask=title", map[string]any{"title": "v2"}, true)
	h.check("stored update self-change role denied", uid, nil, http.MethodPatch, "/v1/documents/stored/s1?updateMask=roles", map[string]any{"roles": map[string]any{uid: roleVw}}, false)
	h.check("stored update wrong role denied", otherUID, nil, http.MethodPatch, "/v1/documents/stored/s1?updateMask=title", map[string]any{"title": "v2"}, false)
	h.check("stored update guest denied", "", nil, http.MethodPatch, "/v1/documents/stored/s1?updateMask=title", map[string]any{"title": "v2"}, false)
	h.check("stored nested map allowed", uid, nil, http.MethodGet, "/v1/documents/stored/s1", nil, true)
	h.check("stored nested map missing key denied", otherUID, nil, http.MethodGet, "/v1/documents/stored/s1", nil, false)
	h.check("stored top-level map allowed", uid, nil, http.MethodDelete, "/v1/documents/stored/s1", nil, true)

	// 2. Proposed document (request.resource.data): create, update, nested, top-level.
	h.check("proposed create allowed", uid, nil, http.MethodPost, "/v1/documents/proposed/p1", map[string]any{"roles": map[string]any{uid: roleEd}}, true)
	h.check("proposed create wrong role denied", uid, nil, http.MethodPost, "/v1/documents/proposed/p2", map[string]any{"roles": map[string]any{uid: roleVw}}, false)
	h.check("proposed create guest denied", "", nil, http.MethodPost, "/v1/documents/proposed/p2", map[string]any{"roles": map[string]any{"": roleEd}}, false)
	h.seed("proposed/p3", map[string]any{"title": "old"})
	h.check("proposed nested update allowed", uid, nil, http.MethodPut, "/v1/documents/proposed/p3", map[string]any{"access": map[string]any{"roles": map[string]any{uid: roleEd}}}, true)
	h.check("proposed nested update denied", uid, nil, http.MethodPut, "/v1/documents/proposed/p3", map[string]any{"access": map[string]any{"roles": map[string]any{uid: roleVw}}}, false)
	h.check("proposed top-level create allowed", uid, nil, http.MethodPost, "/v1/documents/proposedtop/t1", map[string]any{uid: roleEd}, true)
	h.check("proposed top-level create denied", otherUID, nil, http.MethodPost, "/v1/documents/proposedtop/t2", map[string]any{uid: roleEd}, false)

	// 3. Key from claim: matching, mismatching, missing, non-string (int, bool, null, list, map), guest.
	h.seed("byclaimkey/c1", map[string]any{"roles": map[string]any{org: roleEd, otherOrg: roleVw}})
	h.check("claim key match", uid, map[string]any{"tenant": org}, http.MethodGet, "/v1/documents/byclaimkey/c1", nil, true)
	h.check("claim key mismatch", uid, map[string]any{"tenant": otherOrg}, http.MethodGet, "/v1/documents/byclaimkey/c1", nil, false)
	h.check("claim key missing", uid, map[string]any{}, http.MethodGet, "/v1/documents/byclaimkey/c1", nil, false)
	h.check("claim key guest", "", nil, http.MethodGet, "/v1/documents/byclaimkey/c1", nil, false)
	for name, bad := range map[string]any{"int": 7, "bool": true, "null": nil, "list": []any{org}, "map": map[string]any{org: 1}} {
		h.check("claim key non-string/"+name, uid, map[string]any{"tenant": bad}, http.MethodGet, "/v1/documents/byclaimkey/c1", nil, false)
	}

	// 4. Map in claim + key from path wildcard (top-level, nested, root token).
	itemID := fmt.Sprintf("it_%d", rand.IntN(9000)+1000)
	h.seed("bypath/"+org+"/items/"+itemID, map[string]any{"v": 1})
	h.check("claim map + path key match", uid, map[string]any{"roles": map[string]any{org: roleEd}}, http.MethodGet, "/v1/documents/bypath/"+org+"/items/"+itemID, nil, true)
	h.check("claim map + path key mismatch", uid, map[string]any{"roles": map[string]any{otherOrg: roleEd}}, http.MethodGet, "/v1/documents/bypath/"+org+"/items/"+itemID, nil, false)
	h.check("nested claim map + item wildcard", uid, map[string]any{"org": map[string]any{"roles": map[string]any{itemID: roleEd}}}, http.MethodPut, "/v1/documents/bypath/"+org+"/items/"+itemID, map[string]any{"v": 2}, true)
	h.check("nested claim map + wrong item", uid, map[string]any{"org": map[string]any{"roles": map[string]any{"other": roleEd}}}, http.MethodPut, "/v1/documents/bypath/"+org+"/items/"+itemID, map[string]any{"v": 2}, false)
	h.check("root token map + path key", uid, map[string]any{org: roleEd}, http.MethodDelete, "/v1/documents/bypath/"+org+"/items/"+itemID, nil, true)

	// resource.id as key works on get, fails closed on create (resource is null).
	h.seed("bydocid/"+org, map[string]any{"v": 1})
	h.check("resource.id key on get", uid, map[string]any{"roles": map[string]any{org: roleEd}}, http.MethodGet, "/v1/documents/bydocid/"+org, nil, true)
	h.check("resource.id key on create denied", uid, map[string]any{"roles": map[string]any{otherOrg: roleEd}}, http.MethodPost, "/v1/documents/bydocid/"+otherOrg, map[string]any{"v": 1}, false)

	// 5. Key from document text field (stored and proposed).
	h.seed("byfield/f1", map[string]any{"teamKey": team, "roles": map[string]any{team: roleEd}})
	h.seed("byfield/f_miss", map[string]any{"roles": map[string]any{team: roleEd}})
	h.seed("byfield/f_num", map[string]any{"teamKey": 42, "roles": map[string]any{"42": roleEd}})
	h.check("doc field key in claim map match", uid, map[string]any{"roles": map[string]any{team: roleEd}}, http.MethodGet, "/v1/documents/byfield/f1", nil, true)
	h.check("doc field key in claim map mismatch", uid, map[string]any{"roles": map[string]any{team: roleVw}}, http.MethodGet, "/v1/documents/byfield/f1", nil, false)
	h.check("doc field key missing denied", uid, map[string]any{"roles": map[string]any{team: roleEd}}, http.MethodGet, "/v1/documents/byfield/f_miss", nil, false)
	h.check("doc field key non-string denied", uid, map[string]any{"roles": map[string]any{"42": roleEd}}, http.MethodGet, "/v1/documents/byfield/f_num", nil, false)
	h.check("proposed doc field key on create match", uid, map[string]any{"roles": map[string]any{team: roleEd}}, http.MethodPost, "/v1/documents/byfield/f_new1", map[string]any{"teamKey": team}, true)
	h.check("proposed doc field key non-string denied", uid, map[string]any{"roles": map[string]any{"42": roleEd}}, http.MethodPost, "/v1/documents/byfield/f_new2", map[string]any{"teamKey": 42}, false)
	h.check("doc field key in doc map match", uid, nil, http.MethodPatch, "/v1/documents/byfield/f1?updateMask=note", map[string]any{"note": "ok"}, true)
	h.check("doc field key non-string in doc map denied", uid, nil, http.MethodPatch, "/v1/documents/byfield/f_num?updateMask=note", map[string]any{"note": "no"}, false)

	// 6. Map in get() document (top-level, field, nested, field-driven path, missing target doc).
	h.seed("projects/"+proj, map[string]any{
		"roles":  map[string]any{uid: roleEd, otherUID: roleVw},
		"access": map[string]any{"roles": map[string]any{org: roleEd}},
		uid:      roleEd,
	})
	h.seed("byget/"+proj+"/tasks/t1", map[string]any{"v": 1})
	h.seed("byget/missingproj/tasks/t1", map[string]any{"v": 1})
	h.seed("bygetfield/g1", map[string]any{"projId": proj})
	h.seed("bygetfield/g_miss", map[string]any{"projId": "missingproj"})

	h.check("get() map match", uid, nil, http.MethodGet, "/v1/documents/byget/"+proj+"/tasks/t1", nil, true)
	h.check("get() map mismatch", otherUID, nil, http.MethodGet, "/v1/documents/byget/"+proj+"/tasks/t1", nil, false)
	h.check("get() missing target doc denied", uid, nil, http.MethodGet, "/v1/documents/byget/missingproj/tasks/t1", nil, false)
	h.check("get() nested map + claim key match", uid, map[string]any{"tenant": org}, http.MethodPut, "/v1/documents/byget/"+proj+"/tasks/t1", map[string]any{"v": 2}, true)
	h.check("get() nested map + claim key mismatch", uid, map[string]any{"tenant": otherOrg}, http.MethodPut, "/v1/documents/byget/"+proj+"/tasks/t1", map[string]any{"v": 2}, false)
	h.check("get() root doc map match", uid, nil, http.MethodDelete, "/v1/documents/byget/"+proj+"/tasks/t1", nil, true)
	h.check("get() with doc field path match", uid, nil, http.MethodGet, "/v1/documents/bygetfield/g1", nil, true)
	h.check("get() with doc field path missing doc", uid, nil, http.MethodGet, "/v1/documents/bygetfield/g_miss", nil, false)
}

// TestRoleLookupGetDefault verifies map.get(dynamicKey, default) across all
// map and key sources, string/number/bool defaults, wrong-type present keys
// (which must not fall back to the default), missing/non-map receivers, and
// failing keys.
func TestRoleLookupGetDefault(t *testing.T) {
	roleEd := fmt.Sprintf("ed_%d", rand.IntN(9000)+1000)
	roleDef := fmt.Sprintf("def_%d", rand.IntN(9000)+1000)
	uid := fmt.Sprintf("u_%d", rand.IntN(9000)+1000)
	org := fmt.Sprintf("org_%d", rand.IntN(9000)+1000)
	proj := fmt.Sprintf("p_%d", rand.IntN(9000)+1000)
	minLvl := rand.IntN(3) + 2

	ruleBody := fmt.Sprintf(`    match /str/{id} {
      allow get: if resource.data.roles.get(request.auth.uid, '%s') == '%s';
      allow update: if resource.data.roles.get(request.auth.uid, '%s') != '%s';
      allow delete: if !(resource.data.roles.get(request.auth.uid, '%s') == '%s');
      allow create: if resource.data.roles.get(request.auth.uid, '%s') == '%s';
    }
    match /strin/{id} {
      allow get: if resource.data.roles.get(request.auth.uid, '%s') in ['%s', '%s'];
      allow delete: if !(resource.data.roles.get(request.auth.uid, '%s') in ['%s']);
    }
    match /stris/{id} {
      allow get: if resource.data.roles.get(request.auth.uid, '%s') is string;
      allow delete: if !(resource.data.roles.get(request.auth.uid, '%s') is string);
    }
    match /num/{id} {
      allow get: if resource.data.levels.get(request.auth.uid, %d) >= %d;
      allow delete: if !(resource.data.levels.get(request.auth.uid, 0) >= %d);
    }
    match /bools/{id} {
      allow get: if resource.data.flags.get(request.auth.uid, false) == false;
    }
    match /next/{id} {
      allow create: if request.resource.data.roles.get(request.auth.uid, '%s') == '%s';
    }
    match /claims/{orgId}/items/{id} {
      allow get: if request.auth.token.roles.get(orgId, '%s') == '%s';
    }
    match /claimkey/{id} {
      allow get: if resource.data.roles.get(request.auth.token.orgKey, '%s') == '%s';
    }
    match /getdoc/{pid}/items/{id} {
      allow get: if get(/databases/$(database)/documents/projects/$(pid)).data.roles.get(request.auth.uid, '%s') == '%s';
    }
    match /projects/{pid} {
      allow get: if false;
    }`,
		roleDef, roleDef,
		roleDef, roleEd,
		roleDef, roleEd,
		roleDef, roleDef,
		roleDef, roleDef, roleEd,
		roleDef, roleEd,
		roleDef,
		roleDef,
		minLvl, minLvl, minLvl,
		roleDef, roleDef,
		roleDef, roleDef,
		roleDef, roleDef,
		roleDef, roleDef)

	h := newRoleLookupHarness(t, ruleBody)
	h.requireTranslated(false)

	h.seed("str/miss_key", map[string]any{"roles": map[string]any{"other": roleEd}})
	h.seed("str/present_def", map[string]any{"roles": map[string]any{uid: roleDef}})
	h.seed("str/present_ed", map[string]any{"roles": map[string]any{uid: roleEd}})
	h.seed("str/present_int", map[string]any{"roles": map[string]any{uid: 42}})
	h.seed("str/present_null", map[string]any{"roles": map[string]any{uid: nil}})
	h.seed("str/present_bool", map[string]any{"roles": map[string]any{uid: true}})
	h.seed("str/no_roles", map[string]any{"x": 1})
	h.seed("str/list_roles", map[string]any{"roles": []any{roleDef}})
	h.seed("str/text_roles", map[string]any{"roles": roleDef})
	h.seed("str/null_roles", map[string]any{"roles": nil})

	// Missing key uses default.
	h.check("missing key == default", uid, nil, http.MethodGet, "/v1/documents/str/miss_key", nil, true)
	h.check("missing key != editor", uid, nil, http.MethodPatch, "/v1/documents/str/miss_key?updateMask=x", map[string]any{"x": 1}, true)
	// Guest (key evaluation error) must fail closed even on valid map!
	h.check("guest get fails", "", nil, http.MethodGet, "/v1/documents/str/miss_key", nil, false)
	h.check("guest update != fails", "", nil, http.MethodPatch, "/v1/documents/str/miss_key?updateMask=x", map[string]any{"x": 1}, false)
	h.check("missing key !(== editor)", uid, nil, http.MethodDelete, "/v1/documents/str/miss_key", nil, true)
	h.check("present match == default", uid, nil, http.MethodGet, "/v1/documents/str/present_def", nil, true)
	h.check("present editor == default false", uid, nil, http.MethodGet, "/v1/documents/str/present_ed", nil, false)
	h.check("present editor != editor false", uid, nil, http.MethodPatch, "/v1/documents/str/present_ed?updateMask=x", map[string]any{"x": 1}, false)

	// CRITICAL: key present with wrong type must NOT fall back to default.
	h.check("present int == default false", uid, nil, http.MethodGet, "/v1/documents/str/present_int", nil, false)
	h.check("present null == default false", uid, nil, http.MethodGet, "/v1/documents/str/present_null", nil, false)
	h.check("present bool == default false", uid, nil, http.MethodGet, "/v1/documents/str/present_bool", nil, false)
	h.check("present int != editor true", uid, nil, http.MethodPatch, "/v1/documents/str/present_int?updateMask=x", map[string]any{"x": 1}, true)
	h.check("present null != editor true", uid, nil, http.MethodPatch, "/v1/documents/str/present_null?updateMask=x", map[string]any{"x": 1}, true)

	// Missing or non-map roles receiver must fail closed (never use default!).
	for _, docID := range []string{"no_roles", "list_roles", "text_roles", "null_roles"} {
		h.check(docID+" get fails", uid, nil, http.MethodGet, "/v1/documents/str/"+docID, nil, false)
		h.check(docID+" update != fails", uid, nil, http.MethodPatch, "/v1/documents/str/"+docID+"?updateMask=x", map[string]any{"x": 1}, false)
		h.check(docID+" delete ! fails", uid, nil, http.MethodDelete, "/v1/documents/str/"+docID, nil, false)
	}
	// Create where resource is null must fail closed!
	h.check("create resource.data.roles.get fails", uid, nil, http.MethodPost, "/v1/documents/str/new1", map[string]any{"roles": map[string]any{}}, false)

	// map.get with in and is
	h.seed("strin/miss", map[string]any{"roles": map[string]any{}})
	h.seed("strin/int", map[string]any{"roles": map[string]any{uid: 9}})
	h.seed("strin/list", map[string]any{"roles": []any{roleDef}})
	h.check("strin missing key default in list", uid, nil, http.MethodGet, "/v1/documents/strin/miss", nil, true)
	h.check("strin present int not in list", uid, nil, http.MethodGet, "/v1/documents/strin/int", nil, false)
	h.check("strin present int !(in [ed])", uid, nil, http.MethodDelete, "/v1/documents/strin/int", nil, true)
	h.check("strin list roles fails", uid, nil, http.MethodGet, "/v1/documents/strin/list", nil, false)

	h.seed("stris/miss", map[string]any{"roles": map[string]any{}})
	h.seed("stris/int", map[string]any{"roles": map[string]any{uid: 9}})
	h.seed("stris/null", map[string]any{"roles": map[string]any{uid: nil}})
	h.seed("stris/noroles", map[string]any{"x": 1})
	h.check("stris missing key default is string", uid, nil, http.MethodGet, "/v1/documents/stris/miss", nil, true)
	h.check("stris present int is string false", uid, nil, http.MethodGet, "/v1/documents/stris/int", nil, false)
	h.check("stris present int !(is string) true", uid, nil, http.MethodDelete, "/v1/documents/stris/int", nil, true)
	h.check("stris present null !(is string) true", uid, nil, http.MethodDelete, "/v1/documents/stris/null", nil, true)
	h.check("stris no roles !(is string) false", uid, nil, http.MethodDelete, "/v1/documents/stris/noroles", nil, false)

	// Number and bool defaults.
	h.seed("num/miss", map[string]any{"levels": map[string]any{}})
	h.seed("num/low", map[string]any{"levels": map[string]any{uid: minLvl - 1}})
	h.seed("num/str", map[string]any{"levels": map[string]any{uid: "high"}})
	h.check("num default satisfies >=", uid, nil, http.MethodGet, "/v1/documents/num/miss", nil, true)
	h.check("num present low fails >=", uid, nil, http.MethodGet, "/v1/documents/num/low", nil, false)
	h.check("num present string fails >=", uid, nil, http.MethodGet, "/v1/documents/num/str", nil, false)
	h.check("num missing key !(0 >= min) true", uid, nil, http.MethodDelete, "/v1/documents/num/miss", nil, true)
	h.check("num present string !(>= min) false", uid, nil, http.MethodDelete, "/v1/documents/num/str", nil, false)

	h.seed("bools/miss", map[string]any{"flags": map[string]any{}})
	h.seed("bools/true", map[string]any{"flags": map[string]any{uid: true}})
	h.seed("bools/str", map[string]any{"flags": map[string]any{uid: "false"}})
	h.check("bool default false == false", uid, nil, http.MethodGet, "/v1/documents/bools/miss", nil, true)
	h.check("bool present true == false denied", uid, nil, http.MethodGet, "/v1/documents/bools/true", nil, false)
	h.check("bool present string == false denied", uid, nil, http.MethodGet, "/v1/documents/bools/str", nil, false)

	// Proposed document, claim map, claim key, and get() document with .get(k, def).
	h.check("next map.get missing key default", uid, nil, http.MethodPost, "/v1/documents/next/n1", map[string]any{"roles": map[string]any{}}, true)
	h.check("next map.get present int no default", uid, nil, http.MethodPost, "/v1/documents/next/n2", map[string]any{"roles": map[string]any{uid: 5}}, false)
	h.check("next map.get non-map fails", uid, nil, http.MethodPost, "/v1/documents/next/n3", map[string]any{"roles": []any{roleDef}}, false)

	h.seed("claims/"+org+"/items/i1", map[string]any{"v": 1})
	h.check("claim map.get missing key default", uid, map[string]any{"roles": map[string]any{}}, http.MethodGet, "/v1/documents/claims/"+org+"/items/i1", nil, true)
	h.check("claim map.get present int no default", uid, map[string]any{"roles": map[string]any{org: 5}}, http.MethodGet, "/v1/documents/claims/"+org+"/items/i1", nil, false)
	h.check("claim map.get non-map fails", uid, map[string]any{"roles": "bad"}, http.MethodGet, "/v1/documents/claims/"+org+"/items/i1", nil, false)

	h.seed("claimkey/k1", map[string]any{"roles": map[string]any{}})
	h.check("claim key valid missing uses default", uid, map[string]any{"orgKey": org}, http.MethodGet, "/v1/documents/claimkey/k1", nil, true)
	h.check("claim key missing fails", uid, map[string]any{}, http.MethodGet, "/v1/documents/claimkey/k1", nil, false)
	h.check("claim key non-string fails", uid, map[string]any{"orgKey": 42}, http.MethodGet, "/v1/documents/claimkey/k1", nil, false)

	h.seed("projects/"+proj, map[string]any{"roles": map[string]any{}})
	h.seed("projects/bad", map[string]any{"roles": []any{roleDef}})
	h.seed("getdoc/"+proj+"/items/i1", map[string]any{"v": 1})
	h.seed("getdoc/bad/items/i1", map[string]any{"v": 1})
	h.seed("getdoc/nope/items/i1", map[string]any{"v": 1})
	h.check("get() map.get missing key default", uid, nil, http.MethodGet, "/v1/documents/getdoc/"+proj+"/items/i1", nil, true)
	h.check("get() map.get non-map fails", uid, nil, http.MethodGet, "/v1/documents/getdoc/bad/items/i1", nil, false)
	h.check("get() map.get missing doc fails", uid, nil, http.MethodGet, "/v1/documents/getdoc/nope/items/i1", nil, false)
}

// TestRoleLookupOperatorsAndFields verifies ==, !=, in, is, and reading nested
// fields from a dynamically looked-up map entry across document, proposed
// document, claim, and get() sources, including helper functions and let.
func TestRoleLookupOperatorsAndFields(t *testing.T) {
	roleEd := fmt.Sprintf("ed_%d", rand.IntN(9000)+1000)
	roleOwn := fmt.Sprintf("own_%d", rand.IntN(9000)+1000)
	roleVw := fmt.Sprintf("vw_%d", rand.IntN(9000)+1000)
	uid := fmt.Sprintf("u_%d", rand.IntN(9000)+1000)
	org := fmt.Sprintf("org_%d", rand.IntN(9000)+1000)
	proj := fmt.Sprintf("proj_%d", rand.IntN(9000)+1000)
	minLevel := rand.IntN(4) + 2

	ruleBody := fmt.Sprintf(`    function memberOf(rsc) {
      let m = rsc.data.members[request.auth.uid];
      return m;
    }
    match /infield/{id} {
      allow get: if resource.data.roles[request.auth.uid] in resource.data.allowed;
      allow delete: if !(resource.data.roles[request.auth.uid] in resource.data.allowed);
    }
    match /inclaim/{id} {
      allow get: if resource.data.roles[request.auth.uid] in request.auth.token.allowed;
    }
    match /dynrhs/{id} {
      allow get: if resource.data.roles[request.auth.uid] == resource.data.needed;
      allow update: if resource.data.roles[request.auth.uid] == request.auth.token.wantRole;
    }
    match /isguard/{id} {
      allow get: if resource.data.roles[request.auth.uid] is string
                 && resource.data.roles[request.auth.uid] in ['%s', '%s'];
      allow update: if resource.data.members[request.auth.uid] is map
                    && resource.data.members[request.auth.uid].level >= %d;
    }
    match /members/{id} {
      allow get: if memberOf(resource).level >= %d;
      allow update: if resource.data.members[request.auth.uid].role != '%s'
                    && resource.data.members[request.auth.uid].perms.canEdit == true;
      allow create: if request.resource.data.members[request.auth.uid]['level'] >= %d;
      allow delete: if resource.data.members[request.auth.uid].level is int;
    }
    match /nullmem/{id} {
      allow create: if !(resource.data.members[request.auth.uid].level >= %d);
    }
    match /claimmem/{orgId}/items/{id} {
      allow get: if request.auth.token.members[orgId].level >= %d;
    }
    match /getmem/{pid}/items/{id} {
      allow get: if get(/databases/$(database)/documents/projects/$(pid)).data.members[request.auth.uid].level >= %d;
    }
    match /projects/{pid} {
      allow get: if false;
    }`,
		roleEd, roleOwn, minLevel,
		minLevel, roleVw, minLevel, minLevel,
		minLevel, minLevel)

	h := newRoleLookupHarness(t, ruleBody)
	h.requireTranslated(false)

	// in with document list field and claim list.
	h.seed("infield/ok", map[string]any{"roles": map[string]any{uid: roleEd}, "allowed": []any{roleEd, roleOwn}})
	h.seed("infield/no", map[string]any{"roles": map[string]any{uid: roleVw}, "allowed": []any{roleEd, roleOwn}})
	h.seed("infield/num", map[string]any{"roles": map[string]any{uid: 5}, "allowed": []any{roleEd, roleOwn}})
	h.seed("infield/miss", map[string]any{"roles": map[string]any{}, "allowed": []any{roleEd}})
	h.check("in doc list match", uid, nil, http.MethodGet, "/v1/documents/infield/ok", nil, true)
	h.check("in doc list mismatch", uid, nil, http.MethodGet, "/v1/documents/infield/no", nil, false)
	h.check("in doc list wrong type false", uid, nil, http.MethodGet, "/v1/documents/infield/num", nil, false)
	h.check("not in doc list wrong type true", uid, nil, http.MethodDelete, "/v1/documents/infield/num", nil, true)
	h.check("not in doc list missing key false", uid, nil, http.MethodDelete, "/v1/documents/infield/miss", nil, false)

	h.seed("inclaim/ok", map[string]any{"roles": map[string]any{uid: roleEd}})
	h.check("in claim list match", uid, map[string]any{"allowed": []any{roleEd, roleOwn}}, http.MethodGet, "/v1/documents/inclaim/ok", nil, true)
	h.check("in claim list mismatch", uid, map[string]any{"allowed": []any{roleVw}}, http.MethodGet, "/v1/documents/inclaim/ok", nil, false)

	// Dynamic RHS comparison.
	h.seed("dynrhs/d1", map[string]any{"roles": map[string]any{uid: roleEd}, "needed": roleEd})
	h.seed("dynrhs/d2", map[string]any{"roles": map[string]any{uid: roleVw}, "needed": roleEd})
	h.seed("dynrhs/d_num", map[string]any{"roles": map[string]any{uid: 2}, "needed": roleEd})
	h.check("dyn rhs doc field match", uid, nil, http.MethodGet, "/v1/documents/dynrhs/d1", nil, true)
	h.check("dyn rhs doc field mismatch", uid, nil, http.MethodGet, "/v1/documents/dynrhs/d2", nil, false)
	h.check("dyn rhs type mismatch", uid, nil, http.MethodGet, "/v1/documents/dynrhs/d_num", nil, false)
	h.check("dyn rhs claim match", uid, map[string]any{"wantRole": roleEd}, http.MethodPatch, "/v1/documents/dynrhs/d1?updateMask=x", map[string]any{"x": 1}, true)
	h.check("dyn rhs claim mismatch", uid, map[string]any{"wantRole": roleVw}, http.MethodPatch, "/v1/documents/dynrhs/d1?updateMask=x", map[string]any{"x": 1}, false)

	// is + comparison / is map + .field
	h.seed("isguard/g1", map[string]any{
		"roles":   map[string]any{uid: roleEd},
		"members": map[string]any{uid: map[string]any{"level": minLevel}},
	})
	h.seed("isguard/g2", map[string]any{
		"roles":   map[string]any{uid: 99},
		"members": map[string]any{uid: "not-a-map"},
	})
	h.check("is string && in match", uid, nil, http.MethodGet, "/v1/documents/isguard/g1", nil, true)
	h.check("is string && in wrong type", uid, nil, http.MethodGet, "/v1/documents/isguard/g2", nil, false)
	h.check("is map && level >= match", uid, nil, http.MethodPatch, "/v1/documents/isguard/g1?updateMask=x", map[string]any{"x": 1}, true)
	h.check("is map && level >= non-map", uid, nil, http.MethodPatch, "/v1/documents/isguard/g2?updateMask=x", map[string]any{"x": 1}, false)

	// Field reads on looked-up value: int, float, nested field, wrong type, missing field, non-map entry.
	h.seed("members/m_ok", map[string]any{"members": map[string]any{uid: map[string]any{"level": minLevel, "role": roleEd, "perms": map[string]any{"canEdit": true}}}})
	h.seed("members/m_flt", map[string]any{"members": map[string]any{uid: map[string]any{"level": float64(minLevel) + 0.5}}})
	h.seed("members/m_low", map[string]any{"members": map[string]any{uid: map[string]any{"level": minLevel - 1}}})
	h.seed("members/m_numrole", map[string]any{"members": map[string]any{uid: map[string]any{"role": 7, "perms": map[string]any{"canEdit": true}}}})
	h.seed("members/m_missrole", map[string]any{"members": map[string]any{uid: map[string]any{"perms": map[string]any{"canEdit": true}}}})
	h.seed("members/m_nonmap", map[string]any{"members": map[string]any{uid: minLevel}})
	h.seed("members/m_strlvl", map[string]any{"members": map[string]any{uid: map[string]any{"level": "99"}}})

	h.check("member level int ok", uid, nil, http.MethodGet, "/v1/documents/members/m_ok", nil, true)
	h.check("member level float ok", uid, nil, http.MethodGet, "/v1/documents/members/m_flt", nil, true)
	h.check("member level low denied", uid, nil, http.MethodGet, "/v1/documents/members/m_low", nil, false)
	h.check("member non-map denied", uid, nil, http.MethodGet, "/v1/documents/members/m_nonmap", nil, false)
	h.check("member string level denied", uid, nil, http.MethodGet, "/v1/documents/members/m_strlvl", nil, false)
	h.check("member nested perms && role != ok", uid, nil, http.MethodPatch, "/v1/documents/members/m_ok?updateMask=x", map[string]any{"x": 1}, true)
	h.check("member wrong-type role != vw ok", uid, nil, http.MethodPatch, "/v1/documents/members/m_numrole?updateMask=x", map[string]any{"x": 1}, true)
	h.check("member missing role != vw denied", uid, nil, http.MethodPatch, "/v1/documents/members/m_missrole?updateMask=x", map[string]any{"x": 1}, false)
	h.check("proposed member bracket field create ok", uid, nil, http.MethodPost, "/v1/documents/members/m_new1", map[string]any{"members": map[string]any{uid: map[string]any{"level": minLevel}}}, true)
	h.check("proposed member bracket field create low", uid, nil, http.MethodPost, "/v1/documents/members/m_new2", map[string]any{"members": map[string]any{uid: map[string]any{"level": minLevel - 1}}}, false)
	h.check("member level is int true for int", uid, nil, http.MethodDelete, "/v1/documents/members/m_ok", nil, true)
	h.check("member level is int false for float", uid, nil, http.MethodDelete, "/v1/documents/members/m_flt", nil, false)
	h.check("create with !(resource.data.members[uid].level >= min) denied", uid, nil, http.MethodPost, "/v1/documents/nullmem/n1", map[string]any{"members": map[string]any{uid: map[string]any{"level": 0}}}, false)

	// Field reads on claim map and get() map.
	h.seed("claimmem/"+org+"/items/i1", map[string]any{"v": 1})
	h.check("claim member level ok", uid, map[string]any{"members": map[string]any{org: map[string]any{"level": minLevel}}}, http.MethodGet, "/v1/documents/claimmem/"+org+"/items/i1", nil, true)
	h.check("claim member level low", uid, map[string]any{"members": map[string]any{org: map[string]any{"level": minLevel - 1}}}, http.MethodGet, "/v1/documents/claimmem/"+org+"/items/i1", nil, false)
	h.check("claim member non-map", uid, map[string]any{"members": map[string]any{org: "bad"}}, http.MethodGet, "/v1/documents/claimmem/"+org+"/items/i1", nil, false)

	h.seed("projects/"+proj, map[string]any{"members": map[string]any{uid: map[string]any{"level": minLevel}}})
	h.seed("projects/p_low", map[string]any{"members": map[string]any{uid: map[string]any{"level": minLevel - 1}}})
	h.seed("getmem/"+proj+"/items/i1", map[string]any{"v": 1})
	h.seed("getmem/p_low/items/i1", map[string]any{"v": 1})
	h.check("get() member level ok", uid, nil, http.MethodGet, "/v1/documents/getmem/"+proj+"/items/i1", nil, true)
	h.check("get() member level low", uid, nil, http.MethodGet, "/v1/documents/getmem/p_low/items/i1", nil, false)
}

// TestRoleLookupMissingAndWrongTypes checks fail-closed behavior for missing
// keys and missing/non-map containers across ==, !=, !, and || isolation
// (never returning HTTP 400), and checks wrong-kind values for == vs !=.
func TestRoleLookupMissingAndWrongTypes(t *testing.T) {
	role := fmt.Sprintf("ed_%d", rand.IntN(9000)+1000)
	uid := fmt.Sprintf("u_%d", rand.IntN(9000)+1000)
	org := fmt.Sprintf("org_%d", rand.IntN(9000)+1000)

	ruleBody := fmt.Sprintf(`    match /doc/{id} {
      allow get: if resource.data.roles[request.auth.uid] == '%s';
      allow update: if resource.data.roles[request.auth.uid] != '%s';
      allow delete: if !(resource.data.roles[request.auth.uid] == '%s');
      allow create: if resource.data.roles[request.auth.uid] != '%s';
    }
    match /oriso/{id} {
      allow get: if resource.data.roles[request.auth.uid] == '%s' || resource.data.public == true;
    }
    match /claim/{orgId}/items/{id} {
      allow get: if request.auth.token.roles[orgId] == '%s';
      allow update: if request.auth.token.roles[orgId] != '%s';
      allow delete: if !(request.auth.token.roles[orgId] == '%s');
    }
    match /claimor/{orgId}/items/{id} {
      allow get: if request.auth.token.roles[orgId] == '%s' || resource.data.public == true;
    }
    match /fromget/{pid}/items/{id} {
      allow get: if get(/databases/$(database)/documents/projects/$(pid)).data.roles[request.auth.uid] == '%s';
      allow update: if get(/databases/$(database)/documents/projects/$(pid)).data.roles[request.auth.uid] != '%s';
      allow delete: if !(get(/databases/$(database)/documents/projects/$(pid)).data.roles[request.auth.uid] == '%s');
    }
    match /getmix/{pid}/items/{id} {
      allow get: if get(/databases/$(database)/documents/projects/$(pid)).data.active == true
                 && get(/databases/$(database)/documents/projects/$(pid)).data.roles[request.auth.uid] == '%s';
    }
    match /getor/{pid}/items/{id} {
      allow get: if get(/databases/$(database)/documents/projects/$(pid)).data.roles[request.auth.uid] == '%s' || resource.data.public == true;
    }
    match /projects/{pid} {
      allow get: if false;
    }`, role, role, role, role, role, role, role, role, role, role, role, role, role, role)

	h := newRoleLookupHarness(t, ruleBody)
	h.requireTranslated(false)

	badContainers := map[string]map[string]any{
		"missing_key":   {"roles": map[string]any{"other": role}},
		"missing_roles": {"x": 1},
		"list_roles":    {"roles": []any{role, uid}},
		"text_roles":    {"roles": role},
		"num_roles":     {"roles": 42},
		"bool_roles":    {"roles": true},
		"null_roles":    {"roles": nil},
	}
	for name, doc := range badContainers {
		h.seed("doc/"+name, doc)
		h.check("doc eq/"+name, uid, nil, http.MethodGet, "/v1/documents/doc/"+name, nil, false)
		h.check("doc ne/"+name, uid, nil, http.MethodPatch, "/v1/documents/doc/"+name+"?updateMask=x", map[string]any{"x": 1}, false)
		h.check("doc noteq/"+name, uid, nil, http.MethodDelete, "/v1/documents/doc/"+name, nil, false)

		pub := map[string]any{"public": true}
		priv := map[string]any{"public": false}
		for k, v := range doc {
			pub[k] = v
			priv[k] = v
		}
		h.seed("oriso/pub_"+name, pub)
		h.seed("oriso/priv_"+name, priv)
		h.check("oriso pub/"+name, uid, nil, http.MethodGet, "/v1/documents/oriso/pub_"+name, nil, true)
		h.check("oriso priv/"+name, uid, nil, http.MethodGet, "/v1/documents/oriso/priv_"+name, nil, false)
	}

	// Wrong-kind values when key IS present: == false, != true, !(==) true.
	wrongKinds := map[string]any{
		"int":   42,
		"float": 3.5,
		"bool":  true,
		"null":  nil,
		"list":  []any{role},
		"map":   map[string]any{"r": role},
	}
	for name, v := range wrongKinds {
		h.seed("doc/wk_"+name, map[string]any{"roles": map[string]any{uid: v}})
		h.check("doc wk eq/"+name, uid, nil, http.MethodGet, "/v1/documents/doc/wk_"+name, nil, false)
		h.check("doc wk ne/"+name, uid, nil, http.MethodPatch, "/v1/documents/doc/wk_"+name+"?updateMask=x", map[string]any{"x": 1}, true)
		h.check("doc wk noteq/"+name, uid, nil, http.MethodDelete, "/v1/documents/doc/wk_"+name, nil, true)
	}

	// Same checks for claim maps and || isolation.
	h.seed("claim/"+org+"/items/i1", map[string]any{"v": 1})
	h.seed("claimor/"+org+"/items/pub", map[string]any{"public": true})
	h.seed("claimor/"+org+"/items/priv", map[string]any{"public": false})
	for name, claims := range badContainers {
		h.check("claim eq/"+name, uid, claims, http.MethodGet, "/v1/documents/claim/"+org+"/items/i1", nil, false)
		h.check("claim ne/"+name, uid, claims, http.MethodPatch, "/v1/documents/claim/"+org+"/items/i1?updateMask=v", map[string]any{"v": 2}, false)
		h.check("claim noteq/"+name, uid, claims, http.MethodDelete, "/v1/documents/claim/"+org+"/items/i1", nil, false)
		h.check("claimor pub/"+name, uid, claims, http.MethodGet, "/v1/documents/claimor/"+org+"/items/pub", nil, true)
		h.check("claimor priv/"+name, uid, claims, http.MethodGet, "/v1/documents/claimor/"+org+"/items/priv", nil, false)
	}
	for name, v := range wrongKinds {
		c := map[string]any{"roles": map[string]any{org: v}}
		itemPath := "claim/" + org + "/items/wk_" + name
		h.seed(itemPath, map[string]any{"v": 1})
		h.check("claim wk eq/"+name, uid, c, http.MethodGet, "/v1/documents/"+itemPath, nil, false)
		h.check("claim wk ne/"+name, uid, c, http.MethodPatch, "/v1/documents/"+itemPath+"?updateMask=v", map[string]any{"v": 2}, true)
		h.check("claim wk noteq/"+name, uid, c, http.MethodDelete, "/v1/documents/"+itemPath, nil, true)
	}

	// Create where resource is null must deny even under !=.
	h.check("create with resource.data.roles[uid] != role denied", uid, nil, http.MethodPost, "/v1/documents/doc/new_null_res", map[string]any{"roles": map[string]any{uid: "other"}}, false)

	// get() doc combining a static field and a dynamic map field: non-map roles must deny (never 400).
	h.seed("projects/mix_ok", map[string]any{"active": true, "roles": map[string]any{uid: role}})
	h.seed("projects/mix_inactive", map[string]any{"active": false, "roles": map[string]any{uid: role}})
	h.seed("projects/mix_list", map[string]any{"active": true, "roles": []any{role}})
	h.seed("projects/mix_text", map[string]any{"active": true, "roles": role})
	h.seed("getmix/mix_ok/items/i1", map[string]any{"v": 1})
	h.seed("getmix/mix_inactive/items/i1", map[string]any{"v": 1})
	h.seed("getmix/mix_list/items/i1", map[string]any{"v": 1})
	h.seed("getmix/mix_text/items/i1", map[string]any{"v": 1})
	h.check("getmix ok", uid, nil, http.MethodGet, "/v1/documents/getmix/mix_ok/items/i1", nil, true)
	h.check("getmix inactive", uid, nil, http.MethodGet, "/v1/documents/getmix/mix_inactive/items/i1", nil, false)
	h.check("getmix list roles denied without 400", uid, nil, http.MethodGet, "/v1/documents/getmix/mix_list/items/i1", nil, false)
	h.check("getmix text roles denied without 400", uid, nil, http.MethodGet, "/v1/documents/getmix/mix_text/items/i1", nil, false)

	// Same checks for get() maps (especially non-map roles in looked-up doc must never 400!).
	for name, doc := range badContainers {
		h.seed("projects/"+name, doc)
		h.seed("fromget/"+name+"/items/i1", map[string]any{"v": 1})
		h.seed("getor/"+name+"/items/pub", map[string]any{"public": true})
		h.seed("getor/"+name+"/items/priv", map[string]any{"public": false})
		h.check("get eq/"+name, uid, nil, http.MethodGet, "/v1/documents/fromget/"+name+"/items/i1", nil, false)
		h.check("get ne/"+name, uid, nil, http.MethodPatch, "/v1/documents/fromget/"+name+"/items/i1?updateMask=v", map[string]any{"v": 2}, false)
		h.check("get noteq/"+name, uid, nil, http.MethodDelete, "/v1/documents/fromget/"+name+"/items/i1", nil, false)
		h.check("getor pub/"+name, uid, nil, http.MethodGet, "/v1/documents/getor/"+name+"/items/pub", nil, true)
		h.check("getor priv/"+name, uid, nil, http.MethodGet, "/v1/documents/getor/"+name+"/items/priv", nil, false)
	}
	for name, v := range wrongKinds {
		pid := "wk_" + name
		h.seed("projects/"+pid, map[string]any{"roles": map[string]any{uid: v}})
		h.seed("fromget/"+pid+"/items/i1", map[string]any{"v": 1})
		h.check("get wk eq/"+name, uid, nil, http.MethodGet, "/v1/documents/fromget/"+pid+"/items/i1", nil, false)
		h.check("get wk ne/"+name, uid, nil, http.MethodPatch, "/v1/documents/fromget/"+pid+"/items/i1?updateMask=v", map[string]any{"v": 2}, true)
		h.check("get wk noteq/"+name, uid, nil, http.MethodDelete, "/v1/documents/fromget/"+pid+"/items/i1", nil, true)
	}
}

// TestRoleLookupDottedKeys verifies that a key containing dots (such as a.b)
// is treated as one literal map key and never walks nested field b inside a,
// across all map sources, key sources, map.get defaults, and nested field reads.
func TestRoleLookupDottedKeys(t *testing.T) {
	roleEd := fmt.Sprintf("ed_%d", rand.IntN(9000)+1000)
	roleVw := fmt.Sprintf("vw_%d", rand.IntN(9000)+1000)
	roleDef := fmt.Sprintf("def_%d", rand.IntN(9000)+1000)
	p1 := fmt.Sprintf("a%d", rand.IntN(900)+100)
	p2 := fmt.Sprintf("b%d", rand.IntN(900)+100)
	dotKey := p1 + "." + p2

	ruleBody := fmt.Sprintf(`    match /doc/{id} {
      allow get: if resource.data.roles[request.auth.uid] == '%s';
      allow update: if resource.data.roles[request.auth.uid] != '%s';
      allow delete: if resource.data.roles.get(request.auth.uid, '%s') == '%s';
      allow create: if request.resource.data.roles[request.auth.uid] == '%s';
    }
    match /mem/{id} {
      allow get: if resource.data.members[request.auth.uid].level >= 2;
    }
    match /claim/{orgId}/items/{id} {
      allow get: if request.auth.token.roles[orgId] == '%s';
    }
    match /fieldkey/{id} {
      allow get: if resource.data.roles[resource.data.keyName] == '%s';
    }
    match /fromget/{pid}/items/{id} {
      allow get: if get(/databases/$(database)/documents/projects/$(pid)).data.roles[request.auth.token.email] == '%s';
    }
    match /projects/{pid} {
      allow get: if false;
    }`, roleEd, roleEd, roleDef, roleDef, roleEd, roleEd, roleEd, roleEd)

	h := newRoleLookupHarness(t, ruleBody)
	h.requireTranslated(false)

	// Document roles map: nested trap vs literal dotted key vs both.
	h.seed("doc/trap", map[string]any{"roles": map[string]any{p1: map[string]any{p2: roleEd}}})
	h.seed("doc/lit", map[string]any{"roles": map[string]any{dotKey: roleEd}})
	h.seed("doc/both", map[string]any{"roles": map[string]any{p1: map[string]any{p2: roleEd}, dotKey: roleVw}})

	h.check("doc trap eq denied", dotKey, nil, http.MethodGet, "/v1/documents/doc/trap", nil, false)
	h.check("doc trap ne denied", dotKey, nil, http.MethodPatch, "/v1/documents/doc/trap?updateMask=x", map[string]any{"x": 1}, false)
	h.check("doc trap getdef uses default", dotKey, nil, http.MethodDelete, "/v1/documents/doc/trap", nil, true)
	h.check("doc lit eq allowed", dotKey, nil, http.MethodGet, "/v1/documents/doc/lit", nil, true)
	h.check("doc lit ne denied", dotKey, nil, http.MethodPatch, "/v1/documents/doc/lit?updateMask=x", map[string]any{"x": 1}, false)
	h.check("doc both eq ed denied", dotKey, nil, http.MethodGet, "/v1/documents/doc/both", nil, false)
	h.check("doc both ne ed allowed", dotKey, nil, http.MethodPatch, "/v1/documents/doc/both?updateMask=x", map[string]any{"x": 1}, true)

	// Proposed document on create.
	h.check("create trap denied", dotKey, nil, http.MethodPost, "/v1/documents/doc/new_trap", map[string]any{"roles": map[string]any{p1: map[string]any{p2: roleEd}}}, false)
	h.check("create lit allowed", dotKey, nil, http.MethodPost, "/v1/documents/doc/new_lit", map[string]any{"roles": map[string]any{dotKey: roleEd}}, true)

	// Nested field read after dotted key.
	h.seed("mem/trap", map[string]any{"members": map[string]any{p1: map[string]any{p2: map[string]any{"level": 5}}}})
	h.seed("mem/lit", map[string]any{"members": map[string]any{dotKey: map[string]any{"level": 5}}})
	h.seed("mem/both", map[string]any{"members": map[string]any{p1: map[string]any{p2: map[string]any{"level": 5}}, dotKey: map[string]any{"level": 1}}})
	h.check("mem trap denied", dotKey, nil, http.MethodGet, "/v1/documents/mem/trap", nil, false)
	h.check("mem lit allowed", dotKey, nil, http.MethodGet, "/v1/documents/mem/lit", nil, true)
	h.check("mem both uses literal low level", dotKey, nil, http.MethodGet, "/v1/documents/mem/both", nil, false)

	// Claim map + dotted path wildcard.
	h.seed("claim/"+dotKey+"/items/i1", map[string]any{"v": 1})
	h.check("claim trap denied", "u1", map[string]any{"roles": map[string]any{p1: map[string]any{p2: roleEd}}}, http.MethodGet, "/v1/documents/claim/"+dotKey+"/items/i1", nil, false)
	h.check("claim lit allowed", "u1", map[string]any{"roles": map[string]any{dotKey: roleEd}}, http.MethodGet, "/v1/documents/claim/"+dotKey+"/items/i1", nil, true)

	// Dotted key coming from a document text field.
	h.seed("fieldkey/trap", map[string]any{"keyName": dotKey, "roles": map[string]any{p1: map[string]any{p2: roleEd}}})
	h.seed("fieldkey/lit", map[string]any{"keyName": dotKey, "roles": map[string]any{dotKey: roleEd}})
	h.check("fieldkey trap denied", "u1", nil, http.MethodGet, "/v1/documents/fieldkey/trap", nil, false)
	h.check("fieldkey lit allowed", "u1", nil, http.MethodGet, "/v1/documents/fieldkey/lit", nil, true)

	// Dotted key coming from a claim (like an email) into a get() document map.
	email := dotKey + "@example.com"
	h.seed("projects/p_trap", map[string]any{"roles": map[string]any{p1: map[string]any{p2 + "@example": map[string]any{"com": roleEd}}}})
	h.seed("projects/p_lit", map[string]any{"roles": map[string]any{email: roleEd}})
	h.seed("fromget/p_trap/items/i1", map[string]any{"v": 1})
	h.seed("fromget/p_lit/items/i1", map[string]any{"v": 1})
	h.check("get email trap denied", "u1", map[string]any{"email": email}, http.MethodGet, "/v1/documents/fromget/p_trap/items/i1", nil, false)
	h.check("get email lit allowed", "u1", map[string]any{"email": email}, http.MethodGet, "/v1/documents/fromget/p_lit/items/i1", nil, true)
}

// TestRoleLookupListQueries checks that list queries whose rules depend on a
// dynamic map lookup either return only documents the rule allows (never
// leaking missing-key, non-map, wrong-role, or dotted-key trap documents) or
// are refused with 403, while get under allow read and unrelated list queries
// continue to work.
func TestRoleLookupListQueries(t *testing.T) {
	roleEd := fmt.Sprintf("ed_%d", rand.IntN(9000)+1000)
	roleBan := fmt.Sprintf("ban_%d", rand.IntN(9000)+1000)
	uid := fmt.Sprintf("u_%d", rand.IntN(9000)+1000)
	otherUID := fmt.Sprintf("o_%d", rand.IntN(9000)+1000)
	p1 := fmt.Sprintf("a%d", rand.IntN(900)+100)
	p2 := fmt.Sprintf("b%d", rand.IntN(900)+100)
	dotUID := p1 + "." + p2
	org := fmt.Sprintf("org_%d", rand.IntN(9000)+1000)

	ruleBody := fmt.Sprintf(`    match /docs/{id} {
      allow read: if resource.data.roles[request.auth.uid] == '%s';
    }
    match /notban/{id} {
      allow list: if resource.data.roles[request.auth.uid] != '%s';
    }
    match /members/{id} {
      allow list: if resource.data.members[request.auth.uid].level >= 2;
    }
    match /withpub/{id} {
      allow list: if resource.data.roles[request.auth.uid] == '%s' || resource.data.public == true;
    }
    match /orgs/{orgId}/notes/{id} {
      allow list: if request.auth.token.roles[orgId] == '%s';
    }
    match /open/{id} {
      allow list: if resource.data.open == true;
    }`, roleEd, roleBan, roleEd, roleEd)

	h := newRoleLookupHarness(t, ruleBody)
	h.requireTranslated(true)

	// 1. docs: allow read with roles[uid] == roleEd
	h.seed("docs/allow", map[string]any{"roles": map[string]any{uid: roleEd}})
	h.seed("docs/viewer", map[string]any{"roles": map[string]any{uid: "viewer"}})
	h.seed("docs/miss", map[string]any{"roles": map[string]any{otherUID: roleEd}})
	h.seed("docs/noroles", map[string]any{"x": 1})
	h.seed("docs/listroles", map[string]any{"roles": []any{roleEd, uid}})
	h.seed("docs/textroles", map[string]any{"roles": roleEd})
	h.seed("docs/numval", map[string]any{"roles": map[string]any{uid: 7}})
	h.seed("docs/nullval", map[string]any{"roles": map[string]any{uid: nil}})
	h.seed("docs/dot_trap", map[string]any{"roles": map[string]any{p1: map[string]any{p2: roleEd}}})
	h.seed("docs/dot_ok", map[string]any{"roles": map[string]any{dotUID: roleEd}})

	// Single-doc get under allow read must still work.
	h.check("get docs/allow", uid, nil, http.MethodGet, "/v1/documents/docs/allow", nil, true)
	h.check("get docs/viewer", uid, nil, http.MethodGet, "/v1/documents/docs/viewer", nil, false)
	h.check("get docs/dot_trap", dotUID, nil, http.MethodGet, "/v1/documents/docs/dot_trap", nil, false)
	h.check("get docs/dot_ok", dotUID, nil, http.MethodGet, "/v1/documents/docs/dot_ok", nil, true)

	// List on docs: either 403 or 200 with ONLY allowed docs.
	checkAllowedOrDenied := func(label, who string, claims map[string]any, coll string, allowed []string) {
		t.Helper()
		status, paths, body := h.queryDocs(label, who, claims, coll)
		switch status {
		case http.StatusForbidden:
			return
		case http.StatusOK:
			allowedSet := map[string]bool{}
			for _, p := range allowed {
				allowedSet[p] = true
			}
			for _, got := range paths {
				if !allowedSet[got] {
					t.Fatalf("%s: list leaked disallowed document %q (got %v, allowed subset of %v)", label, got, paths, allowed)
				}
			}
			if !slices.Equal(paths, allowed) {
				// If a filter ran for a pure rule, ensure no disallowed docs were returned;
				// partial omission (e.g. || sibling) may return a strict subset, checked separately.
				t.Fatalf("%s: list returned %v, want %v (or 403)", label, paths, allowed)
			}
		default:
			t.Fatalf("%s: unexpected status %d %s (want 200 or 403)", label, status, body)
		}
	}

	checkAllowedOrDenied("list docs as uid", uid, nil, "docs", []string{"docs/allow"})
	checkAllowedOrDenied("list docs as dotUID", dotUID, nil, "docs", []string{"docs/dot_ok"})
	checkAllowedOrDenied("list docs as guest", "", nil, "docs", []string{})

	// 2. notban: roles[uid] != roleBan
	h.seed("notban/ok", map[string]any{"roles": map[string]any{uid: "ok"}})
	h.seed("notban/num", map[string]any{"roles": map[string]any{uid: 9}})
	h.seed("notban/ban", map[string]any{"roles": map[string]any{uid: roleBan}})
	h.seed("notban/miss", map[string]any{"roles": map[string]any{otherUID: "ok"}})
	h.seed("notban/noroles", map[string]any{"x": 1})
	h.seed("notban/listroles", map[string]any{"roles": []any{"ok"}})
	h.seed("notban/dot_trap", map[string]any{"roles": map[string]any{p1: map[string]any{p2: "ok"}}})
	checkAllowedOrDenied("list notban as uid", uid, nil, "notban", []string{"notban/num", "notban/ok"})
	checkAllowedOrDenied("list notban as dotUID", dotUID, nil, "notban", []string{})

	// 3. members: members[uid].level >= 2
	h.seed("members/hi", map[string]any{"members": map[string]any{uid: map[string]any{"level": 3}}})
	h.seed("members/lo", map[string]any{"members": map[string]any{uid: map[string]any{"level": 1}}})
	h.seed("members/miss", map[string]any{"members": map[string]any{otherUID: map[string]any{"level": 5}}})
	h.seed("members/nonmap", map[string]any{"members": map[string]any{uid: 5}})
	checkAllowedOrDenied("list members as uid", uid, nil, "members", []string{"members/hi"})

	// 4. withpub: roles[uid] == roleEd || public == true (must never leak private non-editor doc!)
	h.seed("withpub/pub", map[string]any{"public": true})
	h.seed("withpub/priv_ed", map[string]any{"public": false, "roles": map[string]any{uid: roleEd}})
	h.seed("withpub/priv_other", map[string]any{"public": false, "roles": map[string]any{otherUID: roleEd}})
	status, paths, body := h.queryDocs("list withpub as uid", uid, nil, "withpub")
	switch status {
	case http.StatusForbidden:
	case http.StatusOK:
		for _, p := range paths {
			if p != "withpub/pub" && p != "withpub/priv_ed" {
				t.Fatalf("list withpub leaked disallowed doc %q (got %v)", p, paths)
			}
		}
	default:
		t.Fatalf("list withpub: unexpected status %d %s", status, body)
	}

	// 5. Claim-based list query with path param: unauthorized caller must never see docs.
	h.seed("orgs/"+org+"/notes/n1", map[string]any{"v": 1})
	h.seed("orgs/"+dotUID+"/notes/n1", map[string]any{"v": 1})
	checkAllowedOrDenied("list org notes as editor claim", uid, map[string]any{"roles": map[string]any{org: roleEd}}, "orgs/"+org+"/notes", []string{"orgs/" + org + "/notes/n1"})
	checkAllowedOrDenied("list org notes as viewer claim", uid, map[string]any{"roles": map[string]any{org: "viewer"}}, "orgs/"+org+"/notes", []string{})
	checkAllowedOrDenied("list org notes with dotted trap claim", uid, map[string]any{"roles": map[string]any{p1: map[string]any{p2: roleEd}}}, "orgs/"+dotUID+"/notes", []string{})

	// 6. Unrelated list query in the same ruleset must still return matching docs.
	h.seed("open/y", map[string]any{"open": true})
	h.seed("open/n", map[string]any{"open": false})
	status, paths, body = h.queryDocs("list open", uid, nil, "open")
	if status != http.StatusOK || !slices.Equal(paths, []string{"open/y"}) {
		t.Fatalf("unrelated list query: HTTP %d %v (body %s), want 200 [open/y]", status, paths, body)
	}
}
