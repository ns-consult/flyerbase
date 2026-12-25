package weakspots

import (
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/internal/problems/weakspots/probe"
)

// texts, numbers, lengths and the others are what one place held.
func texts(vs ...string) *probe.Shape {
	s := &probe.Shape{Where: "a.go\tF\tx", Of: probe.OfValue, Min: math.Inf(1), Max: math.Inf(-1)}
	for _, v := range vs {
		n := float64(len([]rune(v)))
		s.Add(&probe.Shape{Values: []string{v}, Kinds: []string{"string"}, Min: n, Max: n, Chars: chars(v)})
	}
	return s
}

func chars(s string) []string {
	var out []string
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z':
			out = append(out, "a-z")
		case r >= 'A' && r <= 'Z':
			out = append(out, "A-Z")
		case r >= '0' && r <= '9':
			out = append(out, "0-9")
		default:
			out = append(out, string(r))
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func numbers(of, kind string, vs ...float64) *probe.Shape {
	s := &probe.Shape{Where: "a.go\tF\tx", Of: of, Min: vs[0], Max: vs[0]}
	for _, v := range vs {
		s.Add(&probe.Shape{Values: []string{number(v)}, Kinds: []string{kind}, Min: v, Max: v})
	}
	return s
}

func some3(of, kind string, vs ...string) *probe.Shape {
	s := &probe.Shape{Where: "a.go\tF\tx", Of: of}
	for _, v := range vs {
		s.Add(&probe.Shape{Values: []string{v}, Kinds: []string{kind}})
	}
	return s
}

// What the tests never vary, in words.
func TestFact(t *testing.T) {
	one := func(vs ...float64) *probe.Shape { return numbers(probe.OfValue, "number", vs...) }
	size := func(vs ...float64) *probe.Shape { return numbers(probe.OfLength, "number", vs...) }
	is := func(vs ...string) *probe.Shape { return some3(probe.OfNil, "nil", vs...) }
	typ := func(vs ...string) *probe.Shape { return some3(probe.OfType, "type", vs...) }
	flag := func(vs ...string) *probe.Shape { return some3(probe.OfValue, "bool", vs...) }
	many := []string{"anna", "bert", "carl", "dora", "emil", "fred"}
	for _, c := range []struct {
		name        string
		mine, other *probe.Shape
		want        string // Is, then Others behind a bar, or nothing
		rank        int
	}{
		{"one text", texts("boards"), nil, `always "boards"`, 3},
		{"one text, others too", texts("boards"), texts("boards", "a", "b"), `always "boards" | "a", "b"`, 7},
		{"one text, many others", texts("boards"), texts("d", "b", "c", "a"), `always "boards" | "a", "b", "c", …`, 7},
		{"the same in other tests", texts("boards"), texts("boards"), `always "boards"`, 3},
		{"two texts", texts("a", "b"), nil, `only ever "a" or "b"`, 2},
		{"three texts", texts("b", "a", ""), nil, `only ever "", "a" or "b"`, 1},
		{"texts and numbers", texts("b", "10", "a", "9"), nil, `only ever 9, 10, "a" or "b"`, 1},
		{"a text never set", texts(""), texts("a"), "never set, unset", 0},
		{"made up, of one length and few characters", texts(many...), nil, "always 4 characters long and only made of a-z", 1},
		{"made up, and others have more", texts(many...), texts("a-B", "x"), `always 4 characters long and only made of a-z | 1 to 3 long, also "-" and A-Z`, 5},
		{"made up, and others are all of one other length", texts(many...), texts("ab"), "always 4 characters long and only made of a-z | 2 long", 5},
		{"made up, of any length", texts(append([]string{"0"}, many...)...), nil, "only made of 0-9 and a-z", 1},
		{"made up, of any length and characters", texts(append([]string{"-"}, many...)...), nil, "", 0},
		{"one number", one(7), nil, "always 7", 3},
		{"a number never set", one(0), one(0, 1), "never set, unset", 0},
		{"two numbers", one(10, 2.5), one(30, 4), "only ever 2.5 or 10 | 4, 30", 6},
		{"many numbers", one(1, 2, 3, 4, 5, 6), nil, "", 0},
		{"many numbers, others outside them", one(1, 2, 3, 4, 5, 6), one(-1, 4), "1 to 6 | -1 to 4", 5},
		{"many numbers, others among them", one(1, 2, 3, 4, 5, 6), one(2, 4), "", 0},
		{"always true", flag("true"), nil, "always true", 2},
		{"never true", flag("false"), flag("true"), "never set, unset", 0},
		{"both", flag("true", "false"), nil, "", 0},
		{"a length", size(2), nil, "always 2 entries", 2},
		{"a length of one", size(1), size(1, 3), "always 1 entry | 1 to 3 entries", 6},
		{"lengths", size(6, 9), size(6, 7), "6 to 9 entries", 1},
		{"lengths, others less", size(6, 9), size(2, 7), "6 to 9 entries | 2 to 7 entries", 5},
		{"nothing in it", size(0), size(3), "never set, unset", 0},
		{"nil", is(probe.Nil), is(probe.Set), "never set, unset", 0},
		{"not always nil", is(probe.Nil, probe.Set), nil, "", 0},
		{"never nil", is(probe.Set), is(probe.Nil), "", 0},
		{"types", typ("string"), typ("string"), "", 0},
		{"types, others more", typ("string", "map[string]interface {}"), typ("[]interface {}"), "only ever map[string]any or string | []any", 5},
	} {
		got := ""
		s, ok := fact(c.mine, c.other)
		if ok {
			got = s.Is
			if s.Others != "" {
				got += " | " + s.Others
			}
			if s.Unset {
				got += ", unset"
			}
		}
		if got != c.want || ok && s.rank != c.rank {
			t.Errorf("%s: %q with rank %d, want %q with %d", c.name, got, s.rank, c.want, c.rank)
		}
	}
}

func at(where string, s *probe.Shape) *probe.Shape {
	s.Where = strings.ReplaceAll(where, " ", "\t")
	return s
}

func seen(shapes ...*probe.Shape) map[string]*probe.Shape {
	out := map[string]*probe.Shape{}
	for _, s := range shapes {
		out[s.Of+" "+s.Where] = s
	}
	return out
}

// Places that hold the same are said in one line, a function's own variables
// come before what is in them, and what other tests do vary before the rest.
func TestCompare(t *testing.T) {
	run := func(id string) map[string]*probe.Shape {
		return seen(
			at("b.go G z", texts("other file")),
			at("a.go F env.Session.ID", texts("s")),
			at("a.go F env.Name", texts("s")),
			at("a.go F name", texts("fixed")),
			at("a.go F lang", texts("de")),
			at("a.go F id", texts(id)),
			at("a.go F from", texts("b", "a")),
			at("a.go F to", texts("a", "b")),
			at("a.go E x", texts("first")),
		)
	}
	others := seen(at("a.go F lang", texts("en")), at("a.go H only", texts("in other tests")))
	var got []string
	for _, s := range compare([]map[string]*probe.Shape{run("anna"), run("bert"), run("carl")}, others) {
		got = append(got, s.Path+" "+s.Func+" "+s.String())
	}
	want := []string{
		`a.go E x: always "first"`,
		`a.go F lang: always "de" (other tests: "en")`,
		`a.go F name: always "fixed"`,
		// Their values came in another order, which is no difference.
		`a.go F from, to: only ever "a" or "b"`,
		// Each run made up another one, so there are more than those three.
		`a.go F id: always 4 characters long and only made of a-z`,
		`a.go F env.Name, env.Session.ID: always "s"`,
		`b.go G z: always "other file"`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if got := compare(nil, others); len(got) != 0 {
		t.Errorf("the agreed tests saw nothing, and it says %v", got)
	}
}
