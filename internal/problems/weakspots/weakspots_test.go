package weakspots

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ns-consult/flyerbase/api/v1alpha1"
	"github.com/ns-consult/flyerbase/internal/problems"

	"sigs.k8s.io/yaml"
)

var update = flag.Bool("update", false, "write the golden files")

// The shop is a small module whose bills forget how many of an item there
// are. A task asks for that. The fix is in Make, and what is around it has
// something for each kind of finding.
const (
	shopGo = `package shop

import "time"

// Item is something to buy.
type Item struct {
	Name  string
	Price int
	Count int
	Gift  *Gift
}

// Gift is what an item is wrapped in.
type Gift struct{ Paper string }

// Bill is what some items cost.
type Bill struct {
	Text   string
	Pieces int
	Due    time.Duration
}

// Make adds up what the items cost.
func Make(items []Item, currency string) Bill {
	if len(items) == 0 {
		return Bill{Text: "nothing"}
	}
	sum := total(items, func(i Item) int {
		return i.Price
	})
	b := Bill{Text: text(sum, currency), Due: 30}
	keep(&b)
	return b
}

// total adds up a number of each entry.
func total[T any](list []T, of func(T) int) int {
	n := 0
	for _, x := range list {
		n += of(x)
	}
	return n
}
`
	textGo = `package shop

import (
	"fmt"
	"os"

	"example.com/shop/money"
)

// last are the bills made so far.
var last []Bill

// text is a sum as people read it, with a space between thousands.
func text(sum int, currency string) string {
	if currency == "" {
		currency = money.Default()
	}
	s := ""
	for sum >= 1000 {
		s = fmt.Sprintf(" %03d", sum%1000) + s
		sum /= 1000
	}
	return fmt.Sprintf("%d%s %s", sum, s, currency)
}

// keep remembers a bill.
func keep(b *Bill) {
	last = append(last, *b)
	save(b.Text)
}

// save writes a bill to a file, if there is one.
func save(line string) {
	if name := os.Getenv("SHOP_FILE"); name != "" {
		_ = os.WriteFile(name, []byte(line), 0o600)
	}
}
`
	moneyGo = `package money

// Default is the currency when nobody says one.
func Default() string { return "EUR" }
`
	// The shop's other tests notice more than the task's own: another
	// currency, and what happens without one.
	shopTest = `package shop

import "testing"

func TestCurrency(t *testing.T) {
	for currency, want := range map[string]string{"": "3 EUR", "USD": "3 USD"} {
		if got := Make([]Item{{Name: "Tea", Price: 3, Count: 1}}, currency).Text; got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
	if got := Make(nil, "USD").Text; got != "nothing" {
		t.Error(got)
	}
}

func TestBills(t *testing.T) { t.Skip("needs a database") }
`
	lockedTest = `package shop

import (
	"math/rand"
	"testing"
)

func name() string {
	b := make([]byte, 8)
	for i := range b {
		b[i] = byte('a' + rand.Intn(26))
	}
	return string(b)
}

func TestCounts(t *testing.T) {
	for _, n := range []int{2, 700} {
		b := Make([]Item{{Name: name(), Price: 2, Count: n}, {Name: name(), Price: 1, Count: 1}}, "EUR")
		if want := text(2*n+1, "EUR"); b.Text != want {
			t.Errorf("%s, want %s", b.Text, want)
		}
	}
}
`
)

// The right fix counts the pieces too, which no test asks for, and has a
// guard that no test gets to.
func fixShop(dir string, t *testing.T) {
	change(t, filepath.Join(dir, "shop.go"),
		"		return i.Price\n	})\n	b := ", "		return i.Price * i.Count\n	})\n	pieces := total(items, func(i Item) int { return i.Count })\n	if pieces < 0 {\n		return Bill{}\n	}\n	b := ",
		"Due: 30}", "Due: 30, Pieces: pieces}")
}

// fixture is the shop's repository and a task about it.
type fixture struct {
	t    *testing.T
	repo string
	spec problems.Loaded
}

