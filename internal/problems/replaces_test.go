package problems

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// doorTest is a test file of the repository's own.
const doorTest = `package calc

import "testing"

func TestDoorOpensAtNine(t *testing.T) { opens(t, 9) }

// It shuts for lunch.
func TestDoorShutsAtNoon(t *testing.T) { opens(t, 13) }

func opens(t *testing.T, hour int) { t.Helper() }
`

// What a spec check says of a file whose place a locked one takes.
func TestReplacedFindings(t *testing.T) {
	t.Parallel()
	const p = "calc/door_test.go"
	without := strings.Replace(doorTest, "\n// It shuts for lunch.\nfunc TestDoorShutsAtNoon(t *testing.T) { opens(t, 13) }\n", "", 1)
	lunch := &Dropped{Tests: []string{"TestDoorShutsAtNoon"}, Why: "It stays open for lunch."}
	const (
		giveName = "Give yours a name that nothing has yet. If the task changes what that file checks, start from it and keep the rest of it, " +
			"add replaces: beside its path, and flyerbase problems pin puts the hash there of the one that it takes the place of."
		putBack = "Put back what is there now. If the task takes away what it checks, name the test in drops beside the file's path, and say why."
		noDrops = "Leave out of drops what stays, and what isn't there."
		seeGone = "See that nothing which it checks has to stay. Whoever approves the change reads this too."
		seeAll  = "See that it checks all that the repository's checks now, but for what the task changes."
	)
	finding := func(kind string, blocks bool, detail, fix string) Finding {
		return Finding{Kind: kind, Blocks: blocks, Subject: p, Detail: detail, Fix: fix}
	}
	for name, c := range map[string]struct {
		was    repoFile
		now    string
		says   string // the file that the spec says is there
		drops  *Dropped
		beside map[string]string // other locked files
		want   []Finding
	}{
		"unsaid": {was: repoFile{content: []byte(doorTest)}, now: lockedAdd, want: []Finding{finding(FindTakesPlace, true,
			p+" would take the place of a file that the repository has, with TestDoorOpensAtNine, TestDoorShutsAtNoon in it. Whatever is in that one would go away.", giveName)}},
		"unsaid, of a file without tests": {was: repoFile{content: []byte("package calc\n")}, now: lockedAdd, want: []Finding{finding(FindTakesPlace, true,
			p+" would take the place of a file that the repository has. Whatever is in that one would go away.", giveName)}},
		"another one is there": {was: repoFile{content: []byte(doorTest)}, now: doorTest + "\n", says: without, drops: lunch, want: []Finding{finding(FindTakesPlace, true,
			"The repository's "+p+" has changed since this version was written to take its place, and that would go away.",
			"Start from the one that the repository has now, and run flyerbase problems pin again.")}},
		"none is there": {was: repoFile{gone: true}, now: doorTest, says: doorTest, want: []Finding{finding(FindTakesPlace, true,
			"The spec has "+p+" take the place of a file, and the repository has none there.", "Leave out replaces. If the file is somewhere else now, lock it there.")}},
		"a directory is there": {was: repoFile{other: true}, now: doorTest, want: []Finding{finding(FindTakesPlace, true,
			"The repository has a directory or a link at "+p+".", "Give yours a path of its own.")}},

		"a comment more": {was: repoFile{content: []byte(doorTest)}, says: doorTest, now: strings.Replace(doorTest, "// It shuts for lunch.", "// It shuts for lunch,\n// and opens at one.", 1)},
		"one test more":  {was: repoFile{content: []byte(doorTest)}, says: doorTest, now: doorTest + "\nfunc TestDoorOpensAtOne(t *testing.T) { opens(t, 13) }\n"},
		"in another file of the task's": {was: repoFile{content: []byte(doorTest)}, says: doorTest, now: without,
			beside: map[string]string{"calc/lunch_test.go": "package calc\n\nimport \"testing\"\n\nfunc TestDoorShutsAtNoon(t *testing.T) { opens(t, 13) }\n"}},
		"in another directory": {was: repoFile{content: []byte(doorTest)}, says: doorTest, now: without,
			beside: map[string]string{"report/lunch_test.go": "package report\n\nimport \"testing\"\n\nfunc TestDoorShutsAtNoon(t *testing.T) {}\n"},
			want:   []Finding{finding(FindDropsTests, true, "The repository's "+p+" has TestDoorShutsAtNoon, and no locked file does: with this version it goes away.", putBack)}},
		"none of its tests": {was: repoFile{content: []byte(doorTest)}, says: doorTest, now: lockedAdd, want: []Finding{
			finding(FindDropsTests, true, "The repository's "+p+" has TestDoorOpensAtNine, TestDoorShutsAtNoon, and no locked file does: with this version they go away.", putBack),
			finding(FindChangesTests, false, "This version changes opens in the repository's "+p+".", seeAll)}},
		"one goes, and it says why": {was: repoFile{content: []byte(doorTest)}, says: doorTest, now: without, drops: lunch, want: []Finding{
			finding(FindDropsTests, false, "TestDoorShutsAtNoon of "+p+" goes away with this task. It stays open for lunch.", seeGone)}},
		"both go, and it says why": {was: repoFile{content: []byte(doorTest)}, says: doorTest, now: "package calc\n",
			drops: &Dropped{Tests: []string{"TestDoorShutsAtNoon", "TestDoorOpensAtNine"}, Why: "It has no door."}, want: []Finding{
				finding(FindDropsTests, false, "TestDoorOpensAtNine, TestDoorShutsAtNoon of "+p+" go away with this task. It has no door.", seeGone),
				finding(FindChangesTests, false, "This version changes opens in the repository's "+p+".", seeAll)}},
		"one goes, and it says nothing of the other": {was: repoFile{content: []byte(doorTest)}, says: doorTest, now: "package calc\n", drops: lunch, want: []Finding{
			finding(FindDropsTests, true, "The repository's "+p+" has TestDoorOpensAtNine, and no locked file does: with this version it goes away.", putBack),
			finding(FindDropsTests, false, "TestDoorShutsAtNoon of "+p+" goes away with this task. It stays open for lunch.", seeGone),
			finding(FindChangesTests, false, "This version changes opens in the repository's "+p+".", seeAll)}},
		"it says that more go": {was: repoFile{content: []byte(doorTest)}, says: doorTest, now: without,
			drops: &Dropped{Tests: []string{"TestDoorOpensAtNine", "TestDoorShutsAtNoon", "TestDoorSqueaks"}, Why: "It has no door."}, want: []Finding{
				finding(FindDropsTests, true, "The spec says that TestDoorOpensAtNine, TestDoorSqueaks of "+p+" go away, and that isn't so.", noDrops),
				finding(FindDropsTests, false, "TestDoorShutsAtNoon of "+p+" goes away with this task. It has no door.", seeGone)}},
		"it says that one goes, and it stays": {was: repoFile{content: []byte(doorTest)}, says: doorTest, now: doorTest + "\nvar shut = 12\n", drops: lunch, want: []Finding{
			finding(FindDropsTests, true, "The spec says that TestDoorShutsAtNoon of "+p+" goes away, and that isn't so.", noDrops)}},
		"one checks something else": {was: repoFile{content: []byte(doorTest)}, says: doorTest, now: strings.Replace(doorTest, "opens(t, 13)", "opens(t, 12)", 1), want: []Finding{
			finding(FindChangesTests, false, "This version changes TestDoorShutsAtNoon in the repository's "+p+".", seeAll)}},
		"built elsewhere only": {was: repoFile{content: []byte(doorTest)}, says: doorTest, now: "//go:build plan9\n\n" + doorTest, want: []Finding{
			finding(FindChangesTests, false, "This version changes //go:build in the repository's "+p+".", seeAll)}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := replaced{LockedFile: LockedFile{Path: p, Drops: c.drops}, now: []byte(c.now), was: c.was}
			if c.says != "" {
				r.Replaces = sum(c.says)
			}
			spec, locked := Loaded{}, [][]byte{r.now}
			spec.Spec.Tests.Files = []LockedFile{r.LockedFile}
			for at, content := range c.beside {
				spec.Spec.Tests.Files, locked = append(spec.Spec.Tests.Files, LockedFile{Path: at}), append(locked, []byte(content))
			}
			if got := r.findings(spec.declared(locked)); !reflect.DeepEqual(got, c.want) {
				t.Errorf("found\n%+v\nwant\n%+v", got, c.want)
			}
		})
	}

	// What isn't Go that go test builds has no tests to name.
	for _, at := range []string{"calc/testdata/door_test.go", "calc/testdata/door.golden", "calc/door.txt"} {
		r := replaced{LockedFile: LockedFile{Path: at, Replaces: sum(doorTest)}, now: []byte(without), was: repoFile{content: []byte(doorTest)}}
		want := []Finding{{Kind: FindChangesTests, Subject: at, Detail: "This version changes the repository's " + at + ".",
			Fix: "See that the tests which read it go on checking what they do now, but for what the task changes."}}
		if got := r.findings(nil); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: found %+v", at, got)
		}
	}
}

