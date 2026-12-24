package weakspots

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path"
	"slices"
	"strings"

	"github.com/ns-consult/flyerbase/internal/problems/weakspots/probe"
)

// insert is text to add to a file, at an offset.
type insert struct {
	at   int
	text string
}

// source is a Go file of the checkout, as parsed.
type source struct {
	name string // in the checkout
	src  []byte
	set  *token.FileSet
	file *ast.File
}

func parse(name string, src []byte) (*source, error) {
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, name, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	return &source{name: name, src: src, set: set, file: file}, nil
}

func (s *source) offset(p token.Pos) int { return s.set.PositionFor(p, false).Offset }

func (s *source) line(p token.Pos) int { return s.set.PositionFor(p, false).Line }

func (s *source) text(n ast.Node) string {
	return string(s.src[s.offset(n.Pos()):s.offset(n.End())])
}

// probed imports the probe under a name the file doesn't have, and adds
// the texts that call it, if there are any. Every line keeps its number.
func (s *source) probed(module string, add []insert) []byte {
	if len(add) == 0 {
		return nil
	}
	add = append(add, insert{s.offset(s.file.Name.End()), fmt.Sprintf("; import %s %q", probeName, module+"/"+probePackage)})
	slices.SortStableFunc(add, func(a, b insert) int { return a.at - b.at })
	var out []byte
	from := 0
	for _, i := range add {
		out = append(append(out, s.src[from:i.at]...), i.text...)
		from = i.at
	}
	return append(out, s.src[from:]...)
}

// probeName is what changed files call the probe.
const probeName = "flyerbaseweakspots"

// function is a function's name with its receiver's type, as in board.pause.
func function(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	t := fn.Recv.List[0].Type
	for {
		switch x := t.(type) {
		case *ast.StarExpr:
			t = x.X
		case *ast.ParenExpr:
			t = x.X
		case *ast.IndexExpr:
			t = x.X
		case *ast.IndexListExpr:
			t = x.X
		case *ast.Ident:
			return x.Name + "." + fn.Name.Name
		default:
			return fn.Name.Name
		}
	}
}

// watcher adds a note of what the variables hold to the functions that a fix
// changes: of the parameters where a function starts, and of the locals
// before each statement that the fix changes.
type watcher struct {
	*source
	changed map[int]bool // lines
	fn      string
	add     []insert
}

// watched is the file with those notes in it.
func (s *source) watched(module string, changed map[int]bool) []byte {
	w := &watcher{source: s, changed: changed}
	for _, d := range s.file.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Body != nil {
			w.fn = function(fn)
			w.function(fn.Body, fields(fn.Recv, fn.Type.Params))
		}
	}
	return s.probed(module, w.add)
}

// fields are the names in lists of parameters.
func fields(lists ...*ast.FieldList) []string {
	var out []string
	for _, l := range lists {
		if l == nil {
			continue
		}
		for _, f := range l.List {
			for _, n := range f.Names {
				if n.Name != "_" {
					out = append(out, n.Name)
				}
			}
		}
	}
	return out
}

func (w *watcher) touches(from, to token.Pos) bool {
	return touches(w.changed, w.line(from), w.line(to))
}

// see notes what the variables hold when the code gets to a place. An ok is
// about something else, which is noted too.
func (w *watcher) see(at token.Pos, names []string) {
	var b strings.Builder
	for _, n := range names {
		if n != "ok" {
			fmt.Fprintf(&b, " %s.See(%q, &%s);", probeName, w.name+"\t"+w.fn+"\t"+n, n)
		}
	}
	if b.Len() > 0 {
		w.add = append(w.add, insert{w.offset(at), b.String() + " "})
	}
}

// function goes through a function's body, if the fix changes anything in
// it. One that is written out in another looks at its own variables only: the
// other's may change while it runs.
func (w *watcher) function(body *ast.BlockStmt, params []string) {
	if !w.touches(body.Pos(), body.End()) {
		return
	}
	w.see(body.Lbrace+1, params)
	w.block(body.List, nil)
}

// block goes through a list of statements, in a scope with these locals.
func (w *watcher) block(list []ast.Stmt, scope []string) {
	for _, s := range list {
		if w.touches(s.Pos(), headOf(s)) {
			w.see(s.Pos(), scope)
		}
		scope = w.statement(s, scope)
	}
}

// headOf is where the statement's own code ends, and the statements in it
// begin.
func headOf(s ast.Stmt) token.Pos {
	switch x := s.(type) {
	case *ast.BlockStmt:
		return x.Lbrace
	case *ast.IfStmt:
		return x.Body.Lbrace
	case *ast.ForStmt:
		return x.Body.Lbrace
	case *ast.RangeStmt:
		return x.Body.Lbrace
	case *ast.SwitchStmt:
		return x.Body.Lbrace
	case *ast.TypeSwitchStmt:
		return x.Body.Lbrace
	case *ast.SelectStmt:
		return x.Body.Lbrace
	case *ast.LabeledStmt:
		return headOf(x.Stmt)
	}
	return s.End()
}

