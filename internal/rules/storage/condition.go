package storage

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/ns-consult/flyerbase/internal/rules/firestore"
)

// condition is what an allow statement asks for beyond the path: paths.json has it, the
// Storage API works it out for each file, and the policy asks whether it was a yes.
// Cedar has neither an error that a negation keeps nor values of any kind, and here
// both decide who gets in.
type condition struct {
	Match string     `json:"match"`
	If    *node      `json:"if"`
	Funcs []function `json:"functions,omitempty"`
	// Methods are those of a condition that looks up documents: the rules service
	// works it out, and only for these.
	Methods []string `json:"methods,omitempty"`
}

type function struct {
	Args   int     `json:"args,omitempty"`
	Lets   []*node `json:"lets,omitempty"`
	Return *node   `json:"return"`
}

// node is a part of a condition whose names are resolved.
type node struct {
	Op string `json:"op"`
	// Text is the literal of a "text", an "int" or a "double", and the name of a "member".
	Text string `json:"text,omitempty"`
	// N is the number of the part of the path, the argument, the let or the function.
	N int     `json:"n,omitempty"`
	X []*node `json:"x,omitempty"`
}

// The files that a condition can ask about, by the names that they have in the rules.
const (
	opStored   = "resource"
	opIncoming = "request.resource"
)

// key names the condition in the policies and in context.matches. Another version of the
// rules has another one, so it is never taken for this. No path begins like it.
func (c *condition) key() string {
	data, err := json.Marshal(c)
	if err != nil {
		panic(err) // texts and numbers only
	}
	sum := sha256.Sum256(data)
	return "if " + hex.EncodeToString(sum[:12]) + " " + c.Match
}

// check says whether the condition can be worked out for a pattern of so many parts, so
// that a paths.json that somebody changed is found when a service starts.
func (c *condition) check(parts int) error {
	bad := fmt.Errorf("%s has one that isn't complete", c.Match)
	// A function only calls those before it.
	var ok func(n *node, funcs, args, lets int) bool
	ok = func(n *node, funcs, args, lets int) bool {
		if n == nil {
			return false
		}
		want, limit := -1, -1
		switch n.Op {
		case "!", "neg", "member", "size", "lower", "upper", "at":
			want = 1
		case "&&", "||", "==", "!=", "<", "<=", ">", ">=", "in", "matches", "split", "+", "-", "*", "%":
			want = 2
		case "date":
			want = 3
		case opStored, opIncoming:
			want = 0
		case opGet, opExists:
			if len(n.X) < 2 || len(n.X)%2 != 0 {
				return false
			}
		case "name":
			limit = parts
		case "arg":
			limit = args
		case "let":
			limit = lets
		case "call":
			limit = funcs
			if n.N >= 0 && n.N < funcs {
				want = c.Funcs[n.N].Args
			}
		}
		if n.Op == "at" {
			if len(n.X) != 1 {
				return false
			}
		} else if want >= 0 && len(n.X) != want || limit >= 0 && (n.N < 0 || n.N >= limit) {
			return false
		}
		return !slices.ContainsFunc(n.X, func(x *node) bool { return !ok(x, funcs, args, lets) })
	}
	for i, f := range c.Funcs {
		for n, l := range f.Lets {
			if !ok(l, i, f.Args, n) {
				return bad
			}
		}
		if !ok(f.Return, i, f.Args, len(f.Lets)) {
			return bad
		}
	}
	if !ok(c.If, len(c.Funcs), 0, 0) {
		return bad
	}
	return nil
}

// scope is what a match statement or the service has for the conditions in it.
type scope struct {
	out   *scope
	names map[string]int // to the part of the whole path
	funcs map[string][]*firestore.Func
}

func (s *scope) inner(path firestore.Template, from int, b *firestore.Block) *scope {
	in := &scope{out: s, names: map[string]int{}, funcs: map[string][]*firestore.Func{}}
	for i, seg := range path {
		if seg.Lit == "" {
			in.names[wildcardName(seg.Var)] = from + i
		}
	}
	for _, f := range b.Funcs {
		in.funcs[f.Name] = append(in.funcs[f.Name], f)
	}
	return in
}

// compiler resolves the names of one condition.
type compiler struct {
	cond *condition
	at   map[*firestore.Func]int // -1 while it is under way
}

