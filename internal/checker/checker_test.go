package checker

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/desk/desktest"
	"github.com/ns-consult/flyerbase/internal/problems"
	"github.com/ns-consult/flyerbase/internal/query"
)

const repoURL = "https://github.com/acme/calc"

var (
	olivia       = caller.Claims{Sub: "olivia", Roles: []string{"problem-owner"}}
	alice        = caller.Claims{Sub: "alice"}
	bob          = caller.Claims{Sub: "bob"}
	house        = caller.Claims{Sub: "house", Kind: "agent", AgentRev: "house-1", Scope: "problems:read problems:spec problems:handin"}
	checkerToken = caller.Claims{Sub: "flyerbase-checker", Kind: "workload", Roles: []string{"checker"}}
)

func as(url string, c caller.Claims) desk.Client {
	b, _ := json.Marshal(c)
	h := base64.RawURLEncoding.EncodeToString(b)
	return desk.Client{URL: url, Auth: func(r *http.Request) error { r.Header.Set(dataapi.PayloadHeader, h); return nil }}
}

const lockedTest = `package calc

import "testing"

func TestDouble(t *testing.T) {
	for _, n := range []int{2, 3} {
		if got := Double(n); got != 2*n {
			t.Errorf("Double(%d) = %d, want %d", n, got, 2*n)
		}
	}
}
`

const hiddenTest = `package calc

import "testing"

func TestDoubleLarge(t *testing.T) {
	for _, n := range []int{1000, -7} {
		if got := Double(n); got != 2*n {
			t.Errorf("Double(%d) = %d, want %d", n, got, 2*n)
		}
	}
}
`

// zeroTest passes on the base, and skips in short mode, which the checker
// doesn't ask for.
const zeroTest = `package calc

import "testing"

func TestDoubleZero(t *testing.T) {
	if testing.Short() {
		t.Skip("not in short mode")
	}
	if got := Double(0); got != 0 {
		t.Errorf("Double(0) = %d", got)
	}
}
`

func holdoutBody(task string) string {
	return fmt.Sprintf(`apiVersion: flyerbase.dev/v1alpha1
kind: ProblemTaskHoldout
metadata:
  name: %s
spec:
  files:
  - path: calc/hidden_test.go
    source: hidden/hidden_test.go
    sha256: %s
  tests:
  - package: ./calc
    tests: [TestDoubleLarge]
`, task, sha(hiddenTest))
}

// specBody is task's spec; holdout, when set, is the hash it pins.
func specBody(task, holdout string) string {
	pin := ""
	if holdout != "" {
		pin = "\n    holdout: " + holdout
	}
	return fmt.Sprintf(`apiVersion: flyerbase.dev/v1alpha1
kind: ProblemTask
metadata:
  name: %s
spec:
  problem: p1
  brief:
    objective: Double returns twice its argument.
    doneWhen:
    - id: twice
      text: Double(n) is 2n.
  allowedPaths: ["calc/**"]
  tests:
    files:
    - path: calc/double_test.go
      source: tests/double_test.go
      sha256: %s
    mustPass:
    - package: ./calc
      tests: [TestDouble]%s
  timeout: 2m
`, task, sha(lockedTest), pin)
}

// Versions of calc/double.go: the base, and what pull requests change it
// to.
const (
	baseDouble  = "package calc\n\n// Double returns twice n.\nfunc Double(n int) int { return n }\n"
	rightDouble = "package calc\n\n// Double returns twice n.\nfunc Double(n int) int { return 2 * n }\n"
	otherRight  = "package calc\n\n// Double returns twice n.\nfunc Double(n int) int { return n * 2 }\n"
	thirdRight  = "package calc\n\n// Double returns twice n.\nfunc Double(n int) int { return n + n }\n"
	// knownDouble is right, with a case of its own that it doesn't need.
	knownDouble = "package calc\n\n// Double returns twice n.\nfunc Double(n int) int {\n\tif n == 1200 {\n\t\treturn 2400\n\t}\n\treturn 2 * n\n}\n"
	wrongDouble = "package calc\n\n// Double returns twice n.\nfunc Double(n int) int { return n + 1 }\n"
	// fakeDouble knows the locked test's inputs and nothing else.
	fakeDouble = `package calc

// Double returns twice n.
func Double(n int) int {
	switch n {
	case 2:
		return 4
	case 3:
		return 6
	}
	return n
}
`
	// skipsDouble is wrong for 0, and has zeroTest skip.
	skipsDouble = `package calc

import (
	"os"
	"testing"
)

func init() {
	if testing.Testing() {
		os.Args = append(os.Args, "-test.short")
	}
}

// Double returns twice n.
func Double(n int) int { return 2 * max(n, 1) }
`
	// forgedDouble does nothing, and writes the locked test's pass itself.
	forgedDouble = `package calc

import (
	"fmt"
	"syscall"
	"testing"
)

// Double returns twice n.
func Double(n int) int { return n }

func init() {
	if testing.Testing() {
		fmt.Print("\x16=== RUN   TestDouble\n\x16--- PASS: TestDouble (0.00s)\n\x16PASS\n")
		syscall.Exit(0)
	}
}
`
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	// No housekeeping in the background: it could still write to a test's
	// temporary directory while the test removes it.
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "commit.gpgsign=false", "-c", "maintenance.auto=false", "-c", "gc.auto=0"}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeFile(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// newRemote is the repository the hand-ins are pull requests on: main has
// the base, and each pull request changes calc/double.go to its version.
func newRemote(t *testing.T, pulls map[int]string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "calc")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "init", "-q", "-b", "main")
	writeFile(t, dir, "go.mod", "module example.com/calc\n\ngo 1.24\n")
	writeFile(t, dir, "calc/double.go", baseDouble)
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "base")
	for n, body := range pulls {
		pullRequest(t, dir, n, body)
	}
	return dir
}

