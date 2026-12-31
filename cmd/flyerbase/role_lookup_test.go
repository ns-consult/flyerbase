package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func roleLookupWriteFile(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func roleLookupJSONL(t *testing.T, rows ...map[string]any) string {
	t.Helper()
	var b strings.Builder
	for _, row := range rows {
		raw, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(raw)
		b.WriteByte('\n')
	}
	return b.String()
}

// TestRoleLookupRulesImportAndReplay verifies that flyerbase rules import
// translates dynamic map lookups at 100% coverage, still drops unsupported
// indexing, and that flyerbase rules replay agrees with Firestore across all
// map sources, key sources, map.get defaults, nested fields, wrong types,
// missing keys, and dotted keys.
func TestRoleLookupRulesImportAndReplay(t *testing.T) {
	roleEd := fmt.Sprintf("editor-%d", rand.IntN(9000)+1000)
	roleVw := fmt.Sprintf("viewer-%d", rand.IntN(9000)+1000)
	roleDef := fmt.Sprintf("guest-%d", rand.IntN(9000)+1000)
	uid := fmt.Sprintf("u-%d", rand.IntN(9000)+1000)
	dotA := fmt.Sprintf("a%d", rand.IntN(900)+100)
	dotB := fmt.Sprintf("b%d", rand.IntN(900)+100)
	dotUID := dotA + "." + dotB
	org := fmt.Sprintf("org-%d", rand.IntN(9000)+1000)

	rulesText := fmt.Sprintf(`rules_version = '2';
service cloud.firestore {
  match /databases/{database}/documents {
    match /docs/{id} {
      allow update: if resource.data.roles[request.auth.uid] == '%s'
                    && request.resource.data.roles[request.auth.uid] == '%s';
      allow create: if request.resource.data.roles[request.auth.uid] == '%s';
      allow get: if resource.data.roles[request.auth.uid] != '%s';
      allow delete: if resource.data.roles.get(request.auth.uid, '%s') == '%s';
    }
    match /members/{id} {
      allow get: if resource.data.members[request.auth.uid].level >= 2;
    }
    match /orgs/{orgId}/notes/{id} {
      allow get: if request.auth.token.roles[orgId] in ['%s', '%s'];
    }
    match /tasks/{id} {
      allow get: if get(/databases/$(database)/documents/projects/$(resource.data.projectId)).data.roles[request.auth.uid] == '%s';
    }
    match /projects/{pid} {
      allow get: if false;
    }
  }
}
`, roleEd, roleEd, roleEd, roleVw, roleDef, roleDef, roleEd, roleVw, roleEd)

	rulesDir := filepath.Join(t.TempDir(), "rules")
	var out, errOut bytes.Buffer
	if err := rulesCmd([]string{"import", "-min-coverage", "100", "-out", rulesDir, roleLookupWriteFile(t, "firestore.rules", rulesText)}, &out, &errOut); err != nil {
		t.Fatalf("rules import -min-coverage 100 failed: %v\n%s%s", err, &out, &errOut)
	}

	// Unsupported indexing must still fail -min-coverage 100.
	for name, bad := range map[string]string{
		"position":   `match /a/{id} { allow get: if resource.data.tags[resource.data.tags.size() - 2] == 'x'; }`,
		"computed":   `match /a/{id} { allow get: if resource.data.roles['u_' + request.auth.uid] == 'x'; }`,
		"indexInIdx": `match /a/{id} { allow get: if resource.data.roles[resource.data.alias[request.auth.uid]] == 'x'; }`,
	} {
		badSrc := "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n    " + bad + "\n  }\n}\n"
		out.Reset()
		errOut.Reset()
		err := rulesCmd([]string{"import", "-min-coverage", "100", "-out", filepath.Join(t.TempDir(), name), roleLookupWriteFile(t, name+".rules", badSrc)}, &out, &errOut)
		if err == nil {
			t.Fatalf("expected rules import -min-coverage 100 to fail for %s\n%s", name, &out)
		}
	}

	const at = "2026-08-01T12:00:00Z"
	docs := map[string]any{
		"docs/d_ed":                 map[string]any{"roles": map[string]any{uid: roleEd}, "title": "v1"},
		"docs/d_vw":                 map[string]any{"roles": map[string]any{uid: roleVw}, "title": "v1"},
		"docs/d_num":                map[string]any{"roles": map[string]any{uid: 7}},
		"docs/d_null":               map[string]any{"roles": map[string]any{uid: nil}},
		"docs/d_miss":               map[string]any{"roles": map[string]any{"someone": roleEd}},
		"docs/d_noroles":            map[string]any{"title": "no map"},
		"docs/d_list":               map[string]any{"roles": []any{roleEd}},
		"docs/d_text":               map[string]any{"roles": roleEd},
		"docs/d_dot_trap":           map[string]any{"roles": map[string]any{dotA: map[string]any{dotB: roleEd}}},
		"docs/d_dot_ok":             map[string]any{"roles": map[string]any{dotUID: roleEd}},
		"members/m_hi":              map[string]any{"members": map[string]any{uid: map[string]any{"level": 3}}},
		"members/m_lo":              map[string]any{"members": map[string]any{uid: map[string]any{"level": 1}}},
		"members/m_str":             map[string]any{"members": map[string]any{uid: map[string]any{"level": "3"}}},
		"projects/p1":               map[string]any{"roles": map[string]any{uid: roleEd}},
		"projects/p_bad":            map[string]any{"roles": []any{roleEd}},
		"tasks/t_ok":                map[string]any{"projectId": "p1"},
		"tasks/t_bad":               map[string]any{"projectId": "p_bad"},
		"tasks/t_miss":              map[string]any{"projectId": "nope"},
		"orgs/" + org + "/notes/n1": map[string]any{"ok": true},
	}
	user := func(id string, claims map[string]any) map[string]any {
		u := map[string]any{"uid": id}
		if claims != nil {
			u["claims"] = claims
		}
		return u
	}

	type replayCase struct {
		id      string
		req     map[string]any
		allowed bool
	}
	cases := []replayCase{
		{"update-ed-ok", map[string]any{"auth": user(uid, nil), "documents": docs, "writes": []any{map[string]any{"update": "docs/d_ed", "data": map[string]any{"title": "v2"}}}}, true},
		{"update-ed-self-demote-no", map[string]any{"auth": user(uid, nil), "documents": docs, "writes": []any{map[string]any{"update": "docs/d_ed", "data": map[string]any{"roles": map[string]any{uid: roleVw}}}}}, false},
		{"update-vw-no", map[string]any{"auth": user(uid, nil), "documents": docs, "writes": []any{map[string]any{"update": "docs/d_vw", "data": map[string]any{"title": "v2"}}}}, false},
		{"create-ed-ok", map[string]any{"auth": user(uid, nil), "documents": docs, "writes": []any{map[string]any{"create": "docs/d_new", "data": map[string]any{"roles": map[string]any{uid: roleEd}}}}}, true},
		{"create-vw-no", map[string]any{"auth": user(uid, nil), "documents": docs, "writes": []any{map[string]any{"create": "docs/d_new", "data": map[string]any{"roles": map[string]any{uid: roleVw}}}}}, false},
		{"get-ne-num-ok", map[string]any{"auth": user(uid, nil), "documents": docs, "get": "docs/d_num"}, true},
		{"get-ne-null-ok", map[string]any{"auth": user(uid, nil), "documents": docs, "get": "docs/d_null"}, true},
		{"get-ne-vw-no", map[string]any{"auth": user(uid, nil), "documents": docs, "get": "docs/d_vw"}, false},
		{"get-ne-miss-no", map[string]any{"auth": user(uid, nil), "documents": docs, "get": "docs/d_miss"}, false},
		{"get-ne-noroles-no", map[string]any{"auth": user(uid, nil), "documents": docs, "get": "docs/d_noroles"}, false},
		{"get-ne-list-no", map[string]any{"auth": user(uid, nil), "documents": docs, "get": "docs/d_list"}, false},
		{"get-ne-text-no", map[string]any{"auth": user(uid, nil), "documents": docs, "get": "docs/d_text"}, false},
		{"del-getdef-miss-ok", map[string]any{"auth": user(uid, nil), "documents": docs, "writes": []any{map[string]any{"delete": "docs/d_miss"}}}, true},
		{"del-getdef-num-no", map[string]any{"auth": user(uid, nil), "documents": docs, "writes": []any{map[string]any{"delete": "docs/d_num"}}}, false},
		{"del-getdef-null-no", map[string]any{"auth": user(uid, nil), "documents": docs, "writes": []any{map[string]any{"delete": "docs/d_null"}}}, false},
		{"del-getdef-noroles-no", map[string]any{"auth": user(uid, nil), "documents": docs, "writes": []any{map[string]any{"delete": "docs/d_noroles"}}}, false},
		{"del-getdef-list-no", map[string]any{"auth": user(uid, nil), "documents": docs, "writes": []any{map[string]any{"delete": "docs/d_list"}}}, false},
		{"dot-trap-update-no", map[string]any{"auth": user(dotUID, nil), "documents": docs, "writes": []any{map[string]any{"update": "docs/d_dot_trap", "data": map[string]any{"title": "v2"}}}}, false},
		{"dot-ok-update-ok", map[string]any{"auth": user(dotUID, nil), "documents": docs, "writes": []any{map[string]any{"update": "docs/d_dot_ok", "data": map[string]any{"title": "v2"}}}}, true},
		{"member-hi-ok", map[string]any{"auth": user(uid, nil), "documents": docs, "get": "members/m_hi"}, true},
		{"member-lo-no", map[string]any{"auth": user(uid, nil), "documents": docs, "get": "members/m_lo"}, false},
		{"member-str-no", map[string]any{"auth": user(uid, nil), "documents": docs, "get": "members/m_str"}, false},
		{"claim-in-ok", map[string]any{"auth": user(uid, map[string]any{"roles": map[string]any{org: roleEd}}), "documents": docs, "get": "orgs/" + org + "/notes/n1"}, true},
		{"claim-in-other-no", map[string]any{"auth": user(uid, map[string]any{"roles": map[string]any{org: "other"}}), "documents": docs, "get": "orgs/" + org + "/notes/n1"}, false},
		{"claim-in-missing-no", map[string]any{"auth": user(uid, map[string]any{"roles": map[string]any{}}), "documents": docs, "get": "orgs/" + org + "/notes/n1"}, false},
		{"getdoc-ok", map[string]any{"auth": user(uid, nil), "documents": docs, "get": "tasks/t_ok"}, true},
		{"getdoc-list-no", map[string]any{"auth": user(uid, nil), "documents": docs, "get": "tasks/t_bad"}, false},
		{"getdoc-missing-no", map[string]any{"auth": user(uid, nil), "documents": docs, "get": "tasks/t_miss"}, false},
	}

	caseRows := make([]map[string]any, len(cases))
	answerRows := make([]map[string]any, len(cases))
	for i, c := range cases {
		c.req["id"] = c.id
		caseRows[i] = c.req
		answerRows[i] = map[string]any{"id": c.id, "allowed": c.allowed, "at": at}
	}

	casesFile := roleLookupWriteFile(t, "cases.jsonl", roleLookupJSONL(t, caseRows...))
	answersFile := roleLookupWriteFile(t, "answers.jsonl", roleLookupJSONL(t, answerRows...))

	out.Reset()
	errOut.Reset()
	if err := rulesCmd([]string{"replay", "-cases", casesFile, "-firestore", answersFile, "-strict", "-json", rulesDir}, &out, &errOut); err != nil {
		t.Fatalf("rules replay -strict failed: %v\nstdout: %s\nstderr: %s", err, out.String(), errOut.String())
	}
	var report struct {
		Cases int `json:"cases"`
		Agree int `json:"agree"`
		Rest  []struct {
			ID   string `json:"id"`
			Says string `json:"says"`
		} `json:"rest"`
	}
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("decode replay json: %v\n%s", err, out.String())
	}
	if report.Cases != len(cases) || report.Agree != len(cases) || len(report.Rest) != 0 {
		t.Fatalf("replay mismatch: got %+v", report)
	}
}
