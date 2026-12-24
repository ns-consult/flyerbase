package weakspots

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// kinds has a function for each way that a variable comes into scope. The
// fix changes the lines with "changed" in them.
const kindsGo = `package kinds

import "errors"

type box[T any] struct{ in []T }

func (b *box[T]) put(v T, _ int) (err error) {
	b.in = append(b.in, v) // changed
	return nil
}

func untouched(a int) int { return a }

func scopes(list []string, m map[string]int, ch chan int) (n int, err error) {
	first, _ := 1, 2
	var second, third = 3, 4
	for i, s := range list {
		if v, ok := m[s]; ok && v > i {
			n += v // changed
		} else if w := v + 1; w > 0 {
			n -= w // changed
		}
	}
	for i := 0; i < first; i++ {
		n++ // changed
	}
	switch k := second; {
	case k > 0:
		l := k
		n += l // changed
	default:
		n = 0
	}
	switch x := any(third).(type) {
	case int:
		n += x // changed
	}
	select {
	case got := <-ch:
		n += got // changed
	default:
	}
outer:
	for {
		{
			inner := 1
			n += inner // changed
		}
		break outer
	}
	each := func(a, b int) {
		c := a + b
		n += c // changed
	}
	each(first, second)
	if n > 3 { // changed
		err = errors.New("three")
	}
	return n, err // changed
}

var table = map[string]func(int) int{
	"one": func(a int) int { return a + 1 }, // changed
}
`

// linesWith are the numbers of the lines that have a text in them.
func linesWith(src, what string) map[int]bool {
	out := map[int]bool{}
	for i, l := range strings.Split(src, "\n") {
		if strings.Contains(l, what) {
			out[i+1] = true
		}
	}
	return out
}

// Before each statement that the fix changes, all variables that it can use
// are noted, and none that it can't. The code still builds, and each line
// keeps its number.
func TestWatched(t *testing.T) {
	s, err := parse("kinds.go", []byte(kindsGo))
	if err != nil {
		t.Fatal(err)
	}
	got := string(s.watched("example.com/kinds", linesWith(kindsGo, "// changed")))
	builds(t, got)
	if strings.Count(got, "\n") != strings.Count(kindsGo, "\n") {
		t.Errorf("%d lines, not %d", strings.Count(got, "\n"), strings.Count(kindsGo, "\n"))
	}
	// Shorter, to be read: "see(a, b)" for a note of a and b.
	short := regexp.MustCompile(` flyerbaseweakspots\.See\("kinds\.go\\t([^\\]*)\\t(\w+)", &\w+\);`).ReplaceAllString(got, " see($1 $2)")
	golden(t, "watched.txt", strings.ReplaceAll(short, "\t", "    "))

	if got := s.watched("example.com/kinds", map[int]bool{12: true}); !strings.Contains(string(got), `go\tuntouched\ta`) || strings.Contains(string(got), `go\tscopes`) {
		t.Errorf("a change of another function gives\n%s", got)
	}
	if got := s.watched("example.com/kinds", linesWith(kindsGo, "type box")); got != nil {
		t.Errorf("a change outside of functions gives\n%s", got)
	}
}

// builds builds a file in a module with the probe.
func builds(t *testing.T, src string) {
	t.Helper()
	dir := t.TempDir()
	write(t, dir, map[string]string{
		"go.mod":                   "module example.com/kinds\n\ngo 1.22\n",
		"kinds.go":                 src,
		probePackage + "/probe.go": string(probeSource),
	})
	w := &workspace{work: dir, env: os.Environ()}
	if out, err := w.goRun(t.Context(), "build", "-o", os.DevNull, "./..."); err != nil {
		t.Fatalf("%v\n%s\n%s", err, out, src)
	}
}
