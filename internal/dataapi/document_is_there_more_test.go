package dataapi

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/rules"
)

// therePlace is a match statement with a made-up collection, and the path of
// a document that it covers.
type therePlace struct{ match, path string }

// therePlaces are places at any depth, with names that nobody can know
// beforehand.
func therePlaces() []therePlace {
	at := func(match, path string) therePlace { return therePlace{match, path} }
	c := func() string { return thereRand("Col_") }
	top, a, b, x, y, z, deep := c(), c(), c(), c(), c(), c(), c()
	id := thereRand("id-")
	return []therePlace{
		at("/"+top+"/{doc}", top+"/"+id),
		at("/"+a+"/{uid}/"+b+"/{doc}", a+"/"+thereRand("u")+"/"+b+"/"+id),
		at("/"+x+"/{one}/"+y+"/{two}/"+z+"/{doc}", x+"/1/"+y+"/2/"+z+"/"+id),
		at("/"+deep+"/{rest=**}", deep+"/"+thereRand("k")+"/"+c()+"/"+id),
	}
}

// thereAtom is one part of a condition. missing is what it is where resource
// is null, and here what it is for the document thereDoc: 1 yes, 0 no, and -1
// an error.
type thereAtom struct {
	text          string
	missing, here int
}

func thereAtoms(uid, other string) (plain, looks []thereAtom) {
	plain = []thereAtom{
		{"resource == null", 1, 0},
		{"null == resource", 1, 0},
		{"resource != null", 0, 1},
		{"null != resource", 0, 1},
		{"thereFree()", 1, 0},
		{"thereIs(resource)", 0, 1},
		{"(resource == null ? true : false)", 1, 0},
		{"(resource != null ? request.auth != null : false)", 0, 1},
		{"request.auth != null", 1, 1},
		{"request.auth.uid == '" + uid + "'", 1, 1},
		{"request.auth.uid == '" + other + "'", 0, 0},
	}
	looks = []thereAtom{
		{"resource.data == null", -1, 0},
		{"resource.data != null", -1, 1},
		{"null != resource.data", -1, 1},
		{"resource.id != '" + other + "'", -1, 1},
		{"resource.id == '" + other + "'", -1, 0},
		{"resource.data.owner == request.auth.uid", -1, 1},
		{"resource.data.owner != request.auth.uid", -1, 0},
		{"resource.data.owner != null", -1, 1},
		{"resource.data.n > 2", -1, 1},
		{"resource.data.n != 3", -1, 0},
		{"resource.data.flag", -1, 1},
		{"resource.data.flag == false", -1, 0},
		{"resource.data.get('none', 'd') == 'd'", -1, 1},
		{"resource.data.get('none', 'd') != 'd'", -1, 0},
		{"resource.data.get('owner', 'd') != 'd'", -1, 1},
		{"resource.data.keys().hasAll(['owner'])", -1, 1},
		{"resource.data.keys().hasAny(['none'])", -1, 0},
		{"'owner' in resource.data", -1, 1},
		{"'none' in resource.data", -1, 0},
		{"resource.data.size() == 4", -1, 1},
		{"resource.data.size() < 4", -1, 0},
		{"resource.data.owner.size() > 0", -1, 1},
		{"resource.data.tags.size() != 2", -1, 0},
		{"resource.data.tags.hasAny(['red'])", -1, 1},
		{"'blue' in resource.data.tags", -1, 0},
		{"thereOwner(resource.data) == request.auth.uid", -1, 1},
		{"thereOther()", -1, 0},
		{"(resource.data.flag ? true : true)", -1, 1},
		{"(resource.data == null ? true : false)", -1, 0},
	}
	return plain, looks
}

var thereFunctions = []string{
	"function thereFree() { return resource == null; }",
	"function thereIs(r) { let x = r; return x != null; }",
	"function thereOwner(d) { return d.owner; }",
	"function thereOther() { let d = resource.data; return d.owner != request.auth.uid; }",
}

func thereDoc(uid string) map[string]any {
	return map[string]any{"owner": uid, "n": int64(3), "flag": true, "tags": []any{"red", "green"}}
}

// thereTree is a random condition. Only parts that can't be an error stand
// under a ! with more in it than one part.
func thereTree(depth int, atoms []thereAtom) thereAtom {
	if depth == 0 {
		a := atoms[rand.IntN(len(atoms))]
		if rand.IntN(3) == 0 {
			return thereNot(a)
		}
		return a
	}
	x, y := thereTree(depth-1, atoms), thereTree(rand.IntN(depth), atoms)
	if rand.IntN(2) == 0 {
		x, y = y, x
	}
	if rand.IntN(2) == 0 {
		both := func(a, b int) int {
			switch {
			case a == 0 || b == 0:
				return 0
			case a < 0 || b < 0:
				return -1
			}
			return 1
		}
		return thereAtom{"(" + x.text + " && " + y.text + ")", both(x.missing, y.missing), both(x.here, y.here)}
	}
	either := func(a, b int) int {
		switch {
		case a == 1 || b == 1:
			return 1
		case a < 0 || b < 0:
			return -1
		}
		return 0
	}
	return thereAtom{"(" + x.text + " || " + y.text + ")", either(x.missing, y.missing), either(x.here, y.here)}
}