func newFixture(t *testing.T, locked string, edit func(*problems.TaskSpec), more map[string]string) *fixture {
	t.Helper()
	repo, dir := t.TempDir(), t.TempDir()
	files := map[string]string{
		"go.mod":         "module example.com/shop\n\ngo 1.22\n",
		"shop.go":        shopGo,
		"text.go":        textGo,
		"shop_test.go":   shopTest,
		"money/money.go": moneyGo,
	}
	maps.Copy(files, more)
	write(t, repo, files)
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "-A"}, {"commit", "-q", "-m", "base"}} {
		git(t, repo, args...)
	}
	sum := sha256.Sum256([]byte(locked))
	task := problems.Task{
		TypeMeta: v1alpha1.TypeMeta{APIVersion: problems.APIVersion, Kind: problems.Kind},
		Metadata: v1alpha1.ObjectMeta{Name: "count-items"},
		Spec: problems.TaskSpec{
			Problem:        "shop",
			AllowedPaths:   []string{"**"},
			ProtectedPaths: []string{"money/**"},
			Timeout:        "5s",
			Tests: problems.Tests{
				Files:    []problems.LockedFile{{Path: "count_test.go", Source: "count_test.go", SHA256: hex.EncodeToString(sum[:])}},
				MustPass: []problems.PackageTests{{Package: ".", Tests: []string{"TestCounts"}}},
			},
		},
	}
	if edit != nil {
		edit(&task.Spec)
	}
	b, err := yaml.Marshal(task)
	if err != nil {
		t.Fatal(err)
	}
	write(t, dir, map[string]string{"task.yaml": string(b), "count_test.go": locked})
	spec, err := problems.Load(filepath.Join(dir, "task.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{t: t, repo: repo, spec: spec}
}

// fix is the change that edit makes, as a git diff.
func (f *fixture) fix(name string, edit func(dir string, t *testing.T)) Fix {
	f.t.Helper()
	dir := filepath.Join(f.t.TempDir(), "work")
	git(f.t, f.repo, "clone", "-q", f.repo, dir)
	edit(dir, f.t)
	git(f.t, dir, "add", "-A")
	return Fix{Name: name, Patch: []byte(git(f.t, dir, "diff", "--cached", "--binary"))}
}

func (f *fixture) finder(said *[]string) Finder {
	return Finder{Checker: problems.Checker{TempDir: f.t.TempDir()}, Progress: func(s string) {
		if said != nil {
			*said = append(*said, s)
		}
	}}
}

func write(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// change replaces pieces of a file, each of which has to be there once.
func change(t *testing.T, file string, oldnew ...string) {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for i := 0; i < len(oldnew); i += 2 {
		if strings.Count(s, oldnew[i]) != 1 {
			t.Fatalf("%s has %q %d times", file, oldnew[i], strings.Count(s, oldnew[i]))
		}
		s = strings.Replace(s, oldnew[i], oldnew[i+1], 1)
	}
	if err := os.WriteFile(file, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "commit.gpgsign=false", "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, stderr.String())
	}
	return string(out)
}

// golden compares a text with a file in testdata.
func golden(t *testing.T, name, got string) {
	t.Helper()
	file := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(file, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("%s has\n%s\nand this is\n%s", file, want, got)
	}
}

// The whole of it, from a right fix to what people read.
func TestFind(t *testing.T) {
	f := newFixture(t, lockedTest, nil, nil)
	var said []string
	finder := f.finder(&said)
	r, err := finder.Find(context.Background(), Input{Spec: f.spec, Repo: f.repo, Fixes: []Fix{f.fix("right.diff", fixShop)}, Mistakes: true})
	if err != nil {
		t.Fatal(err)
	}
	head := strings.TrimSpace(git(t, f.repo, "rev-parse", "HEAD"))
	if r.Task != "count-items" || r.Problem != "shop" || r.Spec != f.spec.SHA256 || r.Base != head || !r.Accepted() || r.Coverage == nil {
		t.Errorf("%+v", r)
	}
	r.Spec, r.Base = strings.Repeat("5", 64), strings.Repeat("b", 40)
	golden(t, "summary.txt", r.Summary())
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "report.json", string(b)+"\n")
	golden(t, "said.txt", strings.Join(said, "\n")+"\n")

	// Nothing is left behind, and the repository is as it was.
	if left, err := os.ReadDir(finder.TempDir); err != nil || len(left) > 0 {
		t.Errorf("left %v, %v", left, err)
	}
	if trees := git(t, f.repo, "worktree", "list"); strings.Count(trees, "\n") != 1 {
		t.Errorf("worktrees:\n%s", trees)
	}
	if status := git(t, f.repo, "status", "--porcelain"); status != "" {
		t.Errorf("status:\n%s", status)
	}
	if !slices.ContainsFunc(r.Same, func(s Same) bool { return s.Unset }) {
		t.Error("nothing is never set")
	}
}

// Every right fix has to pass. One that doesn't is named with the gate and
// the test, and then the tests come first.
func TestFindTooStrict(t *testing.T) {
	const strict = `package shop

import "testing"

func TestCounts(t *testing.T) {
	if n := total([]Item{{Price: 2, Count: 3}}, func(i Item) int { return i.Price * i.Count }); n != 6 {
		t.Error(n)
	}
	if b := Make([]Item{{Name: "Tea", Price: 2, Count: 3}}, "EUR"); b.Text != "6 EUR" {
		t.Error(b.Text)
	}
}
`
	f := newFixture(t, strict, nil, nil)
	right := f.fix("right.diff", fixShop)
	// Just as right, but without the helper that the test calls by itself.
	other := f.fix("other.diff", func(dir string, t *testing.T) {
		change(t, filepath.Join(dir, "shop.go"),
			"	sum := total(items, func(i Item) int {\n		return i.Price\n	})\n", "	sum := 0\n	for _, i := range items {\n		sum += i.Price * i.Count\n	}\n",
			"// total adds up a number of each entry.\nfunc total[T any](list []T, of func(T) int) int {\n	n := 0\n	for _, x := range list {\n		n += of(x)\n	}\n	return n\n}\n", "")
	})
	r, err := f.finder(nil).Find(context.Background(), Input{Spec: f.spec, Repo: f.repo, Fixes: []Fix{right, other}, Mistakes: true})
	if err != nil {
		t.Fatal(err)
	}
	if r.Accepted() || !r.Fixes[0].Passed || r.Fixes[1].Passed || r.Fixes[1].Gate != problems.GateMustPass || !strings.Contains(r.Fixes[1].Detail, "TestCounts") ||
		r.Coverage != nil || r.NotRun != nil || r.Same != nil || r.Mistakes != nil || r.Tried != 0 {
		t.Errorf("%+v", r)
	}
	r.Spec, r.Base = strings.Repeat("5", 64), strings.Repeat("b", 40)
	golden(t, "strict.txt", r.Summary())
}

// The installed go is too old to load any module here, but finds a newer one,
// as each go since 1.21 does.
func TestFindPicksItsGo(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in for an older go is a shell script")
	}
	newer, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(t.TempDir(), "go")
	if err := os.WriteFile(old, []byte(`#!/bin/sh
case "$1 $GOTOOLCHAIN" in
"env local") "`+newer+`" "$@" | sed 's/"GOVERSION": ".*"/"GOVERSION": "go1.21.0"/' ;;
"env "*) exec "`+newer+`" "$@" ;;
*) echo "go: go.mod requires go >= 1.22 (running go 1.21.0; GOTOOLCHAIN=$GOTOOLCHAIN)" >&2; exit 1 ;;
esac
`), 0o700); err != nil { //nolint:gosec // a program
		t.Fatal(err)
	}
	t.Setenv("GOTOOLCHAIN", "auto")
	f := newFixture(t, lockedTest, nil, nil)
	finder := f.finder(nil)
	finder.Go = old
	r, err := finder.Find(t.Context(), Input{Spec: f.spec, Repo: f.repo, Fixes: []Fix{f.fix("right.diff", fixShop)}})
	if err != nil || !r.Accepted() || len(r.Same) == 0 {
		t.Fatalf("%+v, %v", r, err)
	}
}

