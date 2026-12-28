package problems

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// Kinds of place in a hand-in that a reviewer reads first, in that order.
const (
	// PlaceFixedValue is new code that compares with a fixed value. A fix
	// that only suits the cases its tests have often stands on one.
	PlaceFixedValue = "fixed-value"
	// PlaceRarelyNeeded is new code that does what few fixes need, such as
	// starting a program or ending the process.
	PlaceRarelyNeeded = "rarely-needed"
	// PlaceNotRun is new code that no test runs, so nothing vouches for it.
	PlaceNotRun = "not-run"
)

// Place is new code in a hand-in that a reviewer reads first, since the
// tests can't say whether it is right. It is no fault by itself, and fails no
// gate.
type Place struct {
	Kind string `json:"kind"`
	Path string `json:"path"`
	// Line is where it is in the hand-in's version of the file, and EndLine
	// where it ends when it is longer than a line.
	Line    int `json:"line"`
	EndLine int `json:"endLine,omitempty"`
	// Why says what is there, and Code is its first line.
	Why  string `json:"why"`
	Code string `json:"code,omitempty"`
}

const (
	// maxPlaces is how many places a verdict lists.
	maxPlaces = 100
	// maxPlaceGap is how many lines may lie between two finds of one place.
	maxPlaceGap = 3
	// maxPlaceValues is how many values or reasons a place names.
	maxPlaceValues = 5
	// maxPlaceCode is how much of its line a place shows, in characters, and
	// maxPlaceValue how much of a value it compares with.
	maxPlaceCode, maxPlaceValue = 160, 40
)

// readFirst finds the places in a hand-in that a reviewer reads first. work
// is the base's checkout with the hand-in applied and staged; none of the
// hand-in's code has run. The lines have the numbers that the hand-in's own
// patch gives them, which is where its pull request shows them: in work they
// can be others, once the base has moved on.
func (c Checker) readFirst(ctx context.Context, work string, changes []Change, patch []byte, locked [][]byte) ([]Place, error) {
	inTests, handed := map[string]bool{}, handedLines(patch)
	for _, src := range locked {
		stringsIn(src, inTests)
	}
	var out []Place
	for _, ch := range changes {
		if ch.Status == "D" {
			continue
		}
		if why := otherFile(ch.Path); why != "" {
			out = append(out, Place{Kind: PlaceRarelyNeeded, Path: ch.Path, Line: 1, Why: why})
		}
		if !isCode(ch.Path) {
			continue
		}
		src, err := os.ReadFile(filepath.Join(work, filepath.FromSlash(ch.Path)))
		if err != nil {
			return nil, err
		}
		numbers, err := c.newLines(ctx, work, ch.Path, handed[ch.Path])
		if err != nil {
			return nil, err
		}
		out = append(out, placesIn(ch.Path, src, numbers, inTests)...)
	}
	if c.node {
		more, err := c.nodePlaces(ctx, work, changes, handed, locked)
		if err != nil {
			return nil, err
		}
		out = append(out, more...)
	}
	return inOrder(out), nil
}

// inOrder puts places in the order that a reviewer reads them in, and leaves
// out those beyond what a verdict lists.
func inOrder(places []Place) []Place {
	kinds := []string{PlaceFixedValue, PlaceRarelyNeeded, PlaceNotRun}
	slices.SortStableFunc(places, func(a, b Place) int {
		return cmp.Or(cmp.Compare(slices.Index(kinds, a.Kind), slices.Index(kinds, b.Kind)), strings.Compare(a.Path, b.Path), cmp.Compare(a.Line, b.Line))
	})
	return places[:min(len(places), maxPlaces)]
}

// handedLines are the lines that a hand-in's own patch adds, by file.
func handedLines(patch []byte) map[string][]addedLine {
	out := map[string][]addedLine{}
	for _, f := range addedLines(patch) {
		out[f.path] = append(out[f.path], f.lines...)
	}
	return out
}