// env is what a name can mean where an expression stands.
type env struct {
	scope *scope
	args  []string
	lets  []string
}

func compile(match string, e firestore.Expr, s *scope) (*condition, error) {
	c := &compiler{cond: &condition{Match: match}, at: map[*firestore.Func]int{}}
	n, err := c.expr(e, env{scope: s})
	if err != nil {
		return nil, err
	}
	c.cond.If = n
	if err := c.fields(); err != nil {
		return nil, err
	}
	if err := c.paths(); err != nil {
		return nil, err
	}
	return c.cond, nil
}

// fields finds what the condition asks of a file that isn't known here, such as its
// metadata, also where an argument, a let or a function's answer is the file.
func (c *compiler) fields() error {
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
	// given are the arguments that are a file in some call.
	type arg struct{ in, n int }
	given := map[arg]bool{}
	var isFile func(n *node, in int) bool
	isFile = func(n *node, in int) bool {
		switch n.Op {
		case opStored, opIncoming:
			return true
		case "arg":
			return given[arg{in, n.N}]
		case "let":
			return isFile(c.cond.Funcs[in].Lets[n.N], in)
		case "call":
			return isFile(c.cond.Funcs[n.N].Return, n.N)
		}
		return false
	}
	var walk func(n *node, in int, visit func(*node, int))
	walk = func(n *node, in int, visit func(*node, int)) {
		visit(n, in)
		for _, x := range n.X {
			walk(x, in, visit)
		}
	}
	for more := true; more; {
		more = false
		for _, b := range bodies {
			walk(b.n, b.in, func(n *node, in int) {
				if n.Op != "call" {
					return
				}
				for i, x := range n.X {
					if to := (arg{n.N, i}); !given[to] && isFile(x, in) {
						given[to], more = true, true
					}
				}
			})
		}
	}
	var err error
	for _, b := range bodies {
		walk(b.n, b.in, func(n *node, in int) {
			if err != nil || n.Op != "member" || !isFile(n.X[0], in) {
				return
			}
			if _, ok := new(File).field(n.Text); ok {
				return
			}
			err = fmt.Errorf("%s of a file", n.Text)
			for f, i := range c.at {
				if i == in {
					err = within(f, err)
				}
			}
		})
	}
	return err
}

// globals are names that the rules have by themselves and that aren't translated.
var globals = []string{
	"request", "resource", "firestore", "timestamp", "duration", "math", "hashing", "latlng", "debug", "path", "string", "int", "float", "bool",
}

func (e env) name(name string) *node {
	if i := slices.Index(e.lets, name); i >= 0 {
		return &node{Op: "let", N: i}
	}
	if i := slices.Index(e.args, name); i >= 0 {
		return &node{Op: "arg", N: i}
	}
	for s := e.scope; s != nil; s = s.out {
		if i, ok := s.names[name]; ok {
			return &node{Op: "name", N: i}
		}
	}
	return nil
}

// isGlobal says whether x is the rules' own name, which nothing here hides.
func (e env) isGlobal(x firestore.Expr, name string) bool {
	id, ok := x.(*firestore.Ident)
	return ok && id.Name == name && e.name(name) == nil
}

// file says which file x is by itself, or "" for anything else.
func (e env) file(x firestore.Expr) string {
	if e.isGlobal(x, "resource") {
		return opStored
	}
	if m, ok := x.(*firestore.Member); ok && m.Name == "resource" && e.isGlobal(m.X, "request") {
		return opIncoming
	}
	return ""
}

