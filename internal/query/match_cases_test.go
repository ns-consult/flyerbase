package query

import (
	"encoding/json"
	"os"
	"slices"
	"testing"
)

type caseQuery struct {
	Where   []Filter `json:"where"`
	OrderBy []Order  `json:"orderBy"`
}

// TestSharedCases runs the case table that the web SDK's client-side
// query evaluation (sdk/web/src/match.ts) is also tested against.
func TestSharedCases(t *testing.T) {
	b, err := os.ReadFile("testdata/match_cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases struct {
		Match []struct {
			caseQuery
			Path string         `json:"path"`
			Data map[string]any `json:"data"`
			Want bool           `json:"want"`
		} `json:"match"`
		FieldPaths []struct {
			In        string   `json:"in"`
			Segs      []string `json:"segs"`
			Canonical string   `json:"canonical"`
			Error     bool     `json:"error"`
		} `json:"fieldPaths"`
		Compare []struct {
			caseQuery
			A    [2]json.RawMessage `json:"a"`
			B    [2]json.RawMessage `json:"b"`
			Want *int               `json:"want"`
		} `json:"compare"`
		// Strings alike past what orders them here, which Firestore still
		// tells apart (OrderPrefix), so the adapter's run against Firestore
		// leaves these out.
		CompareLong json.RawMessage `json:"compareLong"`
	}
	if err := json.Unmarshal(b, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases.FieldPaths {
		segs, err := FieldPath(c.In)
		switch {
		case c.Error && err == nil:
			t.Errorf("field path %q accepted", c.In)
		case !c.Error && (err != nil || !slices.Equal(segs, c.Segs) || FormatFieldPath(segs) != c.Canonical):
			t.Errorf("field path %q: %q %v", c.In, segs, err)
		}
	}
	norm := func(c caseQuery) Query {
		q, err := Query{Collection: "c", Where: c.Where, OrderBy: c.OrderBy}.Normalize()
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	for i, c := range cases.Match {
		if got := Match(norm(c.caseQuery), orDefault(c.Path, "c/doc"), c.Data); got != c.Want {
			t.Errorf("match %d: %v, want %v", i, got, c.Want)
		}
	}
	doc := func(r [2]json.RawMessage) (string, map[string]any) {
		var p string
		var d map[string]any
		if json.Unmarshal(r[0], &p) != nil || json.Unmarshal(r[1], &d) != nil {
			t.Fatal("bad case")
		}
		return p, d
	}
	long := cases.Compare[:0:0]
	if err := json.Unmarshal(cases.CompareLong, &long); err != nil || len(long) == 0 {
		t.Fatal("no compareLong cases", err)
	}
	for i, c := range slices.Concat(cases.Compare, long) {
		pa, a := doc(c.A)
		pb, b := doc(c.B)
		got, ok := Compare(norm(c.caseQuery), pa, a, pb, b)
		switch {
		case c.Want == nil && ok:
			t.Errorf("compare %d: %d, want undecided", i, got)
		case c.Want != nil && (!ok || got != *c.Want):
			t.Errorf("compare %d: %d (ok %v), want %d", i, got, ok, *c.Want)
		}
	}
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}
