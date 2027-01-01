package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/query"
	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

// The functions that look up a document, by their names after firestore.
const (
	opGet    = "get"
	opExists = "exists"
)

// document translates firestore.get() and firestore.exists(). The path is a document of
// the default database: the rules service reads it from the commit log.
func (c *compiler) document(op string, args []firestore.Expr, in env) (*node, error) {
	if len(args) != 1 {
		return nil, fmt.Errorf("firestore.%s() with a number of arguments that isn't 1", op)
	}
	p, ok := args[0].(*firestore.PathLit)
	if !ok {
		return nil, fmt.Errorf("firestore.%s() of something that isn't a path such as /databases/(default)/documents/users/$(request.auth.uid)", op)
	}
	parts := p.Parts
	if len(parts) < 3 || parts[0].Lit != "databases" || parts[2].Lit != "documents" {
		return nil, fmt.Errorf("firestore.%s() of a path that doesn't begin with /databases/(default)/documents", op)
	}
	if parts[1].Lit != "(default)" {
		return nil, fmt.Errorf("firestore.%s() of a document in another database than (default)", op)
	}
	rest := parts[3:]
	if len(rest) == 0 || len(rest)%2 != 0 {
		return nil, fmt.Errorf("firestore.%s() of a path with %d parts after /documents, which names no document", op, len(rest))
	}
	segs := make([]*node, 0, len(rest))
	for _, part := range rest {
		if part.Expr == nil {
			segs = append(segs, &node{Op: "text", Text: part.Lit})
			continue
		}
		n, err := c.expr(part.Expr, in)
		if err != nil {
			return nil, err
		}
		segs = append(segs, n)
	}
	return &node{Op: op, X: segs}, nil
}

