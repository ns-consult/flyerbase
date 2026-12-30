package dataapi

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

const (
	// changedRestSame lets a write through only when no field changes.
	changedRestSame = `
    match /same/{id} {
      allow update: if request.resource.data.diff(resource.data).affectedKeys().size() == 0
        && request.resource.data.diff(resource.data).changedKeys().size() == 0
        && request.resource.data.diff(resource.data).unchangedKeys().hasAll(['n']);
    }`
	// changedRestMust lets a write through only when n, and nothing else, changes.
	changedRestMust = `
    match /must/{id} {
      allow update: if request.resource.data.diff(resource.data).changedKeys().hasOnly(['n'])
        && request.resource.data.diff(resource.data).changedKeys().hasAll(['n'])
        && request.resource.data.diff(resource.data).affectedKeys().hasOnly(['n'])
        && request.resource.data.diff(resource.data).affectedKeys().hasAll(['n'])
        && request.resource.data.diff(resource.data).unchangedKeys().size() == 0;
    }`
)

// changedRestValue is one document's data and, for values that JSON alone can't tell apart, its types.
type changedRestValue struct {
	data, types string
}

func (v changedRestValue) batch(path string) string {
	types := ""
	if v.types != "" {
		types = `,"types":` + v.types
	}
	return `{"writes":[{"op":"set","path":"` + path + `","data":` + v.data + types + `}]}`
}

// replaced saves before as a document, saves next over it as a person, and wants the write to count as a change
// or as none: once under a rule that lets nothing change, once under a rule that wants n to change.
func (e *changedEnv) replaced(name string, before, next changedRestValue, changes bool) {
	e.t.Helper()
	server := &Claims{Sub: "seed-srv", Kind: "workload"}
	same, must := http.StatusOK, http.StatusForbidden
	if changes {
		same, must = must, same
	}
	for _, c := range []struct {
		collection string
		want       int
	}{{"same", same}, {"must", must}} {
		path := c.collection + "/" + e.nextID("rest")
		if code, body := e.sendRaw(server, http.MethodPost, "/v1/batch", before.batch(path)); code != http.StatusOK {
			e.t.Fatalf("%s: saving the first document: %d %s", name, code, body)
		}
		code, body := e.sendRaw(&Claims{Sub: "alice"}, http.MethodPost, "/v1/batch", next.batch(path))
		e.expectStatus(name+", rule "+c.collection, code, c.want, body)
	}
}

// TestChangedEmptyDocumentBefore: a document without any field is there all the same, so its first field is an
// added one.
func TestChangedEmptyDocumentBefore(t *testing.T) {
	e := newChangedEnv(t)
	e.useRules(`
    match /first/{id} {
      allow update: if request.resource.data.diff(resource.data).addedKeys().hasOnly(['title'])
        && request.resource.data.diff(resource.data).addedKeys().hasAll(['title'])
        && request.resource.data.diff(resource.data).affectedKeys().hasOnly(['title'])
        && request.resource.data.diff(resource.data).affectedKeys().hasAll(['title'])
        && request.resource.data.diff(resource.data).removedKeys().size() == 0
        && request.resource.data.diff(resource.data).changedKeys().size() == 0
        && request.resource.data.diff(resource.data).unchangedKeys().size() == 0;
    }
    match /still/{id} {
      allow update: if request.resource.data.diff(resource.data).affectedKeys().size() == 0
        && request.resource.data.diff(resource.data).unchangedKeys().size() == 0;
    }`)
	alice := &Claims{Sub: "alice"}
	for _, c := range []struct {
		name, method, collection, data string
		want                           int
	}{
		{"the first field by an update", http.MethodPatch, "first", `{"title":"hello"}`, http.StatusOK},
		{"the first field by a set", http.MethodPut, "first", `{"title":"hello"}`, http.StatusOK},
		{"another first field", http.MethodPatch, "first", `{"owner":"alice"}`, http.StatusForbidden},
		{"empty stays empty", http.MethodPut, "still", `{}`, http.StatusOK},
		{"empty gets a field", http.MethodPut, "still", `{"title":"hello"}`, http.StatusForbidden},
	} {
		path := c.collection + "/" + e.nextID("empty")
		e.seedRaw(path, `{}`)
		code, body := e.sendRaw(alice, c.method, "/v1/documents/"+path, c.data)
		e.expectStatus(c.name, code, c.want, body)
	}
}

