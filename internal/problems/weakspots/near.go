package weakspots

import (
	"bufio"
	"context"
	"fmt"
	"go/ast"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/ns-consult/flyerbase/internal/problems/weakspots/probe"
)

// nearby is how many calls away from the fix a mistake can be. Further away,
// what no test notices is mostly no concern of the task.
const nearby = 2

// funcID is a function of the checkout, by its file and its first line.
type funcID struct {
	file string
	line int
}

// functions finds the function that a line is in.
type functions map[string][]stretch

func (f functions) add(s *source, fn *ast.FuncDecl) funcID {
	from := s.line(fn.Pos())
	f[s.name] = append(f[s.name], stretch{from, s.line(fn.End()) - from + 1})
	return funcID{s.name, from}
}

func (f functions) at(file string, line int) (funcID, bool) {
	for _, s := range f[file] {
		if line >= s.from && line < s.from+s.n {
			return funcID{file, s.from}, true
		}
	}
	return funcID{}, false
}

// changeable reads the code that a hand-in may change.
func (w *workspace) changeable(ctx context.Context) ([]*source, error) {
	names, err := w.git(ctx, w.work, nil, "ls-files", "-z", "--", "*.go")
	if err != nil {
		return nil, err
	}
	var out []*source
	for _, name := range strings.Split(strings.TrimSuffix(string(names), "\x00"), "\x00") {
		if !isCode(name) || ignored(name) || !w.spec.Allowed(name) || w.spec.Protected(name) {
			continue
		}
		s, err := w.source(name)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// ignored reports whether go passes a file over.
func ignored(name string) bool {
	return slices.ContainsFunc(strings.Split(name, "/"), func(e string) bool {
		return e == "testdata" || strings.HasPrefix(e, "_") || strings.HasPrefix(e, ".")
	})
}

func (w *workspace) source(name string) (*source, error) {
	src, err := os.ReadFile(w.at(name))
	if err != nil {
		return nil, err
	}
	return parse(name, src)
}

// near runs the agreed tests to see who calls whom, and returns how many
// calls each function is away from one that the fix changes, up to nearby.
// It counts callers as well as what they call: what decides whether a change
// works is as often next to it as below it.
func (w *workspace) near(ctx context.Context, code []*source) (map[funcID]int, error) {
	files, fns := map[string][]byte{}, functions{}
	calls, changed := map[funcID]int{}, map[string]bool{}
	for _, s := range code {
		var add []insert
		for _, d := range s.file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			id := fns.add(s, fn)
			add = append(add, insert{s.offset(fn.Body.Lbrace) + 1, fmt.Sprintf(" %s.Enter(%q); ", probeName, fmt.Sprint(id))})
			if touches(w.changed[s.name], id.line, s.line(fn.End())) {
				calls[id], changed[s.name] = 0, true
			}
		}
		if src := s.probed(w.module, add); src != nil {
			files[s.name] = src
		}
	}
	overlay, err := w.withProbe("entered", files)
	if err != nil {
		return nil, err
	}
	pkgs, pattern := agreed(w.spec)
	dir, out, err := w.noted(ctx, "callers", overlay, append([]string{"-run", pattern}, pkgs...)...)
	if err != nil {
		return nil, fmt.Errorf("the agreed tests pass, but not with a note of who calls whom: %w\n%s", err, last(out))
	}
	next := map[funcID][]funcID{}
	err = eachLine(dir, probe.EnteredFiles, func(line string) {
		var below *funcID
		for _, at := range strings.Split(line, "\t") {
			i := strings.LastIndexByte(at, ':')
			n, err := strconv.Atoi(at[i+1:])
			if err != nil {
				continue
			}
			id, ok := fns.at(w.name(at[:i]), n)
			if !ok {
				continue // a test, or code that a hand-in may not change
			}
			if below != nil && *below != id {
				next[*below], next[id] = append(next[*below], id), append(next[id], *below)
			}
			below = &id
			if _, ok := next[id]; !ok {
				next[id] = nil
			}
		}
	})
	if err != nil {
		return nil, err
	}
	for name := range w.changed {
		// A change outside of functions, as in a table, can matter to any of
		// the file's.
		for _, s := range fns[name] {
			if id := (funcID{name, s.from}); !changed[name] {
				if _, ran := next[id]; ran {
					calls[id] = 1
				}
			}
		}
	}
	for d := range nearby {
		for id, n := range calls {
			if n != d {
				continue
			}
			for _, to := range next[id] {
				if _, ok := calls[to]; !ok {
					calls[to] = d + 1
				}
			}
		}
	}
	return calls, nil
}

// noted runs go test with the notes going to a new directory of this name.
func (w *workspace) noted(ctx context.Context, name, overlay string, args ...string) (dir, out string, err error) {
	dir = filepath.Join(w.dir, name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return "", "", err
	}
	out, err = w.goTest(ctx, []string{probe.DirEnv + "=" + dir, probe.ModuleEnv + "=" + w.module},
		append([]string{"-count=1", "-overlay", overlay}, args...)...)
	return dir, out, err
}

// name is the name in the checkout of a file that is in it.
func (w *workspace) name(file string) string {
	rel, err := filepath.Rel(w.work, file)
	if err != nil {
		return file
	}
	return path.Clean(filepath.ToSlash(rel))
}

// eachLine reads what the processes of a run noted.
func eachLine(dir, kind string, do func(line string)) error {
	files, err := filepath.Glob(filepath.Join(dir, kind+"*"))
	if err != nil {
		return err
	}
	for _, name := range files {
		f, err := os.Open(name) //nolint:gosec // its own file
		if err != nil {
			return err
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(nil, 1<<20)
		for sc.Scan() {
			do(sc.Text())
		}
		err = sc.Err()
		_ = f.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// touches reports whether any of the lines from one to another is among
// these.
func touches(lines map[int]bool, from, to int) bool {
	for l := from; l <= to; l++ {
		if lines[l] {
			return true
		}
	}
	return false
}
