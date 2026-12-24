package weakspots

import (
	"context"
	"fmt"
	"go/ast"
	"go/token"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// slip is one small mistake that the code can be made to have.
type slip struct {
	Mistake
	n     int
	whole bool // the function does nothing at all
}

// edit is text that switches a slip on, or the end of it.
type edit struct {
	insert
	n    int
	ends bool
}

// maker puts small mistakes into a file, each behind a switch of its own.
type maker struct {
	*source
	changed map[int]bool
	next    *int         // the number of the last one made
	left    map[int]bool // the ones to leave out
	fn      string
	calls   int
	slips   []*slip
	edits   []edit
}

// add makes a mistake, unless it is to be left out.
func (m *maker) add(at token.Pos, whole bool, what string, edits func(off string) []edit) {
	*m.next++
	n := *m.next
	if m.left[n] {
		return
	}
	line := m.line(at)
	m.slips = append(m.slips, &slip{n: n, whole: whole, Mistake: Mistake{
		Path: m.name, Line: line, Func: m.fn, What: what, Calls: m.calls, Changed: m.changed[line],
	}})
	for _, e := range edits(fmt.Sprintf("%s.Off(%d)", probeName, n)) {
		if e.text != "" {
			e.n = n
			m.edits = append(m.edits, e)
		}
	}
}

func (m *maker) before(p token.Pos, text string) edit {
	return edit{insert: insert{m.offset(p), text}}
}

func (m *maker) after(p token.Pos, text string) edit {
	return edit{insert: insert{m.offset(p), text}, ends: true}
}

// function makes the mistakes of a function that is some calls away from
// the fix.
func (m *maker) function(fn *ast.FuncDecl, calls int) {
	m.fn, m.calls = function(fn), calls
	what, results := "do nothing", []string{}
	if r := fn.Type.Results; r != nil {
		what = "answer nothing"
		for _, f := range r.List {
			for range max(1, len(f.Names)) {
				results = append(results, "*new("+m.text(f.Type)+")")
			}
		}
	}
	m.add(fn.Pos(), true, what, func(off string) []edit {
		return []edit{m.before(fn.Body.Lbrace+1, " if "+off+" { return "+strings.Join(results, ", ")+" }; ")}
	})
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.BlockStmt:
			m.statements(x.List)
		case *ast.CaseClause:
			m.statements(x.Body)
		case *ast.CommClause:
			m.statements(x.Body)
		case *ast.CompositeLit:
			m.fields(x)
		case *ast.IfStmt:
			if m.byTheFix(x) && !checksError(x.Cond) {
				m.condition(x.Cond)
			}
		case *ast.BinaryExpr:
			if m.byTheFix(x) {
				m.operands(x)
			}
		}
		return true
	})
}

// byTheFix reports whether the fix changes something in this code, or a few
// lines from it.
func (m *maker) byTheFix(n ast.Node) bool {
	const few = 5
	return touches(m.changed, m.line(n.Pos())-few, m.line(n.End())+few)
}

// checksError reports whether a condition only asks if something went wrong.
// Few tests make everything go wrong once.
func checksError(c ast.Expr) bool {
	switch x := ast.Unparen(c).(type) {
	case *ast.UnaryExpr:
		return checksError(x.X)
	case *ast.BinaryExpr:
		y, ok := x.Y.(*ast.Ident)
		return ok && y.Name == "nil" && checksError(x.X)
	case *ast.Ident:
		return x.Name == "ok" || strings.HasPrefix(strings.ToLower(x.Name), "err")
	}
	return false
}

// statements makes mistakes that leave a statement out, or all rounds of a
// loop but the first.
func (m *maker) statements(list []ast.Stmt) {
	without := func(s ast.Stmt) {
		m.add(s.Pos(), false, "leave out "+m.short(s), func(off string) []edit {
			return []edit{m.before(s.Pos(), "if !"+off+" { "), m.after(s.End(), " }")}
		})
	}
	for _, s := range list {
		in := s
		for l, ok := in.(*ast.LabeledStmt); ok; l, ok = in.(*ast.LabeledStmt) {
			in = l.Stmt
		}
		switch x := in.(type) {
		case *ast.ExprStmt:
			if c, ok := x.X.(*ast.CallExpr); ok && !waits(c) {
				without(x)
			}
		case *ast.AssignStmt:
			if x.Tok != token.DEFINE && !allBlank(x.Lhs) {
				without(x)
			}
		case *ast.IncDecStmt:
			without(x)
		case *ast.RangeStmt:
			m.firstRound(s, x.Body, "the first round of its loop over "+m.short(x.X))
		case *ast.ForStmt:
			if x.Cond != nil && x.Post != nil {
				m.firstRound(s, x.Body, "the first round of its loop while "+m.short(x.Cond))
			}
		}
	}
}

