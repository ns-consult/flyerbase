package dataapi

import (
	"fmt"
	"math/rand/v2"
	"net/http"
	"testing"

	"github.com/ns-consult/flyerbase/internal/projection"
	"github.com/ns-consult/flyerbase/internal/ruledata"
)

// TestFractionsGetAfterOtherWrite checks what getAfter() finds in a
// document that another write of the same batch leaves behind, before and after
// the one that asks for it.
func TestFractionsGetAfterOtherWrite(t *testing.T) {
	coll, ref, f := fmt.Sprintf("asks%d", rand.IntN(9000)+1000), fmt.Sprintf("ref%d", rand.IntN(9000)+1000), fmt.Sprintf("x%d", rand.IntN(9000)+1000)
	for _, is := range []string{"float", "int"} {
		h := newFractionsHarness(t, fmt.Sprintf(`    match /%s/{id} {
      allow create: if getAfter(/databases/$(database)/documents/%s/$(id)).data.%s is %s;
    }
    match /%s/{id} {
      allow create: if true;
    }`, coll, ref, f, is, ref))
		h.requireFullTranslation()
		for _, saved := range []string{"float", "int"} {
			for _, first := range []bool{true, false} {
				id := fmt.Sprintf("%s-%t", saved, first)
				types := ""
				if saved == "float" {
					types = fmt.Sprintf(`,"types":{%q:"double"}`, f)
				}
				writes := []string{
					fmt.Sprintf(`{"op":"create","path":"%s/%s","data":{%q:5}%s}`, ref, id, f, types),
					fmt.Sprintf(`{"op":"create","path":"%s/%s","data":{"a":true}}`, coll, id),
				}
				if !first {
					writes[0], writes[1] = writes[1], writes[0]
				}
				want := http.StatusForbidden
				if saved == is {
					want = http.StatusOK
				}
				st, said := h.doRaw("", http.MethodPost, "/v1/batch", fmt.Sprintf(`{"writes":[%s,%s]}`, writes[0], writes[1]))
				if st != want {
					t.Errorf("another write saves 5 as %s, getAfter() is %s, it comes first %t: HTTP %d %s, want %d", saved, is, first, st, said, want)
				}
			}
		}
	}
}

// TestFractionsGetFromTheLog checks the same for get(), with the documents read
// from the commit log, as Flyerbase's services do it (ruledata.Loader).
func TestFractionsGetFromTheLog(t *testing.T) {
	coll, ref, f := fmt.Sprintf("look%d", rand.IntN(9000)+1000), fmt.Sprintf("ref%d", rand.IntN(9000)+1000), fmt.Sprintf("x%d", rand.IntN(9000)+1000)
	for _, tc := range []struct {
		cond                  string
		double, int, fraction bool
	}{
		{"%s is float", true, false, true},
		{"%s is int", false, true, false},
		{"%s is number", true, true, true},
		{"!(%s is int)", true, false, true},
		{"%s == 5", true, true, false},
		{"%s > 5.25", false, false, true},
	} {
		get := fmt.Sprintf("get(/databases/$(database)/documents/%s/$(id)).data.%s", ref, f)
		h := newFractionsHarness(t, fmt.Sprintf(`    match /%s/{id} {
      allow create: if %s;
    }
    match /%s/{id} {
      allow get: if true;
    }`, coll, fmt.Sprintf(tc.cond, get), ref))
		h.requireFullTranslation()
		old, ok := h.eng.Loader.(projection.RulesLoader)
		if !ok {
			t.Fatalf("the harness has another loader: %T", h.eng.Loader)
		}
		h.eng.Loader = ruledata.Loader{Log: h.api.Log, Collections: old.Collections}
		for _, doc := range []struct {
			id, value string
			types     map[string]string
			want      bool
		}{
			{"double", "5", map[string]string{f: "double"}, tc.double},
			{"int", "5", nil, tc.int},
			{"fraction", "5.5", nil, tc.fraction},
		} {
			h.seed(ref+"/"+doc.id, fmt.Sprintf(`{%q:%s}`, f, doc.value), doc.types)
			st, said := h.batchCreate("", coll+"/"+doc.id, `{"a":true}`, nil)
			if want := map[bool]int{true: http.StatusOK, false: http.StatusForbidden}[doc.want]; st != want {
				t.Errorf("%s where get() finds %s (%s): HTTP %d %s, want %d", tc.cond, doc.value, doc.id, st, said, want)
			}
		}
	}
}
