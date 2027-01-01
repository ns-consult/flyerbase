package storage

import (
	"cmp"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strconv"
	"time"
	"unicode/utf16"

	"github.com/ns-consult/flyerbase/internal/event"
)

// Request is what the conditions of the rules can ask about.
type Request struct {
	Bucket string `json:"bucket"`
	Name   string `json:"name"`
	// Method is get, list, create, update or delete: a condition that looks up a
	// document is worked out only for the methods of its allow statement.
	Method string `json:"method,omitempty"`
	// Listing says that the file is wanted for a listing: Firebase then knows its folder
	// alone, so what needs the file's own name is a no.
	Listing bool `json:"listing,omitempty"`
	// Auth is request.auth: nil for a visitor, and else a map with uid and token.
	Auth any       `json:"auth"`
	Time time.Time `json:"time"`
	// Stored is resource, the file that has the name, and Incoming is request.resource,
	// the one that is to have it. Each is nil where there is none, and for a listing.
	Stored   *File `json:"stored,omitempty"`
	Incoming *File `json:"incoming,omitempty"`
}

// File is what the conditions can ask of a file. Two that are alike are still two: Firebase
// also compares what isn't here, such as when they were made.
type File struct {
	Size        int64  `json:"size"`
	ContentType string `json:"contentType"`
	Name        string `json:"name"`
}

// field is a field of a file, or false for one that isn't known here.
func (f *File) field(name string) (any, bool) {
	switch name {
	case "size":
		return json.Number(strconv.FormatInt(f.Size, 10)), true
	case "contentType":
		return f.ContentType, true
	case "name":
		return f.Name, true
	}
	return nil, false
}

// orNull is the file as a value.
func (f *File) orNull() any {
	if f == nil {
		return nil
	}
	return f
}

// errNoValue is what Firebase calls an error: something is missing or of another kind.
// Whatever needs it is one too, and a condition that ends so is a no.
var errNoValue = errors.New("no value")

// maxSteps ends a condition whose functions call each other over and over.
const maxSteps = 10000

// pathValue is what {name=**} stands for. It is no text.
type pathValue []string

// double is a number that the rules write with a fraction, such as 5.0. What comes from
// a token and has none is a whole number.
type double float64

// lazy is an argument or a let: an error in it matters only where it is used.
type lazy struct {
	n    *node
	in   *frame
	done bool
	v    any
	err  error
}

type frame struct{ args, lets []*lazy }

type evaluation struct {
	req   Request
	c     *condition
	parts []string // of the pattern
	path  []string // of the file
	steps int
	// docs are the documents that the rules service reads for the request, or nil.
	docs *documents
}

// holds says whether the condition is a yes for a file that its pattern covers.
func (c *condition) holds(parts, path []string, r Request) bool {
	e := &evaluation{req: r, c: c, parts: parts, path: path}
	yes, err := e.truth(c.If, &frame{})
	return err == nil && yes
}

func (e *evaluation) truth(n *node, f *frame) (bool, error) {
	v, err := e.value(n, f)
	if err != nil {
		return false, err
	}
	b, ok := v.(bool)
	if !ok {
		return false, errNoValue
	}
	return b, nil
}