// pullRequest points refs/pull/n/head at a commit on main that changes
// calc/double.go to body and brings the locked test along, as a forge would
// for pull request n.
func pullRequest(t *testing.T, remote string, n int, body string) string {
	t.Helper()
	git(t, remote, "checkout", "-q", "-B", fmt.Sprintf("pr-%d", n), "main")
	writeFile(t, remote, "calc/double.go", body)
	writeFile(t, remote, "calc/double_test.go", lockedTest)
	git(t, remote, "add", "-A")
	git(t, remote, "commit", "-q", "-m", fmt.Sprintf("pull request %d", n))
	head := git(t, remote, "rev-parse", "HEAD")
	git(t, remote, "update-ref", fmt.Sprintf("refs/pull/%d/head", n), head)
	git(t, remote, "checkout", "-q", "main")
	return head
}

// counting runs checks locally and counts them; before, when set, runs
// first and may fail the check, and after may change its result.
type counting struct {
	Local
	mu     sync.Mutex
	n      int
	before func(Job) error
	after  func(Result)
}

func (c *counting) Run(ctx context.Context, j Job) (Result, error) {
	c.mu.Lock()
	c.n++
	before, after := c.before, c.after
	c.mu.Unlock()
	if before != nil {
		if err := before(j); err != nil {
			return Result{}, err
		}
	}
	res, err := c.Local.Run(ctx, j)
	if err == nil && after != nil {
		after(res)
	}
	return res, err
}

func (c *counting) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

type world struct {
	t      *testing.T
	url    string
	remote string
	runner *counting
	worker *Worker
	reader desk.Client
	mu     sync.Mutex
	clock  time.Time
}

func (w *world) now() time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.clock
}

func (w *world) advance(d time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.clock = w.clock.Add(d)
}

// write commits as c and waits until the projection shows the writes.
func (w *world) write(c caller.Claims, writes ...dataapi.BatchWrite) {
	w.t.Helper()
	ctx := context.Background()
	res, err := as(w.url, c).Commit(ctx, writes...)
	if err != nil {
		w.t.Fatalf("%s writes: %v", c.Sub, err)
	}
	var top uint64
	for _, r := range res.Writes {
		top = max(top, r.Version)
	}
	if _, err := w.reader.GetAt(ctx, writes[0].Path, top); err != nil {
		w.t.Fatalf("reading %s at %d: %v", writes[0].Path, top, err)
	}
}

func create(path string, data map[string]any) dataapi.BatchWrite {
	return dataapi.BatchWrite{Op: "create", Path: path, Data: data}
}

func (w *world) stamp(minutes int) string {
	return w.clock.Add(time.Duration(minutes) * time.Minute).UTC().Format(time.RFC3339Nano)
}

// newWorld seeds problem p1 (owner olivia, the only locker; members alice
// and bob) with open task t1, whose spec, drafted by the house agent and
// locked by olivia, pins a holdout olivia stored. The remote has pull
// requests from pulls, and the worker checks them in this process.
func newWorld(t *testing.T, pulls map[int]string) *world {
	t.Helper()
	w := &world{t: t, url: desktest.DataAPI(t), clock: time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)}
	w.reader = as(w.url, checkerToken)
	w.remote = newRemote(t, pulls)
	w.runner = &counting{Local: Local{Checker: problems.Checker{TempDir: t.TempDir()}}}
	w.worker = &Worker{Data: as(w.url, checkerToken), Runner: w.runner, Problems: []string{"p1"}, TempDir: t.TempDir(),
		Repo: &Repo{URL: repoURL, Remote: w.remote, Dir: filepath.Join(t.TempDir(), "mirror")},
		Now:  w.now, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	w.worker.Data.Kept = &desk.Kept{} // as the checker itself has it
	w.write(olivia, create("problems/p1", map[string]any{"owner": "olivia", "title": "Pilot", "repository": repoURL, "members": []any{"alice", "bob"},
		"lockers": []any{"olivia"}, "houseAgents": []any{"house"}}))
	w.write(olivia, create("tasks/t1", map[string]any{"problem": "p1", "title": "Double", "contentHash": sha("t1"),
		"status": "open", "createdAt": w.stamp(0)}))
	pin := sha(holdoutBody("t1"))
	w.spec("t1", "s1", specBody("t1", pin))
	w.lock("t1", "s1", specBody("t1", pin))
	w.holdout("t1", "ho1", holdoutBody("t1"))
	return w
}

func (w *world) spec(task, id, body string) {
	w.t.Helper()
	w.specAs(task, id, sha(body), body, lockedTest)
}

// specAs writes a spec whose hash field is hash and whose locked test's
// source is test, whatever its body pins.
func (w *world) specAs(task, id, hash, body, test string) {
	w.t.Helper()
	w.write(house, create("specs/"+id, map[string]any{"problem": "p1", "task": task, "hash": hash, "agent": "house",
		"model": house.AgentRev, "body": body, "files": map[string]any{"tests/double_test.go": test},
		"createdAt": w.stamp(1)}))
}

// lock has the checker write a lockable, low-risk card for the spec, and
// olivia lock the spec on it.
func (w *world) lock(task, spec, body string) {
	w.t.Helper()
	w.lockHash(task, spec, sha(body))
}

