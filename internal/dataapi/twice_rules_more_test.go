package dataapi

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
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
	"github.com/ns-consult/flyerbase/internal/testenv"
)

const twiceMain = "get(/databases/$(database)/documents/cfg/main).data.tags"

// twiceSource is a place that a rule reads a list from, and the request that
// puts a list there.
type twiceSource struct {
	name, method, list string
	ask                func(vals []any) FirestoreCase
}

func twiceSources() []twiceSource {
	return []twiceSource{
		{"new document", "create", "request.resource.data.tags", func(vals []any) FirestoreCase {
			return FirestoreCase{UID: "alice", Writes: []FirestoreWrite{{Op: "create", Path: "items/i", Data: map[string]any{"tags": vals}}}}
		}},
		{"stored document", "get", "resource.data.tags", func(vals []any) FirestoreCase {
			return FirestoreCase{UID: "alice", Documents: map[string]map[string]any{"items/i": {"tags": vals}}, Get: "items/i"}
		}},
		{"get()", "get", twiceMain, func(vals []any) FirestoreCase {
			return FirestoreCase{UID: "alice", Documents: map[string]map[string]any{"items/i": {"ok": true}, "cfg/main": {"tags": vals}}, Get: "items/i"}
		}},
	}
}

func (s twiceSource) rule(t *testing.T, format string) twiceImported {
	t.Helper()
	imp := twiceLoadRules(t, "match /items/{id} { allow "+s.method+": if "+strings.ReplaceAll(format, "LIST", s.list)+"; }")
	imp.requireTranslated(t)
	return imp
}

// TestTwiceLongLists counts all of a list, however long it is and wherever in
// it something is said twice.
func TestTwiceLongLists(t *testing.T) {
	rng := rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
	for _, s := range twiceSources() {
		unique := s.rule(t, "LIST.size() == LIST.toSet().size()")
		for _, n := range []int{9, 11, 12 + rng.IntN(40), 101 + rng.IntN(100), 1001 + rng.IntN(500)} {
			vals := make([]any, n)
			for i := range vals {
				vals[i] = fmt.Sprintf("%s-%d", twiceRandWord(rng), i)
			}
			if !unique.ask(t, s.ask(vals)) {
				t.Errorf("%s: a list of %d different texts was refused", s.name, n)
			}
			// The last two, the first and the last, and any other two.
			i := rng.IntN(n - 1)
			for _, pair := range [][2]int{{n - 2, n - 1}, {0, n - 1}, {i, i + 1 + rng.IntN(n-1-i)}} {
				twice := slices.Clone(vals)
				twice[pair[1]] = twice[pair[0]]
				if unique.ask(t, s.ask(twice)) {
					t.Errorf("%s: a list of %d texts was allowed although number %d is number %d again", s.name, n, pair[1]+1, pair[0]+1)
				}
			}
			// n different ones and some of them again, against a number.
			again := append(slices.Clone(vals), vals[n-1], vals[0], vals[n/2], vals[n-1])
			for d, want := range map[int]bool{-1: false, 0: true, 1: false} {
				if got := s.rule(t, fmt.Sprintf("LIST.toSet().size() == %d", n+d)).ask(t, s.ask(again)); got != want {
					t.Errorf("%s: %d different texts in a list of %d: toSet().size() == %d is %v", s.name, n, len(again), n+d, got)
				}
			}
		}
	}
}

