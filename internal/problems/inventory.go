package problems

import (
	"bytes"
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os/exec"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

// listTests finds the top-level tests and fuzz targets that each tested
// package declares, by reading its test files, which a hand-in can't
// change. A test binary that exits before its tests run reports nothing
// for them, and this is how the checker notices. When go list fails the
// test run fails too, so it returns what it has.
func (c Checker) listTests(ctx context.Context, work string, env, pkgs []string) map[string][]string {
	tmpl := "{{.ImportPath}}\t{{.Dir}}\t{{join .TestGoFiles \",\"}}\t{{join .XTestGoFiles \",\"}}"
	cmd := exec.CommandContext(ctx, firstOf(c.Go, "go"), append([]string{"list", "-e", "-f", tmpl}, pkgs...)...)
	cmd.Dir, cmd.Env = work, env
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	_ = cmd.Run()
	out := map[string][]string{}
	for _, line := range strings.Split(stdout.String(), "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 4 {
			continue
		}
		var names []string
		for _, list := range f[2:] {
			for _, file := range strings.Split(list, ",") {
				if file != "" {
					names = append(names, testsIn(filepath.Join(f[1], file))...)
				}
			}
		}
		if len(names) > 0 {
			out[f[0]] = names
		}
	}
	return out
}

// testsIn lists the tests go test would run from one file: TestXxx(*T) and
// FuzzXxx(*F) functions, whose seed inputs run as tests.
func testsIn(file string) []string {
	f, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.SkipObjectResolution)
	if err != nil {
		return nil
	}
	var out []string
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Recv != nil || fn.Type.Params == nil || len(fn.Type.Params.List) != 1 ||
			len(fn.Type.Params.List[0].Names) > 1 {
			continue
		}
		star, ok := fn.Type.Params.List[0].Type.(*ast.StarExpr)
		if !ok {
			continue
		}
		sel, ok := star.X.(*ast.SelectorExpr)
		if !ok {
			continue
		}
		name := fn.Name.Name
		if (sel.Sel.Name == "T" && isTestName(name, "Test")) || (sel.Sel.Name == "F" && isTestName(name, "Fuzz")) {
			out = append(out, name)
		}
	}
	return out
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