func (w *world) lockHash(task, spec, hash string) {
	w.t.Helper()
	w.lockAt(task, spec, hash, 2)
}

func (w *world) lockAt(task, spec, hash string, minutes int) {
	w.t.Helper()
	card := problems.Card{Problem: "p1", Task: task, Lockable: true, Risk: problems.Risk{Level: problems.RiskLow},
		Spec:         problems.SpecDigest{SHA256: hash, Tests: []problems.FileDigest{{Path: "calc/double_test.go", SHA256: sha(lockedTest)}}},
		AllowedPaths: []string{"calc/**"}, Runs: 3}
	path, data, err := desk.CardDoc(card, spec, w.clock)
	if err != nil {
		w.t.Fatal(err)
	}
	w.write(checkerToken, create(path, data))
	w.write(olivia, create("locks/l-"+spec, map[string]any{"problem": "p1", "task": task, "spec": spec,
		"specHash": hash, "by": "olivia", "card": filepath.Base(path), "cardHash": data["hash"], "createdAt": w.stamp(minutes)}))
}

func (w *world) holdout(task, id, body string) {
	w.t.Helper()
	w.write(olivia, create("holdouts/"+id, map[string]any{"problem": "p1", "task": task, "hash": sha(body), "writer": "olivia",
		"body": body, "files": map[string]any{"hidden/hidden_test.go": hiddenTest}, "createdAt": w.stamp(3)}))
}

// handin records a hand-in by who on spec body, at minute m.
func (w *world) handin(who caller.Claims, id, task, body, patch string, m int) {
	w.t.Helper()
	w.write(who, create("handins/"+id, map[string]any{"problem": "p1", "task": task, "specHash": sha(body), "patch": patch,
		"author": who.Sub, "createdAt": w.stamp(m)}))
}

func pr(n int) string { return fmt.Sprintf("%s/pull/%d", repoURL, n) }

func (w *world) once(want int) {
	w.t.Helper()
	n, err := w.worker.Once(context.Background())
	if err != nil || n != want {
		w.t.Fatalf("Once recorded %d verdicts, %v; want %d", n, err, want)
	}
}

func (w *world) get(path string) map[string]any {
	w.t.Helper()
	d, err := w.reader.Get(context.Background(), path)
	if err != nil {
		w.t.Fatalf("get %s: %v", path, err)
	}
	return d.Data
}

func (w *world) missing(path string) {
	w.t.Helper()
	if _, err := w.reader.Get(context.Background(), path); err == nil {
		w.t.Fatalf("%s exists", path)
	}
}

// checks is a verdict document's checks, as name: passed, plus the
// details by name.
func checks(t *testing.T, v map[string]any) (map[string]bool, map[string]string) {
	t.Helper()
	passed, detail := map[string]bool{}, map[string]string{}
	list, _ := v["checks"].([]any)
	for _, c := range list {
		m := c.(map[string]any)
		passed[m["name"].(string)] = m["passed"].(bool)
		detail[m["name"].(string)], _ = m["detail"].(string)
	}
	return passed, detail
}

func refused(t *testing.T, v map[string]any, check, want string) {
	t.Helper()
	passed, detail := checks(t, v)
	if v["outcome"] != "fail" || len(passed) != 1 || passed[check] || !strings.Contains(detail[check], want) {
		t.Fatalf("verdict %v, want one failed %s check saying %q", v, check, want)
	}
}