// TestTwiceValuesThatLookAlike has values that are easily taken for one
// another, and values that are one although they are written differently.
func TestTwiceValuesThatLookAlike(t *testing.T) {
	rng := rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
	w := twiceRandWord(rng)
	at := twiceAt.Add(time.Duration(rng.Int64N(int64(1000 * time.Hour)))).Truncate(time.Millisecond)
	text := at.Format(time.RFC3339Nano)
	long := strings.Repeat(w, 200)
	cases := []struct {
		name string
		vals []any
		want int
	}{
		{"a time and its text", []any{at, text}, 2},
		{"the text of a time and the time", []any{text, at}, 2},
		{"a time and its text in lists", []any{[]any{at}, []any{text}}, 2},
		{"a time and its text in maps", []any{map[string]any{"at": at}, map[string]any{"at": text}}, 2},
		{"a time and its seconds", []any{at, at.Unix()}, 2},
		{"two times a millisecond apart", []any{at, at.Add(time.Millisecond)}, 2},
		{"one moment twice", []any{at, at}, 1},
		{"one moment in two time zones", []any{at, at.In(time.FixedZone("", 2*3600))}, 1},
		{"other case", []any{"Admin" + w, "admin" + w}, 2},
		{"other case in lists", []any{[]any{"Admin" + w}, []any{"admin" + w}}, 2},
		{"other case in map keys", []any{map[string]any{"Admin": w}, map[string]any{"admin": w}}, 2},
		{"a space at the end", []any{w, w + " "}, 2},
		{"a space in front", []any{w, " " + w}, 2},
		{"one accent written in two ways", []any{w + "\u00e9", w + "e\u0301"}, 2},
		{"long texts with another end", []any{long + "a", long + "b"}, 2},
		{"long texts with another start", []any{"a" + long, "b" + long}, 2},
		{"long texts that are the same", []any{long, long}, 1},
		{"numbers written as text", []any{"1", "1.0", "01"}, 3},
		{"an empty list, an empty map, null and no text", []any{[]any{}, map[string]any{}, nil, ""}, 4},
		{"a list and its only item", []any{[]any{w}, w}, 2},
		{"a list in a list", []any{[]any{w}, []any{[]any{w}}}, 2},
		{"1 and 1.0 in lists", []any{[]any{int64(1)}, []any{float64(1)}}, 1},
		{"1 and 1.0 in maps", []any{map[string]any{"n": int64(1)}, map[string]any{"n": float64(1)}}, 1},
		{"a map with one key more", []any{map[string]any{"a": w}, map[string]any{"a": w, "b": nil}}, 2},
		{"opposite numbers", []any{int64(7), int64(-7)}, 2},
		{"close fractions", []any{0.3, 0.30000000000000004}, 2},
	}
	for _, s := range twiceSources() {
		unique := s.rule(t, "LIST.size() == LIST.toSet().size()")
		count := map[int]twiceImported{}
		for n := 1; n <= 4; n++ {
			count[n] = s.rule(t, fmt.Sprintf("LIST.toSet().size() == %d", n))
		}
		for _, tc := range cases {
			if got := unique.ask(t, s.ask(tc.vals)); got != (len(tc.vals) == tc.want) {
				t.Errorf("%s: %s: size() == toSet().size() is %v, but %d of %d values are different", s.name, tc.name, got, tc.want, len(tc.vals))
			}
			for n, imp := range count {
				if got := imp.ask(t, s.ask(tc.vals)); got != (n == tc.want) {
					t.Errorf("%s: %s: toSet().size() == %d is %v, want %d different values", s.name, tc.name, n, got, tc.want)
				}
			}
		}
	}
}

// TestTwiceNothingIsSkipped has values that may be hard to count: not-a-number
// and bytes. A list with one may be refused, but the value is never treated as
// if it weren't there, or as if it were another.
func TestTwiceNothingIsSkipped(t *testing.T) {
	rng := rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
	w := twiceRandWord(rng)
	nan := math.NaN()
	for _, s := range twiceSources() {
		one := s.rule(t, "LIST.toSet().size() == 1")
		few := s.rule(t, "LIST.toSet().size() <= 1")
		unique := s.rule(t, "LIST.size() == LIST.toSet().size()")
		if !one.ask(t, s.ask([]any{w, w})) || !few.ask(t, s.ask([]any{w, w})) {
			t.Errorf("%s: a list with one text twice has one different value, and the rule that asks for it refused", s.name)
		}
		for name, vals := range map[string][]any{
			"not-a-number after a text":     {w, nan},
			"not-a-number before a text":    {nan, w},
			"not-a-number and its text":     {nan, "NaN"},
			"not-a-number and null":         {nan, nil},
			"not-a-number and 0":            {nan, int64(0)},
			"a list with not-a-number":      {w, []any{nan}},
			"a map with not-a-number":       {w, map[string]any{"n": nan}},
			"bytes and their base64":        {[]byte("fly" + w[:3]), "Zmx5" + "d"},
			"bytes and the text they spell": {[]byte(w), w},
		} {
			if one.ask(t, s.ask(vals)) || few.ask(t, s.ask(vals)) {
				t.Errorf("%s: %s: two different values were counted as one or fewer", s.name, name)
			}
		}
		for name, vals := range map[string][]any{
			"not-a-number": {w, w, nan},
			"bytes":        {w, []byte(w), w},
		} {
			if unique.ask(t, s.ask(vals)) {
				t.Errorf("%s: a list that says a text twice was allowed because it has %s too", s.name, name)
			}
		}
		if one.ask(t, s.ask([]any{[]byte(w + "a"), []byte(w + "b")})) {
			t.Errorf("%s: two different byte values were counted as one", s.name)
		}
	}
}

