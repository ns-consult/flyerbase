package problems

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Coverage is how much of a hand-in's new code the tests of its task run.
// Statements are counted, as go's own coverage does.
type Coverage struct {
	Statements int `json:"statements"`
	Run        int `json:"run"`
}

// CoverageReport is what one more run of a hand-in's tests found out about
// its new code, for a verdict that doesn't say it yet.
type CoverageReport struct {
	Task    string `json:"task"`
	Problem string `json:"problem,omitempty"`
	// Spec and Patch are the sha256 of the spec and the hand-in; Base is the
	// commit checked against.
	Spec  string `json:"spec"`
	Patch string `json:"patch"`
	Base  string `json:"base"`
	Coverage
	// NotRun is new code that no test runs.
	NotRun []Lines `json:"notRun,omitempty"`
}

// Lines are lines of a file as a hand-in's patch numbers them.
type Lines struct {
	Path    string `json:"path"`
	Line    int    `json:"line"`
	EndLine int    `json:"endLine"`
}

// maxNotRun is how many places a verdict lists that no test runs: the longest
// ones.
const maxNotRun = 10

// Coverage runs a hand-in's tests once more, with go's coverage, for a runner
// that keeps this run away from the ones that decide. It decides nothing, so
// call it only for a hand-in whose verdict passed, and do without its report
// if it fails. The hand-in's code runs along with the tests, so it could have
// its coverage say anything: AddCoverage takes no more than numbers from it.
func (c Checker) Coverage(ctx context.Context, in Input) (*CoverageReport, error) {
	var report *CoverageReport
	err := c.apart(ctx, in, func(c Checker, r Resolved, tmp string, genv goEnvVars, locked [][]byte) error {
		var err error
		report, err = c.coverage(ctx, in, r.Base, r.Patch, tmp, genv, locked)
		return err
	})
	return report, err
}

// AddCoverage adds what a run of its own found out (Coverage) to the verdict
// of a hand-in that passed. The report has to be for the same hand-in, spec
// and base as the verdict, and patch has to be the hand-in: the report says
// which of its lines no test runs, and the patch what they are.
func (v *Verdict) AddCoverage(r *CoverageReport, patch []byte) error {
	switch {
	case r == nil:
		return errors.New("no report on the coverage")
	case v.Coverage != nil:
		return errors.New("the verdict has its coverage already")
	case !v.Passed:
		return errors.New("the hand-in failed a gate, so its coverage doesn't matter")
	case r.Task != v.Task || r.Problem != v.Problem || r.Spec != v.Spec.SHA256 || r.Patch != v.Patch.SHA256 || r.Base != v.Base || patchSHA(patch) != r.Patch:
		return errors.New("the report is for another check")
	case r.Run < 0 || r.Run > r.Statements || r.Statements-r.Run < len(r.NotRun) || len(r.NotRun) > maxNotRun:
		return errors.New("the report's numbers don't add up")
	}
	added := map[string]map[int]string{}
	for _, f := range addedLines(patch) {
		if !isCode(f.path) && !isNodeCode(f.path) {
			continue
		}
		if added[f.path] == nil {
			added[f.path] = map[int]string{}
		}
		for _, l := range f.lines {
			added[f.path][l.n] = l.text
		}
	}
	places := slices.Clone(v.ReadFirst)
	for _, l := range r.NotRun {
		code, ok := added[l.Path][l.Line]
		if _, end := added[l.Path][l.EndLine]; !ok || !end || l.EndLine < l.Line {
			return errors.New("the report names a line that isn't new")
		}
		p := Place{Kind: PlaceNotRun, Path: l.Path, Line: l.Line, Why: "no test runs it", Code: shown(code)}
		if l.EndLine > l.Line {
			p.EndLine = l.EndLine
		}
		places = append(places, p)
	}
	v.Coverage, v.ReadFirst = &Coverage{Statements: r.Statements, Run: r.Run}, inOrder(places)
	return nil
}

// isCode reports whether a file holds Go code that tests can run.
func isCode(p string) bool { return path.Ext(p) == ".go" && !strings.HasSuffix(p, "_test.go") }

