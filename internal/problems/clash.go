package problems

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"path"
	"slices"
	"strings"
)

// TestFiles are the locked tests of one task: its spec, and the files that it names, each under
// its source.
type TestFiles struct {
	Loaded
	Files map[string]string
}

// SameFiles lists the files that both tasks' tests bring, each with something else in it.
// In the repository, the ones that come later replace the others there.
func (t TestFiles) SameFiles(other TestFiles) []string {
	var same []string
	for _, f := range t.Spec.Tests.Files {
		if slices.ContainsFunc(other.Spec.Tests.Files, func(o LockedFile) bool { return o.Path == f.Path && o.SHA256 != f.SHA256 }) {
			same = append(same, f.Path)
		}
	}
	return same
}

// SameNames lists what the tests of both tasks declare in the same package, by its
// directory: with both of them in the repository, that package doesn't compile. A file that
// both bring is there only once, so its names don't count.
func (t TestFiles) SameNames(other TestFiles) map[string][]string {
	mine, theirs := t.declared(other), other.declared(t)
	same := map[string][]string{}
	for pkg, names := range mine {
		for name := range names {
			if theirs[pkg][name] {
				same[pkg.dir] = append(same[pkg.dir], name)
			}
		}
	}
	for dir, names := range same {
		slices.Sort(names)
		same[dir] = slices.Compact(names)
	}
	return same
}

// A goPackage is what files share a scope in: a directory and the name after "package",
// since a directory can have tests in a package of their own beside its code.
type goPackage struct{ dir, name string }

// declared are the names at the top level of the Go files that t brings and other doesn't.
// One that doesn't parse is left out: its spec check says so.
func (t TestFiles) declared(other TestFiles) map[goPackage]map[string]bool {
	out := map[goPackage]map[string]bool{}
	for _, f := range t.Spec.Tests.Files {
		if path.Ext(f.Path) != ".go" || strings.Contains("/"+f.Path, "/testdata/") ||
			slices.ContainsFunc(other.Spec.Tests.Files, func(o LockedFile) bool { return o.Path == f.Path }) {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), f.Path, t.Files[f.Source], parser.SkipObjectResolution)
		if err != nil {
			continue
		}
		pkg := goPackage{path.Dir(f.Path), file.Name.Name}
		if out[pkg] == nil {
			out[pkg] = map[string]bool{}
		}
		maps.Copy(out[pkg], topLevel(file))
	}
	return out
}

// topLevel are the names that a file declares for its package. It can have any number of
// functions init and of blank names.
func topLevel(file *ast.File) map[string]bool {
	names := map[string]bool{}
	for _, d := range file.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if d.Recv == nil && d.Name.Name != "init" {
				names[d.Name.Name] = true
			}
		case *ast.GenDecl:
			for _, s := range d.Specs {
				switch s := s.(type) {
				case *ast.TypeSpec:
					names[s.Name.Name] = true
				case *ast.ValueSpec:
					for _, n := range s.Names {
						names[n.Name] = true
					}
				}
			}
		}
	}
	delete(names, "_")
	return names
}
