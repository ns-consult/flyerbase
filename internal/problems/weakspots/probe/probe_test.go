package probe

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// start has the package note things, as in a test binary with DirEnv set, and
// returns what is in the files of a kind, by line.
func start(t *testing.T) func(kind string) []string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(DirEnv, dir)
	old := module
	noting, module = true, "github.com/ns-consult/flyerbase/internal/problems/weakspots"
	clean := func() {
		for _, f := range noted.files {
			_ = f.Close()
		}
		noted.files, noted.calls, noted.shapes, noted.slots = map[string]*os.File{}, map[string]int{}, map[string]*Shape{}, map[string]int64{}
		noted.stacks, noted.asked = map[[maxCallers]uintptr]bool{}, map[int]bool{}
	}
	t.Cleanup(func() {
		clean()
		noting, module = false, old
	})
	return func(kind string) []string {
		files, err := filepath.Glob(filepath.Join(dir, kind+"*"))
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, name := range files {
			f, err := os.Open(name)
			if err != nil {
				t.Fatal(err)
			}
			for sc := bufio.NewScanner(f); sc.Scan(); {
				out = append(out, strings.TrimSpace(sc.Text()))
			}
			_ = f.Close()
		}
		return out
	}
}

type tree struct {
	Label string
	Left  *tree
	small int
}

type guardedOne struct {
	sync.Mutex
	open int
	Seen int
}

type named string

