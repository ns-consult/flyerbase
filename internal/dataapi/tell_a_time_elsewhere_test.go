package dataapi

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/ruledata"
)

// TestTellATimeElsewhere asks conditions of tellCases in collections whose names are made up
// anew each time, also below another document, for a person whose id is too. What a value is
// goes by the type map beside its document, and not by who asks or where the document is.
func TestTellATimeElsewhere(t *testing.T) {
	made := func(prefix string) string { return fmt.Sprintf("%s%08x", prefix, rand.Uint32()) } //nolint:gosec // a name, not a secret
	h := newFractionsHarness(t, "    match /docs/{id} { allow get: if true; }")
	docs := tellDocs()
	names := []string{"time", "bytes", "ref", "textC", "text64", "textP", "word", "n", "none", "time=textC", "bytes=text64", "time=time", "textC=textC"}
	top, found := made("c"), made("f")
	below := top + "/" + made("d") + "/" + made("s")
	for _, name := range names {
		for _, coll := range []string{top, below, found} {
			h.seed(coll+"/"+tellID(name), docs[name].data, docs[name].types)
		}
	}
	var conds []string
	for _, c := range tellCases {
		if !c.mayReport && !slices.Contains(conds, c.cond) {
			conds = append(conds, c.cond)
		}
	}
	rand.Shuffle(len(conds), func(i, j int) { conds[i], conds[j] = conds[j], conds[i] })
	conds = append([]string{"D.a is string", "!(D.a is string)", "D.a == '" + tellTime + "'", "D.a == 'YWI='", "D.a == 'x/y'", "D.a == D.b", "D.a in D.o"}, conds[:20]...)
	for i, cond := range conds {
		c := tellFind(t, cond)
		coll, match := top, top
		if i%2 == 1 {
			coll, match = below, top+"/{up}/"+below[strings.LastIndex(below, "/")+1:]
		}
		for _, place := range []tellPlace{
			{"stored", "get", "resource.data"},
			{"new", "create", "request.resource.data"},
			{"found", "get", "get(/databases/$(database)/documents/" + found + "/$(id)).data"},
		} {
			got := tellRoot.ReplaceAllString(cond, place.doc)
			h.use(fmt.Sprintf("    match /%s/{id} { allow %s: if %s; }\n    match /%s/{id} { allow delete; }", match, place.action, got, found))
			tellReadsLog(t, h)
			if len(h.res.Report.Issues) != 0 {
				t.Errorf("%s: the import reports it:\n%s", got, h.res.Report.Markdown())
				continue
			}
			who := fractionsClaimsHeader(made("u"), "")
			for _, name := range names {
				var status int
				var said string
				if place.action == "create" {
					status, said = h.batchCreate(who, h.nextID(coll+"/x"), docs[name].data, docs[name].types)
				} else {
					status, said = h.doRaw(who, http.MethodGet, "/v1/documents/"+coll+"/"+tellID(name), "")
				}
				if status != http.StatusOK && status != http.StatusForbidden {
					t.Fatalf("%s: %s: HTTP %d %s", got, name, status, said)
				}
				if slices.Contains(strings.Fields(c.open), name) {
					continue
				}
				if let, want := status == http.StatusOK, slices.Contains(strings.Fields(c.yes), name); let != want {
					t.Errorf("%s: %s of %s in %s gives %t, Firestore %t", got, place.action, name, coll, let, want)
				}
			}
		}
	}
}

// TestTellATimeFoundInAPath takes a part of a path from what get() and getAfter() find. A
// time or bytes there are an error in Firestore, so the answer is a no, also with ! before
// it, although a document of that name is there. Firestore's answers are those of its
// emulator, asked on 2026-12-31.
func TestTellATimeFoundInAPath(t *testing.T) {
	h, docs, _ := tellWorld(t)
	for _, name := range []string{tellTime, tellBytes, "ab"} {
		h.seed("kept/"+name, `{"z":1}`, nil)
	}
	const db = "/databases/$(database)/documents/"
	for _, from := range []struct {
		action, doc string
		mayReport   bool
	}{
		{"get", "get(" + db + "kept/$(id)).data", false},
		{"create", "getAfter(" + db + "made/$(id)).data", true},
		{"create", "getAfter(" + db + "kept/$(request.resource.data.of)).data", true},
	} {
		for _, field := range []string{"a", "m.k"} {
			for cond, when := range map[string]struct{ there, missing bool }{
				"exists(" + db + "kept/$(V))":                {true, false},
				"!exists(" + db + "kept/$(V))":               {false, true},
				"get(" + db + "kept/$(V)).data.z == 1":       {true, false},
				"!(get(" + db + "kept/$(V)).data.z == 1)":    {false, false},
				"existsAfter(" + db + "kept/$(V))":           {true, false},
				"!existsAfter(" + db + "kept/$(V))":          {false, true},
				"getAfter(" + db + "kept/$(V)).data.z == 1":  {true, false},
				"getAfter(" + db + "kept/$(V)).data.z == 12": {false, false},
			} {
				if from.action == "get" && strings.Contains(cond, "After(") {
					continue // Firestore has these for writes only.
				}
				got := strings.ReplaceAll(cond, "V", from.doc+"."+field)
				if !tellUse(t, h, from.action, got) {
					if !from.mayReport {
						t.Errorf("%s: the import reports it:\n%s", got, h.res.Report.Markdown())
					}
					continue
				}
				for name, want := range map[string]bool{
					"textC": when.there, "text64": when.there, "word": when.there, "textS": when.missing,
					"time": false, "bytes": false, "time=time": false, "bytes=bytes": false, "time=textC": false, "bytes=text64": false,
				} {
					var let bool
					if strings.Contains(from.doc, ".of)") {
						data, _ := json.Marshal(map[string]string{"of": tellID(name)})
						let = tellAsk(t, h, from.action, name, tellDoc{string(data), nil})
					} else {
						let = tellAsk(t, h, from.action, name, docs[name])
					}
					if let && !want {
						t.Errorf("%s: %s of %s is a yes, and in Firestore a no", got, from.action, name)
					}
					if !let && want && !from.mayReport {
						t.Errorf("%s: %s of %s is a no, and in Firestore a yes", got, from.action, name)
					}
				}
			}
		}
	}
}

// tellReadsLog lets the rules read what get() finds from the log, as tellUse does.
func tellReadsLog(t *testing.T, h *fractionsHarness) {
	t.Helper()
	from, ok := h.eng.Loader.(projection.RulesLoader)
	if !ok {
		t.Fatalf("the harness has another loader: %T", h.eng.Loader)
	}
	h.eng.Loader = ruledata.Loader{Log: h.api.Log, Collections: from.Collections}
}