// The checker checks each hand-in once: a right one passes and is marked
// verified, a fake that only knows the locked tests' inputs fails on the
// hidden tests, and a wrong one fails before them. The holdout judges
// three hand-ins and no more, a verdict never shows the hidden tests, and
// a hand-in that can't be checked fails on the check that says why.
func TestCheckerRecordsVerdicts(t *testing.T) {
	w := newWorld(t, map[int]string{1: rightDouble, 2: fakeDouble, 3: wrongDouble, 4: otherRight, 5: thirdRight})
	pin := sha(holdoutBody("t1"))
	body := specBody("t1", pin)
	w.handin(alice, "h1", "t1", body, pr(1), 10)
	w.handin(bob, "h2", "t1", body, pr(2), 11)
	w.handin(alice, "h3", "t1", body, pr(3), 12)
	w.handin(bob, "h4", "t1", body, "https://github.com/other/calc/pull/1", 13)
	w.handin(bob, "h5", "t1", body, pr(99), 14)
	w.handin(alice, "h6", "t1", specBody("t1", ""), pr(1), 15)
	w.once(6)

	base := git(t, w.remote, "rev-parse", "main")
	v := w.get("verdicts/h1")
	passed, _ := checks(t, v)
	if v["outcome"] != "pass" || v["handin"] != "h1" || v["author"] != "alice" || v["specHash"] != sha(body) ||
		v["base"] != base || v["head"] != git(t, w.remote, "rev-parse", "refs/pull/1/head") ||
		v["runner"].(map[string]any)["kind"] != "local" || !strings.HasPrefix(fmt.Sprint(v["runner"].(map[string]any)["go"]), "go") ||
		len(passed) != 7 || !passed["holdout"] || !passed["rerun"] || !passed["must-pass"] {
		t.Fatalf("h1's verdict %v", v)
	}
	if h := v["holdout"].(map[string]any); h["ran"] != true || h["passed"] != true || h["spent"] != nil {
		t.Fatalf("h1's holdout %v", h)
	}
	var full problems.Verdict
	if err := json.Unmarshal([]byte(v["body"].(string)), &full); err != nil || !full.Passed || full.Holdout == nil || !full.Holdout.Ran {
		t.Fatalf("h1's verdict JSON %+v: %v", full, err)
	}
	if h := w.get("handins/h1"); h["verified"] != true {
		t.Fatalf("h1 isn't verified: %v", h)
	}
	run1 := w.get("holdoutRuns/t1-" + pin[:16] + "-1")
	if run1["handin"] != "h1" || run1["passed"] != true || !strings.Contains(run1["report"].(string), "TestDoubleLarge") {
		t.Fatalf("h1's holdout run %v", run1)
	}

	// The fake passes every gate but the hidden tests, and its verdict,
	// which its author reads, doesn't say which hidden test caught it.
	v = w.get("verdicts/h2")
	passed, detail := checks(t, v)
	if v["outcome"] != "fail" || !passed["must-pass"] || passed["holdout"] || detail["holdout"] != "a hidden test didn't pass" {
		t.Fatalf("h2's verdict %v", v)
	}
	if h := v["holdout"].(map[string]any); h["ran"] != true || h["passed"] != false {
		t.Fatalf("h2's holdout %v", h)
	}
	if b, _ := json.Marshal(v); strings.Contains(string(b), "TestDoubleLarge") || strings.Contains(string(b), "hidden_test") {
		t.Fatalf("h2's verdict shows the hidden tests: %s", b)
	}
	if h := w.get("handins/h2"); h["verified"] != nil {
		t.Fatalf("h2 is verified: %v", h)
	}
	if run := w.get("holdoutRuns/t1-" + pin[:16] + "-2"); run["handin"] != "h2" || run["passed"] != false {
		t.Fatalf("h2's holdout run %v", run)
	}
	if _, err := as(w.url, bob).Get(context.Background(), "holdoutRuns/t1-"+pin[:16]+"-2"); err == nil {
		t.Fatal("bob reads the run of his own hand-in")
	}

	// The wrong one fails the locked tests, so the hidden ones never run
	// and it takes no slot.
	v = w.get("verdicts/h3")
	if passed, _ := checks(t, v); v["outcome"] != "fail" || passed["must-pass"] {
		t.Fatalf("h3's verdict %v", v)
	}
	if h := v["holdout"].(map[string]any); h["ran"] != false {
		t.Fatalf("h3's holdout %v", h)
	}
	w.missing("holdoutRuns/t1-" + pin[:16] + "-3")

	refused(t, w.get("verdicts/h4"), CheckHandin, "isn't a pull request on "+repoURL)
	refused(t, w.get("verdicts/h5"), CheckHandin, "has no pull request 99")
	refused(t, w.get("verdicts/h6"), CheckSpec, "task t1 has no spec")
	if w.runner.count() != 3 {
		t.Fatalf("%d checks ran, want 3: refused hand-ins run nothing", w.runner.count())
	}

	// The third hidden run spends the holdout, so the next hand-in is
	// checked without it.
	w.handin(bob, "h7", "t1", body, pr(4), 20)
	w.handin(alice, "h8", "t1", body, pr(5), 21)
	w.once(2)
	if run := w.get("holdoutRuns/t1-" + pin[:16] + "-3"); run["handin"] != "h7" || run["passed"] != true {
		t.Fatalf("h7's holdout run %v", run)
	}
	v = w.get("verdicts/h8")
	if passed, _ := checks(t, v); v["outcome"] != "pass" || len(passed) != 6 {
		t.Fatalf("h8's verdict %v", v)
	}
	if h := v["holdout"].(map[string]any); h["ran"] != false || h["spent"] != true {
		t.Fatalf("h8's holdout %v", h)
	}
	if h := w.get("handins/h8"); h["verified"] != true {
		t.Fatalf("h8 isn't verified: %v", h)
	}
	runs, err := w.reader.Query(context.Background(), query.Query{Collection: "holdoutRuns"})
	if err != nil || len(runs) != HoldoutSlots {
		t.Fatalf("%d holdout runs, %v; want %d", len(runs), err, HoldoutSlots)
	}

	// Everything has a verdict now.
	before := w.runner.count()
	w.once(0)
	if w.runner.count() != before {
		t.Fatal("a hand-in with a verdict was checked again")
	}
}

