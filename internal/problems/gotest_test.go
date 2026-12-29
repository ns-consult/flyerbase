package problems

import (
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
)

// testdata/gotest.json is real `go test -json` output for a module with a
// failing, a skipped and a failing-subtest package (a), one that doesn't
// build (b), one whose init panics (c) and one whose init exits 0 under
// test (d).
func TestParseGoTest(t *testing.T) {
	f, err := os.Open("testdata/gotest.json")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	run, err := parseGoTest(f, nil)
	if err != nil {
		t.Fatal(err)
	}
	a := run.pkgs["example.com/gtj/a"]
	if a == nil || a.result != "fail" {
		t.Fatalf("package a = %+v", a)
	}
	for name, want := range map[string]string{
		"TestPass": "pass", "TestFail": "fail", "TestSkip": "skip",
		"TestSub": "fail", "TestSub/ok": "pass", "TestSub/bad": "fail",
	} {
		if got := a.tests[name]; got == nil || got.result != want {
			t.Errorf("a %s = %+v, want %s", name, got, want)
		}
	}
	if out := a.tests["TestFail"].output.String(); !strings.Contains(out, "want 3, got -1") {
		t.Errorf("TestFail output %q lacks the failure", out)
	}

	b := run.pkgs["example.com/gtj/b"]
	if b == nil || b.result != "fail" || b.failedBuild == "" {
		t.Fatalf("package b = %+v", b)
	}
	if out := run.builds[b.failedBuild]; out == nil || !strings.Contains(out.String(), "cannot use") {
		t.Errorf("build output for %q = %v", b.failedBuild, out)
	}

	c := run.pkgs["example.com/gtj/c"]
	if c == nil || c.result != "fail" || len(c.tests) != 0 || !strings.Contains(c.output.String(), "boom in init") {
		t.Fatalf("package c = %+v", c)
	}
	d := run.pkgs["example.com/gtj/d"]
	if d == nil || d.result != "pass" || len(d.tests) != 0 {
		t.Fatalf("package d = %+v", d)
	}
}

// When a test binary ends in the middle of a test, with status 0, go puts the
// package's own pass under that test's name. It isn't the test's.
func TestParseTestThatNeverEnded(t *testing.T) {
	const ran = `{"Action":"start","Package":"p"}` + "\n" + `{"Action":"run","Package":"p","Test":"TestA"}` + "\n"
	const passed = `{"Action":"pass","Package":"p","Test":"TestA","Elapsed":0.1}` + "\n"
	for name, c := range map[string]struct{ events, want string }{
		"nothing after it":  {ran + passed, ""},
		"the package after": {ran + passed + `{"Action":"pass","Package":"p"}` + "\n", "pass"},
		"output after":      {ran + passed + `{"Action":"output","Package":"p","Output":"more\n"}` + "\n", "pass"},
		"another after":     {ran + passed + `{"Action":"run","Package":"p","Test":"TestB"}` + "\n", "pass"},
	} {
		run, err := parseGoTest(strings.NewReader(c.events), nil)
		if err != nil || run.pkgs["p"].tests["TestA"].result != c.want {
			t.Errorf("%s: %+v, %v; want %q", name, run.pkgs["p"].tests["TestA"], err, c.want)
		}
	}
}

func TestOtherFailures(t *testing.T) {
	p := &pkgRun{tests: map[string]*testRun{
		"TestSub": {result: "fail"}, "TestSub/bad": {result: "fail"}, "TestSub/ok": {result: "pass"},
		"TestOther": {result: "fail"}, "TestFine": {result: "pass"},
	}}
	got := outcome{}.otherFailures(p, map[string]bool{"TestSub": true})
	if want := []string{"TestOther"}; !reflect.DeepEqual(got, want) {
		t.Errorf("must-pass TestSub: other failures %v, want %v", got, want)
	}
	got = outcome{}.otherFailures(p, map[string]bool{"TestSub/ok": true})
	if want := []string{"TestOther", "TestSub/bad"}; !reflect.DeepEqual(got, want) {
		t.Errorf("must-pass TestSub/ok: other failures %v, want %v", got, want)
	}
}

