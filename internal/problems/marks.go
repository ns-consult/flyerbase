package problems

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// marks make every test of a run fail, and say how it had gone until then. A
// test binary reports its own results, and the hand-in's code runs in it. So
// code that prints a pass for a test, or that exits once it has, can't be
// told from a test that passed. When each test fails as its last step, it
// can: a result that isn't a failure with one of these words isn't the
// test's.
type marks struct {
	// passed, failed and skipped are the words, new for each run. Nothing
	// about one says which way the test went.
	passed, failed, skipped string
	// id starts the names that the changed test files need, so that they
	// can't be names the package has.
	id string
}

func newMarks() *marks {
	return &marks{passed: rand.Text(), failed: rand.Text(), skipped: rand.Text(), id: "x" + rand.Text()}
}

// in is the mark in a line of a test's output, or "".
func (m *marks) in(line string) string {
	if m != nil {
		for _, w := range []string{m.passed, m.failed, m.skipped} {
			if strings.Contains(line, w) {
				return w
			}
		}
	}
	return ""
}

// overlay writes to dir a copy of each test file with its tests made to
// fail, and the file that has go read the copies in their place, for its
// -overlay flag. The files in the checkout stay as they are, so a test that
// reads its own directory finds what it always does.
func (m *marks) overlay(dir string, files map[string][]testFile) (string, error) {
	if err := os.Mkdir(dir, 0o700); err != nil {
		return "", err
	}
	replace := map[string]string{}
	for _, fs := range files {
		for _, f := range fs {
			if len(f.tests) == 0 {
				continue
			}
			sub := filepath.Join(dir, strconv.Itoa(len(replace)))
			if err := os.Mkdir(sub, 0o700); err != nil {
				return "", err
			}
			dst := filepath.Join(sub, filepath.Base(f.path))
			if err := os.WriteFile(dst, m.failing(f), 0o600); err != nil {
				return "", err
			}
			replace[f.path] = dst
		}
	}
	b, err := json.Marshal(map[string]any{"Replace": replace})
	if err != nil {
		return "", err
	}
	name := filepath.Join(dir, "overlay.json")
	return name, os.WriteFile(name, b, 0o600)
}

// failing is the source of f with each of its tests made to fail. Every line
// keeps its number.
//
// A test's cleanups run last to first, once its subtests are done too. So one
// that is there before the test does anything is its last step. An example
// has no way to fail but to print something else than it says, so it prints
// the mark first. go test then says what it printed after that, and what it
// should have (outputComment.holds).
//
// A test may call another, or run it as a subtest. It has one last step all
// the same, so a test fails only under its own name.
//
// A test may also start its own binary again to have a second process, and
// expect it to pass. Only the process that go test itself started has this
// value of -test.v, so only there do tests fail.
func (m *marks) failing(f testFile) []byte {
	type edit struct {
		at, drop int // where, and how many bytes to leave out there
		text     string
	}
	flags, format, calls, param := m.id+"flag", m.id+"fmt", m.id+"runtime", m.id+"t"
	imports := fmt.Sprintf("; import %s %q", flags, "flag")
	if slices.ContainsFunc(f.tests, func(t testFunc) bool { return t.example != nil }) {
		imports += fmt.Sprintf("; import %s %q", format, "fmt")
	}
	if slices.ContainsFunc(f.tests, func(t testFunc) bool { return t.example == nil }) {
		imports += fmt.Sprintf("; import %s %q", calls, "runtime")
	}
	var edits []edit
	for _, t := range f.tests {
		when, step := fmt.Sprintf("%s.Lookup(%q).Value.String() == %q", flags, "test.v", "test2json"), ""
		if t.example != nil {
			step = fmt.Sprintf("%s.Println(%q)", format, m.passed)
		} else {
			name := t.param
			switch name {
			case "":
				name = param
				edits = append(edits, edit{at: t.paramAt, text: name + " "})
			case "_":
				name = param
				edits = append(edits, edit{at: t.paramAt, drop: len("_"), text: name})
			}
			when += fmt.Sprintf(" && %s.Name() == %q", name, t.name)
			step = m.last(name, calls)
		}
		edits = append(edits, edit{at: t.body, text: fmt.Sprintf(" if %s { %s };", when, step)})
	}
	edits = append(edits, edit{at: f.clause, text: imports})
	slices.SortFunc(edits, func(a, b edit) int { return a.at - b.at })
	var out []byte
	from := 0
	for _, e := range edits {
		out = append(append(out, f.src[from:e.at]...), e.text...)
		from = e.at + e.drop
	}
	return append(out, f.src[from:]...)
}

// last is the statement that has the test with this *testing.T say how it
// went, and fail, as its last step. When a test panics, its cleanups run before
// the testing package says that it failed. So this one looks for the panic below
// itself: calls is the runtime package's name.
func (m *marks) last(t, calls string) string {
	panics := fmt.Sprintf("func() bool { at := make([]uintptr, %[2]d); in := %[1]s.CallersFrames(at[:%[1]s.Callers(0, at)]); "+
		"for { f, more := in.Next(); if f.Function == \"runtime.gopanic\" { return true }; if !more { return false } } }()", calls, panicDepth)
	return fmt.Sprintf("%[1]s.Cleanup(func() { switch { case %[1]s.Failed() || %[5]s: %[1]s.Log(%[2]q); case %[1]s.Skipped(): %[1]s.Log(%[3]q); default: %[1]s.Log(%[4]q) }; %[1]s.Fail() })",
		t, m.failed, m.skipped, m.passed, panics)
}

// panicDepth is how many calls up a test's last step looks for a panic. The
// testing package makes a few between them, and a few more for each other cleanup
// that panics.
const panicDepth = 256