// A change of a table is no change of a function, but it can matter to each
// one in the file. A test that fails with a note of what it does, and a
// package that ends early, don't count.
func TestFindInATable(t *testing.T) {
	const table = `package shop

// rates are what a parcel costs, by zone.
var rates = map[string]int{
	"home": 4,
	"far":  9,
}

// Send is what it costs to send a parcel.
func Send(zone string, heavy bool) int {
	cost := rates[zone]
	if heavy {
		cost *= 2
	}
	return cost
}

// Zones is how many zones there are.
func Zones() int { return len(rates) }
`
	const fussy = `package fussy

import (
	"os"
	"testing"

	"example.com/shop"
)

func TestMain(m *testing.M) {
	if os.Getenv("FLYERBASE_WEAKSPOTS_DIR") != "" {
		os.Exit(1)
	}
	m.Run()
}

func TestSend(t *testing.T) {
	if shop.Send("far", true) != 18 {
		t.Fail()
	}
}
`
	const noted = `package shop

import (
	"os"
	"testing"
)

func TestNoted(t *testing.T) {
	if os.Getenv("FLYERBASE_WEAKSPOTS_DIR") != "" || Send("far", true) != 18 {
		t.Fail()
	}
}

func TestZones(t *testing.T) {
	if Zones() < 2 {
		t.Fail()
	}
}
`
	const locked = `package shop

import "testing"

func TestCounts(t *testing.T) {
	if c := Send("sea", false); c != 7 {
		t.Error(c)
	}
}
`
	f := newFixture(t, locked, func(s *problems.TaskSpec) { s.Tests.KeepPassing = []string{"./..."} },
		map[string]string{"send.go": table, "send_test.go": noted, "fussy/fussy_test.go": fussy, "fussy/doc.go": "// Package fussy is.\npackage fussy\n"})
	var said []string
	r, err := f.finder(&said).Find(context.Background(), Input{Spec: f.spec, Repo: f.repo, Mistakes: true, Fixes: []Fix{f.fix("right.diff", func(dir string, t *testing.T) {
		change(t, filepath.Join(dir, "send.go"), "	\"far\":  9,\n", "	\"far\":  9,\n	\"sea\":  7,\n")
	})}})
	if err != nil {
		t.Fatal(err)
	}
	r.Spec, r.Base = strings.Repeat("5", 64), strings.Repeat("b", 40)
	golden(t, "table.txt", r.Summary())
	golden(t, "table-said.txt", strings.Join(said, "\n")+"\n")
}