// The first error of a build comes on one line, with what go puts under it.
func TestBuildError(t *testing.T) {
	for name, c := range map[string]struct{ printed, want string }{
		"one of many": {"# m/calc [m/calc.test]\ncalc/add_test.go:6:5: undefined: Sum\ncalc/add_test.go:9:5: undefined: Add\n", "calc/add_test.go:6:5: undefined: Sum"},
		"with more under it": {"# m/calc\ncalc/add_test.go:6:9: not enough arguments in call to Add\n\thave (number)\n\twant (int, int)\ncalc/add_test.go:7:2: undefined: x\n",
			"calc/add_test.go:6:9: not enough arguments in call to Add have (number) want (int, int)"},
		"a circle": {"# m/calc\npackage m/calc\n\timports m/uses from add_test.go\n\timports m/calc from uses.go: import cycle not allowed in test\n",
			"package m/calc imports m/uses from add_test.go imports m/calc from uses.go: import cycle not allowed in test"},
		"vet's":      {"# m/calc\n# [m/calc]\ncalc/add_test.go:7:3: Fatal call has possible Printf formatting directive %d\n", "calc/add_test.go:7:3: Fatal call has possible Printf formatting directive %d"},
		"a long one": {"# m/calc\n" + strings.Repeat("x", 2*maxBuildError), strings.Repeat("x", maxBuildError-1) + "…"},
		"nothing":    {"", ""},
	} {
		run := &goTestRun{builds: map[string]*tail{"m/calc": {lines: []string{c.printed}}}}
		if got := run.buildError(&pkgRun{failedBuild: "m/calc"}); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
		if got := run.buildError(&pkgRun{}) + run.buildError(nil); got != "" {
			t.Errorf("a package that builds, or isn't there, has the error %q", got)
		}
	}
}

func TestTail(t *testing.T) {
	var tl tail
	for range keepLines + 10 {
		tl.add("line\n")
	}
	tl.add("last\n")
	if n := strings.Count(tl.String(), "\n"); n != keepLines {
		t.Errorf("kept %d lines, want %d", n, keepLines)
	}
	var big tail
	big.add(strings.Repeat("x", keepBytes*2) + "end\n")
	if s := big.String(); len(s) > keepBytes+len("…") || !strings.HasSuffix(s, "end\n") {
		t.Errorf("kept %d bytes ending %q", len(s), s[len(s)-5:])
	}
}

// How a crash begins is kept, however long its trace is, and what is left out between that and the
// last lines shows as such.
func TestTailCrash(t *testing.T) {
	// lines are n lines of a trace, from the one with that number on.
	lines := func(from, n int) string {
		var s strings.Builder
		for i := range n {
			fmt.Fprintf(&s, "\tline %d\n", from+i)
		}
		return s.String()
	}
	const why = "fatal error: out of memory\n"
	wide := strings.Repeat("x", keepBytes/8-1) + "\n"
	for name, c := range map[string]struct {
		said, kept, why string
	}{
		"nothing":                       {"", "", ""},
		"no crash":                      {"it says panic: at the bottom\n" + lines(0, 3), "it says panic: at the bottom\n" + lines(0, 3), ""},
		"a short trace":                 {lines(0, 3) + why + lines(0, 30), lines(0, 3) + why + lines(0, 30), "fatal error: out of memory"},
		"as much as is kept":            {lines(0, 9) + why + lines(0, 39), why + lines(0, 39), "fatal error: out of memory"},
		"one line more":                 {lines(0, 9) + why + lines(0, 40), why + lines(0, 19) + "…\n" + lines(20, 20), "fatal error: out of memory"},
		"a long trace":                  {why + lines(0, 300), why + lines(0, 19) + "…\n" + lines(280, 20), "fatal error: out of memory"},
		"the runtime says more":         {"runtime: out of memory: 4 GB\n" + why + lines(0, 300), "runtime: out of memory: 4 GB\n" + why + lines(0, 18) + "…\n" + lines(280, 20), "fatal error: out of memory"},
		"a panic":                       {"panic: no such thing\n" + lines(0, 300), "panic: no such thing\n" + lines(0, 19) + "…\n" + lines(280, 20), "panic: no such thing"},
		"a signal":                      {"SIGXFSZ: file size limit exceeded\n" + lines(0, 1), "SIGXFSZ: file size limit exceeded\n" + lines(0, 1), "SIGXFSZ: file size limit exceeded"},
		"a second crash":                {"panic: one\n" + lines(0, 30) + "panic: two\n" + lines(0, 30), "panic: one\n" + lines(0, 19) + "…\n" + lines(10, 20), "panic: one"},
		"a short trace with wide lines": {lines(0, 3) + why + strings.Repeat(wide, 10), why + strings.Repeat(wide, 4)[:keepBytes/2-len(why)] + "…\n", "fatal error: out of memory"},
		"a long why":                    {"panic: " + strings.Repeat("x", 3000) + "\n", "panic: " + strings.Repeat("x", 3000) + "\n", "panic: " + strings.Repeat("x", keepBytes/16-len("panic: "))},
		"a longer one than is kept":     {"panic: " + strings.Repeat("x", keepBytes) + "\n", "panic: " + strings.Repeat("x", keepBytes/2-len("panic: ")) + "…\n", "panic: " + strings.Repeat("x", keepBytes/16-len("panic: "))},
	} {
		var tl tail
		for l := range strings.Lines(c.said) {
			tl.add(l)
		}
		if got := tl.String(); got != c.kept {
			t.Errorf("%s: kept\n%s\nwant\n%s", name, got, c.kept)
		}
		if got := tl.why(); got != c.why {
			t.Errorf("%s: it crashed because of %q, want %q", name, got, c.why)
		}
	}
}

