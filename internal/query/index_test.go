package query

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

const indexFile = `{
  "indexes": [
    {"collectionGroup": "cities", "queryScope": "COLLECTION", "fields": [
      {"fieldPath": "state", "order": "ASCENDING"},
      {"fieldPath": "pop", "order": "DESCENDING"}
    ]},
    {"collectionGroup": "landmarks", "fields": [
      {"fieldPath": "tags", "arrayConfig": "CONTAINS"},
      {"fieldPath": "kind", "order": "ASCENDING"},
      {"fieldPath": "meta.rank", "order": "ASCENDING"}
    ]}
  ],
  "fieldOverrides": []
}`

func TestIndexes(t *testing.T) {
	ixs, err := ParseIndexes(strings.NewReader(indexFile))
	if err != nil {
		t.Fatal(err)
	}
	if len(ixs) != 2 || len(ixs[1].Fields) != 2 || ixs[0].String() != "cities (state ASCENDING, pop DESCENDING)" {
		t.Fatalf("%+v", ixs)
	}
	eq := func(f string, v any) Filter { return Filter{Field: f, Op: "==", Value: v} }
	cases := []struct {
		q    Query
		need string // "" when no composite index is needed
		ok   bool
	}{
		{Query{Collection: "cities"}, "", true},
		{Query{Collection: "cities", Where: []Filter{eq("state", "CA"), eq("name", "x")}}, "", true},
		{Query{Collection: "cities", OrderBy: []Order{{Field: "pop"}}}, "", true},
		{Query{Collection: "cities", Where: []Filter{{Field: "pop", Op: ">", Value: 1}}}, "", true},
		{Query{Collection: "cities", Where: []Filter{eq("state", "CA")}, OrderBy: []Order{{Field: "pop", Direction: "desc"}}},
			"cities (state ASCENDING, pop DESCENDING)", true},
		{Query{Collection: "cities", Where: []Filter{eq("state", "CA")}, OrderBy: []Order{{Field: "pop"}}},
			"cities (state ASCENDING, pop ASCENDING)", true}, // equality prefix, backward scan
		{Query{Collection: "cities", OrderBy: []Order{{Field: "state", Direction: "desc"}, {Field: "pop"}}},
			"cities (state DESCENDING, pop ASCENDING)", true}, // reversed scan
		{Query{Collection: "cities", OrderBy: []Order{{Field: "pop"}, {Field: "state"}}},
			"cities (pop ASCENDING, state ASCENDING)", false},
		{Query{Collection: "a/b/landmarks", Where: []Filter{eq("kind", "bridge"), {Field: "tags", Op: "array-contains", Value: "x"}, {Field: "meta.rank", Op: "<", Value: 3}}},
			"landmarks (kind ASCENDING, meta.rank ASCENDING)", true},
		{Query{Collection: "towns", Where: []Filter{eq("state", "CA")}, OrderBy: []Order{{Field: "pop", Direction: "desc"}}},
			"towns (state ASCENDING, pop DESCENDING)", false},
	}
	for _, c := range cases {
		n, _ := c.q.Normalize()
		need, has := RequiredIndex(n)
		if got := map[bool]string{true: need.String(), false: ""}[has]; got != c.need {
			t.Errorf("%+v: need %q, want %q", c.q, got, c.need)
		}
		err := CheckIndexes(c.q, ixs)
		if c.ok != (err == nil) {
			t.Errorf("%+v: %v", c.q, err)
		}
		if err != nil && (!errors.Is(err, ErrNeedsIndex) || !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), c.need)) {
			t.Errorf("error %v", err)
		}
	}
	if _, err := ParseIndexes(strings.NewReader(`{"indexes":[{"collectionGroup":"x y","fields":[{"fieldPath":"a"}]}]}`)); err == nil {
		t.Error("bad group accepted")
	}
}