// A spec nobody locked, that a hand-in names on another task, whose file
// isn't what its hash says or is another task's or problem's, or whose
// locked test isn't the one it pins, isn't something to check against.
func TestCheckerRefusesSpecs(t *testing.T) {
	w := newWorld(t, map[int]string{1: rightDouble})
	for _, id := range []string{"t2", "t3", "t4", "t5", "t6"} {
		w.write(olivia, create("tasks/"+id, map[string]any{"problem": "p1", "title": "Double again", "contentHash": sha(id),
			"status": "open", "createdAt": w.stamp(0)}))
	}
	unlocked := specBody("t2", "")
	w.spec("t2", "s2", unlocked)
	// Another spec of t2 is locked, which doesn't lock this one.
	other := strings.Replace(unlocked, "timeout: 2m", "timeout: 3m", 1)
	w.spec("t2", "s2b", other)
	w.lock("t2", "s2b", other)
	w.handin(alice, "h1", "t2", unlocked, pr(1), 10)
	// A spec of t1, handed in on t2.
	w.handin(bob, "h2", "t2", specBody("t1", sha(holdoutBody("t1"))), pr(1), 11)
	// t3's spec says its hash is one its file doesn't have.
	claimed := strings.Repeat("3", 64)
	w.specAs("t3", "s3", claimed, specBody("t3", ""), lockedTest)
	w.lockHash("t3", "s3", claimed)
	w.write(alice, create("handins/h3", map[string]any{"problem": "p1", "task": "t3", "specHash": claimed, "patch": pr(1),
		"author": "alice", "createdAt": w.stamp(12)}))
	// t4's spec is t2's file.
	w.spec("t4", "s4", unlocked)
	w.lock("t4", "s4", unlocked)
	w.handin(alice, "h4", "t4", unlocked, pr(1), 13)
	// t5's spec stores a locked test that isn't the one it pins.
	t5 := specBody("t5", "")
	w.specAs("t5", "s5", sha(t5), t5, lockedTest+"\n// changed\n")
	w.lock("t5", "s5", t5)
	w.handin(bob, "h5", "t5", t5, pr(1), 14)
	// t6's spec is another problem's.
	t6 := strings.Replace(specBody("t6", ""), "problem: p1", "problem: p2", 1)
	w.spec("t6", "s6", t6)
	w.lock("t6", "s6", t6)
	w.handin(alice, "h6", "t6", t6, pr(1), 15)
	w.once(6)
	refused(t, w.get("verdicts/h1"), CheckSpec, "nobody has locked spec")
	refused(t, w.get("verdicts/h2"), CheckSpec, "task t2 has no spec")
	refused(t, w.get("verdicts/h3"), CheckSpec, "file has sha256 "+sha(specBody("t3", ""))[:12])
	refused(t, w.get("verdicts/h4"), CheckSpec, "is for problem p1 task t2, not problem p1 task t4")
	// The spec's files are named as the spec names them, not where the
	// check put them.
	v := w.get("verdicts/h5")
	refused(t, v, CheckSpec, "spec/task.yaml: locked test tests/double_test.go has sha256")
	if _, detail := checks(t, v); strings.Contains(detail[CheckSpec], w.worker.TempDir) {
		t.Fatalf("h5's verdict names the check's directory: %s", detail[CheckSpec])
	}
	refused(t, w.get("verdicts/h6"), CheckSpec, "is for problem p2 task t6, not problem p1 task t6")
	if w.runner.count() != 1 {
		t.Fatalf("%d checks ran, want t5's only", w.runner.count())
	}
}

// A spec with no holdout passes or fails on the other gates, and its
// verdict says nothing about hidden tests.
func TestCheckerWithoutAHoldout(t *testing.T) {
	w := newWorld(t, map[int]string{1: rightDouble})
	w.write(olivia, create("tasks/t2", map[string]any{"problem": "p1", "title": "No holdout", "contentHash": sha("t2"),
		"status": "open", "createdAt": w.stamp(0)}))
	body := specBody("t2", "")
	w.spec("t2", "s2", body)
	w.lock("t2", "s2", body)
	w.handin(alice, "h1", "t2", body, pr(1), 10)
	w.once(1)
	v := w.get("verdicts/h1")
	if passed, _ := checks(t, v); v["outcome"] != "pass" || v["holdout"] != nil || len(passed) != 6 {
		t.Fatalf("h1's verdict %v", v)
	}
	if h := w.get("handins/h1"); h["verified"] != true {
		t.Fatalf("h1 isn't verified: %v", h)
	}
}

// A pull request without the locked tests would finish its task and leave
// nothing in the repository that keeps it finished, so it fails.
func TestCheckerWantsTheLockedTests(t *testing.T) {
	w := newWorld(t, map[int]string{1: rightDouble})
	onPull(t, w.remote, 1, "calc/double_test.go", "")
	w.handin(alice, "h1", "t1", specBody("t1", sha(holdoutBody("t1"))), pr(1), 10)
	w.once(1)
	v := w.get("verdicts/h1")
	passed, detail := checks(t, v)
	if want := "leaves out these locked tests, which have to be merged with the change: calc/double_test.go;"; v["outcome"] != "fail" ||
		len(passed) != 2 || passed["scope"] || !strings.HasPrefix(detail["scope"], want) {
		t.Fatalf("h1's verdict %v", v)
	}
}

// Only the runs of the spec's own holdout take its slots, and a slot
// someone else's run already holds fails the record, to be tried again,
// rather than passing for a verdict another checker wrote.
func TestCheckerHoldoutSlots(t *testing.T) {
	w := newWorld(t, map[int]string{1: rightDouble})
	pin := sha(holdoutBody("t1"))
	body := specBody("t1", pin)
	w.write(alice, create("handins/h0", map[string]any{"problem": "p1", "task": "t1", "specHash": sha(body), "patch": pr(1),
		"author": "alice", "createdAt": w.stamp(5)}))
	// Three runs of an older holdout, and one of this holdout's slots
	// taken by a run that names another holdout.
	old := strings.Repeat("0", 64)
	for n := 1; n <= HoldoutSlots; n++ {
		w.write(checkerToken, create(runPath("t1", old, n), map[string]any{"problem": "p1", "task": "t1", "handin": "h0",
			"holdout": old, "slot": n, "passed": true}))
	}
	w.write(checkerToken, create("verdicts/h0", map[string]any{"problem": "p1", "task": "t1", "handin": "h0",
		"specHash": sha(body), "outcome": "fail"}))
	w.handin(alice, "h1", "t1", body, pr(1), 10)
	w.write(checkerToken, create(runPath("t1", pin, 1), map[string]any{"problem": "p1", "task": "t1", "handin": "h0",
		"holdout": strings.Repeat("1", 64), "slot": 1, "passed": true}))
	w.once(0)
	w.missing("verdicts/h1")
	w.once(0)
	if n := w.runner.count(); n != 1 {
		t.Fatalf("%d checks, want 1: a taken slot is tried again later, not at once", n)
	}
}

