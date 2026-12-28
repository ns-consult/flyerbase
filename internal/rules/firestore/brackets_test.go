package firestore

import (
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/ns-consult/flyerbase/internal/rules"
)

// bexpr is a random condition over four fields, with the answer it has for
// a document whose fields are 'y' (true) or 'n' (false).
type bexpr struct {
	src  string
	eval func(v [4]bool) bool
}

func randBexpr(r *rand.Rand, depth int) bexpr {
	if depth == 0 || r.IntN(4) == 0 {
		i := r.IntN(4)
		if r.IntN(2) == 0 {
			return bexpr{fmt.Sprintf("resource.data.f%d == 'y'", i), func(v [4]bool) bool { return v[i] }}
		}
		return bexpr{fmt.Sprintf("resource.data.f%d != 'y'", i), func(v [4]bool) bool { return !v[i] }}
	}
	a, b := randBexpr(r, depth-1), randBexpr(r, depth-1)
	switch r.IntN(6) {
	case 0:
		return bexpr{"(" + a.src + ") && (" + b.src + ")", func(v [4]bool) bool { return a.eval(v) && b.eval(v) }}
	case 1:
		return bexpr{"(" + a.src + ") || (" + b.src + ")", func(v [4]bool) bool { return a.eval(v) || b.eval(v) }}
	case 2:
		return bexpr{"!(" + a.src + ")", func(v [4]bool) bool { return !a.eval(v) }}
	case 3:
		return bexpr{"(" + a.src + ") == true", func(v [4]bool) bool { return a.eval(v) }}
	case 4:
		return bexpr{"(" + a.src + ") != (" + b.src + ")", func(v [4]bool) bool { return a.eval(v) != b.eval(v) }}
	}
	c := randBexpr(r, depth-1)
	return bexpr{"((" + c.src + ") ? (" + a.src + ") : (" + b.src + "))", func(v [4]bool) bool {
		if c.eval(v) {
			return a.eval(v)
		}
		return b.eval(v)
	}}
}

// TestBracketsKeepTheirMeaning compares random nestings of &&, ||, !, ?:
// and comparisons of conditions with their truth tables, for every
// document of four fields. a && (b || c) once read as (a && b) || c.
func TestBracketsKeepTheirMeaning(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	exprs := []bexpr{
		{"resource.data.f0 == 'y' && (resource.data.f1 == 'y' || resource.data.f2 == 'y')", func(v [4]bool) bool { return v[0] && (v[1] || v[2]) }},
		{"(resource.data.f0 == 'y' || resource.data.f1 == 'y') && resource.data.f2 == 'y'", func(v [4]bool) bool { return (v[0] || v[1]) && v[2] }},
		{"resource.data.f0 == 'y' && !(resource.data.f1 == 'y' && resource.data.f2 == 'y')", func(v [4]bool) bool { return v[0] && (!v[1] || !v[2]) }},
		{"resource.data.f0 == 'y' && (resource.data.f1 == 'y' ? resource.data.f2 == 'y' : resource.data.f3 == 'y')", func(v [4]bool) bool {
			if v[1] {
				return v[0] && v[2]
			}
			return v[0] && v[3]
		}},
	}
	for range 300 {
		exprs = append(exprs, randBexpr(r, 4))
	}
	for n, e := range exprs {
		src := fmt.Sprintf("rules_version = '2';\nservice cloud.firestore { match /databases/{database}/documents { match /c/{id} {\n allow get: if %s;\n}}}", e.src)
		res, err := Translate(src, DefaultOptions())
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if err := res.WriteDir(dir); err != nil {
			t.Fatal(err)
		}
		rs, err := rules.LoadDir(dir)
		if err != nil {
			t.Fatalf("%v\n%s", err, res.Policies)
		}
		eng := rules.New(rs)
		for bits := range 16 {
			var v [4]bool
			doc := map[string]any{}
			for i := range 4 {
				v[i] = bits&(1<<i) != 0
				doc[fmt.Sprintf("f%d", i)] = map[bool]string{true: "y", false: "n"}[v[i]]
			}
			ref, ctx, err := res.Manifest.Request(Op{Path: "c/1", Old: doc})
			if err != nil {
				t.Fatal(err)
			}
			d, err := eng.Evaluate(t.Context(), rules.Request{Subject: guest, Action: "get", Resource: ref, Context: ctx})
			if err != nil {
				t.Fatal(err)
			}
			want := e.eval(v)
			// A reported rule may say no where Firestore says yes, never
			// the other way round.
			if d.Allow != want && (d.Allow || len(res.Report.Issues) == 0) {
				t.Fatalf("expression %d, %s, with %v: allow = %v, want %v\n%s\n%s", n, e.src, doc, d.Allow, want, res.Policies, res.Report.Markdown())
			}
		}
	}
}
