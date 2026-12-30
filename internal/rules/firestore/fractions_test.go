package firestore

import (
	"context"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/cedar-policy/cedar-go/types"

	"github.com/ns-consult/flyerbase/internal/rules"
)

func fractionsImport(t *testing.T, body string) (*Result, *rules.Engine) {
	t.Helper()
	src := "rules_version = '2';\nservice cloud.firestore {\n  match /databases/{database}/documents {\n" + body + "\n  }\n}\n"
	res, err := Translate(src, DefaultOptions())
	if err != nil {
		t.Fatalf("Translate: %v\n%s", err, src)
	}
	dir := t.TempDir()
	if err := res.WriteDir(dir); err != nil {
		t.Fatal(err)
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatalf("LoadDir: %v\n%s\n%s", err, res.Schema, res.Policies)
	}
	m, err := LoadManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	res.Manifest = m
	return res, rules.New(rs)
}

func fractionsEval(t *testing.T, res *Result, eng *rules.Engine, who rules.Ref, action, docPath string, old, next map[string]any) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	uid, _ := who.Properties["uid"].(string)
	tok, _ := who.Properties["token"].(map[string]any)
	ref, rctx, err := res.Manifest.Request(Op{Path: docPath, Old: old, Next: next, UID: uid, Token: tok})
	if err != nil {
		t.Fatalf("Request(%s): %v", docPath, err)
	}
	d, err := eng.Evaluate(ctx, rules.Request{Subject: who, Action: action, Resource: ref, Context: rctx})
	if err != nil {
		t.Fatalf("Evaluate(%s %s): %v", action, docPath, err)
	}
	return d.Allow
}

func TestFractionsImportReport(t *testing.T) {
	suffix := rand.IntN(9000) + 1000
	coll := fmt.Sprintf("items%d", suffix)
	body := fmt.Sprintf(`    match /%s/{id} {
      allow create: if request.resource.data.rating is number && request.resource.data.rating <= 5;
      allow update: if request.resource.data.rate >= 0.5 && request.resource.data.rate is float && request.resource.data.step is int;
      allow get: if resource.data.offset > -0.25 && resource.data.limit == 5.0 && resource.data.score < 5.5;
      allow delete: if request.auth.token.tier >= 1.5 && resource.data.rating != 4.5;
    }`, coll)
	res, _ := fractionsImport(t, body)
	if r := res.Report; r.Allows != 4 || r.Translated != 4 || r.Partial != 0 || r.Dropped != 0 || len(r.Issues) != 0 {
		t.Fatalf("fraction rules should translate cleanly; report = %+v\n%s", r, r.Markdown())
	}

	// Calculations on values that can have a fraction must either translate
	// AND give Firestore's answer, or not be counted as translated and be
	// reported with their exact line.
	calcCases := []struct {
		name  string
		cond  string
		allow map[string]any
		deny  map[string]any
	}{
		{
			name:  "price_times_two",
			cond:  "request.resource.data.price * 2 <= 9",
			allow: map[string]any{"price": 4.5},
			deny:  map[string]any{"price": 4.6},
		},
		{
			name:  "sum_of_fields",
			cond:  "request.resource.data.a + request.resource.data.b <= 5",
			allow: map[string]any{"a": 2.5, "b": 2.5},
			deny:  map[string]any{"a": 2.5, "b": 2.6},
		},
		{
			name:  "price_times_fraction",
			cond:  "request.resource.data.price * 1.5 <= 9",
			allow: map[string]any{"price": 6.0},
			deny:  map[string]any{"price": 6.1},
		},
		{
			name:  "difference_fraction",
			cond:  "request.resource.data.total - request.resource.data.discount >= 0.5",
			allow: map[string]any{"total": 2.0, "discount": 1.5},
			deny:  map[string]any{"total": 1.9, "discount": 1.5},
		},
	}
	for _, tc := range calcCases {
		t.Run(tc.name, func(t *testing.T) {
			// Header has 3 lines; match is line 4; allow is line 5.
			calcBody := fmt.Sprintf("    match /calc_%s/{id} {\n      allow create: if %s;\n    }", tc.name, tc.cond)
			const allowLine = 5
			cres, eng := fractionsImport(t, calcBody)
			r := cres.Report
			if r.Translated == 1 && len(r.Issues) == 0 {
				if !fractionsEval(t, cres, eng, guest, "create", "calc_"+tc.name+"/ok", nil, tc.allow) {
					t.Errorf("%s: counted as translated, but refused Firestore-allowed input %v", tc.cond, tc.allow)
				}
				if fractionsEval(t, cres, eng, guest, "create", "calc_"+tc.name+"/bad", nil, tc.deny) {
					t.Errorf("%s: counted as translated, but allowed Firestore-refused input %v", tc.cond, tc.deny)
				}
				return
			}
			if r.Translated != 0 {
				t.Errorf("%s: translated = %d with issues %+v, want 0", tc.cond, r.Translated, r.Issues)
			}
			foundLine := false
			for _, is := range r.Issues {
				if is.Line == allowLine {
					foundLine = true
				}
			}
			if !foundLine {
				t.Errorf("%s: expected issue on line %d, got %+v", tc.cond, allowLine, r.Issues)
			}
		})
	}
}

