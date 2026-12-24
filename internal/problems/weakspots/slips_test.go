package weakspots

import (
	"fmt"
	"go/ast"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/problems"
	"github.com/ns-consult/flyerbase/internal/problems/weakspots/probe"
)

// slipsGo has code for each small mistake that can be made in it, and code
// that none is made in. It prints what it does.
const slipsGo = `package main

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"time"
)

type order struct {
	Name  string
	Count int
	Wait  time.Duration
	Tags  map[string]int
	Next  *order
}

var (
	mu  sync.Mutex
	log []string
)

func say(what string) { log = append(log, what) }

func run(names []string, limit int) (o order, err error) {
	mu.Lock()
	defer mu.Unlock()
	say("start")
	n := 0
	for _, name := range names { // changed
		n++
		o.Name += name
	}
	for i := 0; i < limit; i++ {
		say("round")
	}
	for n > 10 {
		n -= 10
	}
	_ = n
	if n > 1 && limit > 0 || o.Name == "" { // changed
		say("many")
	}
	if err := fails(limit); err != nil { // changed
		return order{}, err
	}
	o = order{Name: o.Name, Count: n, Wait: 5, Tags: map[string]int{"a": n, "b": 0}, Next: nil}
retry:
	for i := range 3 {
		if i == 1 {
			continue retry
		}
		o.Count += i
	}
	return o, nil
}

func fails(limit int) error {
	if limit > 5 {
		return errors.New("too many")
	}
	return nil
}

func empty() {}

func write() { _ = os.WriteFile("out", nil, 0o600) }

func pair[K comparable, V any](k K, v V) (K, V) { return k, v }

func main() {
	o, err := run([]string{"x", "y"}, 2)
	fmt.Println(o.Name, o.Count, o.Wait, o.Tags, err, log)
	_, v := pair("k", 7)
	fmt.Println(v)
	empty()
}
`

// Each mistake that can be made is behind a switch of its own, the others
// are left out, and all of them are in one program.
func TestSlips(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, map[string]string{"go.mod": "module example.com/slips\n\ngo 1.22\n", "main.go": slipsGo})
	w := &workspace{
		dir: t.TempDir(), work: dir, module: "example.com/slips", env: os.Environ(), replaced: map[string]map[string]string{},
		changed: map[string]map[int]bool{"main.go": linesWith(slipsGo, "// changed")},
		spec:    problems.Loaded{Timeout: time.Minute},
	}
	s, err := w.source("main.go")
	if err != nil {
		t.Fatal(err)
	}
	near := map[funcID]int{}
	for _, d := range s.file.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok {
			near[funcID{"main.go", s.line(fn.Pos())}] = len(near)
		}
	}
	slips, overlay, err := w.slips(t.Context(), []*source{s}, near)
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "slips")
	if out, err := w.goRun(t.Context(), "build", "-o", bin, "-overlay", overlay, "."); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	run := func(n int) string {
		cmd := exec.Command(bin)
		cmd.Env = append(os.Environ(), probe.MistakeEnv+"="+strconv.Itoa(n))
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("mistake %d: %v\n%s", n, err, out)
		}
		return strings.ReplaceAll(strings.TrimSpace(string(out)), "\n", " / ")
	}
	right := run(0)
	list := []string{"right: " + right}
	for _, s := range slips {
		got := run(s.n)
		if got == right {
			got = "the same"
		}
		changed := ""
		if s.Changed {
			changed = " (changed)"
		}
		list = append(list, fmt.Sprintf("%s:%d%s %s: %s", s.Func, s.Line, changed, s.What, got))
	}
	golden(t, "slips.txt", strings.Join(list, "\n")+"\n")
	if !slices.IsSortedFunc(slips, func(a, b *slip) int { return a.n - b.n }) || slips[0].Calls != 0 || slips[len(slips)-1].Calls == 0 {
		t.Errorf("first %+v, last %+v", slips[0], slips[len(slips)-1])
	}
}