// Two declarations are the same unless they do something else.
func TestDeclarations(t *testing.T) {
	t.Parallel()
	const src = `// Package calc.
//go:build linux && !race

package calc

import "testing"

type shop struct{ open bool }

func (s *shop) opens() bool { return s.open }

var (
	one, two = 1, 2
	_        = shop{}
)

const three = 3

func init() { one++ }

func init() { two++ }

func ExampleAdd() {
	// This adds.
	println(Add(1, 2))
	// Output:
	// 3
}
`
	want := map[string]string{
		"//go:build":   "//go:build linux && !race",
		"shop":         "shop struct { open bool }",
		"* shop.opens": "func ( s * shop ) opens ( ) bool { return s . open }",
		"one":          "one , two = 1 , 2",
		"two":          "one , two = 1 , 2",
		"_":            "_ = shop { }",
		"three":        "three = 3",
		"init":         "func init ( ) { one ++ } func init ( ) { two ++ }",
		"ExampleAdd":   "func ExampleAdd ( ) { println ( Add ( 1 , 2 ) ) ; // Output: // 3 }",
	}
	got := declarations("calc/add_test.go", []byte(src))
	if !reflect.DeepEqual(got, want) {
		t.Errorf("declares\n%q\nwant\n%q", got, want)
	}
	if tests := testsOf(got); !slices.Equal(tests, []string{"ExampleAdd"}) {
		t.Errorf("its tests are %q", tests)
	}
	again := strings.NewReplacer("// This adds.", "// It adds.", "{ one++ }", "{\n\tone++\n}", "three = 3", "three  =  3 // of them", "Add(1, 2)", "Add(1,\n\t\t2,\n\t)").Replace(src)
	if got := declarations("calc/add_test.go", []byte(again)); !reflect.DeepEqual(got, want) {
		t.Errorf("laid out anew, it declares\n%q\nwant\n%q", got, want)
	}
	for name, src := range map[string]string{"calc/add_test.go": "package calc\n\nfunc {\n", "calc/testdata/add_test.go": src, "testdata/add_test.go": src, "calc/add.c": src} {
		if got := declarations(name, []byte(src)); got != nil {
			t.Errorf("%s declares %q", name, got)
		}
	}
	for name, is := range map[string]bool{"TestAdd": true, "Test": true, "TestMain": true, "Test_add": true, "FuzzAdd": true, "ExampleAdd": true, "Example": true,
		"BenchmarkAdd": true, "Testadd": false, "testAdd": false, "Add": false, "TestAdd/zero": false, "Test Add": false, "": false} {
		if isTest(name) != is {
			t.Errorf("isTest(%q) = %t", name, !is)
		}
	}
}