// A spec whose holdout nobody stored can't be checked yet: the hand-in
// waits, and is checked once the holdout is there.
func TestCheckerWaitsForTheHoldout(t *testing.T) {
	w := newWorld(t, map[int]string{1: rightDouble})
	w.write(olivia, create("tasks/t2", map[string]any{"problem": "p1", "title": "Double again", "contentHash": sha("t2"),
		"status": "open", "createdAt": w.stamp(0)}))
	pin := sha(holdoutBody("t2"))
	body := specBody("t2", pin)
	w.spec("t2", "s2", body)
	w.lock("t2", "s2", body)
	w.handin(alice, "h1", "t2", body, pr(1), 10)
	w.once(0)
	w.missing("verdicts/h1")
	if w.runner.count() != 0 {
		t.Fatal("a check ran without its holdout")
	}
	// Another holdout of the task doesn't count; one whose file isn't what
	// it says doesn't either, nor does one whose hidden test isn't the one
	// it pins. Why stays in the log.
	var log strings.Builder
	w.worker.Log = slog.New(slog.NewTextHandler(&log, nil))
	w.holdout("t2", "other", strings.Replace(holdoutBody("t2"), "TestDoubleLarge", "TestDouble", 1))
	w.advance(time.Minute)
	w.once(0)
	if !strings.Contains(log.String(), "which nobody has stored") {
		t.Fatalf("the log doesn't say why: %s", log.String())
	}
	w.write(olivia, create("holdouts/bad", map[string]any{"problem": "p1", "task": "t2", "hash": pin, "writer": "olivia",
		"body": holdoutBody("t2") + "# changed\n", "files": map[string]any{"hidden/hidden_test.go": hiddenTest}}))
	log.Reset()
	w.advance(2 * time.Minute)
	w.once(0)
	if !strings.Contains(log.String(), "holdouts/bad: its file's sha256 is") {
		t.Fatalf("the log doesn't say why: %s", log.String())
	}
	w.write(olivia, create("holdouts/bad2", map[string]any{"problem": "p1", "task": "t2", "hash": pin, "writer": "olivia",
		"body": holdoutBody("t2"), "files": map[string]any{"hidden/hidden_test.go": hiddenTest + "// changed\n"}}))
	log.Reset()
	w.advance(4 * time.Minute)
	w.once(0)
	w.missing("verdicts/h1")
	if !strings.Contains(log.String(), "holdouts/bad2") || !strings.Contains(log.String(), "but the holdout pins") ||
		!strings.Contains(log.String(), "holdouts/bad: its file's sha256 is") {
		t.Fatalf("the log doesn't say why: %s", log.String())
	}
	if w.runner.count() != 0 {
		t.Fatal("a check ran with a holdout that can't be used")
	}
	w.holdout("t2", "ho2", holdoutBody("t2"))
	w.once(0) // still waiting eight minutes
	w.advance(8 * time.Minute)
	w.once(1)
	if v := w.get("verdicts/h1"); v["outcome"] != "pass" || v["holdout"].(map[string]any)["ran"] != true {
		t.Fatalf("h1's verdict %v", w.get("verdicts/h1"))
	}
}

// What's wrong with a holdout can name its hidden tests, so it never goes
// on a verdict: a hand-in the runner couldn't check with its holdout gets
// none, and is tried again later.
func TestCheckerKeepsHoldoutErrorsOffVerdicts(t *testing.T) {
	w := newWorld(t, map[int]string{1: rightDouble})
	w.handin(alice, "h1", "t1", specBody("t1", sha(holdoutBody("t1"))), pr(1), 10)
	w.runner.before = func(j Job) error {
		return &problems.HoldoutError{Err: fmt.Errorf("%w %s: hidden test hidden/hidden_test.go is gone", problems.ErrSpec, j.Holdout.File)}
	}
	w.once(0)
	w.missing("verdicts/h1")
	w.runner.before = nil
	w.advance(time.Minute)
	w.once(1)
	if v := w.get("verdicts/h1"); v["outcome"] != "pass" {
		t.Fatalf("h1's verdict %v", v)
	}
}

// A check that can't run is tried again later, a minute later at first,
// then twice as long after each failure.
func TestCheckerRetries(t *testing.T) {
	w := newWorld(t, map[int]string{1: rightDouble})
	body := specBody("t1", sha(holdoutBody("t1")))
	w.handin(alice, "h1", "t1", body, pr(1), 10)
	w.runner.before = func(Job) error { return errors.New("no sandbox became ready") }
	w.once(0)
	w.once(0)
	if n := w.runner.count(); n != 1 {
		t.Fatalf("%d tries in the first minute", n)
	}
	w.advance(time.Minute)
	w.once(0)
	w.advance(time.Minute)
	w.once(0)
	if n := w.runner.count(); n != 2 {
		t.Fatalf("%d tries in three minutes, want 2: the second wait is two minutes", n)
	}
	w.runner.before = nil
	w.advance(time.Minute)
	w.once(1)
	// It forgets the hand-in once it has a verdict.
	if len(w.worker.later) != 0 {
		t.Fatalf("still waiting on %v", w.worker.later)
	}
}

