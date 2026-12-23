package query

import (
	"encoding/json"
	"os"
	"slices"
	"testing"
)

type matchCase struct {
	Path  string            `json:"path"`
	Data  map[string]any    `json:"data"`
	Types map[string]string `json:"types"`
	Want  bool              `json:"want"`
}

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
			matchCase
		} `json:"match"`
		// NaN and the infinities, spelled as Flyerbase stores them, which
		// Firestore would take for strings.
		MatchDoubles []struct {
			caseQuery
			matchCase
		} `json:"matchDoubles"`
		FieldPaths []struct {
			In        string   `json:"in"`
			Segs      []string `json:"segs"`
			Canonical string   `json:"canonical"`
			Error     bool     `json:"error"`
		} `json:"fieldPaths"`
		Compare []struct {
			caseQuery
			A    []json.RawMessage `json:"a"` // path, data and maybe types
			B    []json.RawMessage `json:"b"`
			Want *int              `json:"want"`
		} `json:"compare"`
		// Strings alike past what orders them here, which Firestore still
		// tells apart (OrderPrefix), so the adapter's run against Firestore
		// leaves these out.
		CompareLong json.RawMessage `json:"compareLong"`
		// As MatchDoubles.
		CompareDoubles json.RawMessage `json:"compareDoubles"`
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
	for i, c := range slices.Concat(cases.Match, cases.MatchDoubles) {
		if got := Match(norm(c.caseQuery), Document{Path: orDefault(c.Path, "c/doc"), Data: c.Data, Types: c.Types}); got != c.Want {
			t.Errorf("match %d: %v, want %v", i, got, c.Want)
		}
	}
	doc := func(r []json.RawMessage) (d Document) {
		if json.Unmarshal(r[0], &d.Path) != nil || json.Unmarshal(r[1], &d.Data) != nil ||
			len(r) > 2 && json.Unmarshal(r[2], &d.Types) != nil {
			t.Fatal("bad case")
		}
		return d
	}
	long := cases.Compare[:0:0]
	if err := json.Unmarshal(cases.CompareLong, &long); err != nil || len(long) == 0 {
		t.Fatal("no compareLong cases", err)
	}
	doubles := cases.Compare[:0:0]
	if err := json.Unmarshal(cases.CompareDoubles, &doubles); err != nil || len(doubles) == 0 {
		t.Fatal("no compareDoubles cases", err)
	}
	for i, c := range slices.Concat(cases.Compare, long, doubles) {
		got, ok := Compare(norm(c.caseQuery), doc(c.A), doc(c.B))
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