// TestVectorIndexes: a vector index isn't built as an ordered one on the
// vector's field.
func TestVectorIndexes(t *testing.T) {
	ixs, err := ParseIndexes(strings.NewReader(`{"indexes":[
	  {"collectionGroup":"products","fields":[{"fieldPath":"embedding","vectorConfig":{"dimension":768,"flat":{}}}]},
	  {"collectionGroup":"products","fields":[{"fieldPath":"kind","order":"ASCENDING"},{"fieldPath":"embedding","vectorConfig":{"dimension":3,"flat":{}}}]},
	  {"collectionGroup":"products","fields":[{"fieldPath":"kind"},{"fieldPath":"price","order":"DESCENDING","vectorConfig":null}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(ixs) != 1 || ixs[0].String() != "products (kind ASCENDING, price DESCENDING)" {
		t.Errorf("%v", ixs)
	}
}

func TestVectorIndexConfig(t *testing.T) {
	conf, err := ParseIndexConfig(strings.NewReader(`{"indexes":[
	  {"collectionGroup":"p","fields":[{"fieldPath":"a.v","vectorConfig":{"dimension":3,"flat":{}}}]},
	  {"collectionGroup":"p","queryScope":"COLLECTION_GROUP","fields":[{"fieldPath":"a.v","vectorConfig":{"dimension":3,"flat":{}}}]},
	  {"collectionGroup":"p","fields":[{"fieldPath":"kind"},{"fieldPath":"a.v","vectorConfig":{"dimension":3,"flat":"{}"}}]},
	  {"collectionGroup":"p","fields":[{"fieldPath":"a.v","vectorConfig":{"dimension":4000,"flat":{}}}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(conf.Arrays); got != "[p (a.v VECTOR<3>) p (kind ASCENDING, a.v VECTOR<3>)]" || len(conf.Indexes) != 0 {
		t.Errorf("%s and %v", got, conf.Indexes)
	}
	if len(conf.Warnings) != 1 || !strings.Contains(conf.Warnings[0], "from 1 to 2048") {
		t.Errorf("%v", conf.Warnings)
	}
	ask := func(where ...Filter) string {
		q, err := Query{Collection: "x/y/p", Limit: 1, Where: where, Nearest: &Nearest{Field: "a.v", Vector: []float64{1, 2, 3}, Measure: Cosine}}.Normalize()
		if err != nil {
			t.Fatal(err)
		}
		ix, _ := ServingVector(q, conf.Arrays)
		return ix.String()
	}
	if got := ask(); got != "p (a.v VECTOR<3>)" {
		t.Error(got)
	}
	if got := ask(Filter{Field: "kind", Op: OpEq, Value: 1}); got != "p (kind ASCENDING, a.v VECTOR<3>)" {
		t.Error(got)
	}
	if got := ask(Filter{Field: "kind", Op: OpGt, Value: 1}); got != "p (a.v VECTOR<3>)" {
		t.Error(got)
	}
	// It says nothing about other queries, and it holds the kind too.
	if err := CheckIndexes(Query{Collection: "p", Where: []Filter{{Field: "kind", Op: OpEq, Value: 1}}, OrderBy: []Order{{Field: "n"}}}, conf.All()); !errors.Is(err, ErrNeedsIndex) {
		t.Error(err)
	}
}

func TestCollectionGroupIndexes(t *testing.T) {
	ixs, err := ParseIndexes(strings.NewReader(`{"indexes":[
	  {"collectionGroup":"landmarks","queryScope":"COLLECTION_GROUP","fields":[{"fieldPath":"kind"},{"fieldPath":"rank","order":"DESCENDING"}]},
	  {"collectionGroup":"landmarks","queryScope":"COLLECTION","fields":[{"fieldPath":"kind"},{"fieldPath":"rank","order":"DESCENDING"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if !ixs[0].GroupScope || ixs[1].GroupScope || ixs[0].String() != "landmarks (kind ASCENDING, rank DESCENDING) COLLECTION_GROUP" || ixs[0].Name() == ixs[1].Name() {
		t.Fatalf("%+v", ixs)
	}
	eqOrder := func(q Query) Query {
		q.Where = []Filter{{Field: "kind", Op: "==", Value: "bridge"}}
		q.OrderBy = []Order{{Field: "rank", Direction: "desc"}}
		return q
	}
	group := eqOrder(Query{CollectionGroup: "landmarks"})
	coll := eqOrder(Query{Collection: "cities/sf/landmarks"})
	for _, c := range []struct {
		q    Query
		have []Index
		ok   bool
	}{
		{group, ixs[:1], true},
		{group, ixs[1:], false}, // a collection scope index does not serve a group query
		{coll, ixs[1:], true},
		{coll, ixs[:1], false},
	} {
		if err := CheckIndexes(c.q, c.have); (err == nil) != c.ok {
			t.Errorf("%+v with %v: %v", c.q, c.have, err)
		}
	}
	ddl, err := IndexDDL("docs_g1", ixs[0], false)
	if err != nil || strings.Contains(ddl, "(collection,") || !strings.HasSuffix(ddl, "collection_group = 'landmarks'") {
		t.Errorf("%s %v", ddl, err)
	}
	if _, err := ParseIndexes(strings.NewReader(`{"indexes":[{"collectionGroup":"x","queryScope":"DATABASE","fields":[{"fieldPath":"a"}]}]}`)); err == nil {
		t.Error("bad scope accepted")
	}
}

func TestCollectionGroupQueryShape(t *testing.T) {
	for _, bad := range []Query{
		{Collection: "posts", CollectionGroup: "posts"},
		{CollectionGroup: "a/b"},
		{},
	} {
		if _, err := bad.Normalize(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%+v: %v", bad, err)
		}
	}
	g := Query{CollectionGroup: "comments"}
	for p, want := range map[string]bool{
		"comments/c": true, "posts/p/comments/c": true, "a/b/comments/c/comments/d": true,
		"posts/p": false, "posts/comments": false, "comments/c/likes/l": false,
	} {
		if g.Scope(p) != want {
			t.Errorf("group Scope(%q) = %v", p, !want)
		}
	}
	c := Query{Collection: "posts/p/comments"}
	if !c.Scope("posts/p/comments/c") || c.Scope("posts/q/comments/c") || c.Group() != "comments" {
		t.Error("collection scope")
	}
	cq, err := Compile(g, "documents", nil)
	if err != nil || strings.Contains(cq.SQL, "collection = $") || !strings.Contains(cq.SQL, "collection_group = 'comments'") {
		t.Errorf("%s %v", cq.SQL, err)
	}
}

// TestOrIndexes: as in Firestore, each disjunction of an OR query needs its
// own index.
func TestOrIndexes(t *testing.T) {
	ixs, err := ParseIndexes(strings.NewReader(indexFile))
	if err != nil {
		t.Fatal(err)
	}
	eq := func(f string, v any) Filter { return Filter{Field: f, Op: "==", Value: v} }
	desc := []Order{{Field: "pop", Direction: "desc"}}
	// Both disjunctions are state == x ordered by pop: one index serves both.
	q := Query{Collection: "cities", OrderBy: desc, Where: []Filter{{Or: []Filter{eq("state", "CA"), eq("state", "TX")}}}}
	if err := CheckIndexes(q, ixs); err != nil {
		t.Fatal(err)
	}
	// The second disjunction needs (name, pop), which is not declared.
	q.Where = []Filter{{Or: []Filter{eq("state", "CA"), eq("name", "x")}}}
	if err := CheckIndexes(q, ixs); !errors.Is(err, ErrNeedsIndex) || !strings.Contains(err.Error(), "cities (name ASCENDING, pop DESCENDING)") {
		t.Fatal(err)
	}
	n, _ := q.Normalize()
	if got := RequiredIndexes(n); len(got) != 2 {
		t.Fatalf("%+v", got)
	}
	// Ordering by the document id needs no index of its own.
	q = Query{Collection: "cities", OrderBy: []Order{{Field: "pop", Direction: "desc"}, {Field: DocumentID, Direction: "desc"}}}
	if err := CheckIndexes(q, nil); err != nil {
		t.Fatal(err)
	}
}

func TestCheckEntries(t *testing.T) {
	wide := strings.Repeat("\U0001F600", 300) // 1024 bytes of key
	doc := map[string]any{"a": wide, "b": wide, "c": wide, "n": 1.5, "l": make([]any, 1000)}
	ix := func(group string, all bool, fields ...string) Index {
		i := Index{Group: group, GroupScope: all}
		for _, f := range fields {
			i.Fields = append(i.Fields, Order{Field: f, Direction: "asc"})
		}
		return i
	}
	long := "c/" + strings.Repeat("d", 300) + "/g/" + strings.Repeat("e", 50)
	for _, c := range []struct {
		ix   Index
		path string
		ok   bool
	}{
		{ix("g", false, "a", "b"), "g/1", true},
		{ix("g", false, "a", "b", "c"), "g/1", false},
		{ix("h", false, "a", "b", "c"), "g/1", true}, // another group's index
		{ix("g", false, "a", "n", "l", "missing"), "g/1", true},
		{ix("g", false, "a", "b"), long, false},
		{ix("g", true, "a", "n", "l"), long, true},
	} {
		err := CheckEntries([]Index{c.ix}, c.path, doc)
		if (err == nil) != c.ok || err != nil && !errors.Is(err, ErrInvalid) {
			t.Errorf("%s at %.20s: %v, want ok %v", c.ix, c.path, err, c.ok)
		}
	}
}

// fieldOverrides leave single fields out of the automatic indexes, and what has no
// effect here is named.
func TestFieldOverrides(t *testing.T) {
	c, err := ParseIndexConfig(strings.NewReader(`{"indexes": [], "fieldOverrides": [
	  {"collectionGroup": "logs", "fieldPath": "body", "indexes": []},
	  {"collectionGroup": "logs", "fieldPath": "at", "ttl": true, "indexes": [
	    {"order": "DESCENDING", "queryScope": "COLLECTION"}, {"arrayConfig": "CONTAINS", "queryScope": "COLLECTION"}]},
	  {"collectionGroup": "logs", "fieldPath": "meta.id", "indexes": [{"order": "ASCENDING", "queryScope": "COLLECTION_GROUP"}]},
	  {"collectionGroup": "raw", "fieldPath": "*", "indexes": []},
	  {"collectionGroup": "raw", "fieldPath": "kept", "indexes": [{"order": "ASCENDING"}, {"vectorConfig": {"dimension": 3}}, {"order": "SIDEWAYS"}]},
	  {"collectionGroup": "a b", "fieldPath": "x", "indexes": []}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range []struct {
		group, field        string
		collection, inGroup bool // left out
	}{
		{"logs", "body", true, true},
		{"logs", "at", false, true},
		{"logs", "meta.id", true, false},
		{"logs", "other", false, false},
		{"raw", "any", true, true},
		{"raw", "kept", false, true},
		{"notes", "body", false, false},
	} {
		ix := Index{Group: x.group, Fields: []Order{{Field: x.field}}}
		if got := c.Exempt(ix); got != x.collection {
			t.Errorf("%s: %v", ix, got)
		}
		ix.GroupScope = true
		if got := c.Exempt(ix); got != x.inGroup {
			t.Errorf("%s: %v", ix, got)
		}
	}
	got := strings.Join(c.Warnings, "\n")
	for _, want := range []string{"of at in logs: ttl", "of kept in raw: a vector index", `of kept in raw: order "SIDEWAYS"`, "of x in a b: not a"} {
		if !strings.Contains(got, want) {
			t.Errorf("no warning %q in\n%s", want, got)
		}
	}
	if len(c.Warnings) != 4 {
		t.Errorf("warnings:\n%s", got)
	}
	if none, err := ParseIndexConfig(strings.NewReader(`{"indexes": []}`)); err != nil || none.Exempt(Index{Group: "a", Fields: []Order{{Field: "b"}}}) {
		t.Errorf("without overrides: %v", err)
	}
}

func TestSingleFieldIndexesOfQueries(t *testing.T) {
	eq := Filter{Field: "a", Op: "==", Value: 1}
	over := Filter{Field: "n", Op: ">", Value: 1}
	for _, c := range []struct {
		q    Query
		want string
	}{
		{Query{Collection: "c"}, ""},
		{Query{Collection: "c", Where: []Filter{eq}}, ""},
		{Query{Collection: "c", Where: []Filter{eq, over}}, ""},
		{Query{Collection: "c", OrderBy: []Order{{Field: "n"}, {Field: "m"}}}, ""},
		{Query{Collection: "c", OrderBy: []Order{{Field: DocumentID}}}, ""},
		{Query{Collection: "x/y/c", Where: []Filter{over}}, "c (n ASCENDING)"},
		{Query{Collection: "c", OrderBy: []Order{{Field: "n", Direction: "desc"}}}, "c (n ASCENDING)"},
		{Query{CollectionGroup: "c", OrderBy: []Order{{Field: "n"}}}, "c (n ASCENDING) COLLECTION_GROUP"},
		{Query{Collection: "c", OrderBy: []Order{{Field: "n"}}, Where: []Filter{{Field: "tags", Op: "array-contains", Value: "x"}}}, "c (n ASCENDING)"},
	} {
		n, err := c.q.Normalize()
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		for _, ix := range SingleFieldIndexes(n) {
			got += ix.String()
		}
		if got != c.want {
			t.Errorf("%+v: %q, want %q", c.q, got, c.want)
		}
	}
}