// TestTwiceEachListHasItsOwnCount asks for many lists at once: two fields of
// the new document, of the stored one and of two that get() reads. What comes
// out is compared with a small evaluator.
func TestTwiceEachListHasItsOwnCount(t *testing.T) {
	rng := rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
	words := []any{twiceRandWord(rng), twiceRandWord(rng), twiceRandWord(rng), twiceRandWord(rng)}
	fields := []string{"a_" + twiceRandWord(rng), "b_" + twiceRandWord(rng)}
	docs := []struct{ path, expr string }{
		{"new", "request.resource.data."},
		{"items/i", "resource.data."},
		{"cfg/one", "get(/databases/$(database)/documents/cfg/one).data."},
		{"cfg/two", "get(/databases/$(database)/documents/cfg/two).data."},
	}
	type state map[string]map[string]any
	type term struct {
		text string
		val  func(state) int
	}
	distinct := func() term {
		d, f := docs[rng.IntN(len(docs))], fields[rng.IntN(2)]
		return term{d.expr + f + ".toSet().size()", func(s state) int {
			seen := map[any]bool{}
			for _, v := range s[d.path][f].([]any) {
				seen[v] = true
			}
			return len(seen)
		}}
	}
	other := func() term {
		switch rng.IntN(3) {
		case 0:
			d, f := docs[rng.IntN(2)], fields[rng.IntN(2)]
			return term{d.expr + f + ".size()", func(s state) int { return len(s[d.path][f].([]any)) }}
		case 1:
			n := rng.IntN(5)
			return term{fmt.Sprint(n), func(state) int { return n }}
		}
		return distinct()
	}
	ops := []string{"==", "!=", "<", "<=", ">", ">="}
	type cond struct {
		text string
		ok   func(state) bool
	}
	var tree func(depth int) cond
	tree = func(depth int) cond {
		if depth == 0 {
			x, y, op := distinct(), other(), ops[rng.IntN(6)]
			if rng.IntN(2) == 0 {
				x, y = y, x
			}
			return cond{x.text + " " + op + " " + y.text, func(s state) bool { return twiceCmpInt(x.val(s), y.val(s), op) }}
		}
		x := tree(depth - 1)
		switch rng.IntN(3) {
		case 0:
			return cond{"!(" + x.text + ")", func(s state) bool { return !x.ok(s) }}
		case 1:
			y := tree(depth - 1)
			return cond{"(" + x.text + ") && (" + y.text + ")", func(s state) bool { return x.ok(s) && y.ok(s) }}
		}
		y := tree(depth - 1)
		return cond{"(" + x.text + ") || (" + y.text + ")", func(s state) bool { return x.ok(s) || y.ok(s) }}
	}
	for range 40 {
		c := tree(rng.IntN(3))
		imp := twiceLoadRules(t, "match /items/{id} { allow update: if "+c.text+"; }")
		imp.requireTranslated(t)
		for range 8 {
			s := state{}
			for _, d := range docs {
				s[d.path] = map[string]any{}
				for _, f := range fields {
					vals := make([]any, rng.IntN(5))
					for i := range vals {
						vals[i] = words[rng.IntN(len(words))]
					}
					s[d.path][f] = vals
				}
			}
			before := maps.Clone(s)
			delete(before, "new")
			got := imp.ask(t, FirestoreCase{UID: "alice", Documents: before, Writes: []FirestoreWrite{{Op: "set", Path: "items/i", Data: s["new"]}}})
			if want := c.ok(s); got != want {
				t.Fatalf("%s\nis %v, want %v, with\n%v", c.text, got, want, s)
			}
		}
	}
}