func allBlank(es []ast.Expr) bool {
	return !slices.ContainsFunc(es, func(e ast.Expr) bool {
		id, ok := e.(*ast.Ident)
		return !ok || id.Name != "_"
	})
}

// waits reports whether a call is one that only keeps goroutines apart, or
// that has to end the function. Without it a test hangs, or nothing changes
// that a test could see each time.
func waits(c *ast.CallExpr) bool {
	name := ""
	switch f := c.Fun.(type) {
	case *ast.Ident:
		name = f.Name
	case *ast.SelectorExpr:
		name = f.Sel.Name
	}
	return slices.Contains([]string{"panic", "close", "Lock", "Unlock", "RLock", "RUnlock", "Done", "Wait"}, name)
}

// firstRound has a loop stop after its first round. s is the loop with its
// labels.
func (m *maker) firstRound(s ast.Stmt, body *ast.BlockStmt, what string) {
	m.add(s.Pos(), false, "stop after "+what, func(off string) []edit {
		round := fmt.Sprintf("%sRound%d", probeName, m.offset(s.Pos()))
		return []edit{
			m.before(s.Pos(), round+" := 0; "),
			m.before(body.Lbrace+1, fmt.Sprintf(" if %[1]s++; %[2]s && %[1]s > 1 { break }; ", round, off)),
		}
	})
}

// fields makes mistakes that leave a field of a literal without a value.
func (m *maker) fields(l *ast.CompositeLit) {
	_, entries := l.Type.(*ast.MapType)
	for _, e := range l.Elts {
		kv, ok := e.(*ast.KeyValueExpr)
		if !ok || nothing(kv.Value) {
			continue
		}
		what := "leave out " + m.short(kv)
		if _, field := kv.Key.(*ast.Ident); !field || entries {
			what = "have nothing in place of " + m.short(kv)
		}
		m.add(kv.Pos(), false, what, func(off string) []edit {
			zero := strings.Replace(strings.TrimSuffix(off, ")"), ".Off(", ".Zero(", 1)
			return []edit{m.before(kv.Value.Pos(), zero+", "), m.after(kv.Value.End(), ")")}
		})
	}
}

// nothing reports whether a value is one that a field has without it, or
// one that can't stand alone.
func nothing(e ast.Expr) bool {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name == "nil" || x.Name == "false"
	case *ast.BasicLit:
		return x.Value == `""` || x.Value == "0"
	case *ast.CompositeLit:
		return x.Type == nil
	}
	return false
}

// condition makes mistakes about when something is done.
func (m *maker) condition(c ast.Expr) {
	m.add(c.Pos(), false, "act as if "+m.short(c)+" were always so", func(off string) []edit {
		return []edit{m.before(c.Pos(), off+" || ("), m.after(c.End(), ")")}
	})
	m.add(c.Pos(), false, "act as if "+m.short(c)+" were never so", func(off string) []edit {
		return []edit{m.before(c.Pos(), "!"+off+" && ("), m.after(c.End(), ")")}
	})
}

// operands makes mistakes that leave out one part of an "and" or an "or".
func (m *maker) operands(b *ast.BinaryExpr) {
	if b.Op != token.LAND && b.Op != token.LOR {
		return
	}
	for _, x := range []ast.Expr{b.X, b.Y} {
		if in, ok := ast.Unparen(x).(*ast.BinaryExpr); ok && in.Op == b.Op {
			continue // its own parts
		}
		m.add(x.Pos(), false, "leave out "+m.short(x)+" in "+m.short(b), func(off string) []edit {
			if b.Op == token.LAND {
				return []edit{m.before(x.Pos(), "("+off+" || ("), m.after(x.End(), "))")}
			}
			return []edit{m.before(x.Pos(), "(!"+off+" && ("), m.after(x.End(), "))")}
		})
	}
}

func (m *maker) short(n ast.Node) string { return oneLine(m.text(n)) }

// oneLine is a piece of code in one line, cut to what a list has room for.
func oneLine(code string) string {
	const most = 60
	s := []rune(strings.Join(strings.Fields(code), " "))
	if len(s) > most {
		return string(s[:most-1]) + "…"
	}
	return string(s)
}

// made is the file with the mistakes in it, and where in it each has its
// text.
func (m *maker) made(module string) ([]byte, []edit) {
	if len(m.edits) == 0 {
		return nil, nil // all of them left out
	}
	// What ends at a place comes before what starts there. What was made
	// first is around what was made later.
	order := map[int]int{}
	for i, e := range m.edits {
		if _, ok := order[e.n]; !ok {
			order[e.n] = i
		}
	}
	slices.SortStableFunc(m.edits, func(a, b edit) int {
		switch {
		case a.at != b.at:
			return a.at - b.at
		case a.ends != b.ends:
			if a.ends {
				return -1
			}
			return 1
		case a.ends:
			return order[b.n] - order[a.n]
		}
		return order[a.n] - order[b.n]
	})
	texts := make([]insert, len(m.edits))
	for i, e := range m.edits {
		texts[i] = e.insert
	}
	src, moved := m.probed(module, texts), slices.Clone(m.edits)
	shift := len(src) - len(m.src)
	for _, e := range m.edits {
		shift -= len(e.text) // what is left is the import, which is above all of it
	}
	for i := range moved {
		moved[i].at += shift
		shift += len(moved[i].text)
	}
	return src, moved
}