// newLines are the lines that a hand-in adds to a file of work: the number
// that the hand-in's patch gives each, by the one it has in work. handed are
// the patch's lines for the file.
func (c Checker) newLines(ctx context.Context, work, file string, handed []addedLine) (map[int]int, error) {
	// As text, whatever the hand-in's .gitattributes say.
	diff, err := c.git(ctx, work, nil, "diff", "--cached", "--unified=0", "--text", "--no-ext-diff", "--no-textconv",
		"--no-color", "--no-renames", "HEAD", "--", ":(literal)"+file)
	if err != nil {
		return nil, err
	}
	var here []addedLine
	for _, f := range addedLines(diff) {
		here = append(here, f.lines...)
	}
	if !slices.EqualFunc(here, handed, func(a, b addedLine) bool { return a.text == b.text }) {
		handed = here
	}
	numbers := make(map[int]int, len(here))
	for i, l := range here {
		numbers[l.n] = handed[i].n
	}
	return numbers, nil
}

// otherFile says why a reviewer reads a file that isn't Go first, or "".
func otherFile(p string) string {
	if path.Base(p) == ".gitattributes" {
		return "can fold files away where a pull request shows its changes"
	}
	switch path.Ext(p) {
	case ".s", ".S", ".c", ".cc", ".cpp", ".cxx", ".m", ".mm", ".h", ".hh", ".hpp", ".hxx", ".f", ".F", ".for", ".f90", ".syso", ".swig", ".swigcxx":
		return "is built into its package, though it isn't Go"
	}
	return ""
}

// patchedFile is a file that a patch changes, with the lines it adds.
type patchedFile struct {
	path  string
	lines []addedLine
}

// addedLine is a line that a patch adds, and its number in the new file.
type addedLine struct {
	n    int
	text string
}