// coverage runs the spec's tests in a fresh checkout with the packages that
// the hand-in changes covered, and looks up its new statements.
func (c Checker) coverage(ctx context.Context, in Input, base string, patch []byte, tmp string, genv goEnvVars, locked [][]byte) (*CoverageReport, error) {
	dir := filepath.Join(tmp, "coverage")
	work, done, err := c.checkoutAgain(ctx, in.Spec, firstOf(in.Repo, "."), base, patch, dir, genv, testPackages(in.Spec), locked)
	if err != nil {
		return nil, err
	}
	defer done()
	report := &CoverageReport{Task: in.Spec.Metadata.Name, Problem: in.Spec.Spec.Problem, Spec: in.Spec.SHA256, Patch: patchSHA(patch), Base: base}
	changes, err := c.changes(ctx, work)
	if err != nil {
		return nil, err
	}
	files, err := c.newStatements(ctx, work, in.Spec.withoutLocked(changes), patch)
	if err != nil || len(files) == 0 {
		return report, err
	}
	var covered []string
	for _, f := range files {
		if c.node {
			covered = append(covered, f.path)
			continue
		}
		if pkg := "./" + path.Dir(f.path); !slices.Contains(covered, pkg) {
			covered = append(covered, pkg)
		}
	}
	profile := filepath.Join(dir, "cover.out")
	env, err := c.testEnv(genv, dir)
	if err != nil {
		return nil, err
	}
	// A package without tests runs nothing, and go would need another of its
	// tools to say so.
	var pkgs []string
	for ip := range c.testFiles(ctx, work, env, testPackages(in.Spec)) {
		pkgs = append(pkgs, ip)
	}
	slices.Sort(pkgs)
	o, err := c.runTests(ctx, work, dir, genv, testsToRun{pkgs: pkgs, timeout: in.Spec.Timeout, cover: covered, profile: profile})
	if err != nil {
		return nil, err
	}
	// A package whose tests didn't finish leaves no coverage, so its code would
	// look as if no test ran it.
	var lacks error
	for _, ip := range pkgs {
		if p := o.run.pkgs[ip]; p == nil || p.result != "pass" && p.result != "skip" {
			lacks = fmt.Errorf("the tests of %s didn't pass with coverage", relPackage(o.mod, ip))
			if c.node {
				lacks = fmt.Errorf("%w: %s", lacks, cutLine(o.packageNote(ip, nil), maxBuildError))
			}
		}
	}
	if lacks != nil && !c.node {
		return nil, lacks
	}
	if c.node {
		tested, err := c.nodePackages(ctx, work, pkgs)
		if err != nil {
			return nil, err
		}
		ran, err := nodeCoverage(profile, work, tested, lacks == nil)
		if err != nil {
			return nil, err
		}
		report.look(files, ran)
		if lacks != nil && report.Run < report.Statements {
			return nil, lacks // the file that failed may run the rest
		}
		return report, nil
	}
	f, err := os.Open(profile) //nolint:gosec // the checker's own file
	if err != nil {
		return nil, fmt.Errorf("the tests left no coverage: %w", err)
	}
	defer func() { _ = f.Close() }()
	ran, err := readProfile(f)
	if err != nil {
		return nil, err
	}
	report.look(files, func(file string, line, col int) bool { return ran.at(o.mod+"/"+file, line, col) })
	return report, nil
}

// codeFile is a Go file that a hand-in adds statements to, with all of its
// statements.
type codeFile struct {
	path       string
	statements []statement
}

// statement is one of a file's, with the lines it starts and ends on.
type statement struct {
	line, col int // where it is in the checkout
	n, end    int // as the hand-in's patch numbers the lines; 0 if it doesn't start on a new one
	decl      int // which of the file's declarations it is in
	// passesOn is set if it only returns the error that was just checked.
	passesOn bool
}

// newStatements reads the files that a hand-in adds statements to.
func (c Checker) newStatements(ctx context.Context, work string, changes []Change, patch []byte) ([]codeFile, error) {
	if c.node {
		return c.nodeStatements(ctx, work, changes, patch)
	}
	handed := handedLines(patch)
	var out []codeFile
	for _, ch := range changes {
		if ch.Status == "D" || !isCode(ch.Path) {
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
		list := statementsIn(src, numbers)
		if slices.ContainsFunc(list, func(s statement) bool { return s.n > 0 }) {
			out = append(out, codeFile{path: ch.Path, statements: list})
		}
	}
	return out, nil
}

// statementsIn lists the statements of a Go file in order. numbers are as in
// placesIn.
func statementsIn(src []byte, numbers map[int]int) []statement {
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, "", src, parser.SkipObjectResolution)
	if err != nil {
		return nil
	}
	var out []statement
	list := func(decl int, stmts []ast.Stmt, checked ast.Expr) {
		for _, s := range stmts {
			for l, ok := s.(*ast.LabeledStmt); ok; l, ok = s.(*ast.LabeledStmt) {
				s = l.Stmt
			}
			if !runs(s) {
				continue
			}
			at := set.PositionFor(s.Pos(), false)
			st := statement{line: at.Line, col: at.Column, n: numbers[at.Line], decl: decl, passesOn: passesOn(s, checked)}
			if st.n > 0 {
				st.end = max(st.n, numbers[set.PositionFor(s.End()-1, false).Line])
			}
			out = append(out, st)
		}
	}
	checks := map[*ast.BlockStmt]ast.Expr{} // what an if compares with nil, by its body
	for i, d := range file.Decls {
		ast.Inspect(d, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.IfStmt:
				if b, ok := x.Cond.(*ast.BinaryExpr); ok && b.Op == token.NEQ {
					if v, ok := b.Y.(*ast.Ident); ok && v.Name == "nil" {
						checks[x.Body] = b.X
					}
				}
			case *ast.BlockStmt:
				list(i, x.List, checks[x])
			case *ast.CaseClause:
				list(i, x.Body, nil)
			case *ast.CommClause:
				list(i, x.Body, nil)
			}
			return true
		})
	}
	slices.SortFunc(out, func(a, b statement) int { return cmp.Or(cmp.Compare(a.line, b.line), cmp.Compare(a.col, b.col)) })
	return out
}

