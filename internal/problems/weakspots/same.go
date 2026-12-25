package weakspots

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/ns-consult/flyerbase/internal/problems/weakspots/probe"
)

// Same is something that the agreed tests never vary in a function that the
// fix changes. A wrong fix that only works for that gets past them.
type Same struct {
	Path string `json:"path"`
	Func string `json:"func"`
	// What are the variables, or parts of them, that this holds for: "ids[]"
	// are the entries of ids, "data{}" the values in data and "data{key}" its
	// keys.
	What []string `json:"what"`
	// Is says what they always are, as in `always "boards"` or "6 to 9
	// entries", and Others what other tests have there, if they have more.
	Is     string `json:"is"`
	Others string `json:"others,omitempty"`
	// Unset is set for what no agreed test gives a value.
	Unset bool `json:"unset,omitempty"`

	rank int
}

// Ranks of what the agreed tests never vary, among the parts of one
// variable. What other tests do vary surely can be something else.
const (
	rankOthers = 4 // on top, when other tests have something else there
	rankFixed  = 3 // one text or number
	rankTwo    = 2 // one of two, or a length that is always the same
	rankFew    = 1
)

// compare lists what stayed the same in all runs of the agreed tests, mine,
// with what the other tests had there.
func compare(mine []map[string]*probe.Shape, others map[string]*probe.Shape) []Same {
	byFact := map[string]*Same{}
	all := merged(mine)
	for _, key := range slices.Sorted(maps.Keys(all)) {
		s, ok := fact(all[key], others[key])
		if !ok {
			continue
		}
		file, fn, what := place(all[key].Where)
		s.Path, s.Func, s.What = file, fn, []string{what}
		k := strings.Join([]string{file, fn, s.Is, s.Others}, "\x00")
		if have := byFact[k]; have != nil {
			have.What = append(have.What, what)
		} else {
			byFact[k] = &s
		}
	}
	out := make([]Same, 0, len(byFact))
	for _, k := range slices.Sorted(maps.Keys(byFact)) {
		s := byFact[k]
		slices.SortStableFunc(s.What, func(a, b string) int { return depth(a) - depth(b) })
		out = append(out, *s)
	}
	// A function's own variables come first, then what is in them.
	slices.SortStableFunc(out, func(a, b Same) int {
		return cmp.Or(strings.Compare(a.Path, b.Path), strings.Compare(a.Func, b.Func), depth(a.What[0])-depth(b.What[0]), b.rank-a.rank)
	})
	return out
}

// merged is what several runs of the same tests had. Where not all had the
// same values, the tests make them up, and there are more than those.
func merged(runs []map[string]*probe.Shape) map[string]*probe.Shape {
	out := map[string]*probe.Shape{}
	for _, run := range runs {
		for key, s := range run {
			have := out[key]
			if have == nil {
				out[key] = &probe.Shape{Where: s.Where, Of: s.Of, Min: s.Min, Max: s.Max}
				out[key].Add(s)
				continue
			}
			varies := len(without(s.Values, have.Values))+len(without(have.Values, s.Values)) > 0
			have.Add(s)
			have.More = have.More || varies
		}
	}
	return out
}

// depth is how far in a part of a variable is.
func depth(what string) int {
	return strings.Count(what, ".") + strings.Count(what, "[]") + strings.Count(what, "{")
}

// fact says what a place always was in the agreed tests, mine, if that is
// worth saying. other is what it was in the other tests, or nil.
func fact(mine, other *probe.Shape) (Same, bool) {
	if other == nil {
		other = &probe.Shape{Min: mine.Min, Max: mine.Max}
	}
	mine, other = inOrder(mine), inOrder(other)
	switch mine.Of {
	case probe.OfNil:
		return Same{Is: neverSet, Unset: true}, !slices.Contains(mine.Values, probe.Set)
	case probe.OfType:
		// That a test uses these types only is no news unless others come.
		extra := without(other.Values, mine.Values)
		return Same{Is: only(types(mine.Values)), Others: some(types(extra), other.More), rank: rankFew + rankOthers}, !mine.More && len(extra) > 0
	case probe.OfLength:
		return length(mine, other)
	}
	return value(mine, other)
}

// inOrder is a shape with its numbers from the least to the most, and then its
// texts from A to Z. The order that they came in says nothing: a test that goes
// through a map has another one in each run, as have packages whose tests run
// at the same time.
func inOrder(s *probe.Shape) *probe.Shape {
	out := *s
	out.Values = slices.SortedFunc(slices.Values(s.Values), func(a, b string) int {
		x, noX := strconv.ParseFloat(a, 64)
		y, noY := strconv.ParseFloat(b, 64)
		switch {
		case noX == nil && noY == nil:
			return cmp.Compare(x, y)
		case noX == nil:
			return -1
		case noY == nil:
			return 1
		}
		return strings.Compare(a, b)
	})
	return &out
}

const neverSet = "never set"

