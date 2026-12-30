package problems

import (
	"bufio"
	"encoding/json"
	"io"
	"regexp"
	"slices"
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

// tail keeps the last lines of some output. A Go program that crashes says why, and then what
// each of its goroutines was at, which can be hundreds of lines. So where the last ones
// don't go back that far, half of what is kept is how the crash begins.
type tail struct {
	lines []string
	n     int      // how many there were in all
	crash []string // the first ones of a crash
	at    int      // how many came before those
}

// crashed finds the line that a Go program's crash begins with: what its runtime says, a
// panic that nothing recovered from, or a signal.
var crashed = regexp.MustCompile(`^(runtime|fatal error|panic|SIG[A-Z0-9]+): `)

func (t *tail) add(s string) {
	switch n := len(t.crash); {
	case n == 0 && crashed.MatchString(s):
		t.crash, t.at = []string{s}, t.n
	case n > 0 && n < keepLines/2:
		t.crash = append(t.crash, s)
	}
	t.n++
	t.lines = append(t.lines, s)
	if len(t.lines) > keepLines {
		t.lines = t.lines[len(t.lines)-keepLines:]
	}
}

func (t *tail) String() string {
	first, s := t.n-len(t.lines), strings.Join(t.lines, "")
	if len(t.crash) == 0 || t.at >= first && len(s) <= keepBytes {
		return lastBytes(s, keepBytes)
	}
	begins := strings.Join(t.crash, "")
	if len(begins) > keepBytes/2 {
		begins = begins[:keepBytes/2] + "…\n"
	}
	after := max(t.at+len(t.crash)-first, len(t.lines)-keepLines/2)
	if after > t.at+len(t.crash)-first {
		begins += "…\n"
	}
	return begins + lastBytes(strings.Join(t.lines[after:], ""), keepBytes/2)
}

// why is the line that says why the program crashed, or "" if it doesn't say that it did. For
// a map that two goroutines used at once it also says where, up to three calls deep.
func (t *tail) why() string {
	i := max(0, slices.IndexFunc(t.crash, func(s string) bool { return strings.HasPrefix(s, "fatal error: ") }))
	if i >= len(t.crash) {
		return ""
	}
	s := strings.TrimSpace(t.crash[i])
	s = s[:min(len(s), keepBytes/16)]
	if !strings.HasPrefix(s, "fatal error: concurrent ") {
		return s
	}
	// Two goroutines had one map. The runtime prints first where the one was that noticed.
	var at []string
	for _, line := range t.crash[i+1:] {
		if m := frame.FindStringSubmatch(line); m != nil && !strings.HasPrefix(m[1], "/usr/local/go/") && len(at) < 3 {
			at = append(at, m[1][:min(len(m[1]), keepBytes/32)])
		}
		if len(at) > 0 && strings.TrimSpace(line) == "" {
			break
		}
	}
	if len(at) == 0 {
		return s
	}
	return s + " at " + strings.Join(at, ", called from ")
}

// frame is the line of a goroutine's trace that says in which file it was.
var frame = regexp.MustCompile(`^\t(/\S+\.go:\d+)`)

// lastBytes cuts s to its last n bytes, if it has more.
func lastBytes(s string, n int) string {
	if len(s) > n {
		s = "…" + s[len(s)-n:]
	}
	return s
}

// headBytes bounds what is kept of how a test's output starts, which is more than
// anyone gets to see of it.
const headBytes = 4 * keepBytes

// head keeps the start of what a test printed, without what go test adds.
type head struct {
	strings.Builder
	cut bool // there was more
}

func (h *head) add(s string) {
	if framework.MatchString(s) {
		return
	}
	s = logged.ReplaceAllString(s, "")
	if room := headBytes - h.Len(); len(s) > room {
		s, h.cut = s[:room], true
	}
	h.WriteString(s)
}

// startBytes bounds what is kept of a test's output after its mark. That is what an
// example printed and what its comment says, each as long as a locked file can be.
const startBytes = 2*MaxTestFileBytes + keepBytes

// start keeps how some output starts, as it is.
type start struct{ strings.Builder }

func (s *start) add(line string) {
	s.WriteString(line[:min(len(line), startBytes-s.Len())])
}

// framework finds the lines that go test itself prints of a test, and logged what it puts
// before what the test logs.
var (
	framework = regexp.MustCompile(`^(=== (RUN|PAUSE|CONT|NAME|ATTR|ARTIFACTS) | *--- (PASS|FAIL|SKIP|BENCH): )`)
	logged    = regexp.MustCompile(`^ {4}[^\s:]+\.go:\d+: `)
)

type testRun struct {
	result  string // pass, fail, skip, or "" if it started and never ended
	elapsed float64
	output  tail
	// printed is how what it printed starts, its subtests' included.
	printed head
	// mark is the last of the run's marks that it printed, and after is what
	// came behind the first. Its output leaves those lines out.
	mark  string
	after start
	// itself says that a subtest was made to fail too, as Node's are.
	itself bool
}

type pkgRun struct {
	path   string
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
			p = &pkgRun{path: e.Package, tests: map[string]*testRun{}}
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
				// An example that calls another one has a mark in the middle.
				before, _, _ := strings.Cut(e.Output, w)
				t.after.add(before)
				t.mark = w
				continue
			}
			if t.mark != "" {
				t.after.add(e.Output)
			}
			if m != nil && strings.HasPrefix(strings.TrimLeft(e.Output, " "), "--- FAIL: ") {
				continue // every test fails in such a run
			}
			t.output.add(e.Output)
			for name := e.Test; ; {
				if in := p.tests[name]; in != nil {
					in.printed.add(e.Output)
				}
				i := strings.LastIndexByte(name, '/')
				if i < 0 {
					break
				}
				name = name[:i]
			}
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

// maxBuildError bounds the one error that is quoted of a build.
const maxBuildError = 300

// buildError is the first error of the build that failed p, with the lines that go
// put under it, or "" if p built.
func (r *goTestRun) buildError(p *pkgRun) string {
	if p == nil || r.builds[p.failedBuild] == nil {
		return ""
	}
	var first []string
	for line := range strings.Lines(r.builds[p.failedBuild].String()) {
		if len(first) > 0 && !strings.HasPrefix(line, "\t") {
			break
		}
		if s := oneLine(line); s != "" && !strings.HasPrefix(s, "#") { // that names the package
			first = append(first, s)
		}
	}
	return cutLine(strings.Join(first, " "), maxBuildError)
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

// crash is why the test binary crashed, as the output of the tests that it was at says, or
// "" if it doesn't.
func (p *pkgRun) crash() string {
	for _, name := range p.unfinished() {
		if why := p.tests[name].output.why(); why != "" {
			return why
		}
	}
	return ""
}

func related(name string, set map[string]bool) bool {
	for n := range set {
		if strings.HasPrefix(n, name+"/") || strings.HasPrefix(name, n+"/") {
			return true
		}
	}
	return false
}
