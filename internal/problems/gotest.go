package problems

import (
	"bufio"
	"encoding/json"
	"io"
	"sort"
	"strings"
)

// keepLines and keepBytes bound the output kept per test or package: the
// tail, where a failure usually explains itself.
const (
	keepLines = 40
	keepBytes = 4096
)

// event is one line of `go test -json` (see go doc cmd/test2json). Build
// output comes as its own events keyed by ImportPath.
type event struct {
	Action      string
	Package     string
	ImportPath  string
	Test        string
	Elapsed     float64
	Output      string
	FailedBuild string
}

// tail keeps the last lines of some output.
type tail struct{ lines []string }

func (t *tail) add(s string) {
	t.lines = append(t.lines, s)
	if len(t.lines) > keepLines {
		t.lines = t.lines[len(t.lines)-keepLines:]
	}
}

func (t *tail) String() string {
	s := strings.Join(t.lines, "")
	if len(s) > keepBytes {
		s = "…" + s[len(s)-keepBytes:]
	}
	return s
}

type testRun struct {
	result  string // pass, fail, skip, or "" if it started and never ended
	elapsed float64
	output  tail
	// mark is the last of the run's marks that it printed. Its output
	// leaves those lines out.
	mark string
}

type pkgRun struct {
	result string // pass, fail, skip, or "" if it never finished
	// failedBuild names the build that failed, such as "example.com/m/x
	// [example.com/m/x.test]": the key of its output in goTestRun.builds.
	failedBuild string
	// timedOut is set when the test binary hit go test's -timeout.
	timedOut bool
	tests    map[string]*testRun
	output   tail
}

// goTestRun is a whole `go test -json` run: packages by import path, and
// the output of failed builds by build name.
type goTestRun struct {
	pkgs   map[string]*pkgRun
	builds map[string]*tail
}

// parseGoTest reads `go test -json` output. m are the marks that the run's
// tests print, if they do.
func parseGoTest(r io.Reader, m *marks) (*goTestRun, error) {
	run := &goTestRun{pkgs: map[string]*pkgRun{}, builds: map[string]*tail{}}
	// last are the packages whose last event so far is a test's result.
	last := map[*pkgRun]*testRun{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 8<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var e event
		if json.Unmarshal(line, &e) != nil {
			continue
		}
		if e.Package == "" {
			if e.ImportPath != "" && e.Action == "build-output" {
				b := run.builds[e.ImportPath]
				if b == nil {
					b = &tail{}
					run.builds[e.ImportPath] = b
				}
				b.add(e.Output)
			}
			continue
		}
		p := run.pkgs[e.Package]
		if p == nil {
			p = &pkgRun{tests: map[string]*testRun{}}
			run.pkgs[e.Package] = p
		}
		if e.Action == "output" && strings.HasPrefix(e.Output, "panic: test timed out after ") {
			p.timedOut = true
		}
		delete(last, p)
		if e.Test == "" {
			switch e.Action {
			case "output":
				p.output.add(e.Output)
			case "pass", "fail", "skip":
				p.result = e.Action
				if e.FailedBuild != "" {
					p.failedBuild = e.FailedBuild
				}
			}
			continue
		}
		t := p.tests[e.Test]
		if t == nil {
			t = &testRun{}
			p.tests[e.Test] = t
		}
		switch e.Action {
		case "output":
			if w := m.in(e.Output); w != "" {
				t.mark = w
				continue
			}
			if m != nil && strings.HasPrefix(strings.TrimLeft(e.Output, " "), "--- FAIL: ") {
				continue // every test fails in such a run
			}
			t.output.add(e.Output)
		case "pass", "fail", "skip":
			t.result, t.elapsed = e.Action, e.Elapsed
			last[p] = t
		}
	}
	// A test binary that ends in the middle of a test, with status 0, has
	// go name that test in the package's own pass. The test has no result.
	for p, t := range last {
		if p.result == "" {
			t.result = ""
		}
	}
	return run, sc.Err()
}

// buildOutput is what go printed of the build that failed p, after a colon, or
// "" if it printed nothing.
func (r *goTestRun) buildOutput(p *pkgRun) string {
	if b := r.builds[p.failedBuild]; b != nil {
		return ": " + strings.TrimSpace(b.String())
	}
	return ""
}

// otherFailures lists the failed tests in p that aren't in except, nor a
// parent or subtest of one: a failing subtest fails its parent too, and
// both are that one test's failure.
func (p *pkgRun) otherFailures(except map[string]bool) []string {
	var out []string
	for name, t := range p.tests {
		if t.result == "fail" && !except[name] && !related(name, except) {
			out = append(out, name)
		}
	}
	return out
}

// skipped lists, sorted, the tests and subtests that skipped.
func (p *pkgRun) skipped() []string {
	var out []string
	if p != nil {
		for name, t := range p.tests {
			if t.result == "skip" {
				out = append(out, name)
			}
		}
	}
	sort.Strings(out)
	return out
}

// unfinished lists the tests that started and never reported a result,
// such as the one running when the binary timed out.
func (p *pkgRun) unfinished() []string {
	var out []string
	for name, t := range p.tests {
		if t.result == "" {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func related(name string, set map[string]bool) bool {
	for n := range set {
		if strings.HasPrefix(n, name+"/") || strings.HasPrefix(name, n+"/") {
			return true
		}
	}
	return false
}