// slips puts all small mistakes into the code near the fix, and returns them
// with the overlay that has them. Some can't be built, such as a call where
// a constant has to be. Those are left out.
func (w *workspace) slips(ctx context.Context, code []*source, near map[funcID]int) ([]*slip, string, error) {
	left := map[int]bool{}
	for {
		var all []*slip
		var dirs []string
		next, files, edits := 0, map[string][]byte{}, map[string][]edit{}
		for _, s := range code {
			m := &maker{source: s, changed: w.changed[s.name], next: &next, left: left}
			for _, d := range s.file.Decls {
				fn, ok := d.(*ast.FuncDecl)
				if !ok || fn.Body == nil || len(fn.Body.List) == 0 || s.dangerous(fn) {
					continue
				}
				if calls, ok := near[funcID{s.name, s.line(fn.Pos())}]; ok {
					m.function(fn, calls)
				}
			}
			if src, at := m.made(w.module); src != nil {
				files[s.name], edits[s.name], all = src, at, append(all, m.slips...)
				if d := "./" + path.Dir(s.name); !slices.Contains(dirs, d) {
					dirs = append(dirs, d)
				}
			}
		}
		if len(all) == 0 {
			return nil, "", nil
		}
		overlay, err := w.withProbe("mistakes", files)
		if err != nil {
			return nil, "", err
		}
		out, err := w.goRun(ctx, append([]string{"build", "-o", os.DevNull, "-gcflags=-e", "-overlay", overlay}, dirs...)...)
		if err == nil {
			return all, overlay, nil
		}
		before := len(left)
		w.leaveOut(out, overlay, files, edits, left)
		if ctx.Err() != nil || len(left) == before {
			return nil, "", fmt.Errorf("the code doesn't build with mistakes in it: %w\n%s", err, last(out))
		}
	}
}

var buildError = regexp.MustCompile(`(?m)^(.+\.go):(\d+):(\d+): `)

// leaveOut notes the mistake nearest to each place that doesn't build.
func (w *workspace) leaveOut(out, overlay string, files map[string][]byte, edits map[string][]edit, left map[int]bool) {
	for _, m := range buildError.FindAllStringSubmatch(out, -1) {
		file := m[1]
		if !filepath.IsAbs(file) {
			file = filepath.Join(w.work, file)
		}
		name := w.replaced[overlay][file]
		if name == "" {
			name = w.name(file)
		}
		line, _ := strconv.Atoi(m[2])
		col, _ := strconv.Atoi(m[3])
		at := col - 1
		for l := range strings.Lines(string(files[name])) {
			if line--; line == 0 {
				break
			}
			at += len(l)
		}
		nearest, away := 0, 0
		for _, e := range edits[name] {
			d := max(e.at-at, at-e.at-len(e.text), 0)
			if !left[e.n] && (nearest == 0 || d < away) {
				nearest, away = e.n, d
			}
		}
		if nearest != 0 {
			left[nearest] = true
		}
	}
}

// goRun runs go in the checkout.
func (w *workspace) goRun(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, allowance)
	defer cancel()
	cmd := exec.CommandContext(ctx, w.goCmd(), args...)
	cmd.Dir, cmd.Env = w.work, w.env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// dangerous reports whether a function works on files or processes. With a
// mistake in it, it could work on the wrong ones.
func (s *source) dangerous(fn *ast.FuncDecl) bool {
	uses := map[string]string{} // the package by its name in this file
	for _, i := range s.file.Imports {
		p, _ := strconv.Unquote(i.Path.Value)
		if p != "os" && p != "os/exec" && p != "syscall" && !strings.HasPrefix(p, "golang.org/x/sys/") {
			continue
		}
		name := path.Base(p)
		if i.Name != nil {
			name = i.Name.Name
		}
		uses[name] = p
	}
	harmless := []string{"Getenv", "LookupEnv", "Environ", "Args", "Stdin", "Stdout", "Stderr", "ErrNotExist", "ErrExist", "IsNotExist", "IsExist"}
	found := uses["."] != ""
	ast.Inspect(fn, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			if x, ok := sel.X.(*ast.Ident); ok && uses[x.Name] != "" && (uses[x.Name] != "os" || !slices.Contains(harmless, sel.Sel.Name)) {
				found = true
			}
		}
		return !found
	})
	return found
}
