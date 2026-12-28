package problems

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/scanner"
	"go/token"
	"maps"
	"path"
	"slices"
	"strings"
)

// A locked file goes over whatever the repository has at its path. That is on purpose
// where a task changes what one of the repository's own tests checks, since no hand-in may
// touch a test. By accident it takes tests away that nobody meant to lose, and every gate
// passes, because a test that is gone can't fail. So the spec names the file that its writer
// found there, by its hash, and each test of that file that goes away.

// replaced is a locked file in whose place the repository has something else.
type replaced struct {
	LockedFile
	now []byte // the locked file's content
	was repoFile
}

// repoFile is what a commit has at a path: a file, or nothing (gone), or else a directory
// or a link (other).
type repoFile struct {
	content     []byte
	gone, other bool
}

func (c Checker) fileAt(ctx context.Context, repo, commit, p string) (repoFile, error) {
	entry, err := c.git(ctx, repo, nil, "ls-tree", "-z", "--full-tree", commit, "--", ":(literal)"+p)
	if err != nil {
		return repoFile{}, err
	}
	// A mode, a type and an object, then a tab and the path.
	meta, _, _ := strings.Cut(string(entry), "\t")
	switch m := strings.Fields(meta); {
	case len(m) != 3:
		return repoFile{gone: true}, nil
	case !strings.HasPrefix(m[0], "100"):
		return repoFile{other: true}, nil
	default:
		content, err := c.git(ctx, repo, nil, "cat-file", "blob", m[2])
		return repoFile{content: content}, err
	}
}

// replaced lists the locked files in whose place commit has something else than they, and
// those that a spec has take the place of a file that isn't there.
func (c Checker) replaced(ctx context.Context, repo, commit string, spec Loaded, locked [][]byte) ([]replaced, error) {
	var out []replaced
	for i, f := range spec.Spec.Tests.Files {
		was, err := c.fileAt(ctx, repo, commit, f.Path)
		if err != nil {
			return nil, err
		}
		same := !was.gone && !was.other && bytes.Equal(was.content, locked[i])
		if same || was.gone && f.Replaces == "" {
			continue
		}
		out = append(out, replaced{LockedFile: f, now: locked[i], was: was})
	}
	return out, nil
}

// seen says that it is the file that the spec's writer found there.
func (r replaced) seen() bool {
	return !r.was.gone && !r.was.other && sha256Of(r.was.content) == r.Replaces
}