func TestFractionsDirectEval(t *testing.T) {
	suffix := rand.IntN(9000) + 1000
	coll := fmt.Sprintf("scores%d", suffix)
	refColl := fmt.Sprintf("caps%d", suffix)
	field := fmt.Sprintf("val%d", suffix)

	body := fmt.Sprintf(`    match /%s/{id} {
      allow create: if request.resource.data.%s is number && request.resource.data.%s <= 5;
      allow update: if request.resource.data.%s >= 0.5 && request.resource.data.%s < get(/databases/$(database)/documents/%s/lim).data.max;
      allow get: if resource.data.%s == 5.0 || (resource.data.%s > 9007199254740992 && resource.data.%s is int);
      allow delete: if request.auth.token.floor <= resource.data.%s && request.auth.token.floor is number;
    }
    match /%s/{id} {
      allow get: if true;
    }`, coll, field, field, field, field, refColl, field, field, field, field, refColl)

	res, eng := fractionsImport(t, body)
	if r := res.Report; len(r.Issues) != 0 || r.Translated != r.Allows {
		t.Fatalf("expected full translation, got:\n%s", r.Markdown())
	}

	// Register get() target in MapLoader with a fractional max.
	refType, ok := res.Manifest.Resolve(refColl + "/lim")
	if !ok {
		t.Fatalf("manifest missing type for %s", refColl)
	}
	eng.Loader = rules.MapLoader{
		types.NewEntityUID(types.EntityType(refType.Name), "lim"): {
			Attrs:   map[string]any{"max": 5.5},
			Parents: []types.EntityUID{types.NewEntityUID("Collection", types.String(refColl))},
		},
	}

	p := coll + "/d1"
	for _, tc := range []struct {
		name string
		val  any
		want bool
	}{
		{"int_4", int64(4), true},
		{"frac_4_5", 4.5, true},
		{"int_5", int64(5), true},
		{"float_5_0", 5.0, true},
		{"frac_5_5", 5.5, false},
		{"neg_frac", -1.25, true},
		{"string", "4.5", false},
		{"bool", true, false},
	} {
		got := fractionsEval(t, res, eng, guest, "create", p, nil, map[string]any{field: tc.val})
		if got != tc.want {
			t.Errorf("create %s (%v): allow = %v, want %v", tc.name, tc.val, got, tc.want)
		}
	}

	// Update checks literal 0.5 and get().data.max (5.5).
	for _, tc := range []struct {
		val  any
		want bool
	}{
		{0.49, false},
		{0.5, true},
		{5.499999, true},
		{5.5, false},
		{int64(5), true},
	} {
		got := fractionsEval(t, res, eng, guest, "update", p, map[string]any{field: int64(1)}, map[string]any{field: tc.val})
		if got != tc.want {
			t.Errorf("update (%v): allow = %v, want %v", tc.val, got, tc.want)
		}
	}

	// Get checks 5 == 5.0 AND exact integers past 2^53 (9007199254740993 > 9007199254740992).
	for _, tc := range []struct {
		name string
		val  any
		want bool
	}{
		{"int_5_eq_5_0", int64(5), true},
		{"float_5_0_eq_5_0", 5.0, true},
		{"frac_4_5_ne_5_0", 4.5, false},
		{"2_53_not_greater", int64(9007199254740992), false},
		{"2_53_plus_1_greater", int64(9007199254740993), true},
	} {
		got := fractionsEval(t, res, eng, guest, "get", p, map[string]any{field: tc.val}, nil)
		if got != tc.want {
			t.Errorf("get %s (%v): allow = %v, want %v", tc.name, tc.val, got, tc.want)
		}
	}

	// Delete checks claim <= stored field with fractional claims.
	for _, tc := range []struct {
		claim  any
		stored any
		want   bool
	}{
		{4.5, int64(5), true},
		{5.0, int64(5), true},
		{5.5, int64(5), false},
		{int64(5), 4.5, false},
		{int64(5), 5.5, true},
	} {
		u := user("alice", map[string]any{"floor": tc.claim})
		got := fractionsEval(t, res, eng, u, "delete", p, map[string]any{field: tc.stored}, nil)
		if got != tc.want {
			t.Errorf("delete claim=%v stored=%v: allow = %v, want %v", tc.claim, tc.stored, got, tc.want)
		}
	}

	// Verify high-precision fractions (>4 decimal places) are not truncated.
	precBody := fmt.Sprintf("    match /prec%d/{id} {\n      allow create: if request.resource.data.x > 1.123456 && request.resource.data.x <= 1.123458;\n    }", suffix)
	pres, peng := fractionsImport(t, precBody)
	if len(pres.Report.Issues) != 0 {
		t.Fatalf("high-precision rule issues: %s", pres.Report.Markdown())
	}
	for _, tc := range []struct {
		x    float64
		want bool
	}{
		{1.123456, false},
		{1.123457, true},
		{1.123458, true},
		{1.123459, false},
	} {
		got := fractionsEval(t, pres, peng, guest, "create", fmt.Sprintf("prec%d/p1", suffix), nil, map[string]any{"x": tc.x})
		if got != tc.want {
			t.Errorf("precision x=%v: allow = %v, want %v", tc.x, got, tc.want)
		}
	}
}