func thereNot(a thereAtom) thereAtom {
	not := func(v int) int {
		if v < 0 {
			return v
		}
		return 1 - v
	}
	return thereAtom{"!(" + a.text + ")", not(a.missing), not(a.here)}
}

// thereEveryRequest asks a rule for all methods about the document at path,
// while it is missing and while it is there.
func thereEveryRequest(t *testing.T, env *thereEnv, c thereAtom, path, uid string) {
	t.Helper()
	none, some := map[string]map[string]any{}, map[string]map[string]any{path: thereDoc(uid)}
	write := func(op string) []FirestoreWrite {
		w := FirestoreWrite{Op: op, Path: path}
		if op != "delete" {
			w.Data = map[string]any{"title": "x"}
		}
		return []FirestoreWrite{w}
	}
	for _, r := range []struct {
		name string
		c    FirestoreCase
		want bool
	}{
		{"get, missing", FirestoreCase{UID: uid, Documents: none, Get: path}, c.missing == 1},
		{"create", FirestoreCase{UID: uid, Documents: none, Writes: write("create")}, c.missing == 1},
		{"set, missing", FirestoreCase{UID: uid, Documents: none, Writes: write("set")}, c.missing == 1},
		{"get", FirestoreCase{UID: uid, Documents: some, Get: path}, c.here == 1},
		{"set", FirestoreCase{UID: uid, Documents: some, Writes: write("set")}, c.here == 1},
		{"update", FirestoreCase{UID: uid, Documents: some, Writes: write("update")}, c.here == 1},
		{"delete", FirestoreCase{UID: uid, Documents: some, Writes: write("delete")}, c.here == 1},
	} {
		if got := env.ask(r.c); got != r.want {
			t.Errorf("%s of %s: %v, want %v, under\n  %s", r.name, path, got, r.want, c.text)
		}
	}
}

// TestThereAnywhere tries each way to ask, and its opposite, at places of any
// depth with names of any kind.
func TestThereAnywhere(t *testing.T) {
	uid, other := thereRand("alice"), thereRand("bob")
	plain, looks := thereAtoms(uid, other)
	for _, a := range append(plain, looks...) {
		for _, c := range []thereAtom{a, thereNot(a)} {
			for _, p := range therePlaces() {
				env := newThereEnv(t, append(thereFunctions, "match "+p.match+" { allow read, write: if "+c.text+"; }")...)
				env.whole()
				thereEveryRequest(t, env, c, p.path, uid)
			}
		}
	}
}

// TestThereAnyCondition puts the parts together at random with &&, ||, ! and
// ? :, and compares what comes out with a small evaluator.
func TestThereAnyCondition(t *testing.T) {
	uid, other := thereRand("alice"), thereRand("bob")
	plain, looks := thereAtoms(uid, other)
	for range 150 {
		c := thereTree(1+rand.IntN(3), append(plain, looks...))
		if rand.IntN(3) == 0 {
			c = thereNot(thereTree(1+rand.IntN(2), plain))
		}
		if rand.IntN(3) == 0 {
			yes, no := thereTree(1, looks), thereTree(1, looks)
			c = thereAtom{"(resource == null ? (" + c.text + ") : (" + no.text + ")) || (resource != null ? (" + yes.text + ") : false)", c.missing, max(no.here, yes.here)}
		}
		places := therePlaces()
		p := places[rand.IntN(len(places))]
		env := newThereEnv(t, append(thereFunctions, "match "+p.match+" { allow read, write: if "+c.text+"; }")...)
		env.whole()
		thereEveryRequest(t, env, c, p.path, uid)
		if t.Failed() {
			return
		}
	}
}

// thereProjection is a database that has nothing but some documents: enough
// for the Data API to read them.
type thereProjection struct {
	mu   sync.Mutex
	docs map[string]map[string]any
}

func (p *thereProjection) put(path string, doc map[string]any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.docs[path] = doc
}