func (e *evaluation) values(ns []*node, f *frame) ([]any, error) {
	out := make([]any, len(ns))
	for i, n := range ns {
		var err error
		if out[i], err = e.value(n, f); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (e *evaluation) value(n *node, f *frame) (any, error) {
	if e.steps++; e.steps > maxSteps {
		return nil, errNoValue
	}
	switch n.Op {
	case "null":
		return nil, nil
	case "true", "false":
		return n.Op == "true", nil
	case "text":
		return n.Text, nil
	case "int":
		return json.Number(n.Text), nil
	case "double":
		d, err := strconv.ParseFloat(n.Text, 64)
		return double(d), err
	case "auth":
		return e.req.Auth, nil
	case "time":
		return e.req.Time, nil
	case opStored:
		return e.req.Stored.orNull(), nil
	case opIncoming:
		return e.req.Incoming.orNull(), nil
	case "name":
		return e.part(n.N)
	case "arg":
		return e.force(f.args[n.N])
	case "let":
		return e.force(f.lets[n.N])
	case "call":
		return e.call(n, f)
	case "!":
		b, err := e.truth(n.X[0], f)
		return !b, err
	case "neg":
		v, err := e.value(n.X[0], f)
		if err != nil {
			return nil, err
		}
		return negate(v)
	case "&&", "||":
		return e.either(n, f)
	case opGet, opExists:
		return e.lookUp(n, f)
	}
	xs, err := e.values(n.X, f)
	if err != nil {
		return nil, err
	}
	switch n.Op {
	case "list":
		return xs, nil
	case "member":
		switch of := xs[0].(type) {
		case map[string]any:
			if v, ok := of[n.Text]; ok {
				return v, nil
			}
		case *File:
			if v, ok := of.field(n.Text); ok {
				return v, nil
			}
		case *resourceDoc:
			switch n.Text {
			case "data":
				return of.data, nil
			case "id":
				return of.id, nil
			}
		}
	case "date":
		return date(xs)
	case "matches":
		return matchesText(xs[0], xs[1])
	case "split":
		return splitText(xs[0], xs[1])
	case "size":
		return sizeOf(xs[0])
	case "lower":
		return lowerText(xs[0])
	case "upper":
		return upperText(xs[0])
	case "at":
		return atIndex(xs[0], n.N)
	case "==", "!=":
		if err := e.comparable(n, f, xs[0], xs[1]); err != nil {
			return nil, err
		}
		return equal(xs[0], xs[1]) == (n.Op == "=="), nil
	case "<", "<=", ">", ">=":
		return ordered(n.Op, xs[0], xs[1])
	case "in":
		if hidden(xs[0]) {
			return nil, errNoValue
		}
		return contained(xs[0], xs[1])
	case "+", "-", "*", "%":
		return arithmetic(n.Op, xs[0], xs[1])
	}
	return nil, errNoValue // also "missing", and what a newer version may have
}

// either is && and ||: one side alone can settle them, whatever the other one is.
func (e *evaluation) either(n *node, f *frame) (any, error) {
	settles := n.Op == "||"
	a, errA := e.truth(n.X[0], f)
	if errA == nil && a == settles {
		return settles, nil
	}
	b, errB := e.truth(n.X[1], f)
	if errB == nil && b == settles {
		return settles, nil
	}
	return !settles, errors.Join(errA, errB)
}

func (e *evaluation) call(n *node, f *frame) (any, error) {
	return e.value(e.c.Funcs[n.N].Return, e.frameOf(n, f))
}

// frameOf is the frame of the function that n calls, whose arguments are worked out in f.
func (e *evaluation) frameOf(n *node, f *frame) *frame {
	fn := e.c.Funcs[n.N]
	in := &frame{}
	for _, x := range n.X {
		in.args = append(in.args, &lazy{n: x, in: f})
	}
	for _, x := range fn.Lets {
		in.lets = append(in.lets, &lazy{n: x, in: in})
	}
	return in
}

func (e *evaluation) force(l *lazy) (any, error) {
	if !l.done {
		l.v, l.err = e.value(l.n, l.in)
		l.done = true
	}
	return l.v, l.err
}

// part is what the i-th part of the pattern stands for in the file's path.
func (e *evaluation) part(i int) (any, error) { return e.partOf(i, false) }

// partOf is part, and with named also where the request is for a listing.
func (e *evaluation) partOf(i int, named bool) (any, error) {
	if e.req.Listing && !named && i == len(e.parts)-1 {
		return nil, errNoValue
	}
	first := slices.IndexFunc(e.parts, isMany)
	last := len(e.parts) - 1
	for last >= 0 && !isMany(e.parts[last]) {
		last--
	}
	after := len(e.parts) - i // as many parts of the path are left from here on
	switch {
	case first < 0 || i < first:
		return e.path[i], nil
	case i > last:
		return e.path[len(e.path)-after], nil
	case first == last:
		return pathValue(e.path[i : len(e.path)-after+1]), nil
	}
	return nil, errNoValue // between two of any length, it could be this part or that
}

func date(xs []any) (any, error) {
	var n [3]int
	for i, x := range xs {
		whole, _, ok := number(x)
		if !ok || whole < 1 || whole > 9999 {
			return nil, errNoValue
		}
		n[i] = int(whole)
	}
	t := time.Date(n[0], time.Month(n[1]), n[2], 0, 0, 0, 0, time.UTC)
	if t.Month() != time.Month(n[1]) || t.Day() != n[2] {
		return nil, errNoValue // there is no such day
	}
	return t, nil
}

// number is a number as a whole one, if it is that, and as a fraction.
func number(v any) (whole int64, fraction float64, isWhole bool) {
	if d, ok := v.(double); ok {
		return 0, float64(d), false
	}
	if i, ok := event.Whole(v); ok {
		return i, float64(i), true
	}
	switch n := v.(type) {
	case float64:
		return 0, n, false
	case json.Number:
		if f, err := n.Float64(); err == nil {
			return 0, f, false
		}
	}
	return 0, math.NaN(), false
}

// compareNumbers orders two numbers as Firebase does: whole ones exactly, and a whole one
// and a fraction as fractions.
func compareNumbers(a, b any) (int, bool) {
	i, f, wholeA := number(a)
	j, g, wholeB := number(b)
	if wholeA && wholeB {
		return cmp.Compare(i, j), true
	}
	return cmp.Compare(f, g), !math.IsNaN(f) && !math.IsNaN(g)
}

// equal compares values of any kind. Those of two kinds differ, and so do 5 and 5.0
// inside of a list or a map.
func equal(a, b any) bool {
	if c, ok := compareNumbers(a, b); ok {
		return c == 0
	}
	return same(a, b)
}

func same(a, b any) bool {
	_, _, wholeA := number(a)
	_, _, wholeB := number(b)
	if c, ok := compareNumbers(a, b); ok {
		return wholeA == wholeB && c == 0
	}
	switch a := a.(type) {
	case nil:
		return b == nil
	case bool:
		b, ok := b.(bool)
		return ok && a == b
	case string:
		b, ok := b.(string)
		return ok && a == b
	case time.Time:
		b, ok := b.(time.Time)
		return ok && a.Equal(b)
	case *File:
		b, ok := b.(*File)
		return ok && a == b
	case pathValue:
		b, ok := b.(pathValue)
		return ok && slices.Equal(a, b)
	case []any:
		b, ok := b.([]any)
		return ok && slices.EqualFunc(a, b, same)
	case map[string]any:
		b, ok := b.(map[string]any)
		if !ok || len(a) != len(b) {
			return false
		}
		for k, v := range a {
			if w, ok := b[k]; !ok || !same(v, w) {
				return false
			}
		}
		return true
	}
	return false
}

func ordered(op string, a, b any) (any, error) {
	c, ok := compareNumbers(a, b)
	if !ok {
		switch x := a.(type) {
		case string:
			y, same := b.(string)
			c, ok = compareTexts(x, y), same
		case time.Time:
			y, same := b.(time.Time)
			c, ok = x.Compare(y), same
		}
	}
	if !ok {
		return nil, errNoValue
	}
	switch op {
	case "<":
		return c < 0, nil
	case "<=":
		return c <= 0, nil
	case ">":
		return c > 0, nil
	}
	return c >= 0, nil
}

// contained is a in b: a list has the value, or a map the key.
func contained(a, b any) (any, error) {
	switch b := b.(type) {
	case []any:
		return slices.ContainsFunc(b, func(x any) bool { return same(a, x) }), nil
	case map[string]any:
		if k, ok := a.(string); ok {
			_, has := b[k]
			return has, nil
		}
	}
	return nil, errNoValue
}

// compareTexts orders texts as Firebase does, by their UTF-16 units.
func compareTexts(a, b string) int {
	return slices.Compare(utf16.Encode([]rune(a)), utf16.Encode([]rune(b)))
}
