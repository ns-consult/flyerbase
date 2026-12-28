package problems

import (
	"bytes"
	"context"
	"go/ast"
	"go/doc"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// testFile is one of a package's test files, and what go test runs from it.
type testFile struct {
	path string
	src  []byte
	// clause is where the package clause ends, as an offset in src.
	clause int
	tests  []testFunc
}

// testFunc is a function that go test runs and reports on by name: a test, a
// fuzz target, whose seed inputs run as tests, or an example that says what
// it prints.
type testFunc struct {
	name string
	// body is where the function's body starts, just after its brace.
	body int
	// param is the name of its *testing.T or *testing.F, which can be empty
	// or _, and paramAt where that name is or would be. An example has none.
	param   string
	paramAt int
	// example is an example's output comment, and nil for the others.
	example *outputComment
}

// outputComment is what an example says that it prints.
type outputComment struct {
	text string
	// unordered is set if the lines may come in any order.
	unordered bool
}

// holds says whether an example printed what its comment says, which go test compares
// without the space around either. Said is what go test reported of an example that
// had printed something else first: what it printed after that, and then its comment.
func (c outputComment) holds(said string) bool {
	want := strings.TrimSpace(c.text)
	end := "\nwant:\n" + want + "\n"
	if c.unordered {
		end = "\nwant (unordered):\n" + c.text + "\n"
	}
	said = "\n" + said // it may have printed nothing
	i := strings.LastIndex(said, end)
	if i < 0 {
		return false // it printed more than anyone keeps
	}
	got := strings.TrimSpace(said[:i])
	if c.unordered {
		return slices.Equal(slices.Sorted(strings.SplitSeq(got, "\n")), slices.Sorted(strings.SplitSeq(want, "\n")))
	}
	return got == want
}

// testFiles lists the test files of each tested package, by import path. A
// hand-in can't change them. When go list fails the test run fails too, so it
// returns what it has.
func (c Checker) testFiles(ctx context.Context, work string, env, pkgs []string) map[string][]testFile {
	if c.node {
		return c.nodeTestFiles(ctx, work, pkgs)
	}
	tmpl := "{{.ImportPath}}\t{{.Dir}}\t{{join .TestGoFiles \",\"}}\t{{join .XTestGoFiles \",\"}}"
	cmd := exec.CommandContext(ctx, firstOf(c.Go, "go"), append([]string{"list", "-e", "-f", tmpl}, pkgs...)...)
	cmd.Dir, cmd.Env = work, env
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	_ = cmd.Run()
	out := map[string][]testFile{}
	for _, line := range strings.Split(stdout.String(), "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 4 {
			continue
		}
		for _, list := range f[2:] {
			for _, name := range strings.Split(list, ",") {
				if name == "" {
					continue
				}
				if file, err := readTestFile(filepath.Join(f[1], name)); err == nil {
					out[f[0]] = append(out[f[0]], file)
				}
			}
		}
	}
	return out
}

// declaredTests are the names of what go test runs from each package's test
// files. A test binary that exits before its tests run reports nothing for
// them, and this is how the checker notices.
func declaredTests(files map[string][]testFile) map[string][]string {
	out := map[string][]string{}
	for ip, fs := range files {
		for _, f := range fs {
			for _, t := range f.tests {
				out[ip] = append(out[ip], t.name)
			}
		}
	}
	return out
}

// examples are the examples in each package's test files, by name.
func examples(files map[string][]testFile) map[string]map[string]outputComment {
	out := map[string]map[string]outputComment{}
	for ip, fs := range files {
		out[ip] = map[string]outputComment{}
		for _, f := range fs {
			for _, t := range f.tests {
				if t.example != nil {
					out[ip][t.name] = *t.example
				}
			}
		}
	}
	return out
}

// testsIn lists what go test, or Node's test runner, runs from one file.
func testsIn(name string) []string {
	if nodeTestFile.MatchString(name) {
		src, err := os.ReadFile(name)
		if err != nil {
			return nil
		}
		return nodeTops(src)
	}
	f, err := readTestFile(name)
	if err != nil {
		return nil
	}
	var out []string
	for _, t := range f.tests {
		out = append(out, t.name)
	}
	return out
}

// readTestFile reads a test file. It finds what go test runs from it as go
// test does: TestXxx(*testing.T), FuzzXxx(*testing.F), and ExampleXxx with an
// output comment.
func readTestFile(name string) (testFile, error) {
	src, err := os.ReadFile(name)
	if err != nil {
		return testFile{}, err
	}
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, name, src, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return testFile{}, err
	}
	at := func(p token.Pos) int { return set.File(p).Offset(p) }
	f := testFile{path: name, src: src, clause: at(file.Name.End())}
	bodies := map[string]int{}
	for _, d := range file.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Body == nil {
			continue
		}
		bodies[fn.Name.Name] = at(fn.Body.Lbrace) + 1
		if (isTestName(fn.Name.Name, "Test") && takesOnly(fn, "T")) || (isTestName(fn.Name.Name, "Fuzz") && takesOnly(fn, "F")) {
			t := testFunc{name: fn.Name.Name, body: bodies[fn.Name.Name]}
			p := fn.Type.Params.List[0]
			t.paramAt = at(p.Pos())
			if len(p.Names) == 1 {
				t.param = p.Names[0].Name
			}
			f.tests = append(f.tests, t)
		}
	}
	for _, e := range doc.Examples(file) {
		if name := "Example" + e.Name; e.Output != "" || e.EmptyOutput {
			f.tests = append(f.tests, testFunc{name: name, body: bodies[name], example: &outputComment{text: e.Output, unordered: e.Unordered}})
		}
	}
	return f, nil
}

// takesOnly says that fn takes one *testing.T, say, and returns nothing. Like
// go test, it can't know what the file calls the testing package.
func takesOnly(fn *ast.FuncDecl, typ string) bool {
	if fn.Type.Results != nil && len(fn.Type.Results.List) > 0 ||
		len(fn.Type.Params.List) != 1 || len(fn.Type.Params.List[0].Names) > 1 {
		return false
	}
	star, ok := fn.Type.Params.List[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	switch x := star.X.(type) {
	case *ast.Ident:
		return x.Name == typ
	case *ast.SelectorExpr:
		return x.Sel.Name == typ
	}
	return false
}

// isTestName follows go test: the prefix, then nothing or a character that
// isn't a lowercase letter.
func isTestName(name, prefix string) bool {
	rest, ok := strings.CutPrefix(name, prefix)
	if !ok {
		return false
	}
	if rest == "" {
		return true
	}
	r, _ := utf8.DecodeRuneInString(rest)
	return !unicode.IsLower(r)
}