func (c *compiler) all(es []firestore.Expr, in env) ([]*node, error) {
	var out []*node
	for _, e := range es {
		n, err := c.expr(e, in)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, nil
}

func (c *compiler) expr(e firestore.Expr, in env) (*node, error) {
	if f := in.file(e); f != "" {
		return &node{Op: f}, nil
	}
	switch x := e.(type) {
	case *firestore.Lit:
		return literal(x.Value, false)
	case *firestore.ListLit:
		elems, err := c.all(x.Elems, in)
		return &node{Op: "list", X: elems}, err
	case *firestore.Ident:
		if n := in.name(x.Name); n != nil {
			return n, nil
		}
		if slices.Contains(globals, x.Name) {
			return nil, fmt.Errorf("%s by itself", x.Name)
		}
		return &node{Op: "missing"}, nil // an error when it is used, as on Firebase
	case *firestore.Member:
		if in.isGlobal(x.X, "request") {
			if x.Name == "auth" || x.Name == "time" {
				return &node{Op: x.Name}, nil
			}
			return nil, fmt.Errorf("request.%s", x.Name)
		}
		if f := in.file(x.X); f != "" {
			if _, ok := new(File).field(x.Name); !ok {
				return nil, fmt.Errorf("%s.%s", f, x.Name)
			}
		}
		for _, g := range globals {
			if g != "resource" && in.isGlobal(x.X, g) {
				return nil, fmt.Errorf("%s.%s", g, x.Name)
			}
		}
		of, err := c.expr(x.X, in)
		return &node{Op: "member", Text: x.Name, X: []*node{of}}, err
	case *firestore.Unary:
		if lit, ok := x.X.(*firestore.Lit); ok && x.Op == "-" {
			if n, err := literal(lit.Value, true); err == nil {
				return n, nil
			}
		}
		if x.Op == "-" {
			of, err := c.expr(x.X, in)
			return &node{Op: "neg", X: []*node{of}}, err
		}
		if x.Op != "!" {
			return nil, fmt.Errorf("%s before something that isn't a number", x.Op)
		}
		of, err := c.expr(x.X, in)
		return &node{Op: "!", X: []*node{of}}, err
	case *firestore.Binary:
		if !slices.Contains([]string{"&&", "||", "==", "!=", "<", "<=", ">", ">=", "in", "+", "-", "*", "%"}, x.Op) {
			return nil, fmt.Errorf("the operator %s", x.Op)
		}
		both, err := c.all([]firestore.Expr{x.X, x.Y}, in)
		return &node{Op: x.Op, X: both}, err
	case *firestore.Call:
		return c.call(x, in)
	case *firestore.Unread:
		return nil, fmt.Errorf("something that can't be read (%s)", x.Why)
	case *firestore.Index:
		of, err := c.expr(x.X, in)
		if err != nil {
			return nil, err
		}
		i, ok := c.constant(x.Index, in).(json.Number)
		n, err := strconv.Atoi(i.String())
		if !ok || err != nil {
			return nil, errors.New("an index that isn't a whole number")
		}
		return &node{Op: "at", N: n, X: []*node{of}}, nil
	case *firestore.Slice:
		return nil, errors.New("a range in brackets")
	case *firestore.MapLit:
		return nil, errors.New("a map")
	case *firestore.Ternary:
		return nil, errors.New("a choice (? and :)")
	case *firestore.PathLit:
		return nil, errors.New("a path")
	}
	return nil, errors.New("a part of it")
}

func literal(v any, negative bool) (*node, error) {
	sign := ""
	if negative {
		sign = "-"
	}
	switch v := v.(type) {
	case int64:
		return &node{Op: "int", Text: sign + fmt.Sprint(v)}, nil
	case float64:
		return &node{Op: "double", Text: sign + strconv.FormatFloat(v, 'g', -1, 64)}, nil
	}
	if negative {
		return nil, errors.New("- before something that isn't a number")
	}
	switch v := v.(type) {
	case nil:
		return &node{Op: "null"}, nil
	case bool:
		return &node{Op: fmt.Sprint(v)}, nil
	case string:
		return &node{Op: "text", Text: v}, nil
	}
	return nil, fmt.Errorf("the value %v", v)
}

func (c *compiler) call(x *firestore.Call, in env) (*node, error) {
	if m, ok := x.Fn.(*firestore.Member); ok && in.isGlobal(m.X, "firestore") && (m.Name == opGet || m.Name == opExists) {
		return c.document(m.Name, x.Args, in)
	}
	if m, ok := x.Fn.(*firestore.Member); ok {
		if in.isGlobal(m.X, "timestamp") && m.Name == "date" && len(x.Args) == 3 {
			args, err := c.all(x.Args, in)
			return &node{Op: "date", X: args}, err
		}
		return c.method(m, x.Args, in)
	}
	id, ok := x.Fn.(*firestore.Ident)
	if !ok {
		return nil, errors.New("a call of something that isn't a function")
	}
	f, at, err := in.scope.function(id.Name)
	if err != nil {
		return nil, err
	}
	if len(x.Args) != len(f.Params) {
		return nil, fmt.Errorf("the call of %s() with a number of arguments that isn't %d", id.Name, len(f.Params))
	}
	args, err := c.all(x.Args, in)
	if err != nil {
		return nil, err
	}
	n, err := c.function(f, at)
	return &node{Op: "call", N: n, X: args}, err
}

func (c *compiler) method(m *firestore.Member, args []firestore.Expr, in env) (*node, error) {
	recv, err := c.expr(m.X, in)
	if err != nil {
		return nil, err
	}
	switch m.Name {
	case "matches", "split":
		if len(args) != 1 {
			return nil, fmt.Errorf("%s() with a number of arguments that isn't 1", m.Name)
		}
		pat, ok := c.constant(args[0], in).(string)
		if !ok {
			return nil, fmt.Errorf("%s() needs a literal regular expression", m.Name)
		}
		if m.Name == "matches" {
			if _, err := compileWhole(pat); err != nil {
				return nil, fmt.Errorf("the pattern of matches() can't be read")
			}
		} else if _, err := splitter(pat); err != nil {
			return nil, fmt.Errorf("the pattern of split() can't be read")
		}
		return &node{Op: m.Name, X: []*node{recv, {Op: "text", Text: pat}}}, nil
	case "size", "lower", "upper":
		if len(args) != 0 {
			return nil, fmt.Errorf("%s() with arguments", m.Name)
		}
		return &node{Op: m.Name, X: []*node{recv}}, nil
	}
	if id, ok := m.X.(*firestore.Ident); ok {
		return nil, fmt.Errorf("%s.%s()", id.Name, m.Name)
	}
	return nil, fmt.Errorf(".%s()", m.Name)
}

// constant is the text or number that e always is, such as 'a' + 'b' or 2 - 1, else nil.
func (c *compiler) constant(e firestore.Expr, in env) any {
	n, err := c.expr(e, in)
	if err != nil || !n.constant() {
		return nil
	}
	v, err := new(evaluation).value(n, &frame{})
	if err != nil {
		return nil
	}
	return v
}

func (n *node) constant() bool {
	switch n.Op {
	case "text", "int", "double":
		return true
	case "neg", "+", "-", "*", "%":
		return !slices.ContainsFunc(n.X, func(x *node) bool { return !x.constant() })
	}
	return false
}

// function finds the nearest function of the name, and the scope that it stands in.
func (s *scope) function(name string) (*firestore.Func, *scope, error) {
	for ; s != nil; s = s.out {
		switch fs := s.funcs[name]; len(fs) {
		case 0:
		case 1:
			return fs[0], s, nil
		default:
			return nil, nil, fmt.Errorf("the function %s(), which is there twice,", name)
		}
	}
	return nil, nil, fmt.Errorf("the function %s(), which isn't one of the file's,", name)
}

func (c *compiler) function(f *firestore.Func, at *scope) (int, error) {
	if n, ok := c.at[f]; ok {
		if n < 0 {
			return 0, fmt.Errorf("the function %s() (line %d), which calls itself,", f.Name, f.Line)
		}
		return n, nil
	}
	c.at[f] = -1
	in := env{scope: at, args: f.Params}
	out := function{Args: len(f.Params)}
	var err error
	for _, l := range f.Lets {
		var n *node
		if n, err = c.expr(l.Value, in); err != nil {
			return 0, within(f, err)
		}
		if slices.Contains(in.lets, l.Name) {
			return 0, fmt.Errorf("the function %s() (line %d), which has %s twice,", f.Name, f.Line, l.Name)
		}
		out.Lets = append(out.Lets, n)
		in.lets = append(in.lets, l.Name)
	}
	if out.Return, err = c.expr(f.Return, in); err != nil {
		return 0, within(f, err)
	}
	c.cond.Funcs = append(c.cond.Funcs, out)
	c.at[f] = len(c.cond.Funcs) - 1
	return c.at[f], nil
}

// within says which function has what isn't translated. The innermost one is enough.
func within(f *firestore.Func, err error) error {
	if in := (*inFunction)(nil); errors.As(err, &in) {
		return err
	}
	return &inFunction{fmt.Sprintf("%s in the function %s() (line %d)", err, f.Name, f.Line)}
}

type inFunction struct{ why string }

func (e *inFunction) Error() string { return e.why }