// TestChangedSeveralFieldsAtOnce: each of the five sets has all of its fields, not only one of them.
func TestChangedSeveralFieldsAtOnce(t *testing.T) {
	const before = `{"c1":1,"c2":"x","c3":[1],"r1":1,"r2":null,"r3":"x","u1":"same","u2":2,"u3":null}`
	const next = `{"c1":2,"c2":"y","c3":[2],"a1":1,"a2":null,"a3":"z","u1":"same","u2":2.0,"u3":null}`
	e := newChangedEnv(t)
	rule := func(collection, method, only string) string {
		return `
    match /` + collection + `/{id} {
      allow update: if request.resource.data.diff(resource.data).` + method + `().hasOnly([` + only + `]);
    }`
	}
	body := ""
	type want struct {
		collection string
		code       int
	}
	var wants []want
	for _, set := range []struct {
		name, method string
		fields       []string
	}{
		{"added", "addedKeys", []string{"a1", "a2", "a3"}},
		{"removed", "removedKeys", []string{"r1", "r2", "r3"}},
		{"changed", "changedKeys", []string{"c1", "c2", "c3"}},
		{"unchanged", "unchangedKeys", []string{"u1", "u2", "u3"}},
	} {
		whole := ""
		for _, f := range set.fields {
			whole += `'` + f + `',`
		}
		body += rule(set.name, set.method, whole[:len(whole)-1])
		wants = append(wants, want{set.name, http.StatusOK})
		for i, missing := range set.fields {
			but := ""
			for _, f := range set.fields {
				if f != missing {
					but += `'` + f + `',`
				}
			}
			collection := set.name + string(rune('a'+i))
			body += rule(collection, set.method, but[:len(but)-1])
			wants = append(wants, want{collection, http.StatusForbidden})
		}
	}
	affected := `'a1','a2','a3','r1','r2','r3','c1','c2','c3'`
	body += rule("affected", "affectedKeys", affected) + rule("affectedless", "affectedKeys", affected[:len(affected)-5])
	body += `
    match /every/{id} {
      allow update: if request.resource.data.diff(resource.data).affectedKeys().hasAll([` + affected + `])
        && request.resource.data.diff(resource.data).addedKeys().hasAll(['a1','a2','a3'])
        && request.resource.data.diff(resource.data).removedKeys().hasAll(['r1','r2','r3'])
        && request.resource.data.diff(resource.data).changedKeys().hasAll(['c1','c2','c3'])
        && request.resource.data.diff(resource.data).unchangedKeys().hasAll(['u1','u2','u3']);
    }`
	wants = append(wants, want{"affected", http.StatusOK}, want{"affectedless", http.StatusForbidden}, want{"every", http.StatusOK})
	e.useRules(body)
	for _, w := range wants {
		path := w.collection + "/" + e.nextID("several")
		e.seedRaw(path, before)
		code, answer := e.sendRaw(&Claims{Sub: "alice"}, http.MethodPut, "/v1/documents/"+path, next)
		e.expectStatus("several fields at once, rule "+w.collection, code, w.code, answer)
	}
}

// TestChangedTextAndTime: a time and a text that reads the same are two values.
func TestChangedTextAndTime(t *testing.T) {
	const at = "2026-03-04T05:06:07.123456Z"
	e := newChangedEnv(t)
	e.useRules(changedRestSame + changedRestMust)
	text := changedRestValue{data: `{"n":"` + at + `"}`}
	stamp := changedRestValue{data: `{"n":"` + at + `"}`, types: `{"n":"timestamp"}`}
	later := changedRestValue{data: `{"n":"2026-03-04T05:06:07.123457Z"}`, types: `{"n":"timestamp"}`}
	e.replaced("a text becomes a time", text, stamp, true)
	e.replaced("a time becomes a text", stamp, text, true)
	e.replaced("the same time again", stamp, stamp, false)
	e.replaced("the same text again", text, text, false)
	e.replaced("a time one microsecond later", stamp, later, true)
}