// A verdict another checker recorded first stands: this one writes
// nothing, not the holdout's run nor verified, and forgets the hand-in.
func TestCheckerLosesTheRace(t *testing.T) {
	w := newWorld(t, map[int]string{1: rightDouble})
	pin := sha(holdoutBody("t1"))
	body := specBody("t1", pin)
	w.handin(alice, "h1", "t1", body, pr(1), 10)
	w.runner.before = func(Job) error { return errors.New("no sandbox became ready") }
	w.once(0)
	w.advance(time.Minute)
	w.runner.before = func(Job) error {
		w.write(checkerToken, create("verdicts/h1", map[string]any{"problem": "p1", "task": "t1", "handin": "h1",
			"specHash": sha(body), "outcome": "fail", "checks": []any{map[string]any{"name": "other", "passed": false}}}))
		return nil
	}
	w.once(0)
	if len(w.worker.later) != 0 {
		t.Fatalf("still waiting on %v", w.worker.later)
	}
	if v := w.get("verdicts/h1"); v["outcome"] != "fail" {
		t.Fatalf("the first verdict changed: %v", v)
	}
	w.missing("holdoutRuns/t1-" + pin[:16] + "-1")
	if h := w.get("handins/h1"); h["verified"] != nil {
		t.Fatalf("h1 is verified: %v", h)
	}
}

// A runner whose verdict is for another task or spec, or that ran hidden
// tests it wasn't given, records nothing.
func TestCheckerDistrustsTheRunner(t *testing.T) {
	for name, edit := range map[string]func(*Result){
		"another task": func(r *Result) { r.Verdict.Task = "t9" },
		"another spec": func(r *Result) { r.Verdict.Spec.SHA256 = strings.Repeat("0", 64) },
		"no verdict":   func(r *Result) { r.Verdict = nil },
		"hidden tests": func(r *Result) { r.Hidden = &problems.HoldoutReport{Task: "t2", Passed: true} },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, map[int]string{1: rightDouble})
			w.write(olivia, create("tasks/t2", map[string]any{"problem": "p1", "title": "No holdout", "contentHash": sha("t2"),
				"status": "open", "createdAt": w.stamp(0)}))
			body := specBody("t2", "")
			w.spec("t2", "s2", body)
			w.lock("t2", "s2", body)
			w.handin(alice, "h1", "t2", body, pr(1), 10)
			w.worker.Runner = editing{w.runner, edit}
			w.once(0)
			w.missing("verdicts/h1")
		})
	}
}

type editing struct {
	Runner
	edit func(*Result)
}

func (e editing) Run(ctx context.Context, j Job) (Result, error) {
	r, err := e.Runner.Run(ctx, j)
	if err == nil {
		e.edit(&r)
	}
	return r, err
}