// Where a map was that two goroutines used at once is what a chance crash leaves to go by.
func TestTailCrashWhere(t *testing.T) {
	const (
		why   = "fatal error: concurrent map read and map write"
		maps  = "internal/runtime/maps.fatal({0x1, 0x2})\n\t/usr/local/go/src/runtime/panic.go:1181 +0x18\n"
		calls = "example.com/m/calc.add(...)\n\t/work/src/calc/add.go:7\nexample.com/m/calc.TestAdd(0xc0001)\n\t/work/src/calc/add_test.go:12 +0x5a\n"
		third = "testing.tRunner(0xc0001)\n\t/usr/local/go/src/testing/testing.go:2036 +0xf4\n"
	)
	for name, c := range map[string]struct{ said, want string }{
		"in a function of ours": {
			why + "\n\ngoroutine 7 [running]:\n" + maps + calls + third + "\ngoroutine 8 [select]:\nm.g()\n\t/work/src/calc/other.go:3 +0x1\n",
			why + " at /work/src/calc/add.go:7, called from /work/src/calc/add_test.go:12",
		},
		"three calls at most": {
			why + "\n\ngoroutine 7 [running]:\n" + maps + calls + calls,
			why + " at /work/src/calc/add.go:7, called from /work/src/calc/add_test.go:12, called from /work/src/calc/add.go:7",
		},
		"only Go's own":   {why + "\n\ngoroutine 7 [running]:\n" + maps + third, why},
		"no trace":        {why + "\n", why},
		"another problem": {"fatal error: out of memory\n\ngoroutine 7 [running]:\n" + maps + calls, "fatal error: out of memory"},
	} {
		var tl tail
		for l := range strings.Lines(c.said) {
			tl.add(l)
		}
		if got := tl.why(); got != c.want {
			t.Errorf("%s: it crashed because of %q, want %q", name, got, c.want)
		}
	}
}

func TestIsTestName(t *testing.T) {
	for name, want := range map[string]bool{
		"Test": true, "TestAdd": true, "Test_add": true, "Test1": true, "Testify": false, "Add": false,
	} {
		if got := isTestName(name, "Test"); got != want {
			t.Errorf("isTestName(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestModulePath(t *testing.T) {
	for in, want := range map[string]string{
		"module example.com/m\n\ngo 1.22\n":          "example.com/m",
		"// comment\nmodule \"example.com/q\"\n":     "example.com/q",
		"module example.com/c // trailing comment\n": "example.com/c",
		"modules are fun\nmodule example.com/r\n":    "example.com/r",
	} {
		if got := modulePath([]byte(in)); got != want {
			t.Errorf("modulePath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseRaw(t *testing.T) {
	raw := ":000000 100644 0000000 1111111 A\x00calc/new.go\x00" +
		":100644 000000 2222222 0000000 D\x00calc/old.go\x00" +
		":000000 120000 0000000 3333333 A\x00calc/link\x00" +
		":160000 160000 4444444 5555555 M\x00vendor/sub\x00"
	got, err := parseRaw([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	want := []Change{
		{Path: "calc/new.go", Status: "A", Mode: "100644", oldMode: "000000"},
		{Path: "calc/old.go", Status: "D", oldMode: "100644"},
		{Path: "calc/link", Status: "A", Mode: "120000", oldMode: "000000"},
		{Path: "vendor/sub", Status: "M", Mode: "160000", oldMode: "160000"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("parseRaw = %+v, want %+v", got, want)
	}
	if _, err := parseRaw([]byte(":garbage\x00x\x00")); err == nil {
		t.Error("parseRaw accepted a malformed line")
	}
}