func (p *thereProjection) pool(t *testing.T) *pgxpool.Pool {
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

func (p *thereProjection) serve(c net.Conn) {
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
func (p *thereProjection) answer(b *pgproto3.Backend, sql string) {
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

// TestThereOverHTTP asks the Data API itself: a create in each way there is,
// a get of a document that is there, and one of a document that isn't, which
// is not found whatever the rules say.
func TestThereOverHTTP(t *testing.T) {
	alice := thereRand("alice")
	who := &Claims{Sub: alice}
	ways := []struct {
		cond         string
		create, here bool
	}{
		{"resource == null", true, false},
		{"!(resource != null) && request.auth.uid != null", true, false},
		{"resource.data.owner == request.auth.uid || resource == null", true, true},
		{"resource != null", false, true},
		{"resource.data == null", false, false},
		{"!(resource.data == null)", false, true},
		{"resource.data.get('x', 'a') == 'a'", false, true},
		{"resource.id == doc", false, true},
		{"!(resource.id == 'other')", false, true},
	}
	var lines, colls []string
	for _, r := range ways {
		c := thereRand("Notes_")
		colls = append(colls, c)
		lines = append(lines, fmt.Sprintf("match /%s/{doc} { allow read, create: if %s; }", c, r.cond),
			fmt.Sprintf("match /homes/{uid}/%s/{doc} { allow read, create: if %s; }", c, r.cond))
	}
	h := newThereHTTP(t, lines...)
	h.env.whole()
	db := &thereProjection{docs: map[string]map[string]any{}}
	h.api.Store = &projection.Store{Pool: db.pool(t)}
	for i, r := range ways {
		for _, parent := range []string{colls[i], "homes/" + thereRand("u") + "/" + colls[i]} {
			for _, reader := range []*Claims{who, nil} {
				path := parent + "/" + thereRand("missing")
				if st, said := h.send(reader, http.MethodGet, "/v1/documents/"+path, nil); st != http.StatusNotFound {
					t.Errorf("GET %s, which isn't there, under %q: %d %s, want 404", path, r.cond, st, said)
				}
			}
			path, secret := parent+"/"+thereRand("here"), thereRand("s")
			db.put(path, map[string]any{"owner": alice, "secret": secret})
			want := http.StatusForbidden
			if r.here {
				want = http.StatusOK
			}
			if st, said := h.send(who, http.MethodGet, "/v1/documents/"+path, nil); st != want || strings.Contains(said, secret) != r.here {
				t.Errorf("GET %s, which is there, under %q: %d %s, want %d", path, r.cond, st, said, want)
			}

			data := map[string]any{"owner": alice}
			for name, create := range map[string]func(path string) (int, string){
				"POST": func(path string) (int, string) {
					return h.send(who, http.MethodPost, "/v1/documents/"+path, data)
				},
				"PUT": func(path string) (int, string) {
					return h.send(who, http.MethodPut, "/v1/documents/"+path, data)
				},
				"batch": func(path string) (int, string) {
					return h.send(who, http.MethodPost, "/v1/batch", map[string]any{"writes": []any{map[string]any{"op": "create", "path": path, "data": data}}})
				},
			} {
				path := parent + "/" + thereRand("new")
				st, said := create(path)
				if r.create && st/100 != 2 || !r.create && st != http.StatusForbidden {
					t.Errorf("%s of a new %s under %q: %d %s, want it allowed: %v", name, path, r.cond, st, said, r.create)
				}
			}
		}
	}
}

// TestThereListsAsBefore has rules for a get and a list at once. The get of a
// missing document sees that resource is null, and a list, which has only
// documents that are there, takes the ones that it took before.
func TestThereListsAsBefore(t *testing.T) {
	alice, bob := thereRand("alice"), thereRand("bob")
	conds := []struct {
		text              string
		missing, own, not bool // a missing document, one's own and somebody else's
	}{
		{"resource == null || resource.data.owner == request.auth.uid", true, true, false},
		{"resource.data.owner == request.auth.uid || !(resource != null)", true, true, false},
		{"resource == null ? true : resource.data.owner == request.auth.uid", true, true, false},
		{"resource != null && resource.data.owner == request.auth.uid", false, true, false},
		{"!(null == resource) && resource.data.owner == request.auth.uid", false, true, false},
		{"resource == null", true, false, false},
		{"resource != null", false, true, true},
		{"!(resource.data == null)", false, true, true},
		{"resource.data == null", false, false, false},
	}
	var lines []string
	var colls [][2]string
	for _, c := range conds {
		name := thereRand("Rows_")
		colls = append(colls, [2]string{name, "homes/" + thereRand("h") + "/" + name})
		lines = append(lines, fmt.Sprintf("match /%s/{doc} { allow read: if %s; }", name, c.text),
			fmt.Sprintf("match /homes/{home}/%s/{doc} { allow read: if %s; }", name, c.text))
	}
	h := newThereHTTP(t, lines...)
	h.env.whole()
	var last rules.Plan
	h.api.Rules = therePlanSpy{Engine: h.eng, last: &last}
	for i, c := range conds {
		for _, coll := range colls[i] {
			if got := h.env.ask(FirestoreCase{UID: alice, Get: coll + "/" + thereRand("gone")}); got != c.missing {
				t.Errorf("get of a missing document in %s: %v, want %v, under %s", coll, got, c.missing, c.text)
			}
			last = rules.Plan{}
			st, said := h.send(&Claims{Sub: alice}, http.MethodPost, "/v1/query", map[string]any{"collection": coll, "limit": 5})
			if last.Outcome == "" {
				t.Errorf("list of %s: the rules weren't asked: %d %s", coll, st, said)
				continue
			}
			for owner, want := range map[string]bool{alice: c.own, bob: c.not} {
				if got := therePlanAllows(t, last, map[string]any{"owner": owner}); got != want {
					t.Errorf("list of %s takes a document of %s: %v, want %v, under %s", coll, owner, got, want, c.text)
				}
			}
		}
	}
}