// types are names of types as code has them.
func types(names []string) []string {
	out := slices.Clone(names)
	for i, n := range out {
		out[i] = strings.ReplaceAll(n, "interface {}", "any")
	}
	return out
}

// length is what the number of entries always was.
func length(mine, other *probe.Shape) (Same, bool) {
	if mine.Max == 0 {
		return Same{Is: neverSet, Unset: true}, true
	}
	s := Same{Is: entries(mine), rank: rankFew}
	if mine.Min == mine.Max {
		s.rank = rankTwo
	}
	if other.Min < mine.Min || other.Max > mine.Max {
		s.Others, s.rank = entries(other), s.rank+rankOthers
	}
	return s, true
}

// value is what a text, a number or a bool always was.
func value(mine, other *probe.Shape) (Same, bool) {
	text := slices.Contains(mine.Kinds, "string")
	if mine.More {
		if text {
			return kindOfText(mine, other)
		}
		return Same{Is: bounds(mine), Others: bounds(other), rank: rankFew + rankOthers},
			other.Min < mine.Min || other.Max > mine.Max
	}
	if !slices.ContainsFunc(mine.Values, func(v string) bool { return !zero(v) }) {
		return Same{Is: neverSet, Unset: true}, true
	}
	if len(mine.Kinds) == 1 && mine.Kinds[0] == "bool" {
		return Same{Is: "always " + mine.Values[0], rank: rankTwo}, len(mine.Values) == 1
	}
	s := Same{Is: only(quoted(mine.Values, text)), rank: max(rankFixed+1-len(mine.Values), rankFew)}
	if extra := without(other.Values, mine.Values); len(extra) > 0 {
		s.Others = some(quoted(extra, slices.Contains(other.Kinds, "string")), other.More)
		s.rank += rankOthers
	}
	return s, true
}

// kindOfText is what many different texts have in common, which is how they
// are made up: as long as each other, or of the same few characters.
func kindOfText(mine, other *probe.Shape) (Same, bool) {
	var is, others []string
	s := Same{rank: rankFew}
	if mine.Min == mine.Max {
		is = append(is, fmt.Sprintf("always %s characters long", number(mine.Max)))
		if other.Min != mine.Min || other.Max != mine.Max {
			others = append(others, bounds(other)+" long")
		}
	}
	if len(without(mine.Chars, []string{"a-z", "A-Z", "0-9"})) == 0 {
		is = append(is, "only made of "+andList(slices.Sorted(slices.Values(mine.Chars))))
		if extra := without(other.Chars, mine.Chars); len(extra) > 0 {
			others = append(others, "also "+andList(quoteChars(extra)))
		}
	}
	s.Is, s.Others = strings.Join(is, " and "), strings.Join(others, ", ")
	if s.Others != "" {
		s.rank += rankOthers
	}
	return s, len(is) > 0
}

// zero reports whether a value is one that nobody had to set.
func zero(v string) bool { return v == "" || v == "0" || v == "false" }

func entries(s *probe.Shape) string {
	switch {
	case s.Min == s.Max && s.Max == 1:
		return "always 1 entry"
	case s.Min == s.Max:
		return "always " + number(s.Max) + " entries"
	}
	return bounds(s) + " entries"
}

// bounds are the least and the most of something.
func bounds(s *probe.Shape) string {
	if s.Min == s.Max {
		return number(s.Max)
	}
	return number(s.Min) + " to " + number(s.Max)
}

func number(f float64) string { return strconv.FormatFloat(f, 'g', -1, 64) }

// only says that something is one of these.
func only(vs []string) string {
	if len(vs) == 1 {
		return "always " + vs[0]
	}
	return "only ever " + orList(vs)
}

func orList(vs []string) string { return listed(vs, "or") }

func andList(vs []string) string { return listed(vs, "and") }

func listed(vs []string, last string) string {
	if len(vs) < 2 {
		return strings.Join(vs, "")
	}
	return strings.Join(vs[:len(vs)-1], ", ") + " " + last + " " + vs[len(vs)-1]
}

// some are the first few of what other tests have.
func some(vs []string, more bool) string {
	const few = 3
	if len(vs) == 0 {
		return ""
	}
	if len(vs) > few || more {
		return strings.Join(vs[:min(len(vs), few)], ", ") + ", …"
	}
	return strings.Join(vs, ", ")
}

// quoted has the values in quotes that are text.
func quoted(vs []string, text bool) []string {
	out := slices.Clone(vs)
	for i, v := range out {
		if _, err := strconv.ParseFloat(v, 64); text && v != "true" && v != "false" && err != nil {
			out[i] = strconv.Quote(v)
		}
	}
	return out
}

func quoteChars(cs []string) []string {
	out := slices.Clone(cs)
	slices.Sort(out)
	for i, c := range out {
		if len(c) == 1 {
			out[i] = strconv.Quote(c)
		}
	}
	return out
}

func without(vs, not []string) []string {
	return slices.DeleteFunc(slices.Clone(vs), func(v string) bool { return slices.Contains(not, v) })
}