// A spec that would take one of the repository's own test files away can't be locked
// unless it says so, and why. One that says it can.
func TestSpecCheckKeepsTheRepositorysTests(t *testing.T) {
	t.Parallel()
	both := strings.Replace(lockedAdd, "package calc\n\nimport \"testing\"\n", calcTest, 1)
	why := &Dropped{Tests: []string{"TestSub"}, Why: "Nobody subtracts any more."}
	for name, c := range map[string]struct {
		at, locked, replaces string
		drops                *Dropped
		want                 []string
		lockable             bool
		fix                  string // a part of what the first finding says to do
	}{
		"unsaid":                 {locked: lockedAdd, want: []string{"takes-a-place! calc/calc_test.go", "no-fakes "}, fix: "add replaces: beside its path"},
		"without a word on them": {locked: lockedAdd, replaces: calcTest, want: []string{"drops-tests! calc/calc_test.go", "no-fakes "}, fix: "name the test in drops"},
		"with them":              {locked: both, replaces: calcTest, want: []string{"no-fakes "}, lockable: true},
		"with a reason":          {locked: lockedAdd, replaces: calcTest, drops: why, want: []string{"no-fakes ", "drops-tests calc/calc_test.go"}, lockable: true},
		"where there is nothing": {at: "calc/add_test.go", locked: lockedAdd, replaces: calcTest, want: []string{"takes-a-place! calc/add_test.go", "no-fakes "}, fix: "Leave out replaces."},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			task := mappedTask()
			task.Spec.Tests.Files = []LockedFile{{Path: firstOf(c.at, "calc/calc_test.go"), Source: "calc_test.go", SHA256: sum(c.locked), Drops: c.drops}}
			if c.replaces != "" {
				task.Spec.Tests.Files[0].Replaces = sum(c.replaces)
			}
			card := newFixture(t, task, map[string]string{"calc_test.go": c.locked}).specCheck(SpecInput{Runs: 1})
			if got := kinds(card); !slices.Equal(got, c.want) || card.Lockable != c.lockable {
				t.Fatalf("lockable %t with %q, want %t with %q", card.Lockable, got, c.lockable, c.want)
			}
			if fix := card.Findings[0].Fix; !strings.Contains(fix, c.fix) {
				t.Errorf("to mend the first: %q, want %q in it", fix, c.fix)
			}
		})
	}
}

