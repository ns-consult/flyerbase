package dataapi

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/rules"
)

// groupedPG is a pretend Postgres as whereverQueryPG is, and it also keeps to
// the query's order, on at most one field that holds numbers, and to its
// cursor. An aggregation takes the first documents in that order.
type groupedPG struct{ docs []whereverQueryDoc }

var (
	groupedField  = regexp.MustCompile(`data #> *'\{([^}]*)\}'`)
	groupedValue  = regexp.MustCompile(`fb_rank\( *'([^']*)' *::jsonb`)
	groupedCursor = regexp.MustCompile(`path COLLATE "C" ([<>]=?) *'([^']*)' *::text`)
)

func (s groupedPG) store(t *testing.T) *projection.Store {
	t.Helper()
	cfg, err := pgxpool.ParseConfig("postgres://test@127.0.0.1/test?sslmode=disable&default_query_exec_mode=simple_protocol")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	cfg.ConnConfig.DialFunc = func(context.Context, string, string) (net.Conn, error) {
		client, peer := net.Pipe()
		wg.Go(func() { s.serve(peer) })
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
	return &projection.Store{Pool: pool}
}

func (s groupedPG) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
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
	be.Send(&pgproto3.AuthenticationOk{})
	be.Send(&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"})
	be.Send(&pgproto3.ParameterStatus{Name: "standard_conforming_strings", Value: "on"})
	be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	tx := byte('I')
	for {
		if be.Flush() != nil {
			return
		}
		m, err := be.Receive()
		if err != nil {
			return
		}
		q, ok := m.(*pgproto3.Query)
		if !ok {
			return
		}
		tx = s.answer(be, whereverPlain(strings.TrimSpace(q.String)), tx)
	}
}

func (s groupedPG) answer(be *pgproto3.Backend, q string, tx byte) byte {
	old := &whereverQueryPG{docs: s.docs, applied: uint64(len(s.docs))}
	aggregates := strings.HasPrefix(q, "WITH base AS")
	if !aggregates && !strings.Contains(q, "FROM documents") {
		return old.handleSQL(be, q, tx)
	}
	docs, plain, err := s.pick(q)
	if err != nil {
		be.Send(&pgproto3.ErrorResponse{Severity: "ERROR", Message: err.Error()})
		be.Send(&pgproto3.ReadyForQuery{TxStatus: tx})
		return tx
	}
	if aggregates {
		old.execAggregate(be, plain, docs, tx)
		return tx
	}
	_, _, extra, err := whereverParseSelect(q)
	if err != nil {
		extra = nil
	}
	fields := []pgproto3.FieldDescription{
		{Name: []byte("path"), DataTypeOID: 25, DataTypeSize: -1},
		{Name: []byte("data"), DataTypeOID: 3802, DataTypeSize: -1},
		{Name: []byte("seq"), DataTypeOID: 20, DataTypeSize: 8},
		{Name: []byte("create_time"), DataTypeOID: 1184, DataTypeSize: 8},
		{Name: []byte("update_time"), DataTypeOID: 1184, DataTypeSize: 8},
		{Name: []byte("types"), DataTypeOID: 3802, DataTypeSize: -1},
	}
	for range extra {
		fields = append(fields, pgproto3.FieldDescription{Name: []byte("ord"), DataTypeOID: 3802, DataTypeSize: -1})
	}
	be.Send(&pgproto3.RowDescription{Fields: fields})
	now := []byte("2026-12-29 12:00:00+00")
	for _, d := range docs {
		raw, _ := json.Marshal(d.Data)
		row := [][]byte{[]byte(d.Path), raw, []byte(strconv.FormatUint(d.Seq, 10)), now, now, nil}
		for _, f := range extra {
			v, _ := whereverLookupField(d.Data, f)
			b, _ := json.Marshal(v)
			row = append(row, b)
		}
		be.Send(&pgproto3.DataRow{Values: row})
	}
	be.Send(&pgproto3.CommandComplete{CommandTag: fmt.Appendf(nil, "SELECT %d", len(docs))})
	be.Send(&pgproto3.ReadyForQuery{TxStatus: tx})
	return tx
}

// pick finds the documents that q reads, in its order, and q without its
// order and limit.
func (s groupedPG) pick(q string) ([]whereverQueryDoc, string, error) {
	from := strings.Index(q, " WHERE ") + len(" WHERE ")
	end, rest := len(q), ""
	if i := strings.LastIndex(q, ")\nSELECT "); i >= 0 {
		end, rest = i, q[i:]
	}
	where, order, ordered := strings.Cut(q[from:end], " ORDER BY ")
	plain := q[:from] + where + rest
	parts := strings.Split(where, "\n  AND ")
	var cursor []string
	last := parts[len(parts)-1]
	if all := groupedCursor.FindAllStringSubmatch(last, -1); all != nil {
		cursor = all[len(all)-1]
		parts = parts[:len(parts)-1]
	}
	docs, err := whereverFilterDocs(s.docs, strings.Join(parts, " AND "))
	if err != nil || !ordered {
		return docs, plain, err
	}
	order, limit, _ := strings.Cut(order, " LIMIT ")
	field := groupedField.FindStringSubmatch(order)
	number := func(data map[string]any) float64 {
		if field == nil {
			return 0
		}
		f, _ := whereverToFloat(data[field[1]])
		return f
	}
	compare := func(a, b whereverQueryDoc) int {
		c := cmp.Or(cmp.Compare(number(a.Data), number(b.Data)), strings.Compare(a.Path, b.Path))
		if strings.Contains(order, " DESC") {
			return -c
		}
		return c
	}
	slices.SortFunc(docs, compare)
	if cursor != nil {
		at := whereverQueryDoc{Path: cursor[2]}
		if field != nil {
			v := groupedValue.FindStringSubmatch(last)
			if v == nil {
				return nil, "", fmt.Errorf("no value in the cursor of %s", q)
			}
			f, err := strconv.ParseFloat(v[1], 64)
			if err != nil {
				return nil, "", err
			}
			at.Data = map[string]any{field[1]: f}
		}
		docs = slices.DeleteFunc(docs, func(d whereverQueryDoc) bool {
			c := compare(d, at)
			return c < 0 || c == 0 && !strings.HasSuffix(cursor[1], "=")
		})
	}
	n, err := strconv.Atoi(strings.TrimSpace(limit))
	if err != nil {
		return nil, "", err
	}
	return docs[:min(n, len(docs))], plain, nil
}

type groupedRoundTripper func(*http.Request) (*http.Response, error)

func (f groupedRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// groupedRulesClient calls rules.Handler(engine) through rules.Client over an
// in-memory HTTP transport so every JSON wire round-trip runs without binding a
// local port.
func groupedRulesClient(engine *rules.Engine) *rules.Client {
	h := rules.Handler(engine)
	return &rules.Client{
		BaseURL: "http://rules.test",
		HTTP: &http.Client{Transport: groupedRoundTripper(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			return rec.Result(), nil
		})},
	}
}

// newGroupedFixture serves the documents under the rules as in production: the
// rules engine is another server, and the database keeps to a query's order.
func newGroupedFixture(t *testing.T, docs []whereverQueryDoc, ruleLines ...string) *whereverQueryFixture {
	t.Helper()
	f := newWhereverQueryFixture(t, nil, ruleLines...)
	engine, ok := f.api.Rules.(*rules.Engine)
	if !ok {
		t.Fatalf("the rules are a %T", f.api.Rules)
	}
	f.api.Rules = groupedRulesClient(engine)
	f.api.Store = groupedPG{docs}.store(t)
	return f
}

// groupedInOrder is the paths of an answer in the order that it has them.
func groupedInOrder(out map[string]any) []string {
	docs, _ := out["documents"].([]any)
	paths := make([]string, len(docs))
	for i, raw := range docs {
		m, _ := raw.(map[string]any)
		paths[i], _ = m["path"].(string)
	}
	return paths
}

// groupedName is a name that no other call gets: two groups with the same one would have the
// rules of both.
func groupedName(word string) string {
	for {
		name := fmt.Sprintf("%s%d", word, rand.IntN(90000)+10000)
		if _, taken := groupedNames.LoadOrStore(name, true); !taken {
			return name
		}
	}
}

var groupedNames sync.Map

// groupedPlaces makes documents of the group at the top and in places of any
// depth, each with an owner, a score that others may have too, and public.
func groupedPlaces(group string, owners ...string) []whereverQueryDoc {
	places := []string{"", "sessions/s1/", "sessions/s2/", "orgs/o1/sessions/s3/", "a/b/c/d/e/f/"}
	var docs []whereverQueryDoc
	for i, n := range rand.Perm(24 + rand.IntN(6)) {
		docs = append(docs, whereverQueryDoc{
			Path: fmt.Sprintf("%s%s/d%02d", places[i%len(places)], group, n),
			Data: map[string]any{"owner": owners[rand.IntN(len(owners))], "score": rand.IntN(9) + 1, "public": rand.IntN(5) == 0},
			Seq:  uint64(i + 1),
		})
	}
	return docs
}

// groupedModel is the documents that pass, by score and then by path.
func groupedModel(docs []whereverQueryDoc, desc bool, pass func(owner string, public bool) bool) []whereverQueryDoc {
	var out []whereverQueryDoc
	for _, d := range docs {
		if pass(d.Data["owner"].(string), d.Data["public"].(bool)) {
			out = append(out, d)
		}
	}
	slices.SortFunc(out, func(a, b whereverQueryDoc) int {
		c := cmp.Or(cmp.Compare(a.Data["score"].(int), b.Data["score"].(int)), strings.Compare(a.Path, b.Path))
		if desc {
			return -c
		}
		return c
	})
	return out
}

func groupedModelPaths(docs []whereverQueryDoc) []string {
	paths := make([]string, len(docs))
	for i, d := range docs {
		paths[i] = d.Path
	}
	return paths
}

// Group queries keep to their order and go on page by page, and matches for
// fixed places, also for the top-level collection of that name, open nothing.
func TestWhereverQueryOrderAndPages(t *testing.T) {
	group, ann, ben := groupedName("items"), groupedName("ann"), groupedName("ben")
	docs := groupedPlaces(group, ann, ben)
	other := whereverQueryDoc{Path: "sessions/s1/" + group + "x/n1", Data: map[string]any{"owner": ann, "score": 5, "public": true}, Seq: 99}
	f := newGroupedFixture(t, append(slices.Clone(docs), other),
		`match /{path=**}/`+group+`/{id} { allow list: if request.auth != null && (resource.data.owner == request.auth.uid || resource.data.public == true); }`,
		`match /`+group+`/{id} { allow list: if true; }`,
		`match /sessions/{s}/`+group+`/{id} { allow list: if true; }`,
		`match /sessions/{s}/{coll}/{id} { allow list: if true; }`,
	)
	for _, who := range []struct {
		name   string
		claims *Claims
		pass   func(owner string, public bool) bool
	}{
		{"ann", &Claims{Sub: ann}, func(o string, p bool) bool { return p || o == ann }},
		{"an agent for ben", &Claims{Sub: "helper", Kind: "agent", ActOnBehalf: ben}, func(o string, p bool) bool { return p || o == ben }},
		{"somebody else", &Claims{Sub: "carol"}, func(_ string, p bool) bool { return p }},
		{"a workload", &Claims{Sub: "worker", Kind: "workload"}, func(string, bool) bool { return true }},
	} {
		for _, direction := range []string{"asc", "desc"} {
			want := groupedModelPaths(groupedModel(docs, direction == "desc", who.pass))
			ask := func(limit int, more map[string]any) map[string]any {
				t.Helper()
				body := map[string]any{"collectionGroup": group, "limit": limit, "orderBy": []map[string]any{{"field": "score", "direction": direction}}}
				for k, v := range more {
					body[k] = v
				}
				st, out := f.post(who.claims, "/v1/query", body)
				if st != http.StatusOK {
					t.Fatalf("%s, %s: HTTP %d %v", who.name, direction, st, out)
				}
				return out
			}
			if got := groupedInOrder(ask(100, nil)); !slices.Equal(got, want) {
				t.Errorf("%s, by score %s:\n got %v\nwant %v", who.name, direction, got, want)
			}
			size := rand.IntN(3) + 2
			var got []string
			page := ask(size, nil)
			for range len(docs) + 1 {
				got = append(got, groupedInOrder(page)...)
				next, _ := page["nextCursor"].(string)
				if next == "" {
					break
				}
				page = ask(size, map[string]any{"startAfter": next})
			}
			if !slices.Equal(got, want) {
				t.Errorf("%s, by score %s, pages of %d:\n got %v\nwant %v", who.name, direction, size, got, want)
			}
		}
		// Without an order the documents come by their paths, page by page too.
		want := groupedModelPaths(groupedModel(docs, false, who.pass))
		slices.Sort(want)
		var got []string
		body := map[string]any{"collectionGroup": group, "limit": 3}
		for range len(docs) + 1 {
			st, out := f.post(who.claims, "/v1/query", body)
			if st != http.StatusOK {
				t.Fatalf("%s: HTTP %d %v", who.name, st, out)
			}
			got = append(got, groupedInOrder(out)...)
			next, _ := out["nextCursor"].(string)
			if next == "" {
				break
			}
			body["startAfter"] = next
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s, by path:\n got %v\nwant %v", who.name, got, want)
		}
	}
	if st, out := f.post(nil, "/v1/query", map[string]any{"collectionGroup": group, "limit": 5}); st != http.StatusForbidden {
		t.Errorf("a guest: HTTP %d %v, want 403", st, out)
	}
	// A query of one place goes by the rules of that place, as before.
	st, out := f.post(&Claims{Sub: "carol"}, "/v1/query", map[string]any{"collection": "sessions/s1/" + group, "limit": 50})
	here := 0
	for _, d := range docs {
		if strings.HasPrefix(d.Path, "sessions/s1/") {
			here++
		}
	}
	if st != http.StatusOK || len(groupedInOrder(out)) != here {
		t.Errorf("one collection: HTTP %d %v, want its %d documents", st, groupedInOrder(out), here)
	}
}

// An aggregation with an order and a limit takes the first documents of that
// order among those that the caller may list.
func TestWhereverQueryAggregatesInOrder(t *testing.T) {
	group, ann, ben := groupedName("sales"), groupedName("ann"), groupedName("ben")
	docs := groupedPlaces(group, ann, ben)
	f := newGroupedFixture(t, docs,
		`match /{path=**}/`+group+`/{id} {`,
		`  allow list: if request.auth != null && resource.data.owner == request.auth.uid;`,
		`  allow list: if resource.data.a == resource.data.b;`,
		`}`,
		`match /`+group+`/{id} { allow list: if true; }`,
	)
	for _, who := range []struct {
		name   string
		claims *Claims
		pass   func(owner string, public bool) bool
	}{
		{"ann", &Claims{Sub: ann}, func(o string, _ bool) bool { return o == ann }},
		{"an agent for ben", &Claims{Sub: "helper", Kind: "agent", ActOnBehalf: ben}, func(o string, _ bool) bool { return o == ben }},
		{"a workload", &Claims{Sub: "worker", Kind: "workload"}, func(string, bool) bool { return true }},
	} {
		for _, direction := range []string{"asc", "desc"} {
			for _, limit := range []int{0, 1, 4, 7} {
				first := groupedModel(docs, direction == "desc", who.pass)
				body := map[string]any{
					"collectionGroup": group,
					"orderBy":         []map[string]any{{"field": "score", "direction": direction}},
					"aggregations":    []map[string]any{{"alias": "n", "op": "count"}, {"alias": "total", "op": "sum", "field": "score"}, {"alias": "mean", "op": "avg", "field": "score"}},
				}
				if limit > 0 {
					first = first[:min(limit, len(first))]
					body["limit"] = limit
				}
				total := 0
				for _, d := range first {
					total += d.Data["score"].(int)
				}
				st, out := f.post(who.claims, "/v1/aggregate", body)
				res, _ := out["result"].(map[string]any)
				var mean any
				if len(first) > 0 {
					mean = float64(total) / float64(len(first))
				}
				if st != http.StatusOK || res["n"] != float64(len(first)) || res["total"] != float64(total) || !groupedNear(res["mean"], mean) {
					t.Errorf("%s, %s, limit %d: HTTP %d %v, want n=%d total=%d mean=%v", who.name, direction, limit, st, out, len(first), total, mean)
				}
				// The rule that can't be a filter is named to those whom it could have helped.
				if omitted, _ := out["omittedRules"].([]any); (len(omitted) > 0) != (who.name != "a workload") {
					t.Errorf("%s: omittedRules = %v", who.name, omitted)
				}
			}
		}
	}
}

// Of rulesets made up at random, where the match number N lets only the person
// uN list, a group opens to those whose match starts with a recursive wildcard
// and covers a collection of that name, and to nobody else.
func TestWhereverQueryWhichMatches(t *testing.T) {
	groups := []string{groupedName("photos"), groupedName("songs"), groupedName("plans")}
	docs := make([]whereverQueryDoc, 0, 12)
	for _, g := range groups {
		for _, at := range []string{"", "sessions/s1/", "a/b/c/d/", "x/y/"} {
			docs = append(docs, whereverQueryDoc{Path: at + g + "/d1", Data: map[string]any{"score": 1}, Seq: uint64(len(docs) + 1)})
		}
	}
	type match struct {
		path string
		open func(group string) bool
	}
	never := func(string) bool { return false }
	always := func(string) bool { return true }
	var kinds []match
	for _, g := range groups {
		only := func(group string) bool { return group == g }
		kinds = append(kinds,
			match{"/{path=**}/" + g + "/{id}", only},
			match{"/{any=**}/" + g + "/{doc}", only},
			match{"/" + g + "/{id}", never},
			match{"/sessions/{s}/" + g + "/{id}", never},
			match{"/a/{b}/{rest=**}/" + g + "/{id}", never},
			match{"/{top}/{t}/" + g + "/{id}", never},
		)
	}
	kinds = append(kinds,
		match{"/{document=**}", always},
		match{"/{path=**}/{coll}/{id}", always},
		match{"/{coll}/{id}", never},
		match{"/sessions/{s}/{rest=**}", never},
	)
	for round := range 8 {
		var picked []match
		if round == 0 {
			// The rules that let everybody list everything, in one line.
			picked = []match{{"/{document=**}", always}}
		} else {
			for _, i := range rand.Perm(len(kinds))[:3+rand.IntN(5)] {
				picked = append(picked, kinds[i])
			}
		}
		lines := make([]string, len(picked))
		for i, m := range picked {
			lines[i] = fmt.Sprintf(`match %s { allow list: if request.auth != null && request.auth.uid == 'u%d'; allow get, write: if true; }`, m.path, i)
		}
		f := newGroupedFixture(t, docs, lines...)
		for _, g := range groups {
			covered := false
			want := 0
			ask := func(who *Claims) (int, int, int, float64) {
				st, out := f.post(who, "/v1/query", map[string]any{"collectionGroup": g, "limit": 20})
				ast, aout := f.post(who, "/v1/aggregate", map[string]any{"collectionGroup": g, "aggregations": []map[string]any{{"alias": "n", "op": "count"}}})
				res, _ := aout["result"].(map[string]any)
				n, _ := res["n"].(float64)
				return st, len(groupedInOrder(out)), ast, n
			}
			for i, m := range picked {
				wantStatus := http.StatusForbidden
				want = 0
				if m.open(g) {
					covered, wantStatus, want = true, http.StatusOK, 4
				}
				for _, who := range []*Claims{{Sub: fmt.Sprintf("u%d", i)}, {Sub: "helper", Kind: "agent", ActOnBehalf: fmt.Sprintf("u%d", i)}} {
					if st, n, ast, counted := ask(who); st != wantStatus || n != want || ast != wantStatus || counted != float64(want) {
						t.Errorf("group %s, the person of %s (%+v): a query HTTP %d with %d documents, a count HTTP %d with %v, want HTTP %d with %d\n%s",
							g, m.path, *who, st, n, ast, counted, wantStatus, want, strings.Join(lines, "\n"))
					}
				}
			}
			// A workload gets all of a group that is open to somebody, and is refused
			// one that no leading wildcard covers.
			wantStatus := http.StatusForbidden
			if want = 0; covered {
				wantStatus, want = http.StatusOK, 4
			}
			if st, n, ast, counted := ask(&Claims{Sub: "worker", Kind: "workload"}); st != wantStatus || n != want || ast != wantStatus || counted != float64(want) {
				t.Errorf("group %s, a workload: a query HTTP %d with %d documents, a count HTTP %d with %v, want HTTP %d with %d\n%s",
					g, st, n, ast, counted, wantStatus, want, strings.Join(lines, "\n"))
			}
			if t.Failed() {
				return
			}
		}
	}
}

// One match for everything covers every group, with its conditions on the
// document, and adds to the match for one group.
func TestWhereverQueryCatchAll(t *testing.T) {
	one, two, ann, ben := groupedName("cards"), groupedName("boards"), groupedName("ann"), groupedName("ben")
	first, second := groupedPlaces(one, ann, ben), groupedPlaces(two, ann, ben)
	f := newGroupedFixture(t, append(slices.Clone(first), second...),
		`match /{document=**} { allow read: if request.auth != null && resource.data.owner == request.auth.uid; }`,
		`match /{path=**}/`+two+`/{id} { allow list: if resource.data.public == true; }`,
		`match /`+one+`/{id} { allow list: if true; }`,
	)
	for _, who := range []string{ann, ben} {
		mine := func(o string, _ bool) bool { return o == who }
		orPublic := func(o string, p bool) bool { return p || o == who }
		for _, c := range []struct {
			group string
			want  []whereverQueryDoc
		}{{one, groupedModel(first, true, mine)}, {two, groupedModel(second, true, orPublic)}} {
			body := map[string]any{"collectionGroup": c.group, "limit": 100, "orderBy": []map[string]any{{"field": "score", "direction": "desc"}}}
			if st, out := f.post(&Claims{Sub: who}, "/v1/query", body); st != http.StatusOK || !slices.Equal(groupedInOrder(out), groupedModelPaths(c.want)) {
				t.Errorf("%s in %s: HTTP %d\n got %v\nwant %v", who, c.group, st, groupedInOrder(out), groupedModelPaths(c.want))
			}
		}
	}
	// A match for everything that allows nothing opens nothing.
	f = newGroupedFixture(t, first,
		`match /{document=**} { allow read, write: if false; }`,
		`match /`+one+`/{id} { allow read: if true; }`,
	)
	if st, out := f.post(&Claims{Sub: ann}, "/v1/query", map[string]any{"collectionGroup": one, "limit": 5}); st != http.StatusForbidden {
		t.Errorf("a match for everything that allows nothing: HTTP %d %v, want 403", st, out)
	}
}