// What it can't look at is an error, not a report without findings.
func TestFindCant(t *testing.T) {
	const reads = `package shop

import (
	"os"
	"testing"
)

func TestCounts(t *testing.T) {
	if b, _ := os.ReadFile("rates.txt"); string(b) != "sea 7\n" {
		t.Error(string(b))
	}
}
`
	f := newFixture(t, reads, nil, nil)
	text := f.fix("text.diff", func(dir string, t *testing.T) { write(t, dir, map[string]string{"rates.txt": "sea 7\n"}) })
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, c := range []struct {
		name string
		ctx  context.Context
		in   Input
		want string
	}{
		{"no fix", context.Background(), Input{}, "there is no right fix"},
		{"an unknown base", context.Background(), Input{Base: "nowhere", Fixes: []Fix{text}}, "text.diff: "},
		{"no code", context.Background(), Input{Fixes: []Fix{text}}, "the fix changes no Go code besides tests"},
		{"stopped", canceled, Input{Fixes: []Fix{text}}, "canceled"},
	} {
		c.in.Spec, c.in.Repo = f.spec, f.repo
		finder := f.finder(nil)
		if r, err := finder.Find(c.ctx, c.in); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %+v, %v, want %q", c.name, r, err, c.want)
		}
		if left, err := os.ReadDir(finder.TempDir); err != nil || len(left) > 0 {
			t.Errorf("%s: left %v, %v", c.name, left, err)
		}
	}
}
