package problems

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// isNodeCode reports whether a file holds TypeScript or JavaScript that tests can run.
func isNodeCode(p string) bool {
	return nodeCode.MatchString(p) && !nodeTestFile.MatchString(p) && !strings.Contains(p, ".d.") && !inNodeModules(p)
}

// nodeFile is what read.mjs finds in a file.
type nodeFile struct {
	Finds []struct {
		Kind, What, Text, Name string
		// Value is what a string stands for.
		Value *string
		Line  int
	}
	Strings    []string
	Statements []struct {
		Line, Col, End, Decl int
		PassesOn             bool
	}
}

// readNode reads files, by the parser of the TypeScript that the packages in work have. It
// runs none of their code. Without TypeScript there is nothing to read them with, and it
// returns none.
func (c Checker) readNode(ctx context.Context, work string, files []string) ([]nodeFile, error) {
	ts := ""
	for _, f := range files {
		rel, err := filepath.Rel(work, f)
		if err != nil || !filepath.IsLocal(rel) {
			rel = "."
		}
		ts = firstOf(ts, typescriptOf(work, filepath.ToSlash(filepath.Dir(rel))))
	}
	if ts == "" || len(files) == 0 {
		return nil, nil
	}
	tmp, err := os.MkdirTemp(c.TempDir, "flyerbase-node-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	src, err := nodeFiles.ReadFile("node/read.mjs")
	if err != nil {
		return nil, err
	}
	script := filepath.Join(tmp, "read.mjs")
	if err := os.WriteFile(script, src, 0o600); err != nil {
		return nil, err
	}
	arg, err := json.Marshal(map[string]any{"typescript": ts, "files": files})
	if err != nil {
		return nil, err
	}
	var out []nodeFile
	if err := c.nodeScript(ctx, script, tmp, []string{"PATH=" + os.Getenv("PATH")}, arg, &out); err != nil {
		return nil, fmt.Errorf("reading the hand-in's files: %w", err)
	}
	if len(out) != len(files) {
		return nil, fmt.Errorf("reading the hand-in's files: %d of %d came back", len(out), len(files))
	}
	return out, nil
}

// changedNode lists the files of Node code that changes leaves something of.
func changedNode(changes []Change) []string {
	var out []string
	for _, ch := range changes {
		if ch.Status != "D" && isNodeCode(ch.Path) {
			out = append(out, ch.Path)
		}
	}
	return out
}

// nodePlaces is readFirst for the TypeScript and JavaScript in a hand-in.
func (c Checker) nodePlaces(ctx context.Context, work string, changes []Change, handed map[string][]addedLine, locked [][]byte) ([]Place, error) {
	changed := changedNode(changes)
	if len(changed) == 0 {
		return nil, nil
	}
	abs := make([]string, len(changed))
	for i, f := range changed {
		abs[i] = filepath.Join(work, filepath.FromSlash(f))
	}
	read, err := c.readNode(ctx, work, abs)
	if err != nil || read == nil {
		return nil, err
	}
	inTests := map[string]bool{}
	for _, src := range locked {
		for _, t := range nodeTokens(string(src)) {
			if t.str {
				inTests[t.value] = true
			}
		}
	}
	var out []Place
	for i, f := range changed {
		src, err := os.ReadFile(abs[i])
		if err != nil {
			return nil, err
		}
		numbers, err := c.newLines(ctx, work, f, handed[f])
		if err != nil {
			return nil, err
		}
		s := &placeFinder{numbers: numbers}
		for _, x := range read[i].Finds {
			if numbers[x.Line] == 0 {
				continue
			}
			what := x.What
			if x.Kind == PlaceFixedValue {
				if x.Value != nil && !telling(strconv.Quote(*x.Value)) || x.Value == nil && !telling(x.Text) {
					continue
				}
				what = cut(printable(x.Text), maxPlaceValue)
				if x.Value != nil && inTests[*x.Value] {
					what += " (in the tests too)"
				}
				if x.Name != "" {
					what = x.Name + ", which is " + what
				}
			}
			s.found = append(s.found, find{kind: x.Kind, what: what, line: x.Line})
		}
		out = append(out, s.places(f, strings.Split(string(src), "\n"))...)
	}
	return out, nil
}

// nodeStatements is newStatements for TypeScript and JavaScript.
func (c Checker) nodeStatements(ctx context.Context, work string, changes []Change, patch []byte) ([]codeFile, error) {
	changed, handed := changedNode(changes), handedLines(patch)
	abs := make([]string, len(changed))
	for i, f := range changed {
		abs[i] = filepath.Join(work, filepath.FromSlash(f))
	}
	read, err := c.readNode(ctx, work, abs)
	if err != nil {
		return nil, err
	}
	var out []codeFile
	for i, r := range read {
		numbers, err := c.newLines(ctx, work, changed[i], handed[changed[i]])
		if err != nil {
			return nil, err
		}
		f, isNew := codeFile{path: changed[i]}, false
		for _, x := range r.Statements {
			s := statement{line: x.Line, col: x.Col, n: numbers[x.Line], decl: x.Decl, passesOn: x.PassesOn}
			if s.n > 0 {
				s.end, isNew = max(s.n, numbers[x.End]), true
			}
			f.statements = append(f.statements, s)
		}
		if isNew {
			out = append(out, f)
		}
	}
	return out, nil
}

// ranLines are the lines that ran, by file.
type ranLines map[string]map[int]bool

// readLcov adds to what ran the lines that a coverage report in the format of lcov has. The paths in it
// are absolute, or relative to dir.
func (ran ranLines) readLcov(r io.Reader, dir string) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, 1<<20)
	file := ""
	for sc.Scan() {
		if f, ok := strings.CutPrefix(sc.Text(), "SF:"); ok {
			if file = f; !filepath.IsAbs(f) {
				file = filepath.Join(dir, f)
			}
			if ran[file] == nil {
				ran[file] = map[int]bool{}
			}
			continue
		}
		if line, ok := strings.CutPrefix(sc.Text(), "DA:"); ok {
			at, count, _ := strings.Cut(line, ",")
			n, err := strconv.Atoi(at)
			if err != nil {
				return err
			}
			if times, _, _ := strings.Cut(count, ","); strings.Trim(times, "0") != "" {
				ran[file][n] = true
			}
		}
	}
	return sc.Err()
}

// nodeCoverage is what a run's reports, one for each test file, say ran. Without all, some
// may be missing: with coverage, Node takes more memory than a check gives a program whose
// packages are large.
func nodeCoverage(profile, work string, pkgs []nodePackage, all bool) (func(file string, line, col int) bool, error) {
	ran := ranLines{}
	resolved, err := filepath.EvalSymlinks(work)
	if err != nil {
		return nil, err
	}
	at := 0
	for _, p := range pkgs {
		if len(p.files) == 0 {
			continue
		}
		at++
		for i := range p.files {
			f, err := os.Open(nodeProfile(profile, at, i))
			if !all && errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("the tests left no coverage: %w", err)
			}
			err = ran.readLcov(f, filepath.Join(resolved, filepath.FromSlash(p.dir())))
			_ = f.Close()
			if err != nil {
				return nil, err
			}
		}
	}
	return func(file string, line, _ int) bool {
		return ran[filepath.Join(resolved, filepath.FromSlash(file))][line] || ran[filepath.Join(work, filepath.FromSlash(file))][line]
	}, nil
}