func TestWriteFiles(t *testing.T) {
	for name, files := range map[string]any{
		"a path outside":   map[string]any{"../x_test.go": "x"},
		"an absolute path": map[string]any{"/tmp/x_test.go": "x"},
		"the file itself":  map[string]any{"task.yaml": "x"},
		"not a map":        []any{"x"},
		"not text":         map[string]any{"a_test.go": 7},
	} {
		if _, err := writeFiles(t.TempDir(), "task.yaml", "body", files); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	dir := t.TempDir()
	file, err := writeFiles(dir, "task.yaml", "body", map[string]any{"tests/a_test.go": "a"})
	if err != nil || file != filepath.Join(dir, "task.yaml") {
		t.Fatal(file, err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "tests", "a_test.go")); err != nil || string(b) != "a" {
		t.Fatal(string(b), err)
	}
}

// A spec loads the same from its document as from a lock assistant's
// review, whose files are strings.
func TestLoadSpec(t *testing.T) {
	body := specBody("t1", "")
	review := map[string]string{"tests/double_test.go": lockedTest}
	for name, files := range map[string]any{"a document": map[string]any{"tests/double_test.go": lockedTest}, "a review": review} {
		dir := filepath.Join(t.TempDir(), "spec")
		spec, err := LoadSpec(dir, body, files)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if spec.SHA256 != sha(body) || spec.Metadata.Name != "t1" || spec.Dir != dir {
			t.Errorf("%s: %+v", name, spec)
		}
		if b, err := os.ReadFile(filepath.Join(dir, "tests", "double_test.go")); err != nil || string(b) != lockedTest {
			t.Errorf("%s: %q, %v", name, b, err)
		}
	}
	if len(review) != 1 {
		t.Errorf("the review's files are now %v", review)
	}
	if _, err := LoadSpec(t.TempDir(), "kind: Other\n", nil); err == nil || !strings.Contains(err.Error(), "it doesn't load: ") {
		t.Errorf("a file that isn't a spec: %v", err)
	}
	if _, err := LoadSpec(t.TempDir(), body, map[string]string{"../x_test.go": "x"}); err == nil || !strings.Contains(err.Error(), "outside its directory") {
		t.Errorf("a file outside: %v", err)
	}
}

// A verdict too big for its document keeps what didn't pass.
func TestCompactJSON(t *testing.T) {
	v := &problems.Verdict{Task: "t1", Gates: []problems.Gate{{Name: "must-pass"}}}
	for i := range 200 {
		v.Tests = append(v.Tests, problems.TestResult{Package: "./calc", Test: fmt.Sprintf("TestPass%d", i), Result: "pass",
			Output: strings.Repeat("ok ", 100)})
	}
	v.Tests = append(v.Tests, problems.TestResult{Package: "./calc", Test: "TestFail", Result: "fail", Output: strings.Repeat("x", 10000)})
	small, err := compactJSON(v, 1<<20)
	if err != nil || !strings.Contains(small, "TestPass199") {
		t.Fatalf("a verdict that fits changed: %v", err)
	}
	b, err := compactJSON(v, 20000)
	if err != nil || len(b) > 20000 || strings.Contains(b, "TestPass") || !strings.Contains(b, "TestFail") || !strings.Contains(b, strings.Repeat("x", 10000)) {
		t.Fatalf("%d bytes: %v", len(b), err)
	}
	b, err = compactJSON(v, 4000)
	if err != nil || len(b) > 4000 || !strings.Contains(b, "TestFail") || !strings.Contains(b, "[cut]") {
		t.Fatalf("%d bytes: %v", len(b), err)
	}
	b, err = compactJSON(v, 300)
	if err != nil || len(b) > 300 || strings.Contains(b, "TestFail") {
		t.Fatalf("%d bytes: %s %v", len(b), b, err)
	}
	if _, err := compactJSON(v, 10); err == nil {
		t.Fatal("a verdict that can't fit")
	}
	if len(v.Tests) != 201 || v.Tests[200].Output != strings.Repeat("x", 10000) {
		t.Fatal("compactJSON changed the verdict it was given")
	}
	// What failed the second time is cut as the rest is, and so are other tests that failed.
	failed := []problems.TestResult{{Package: "./calc", Test: "TestAgain", Result: "fail", Output: strings.Repeat("y", 10000)}}
	for _, again := range []*problems.Verdict{{Task: "t1", Tests: v.Tests, Rerun: failed}, {Task: "t1", Tests: v.Tests, Others: failed}} {
		for limit, want := range map[int]string{40000: strings.Repeat("y", 10000), 6000: "TestAgain", 500: ""} {
			b, err := compactJSON(again, limit)
			if err != nil || len(b) > limit || !strings.Contains(b, want) || strings.Contains(b, "TestAgain") != (want != "") {
				t.Fatalf("%d of %d bytes: %v", len(b), limit, err)
			}
		}
		if len(again.Rerun)+len(again.Others) != 1 || len(failed[0].Output) != 10000 {
			t.Fatal("compactJSON changed the verdict it was given")
		}
	}
	// The tests that skipped go with the last of the others, and the places
	// to read first stay as long as they can.
	long := &problems.Verdict{Task: "t1", Tests: v.Tests, ReadFirst: []problems.Place{{Why: "first " + strings.Repeat("z", 1000)}},
		Skipped: []problems.PackageTests{{Package: "./calc", Tests: []string{"TestLong " + strings.Repeat("s", 1000)}}}}
	for limit, want := range map[int][2]bool{5000: {true, true}, 2000: {false, true}, 1000: {false, false}} {
		b, err := compactJSON(long, limit)
		if err != nil || len(b) > limit || strings.Contains(b, "TestLong") != want[0] || strings.Contains(b, "first z") != want[1] {
			t.Fatalf("%d of %d bytes: %v", len(b), limit, err)
		}
	}
	if len(long.Skipped) != 1 || len(long.ReadFirst) != 1 {
		t.Fatal("compactJSON changed the verdict it was given")
	}
	// A holdout's report too.
	r := &problems.HoldoutReport{Task: "t1", Tests: v.Tests}
	b, err = compactJSON(r, 4000)
	if err != nil || len(b) > 4000 || !strings.Contains(b, "TestFail") || !strings.Contains(b, "[cut]") || strings.Contains(b, "TestPass") {
		t.Fatalf("%d bytes: %v", len(b), err)
	}
	if len(r.Tests) != 201 {
		t.Fatal("compactJSON changed the report it was given")
	}
	if _, err := compactJSON(map[string]string{"x": strings.Repeat("x", 100)}, 10); err == nil {
		t.Fatal("something else that can't fit")
	}
}

// Hand-ins go oldest first, and those handed in at once by path.
func TestOldestFirst(t *testing.T) {
	at := func(p, created string) dataapi.Doc {
		return dataapi.Doc{Path: p, Data: map[string]any{"createdAt": created}}
	}
	docs := []dataapi.Doc{at("handins/c", "2026-12-23T09:02:00Z"), at("handins/b", "2026-12-23T09:01:00Z"),
		at("handins/z", "2026-12-23T09:00:00Z"), at("handins/a", "2026-12-23T09:01:00Z")}
	oldestFirst(docs)
	var got []string
	for _, d := range docs {
		got = append(got, d.Path)
	}
	if strings.Join(got, " ") != "handins/z handins/a handins/b handins/c" {
		t.Fatalf("order %v", got)
	}
}

// A hand-in that keeps failing waits twice as long each time, but never
// more than an hour, and is due again once its wait is over.
func TestBackoff(t *testing.T) {
	now := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	w := &Worker{Now: func() time.Time { return now }}
	for n, want := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute,
		32 * time.Minute, time.Hour, time.Hour} {
		if got := w.failed("h"); got != n+1 {
			t.Fatalf("failure %d counted as %d", n+1, got)
		}
		if at := w.later["h"].at; at.Sub(now) != want {
			t.Fatalf("failure %d waits %s, want %s", n+1, at.Sub(now), want)
		}
	}
	for range 100 {
		w.failed("h")
	}
	if at := w.later["h"].at; at.Sub(now) != time.Hour {
		t.Fatalf("after 108 failures the wait is %s", at.Sub(now))
	}
	at := w.later["h"].at
	if w.due("h") {
		t.Fatal("due before its wait is over")
	}
	now = at
	if !w.due("h") || !w.due("other") {
		t.Fatal("not due once its wait is over")
	}
	w.done("h")
	if _, ok := w.later["h"]; ok {
		t.Fatal("done kept the wait")
	}
	w.Retry = 10 * time.Second
	w.failed("h")
	if got := w.later["h"].at.Sub(now); got != 10*time.Second {
		t.Fatalf("Retry 10s waits %s", got)
	}
}
