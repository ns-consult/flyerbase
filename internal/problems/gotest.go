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

func parseGoTest(r io.Reader) (*goTestRun, error) {
	run := &goTestRun{pkgs: map[string]*pkgRun{}, builds: map[string]*tail{}}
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
			t.output.add(e.Output)
		case "pass", "fail", "skip":
			t.result, t.elapsed = e.Action, e.Elapsed
		}
	}
	return run, sc.Err()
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