func sha256Of(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// changedSince lists where commit has something else than what the locked tests were written to
// take the place of. They would undo whatever has changed there.
func (c Checker) changedSince(ctx context.Context, repo, commit string, spec Loaded, locked [][]byte) ([]string, error) {
	rs, err := c.replaced(ctx, repo, commit, spec, locked)
	var out []string
	for _, r := range rs {
		if !r.seen() {
			out = append(out, r.Path)
		}
	}
	return out, err
}

// findings are what a spec check finds about the file whose place this one takes. stays
// is what the task's locked files declare in each directory.
func (r replaced) findings(stays map[string]map[string]string) []Finding {
	was, now := declarations(r.Path, r.was.content), declarations(r.Path, r.now)
	found := func(kind string, blocks bool, fix, detail string, args ...any) Finding {
		return Finding{Kind: kind, Blocks: blocks, Subject: r.Path, Detail: fmt.Sprintf(detail, args...), Fix: fix}
	}
	switch {
	case r.was.gone:
		return []Finding{found(FindTakesPlace, true, "Leave out replaces. If the file is somewhere else now, lock it there.",
			"The spec has %s take the place of a file, and the repository has none there.", r.Path)}
	case r.was.other:
		return []Finding{found(FindTakesPlace, true, "Give yours a path of its own.", "The repository has a directory or a link at %s.", r.Path)}
	case r.Replaces == "":
		has := ""
		if tests := testsOf(was); len(tests) > 0 {
			has = ", with " + listSome(tests, maxNoted) + " in it"
		}
		return []Finding{found(FindTakesPlace, true, "Give yours a name that nothing has yet. If the task changes what that file checks, start from it and keep the rest of it, "+
			"add replaces: beside its path, and flyerbase problems pin puts the hash there of the one that it takes the place of.",
			"%s would take the place of a file that the repository has%s. Whatever is in that one would go away.", r.Path, has)}
	case !r.seen():
		return []Finding{found(FindTakesPlace, true, "Start from the one that the repository has now, and run flyerbase problems pin again.",
			"The repository's %s has changed since this version was written to take its place, and that would go away.", r.Path)}
	}

	// A test may have moved to another file of the task's.
	runs := isTest
	if nodeTestFile.MatchString(r.Path) {
		runs = func(name string) bool { return name != nodeRest }
	}
	is := func(name string) (string, bool) {
		if d, ok := now[name]; ok {
			return d, true
		}
		d, ok := stays[path.Dir(r.Path)][name]
		return d, ok
	}
	var drops, lost, gone, changed []string
	if r.Drops != nil {
		drops = r.Drops.Tests
	}
	for _, name := range slices.Sorted(maps.Keys(was)) {
		d, there := is(name)
		switch {
		case d == was[name]:
		case there || !runs(name):
			changed = append(changed, name)
		case slices.Contains(drops, name):
			gone = append(gone, name)
		default:
			lost = append(lost, name)
		}
	}
	var out []Finding
	if len(lost) > 0 {
		out = append(out, found(FindDropsTests, true, "Put back what is there now. If the task takes away what it checks, name the test in drops beside the file's path, and say why.",
			"The repository's %s has %s, and no locked file does: with this version %s.", r.Path, listSome(lost, maxNoted), plural(lost, "it goes away", "they go away")))
	}
	if stay := without(drops, gone); len(stay) > 0 {
		out = append(out, found(FindDropsTests, true, "Leave out of drops what stays, and what isn't there.",
			"The spec says that %s of %s %s away, and that isn't so.", listSome(stay, maxNoted), r.Path, plural(stay, "goes", "go")))
	}
	if len(gone) > 0 {
		out = append(out, found(FindDropsTests, false, "See that nothing which it checks has to stay. Whoever approves the change reads this too.",
			"%s of %s %s away with this task. %s", listSome(gone, maxNoted), r.Path, plural(gone, "goes", "go"), r.Drops.Why))
	}
	switch {
	case len(changed) > 0:
		out = append(out, found(FindChangesTests, false, "See that it checks all that the repository's checks now, but for what the task changes.",
			"This version changes %s in the repository's %s.", listSome(changed, maxNoted), r.Path))
	case was == nil:
		out = append(out, found(FindChangesTests, false, "See that the tests which read it go on checking what they do now, but for what the task changes.",
			"This version changes the repository's %s.", r.Path))
	}
	return out
}

// without is xs but for those that are in ys.
func without(xs, ys []string) []string {
	return slices.DeleteFunc(slices.Clone(xs), func(x string) bool { return slices.Contains(ys, x) })
}

func plural(xs []string, one, many string) string {
	if len(xs) == 1 {
		return one
	}
	return many
}

// declared is what the locked files declare in each directory, as declarations gives it.
func (l Loaded) declared(locked [][]byte) map[string]map[string]string {
	out := map[string]map[string]string{}
	for i, f := range l.Spec.Tests.Files {
		dir := path.Dir(f.Path)
		if out[dir] == nil {
			out[dir] = map[string]string{}
		}
		maps.Copy(out[dir], declarations(f.Path, locked[i]))
	}
	return out
}

// testsOf are the tests among a file's declarations, in the order of their names.
func testsOf(declared map[string]string) []string {
	_, node := declared[nodeRest]
	return slices.DeleteFunc(slices.Sorted(maps.Keys(declared)), func(name string) bool { return name == nodeRest || !node && !isTest(name) })
}

// isTest says that go test takes a function of this name for something to run, or for what
// runs the rest: a test or TestMain, a fuzz target, an example or a benchmark.
func isTest(name string) bool {
	return token.IsIdentifier(name) && slices.ContainsFunc([]string{"Test", "Fuzz", "Example", "Benchmark"}, func(prefix string) bool { return isTestName(name, prefix) })
}

// buildConstraint stands for a file's build constraint among its declarations: with
// another one, go test may not see the file at all.
const buildConstraint = "//go:build"

// declarations are what a Go file that isn't test data declares at its top level: the name
// of each and its tokens, so that two are the same unless they do something else. For a Node
// test file they are its tests. For any other file, and one that doesn't parse, they are nil.
func declarations(name string, src []byte) map[string]string {
	if strings.Contains("/"+name, "/testdata/") {
		return nil
	}
	if nodeTestFile.MatchString(name) {
		return nodeDeclarations(src)
	}
	if path.Ext(name) != ".go" {
		return nil
	}
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, name, src, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return nil
	}
	text := func(n ast.Node) string { return tokens(src[set.Position(n.Pos()).Offset:set.Position(n.End()).Offset]) }
	out := map[string]string{buildConstraint: ""}
	for _, group := range file.Comments {
		for _, c := range group.List {
			if c.Pos() < file.Package && constraint.IsGoBuild(c.Text) {
				out[buildConstraint] = c.Text
			}
		}
	}
	// A file can have init and _ more than once.
	put := func(name string, n ast.Node) { out[name] = strings.TrimSpace(out[name] + " " + text(n)) }
	for _, d := range file.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			name := d.Name.Name
			if d.Recv != nil && len(d.Recv.List) > 0 {
				name = text(d.Recv.List[0].Type) + "." + name
			}
			put(name, d)
		case *ast.GenDecl:
			for _, s := range d.Specs {
				switch s := s.(type) {
				case *ast.TypeSpec:
					put(s.Name.Name, s)
				case *ast.ValueSpec:
					for _, n := range s.Names {
						put(n.Name, s)
					}
				}
			}
		}
	}
	return out
}

// tokens is Go source without its layout and its comments, but for the one in which an
// example says what it prints.
func tokens(src []byte) string {
	set := token.NewFileSet()
	var s scanner.Scanner
	s.Init(set.AddFile("", set.Base(), len(src)), src, nil, scanner.ScanComments)
	var out []string
	// layout takes away what only a line's end asks for: the semicolon or the comma before
	// a closing bracket, and the last semicolon.
	layout := func() {
		if n := len(out); n > 0 && (out[n-1] == ";" || out[n-1] == ",") {
			out = out[:n-1]
		}
	}
	prints := false
	for {
		_, tok, lit := s.Scan()
		switch tok {
		case token.EOF:
			layout()
			return strings.Join(out, " ")
		case token.COMMENT:
			if prints = prints || strings.Contains(strings.ToLower(lit), "output:"); prints {
				out = append(out, lit)
			}
		case token.SEMICOLON:
			out = append(out, ";") // whether it is written or not
		case token.RPAREN, token.RBRACK, token.RBRACE:
			layout()
			out = append(out, tok.String())
		default:
			out = append(out, cmp.Or(lit, tok.String()))
		}
	}
}