// paths checks that the path of each document is made of fixed words, the named parts of
// the file's path and request.auth.uid, also where an argument or a let is one of them.
// Whatever else could name a document that the file has nothing to do with.
func (c *compiler) paths() error {
	type body struct {
		n  *node
		in int // the function, or -1
	}
	bodies := []body{{c.cond.If, -1}}
	for i, f := range c.cond.Funcs {
		bodies = append(bodies, body{f.Return, i})
		for _, l := range f.Lets {
			bodies = append(bodies, body{l, i})
		}
	}
	var walk func(n *node, visit func(*node))
	walk = func(n *node, visit func(*node)) {
		visit(n)
		for _, x := range n.X {
			walk(x, visit)
		}
	}
	// key says whether n is a part of a path that may be looked up. A function never
	// calls itself, so this ends.
	var key func(n *node, in int) bool
	key = func(n *node, in int) bool {
		switch n.Op {
		case "text", "name":
			return true
		case "member":
			return n.Text == "uid" && n.X[0].Op == "auth"
		case "let":
			return in >= 0 && key(c.cond.Funcs[in].Lets[n.N], in)
		case "arg":
			ok := in >= 0
			for _, b := range bodies {
				walk(b.n, func(x *node) {
					if ok && x.Op == "call" && x.N == in && !key(x.X[n.N], b.in) {
						ok = false
					}
				})
			}
			return ok
		}
		return false
	}
	for _, b := range bodies {
		var err error
		walk(b.n, func(n *node) {
			if err != nil || (n.Op != opGet && n.Op != opExists) {
				return
			}
			for _, seg := range n.X {
				if !key(seg, b.in) {
					err = fmt.Errorf("a part of the path of firestore.%s() that is neither a fixed word, a named part of the file's path nor request.auth.uid", n.Op)
					for f, i := range c.at {
						if i == b.in {
							err = within(f, err)
						}
					}
					return
				}
			}
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// looksUp says whether the condition reads a document.
func (c *condition) looksUp() bool {
	var in func(n *node) bool
	in = func(n *node) bool {
		return n != nil && (n.Op == opGet || n.Op == opExists || slices.ContainsFunc(n.X, in))
	}
	if in(c.If) {
		return true
	}
	for _, f := range c.Funcs {
		if in(f.Return) || slices.ContainsFunc(f.Lets, in) {
			return true
		}
	}
	return false
}

// Documents reads the document at a path under /databases/(default)/documents, as it was
// committed last: its fields, the Firestore types of those that aren't plain JSON by their
// field paths, and whether it is there at all. If it can't tell, the error says why.
type Documents func(ctx context.Context, path string) (data map[string]any, types map[string]string, found bool, err error)

// Lookup is what the rules service needs to work out the conditions that look up documents
// for r, or nil if none of those covers the file and the method.
func (m *Matcher) Lookup(r Request) (json.RawMessage, error) {
	if !m.asks(r) {
		return nil, nil
	}
	return json.Marshal(r)
}

func (m *Matcher) asks(r Request) bool {
	path := r.path()
	return slices.ContainsFunc(m.conditions, func(c matched) bool { return c.asks(path, r) })
}

func (c matched) asks(path []string, r Request) bool {
	return c.looks && slices.Contains(c.Methods, r.Method) && fits(c.parts, path)
}

func (r Request) path() []string {
	return append([]string{"b", r.Bucket, "o"}, strings.Split(r.Name, "/")...)
}

// ReadLookup reads what Lookup made.
func ReadLookup(data []byte) (Request, error) {
	var r Request
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&r); err != nil {
		return Request{}, err
	}
	return r, nil
}

// Resolve works out the conditions that look up documents for r, and says which of them
// hold, by their names in context.matches. Each document is read once for r. If one can't
// be read, the error is why, and nothing is decided.
func (m *Matcher) Resolve(ctx context.Context, r Request, read Documents) ([]string, error) {
	path := r.path()
	docs := &documents{ctx: ctx, read: read, seen: map[string]*resourceDoc{}}
	var out []string
	for _, c := range m.conditions {
		if !c.asks(path, r) {
			continue
		}
		e := &evaluation{req: r, c: c.condition, parts: c.parts, path: path, docs: docs}
		yes, err := e.truth(c.If, &frame{})
		if u := (*unread)(nil); errors.As(err, &u) {
			return nil, u.err
		}
		if err == nil && yes {
			out = append(out, c.key)
		}
	}
	return out, nil
}

// ErrNoLog is what Documents says, wrapped, where the commit log answers that it has
// no stream for the database at all. That isn't a document that is missing: the rules
// service may be looking in the wrong place. So a lookup there is neither a yes nor a
// no: whatever condition needs it is a no, !firestore.exists() too, and the decision
// is made without it.
var ErrNoLog = errors.New("the database has no commit log")

// documents are those that one request reads.
type documents struct {
	ctx  context.Context
	read Documents
	seen map[string]*resourceDoc // nil for one that isn't there
	// nolog is set once the log has said that it has no stream for the database.
	nolog bool
}

// unread is a document that couldn't be read. Unlike errNoValue, it decides nothing.
type unread struct{ err error }

func (u *unread) Error() string { return u.err.Error() }

// resourceDoc is what firestore.get() gives: a document, with its id and its data.
type resourceDoc struct {
	id   string
	data map[string]any
}

// opaque is a value of a document that the rules here don't compare, such as a
// timestamp, bytes or a reference: JSON has a text for it, and Firebase a value of
// another kind. A comparison with it is an error, so never a yes.
type opaque string

func (d *documents) get(path string) (*resourceDoc, error) {
	if doc, ok := d.seen[path]; ok {
		return doc, nil
	}
	if d.nolog {
		return nil, errNoValue
	}
	if d.read == nil {
		return nil, &unread{errors.New("the documents can't be read here")}
	}
	data, types, found, err := d.read(d.ctx, path)
	if errors.Is(err, ErrNoLog) {
		d.nolog = true
		return nil, errNoValue
	}
	if err != nil {
		return nil, &unread{err}
	}
	var doc *resourceDoc
	if found {
		if data == nil {
			data = map[string]any{}
		}
		doc = &resourceDoc{id: path[strings.LastIndex(path, "/")+1:], data: documentData(data, types)}
	}
	d.seen[path] = doc
	return doc, nil
}

// documentData is a document's fields as the conditions compare them.
func documentData(data map[string]any, types map[string]string) map[string]any {
	var out any = data
	for _, k := range slices.Sorted(maps.Keys(types)) {
		segs, err := query.TypePath(k)
		if err != nil || len(segs) == 0 {
			continue
		}
		out = retype(out, segs, types[k])
	}
	m, _ := out.(map[string]any)
	return m
}

// retype gives the value at the field path its Firestore type.
func retype(v any, segs []string, typ string) any {
	if len(segs) == 0 {
		if typ != "double" {
			return opaque(typ)
		}
		if f, ok := query.ParseDouble(v); ok {
			return double(f)
		}
		if _, f, _ := number(v); !math.IsNaN(f) {
			return double(f)
		}
		return v
	}
	switch x := v.(type) {
	case map[string]any:
		if e, ok := x[segs[0]]; ok {
			y := maps.Clone(x)
			y[segs[0]] = retype(e, segs[1:], typ)
			return y
		}
	case []any:
		if i, err := strconv.Atoi(segs[0]); err == nil && i >= 0 && i < len(x) {
			y := slices.Clone(x)
			y[i] = retype(x[i], segs[1:], typ)
			return y
		}
	}
	return v
}

// lookUp is the value of firestore.get() or firestore.exists().
func (e *evaluation) lookUp(n *node, f *frame) (any, error) {
	segs := make([]string, len(n.X))
	for i, x := range n.X {
		v, err := e.segment(x, f)
		if err != nil {
			return nil, err
		}
		s, ok := v.(string)
		if !ok || s == "" || strings.Contains(s, "/") {
			return nil, errNoValue // it names no document
		}
		segs[i] = s
	}
	if e.docs == nil {
		return nil, &unread{errors.New("the documents can't be read here")}
	}
	doc, err := e.docs.get(strings.Join(segs, "/"))
	if err != nil {
		return nil, err
	}
	if n.Op == opExists {
		return doc != nil, nil
	}
	if doc == nil {
		return nil, errNoValue
	}
	return doc, nil
}

// segment is the value of a part of a document's path. A named part of the file's path
// is known there also in a listing: each file is asked about with its own document.
func (e *evaluation) segment(n *node, f *frame) (any, error) {
	if e.steps++; e.steps > maxSteps {
		return nil, errNoValue
	}
	switch n.Op {
	case "name":
		return e.partOf(n.N, true)
	case "let":
		return e.segment(f.lets[n.N].n, f.lets[n.N].in)
	case "arg":
		return e.segment(f.args[n.N].n, f.args[n.N].in)
	}
	return e.value(n, f)
}

// fromDocument says whether the value of n comes out of a document.
func (e *evaluation) fromDocument(n *node, f *frame) bool {
	if e.docs == nil {
		return false
	}
	for {
		if e.steps++; e.steps > maxSteps {
			return false
		}
		switch n.Op {
		case opGet:
			return true
		case "member", "at":
			n = n.X[0]
		case "let":
			n, f = f.lets[n.N].n, f.lets[n.N].in
		case "arg":
			n, f = f.args[n.N].n, f.args[n.N].in
		case "call":
			in := e.frameOf(n, f)
			n, f = e.c.Funcs[n.N].Return, in
		default:
			return false
		}
	}
}

// comparable is errNoValue where a document has a value that can't be compared with the
// other one: one of another kind, or one that isn't JSON. Firebase may say no there, or
// yes, and here it is a no, also for !=.
func (e *evaluation) comparable(n *node, f *frame, a, b any) error {
	if hidden(a) || hidden(b) {
		return errNoValue
	}
	if kindOf(a) != kindOf(b) && (e.fromDocument(n.X[0], f) || e.fromDocument(n.X[1], f)) {
		return errNoValue
	}
	return nil
}

// hidden says whether v is or has a value that isn't compared here.
func hidden(v any) bool {
	switch v := v.(type) {
	case opaque, *resourceDoc:
		return true
	case []any:
		return slices.ContainsFunc(v, hidden)
	case map[string]any:
		for _, x := range v {
			if hidden(x) {
				return true
			}
		}
	}
	return false
}

func kindOf(v any) string {
	if _, f, whole := number(v); whole || !math.IsNaN(f) {
		return "number"
	}
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "bool"
	case string:
		return "string"
	case []any:
		return "list"
	case map[string]any:
		return "map"
	case time.Time:
		return "timestamp"
	case pathValue:
		return "path"
	case *File:
		return "file"
	}
	return fmt.Sprintf("%T", v)
}
