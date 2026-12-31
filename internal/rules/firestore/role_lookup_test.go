package firestore_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/cedar-policy/cedar-go/types"

	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

const roleLookupHead = "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n"

type roleLookupDocLoader struct {
	colls map[string]string
	docs  map[string]map[string]any
}

func newRoleLookupLoader(m *firestore.Manifest, docs map[string]map[string]any) roleLookupDocLoader {
	colls := map[string]string{}
	for _, ti := range m.Types {
		if ti.Collection != "" {
			colls[ti.Name] = ti.Collection
		}
	}
	return roleLookupDocLoader{colls: colls, docs: docs}
}

func (l roleLookupDocLoader) Load(_ context.Context, uid types.EntityUID) (*rules.Loaded, error) {
	coll, ok := l.colls[string(uid.Type)]
	if !ok {
		return nil, nil
	}
	doc, ok := l.docs[coll+"/"+string(uid.ID)]
	if !ok {
		return nil, nil
	}
	return &rules.Loaded{
		Attrs:   doc,
		Parents: []types.EntityUID{types.NewEntityUID("Collection", types.String(coll))},
	}, nil
}

func roleLookupImport(t *testing.T, body string) (*firestore.Result, *rules.Engine) {
	t.Helper()
	src := roleLookupHead + body + "\n  }\n}\n"
	res, err := firestore.Translate(src, firestore.DefaultOptions())
	if err != nil {
		t.Fatalf("Translate failed: %v\n%s", err, src)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatalf("WriteDir failed: %v", err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatalf("LoadDir failed: %v\n%s\n%s", err, res.Schema, res.Policies)
	}
	m, err := firestore.LoadManifest(dir)
	if err != nil {
		t.Fatalf("LoadManifest failed: %v", err)
	}
	res.Manifest = m
	return res, rules.New(rs)
}

func roleLookupEval(t *testing.T, m *firestore.Manifest, eng *rules.Engine, uid string, claims map[string]any, action, path string, oldDoc, nextDoc map[string]any, stored map[string]map[string]any) bool {
	t.Helper()
	eng.Loader = newRoleLookupLoader(m, stored)
	op := firestore.Op{
		Path:  path,
		Old:   oldDoc,
		Next:  nextDoc,
		UID:   uid,
		Token: claims,
		Read: func(p string) (map[string]any, error) {
			return stored[p], nil
		},
	}
	resRef, rctx, err := m.Request(op)
	if err != nil {
		t.Fatalf("Request(%s %s): %v", action, path, err)
	}
	subj := rules.Ref{Type: "Guest", ID: "anonymous", Properties: map[string]any{}}
	if uid != "" {
		props := map[string]any{"uid": uid, "roles": []any{}, "emailVerified": true}
		if shaped := m.ShapeToken(claims); shaped != nil {
			props["token"] = shaped
		}
		subj = rules.Ref{Type: "User", ID: "fb-" + uid, Properties: props}
	}
	d, err := eng.Evaluate(t.Context(), rules.Request{
		Subject:  subj,
		Action:   action,
		Resource: resRef,
		Context:  rctx,
	})
	if err != nil {
		t.Fatalf("Evaluate(%s %s, uid=%q): %v", action, path, uid, err)
	}
	return d.Allow
}

// TestRoleLookupImportAndUnsupported checks that supported dynamic map lookups
// and list entries translate cleanly while computed map keys and nested indices
// stay dropped and reported on their exact line.
func TestRoleLookupImportAndUnsupported(t *testing.T) {
	role := fmt.Sprintf("editor_%d", rand.IntN(9000)+1000)
	altRole := fmt.Sprintf("owner_%d", rand.IntN(9000)+1000)
	uid := fmt.Sprintf("u%d", rand.IntN(9000)+1000)

	supported := fmt.Sprintf(`    function getRole(rsc) {
      return rsc.data.roles[request.auth.uid];
    }
    function memberLevel(rsc) {
      let m = rsc.data.members[request.auth.uid];
      return m.level;
    }
    match /docs/{id} {
      allow update: if resource.data.roles[request.auth.uid] == '%s';
      allow create: if request.resource.data.roles[request.auth.uid] == '%s';
      allow get: if getRole(resource) in ['%s', '%s']
                 || resource.data.roles.get(request.auth.uid, '') == '%s';
      allow delete: if resource.data[request.auth.uid] == '%s';
    }
    match /members/{id} {
      allow get: if memberLevel(resource) >= 2 && resource.data.members[request.auth.uid] is map;
    }
    match /orgs/{orgId}/notes/{id} {
      allow get: if request.auth.token.roles[orgId] == '%s';
      allow update: if get(/databases/$(database)/documents/projects/$(orgId)).data.roles[request.auth.uid] != 'banned';
    }
    match /byfield/{id} {
      allow get: if resource.data.roles[resource.data.keyField] == '%s';
    }
    match /projects/{pid} {
      allow get: if resource.data.roles['static'] == '%s';
    }
    match /dates/{id} {
      allow create: if request.time < timestamp.date(int(request.resource.data.day.split('-')[0]), int(request.resource.data.day.split('-')[1]), int(request.resource.data.day.split('-')[2]));
    }`, role, altRole, role, altRole, role, altRole, role, role, role)

	res, eng := roleLookupImport(t, supported)
	if r := res.Report; r.Translated != r.Allows || r.Partial != 0 || r.Dropped != 0 || len(r.Issues) != 0 {
		t.Fatalf("expected full translation with no issues, got:\n%s", r.Markdown())
	}
	if !roleLookupEval(t, res.Manifest, eng, uid, nil, "update", "docs/d1",
		map[string]any{"roles": map[string]any{uid: role}},
		map[string]any{"roles": map[string]any{uid: role}}, nil) {
		t.Fatalf("expected update to allow matching role %q", role)
	}

	for _, tc := range []struct {
		name, rule     string
		doc, next, tok map[string]any
	}{
		{
			name: "list index resource",
			rule: fmt.Sprintf("match /c/{id} { allow get: if resource.data.tags[0] == '%s'; }", role),
			doc:  map[string]any{"tags": []any{role}},
		},
		{
			name: "list index request",
			rule: fmt.Sprintf("match /c/{id} { allow create: if request.resource.data.tags[1] == '%s'; }", role),
			next: map[string]any{"tags": []any{"x", role}},
		},
		{
			name: "list index claim",
			rule: fmt.Sprintf("match /c/{id} { allow get: if request.auth.token.groups[0] == '%s'; }", role),
			doc:  map[string]any{"ok": true},
			tok:  map[string]any{"groups": []any{role}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, e := roleLookupImport(t, "    "+tc.rule)
			if r.Report.Translated != 1 || len(r.Report.Issues) != 0 {
				t.Fatal(r.Report.Markdown())
			}
			action := "get"
			if tc.next != nil {
				action = "create"
			}
			if !roleLookupEval(t, r.Manifest, e, uid, tc.tok, action, "c/x1", tc.doc, tc.next, nil) {
				t.Error("matching list entry refused")
			}
		})
	}

	// Unsupported forms must stay dropped, reported on their exact line, and deny.
	unsupported := []struct {
		name string
		rule string
		doc  map[string]any
		next map[string]any
		tok  map[string]any
	}{
		{
			name: "computed key concat",
			rule: fmt.Sprintf("match /c/{id} { allow get: if resource.data.roles['u_' + request.auth.uid] == '%s'; }", role),
			doc:  map[string]any{"roles": map[string]any{"u_" + uid: role}},
		},
		{
			name: "computed key slice",
			rule: fmt.Sprintf("match /c/{id} { allow get: if resource.data.roles[request.auth.uid[0:2]] == '%s'; }", role),
			doc:  map[string]any{"roles": map[string]any{uid[:2]: role}},
		},
		{
			name: "computed key trim",
			rule: fmt.Sprintf("match /c/{id} { allow get: if resource.data.roles[request.auth.uid.trim()] == '%s'; }", role),
			doc:  map[string]any{"roles": map[string]any{uid: role}},
		},
		{
			name: "computed key in map.get",
			rule: fmt.Sprintf("match /c/{id} { allow get: if resource.data.roles.get('u_' + request.auth.uid, '') == '%s'; }", role),
			doc:  map[string]any{"roles": map[string]any{"u_" + uid: role}},
		},
		{
			name: "index in index resource",
			rule: fmt.Sprintf("match /c/{id} { allow get: if resource.data.roles[resource.data.aliases[request.auth.uid]] == '%s'; }", role),
			doc: map[string]any{
				"aliases": map[string]any{uid: "k1"},
				"roles":   map[string]any{"k1": role},
			},
		},
		{
			name: "index in index claim",
			rule: fmt.Sprintf("match /c/{id} { allow get: if resource.data.roles[request.auth.token.aliases[id]] == '%s'; }", role),
			doc:  map[string]any{"roles": map[string]any{"k1": role}},
			tok:  map[string]any{"aliases": map[string]any{"x1": "k1"}},
		},
		{
			name: "index in index map.get",
			rule: fmt.Sprintf("match /c/{id} { allow get: if resource.data.roles.get(resource.data.aliases[request.auth.uid], '') == '%s'; }", role),
			doc: map[string]any{
				"aliases": map[string]any{uid: "k1"},
				"roles":   map[string]any{"k1": role},
			},
		},
	}

	for _, tc := range unsupported {
		t.Run(tc.name, func(t *testing.T) {
			pad := rand.IntN(4) + 1
			wantLine := 4 + pad
			body := strings.Repeat("    // pad\n", pad) + "    " + tc.rule
			r, e := roleLookupImport(t, body)
			if r.Report.Dropped != 1 || r.Report.Translated != 0 {
				t.Fatalf("expected dropped=1 translated=0, got %+v\n%s", r.Report, r.Report.Markdown())
			}
			found := false
			for _, iss := range r.Report.Issues {
				if iss.Line == wantLine && iss.Severity == firestore.SevUntranslated {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("expected untranslated issue on line %d, got %+v", wantLine, r.Report.Issues)
			}
			act := "get"
			if tc.next != nil {
				act = "create"
			}
			if roleLookupEval(t, r.Manifest, e, uid, tc.tok, act, "c/x1", tc.doc, tc.next, nil) {
				t.Fatalf("dropped rule must deny at runtime")
			}
		})
	}
}

// TestRoleLookupEvalSemantics checks ==, !=, !, in, is, null comparison,
// dynamic-vs-dynamic comparison, map.get default handling, nested field reads,
// and dotted key semantics directly through the rules translator and engine.
func TestRoleLookupEvalSemantics(t *testing.T) {
	role := fmt.Sprintf("ed_%d", rand.IntN(9000)+1000)
	otherRole := fmt.Sprintf("vw_%d", rand.IntN(9000)+1000)
	defRole := fmt.Sprintf("def_%d", rand.IntN(90000)+1000)
	defRole2 := fmt.Sprintf("alt_%d", rand.IntN(900000)+1000)
	uid := fmt.Sprintf("u_%d", rand.IntN(9000)+1000)
	otherUID := fmt.Sprintf("decoy_%d", rand.IntN(9000)+1000)
	docID := fmt.Sprintf("doc_%d", rand.IntN(9000)+1000)
	dotA := fmt.Sprintf("a%d", rand.IntN(900)+100)
	dotB := fmt.Sprintf("b%d", rand.IntN(900)+100)
	dotUID := dotA + "." + dotB
	minLevel := int64(rand.IntN(4) + 2)
	minRank := int64(rand.IntN(4) + 6)
	targetNum := int64(rand.IntN(5) + 2)

	body := fmt.Sprintf(`    match /eq/{id} { allow get: if resource.data.roles[request.auth.uid] == '%s'; }
    match /eqrev/{id} { allow get: if '%s' == resource.data.roles[request.auth.uid]; }
    match /ne/{id} { allow get: if resource.data.roles[request.auth.uid] != '%s'; }
    match /nerev/{id} { allow get: if '%s' != resource.data.roles[request.auth.uid]; }
    match /noteq/{id} { allow get: if !(resource.data.roles[request.auth.uid] == '%s'); }
    match /notne/{id} { allow get: if !(resource.data.roles[request.auth.uid] != '%s'); }
    match /eqor/{id} { allow get: if resource.data.roles[request.auth.uid] == '%s' || resource.data.roles[request.auth.uid] == '%s'; }
    match /numeq/{id} { allow get: if resource.data.roles[request.auth.uid] == %d; }
    match /numne/{id} { allow get: if resource.data.roles[request.auth.uid] != %d; }
    match /booleq/{id} { allow get: if resource.data.roles[request.auth.uid] == true; }
    match /boolne/{id} { allow get: if resource.data.roles[request.auth.uid] != true; }
    match /numin/{id} { allow get: if resource.data.roles[request.auth.uid] in [1, %d]; }
    match /numnotin/{id} { allow get: if !(resource.data.roles[request.auth.uid] in [1, %d]); }
    match /uideq/{id} { allow get: if resource.data.roles[request.auth.uid] == request.auth.uid; }
    match /uidne/{id} { allow get: if resource.data.roles[request.auth.uid] != request.auth.uid; }
    match /parameq/{id} { allow get: if resource.data.roles[request.auth.uid] == id; }
    match /isnull/{id} { allow get: if resource.data.roles[request.auth.uid] == null; }
    match /notnull/{id} { allow get: if resource.data.roles[request.auth.uid] != null; }
    match /inlist/{id} { allow get: if resource.data.roles[request.auth.uid] in ['%s', '%s']; }
    match /notin/{id} { allow get: if !(resource.data.roles[request.auth.uid] in ['%s', '%s']); }
    match /isstr/{id} { allow get: if resource.data.roles[request.auth.uid] is string; }
    match /notisstr/{id} { allow get: if !(resource.data.roles[request.auth.uid] is string); }
    match /isint/{id} { allow get: if resource.data.roles[request.auth.uid] is int; }
    match /isflt/{id} { allow get: if resource.data.roles[request.auth.uid] is float; }
    match /isnum/{id} { allow get: if resource.data.roles[request.auth.uid] is number; }
    match /isbool/{id} { allow get: if resource.data.roles[request.auth.uid] is bool; }
    match /islist/{id} { allow get: if resource.data.roles[request.auth.uid] is list; }
    match /ismap/{id} { allow get: if resource.data.roles[request.auth.uid] is map; }
    match /getdef/{id} { allow get: if resource.data.roles.get(request.auth.uid, '%s') == '%s'; }
    match /getdef2/{id} { allow get: if resource.data.roles.get(request.auth.uid, '%s') == '%s'; }
    match /getne/{id} { allow get: if resource.data.roles.get(request.auth.uid, '%s') != '%s'; }
    match /getstr/{id} { allow get: if resource.data.roles.get(request.auth.uid, '%s') is string; }
    match /field/{id} { allow get: if resource.data.members[request.auth.uid].level >= %d; }
    match /fieldtwo/{id} { allow get: if resource.data.members[request.auth.uid].level >= %d && resource.data.members[request.auth.uid].rank >= %d; }
    match /fieldrev/{id} { allow get: if %d <= resource.data.members[request.auth.uid].level; }
    match /notfield/{id} { allow get: if !(resource.data.members[request.auth.uid].level >= %d); }
    match /same/{id} {
      allow update: if resource.data.roles[request.auth.uid] == request.resource.data.roles[request.auth.uid];
      allow delete: if resource.data.roles[request.auth.uid] != resource.data.otherRoles[request.auth.uid];
    }`,
		role, role, role, role, role, role,
		role, otherRole,
		targetNum, targetNum, targetNum, targetNum,
		role, otherRole, role, otherRole,
		defRole, defRole, defRole2, defRole2, defRole, role, defRole,
		minLevel, minLevel, minRank, minLevel, minLevel)

	res, eng := roleLookupImport(t, body)
	if r := res.Report; r.Translated != r.Allows || len(r.Issues) != 0 {
		t.Fatalf("expected full translation, got:\n%s", r.Markdown())
	}

	check := func(name, coll, who string, doc map[string]any, want bool) {
		t.Helper()
		got := roleLookupEval(t, res.Manifest, eng, who, nil, "get", coll+"/"+docID, doc, nil, nil)
		if got != want {
			t.Errorf("%s (%s, uid=%q): got %v, want %v (doc=%#v)", name, coll, who, got, want, doc)
		}
	}

	// Matching string, different string, other types, missing key, missing/non-map roles.
	// Decoy entries under otherUID prevent any fix that ignores the lookup key.
	docMatch := map[string]any{"roles": map[string]any{otherUID: otherRole, uid: role}}
	docOther := map[string]any{"roles": map[string]any{otherUID: role, uid: otherRole}}
	docThird := map[string]any{"roles": map[string]any{otherUID: role, uid: "third"}}
	docInt := map[string]any{"roles": map[string]any{otherUID: role, uid: int64(42)}}
	docFloat := map[string]any{"roles": map[string]any{otherUID: role, uid: 3.5}}
	docBool := map[string]any{"roles": map[string]any{otherUID: role, uid: true}}
	docNull := map[string]any{"roles": map[string]any{otherUID: role, uid: nil}}
	docListVal := map[string]any{"roles": map[string]any{otherUID: role, uid: []any{"a", "b"}}}
	docMapVal := map[string]any{"roles": map[string]any{otherUID: role, uid: map[string]any{"x": 1, "y": 2}}}
	docMissingKey := map[string]any{"roles": map[string]any{otherUID: role}}
	docNoRoles := map[string]any{"other": 1}
	docRolesList := map[string]any{"roles": []any{role, uid}}
	docRolesText := map[string]any{"roles": role}

	// == and != and !
	check("eq match", "eq", uid, docMatch, true)
	check("eqrev match", "eqrev", uid, docMatch, true)
	check("eq other", "eq", uid, docOther, false)
	check("eq int", "eq", uid, docInt, false)
	check("eq null", "eq", uid, docNull, false)
	check("eq missing key", "eq", uid, docMissingKey, false)
	check("eq missing roles", "eq", uid, docNoRoles, false)
	check("eq list roles", "eq", uid, docRolesList, false)
	check("eq text roles", "eq", uid, docRolesText, false)
	check("eq guest", "eq", "", docMatch, false)

	check("ne match", "ne", uid, docMatch, false)
	check("nerev match", "nerev", uid, docMatch, false)
	check("nerev int", "nerev", uid, docInt, true)
	check("nerev missing key", "nerev", uid, docMissingKey, false)
	check("eqor role", "eqor", uid, docMatch, true)
	check("eqor other", "eqor", uid, docOther, true)
	check("eqor third", "eqor", uid, docThird, false)
	check("eqor missing", "eqor", uid, docMissingKey, false)

	// Number and bool == / != and numeric in with wrong-kind values.
	docTwo := map[string]any{"roles": map[string]any{otherUID: int64(99), uid: targetNum}}
	docTwoFlt := map[string]any{"roles": map[string]any{otherUID: int64(99), uid: float64(targetNum)}}
	docTwoStr := map[string]any{"roles": map[string]any{otherUID: targetNum, uid: fmt.Sprintf("%d", targetNum)}}
	docFalse := map[string]any{"roles": map[string]any{otherUID: true, uid: false}}
	docTrueStr := map[string]any{"roles": map[string]any{otherUID: true, uid: "true"}}
	check("numeq match", "numeq", uid, docTwo, true)
	check("numeq float match", "numeq", uid, docTwoFlt, true)
	check("numeq str", "numeq", uid, docTwoStr, false)
	check("numeq null", "numeq", uid, docNull, false)
	check("numeq missing", "numeq", uid, docMissingKey, false)
	check("numne match", "numne", uid, docTwo, false)
	check("numne float match", "numne", uid, docTwoFlt, false)
	check("numne str", "numne", uid, docTwoStr, true)
	check("numne null", "numne", uid, docNull, true)
	check("numne missing", "numne", uid, docMissingKey, false)
	check("booleq true", "booleq", uid, docBool, true)
	check("booleq false", "booleq", uid, docFalse, false)
	check("booleq str true", "booleq", uid, docTrueStr, false)
	check("boolne true", "boolne", uid, docBool, false)
	check("boolne false", "boolne", uid, docFalse, true)
	check("boolne str true", "boolne", uid, docTrueStr, true)
	check("boolne null", "boolne", uid, docNull, true)
	check("boolne missing", "boolne", uid, docMissingKey, false)
	check("numin match", "numin", uid, docTwo, true)
	check("numin str", "numin", uid, docTwoStr, false)
	check("numin missing", "numin", uid, docMissingKey, false)
	check("numnotin match", "numnotin", uid, docTwo, false)
	check("numnotin str", "numnotin", uid, docTwoStr, true)
	check("numnotin null", "numnotin", uid, docNull, true)
	check("numnotin missing", "numnotin", uid, docMissingKey, false)

	// Comparison against request.auth.uid and path wildcard.
	docOwnUID := map[string]any{"roles": map[string]any{otherUID: "x", uid: uid}}
	check("uideq match", "uideq", uid, docOwnUID, true)
	check("uideq int", "uideq", uid, docInt, false)
	check("uideq missing", "uideq", uid, docMissingKey, false)
	check("uidne match", "uidne", uid, docOwnUID, false)
	check("uidne int", "uidne", uid, docInt, true)
	check("uidne null", "uidne", uid, docNull, true)
	check("uidne missing", "uidne", uid, docMissingKey, false)
	check("parameq match", "parameq", uid, map[string]any{"roles": map[string]any{otherUID: "x", uid: docID}}, true)
	check("parameq mismatch", "parameq", uid, docMatch, false)
	check("parameq missing", "parameq", uid, docMissingKey, false)
	check("ne other", "ne", uid, docOther, true)
	check("ne int", "ne", uid, docInt, true)
	check("ne float", "ne", uid, docFloat, true)
	check("ne bool", "ne", uid, docBool, true)
	check("ne null", "ne", uid, docNull, true)
	check("ne missing key", "ne", uid, docMissingKey, false)
	check("ne missing roles", "ne", uid, docNoRoles, false)
	check("ne list roles", "ne", uid, docRolesList, false)
	check("ne text roles", "ne", uid, docRolesText, false)
	check("ne guest", "ne", "", docMatch, false)

	check("noteq match", "noteq", uid, docMatch, false)
	check("noteq other", "noteq", uid, docOther, true)
	check("noteq int", "noteq", uid, docInt, true)
	check("noteq null", "noteq", uid, docNull, true)
	check("noteq missing key", "noteq", uid, docMissingKey, false)
	check("noteq missing roles", "noteq", uid, docNoRoles, false)
	check("noteq list roles", "noteq", uid, docRolesList, false)
	check("noteq text roles", "noteq", uid, docRolesText, false)

	check("notne match", "notne", uid, docMatch, true)
	check("notne int", "notne", uid, docInt, false)
	check("notne missing key", "notne", uid, docMissingKey, false)
	check("notne missing roles", "notne", uid, docNoRoles, false)

	// null comparison
	check("isnull null", "isnull", uid, docNull, true)
	check("isnull str", "isnull", uid, docMatch, false)
	check("isnull missing key", "isnull", uid, docMissingKey, false)
	check("notnull str", "notnull", uid, docMatch, true)
	check("notnull int", "notnull", uid, docInt, true)
	check("notnull null", "notnull", uid, docNull, false)
	check("notnull missing key", "notnull", uid, docMissingKey, false)

	// in and !in
	check("in match", "inlist", uid, docMatch, true)
	check("in other", "inlist", uid, docOther, true)
	check("in third", "inlist", uid, docThird, false)
	check("in int", "inlist", uid, docInt, false)
	check("in null", "inlist", uid, docNull, false)
	check("in missing key", "inlist", uid, docMissingKey, false)
	check("notin match", "notin", uid, docMatch, false)
	check("notin third", "notin", uid, docThird, true)
	check("notin int", "notin", uid, docInt, true)
	check("notin null", "notin", uid, docNull, true)
	check("notin missing key", "notin", uid, docMissingKey, false)
	check("notin list roles", "notin", uid, docRolesList, false)

	// is type checks
	check("isstr str", "isstr", uid, docMatch, true)
	check("isstr int", "isstr", uid, docInt, false)
	check("isstr null", "isstr", uid, docNull, false)
	check("isstr missing", "isstr", uid, docMissingKey, false)
	check("notisstr str", "notisstr", uid, docMatch, false)
	check("notisstr int", "notisstr", uid, docInt, true)
	check("notisstr null", "notisstr", uid, docNull, true)
	check("notisstr missing", "notisstr", uid, docMissingKey, false)
	check("notisstr list roles", "notisstr", uid, docRolesList, false)

	check("isint int", "isint", uid, docInt, true)
	check("isint float", "isint", uid, docFloat, false)
	check("isint str", "isint", uid, docMatch, false)
	check("isflt float", "isflt", uid, docFloat, true)
	check("isflt int", "isflt", uid, docInt, false)
	check("isnum int", "isnum", uid, docInt, true)
	check("isnum float", "isnum", uid, docFloat, true)
	check("isnum str", "isnum", uid, docMatch, false)
	check("isbool bool", "isbool", uid, docBool, true)
	check("isbool str", "isbool", uid, docMatch, false)
	check("islist list", "islist", uid, docListVal, true)
	check("islist map", "islist", uid, docMapVal, false)
	check("ismap map", "ismap", uid, docMapVal, true)
	check("ismap list", "ismap", uid, docListVal, false)

	// map.get(uid, defRole) and second distinct default defRole2 on same map+key
	check("getdef missing key uses default", "getdef", uid, docMissingKey, true)
	check("getdef2 missing key uses distinct default", "getdef2", uid, docMissingKey, true)
	check("getdef2 present defRole does not match defRole2", "getdef2", uid, map[string]any{"roles": map[string]any{uid: defRole}}, false)
	check("getdef present match", "getdef", uid, map[string]any{"roles": map[string]any{uid: defRole}}, true)
	check("getdef present other", "getdef", uid, docMatch, false)
	check("getdef present int does not use default", "getdef", uid, docInt, false)
	check("getdef present null does not use default", "getdef", uid, docNull, false)
	check("getdef missing roles fails", "getdef", uid, docNoRoles, false)
	check("getdef list roles fails", "getdef", uid, docRolesList, false)
	check("getdef text roles fails", "getdef", uid, docRolesText, false)
	check("getdef guest fails", "getdef", "", docMissingKey, false)
	check("getne present int is ne role", "getne", uid, docInt, true)
	check("getne present null is ne role", "getne", uid, docNull, true)
	check("getne missing key uses default", "getne", uid, docMissingKey, true)
	check("getne missing roles fails", "getne", uid, docNoRoles, false)
	check("getstr missing key uses default", "getstr", uid, docMissingKey, true)
	check("getstr present int is not string", "getstr", uid, docInt, false)

	// Nested field read members[uid].level >= minLevel (and two distinct fields on same entry)
	check("field ge exact", "field", uid, map[string]any{"members": map[string]any{otherUID: map[string]any{"level": int64(0)}, uid: map[string]any{"level": minLevel}}}, true)
	check("fieldtwo both ok", "fieldtwo", uid, map[string]any{"members": map[string]any{uid: map[string]any{"level": minLevel, "rank": minRank}}}, true)
	check("fieldtwo rank low", "fieldtwo", uid, map[string]any{"members": map[string]any{uid: map[string]any{"level": minLevel, "rank": minRank - 1}}}, false)
	check("fieldtwo level low", "fieldtwo", uid, map[string]any{"members": map[string]any{uid: map[string]any{"level": minLevel - 1, "rank": minRank}}}, false)
	check("fieldrev le exact", "fieldrev", uid, map[string]any{"members": map[string]any{uid: map[string]any{"level": minLevel}}}, true)
	check("fieldrev le below", "fieldrev", uid, map[string]any{"members": map[string]any{uid: map[string]any{"level": minLevel - 1}}}, false)
	check("field ge above float", "field", uid, map[string]any{"members": map[string]any{uid: map[string]any{"level": float64(minLevel) + 0.5}}}, true)
	check("field ge below", "field", uid, map[string]any{"members": map[string]any{uid: map[string]any{"level": minLevel - 1}}}, false)
	check("notfield below", "notfield", uid, map[string]any{"members": map[string]any{uid: map[string]any{"level": minLevel - 1}}}, true)
	check("notfield non-num level fails", "notfield", uid, map[string]any{"members": map[string]any{uid: map[string]any{"level": "high"}}}, false)
	check("notfield missing level fails", "notfield", uid, map[string]any{"members": map[string]any{uid: map[string]any{}}}, false)
	check("notfield non-map member fails", "notfield", uid, map[string]any{"members": map[string]any{uid: minLevel}}, false)
	check("notfield missing member fails", "notfield", uid, map[string]any{"members": map[string]any{"other": map[string]any{"level": minLevel}}}, false)

	// Dotted key: a.b must not resolve nested a -> b.
	docNested := map[string]any{"roles": map[string]any{dotA: map[string]any{dotB: role}}}
	docDotted := map[string]any{"roles": map[string]any{dotUID: role}}
	docBoth := map[string]any{"roles": map[string]any{dotA: map[string]any{dotB: role}, dotUID: otherRole}}
	check("dotted nested trap eq", "eq", dotUID, docNested, false)
	check("dotted nested trap ne", "ne", dotUID, docNested, false)
	check("dotted nested trap noteq", "noteq", dotUID, docNested, false)
	check("dotted nested trap getdef", "getdef", dotUID, docNested, true)
	check("dotted literal eq", "eq", dotUID, docDotted, true)
	check("dotted both eq role", "eq", dotUID, docBoth, false)
	check("dotted both ne role", "ne", dotUID, docBoth, true)

	// Two dynamic lookups compared: resource.data.roles[uid] == request.resource.data.roles[uid]
	for _, tc := range []struct {
		name string
		old  map[string]any
		next map[string]any
		want bool
	}{
		{"same string", map[string]any{"roles": map[string]any{uid: role}}, map[string]any{"roles": map[string]any{uid: role}}, true},
		{"changed string", map[string]any{"roles": map[string]any{uid: role}}, map[string]any{"roles": map[string]any{uid: otherRole}}, false},
		{"int equals float", map[string]any{"roles": map[string]any{uid: int64(2)}}, map[string]any{"roles": map[string]any{uid: 2.0}}, true},
		{"int not equal string", map[string]any{"roles": map[string]any{uid: int64(2)}}, map[string]any{"roles": map[string]any{uid: "2"}}, false},
		{"both null", map[string]any{"roles": map[string]any{uid: nil}}, map[string]any{"roles": map[string]any{uid: nil}}, true},
		{"missing in next", map[string]any{"roles": map[string]any{uid: role}}, map[string]any{"roles": map[string]any{}}, false},
		{"missing in old", map[string]any{"roles": map[string]any{}}, map[string]any{"roles": map[string]any{uid: role}}, false},
	} {
		got := roleLookupEval(t, res.Manifest, eng, uid, nil, "update", "same/s1", tc.old, tc.next, nil)
		if got != tc.want {
			t.Errorf("same/%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
	for _, tc := range []struct {
		name string
		doc  map[string]any
		want bool
	}{
		{"dyn ne different", map[string]any{"roles": map[string]any{uid: role}, "otherRoles": map[string]any{uid: otherRole}}, true},
		{"dyn ne int vs str", map[string]any{"roles": map[string]any{uid: int64(2)}, "otherRoles": map[string]any{uid: "2"}}, true},
		{"dyn ne int vs float", map[string]any{"roles": map[string]any{uid: int64(2)}, "otherRoles": map[string]any{uid: 2.0}}, false},
		{"dyn ne missing right", map[string]any{"roles": map[string]any{uid: role}, "otherRoles": map[string]any{}}, false},
	} {
		got := roleLookupEval(t, res.Manifest, eng, uid, nil, "delete", "same/s1", tc.doc, nil, nil)
		if got != tc.want {
			t.Errorf("same-ne/%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}