// TestTwiceFieldNamedLikeACount has fields whose names look like something
// that the import could call the count of another field.
func TestTwiceFieldNamedLikeACount(t *testing.T) {
	rng := rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
	w := twiceRandWord(rng)
	f := "f" + w
	for _, name := range []string{"set:" + f, "toSet:" + f, "unique:" + f, "distinct:" + f, f + ".toSet", f + ".toSet()", f + ":set", f + "_set", f + "#", "__doc__" + f} {
		for _, s := range []struct{ method, doc string }{{"create", "request.resource.data"}, {"get", "resource.data"}} {
			imp := twiceLoadRules(t, fmt.Sprintf("match /items/{id} { allow %s: if %s['%s'].size() == 3 && %s['%s'].toSet().size() == 1 && %s.%s.toSet().size() == 2; }",
				s.method, s.doc, name, s.doc, name, s.doc, f))
			imp.requireTranslated(t)
			ask := func(named, plain []any) bool {
				doc := map[string]any{name: named, f: plain}
				c := FirestoreCase{UID: "alice", Documents: map[string]map[string]any{"items/i": doc}, Get: "items/i"}
				if s.method == "create" {
					c = FirestoreCase{UID: "alice", Writes: []FirestoreWrite{{Op: "create", Path: "items/i", Data: doc}}}
				}
				return imp.ask(t, c)
			}
			if !ask([]any{w, w, w}, []any{w, "x", w, w}) {
				t.Errorf("%s: %q has one text three times and %q two different ones, and the rule that asks for that refused", s.doc, name, f)
			}
			if ask([]any{w, w, w}, []any{w, w, w}) || ask([]any{w, w}, []any{w, "x"}) || ask([]any{w, "x", w}, []any{w, "x"}) {
				t.Errorf("%s: the counts of %q and %q were mixed up", s.doc, name, f)
			}
		}
	}
}

// twiceProjection is a database that has nothing but some documents: enough
// for projection.RulesLoader.
type twiceProjection struct {
	mu   sync.Mutex
	docs map[string]map[string]any
}

func (p *twiceProjection) put(path string, doc map[string]any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.docs[path] = doc
}