// See notes each part of a variable, and what it ever was.
func TestSee(t *testing.T) {
	lines := start(t)
	type all struct {
		B     bool
		I     int8
		U     uint16
		F     float64
		S     named
		Bytes []byte
		List  []string
		Pair  [2]int
		Map   map[string]int
		Any   any
		None  any
		Err   error
		Tree  tree
		Lock  *guardedOne
		When  time.Time
		Func  func()
	}
	v := all{
		B: true, I: -3, U: 4, F: 2.5, S: "Ab-3é", Bytes: []byte("xy"), List: []string{"a", "b"}, Map: map[string]int{"k": 1},
		Any: map[string]any{"in": 1}, Err: errors.New("none of its business"), Tree: tree{Label: "top", Left: &tree{Label: "below"}, small: 1},
		Lock: &guardedOne{open: 1, Seen: 2}, When: time.Unix(1, 0), Func: func() {},
	}
	See("v", &v)
	v.I, v.List, v.Any = 5, nil, "text"
	See("v", &v)
	var got []string
	for _, l := range lines(SeenFiles) {
		var s Shape
		if err := json.Unmarshal([]byte(l), &s); err != nil {
			t.Fatal(err, l)
		}
		got = append(got, fmt.Sprintf("%s %s %v %v %v..%v %v", s.Of, s.Where, s.Kinds, s.Values, s.Min, s.Max, s.Chars))
	}
	want := []string{
		"value v.B [bool] [true] 0..0 []",
		"value v.I [number] [-3 5] -3..5 []",
		"value v.U [number] [4] 4..4 []",
		"value v.F [number] [2.5] 2.5..2.5 []",
		"value v.S [string] [Ab-3é] 5..5 [A-Z a-z - 0-9 non-ASCII]",
		"length v.Bytes [number] [2] 2..2 []",
		"length v.List [number] [2 0] 0..2 []",
		"value v.List[] [string] [a b] 1..1 [a-z]",
		"length v.Pair [number] [2] 2..2 []",
		"value v.Pair[] [number] [0] 0..0 []",
		"length v.Map [number] [1] 1..1 []",
		"value v.Map{key} [string] [k] 1..1 [a-z]",
		"value v.Map{} [number] [1] 1..1 []",
		"nil v.Any [nil] [set] 0..0 []",
		"type v.Any [type] [map[string]interface {} string] 0..0 []",
		"length v.Any [number] [1] 1..1 []",
		"value v.Any{key} [string] [in] 2..2 [a-z]",
		"nil v.Any{} [nil] [set] 0..0 []",
		"type v.Any{} [type] [int] 0..0 []",
		"value v.Any{} [number] [1] 1..1 []",
		"nil v.None [nil] [nil] 0..0 []",
		"value v.Tree.Label [string] [top] 3..3 [a-z]",
		// The tree in the tree says nothing new.
		"nil v.Tree.Left [nil] [set] 0..0 []",
		"value v.Tree.small [number] [1] 1..1 []",
		// open is behind the lock, and what time.Time has in it is its own.
		"nil v.Lock [nil] [set] 0..0 []",
		"value v.Lock.Seen [number] [2] 2..2 []",
		"value v.Any [string] [text] 4..4 [a-z]",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A shape has a few values, and says when there were more.
func TestSeeHasBounds(t *testing.T) {
	lines := start(t)
	for i := range maxCalls + 10 {
		See("n", &i)
	}
	long, big, nan := strings.Repeat("ü", 100), make([]int, 1000), math.NaN()
	for i := range big {
		big[i] = i
	}
	See("long", &long)
	See("big", &big)
	See("nan", &nan)
	shapes := map[string]Shape{}
	for _, l := range lines(SeenFiles) {
		var s Shape
		if err := json.Unmarshal([]byte(l), &s); err != nil {
			t.Fatal(err, l)
		}
		shapes[s.Of+" "+s.Where] = s
	}
	if n := shapes["value n"]; !n.More || len(n.Values) != MaxValues || n.Max != maxCalls-1 {
		t.Errorf("n is %+v", n)
	}
	if s := shapes["value long"]; len(s.Values) != 1 || s.Values[0] != strings.Repeat("ü", maxText/2)+"…" || s.Max != 100 {
		t.Errorf("long is %+v", s)
	}
	if s := shapes["value big[]"]; s.Max != maxEntries-1 || shapes["length big"].Max != 1000 {
		t.Errorf("big has %+v", s)
	}
	if s := shapes["value nan"]; !slices.Equal(s.Values, []string{"NaN"}) || s.Max != 0 {
		t.Errorf("nan is %+v", s)
	}
}

// What can't be read is no reason for a test to fail, and without DirEnv
// nothing is noted.
func TestSeeDoesNoHarm(t *testing.T) {
	lines := start(t)
	See("nothing", nil)
	x := 1
	See("x", &x)
	if got := lines(SeenFiles); len(got) != 1 {
		t.Errorf("noted %q", got)
	}
	noting = false
	See("y", &x)
	Enter("y")
	if Off(1) || Off(2) {
		t.Error("a mistake is on")
	}
	if got := lines(""); len(got) != 1 {
		t.Errorf("noted %q", got)
	}
}

func below() { Enter("below") }

func above(n int) {
	for range n {
		below()
	}
}

// Enter notes each way that a function is come to once, with the lines of the
// module's own code.
func TestEnter(t *testing.T) {
	lines := start(t)
	above(3)
	below()
	got := lines(EnteredFiles)
	if len(got) != 2 {
		t.Fatalf("%d ways: %q", len(got), got)
	}
	for i, frames := range []int{3, 2} {
		at := strings.Split(got[i], "\t")
		if len(at) != frames || slices.ContainsFunc(at, func(s string) bool { return !strings.Contains(s, "probe_test.go:") }) {
			t.Errorf("way %d is %q", i, at)
		}
	}
}

// Off notes which mistakes there could be, and switches the one on that the
// environment names.
func TestOff(t *testing.T) {
	lines := start(t)
	for range 2 {
		if Off(3) || Zero(4, "as it is") != "as it is" {
			t.Error("a mistake is on")
		}
	}
	if got := lines(AskedFiles); !reflect.DeepEqual(got, []string{"3", "4"}) {
		t.Errorf("asked %q", got)
	}
	noting, mistake = false, 4
	defer func() { mistake = 0 }()
	if Off(3) || !Off(4) || Zero(3, 7) != 7 || Zero(4, 7) != 0 || Zero[any](4, "x") != nil {
		t.Error("the wrong mistake is on")
	}
}

// A mistake that takes all memory is stopped. This starts the test program
// again with one on.
func TestStopsAtTooMuchMemory(t *testing.T) {
	if os.Getenv(MistakeEnv) != "" {
		much := make([]byte, maxHeap+1) // never touched, so it isn't really taken
		time.Sleep(20 * time.Second)
		runtime.KeepAlive(much)
		t.Fatal("nothing stopped it")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run", "^TestStopsAtTooMuchMemory$")
	cmd.Env = append(os.Environ(), MistakeEnv+"="+strconv.Itoa(1))
	out, err := cmd.CombinedOutput()
	if !strings.Contains(string(out), "stopped, this takes too much memory") || cmd.ProcessState.ExitCode() != 3 {
		t.Errorf("%v\n%s", err, out)
	}
}