// TestChangedRepeatedElements: a list that says an element once more is another list, at any depth.
func TestChangedRepeatedElements(t *testing.T) {
	e := newChangedEnv(t)
	e.useRules(changedRestSame + changedRestMust)
	for _, c := range []struct {
		name, one, other string
	}{
		{"[a] and [a,a]", `["a"]`, `["a","a"]`},
		{"[a,b] and [a,b,b]", `["a","b"]`, `["a","b","b"]`},
		{"[a,b] and [a,b,a]", `["a","b"]`, `["a","b","a"]`},
		{"[] and [null]", `[]`, `[null]`},
		{"[1,1] and [1]", `[1,1]`, `[1]`},
		{"in a map", `{"l":["a"]}`, `{"l":["a","a"]}`},
		{"in a map in a list", `[{"l":["a"]}]`, `[{"l":["a","a"]}]`},
	} {
		one, other := changedRestValue{data: `{"n":` + c.one + `}`}, changedRestValue{data: `{"n":` + c.other + `}`}
		e.replaced(c.name+", longer", one, other, true)
		e.replaced(c.name+", shorter", other, one, true)
		e.replaced(c.name+", the same again", other, other, false)
	}
}

// TestChangedLargeNumbersInside: whole numbers past 2^53 stay exact inside maps and lists too.
func TestChangedLargeNumbersInside(t *testing.T) {
	const even, odd = "9007199254740992", "9007199254740993"
	e := newChangedEnv(t)
	e.useRules(changedRestSame + changedRestMust)
	for _, c := range []struct{ name, before, after string }{
		{"in a map", `{"k":`, `}`},
		{"in a list", `[1,`, `]`},
		{"in a map in a list", `[{"k":`, `}]`},
		{"in a list in a map", `{"k":[`, `]}`},
	} {
		small := changedRestValue{data: `{"n":` + c.before + even + c.after + `}`}
		large := changedRestValue{data: `{"n":` + c.before + odd + c.after + `}`}
		e.replaced(c.name+", one more", small, large, true)
		e.replaced(c.name+", one less", large, small, true)
		e.replaced(c.name+", the same", large, large, false)
	}
}

// TestChangedAfterImportingAgain: rules that were imported before keep refusing a write that names an unchanged
// owner, and the same rules imported again let it through.
func TestChangedAfterImportingAgain(t *testing.T) {
	const before = `{"owner":"alice","title":"old"}`
	const next = `{"owner":"alice","title":"new"}`
	alice := &Claims{Sub: "alice"}
	e := newChangedEnv(t)
	dir := t.TempDir()
	for name, content := range map[string]string{
		"schema.cedarschema": `entity User;
entity Workload;
entity Collection;
entity Posts in [Collection] {
  "__keys__"?: Set<String>,
  "owner"?: String,
  "title"?: String,
};
type FirestoreContext = {
  "params"?: { "id"?: String },
  "updateMask"?: Set<String>,
};
action "create", "update" appliesTo {
  principal: [User, Workload],
  resource: [Posts],
  context: FirestoreContext,
};
`,
		"policies.cedar": `permit(principal is Workload, action, resource is Posts);
permit(principal is User, action == Action::"update", resource is Posts)
when { context has updateMask && !(context.updateMask.containsAny(["owner"])) };
`,
		"paths.json": `{"version":1,"workloads":true,"types":[{"name":"Posts","template":"posts/{id}","collection":"posts",
"fields":{"owner":{"kind":"String"},"title":{"kind":"String"}}}],"matches":["posts/{id}"]}
`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	e.api.Rules, e.api.Firestore = rules.New(rs), m
	kept := "posts/" + e.nextID("again")
	e.seedRaw(kept, before)
	code, body := e.sendRaw(alice, http.MethodPatch, "/v1/documents/"+kept, next)
	e.expectStatus("the old import, unchanged owner named", code, http.StatusForbidden, body)

	e.useRules(`
    match /posts/{id} {
      allow update: if !request.resource.data.diff(resource.data).affectedKeys().hasAny(['owner']);
    }`)
	code, body = e.sendRaw(alice, http.MethodPatch, "/v1/documents/"+kept, next)
	e.expectStatus("imported again, unchanged owner named", code, http.StatusOK, body)
	code, body = e.sendRaw(alice, http.MethodPatch, "/v1/documents/"+kept, `{"owner":"bob","title":"new"}`)
	e.expectStatus("imported again, another owner", code, http.StatusForbidden, body)
}