// Only a file can be one that a locked file takes the place of, not what a link says or
// a directory lists, nor nothing at all.
func TestFileAt(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	git(t, repo, "init", "-q")
	writeFiles(t, repo, map[string]string{"a/door_test.go": doorTest, "a/run.sh": "exit\n", "a/empty": "", "a/[b]": "1", "a/b": "2"})
	if err := errors.Join(os.Chmod(filepath.Join(repo, "a/run.sh"), 0o755), os.Symlink("door_test.go", filepath.Join(repo, "a/link_test.go"))); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-q", "-m", "all kinds")
	for at, want := range map[string]repoFile{
		"a/door_test.go": {content: []byte(doorTest)},
		"a/run.sh":       {content: []byte("exit\n")},
		"a/empty":        {},
		"a/[b]":          {content: []byte("1")},
		"a/link_test.go": {other: true},
		"a":              {other: true},
		"a/none_test.go": {gone: true},
	} {
		got, err := Checker{}.fileAt(t.Context(), repo, "HEAD", at)
		if err != nil || string(got.content) != string(want.content) || got.gone != want.gone || got.other != want.other {
			t.Errorf("%s is %+v, %v; want %+v", at, got, err, want)
		}
		if r := (replaced{LockedFile: LockedFile{Path: at, Replaces: sum(string(want.content))}, was: got}); r.seen() != (!want.gone && !want.other) {
			t.Errorf("%s counts as the file that the spec's writer found: %t", at, r.seen())
		}
	}
}