func (p *twiceProjection) pool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go p.serve(c)
		}
	}()
	cfg, err := pgxpool.ParseConfig("postgres://u@" + ln.Addr().String() + "/x?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func (p *twiceProjection) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	b := pgproto3.NewBackend(c, c)
	if _, err := b.ReceiveStartupMessage(); err != nil {
		return
	}
	b.Send(&pgproto3.AuthenticationOk{})
	b.Send(&pgproto3.ParameterStatus{Name: "standard_conforming_strings", Value: "on"})
	b.Send(&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"})
	b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	for b.Flush() == nil {
		m, err := b.Receive()
		if err != nil {
			return
		}
		q, ok := m.(*pgproto3.Query)
		if !ok {
			return
		}
		p.answer(b, q.String)
		b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	}
}

// answer sends the columns that the query asks for, of the document whose
// path is in it.
func (p *twiceProjection) answer(b *pgproto3.Backend, sql string) {
	flat := strings.Join(strings.Fields(sql), " ")
	list, _, ok := strings.Cut(strings.TrimPrefix(flat, "SELECT "), " FROM documents")
	if !ok {
		b.Send(&pgproto3.EmptyQueryResponse{})
		return
	}
	names := strings.Split(list, ", ")
	oids := map[string]uint32{"path": 25, "data": 3802, "seq": 20, "deleted": 16, "create_time": 1184, "update_time": 1184, "types": 3802}
	var row pgproto3.RowDescription
	for _, n := range names {
		row.Fields = append(row.Fields, pgproto3.FieldDescription{Name: []byte(n), DataTypeOID: oids[n], DataTypeSize: -1, TypeModifier: -1})
	}
	b.Send(&row)
	p.mu.Lock()
	defer p.mu.Unlock()
	for path, doc := range p.docs {
		if !strings.Contains(flat, "'"+path+"'") {
			continue
		}
		data, _ := json.Marshal(doc)
		have := map[string][]byte{"path": []byte(path), "data": data, "seq": []byte("1"), "deleted": []byte("f"),
			"create_time": []byte("2026-12-29 12:00:00+00"), "update_time": []byte("2026-12-29 12:00:00+00")}
		var vals pgproto3.DataRow
		for _, n := range names {
			vals.Values = append(vals.Values, have[n])
		}
		b.Send(&vals)
	}
	b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
}

// TestTwiceThroughTheRulesService runs the two services as they run in an
// environment: the Data API asks the rules service over HTTP, and that one
// reads what get() finds from the projection, with projection.RulesLoader.
func TestTwiceThroughTheRulesService(t *testing.T) {
	rng := rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
	a, b := twiceRandWord(rng), twiceRandWord(rng)
	f := "f" + twiceRandWord(rng)
	list := "get(/databases/$(database)/documents/cfg/$(request.resource.data.cfg)).data." + f
	imp := twiceLoadRules(t,
		"match /cfg/{id} { allow create: if true; }",
		"match /items/{id} {",
		"  allow create: if "+list+".size() == "+list+".toSet().size() && request.resource.data.tags.size() == request.resource.data.tags.toSet().size();",
		"  allow delete: if resource.data.tags.toSet().size() == 2;",
		"}",
		"match /pairs/{id} { allow create: if "+list+".toSet().size() == 2; }",
	)
	imp.requireTranslated(t)

	db := &twiceProjection{docs: map[string]map[string]any{}}
	cols := map[string]string{}
	for _, kv := range strings.Split(imp.m.EntitiesFlag(), ",") {
		if typ, coll, ok := strings.Cut(kv, "="); ok {
			cols[typ] = coll
		}
	}
	eng := rules.New(imp.rs)
	eng.Loader = projection.RulesLoader{Store: &projection.Store{Pool: db.pool(t)}, Collections: cols}
	service := httptest.NewServer(rules.Handler(eng))
	t.Cleanup(service.Close)

	_, js := testenv.NATS(t)
	l := &commitlog.Log{JS: js, Scope: scope}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	api := &API{Log: l, Source: "//test/twice", TrustPayloadHeader: true, Rules: &rules.Client{BaseURL: service.URL}, Firestore: imp.m}
	srv := httptest.NewServer(api.Handler())
	t.Cleanup(srv.Close)

	created := func(path string, doc map[string]any) bool {
		t.Helper()
		switch code := twiceHTTPJSON(t, srv.URL, "alice", http.MethodPut, "/v1/documents/"+path, doc); code {
		case http.StatusOK, http.StatusCreated:
			return true
		case http.StatusForbidden:
			return false
		default:
			t.Fatalf("PUT %s: status %d", path, code)
			return false
		}
	}
	n := 0
	for _, tc := range []struct {
		vals         []any
		unique, pair bool
	}{
		{[]any{a, b}, true, true},
		{[]any{a, a}, false, false},
		{[]any{a, b, a}, false, true},
		{[]any{b}, true, false},
		{[]any{}, true, false},
		{[]any{a, a, a, b, b}, false, true},
	} {
		n++
		cfg := fmt.Sprintf("c%d", n)
		if !created("cfg/"+cfg, map[string]any{f: tc.vals}) {
			t.Fatalf("cfg/%s was refused", cfg)
		}
		db.put("cfg/"+cfg, map[string]any{f: tc.vals})
		if got := created("items/"+cfg, map[string]any{"cfg": cfg, "tags": []any{a, b}}); got != tc.unique {
			t.Errorf("get() finds %v: size() == toSet().size() is %v", tc.vals, got)
		}
		if got := created("pairs/"+cfg, map[string]any{"cfg": cfg}); got != tc.pair {
			t.Errorf("get() finds %v: toSet().size() == 2 is %v", tc.vals, got)
		}
		if created("items/twice"+cfg, map[string]any{"cfg": cfg, "tags": []any{b, a, b}}) {
			t.Errorf("a new document that says something twice was allowed")
		}
	}
	if created("items/none", map[string]any{"cfg": "none", "tags": []any{a, b}}) || created("pairs/none", map[string]any{"cfg": "none"}) {
		t.Error("get() finds nothing, and the rule let the document in")
	}
	if code := twiceHTTPJSON(t, srv.URL, "alice", http.MethodDelete, "/v1/documents/items/c1", nil); code != http.StatusOK && code != http.StatusNoContent {
		t.Errorf("DELETE of a stored document with two different values: status %d", code)
	}
}
