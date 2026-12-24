package problems

import (
	"os"
	"reflect"
	"sort"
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
	got := p.otherFailures(map[string]bool{"TestSub": true})
	sort.Strings(got)
	if want := []string{"TestOther"}; !reflect.DeepEqual(got, want) {
		t.Errorf("must-pass TestSub: other failures %v, want %v", got, want)
	}
	got = p.otherFailures(map[string]bool{"TestSub/ok": true})
	sort.Strings(got)
	if want := []string{"TestOther", "TestSub/bad"}; !reflect.DeepEqual(got, want) {
		t.Errorf("must-pass TestSub/ok: other failures %v, want %v", got, want)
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