// statement goes through what is in a statement, and returns the scope
// after it.
func (w *watcher) statement(s ast.Stmt, scope []string) []string {
	in := scope
	with := func(init ast.Stmt) {
		if init != nil {
			in = more(in, declared(init)...)
		}
	}
	switch x := s.(type) {
	case *ast.BlockStmt:
		w.block(x.List, scope)
	case *ast.LabeledStmt:
		return w.statement(x.Stmt, scope)
	case *ast.IfStmt:
		w.literals(x.Init, x.Cond)
		with(x.Init)
		w.block(x.Body.List, in)
		if x.Else != nil {
			w.statement(x.Else, in)
		}
	case *ast.ForStmt:
		w.literals(x.Init, x.Cond, x.Post)
		with(x.Init)
		w.block(x.Body.List, in)
	case *ast.RangeStmt:
		w.literals(x.X)
		if x.Tok == token.DEFINE {
			in = more(in, names(x.Key, x.Value)...)
		}
		w.block(x.Body.List, in)
	case *ast.SwitchStmt:
		w.literals(x.Init, x.Tag)
		with(x.Init)
		w.clauses(x.Body.List, in)
	case *ast.TypeSwitchStmt:
		// What x := v.(type) declares can be unused in a clause, and has
		// another type in each.
		w.literals(x.Init, x.Assign)
		with(x.Init)
		w.clauses(x.Body.List, in)
	case *ast.SelectStmt:
		w.clauses(x.Body.List, in)
	default:
		w.literals(s)
		return more(scope, declared(s)...)
	}
	return scope
}

func (w *watcher) clauses(list []ast.Stmt, scope []string) {
	for _, c := range list {
		switch x := c.(type) {
		case *ast.CaseClause:
			w.block(x.Body, scope)
		case *ast.CommClause:
			in := scope
			if x.Comm != nil {
				in = more(scope, declared(x.Comm)...)
			}
			w.block(x.Body, in)
		}
	}
}

// literals goes through the functions that are written out in some code.
func (w *watcher) literals(in ...ast.Node) {
	for _, n := range in {
		if n == nil {
			continue
		}
		ast.Inspect(n, func(n ast.Node) bool {
			f, ok := n.(*ast.FuncLit)
			if ok {
				w.function(f.Body, fields(f.Type.Params))
			}
			return !ok
		})
	}
}

// declared are the variables that a statement declares.
func declared(s ast.Stmt) []string {
	switch x := s.(type) {
	case *ast.AssignStmt:
		if x.Tok == token.DEFINE {
			return names(x.Lhs...)
		}
	case *ast.DeclStmt:
		var out []string
		if d, ok := x.Decl.(*ast.GenDecl); ok && d.Tok == token.VAR {
			for _, sp := range d.Specs {
				if v, ok := sp.(*ast.ValueSpec); ok {
					for _, n := range v.Names {
						out = append(out, names(n)...)
					}
				}
			}
		}
		return out
	}
	return nil
}

func names(es ...ast.Expr) []string {
	var out []string
	for _, e := range es {
		if id, ok := e.(*ast.Ident); ok && id.Name != "_" {
			out = append(out, id.Name)
		}
	}
	return out
}

func more(scope []string, add ...string) []string {
	out := slices.Clone(scope)
	for _, n := range add {
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out
}

// same runs the agreed tests, and then every other one, with notes of what
// the code that the fix changes is called with, and says what the agreed
// tests never vary.
func (w *workspace) same(ctx context.Context) ([]Same, error) {
	files := map[string][]byte{}
	for name, lines := range w.changed {
		s, err := w.source(name)
		if err != nil {
			return nil, err
		}
		if src := s.watched(w.module, lines); src != nil {
			files[name] = src
		}
	}
	overlay, err := w.withProbe("watched", files)
	if err != nil {
		return nil, err
	}
	pkgs, pattern := agreed(w.spec)
	var mine []map[string]*probe.Shape
	for i := range watchedRuns {
		dir, out, err := w.noted(ctx, fmt.Sprintf("agreed%d", i), overlay, append([]string{"-run", pattern}, pkgs...)...)
		if err != nil {
			return nil, fmt.Errorf("the agreed tests pass, but not with a note of what they call the code with: %w\n%s", err, last(out))
		}
		seen, err := shapes(dir)
		if err != nil {
			return nil, err
		}
		mine = append(mine, seen)
	}
	// The other tests only show what else can come there. One that fails, as
	// without a database, is no matter.
	dir, _, _ := w.noted(ctx, "others", overlay, append([]string{"-skip", pattern}, everywhere(w.spec)...)...)
	others, err := shapes(dir)
	if err != nil {
		return nil, err
	}
	return compare(mine, others), ctx.Err()
}

// watchedRuns is how often the agreed tests run to see what they make up
// for each run.
const watchedRuns = 3

// shapes reads what a run saw, from all of its processes.
func shapes(dir string) (map[string]*probe.Shape, error) {
	out := map[string]*probe.Shape{}
	err := eachLine(dir, probe.SeenFiles, func(line string) {
		var s probe.Shape
		if json.Unmarshal([]byte(line), &s) != nil {
			return // a process that ended in the middle of writing it
		}
		key := s.Of + " " + s.Where
		if out[key] == nil {
			out[key] = &s
		} else {
			out[key].Add(&s)
		}
	})
	return out, err
}

// place splits where a shape was seen into the file, the function and the
// variable.
func place(where string) (file, fn, what string) {
	parts := strings.SplitN(where, "\t", 3)
	if len(parts) < 3 {
		return "", "", where
	}
	return path.Clean(parts[0]), parts[1], parts[2]
}