// runs reports whether a statement counts: whether it does something itself,
// and not only through the statements in it.
func runs(s ast.Stmt) bool {
	switch x := s.(type) {
	case *ast.BlockStmt, *ast.CaseClause, *ast.CommClause, *ast.EmptyStmt, *ast.BadStmt:
		return false
	case *ast.DeclStmt:
		d, ok := x.Decl.(*ast.GenDecl)
		return ok && d.Tok == token.VAR
	}
	return true
}

// passesOn reports whether s returns the value that was checked not to be
// nil, by itself or wrapped: what most code does with an error, and what
// seldom has a test. One that returns something else instead may lose it.
func passesOn(s ast.Stmt, checked ast.Expr) bool {
	r, ok := s.(*ast.ReturnStmt)
	if !ok || checked == nil {
		return false
	}
	v, ok := checked.(*ast.Ident)
	if !ok || len(r.Results) == 0 {
		return false
	}
	found := false
	ast.Inspect(r.Results[len(r.Results)-1], func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		found = found || ok && id.Name == v.Name
		return true
	})
	return found
}

// look counts the new statements that ran, and lists the new code that
// didn't.
func (r *CoverageReport) look(files []codeFile, ran func(file string, line, col int) bool) {
	type part struct {
		Lines
		statements int
	}
	var parts []part
	for _, f := range files {
		open, decl, tells := part{}, 0, false // the new code since the last statement that ran or isn't new
		end := func() {
			if tells {
				parts = append(parts, open)
			}
			open, tells = part{}, false
		}
		for _, s := range f.statements {
			if s.decl != decl || s.n == 0 {
				end()
			}
			decl = s.decl
			if s.n == 0 {
				continue
			}
			r.Statements++
			if ran(f.path, s.line, s.col) {
				r.Run++
				end()
				continue
			}
			if open.statements == 0 {
				open.Lines = Lines{Path: f.path, Line: s.n}
			}
			open.statements++
			open.EndLine = max(open.EndLine, s.end)
			tells = tells || !s.passesOn
		}
		end()
	}
	slices.SortStableFunc(parts, func(a, b part) int { return b.statements - a.statements })
	for _, p := range parts[:min(len(parts), maxNotRun)] {
		r.NotRun = append(r.NotRun, p.Lines)
	}
}

// profile is what go's coverage says ran, by file.
type profile map[string][]block

// block is code that runs as a whole: from its first line and column up to
// its last.
type block struct {
	line, col, endLine, endCol int
	ran                        bool
}

var profileLine = regexp.MustCompile(`^(.+):(\d+)\.(\d+),(\d+)\.(\d+) \d+ (\d+)$`)

// readProfile reads what go test -coverprofile writes. A package's code is in
// it once for each package whose tests ran.
func readProfile(r io.Reader) (profile, error) {
	out := profile{}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		m := profileLine.FindStringSubmatch(sc.Text())
		if m == nil {
			continue // its first line
		}
		var b block
		for i, to := range []*int{&b.line, &b.col, &b.endLine, &b.endCol} {
			n, err := strconv.Atoi(m[i+2])
			if err != nil {
				return nil, err
			}
			*to = n
		}
		b.ran = strings.Trim(m[6], "0") != ""
		out[m[1]] = append(out[m[1]], b)
	}
	return out, sc.Err()
}

// at reports whether the code at a line and column of a file ran.
func (p profile) at(file string, line, col int) bool {
	return slices.ContainsFunc(p[file], func(b block) bool {
		return b.ran && (b.line < line || b.line == line && b.col <= col) && (line < b.endLine || line == b.endLine && col < b.endCol)
	})
}