var hunkHeader = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,(\d+))? @@`)

// addedLines reads the lines that a patch adds.
func addedLines(patch []byte) []patchedFile {
	var out []patchedFile
	n, left := 0, 0 // the next line's number, and how many lines the hunk still has in the new file
	for l := range bytes.Lines(patch) {
		line := strings.TrimRight(string(l), "\r\n")
		if left > 0 {
			switch {
			case strings.HasPrefix(line, "-"):
			case strings.HasPrefix(line, `\`): // no line break at the end of the file
			default:
				if f := len(out) - 1; f >= 0 && strings.HasPrefix(line, "+") {
					out[f].lines = append(out[f].lines, addedLine{n: n, text: line[1:]})
				}
				n, left = n+1, left-1
			}
			continue
		}
		if name, ok := strings.CutPrefix(line, "+++ "); ok {
			name, _, _ = strings.Cut(name, "\t")
			_, name, _ = strings.Cut(name, "/")
			out = append(out, patchedFile{path: name})
		} else if m := hunkHeader.FindStringSubmatch(line); m != nil {
			n, _ = strconv.Atoi(m[1])
			left = 1 // as the header says by leaving it out
			if m[2] != "" {
				left, _ = strconv.Atoi(m[2])
			}
		}
	}
	return out
}

// stringsIn adds the strings that a Go file spells out to set, but for the
// packages it imports.
func stringsIn(src []byte, set map[string]bool) {
	file, err := parser.ParseFile(token.NewFileSet(), "", src, parser.SkipObjectResolution)
	if err != nil {
		return
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.ImportSpec:
			return false
		case *ast.BasicLit:
			if s, err := strconv.Unquote(x.Value); err == nil && x.Kind == token.STRING {
				set[s] = true
			}
		}
		return true
	})
}

// placesIn finds the places in a Go file. numbers holds the number of each
// new line, by the one it has in src. A file that doesn't parse has none: its
// package doesn't build, so the hand-in fails.
func placesIn(name string, src []byte, numbers map[int]int, inTests map[string]bool) []Place {
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, name, src, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return nil
	}
	s := &placeFinder{
		// Without what a //line comment says about it.
		line:    func(p token.Pos) int { return set.PositionFor(p, false).Line },
		numbers: numbers, inTests: inTests, consts: map[string]ast.Expr{}, imports: importNames(file),
	}
	s.constants(file)
	s.comments(file)
	ast.Inspect(file, s.visit)
	return s.places(name, strings.Split(string(src), "\n"))
}

// placeFinder collects what it finds on the new lines of one file.
type placeFinder struct {
	line    func(token.Pos) int
	numbers map[int]int
	inTests map[string]bool
	// consts are the constants that new lines declare, and imports the
	// import paths by the name they have in the file.
	consts  map[string]ast.Expr
	imports map[string]string
	found   []find
}

// find is one thing found on a line of the file.
type find struct {
	kind, what string
	line       int
}

func (s *placeFinder) add(kind string, at token.Pos, what string) {
	if l := s.line(at); s.numbers[l] > 0 {
		s.found = append(s.found, find{kind: kind, what: what, line: l})
	}
}

// places joins what was found on neighboring lines.
func (s *placeFinder) places(name string, lines []string) []Place {
	slices.SortStableFunc(s.found, func(a, b find) int {
		return cmp.Or(strings.Compare(a.kind, b.kind), cmp.Compare(a.line, b.line))
	})
	var out []Place
	for from := 0; from < len(s.found); {
		first, to := s.found[from], from+1
		for to < len(s.found) && s.found[to].kind == first.kind && s.found[to].line <= s.found[to-1].line+maxPlaceGap+1 {
			to++
		}
		var what []string
		for _, f := range s.found[from:to] {
			if !slices.Contains(what, f.what) {
				what = append(what, f.what)
			}
		}
		p := Place{Kind: first.kind, Path: name, Line: s.numbers[first.line], Why: listAll(what, maxPlaceValues),
			Code: shown(lines[first.line-1])}
		if first.kind == PlaceFixedValue {
			p.Why = "compares with " + p.Why
		}
		if end := s.numbers[s.found[to-1].line]; end > p.Line {
			p.EndLine = end
		}
		out = append(out, p)
		from = to
	}
	return out
}

// constants notes the constants that new lines declare with a fixed value,
// so that a comparison with one counts as one with its value.
func (s *placeFinder) constants(file *ast.File) {
	ast.Inspect(file, func(n ast.Node) bool {
		d, ok := n.(*ast.GenDecl)
		if !ok || d.Tok != token.CONST {
			return true
		}
		for _, spec := range d.Specs {
			v := spec.(*ast.ValueSpec)
			for i, name := range v.Names {
				if i < len(v.Values) && s.numbers[s.line(name.Pos())] > 0 {
					s.consts[name.Name] = v.Values[i]
				}
			}
		}
		return true
	})
}

// comments finds the comments that do something.
func (s *placeFinder) comments(file *ast.File) {
	for _, g := range file.Comments {
		for _, c := range g.List {
			for _, r := range []struct{ prefix, why string }{
				{"//go:linkname ", "reaches into another package (go:linkname)"},
				{"//go:build ", "is built only for some systems (go:build)"},
				{"//line ", "gives its lines other numbers (//line)"},
				{"/*line ", "gives its lines other numbers (/*line*/)"},
				{"//nolint", "turns a linter off (nolint)"},
				{"// Code generated ", "says it is generated, so a pull request folds it away"},
			} {
				if strings.HasPrefix(c.Text, r.prefix) {
					s.add(PlaceRarelyNeeded, c.Pos(), r.why)
				}
			}
		}
	}
}

// visit finds comparisons with fixed values, and uses of what few fixes need.
func (s *placeFinder) visit(n ast.Node) bool {
	switch x := n.(type) {
	case *ast.BinaryExpr:
		switch x.Op {
		case token.EQL, token.NEQ, token.LSS, token.LEQ, token.GTR, token.GEQ:
			s.compared(x.X)
			s.compared(x.Y)
		}
	case *ast.CaseClause:
		for _, e := range x.List {
			s.compared(e)
		}
	case *ast.CallExpr:
		s.call(x)
	case *ast.SelectorExpr:
		if pkg, ok := x.X.(*ast.Ident); ok {
			if why := rarelyNeeded(s.imports[pkg.Name], x.Sel.Name); why != "" {
				s.add(PlaceRarelyNeeded, x.Pos(), fmt.Sprintf("%s (%s.%s)", why, pkg.Name, x.Sel.Name))
			}
		}
	case *ast.ImportSpec:
		p, _ := strconv.Unquote(x.Path.Value)
		// Its uses say what it is for, unless it has none that name it.
		if p == "C" || (x.Name != nil && (x.Name.Name == "_" || x.Name.Name == ".")) {
			if why := rarelyNeeded(p, ""); why != "" {
				s.add(PlaceRarelyNeeded, x.Pos(), fmt.Sprintf("%s (%s)", why, p))
			}
		}
	case *ast.FuncDecl:
		if x.Recv == nil && x.Name.Name == "init" {
			s.add(PlaceRarelyNeeded, x.Name.Pos(), "runs before anything calls it (func init)")
		}
	}
	return true
}

// call finds a call that compares with a fixed value, such as
// strings.HasPrefix(name, "test-"), and a recover.
func (s *placeFinder) call(x *ast.CallExpr) {
	switch fun := x.Fun.(type) {
	case *ast.Ident:
		if fun.Name == "recover" {
			s.add(PlaceRarelyNeeded, x.Pos(), "goes on after a panic (recover)")
		}
	case *ast.SelectorExpr:
		pkg, ok := fun.X.(*ast.Ident)
		if !ok || !comparing[s.imports[pkg.Name]+"."+fun.Sel.Name] {
			return
		}
		for _, a := range x.Args {
			if list, ok := a.(*ast.CompositeLit); ok {
				for _, e := range list.Elts {
					s.compared(e)
				}
				continue
			}
			s.compared(a)
		}
	}
}

// comparing are the standard library's functions that compare a value with
// another.
var comparing = func() map[string]bool {
	out := map[string]bool{
		"regexp.MustCompile": true, "regexp.Compile": true, "regexp.MatchString": true, "regexp.Match": true,
		"path.Match": true, "path/filepath.Match": true, "slices.Contains": true, "slices.Index": true, "bytes.Equal": true,
		"reflect.DeepEqual": true, "slices.Equal": true,
	}
	for _, f := range []string{"HasPrefix", "HasSuffix", "CutPrefix", "CutSuffix", "Contains", "EqualFold", "Index", "Count", "Compare"} {
		out["strings."+f], out["bytes."+f] = true, true
	}
	return out
}()

// compared notes a value that new code compares with, if it is a fixed one
// that says something.
func (s *placeFinder) compared(e ast.Expr) {
	text, ok := s.fixed(e)
	if !ok || !telling(text) {
		return
	}
	mark := ""
	if v, err := strconv.Unquote(text); err == nil && !strings.HasPrefix(text, "'") && s.inTests[v] {
		mark = " (in the tests too)"
	}
	text = cut(printable(text), maxPlaceValue) + mark
	if name, ok := e.(*ast.Ident); ok {
		text = name.Name + ", which is " + text
	}
	s.add(PlaceFixedValue, e.Pos(), text)
}

// fixed is the text of an expression that spells out a value: a literal, a
// constant that the hand-in declares as one, or arithmetic with both.
func (s *placeFinder) fixed(e ast.Expr) (string, bool) {
	switch x := e.(type) {
	case *ast.BasicLit:
		return x.Value, true
	case *ast.ParenExpr:
		return s.fixed(x.X)
	case *ast.UnaryExpr:
		v, ok := s.fixed(x.X)
		return x.Op.String() + v, ok
	case *ast.BinaryExpr:
		a, okA := s.fixed(x.X)
		b, okB := s.fixed(x.Y)
		return a + x.Op.String() + b, okA && okB
	case *ast.SelectorExpr:
		// time.Minute and its like, in 5*time.Minute.
		if pkg, ok := x.X.(*ast.Ident); ok && s.imports[pkg.Name] == "time" && ast.IsExported(x.Sel.Name) {
			return pkg.Name + "." + x.Sel.Name, true
		}
	case *ast.CallExpr:
		// A conversion, such as []byte("x").
		if _, ok := x.Fun.(*ast.ArrayType); ok && len(x.Args) == 1 {
			return s.fixed(x.Args[0])
		}
	case *ast.Ident:
		if v, ok := s.consts[x.Name]; ok {
			delete(s.consts, x.Name) // a constant that is declared by itself ends here
			text, ok := s.fixed(v)
			s.consts[x.Name] = v
			return text, ok
		}
	}
	return "", false
}

// telling reports whether a comparison with this value may be a special
// case. Whether something is there at all isn't one, so 0, -1 and an empty
// string don't count, and neither does punctuation, which most parsing
// compares with.
func telling(text string) bool {
	if s, err := strconv.Unquote(text); err == nil {
		return strings.ContainsFunc(s, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) })
	}
	return text != "0" && text != "-1"
}

// importNames are the import paths of a file by the name they have in it.
func importNames(file *ast.File) map[string]string {
	out := map[string]string{}
	for _, im := range file.Imports {
		p, err := strconv.Unquote(im.Path.Value)
		if err != nil {
			continue
		}
		name := path.Base(p)
		if im.Name != nil {
			name = im.Name.Name
		}
		out[name] = p
	}
	return out
}

// rarelyNeeded says what few fixes need from a package: name, or anything of
// it. An empty name asks about the package itself.
func rarelyNeeded(pkg, name string) string {
	of := unusual[pkg]
	return firstOf(of["*"], of[name])
}

// unusual are the parts of the standard library that few fixes need, by
// package and name, with * for all of it. Whatever tells the checker from
// real use, or goes around it, needs one of them.
var unusual = func() map[string]map[string]string {
	const (
		ends, environment, caller = "ends the process", "reads the environment", "finds out who called it"
		starts, system, reads     = "starts another program", "calls the system directly", "reads files"
		changes, commandLine      = "changes files", "reads the command line"
	)
	out := map[string]map[string]string{
		"os/exec":       {"*": starts},
		"plugin":        {"*": "loads code while it runs"},
		"syscall":       {"*": system},
		"unsafe":        {"*": "goes around Go's types"},
		"C":             {"*": "calls C"},
		"testing":       {"*": "uses the testing package outside a test"},
		"flag":          {"Lookup": commandLine, "Set": "changes the command line's flags", "CommandLine": commandLine, "Visit": commandLine, "VisitAll": commandLine},
		"log":           {"Fatal": ends, "Fatalf": ends, "Fatalln": ends},
		"runtime":       {"Goexit": "ends its goroutine", "Caller": caller, "Callers": caller, "CallersFrames": caller, "FuncForPC": caller, "Stack": caller},
		"runtime/debug": {"Stack": caller, "PrintStack": caller, "ReadBuildInfo": "finds out how it was built"},
		"time":          {"Sleep": "waits a fixed time"},
		"os": {
			"Args": commandLine, "Exit": ends, "StartProcess": starts, "FindProcess": "reaches another process",
			"Executable": "finds its own program", "Stdout": "writes to the process's own output", "Stderr": "writes to the process's own output",
			"Setenv": "changes the environment", "Unsetenv": "changes the environment", "Clearenv": "changes the environment",
		},
	}
	for why, names := range map[string][]string{
		environment: {"Getenv", "LookupEnv", "Environ", "ExpandEnv"},
		reads:       {"Open", "ReadFile", "ReadDir", "DirFS", "OpenRoot", "OpenInRoot"},
		changes: {"Create", "OpenFile", "WriteFile", "CreateTemp", "Mkdir", "MkdirAll", "MkdirTemp", "Remove", "RemoveAll", "Rename",
			"Truncate", "Chmod", "Chown", "Lchown", "Chtimes", "Link", "Symlink", "CopyFS"},
	} {
		for _, n := range names {
			out["os"][n] = why
		}
	}
	return out
}()

// listAll joins items as a sentence does, and names at most n of them.
func listAll(items []string, n int) string {
	if len(items) > n {
		return fmt.Sprintf("%s and %d more", strings.Join(items[:n], ", "), len(items)-n)
	}
	if last := len(items) - 1; last > 0 {
		return strings.Join(items[:last], ", ") + " and " + items[last]
	}
	return strings.Join(items, "")
}

// shown is a line of code as a place shows it.
func shown(line string) string { return cut(printable(strings.TrimSpace(line)), maxPlaceCode) }

// cut is s in at most n characters.
func cut(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// printable replaces what a terminal could take for something else than
// text. The hand-in wrote it.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\t':
			return ' '
		case !unicode.IsPrint(r):
			return unicode.ReplacementChar
		}
		return r
	}, s)
}
