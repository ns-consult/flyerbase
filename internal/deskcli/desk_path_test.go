package deskcli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/ns-consult/flyerbase/internal/auth"
	"github.com/ns-consult/flyerbase/internal/authn"
	"github.com/ns-consult/flyerbase/internal/beta"
	"github.com/ns-consult/flyerbase/internal/caller"
	"github.com/ns-consult/flyerbase/internal/checker"
	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/desk/desktest"
	"github.com/ns-consult/flyerbase/internal/problems"
)

const appRepository = "https://github.com/acme/app"

// realDesk is all that a shared problem runs through: the Auth API, the Data API
// with the problems' rules, the desk, the checker, and a repository with pull
// requests. The command's other tests talk to a stand-in desk.
type realDesk struct {
	*deskWorld
	rules   *desk.Desk
	forge   string            // the repository that pull requests go to
	clone   string            // where the person's agents work
	task    string            // the one that status, wants and handIn are about
	clients map[string]string // which client each config file is for
	agent   string            // the config file of the one that takes the task
	checker *checker.Worker
}

func newRealDesk(t *testing.T) *realDesk {
	t.Helper()
	p := &realDesk{deskWorld: newDeskWorld(t), forge: t.TempDir(), clone: filepath.Join(t.TempDir(), "app"), task: "doubles", clients: map[string]string{}}
	data := desktest.DataAPI(t)
	as := func(role string) desk.Client {
		claims, err := json.Marshal(caller.Claims{Sub: "flyerbase-" + role, Kind: "workload", Roles: []string{role}})
		if err != nil {
			t.Fatal(err)
		}
		return desk.Client{URL: data, Auth: func(r *http.Request) error {
			r.Header.Set(caller.PayloadHeader, base64.RawURLEncoding.EncodeToString(claims))
			return nil
		}}
	}
	// The gateway in front of the Data API verifies a caller's token, and
	// passes its claims on.
	gateway := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		r = r.Clone(r.Context())
		if tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
			if _, err := p.issuer.Verify(tok); err != nil {
				return nil, err
			}
			r.Header.Set(caller.PayloadHeader, strings.Split(tok, ".")[1])
		}
		return http.DefaultTransport.RoundTrip(r)
	})}
	live, err := url.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	p.desk = httptest.NewUnstartedServer(mux)
	d := &desk.Desk{Data: as("desk"), Now: p.clock, JoinURL: "http://" + p.desk.Listener.Addr().String() + "/join.txt"}
	p.rules = d
	srv := &desk.Server{Desk: d, DataURL: data, RealtimeURL: live, HTTP: gateway,
		Auth: caller.Authenticator{Verifier: &authn.Verifier{Issuer: p.issuer.URL, Audience: p.issuer.Audience, JWKSURL: p.auth.URL + "/.well-known/jwks.json", Now: p.clock}}}
	ctx, stop := context.WithCancel(context.Background())
	feeds, tracker := make(chan struct{}), desk.NewTracker(d)
	go func() {
		defer close(feeds)
		tracker.Run(ctx)
	}()
	mux.Handle("/mcp", srv.Handler())
	mux.Handle("GET "+desk.ListenPath, srv.Listen(ctx))
	p.desk.Start()
	t.Cleanup(func() { stop(); <-feeds; p.desk.Close() })
	runner := checker.Local{Checker: problems.Checker{TempDir: t.TempDir()}}
	p.checker = &checker.Worker{Data: as("checker"), Runner: runner, Specs: runner, Problems: []string{"app"}, TempDir: t.TempDir(),
		Repo: &checker.Repo{URL: appRepository, Remote: p.forge, Dir: filepath.Join(t.TempDir(), "mirror")},
		Now:  p.clock, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	return p
}

// owner is the token of the person whose problem it is, in a file.
func (p *realDesk) owner() string {
	p.t.Helper()
	tok, _, err := p.issuer.Mint(auth.Claims{Claims: jwt.Claims{Subject: "bob"}, Kind: auth.KindUser, Roles: []string{"problem-owner"}})
	if err != nil {
		p.t.Fatal(err)
	}
	return p.file("bob.token", tok)
}

// signIn signs in one of the person's agents, and returns its config file.
func (p *realDesk) signIn(client, model string) string {
	p.t.Helper()
	config := filepath.Join(p.t.TempDir(), "desk.json")
	p.must("login", "-config", config, "-desk", p.desk.URL, "-auth", p.auth.URL, "-client", client, "-model", model, "-token-file", p.owner())
	p.clients[config] = client
	return config
}

// problems runs flyerbase problems, and returns what it says to a person.
func (p *realDesk) problems(args ...string) (string, error) {
	var out, errOut bytes.Buffer
	err := problemsCmd(args, nil, &out, &errOut)
	if args[0] == "check" { // whose standard output is the verdict
		return errOut.String(), err
	}
	return out.String(), err
}

// status is what the board says about the task.
func (p *realDesk) status() desk.TaskStatus {
	p.t.Helper()
	var st desk.Status
	out := p.must("tasks", "-problem", "app", "-json", "-guest", p.desk.URL)
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		p.t.Fatalf("status %s: %v", out, err)
	}
	i := slices.IndexFunc(st.Tasks, func(ts desk.TaskStatus) bool { return ts.Task == p.task })
	if i < 0 {
		p.t.Fatalf("no task %s on the board: %s", p.task, out)
	}
	return st.Tasks[i]
}

// wants waits until the task is in this state and needs a person for these
// reasons: the board is up to date a moment after each step.
func (p *realDesk) wants(state string, reasons ...string) desk.TaskStatus {
	p.t.Helper()
	for late := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		ts := p.status()
		got := []string{}
		for _, a := range ts.Attention {
			got = append(got, a.Reason)
		}
		if ts.State == state && slices.Equal(got, reasons) {
			return ts
		}
		if time.Now().After(late) {
			p.t.Fatalf("the task is %s and needs a person for %q; want %s and %q", ts.State, got, state, reasons)
		}
	}
}

// sees waits until the board has the person's agent of this client do so, or
// have done so last. Nobody told it.
func (p *realDesk) sees(client, does string) {
	p.t.Helper()
	for late := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		board := p.must("tasks", "-problem", "app", "-guest", p.desk.URL)
		_, agents, _ := strings.Cut(board, "\nAgents:\n")
		for _, l := range strings.Split(agents, "\n") {
			if who, what, _ := strings.Cut(l, ")  "); strings.HasPrefix(who, "  "+client+" (") && strings.HasPrefix(what, does) {
				return
			}
		}
		if time.Now().After(late) {
			p.t.Fatalf("no %s that %s on the board:\n%s", client, does, board)
		}
	}
}

func (p *realDesk) write(root, name, body string) {
	p.t.Helper()
	f := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
		p.t.Fatal(err)
	}
	if err := os.WriteFile(f, []byte(body), 0o644); err != nil {
		p.t.Fatal(err)
	}
}

// git runs git in dir, as someone without a configuration of their own.
func (p *realDesk) git(dir string, args ...string) string {
	p.t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		p.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

const doubles = `package calc

import (
	"math/rand/v2"
	"testing"
)

func TestDouble(t *testing.T) {
	for range 100 {
		if n := rand.IntN(1000) - 500; Double(n) != n+n {
			t.Fatalf("Double(%d) = %d", n, Double(n))
		}
	}
}
`

// calc is the app's one file, whose Double returns what it is given.
func calc(double string) string {
	return "package calc\n\nfunc Double(n int) int { return " + double + " }\n\nfunc Triple(n int) int { return 3 * n }\n"
}

// repository makes the app's repository, with a problem of one task in it, and
// a clone. The problem's file gets settings on top of its usual ones.
func (p *realDesk) repository(settings string) {
	p.t.Helper()
	for name, body := range map[string]string{
		"go.mod":                    "module example.com/app\n\ngo 1.22\n",
		"calc/calc.go":              calc("n"),
		"calc/calc_test.go":         "package calc\n\nimport \"testing\"\n\nfunc TestTriple(t *testing.T) {\n\tif Triple(3) != 9 {\n\t\tt.Fatal(Triple(3))\n\t}\n}\n",
		"problems/app/problem.yaml": problemYAML("app", "  repository: "+appRepository+"\n  visibility: public\n  houseAgents: [planner]\n"+settings),
	} {
		p.write(p.forge, name, body)
	}
	p.git(p.forge, "init", "-q", "-b", "main")
	p.git(p.t.TempDir(), "clone", "-q", p.forge, p.clone)
}

// tests brings these tests for the problem's task into the app's repository,
// and has the clone up to date with it.
func (p *realDesk) tests(body string) {
	p.t.Helper()
	sum := sha256.Sum256([]byte(body))
	for name, body := range map[string]string{
		"problems/app/doubles/testdata/double_test.go": body,
		"problems/app/doubles/task.yaml": `apiVersion: flyerbase.dev/v1alpha1
kind: ProblemTask
metadata:
  name: doubles
spec:
  title: Double doubles
  problem: app
  brief:
    objective: Double returns twice its argument.
    doneWhen:
    - id: twice
      text: Double(n) is n+n for every n.
      tests: [TestDouble]
  allowedPaths: ["calc/*.go"]
  tests:
    files:
    - path: calc/double_test.go
      source: testdata/double_test.go
      sha256: ` + hex.EncodeToString(sum[:]) + `
    mustPass:
    - package: ./calc
      tests: [TestDouble]
    keepPassing: ["./..."]
`,
	} {
		p.write(p.forge, name, body)
	}
	p.commit("Tests for the problem's task")
}

// commit commits what is new in the app's repository, and has the clone up to
// date with it.
func (p *realDesk) commit(message string) {
	p.t.Helper()
	p.git(p.forge, "add", "-A")
	p.git(p.forge, "commit", "-q", "-m", message)
	p.git(p.clone, "pull", "-q", "--ff-only", "origin", "main")
}

// pull has the agent work on what it got from the desk, in spec, as pull
// request n: Double returns double, and the locked tests come along.
func (p *realDesk) pull(n int, spec, double string) (url string) {
	p.t.Helper()
	return p.pullWith(n, spec, calc(double))
}

// pullWith is pull with this in the app's one file.
func (p *realDesk) pullWith(n int, spec, code string) (url string) {
	p.t.Helper()
	p.git(p.clone, "fetch", "-q", "origin")
	p.git(p.clone, "checkout", "-q", "-B", "work", "origin/main")
	p.write(p.clone, "calc/calc.go", code)
	if out, err := p.problems("add-tests", "-spec", spec, "-repo", p.clone); err != nil {
		p.t.Fatalf("add-tests: %v\n%s", err, out)
	}
	p.git(p.clone, "add", "-A")
	p.git(p.clone, "commit", "-q", "-m", "Double doubles")
	p.git(p.clone, "push", "-q", "-f", "origin", fmt.Sprintf("HEAD:refs/pull/%d/head", n))
	return fmt.Sprintf("%s/pull/%d", appRepository, n)
}

// diff is a git diff of the app that has Double return double.
func (p *realDesk) diff(double string) string {
	p.t.Helper()
	return p.diffTo(calc(double))
}

// diffTo is a git diff of the app that has this in its one file.
func (p *realDesk) diffTo(code string) string {
	p.t.Helper()
	p.write(p.clone, "calc/calc.go", code)
	out := p.git(p.clone, "diff")
	p.git(p.clone, "checkout", "-q", "--", ".")
	return out
}

// did fails unless the checker did what once.
func (p *realDesk) did(what string, does func(context.Context) (int, error)) {
	p.t.Helper()
	if n, err := does(p.t.Context()); n != 1 || err != nil {
		p.t.Fatalf("the checker %s %d times: %v; want once", what, n, err)
	}
}

// open has the person open the problem in the app's repository, with settings
// on top of its usual ones.
func (p *realDesk) open(settings string) {
	p.t.Helper()
	p.repository(settings)
	p.tests(doubles)
	p.must("open", "-problem", "app", "-repo", p.clone, "-yes", "-token-file", p.owner(), "-desk", p.desk.URL)
}

// publish has CI put the problem's task on the board.
func (p *realDesk) publish() {
	p.t.Helper()
	p.must("publish", "-problem", "app", "-repo", p.clone, "-workload-token-file", p.ciToken(ciMain), "-auth", p.auth.URL, "-desk", p.desk.URL)
}

// attack has the agent that got the task's tests to attack try a fake for each
// of these, which Double returns, and the checker write the card.
func (p *realDesk) attack(attacker string, returns ...string) {
	p.t.Helper()
	var fakes []string
	for _, double := range returns {
		fakes = append(fakes, p.diff(double))
	}
	p.attackWith(attacker, fakes...)
}

// attackWith is attack with these diffs as the fakes.
func (p *realDesk) attackWith(attacker string, fakes ...string) {
	p.t.Helper()
	var queue desk.Queue
	if err := json.Unmarshal([]byte(p.must("locks", "-problem", "app", "-json", "-guest", p.desk.URL)), &queue); err != nil || len(queue.Cards) != 1 {
		p.t.Fatalf("queue %+v: %v", queue, err)
	}
	args := []string{"attack", "-problem", "app", "-spec", queue.Cards[0].Spec, "-risk", "low", "-why", "It is one line.", "-config", attacker}
	for i, diff := range fakes {
		name := fmt.Sprintf("returns-%d", i+1)
		args = append(args, "-fake", "stub:"+name+"="+p.file(name+".diff", diff))
	}
	p.must(args...)
	p.did("wrote a card", p.checker.Cards)
}

// lock has the person lock the task's tests.
func (p *realDesk) lock() {
	p.t.Helper()
	p.must("confirm", "-problem", "app", "-ready", "-yes", "-token-file", p.owner(), "-desk", p.desk.URL)
}

// next has the person's working agent take the task. It returns the brief, and
// the spec file that came with it.
func (p *realDesk) next() (brief, spec string) {
	p.t.Helper()
	p.advance(time.Minute)
	dir := filepath.Join(p.t.TempDir(), "task")
	brief = p.must("next", "-problem", "app", "-dir", dir, "-config", p.agent)
	p.wants(desk.StateLeased)
	return brief, filepath.Join(dir, "task.yaml")
}

// check checks the agent's change on its own machine.
func (p *realDesk) check(spec string) (string, error) {
	return p.problems("check", "-spec", spec, "-repo", p.clone, "-base", "origin/main", "-head", "HEAD")
}

// handIn hands a pull request in, while a command in the background keeps the
// lease, and has the checker check it.
func (p *realDesk) handIn(url string) {
	p.t.Helper()
	keeps := p.seat("heartbeat", "-task", p.task, "-keep", "-config", p.agent)
	keeps.rest()
	p.must("handin", "-task", p.task, "-pr", url, "-config", p.agent)
	keeps.wake()
	if err := keeps.ends(); err != nil {
		p.t.Fatalf("keeping the lease past the hand-in: %v\n%s", err, keeps.log.String())
	}
	p.wants(desk.StateChecking)
	p.did("checked a hand-in", p.checker.Once)
}

// waits has an agent wait for work of any kind. Then gets waits until it has some,
// which goes on like that, and returns the directory that it came to.
func (p *realDesk) waits(agent string) (gets func(says ...string) string) {
	p.t.Helper()
	p.advance(time.Minute)
	dir := filepath.Join(p.t.TempDir(), "work")
	s := p.seat("work", "-problem", "app", "-dir", dir, "-wait", "1h", "-config", agent)
	s.rest()
	p.sees(p.clients[agent], "waits for work")
	return func(says ...string) string {
		p.t.Helper()
		err := s.ends()
		for _, want := range says {
			if err != nil || !strings.Contains(s.out.String(), want) {
				p.t.Fatalf("%s, which waited for work: %v; want %q in\n%s%s", p.clients[agent], err, want, s.out.String(), s.log.String())
			}
		}
		return dir
	}
}

// fillIn has whoever writes the task's tests in dir fill in what came there: test, in a
// file with this name, shows what is true once the change is there.
func (p *realDesk) fillIn(dir, says, isTrue, shows, test, name string) {
	p.t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "task.yaml"))
	if err != nil {
		p.t.Fatal(err)
	}
	p.write(dir, "task.yaml", strings.NewReplacer("AREA", "calc", "WHAT PEOPLE NOTICE", says, "WHAT IS TRUE THEN", isTrue, "id: ID", "id: works", "WHAT THE TESTS SHOW", shows,
		"TestNAME", test, "COMMIT", p.git(p.clone, "rev-parse", "origin/main"), "DIRECTORY", "calc", "NAME_test.go", name).Replace(string(b)))
}

// writes has an agent finish the task's tests in dir, whose spec file is filled in: it
// tries them as the desk told it to, with a right change and with those that they have
// to catch, and publishes them. It returns what somebody said to the agent, which came
// with that.
func (p *realDesk) writes(agent, dir, name, body, right string, catch ...string) (said string) {
	p.t.Helper()
	p.sees(p.clients[agent], "writes the tests of "+p.task)
	p.wants(desk.StateNoLock) // and nobody else
	p.write(dir, "testdata/"+name, body)
	spec := filepath.Join(dir, "task.yaml")
	for _, args := range [][]string{{"pin"}, append([]string{"spec-check", "-repo", p.clone, "-base", "origin/main"}, catch...),
		{"check", "-repo", p.clone, "-base", "origin/main", "-patch", p.file("right.diff", right)}} {
		if out, err := p.problems(append(args, "-spec", spec)...); err != nil {
			p.t.Fatalf("problems %s: %v\n%s", args[0], err, out)
		}
	}
	out, said, err := p.run("publish", "-problem", "app", "-spec", spec, "-tokens", "40000", "-config", agent)
	if err != nil || !strings.Contains(out, "\nThat was your lease on task "+p.task+", to write its tests: it has ended.\n") {
		p.t.Fatalf("publish: %v\n%s", err, out)
	}
	p.sees(p.clients[agent], "published tests for "+p.task)
	return said
}

// One task goes the whole way with the real desk and the real checker, as one
// person and their agents take it there: from its files in the repository to a
// lock, past a hand-in that fails, to a merge, and back once that is reverted.
// Each step is the command that docs/problems.md gives for it.
func TestDeskWholePath(t *testing.T) {
	t.Parallel()
	p := newRealDesk(t)
	p.open("")

	// An agent on another model than the tests' writer waits for tests to
	// attack, and has them as soon as CI publishes them.
	attacker := p.signIn("antigravity", "gemini-3.8-pro")
	fakes := filepath.Join(t.TempDir(), "attack")
	stands := p.seat("review", "-problem", "app", "-dir", fakes, "-wait", "1h", "-config", attacker)
	stands.rest()
	p.sees("antigravity", "waits for tests to attack, for under a minute, until "+localTime(p.clock().Add(time.Hour)))
	p.publish()
	if err := stands.ends(); err != nil || !strings.HasPrefix(stands.out.String(), "Attack spec doubles-") {
		t.Fatalf("the agent that waited for tests to attack: %v\n%s%s", err, stands.out.String(), stands.log.String())
	}
	if b, err := os.ReadFile(filepath.Join(fakes, "testdata", "double_test.go")); err != nil || string(b) != doubles {
		t.Fatalf("the tests to attack: %q, %v", b, err)
	}
	p.sees("antigravity", "attacks the tests of doubles")
	p.attack(attacker, "4")
	p.wants(desk.StateNoLock, desk.NeedsLock)
	p.sees("antigravity", "attacked the tests of doubles")

	// An agent waits for work, and has the task as soon as the person locks it.
	p.agent = p.signIn("claude-code", "claude-opus-5")
	dir := filepath.Join(t.TempDir(), "first")
	waits := p.seat("next", "-problem", "app", "-dir", dir, "-wait", "1h", "-config", p.agent)
	waits.rest()
	p.sees("claude-code", "waits for a task")
	p.lock()
	if err := waits.ends(); err != nil || !strings.HasPrefix(waits.out.String(), "You hold task doubles of problem app.") {
		t.Fatalf("the agent that waited: %v\n%s%s", err, waits.out.String(), waits.log.String())
	}
	p.wants(desk.StateLeased)
	p.sees("claude-code", "works on doubles")

	// Its first try fails, on its own machine and at the checker alike.
	spec := filepath.Join(dir, "task.yaml")
	url := p.pull(1, spec, "n + 4")
	if out, err := p.check(spec); !errors.Is(err, errHandInFailed) || !strings.Contains(out, "must-pass     failed") {
		t.Fatalf("a wrong try, at home: %v\n%s", err, out)
	}
	p.handIn(url)
	p.wants(desk.StateOpen)
	p.sees("claude-code", "handed doubles in")

	// The next brief says what was wrong. The second try passes, and waits
	// for the person to merge it.
	brief, spec := p.next()
	if !strings.Contains(brief, "You handed in "+url+", and it didn't pass the check:\n  - must-pass: ./calc TestDouble failed\n") {
		t.Fatalf("the brief after a failed try:\n%s", brief)
	}
	url = p.pull(1, spec, "2 * n")
	if out, err := p.check(spec); err != nil {
		t.Fatalf("the right try, at home: %v\n%s", err, out)
	}
	p.handIn(url)
	if a := p.wants(desk.StateVerified, desk.NeedsMerge).Attention[0]; a.Pull != url || a.Coverage == nil || a.Coverage.Run != 1 {
		t.Fatalf("what waits for a merge: %+v", a)
	}

	// Once it has merged, the task is done, and its tests are the repository's.
	p.git(p.forge, "merge", "-q", "--squash", "refs/pull/1/head")
	p.git(p.forge, "commit", "-q", "-m", "Double doubles (#1)")
	p.did("found a merge", p.checker.Merged)
	p.wants(desk.StateMerged)
	if b, err := os.ReadFile(filepath.Join(p.forge, "calc", "double_test.go")); err != nil || string(b) != doubles {
		t.Fatalf("the locked test in the repository: %q, %v", b, err)
	}

	// Someone reverts it. The task is back, and whoever takes it reads that.
	p.advance(time.Minute)
	p.git(p.forge, "revert", "--no-edit", "HEAD")
	p.did("found a revert", p.checker.Reverted)
	p.wants(desk.StateOpen)
	if brief, _ := p.next(); !strings.Contains(brief, "Merged after passing every check, and then reverted:\n- "+url) {
		t.Fatalf("the brief after a revert:\n%s", brief)
	}
}

// Where a problem's rules lock its tests, a task goes from its files in the
// repository to a pull request that waits for a merge, and no person does a
// thing on the way. The first tests let a wrong fix through, and go back to
// their writer. The first attack on the next ones has too few fakes that run,
// so the rules wait for more.
func TestDeskLocksByRules(t *testing.T) {
	t.Parallel()
	p := newRealDesk(t)
	p.open("  lockAfterAttacks: 2\n")
	locks := func(want int) {
		t.Helper()
		if n, err := p.rules.LockAll(t.Context()); n != want || err != nil {
			t.Fatalf("the rules lock %d specs, %v; want %d", n, err, want)
		}
	}

	// Both agents wait from the start, each for its own kind of work.
	attacker := p.signIn("antigravity", "gemini-3.8-pro")
	stands := p.seat("review", "-problem", "app", "-wait", "1h", "-config", attacker)
	stands.rest()
	p.agent = p.signIn("claude-code", "claude-opus-5")
	dir := filepath.Join(t.TempDir(), "task")
	waits := p.seat("next", "-problem", "app", "-dir", dir, "-wait", "1h", "-config", p.agent)
	waits.rest()

	// These tests only ever double 2.
	p.tests(strings.Replace(doubles, "rand.IntN(1000) - 500", "rand.IntN(1) + 2", 1))
	p.publish()
	if err := stands.ends(); err != nil || !strings.Contains(stands.out.String(), "Locks: ") {
		t.Fatalf("the agent that waited for tests to attack: %v\n%s%s", err, stands.out.String(), stands.log.String())
	}
	p.attack(attacker, "4", "0", "n + 1")
	if a := p.wants(desk.StateNoLock, desk.NeedsSpec).Attention[0]; !strings.Contains(a.Detail, "returns-1") || !strings.Contains(a.Detail, "1 of the 2 attacks") {
		t.Fatalf("what the board asks the tests' writer for: %+v", a)
	}
	locks(0)

	p.tests(doubles)
	p.publish()
	p.wants(desk.StateNoLock)
	fakes := filepath.Join(t.TempDir(), "attack")
	if out := p.must("review", "-problem", "app", "-dir", fakes, "-config", attacker); !strings.Contains(out, "returns-1") {
		t.Fatalf("the new tests to attack:\n%s", out)
	}
	p.attack(attacker, "0", "n + x", "3 * n") // tried before, doesn't build, new
	p.wants(desk.StateNoLock)
	if out := p.must("locks", "-problem", "app", "-guest", p.desk.URL); !strings.Contains(out, "\nFakes that got past earlier versions of a spec, on its newest:\n  doubles: 1 caught\n") {
		t.Fatalf("the checker tries what got past the first tests, though nobody sent it again:\n%s", out)
	}
	locks(0)
	if out := p.must("review", "-problem", "app", "-config", attacker); !strings.Contains(out, "Attacked before: ") {
		t.Fatalf("the same tests again:\n%s", out)
	}
	p.attack(attacker, "n + 4", "-n")
	locks(1)

	if err := waits.ends(); err != nil || !strings.Contains(waits.out.String(), "locked by the problem's rules after 2 attacks") {
		t.Fatalf("the agent that waited for a task: %v\n%s%s", err, waits.out.String(), waits.log.String())
	}
	if ts := p.wants(desk.StateLeased); ts.LockedAfterAttacks != 2 || ts.Gap != nil {
		t.Fatalf("the task's lock: after %d attacks, with the gap %+v", ts.LockedAfterAttacks, ts.Gap)
	}
	p.handIn(p.pull(1, filepath.Join(dir, "task.yaml"), "2 * n"))
	p.wants(desk.StateVerified, desk.NeedsMerge)
}

// An item that a person adds in two sentences becomes a change that passed its
// check and that somebody has read, and all that they do on the way is to answer
// a question. Two of their agents, on models of different families, only ever ask
// for work, and nobody tells them what kind.
// One gets the item to write its tests, and the other one those to attack. The
// first tests let a wrong fix through, so their writer gets them back with it,
// and writes others that catch it. The rules lock those, though a wrong fix gets
// past them too. Then the agent that attacked them makes the change, since nobody
// does that for their own tests, and the one that wrote them reads it, since
// nobody does that for their own change.
func TestDeskFromItemToChange(t *testing.T) {
	t.Parallel()
	p := newRealDesk(t)
	p.repository("  lockAfterAttacks: 2\n")
	p.commit("An app")
	p.must("open", "-problem", "app", "-repo", p.clone, "-yes", "-token-file", p.owner(), "-desk", p.desk.URL)
	claude, gemini := p.signIn("claude-code", "claude-opus-5"), p.signIn("antigravity", "gemini-3.8-pro")
	right := p.diff("2 * n")
	const (
		toWrite  = "You hold task doubles of problem app, to write its tests."
		toAttack = " of task doubles (problem app); 1 spec waits for an attack."
		wants    = "Double gives back what it gets. It should give back twice that."
	)

	claudeGets := p.waits(claude)
	p.must("add", "-problem", "app", "-task", "doubles", "-title", "Double doubles", "-wants", wants, "-yes", "-token-file", p.owner(), "-desk", p.desk.URL)
	first := claudeGets(toWrite, "\nAsked for: "+wants+"\n")
	// It asks what the item leaves open, and goes on. The answer is there by the
	// time that it has written its tests.
	p.must("say", "-problem", "app", "-task", "doubles", "-question", "-text", "Of negative numbers too?", "-config", claude)
	asked := p.wants(desk.StateNoLock, desk.NeedsReply).Attention[0].Note
	p.must("say", "-problem", "app", "-answers", asked, "-text", "Of every int.", "-token-file", p.owner(), "-desk", p.desk.URL)
	geminiGets := p.waits(gemini)
	p.fillIn(first, "Double doubles.", "Double returns twice its argument.", "Double(n) is n+n.", "TestDouble", "double_test.go")
	said := p.writes(claude, first, "double_test.go", strings.Replace(doubles, "rand.IntN(1000) - 500", "rand.IntN(1) + 2", 1), right) // only ever doubles 2
	if !strings.Contains(said, "You asked:\n    Of negative numbers too?\nThe answer:\n    Of every int.\n") {
		t.Fatalf("the author publishes its tests without the answer:\n%s", said)
	}

	claudeGets = p.waits(claude) // for something other than its own tests to attack
	geminiGets(toAttack)
	p.sees("antigravity", "attacks the tests of doubles")
	p.attack(gemini, "4", "0", "n + 1")
	second := claudeGets(toWrite, "returns-1", "\nWrote the last spec file and its test to ", ", and the wrong fix to catch to ")
	geminiGets = p.waits(gemini)
	if said := p.writes(claude, second, "double_test.go", doubles, right, "-fake", filepath.Join(second, "fakes", "returns-1.diff")); said != "" {
		t.Errorf("the author hears it again:\n%s", said)
	}

	claudeGets = p.waits(claude) // for something other than its own tests again
	geminiGets(toAttack)
	p.attack(gemini, "n + 4", "-n", "min(2 * n, 998)")
	if n, err := p.rules.LockAll(t.Context()); n != 1 || err != nil {
		t.Fatalf("the rules lock %d specs, %v; want the second version", n, err)
	}
	if ts := p.wants(desk.StateOpen); ts.Tokens != 80000 || len(ts.Writes) != 2 {
		t.Fatalf("what its tests took: %d tokens, by %+v", ts.Tokens, ts.Writes)
	}
	change := filepath.Join(t.TempDir(), "change")
	out := p.must("work", "-problem", "app", "-dir", change, "-config", gemini)
	for _, want := range []string{"You hold task doubles of problem app. ", wants, "\nWrote the spec file and its locked tests to " + change + "."} {
		if !strings.Contains(out, want) {
			t.Fatalf("the change to make lacks %q:\n%s", want, out)
		}
	}
	p.agent = gemini
	p.handIn(p.pull(1, filepath.Join(change, "task.yaml"), "2 * n"))
	p.wants(desk.StateVerified, desk.NeedsMerge)

	// The repository has nothing about the task, so its CI takes the tests from the
	// desk to check the pull request.
	spec, err := p.problems("task", "-body", p.file("body.md", "Doubles it.\n\nTask: problems/app/doubles\n"), "-repo", p.clone, "-guest", p.desk.URL, "-dir", filepath.Join(t.TempDir(), "ci"))
	if err != nil {
		t.Fatal(err)
	}
	if out, err := p.check(strings.TrimSuffix(spec, "\n")); err != nil || !strings.HasPrefix(out, "hand-in for doubles passed") {
		t.Fatalf("the pull request's own check: %v\n%s", err, out)
	}

	// The change comes with the wrong fix that passes its tests, and with the
	// commands that show it in a clone of the repository.
	const toRead = "Read the change for task doubles of problem app; 1 change waits for you to read.\n"
	read := claudeGets(toRead, "\nAsked for: "+wants+"\n", "\n- Somebody asked: Of negative numbers too?\n", ", and the wrong fix that passes them to ")
	p.sees("claude-code", "reads the change for doubles")
	if _, err := os.Stat(filepath.Join(read, "fakes", "returns-3.diff")); err != nil {
		t.Error(err)
	}
	out = p.must("read", "-problem", "app", "-config", claude) // once more, and it is the same one
	_, commands, _ := strings.Cut(out, " and shows it:\n")
	shows := strings.SplitN(commands, "\n", 3)
	if !strings.HasPrefix(out, toRead) || len(shows) != 3 {
		t.Fatalf("the change to read:\n%s", out)
	}
	clone := filepath.Join(t.TempDir(), "clone")
	p.git(t.TempDir(), "clone", "-q", p.forge, clone)
	p.git(clone, strings.Fields(shows[0])[1:]...)
	if diff := p.git(clone, strings.Fields(shows[1])[1:]...); !strings.Contains(diff, "\n+func Double(n int) int { return 2 * n }\n") || !strings.Contains(diff, "\n+++ b/calc/double_test.go\n") {
		t.Fatalf("%s shows:\n%s", shows[1], diff)
	}

	// What it found stands beside the change, and it goes on waiting for work.
	var to desk.Changes
	if err := json.Unmarshal([]byte(p.must("changes", "-problem", "app", "-json", "-guest", p.desk.URL)), &to); err != nil || len(to.Changes) != 1 {
		t.Fatalf("the changes: %+v, %v", to, err)
	}
	const found = "I tried 499, 500 and the largest int. It is n+n for each."
	p.must("read", "-problem", "app", "-handin", to.Changes[0].Handin, "-text", found, "-tokens", "9000", "-config", claude)
	p.sees("claude-code", "read the change for doubles")
	if out := p.must("changes", "-problem", "app", "-guest", p.desk.URL); !strings.Contains(out, "\n  claude-code (own, claude-opus-5), which also wrote its tests, read it and has no objection: "+found+"\n") {
		t.Fatalf("what a person reads before they decide:\n%s", out)
	}
	if ts := p.wants(desk.StateVerified, desk.NeedsMerge); ts.Tokens != 89000 {
		t.Errorf("the task took %d tokens; want what its tests and the reading did", ts.Tokens)
	}
	p.waits(claude)
}

// quadruples is a test of a Quadruple that the app doesn't have yet, and withQuadruple the
// app's one file with one that returns this.
const quadruples = "package calc\n\nimport \"testing\"\n\nfunc TestQuadruple(t *testing.T) {\n\tfor n := -500; n < 500; n++ {\n\t\tif Quadruple(n) != 4*n {\n\t\t\tt.Fatalf(\"Quadruple(%d) = %d\", n, Quadruple(n))\n\t\t}\n\t}\n}\n"

func withQuadruple(returns string) string {
	return calc("2 * n") + "\nfunc Quadruple(n int) int { return " + returns + " }\n"
}

// What the item of the next tests asks for, and what each of its two parts does.
const (
	wantsBoth = "Double gives back what it gets. It should give back twice that, and Quadruple four times."
	wantsOne  = "Double(n) is n+n for every int."
	wantsTwo  = "There is a Quadruple(n), which is four times n. It calls Double."
	inTwo     = `[{"title": "Double doubles", "wants": "` + wantsOne + `"}, {"title": "Quadruple", "wants": "` + wantsTwo + `", "after": [1]}]`
)

// tooBig has the person of a problem without tasks add an item, doubles, which an agent
// gets to write its tests. names has whoever has it give it back in parts.
func (p *realDesk) tooBig(agent string) (names func(agent, parts, why string)) {
	p.t.Helper()
	p.repository("  lockAfterAttacks: 1\n")
	p.commit("An app")
	p.must("open", "-problem", "app", "-repo", p.clone, "-yes", "-token-file", p.owner(), "-desk", p.desk.URL)
	p.must("add", "-problem", "app", "-task", "doubles", "-title", "Double and Quadruple", "-wants", wantsBoth, "-yes", "-token-file", p.owner(), "-desk", p.desk.URL)
	p.task = "doubles"
	if out := p.must("work", "-problem", "app", "-config", agent); !strings.HasPrefix(out, "You hold task doubles of problem app, to write its tests.") {
		p.t.Fatalf("the item to write tests for:\n%s", out)
	}
	return func(agent, parts, why string) {
		p.t.Helper()
		if out := p.must("release", "-task", "doubles", "-parts", p.file("parts.json", parts), "-note", why, "-config", agent); !strings.HasPrefix(out, "Gave task doubles back.") {
			p.t.Fatalf("release says %q", out)
		}
		if ts := p.wants(desk.StateNoLock, desk.NeedsSplit); ts.Attention[0].Turn != desk.TurnJudge {
			p.t.Fatalf("a person is asked at once: %+v", ts.Attention)
		}
	}
}

// A person can say yes to the parts of an item before an agent does, and whoever waits for
// work gets the first one at that.
func TestDeskYesToParts(t *testing.T) {
	t.Parallel()
	p := newRealDesk(t)
	claude, gemini := p.signIn("claude-code", "claude-opus-5"), p.signIn("antigravity", "gemini-3.8-pro")
	names := p.tooBig(claude)
	names(claude, inTwo, "Two functions, each with tests of its own.")
	asked := p.status().Attention[0].Note
	p.advance(time.Minute)
	s := p.seat("work", "-problem", "app", "-only", "tests", "-wait", "1h", "-config", gemini)
	s.rest()
	p.sees("antigravity", "waits for work")
	if out := p.must("tasks", "-problem", "app", "-guest", p.desk.URL); !strings.Contains(out, "\n  doubles  Double and Quadruple\n      1. Double doubles\n         "+wantsOne+"\n      2. Quadruple (after 1)\n         "+wantsTwo+"\n") {
		t.Fatalf("what the person says yes to:\n%s", out)
	}
	if out := p.must("say", "-problem", "app", "-answers", asked, "-text", "Yes.", "-token-file", p.owner(), "-desk", p.desk.URL); !strings.Contains(out, "double-doubles") {
		t.Fatalf("saying yes says %q", out)
	}
	if err := s.ends(); err != nil || !strings.Contains(s.out.String(), "You hold task double-doubles of problem app, to write its tests.") {
		t.Fatalf("whoever waited gets %v\n%s%s", err, s.out.String(), s.log.String())
	}
	p.wants(desk.StateInParts)
	if out := p.must("tasks", "-problem", "app", "-guest", p.desk.URL); !strings.Contains(out, "\nToo big for one change, so made in parts:\n  doubles  Double and Quadruple\n      double-doubles: waiting for a lock\n      quadruple: waits for double-doubles\n") {
		t.Fatalf("the board says\n%s", out)
	}
}

// An item that is too big for one change goes the whole way, too, and the person has
// nothing to do but to merge. The agent that gets it to write its tests names the parts
// that it would make it in, and the other one, on another model, says whether to: first no,
// since nobody asked for one of them, and then yes. Each part is a task of its own then,
// with its own tests, attack and change, and both agents take whatever there is to do.
// Nobody gets the second part before the first is on the main branch, and once both are,
// the item is done.
func TestDeskItemInParts(t *testing.T) {
	t.Parallel()
	p := newRealDesk(t)
	claude, gemini := p.signIn("claude-code", "claude-opus-5"), p.signIn("antigravity", "gemini-3.8-pro")
	names := p.tooBig(claude)

	// judges has gemini, which waited, say what it is told to, once it has read the parts.
	judges := func(gets func(says ...string) string, says string, change ...string) string {
		t.Helper()
		gets("Judge the parts that an agent would make item doubles of problem app in; 1 item with parts waits for you.\n", "\nAsked for: "+wantsBoth+"\n")
		p.sees("antigravity", "judges the parts that an agent would make doubles in")
		out := p.must("work", "-problem", "app", "-config", gemini) // it asks again, and gets the same
		_, line, _ := strings.Cut(out, "\n  flyerbase desk split ")
		line, _, _ = strings.Cut(line, "\n")
		return p.must(append([]string{"split"}, words(t, strings.NewReplacer(append(change, "WHY", says)...).Replace(line))...)...)
	}
	geminiGets := p.waits(gemini)
	names(claude, `[{"title": "Double doubles", "wants": "`+wantsOne+`"}, {"title": "A page for it", "wants": "It has a field for the number."}]`, "It has two functions, and people want to see them.")
	claudeGets := p.waits(claude)
	if out := judges(geminiGets, "Nobody asked for a page, and Quadruple is missing.", "-agrees", "-disagrees"); out != "Item doubles of problem app goes to whoever writes its tests next, who reads what you said.\n" {
		t.Fatalf("a no says %q", out)
	}
	claudeGets("You hold task doubles of problem app, to write its tests.", "\n    They would have made it in these parts:\n    1. Double doubles\n        "+wantsOne+"\n    2. A page for it\n",
		"\n    An agent on another model (gemini-3.8-pro) judged those, and said no: Nobody asked for a page, and Quadruple is missing.\n")
	geminiGets = p.waits(gemini)
	names(claude, inTwo, "Two functions, each with tests of its own.")
	if out := judges(geminiGets, "They are all of it, and Quadruple calls Double."); out != "Item doubles of problem app is made in parts now, and each is a task of its own: double-doubles and quadruple.\n" {
		t.Fatalf("a yes says %q", out)
	}
	if ts := p.wants(desk.StateInParts); ts.Split.Agreed.Agent != "client:antigravity:bob" || ts.Split.Agreed.Says != "They are all of it, and Quadruple calls Double." {
		t.Fatalf("the board has the yes as %+v", ts.Split.Agreed)
	}

	// goes has a part go the whole way, from the draft in dir: author writes its tests,
	// other attacks them and makes the change, and the person merges it.
	goes := func(n int, author, other, dir, body, test, name string, right string, wrong ...string) {
		t.Helper()
		p.fillIn(dir, "It does.", "It is there.", "It holds.", test, name)
		p.writes(author, dir, name, body, p.diffTo(right))
		p.must("work", "-problem", "app", "-config", other)
		p.sees(p.clients[other], "attacks the tests of "+p.task)
		var fakes []string
		for _, code := range wrong {
			fakes = append(fakes, p.diffTo(code))
		}
		p.attackWith(other, fakes...)
		if n, err := p.rules.LockAll(t.Context()); n != 1 || err != nil {
			t.Fatalf("the rules lock %d specs, %v; want those of %s", n, err, p.task)
		}
		p.wants(desk.StateOpen)
		p.advance(time.Minute)
		change := filepath.Join(t.TempDir(), "change")
		if out := p.must("work", "-problem", "app", "-dir", change, "-config", other); !strings.Contains(out, "You hold task "+p.task+" of problem app. ") {
			t.Fatalf("the change to make:\n%s", out)
		}
		p.agent = other
		p.handIn(p.pullWith(n, filepath.Join(change, "task.yaml"), right))
		p.wants(desk.StateVerified, desk.NeedsMerge)
	}
	merges := func(n int) {
		t.Helper()
		p.git(p.forge, "merge", "-q", "--squash", fmt.Sprintf("refs/pull/%d/head", n))
		p.git(p.forge, "commit", "-q", "-m", fmt.Sprintf("%s (#%d)", p.task, n))
		p.git(p.clone, "fetch", "-q", "origin")
		p.git(p.clone, "checkout", "-q", "--detach", "origin/main")
		p.did("found a merge", p.checker.Merged)
		p.wants(desk.StateMerged)
	}

	p.task = "double-doubles"
	p.advance(time.Minute)
	dir := filepath.Join(t.TempDir(), "first")
	out := p.must("work", "-problem", "app", "-dir", dir, "-config", gemini)
	for _, want := range []string{"You hold task double-doubles of problem app, to write its tests.", "\nAsked for: " + wantsOne + "\n", "\nPart of: Double and Quadruple (doubles), which is too big for one change",
		"\nWhat they are for together: " + wantsBoth + "\n", "\n- Double doubles (double-doubles): this task\n- Quadruple (quadruple): after Double doubles\n"} {
		if !strings.Contains(out, want) {
			t.Fatalf("the first part:\n%s\nwant in it %q", out, want)
		}
	}
	goes(1, gemini, claude, dir, doubles, "TestDouble", "double_test.go", calc("2 * n"), calc("4"), calc("0"), calc("n + 1"))

	// Nobody gets the second part before the first one has merged.
	p.advance(time.Minute)
	if _, _, err := p.run("work", "-problem", "app", "-only", "tests", "-config", claude); err == nil {
		t.Fatal("the second part goes out before the first one is there")
	}
	claudeGets = p.waits(claude)
	merges(1)
	p.task = "quadruple"
	dir = claudeGets("You hold task quadruple of problem app, to write its tests.", "\n- Double doubles (double-doubles): done\n- Quadruple (quadruple): this task, after Double doubles\n")
	goes(2, claude, gemini, dir, quadruples, "TestQuadruple", "quadruple_test.go", withQuadruple("Double(Double(n))"), withQuadruple("0"), withQuadruple("n"), withQuadruple("n + 4"))
	merges(2)
	p.task = "doubles"
	if ts := p.wants(desk.StateMerged); !slices.Equal(ts.Parts, []string{"double-doubles", "quadruple"}) {
		t.Errorf("the item's parts are %q", ts.Parts)
	}
}

// lateDouble is a test that shows what is wrong with a change that doubles nothing
// above 998, and saysLate what an agent that reads such a change says about it.
const (
	lateDouble = "package calc\n\nimport \"testing\"\n\nfunc TestDoubleLarge(t *testing.T) {\n\tif n := Double(1000); n != 2000 {\n\t\tt.Fatalf(\"Double(1000) = %d\", n)\n\t}\n}\n"
	saysLate   = "Double(1000) gives 998. It should be 2000."
)

// objection has a change pass that is wrong in a way that its tests miss, and an
// agent on another model read it and bring a test that shows it, as the desk tells
// it to: from the first word to the checker's. It returns the clone that the agent
// works in and the command that shows the test, and what follows a text beside the
// objection, where a person reads about the change.
func (p *realDesk) objection() (clone, show string, beside func(want string) string) {
	p.t.Helper()
	p.open("  lockAfterAttacks: 1\n")
	p.publish()
	reader := p.signIn("antigravity", "gemini-3.8-pro")
	p.must("review", "-problem", "app", "-config", reader)
	p.attack(reader, "n + 4", "-n", "min(2 * n, 998)")
	if n, err := p.rules.LockAll(p.t.Context()); n != 1 || err != nil {
		p.t.Fatalf("the rules lock %d specs, %v; want one", n, err)
	}
	p.wants(desk.StateOpen)
	p.agent = p.signIn("claude-code", "claude-opus-5")
	_, spec := p.next()
	p.handIn(p.pull(1, spec, "max(min(2 * n, 998), -1000)"))
	p.wants(desk.StateVerified, desk.NeedsMerge)

	// The reader does what the desk tells it to, in a clone of its own.
	p.advance(time.Minute)
	dir, clone := filepath.Join(p.t.TempDir(), "change"), filepath.Join(p.t.TempDir(), "clone")
	p.git(p.t.TempDir(), "clone", "-q", p.forge, clone)
	commands := p.told(clone, dir, reader, "WHAT YOU FOUND", saysLate)
	if len(commands) != 4 || !slices.Contains(commands[3], "-objects") { // the first one has no objection
		p.t.Fatalf("whoever reads the change is told to run %q", commands)
	}
	p.write(dir, "testdata/double_large_test.go", lateDouble)
	b, err := os.ReadFile(filepath.Join(dir, "task.yaml"))
	if err != nil {
		p.t.Fatal(err)
	}
	p.write(dir, "task.yaml", strings.NewReplacer("    mustPass:\n", "    - path: calc/double_large_test.go\n      source: testdata/double_large_test.go\n      sha256: \"\"\n    mustPass:\n",
		"      tests: [TestDouble]\n    keep", "      tests: [TestDouble, TestDoubleLarge]\n    keep").Replace(string(b)))
	for _, args := range commands[1:3] { // which put its hash in, and see the change fail it
		if out, err := p.problems(append(args[1:], map[string][]string{"pin": nil, "spec-check": {"-repo", clone}}[args[1]]...)...); err != nil {
			p.t.Fatalf("%v: %v\n%s", args, err, out)
		}
	}
	p.must(commands[3][1:]...)

	beside = func(want string) string {
		p.t.Helper()
		out := p.must("changes", "-problem", "app", "-guest", p.desk.URL)
		_, after, ok := strings.Cut(out, "\n  antigravity (own, gemini-3.8-pro) read it and OBJECTS: "+saysLate+"\n    "+want)
		if !ok {
			p.t.Fatalf("what a person reads before they decide lacks %q:\n%s", want, out)
		}
		return strings.TrimSpace(after)
	}
	beside("The checker is yet to run the tests that it brought on the change.\n")
	p.did("wrote a card", p.checker.Cards)
	show = beside("The change FAILS the tests that it brought, each time that the checker ran them: ./calc TestDoubleLarge failed\n" +
		"    This shows them, and how to make them the task's own: flyerbase ")
	p.wants(desk.StateVerified, desk.NeedsMerge) // which stops nothing by itself
	return clone, show, beside
}

// told has an agent ask for work on a finished change, with the files in dir, looks at
// the change in the agent's clone as the desk says how, and returns the commands of
// flyerbase's that it is told to run, with their placeholders filled in.
func (p *realDesk) told(clone, dir, agent string, fill ...string) (commands [][]string) {
	p.t.Helper()
	out := p.must("work", "-problem", "app", "-dir", dir, "-config", agent)
	var gits [][]string
	for _, line := range strings.Split(out, "\n") {
		if args, ok := strings.CutPrefix(line, "  git "); ok {
			gits = append(gits, strings.Fields(args))
		} else if args, ok := strings.CutPrefix(line, "  flyerbase "); ok && !strings.HasPrefix(args, "desk work ") {
			commands = append(commands, words(p.t, strings.NewReplacer(fill...).Replace(args)))
		}
	}
	if len(gits) != 2 {
		p.t.Fatalf("the change to look at:\n%s", out)
	}
	p.git(clone, gits[0]...)
	if diff := p.git(clone, gits[1]...); !strings.Contains(diff, "998") {
		p.t.Fatalf("the change:\n%s", diff)
	}
	return commands
}

// A change can pass every locked test and still be wrong. An agent on a model of
// another family reads it, says so and brings a test that shows it. Nobody has to
// take its word: the checker runs that test on the change, and what came of it
// stands beside the objection. Once the test is locked, the change no longer
// counts, and the next one has to pass it too.
func TestDeskObjectionWithATest(t *testing.T) {
	t.Parallel()
	p := newRealDesk(t)
	_, show, _ := p.objection()

	// The person thinks that the task asks for this too.
	out := p.must(append(words(t, show)[1:], "-guest", p.desk.URL)...)
	_, locks, _ := strings.Cut(out, "\nflyerbase desk confirm ")
	if !strings.Contains(out, "\nfunc TestDoubleLarge(t *testing.T) {\n") || locks == "" {
		t.Fatalf("the tests that the reader brought:\n%s", out)
	}
	p.must(append([]string{"confirm", "-yes", "-token-file", p.owner(), "-desk", p.desk.URL}, words(t, strings.TrimSpace(locks))...)...)
	p.wants(desk.StateOpen)
	if out := p.must("changes", "-problem", "app", "-guest", p.desk.URL); !strings.Contains(out, "nothing that passed waits for the main branch") {
		t.Fatalf("the change that fails the task's tests still counts:\n%s", out)
	}
	_, spec := p.next()
	p.handIn(p.pull(2, spec, "2 * n"))
	p.wants(desk.StateVerified, desk.NeedsMerge)
}

// With a second agent, no person has to come for that. Here it is the one that made
// the change. When it asks for work, it is told of the objection, runs the test that
// came with it on the change, and agrees. So the change goes back, and the next one
// has to pass that test.
func TestDeskTwoAgentsSendAChangeBack(t *testing.T) {
	t.Parallel()
	p := newRealDesk(t)
	clone, _, beside := p.objection()
	p.advance(time.Minute)
	dir := filepath.Join(t.TempDir(), "objection")
	commands := p.told(clone, dir, p.agent, "'WHY'", "'The task says that Double doubles.'")
	if len(commands) != 2 || !slices.Contains(commands[0], "spec-check") || !slices.Contains(commands[1], "judge") {
		t.Fatalf("whoever judges the objection is told to run %q", commands)
	}
	if out, err := p.problems(append(commands[0][1:], "-repo", clone)...); err != nil || !strings.Contains(out, "./calc TestDoubleLarge failed") {
		t.Fatalf("running the tests on the change: %v\n%s", err, out)
	}
	beside("The change FAILS the tests that it brought, each time that the checker ran them: ./calc TestDoubleLarge failed\n    This shows them")
	if out, want := p.must(commands[1][1:]...), "The change for task doubles of problem app goes back. The tests are the task's own now, so the next change has to pass them.\n"; out != want {
		t.Fatalf("it is told %q, want %q", out, want)
	}
	p.wants(desk.StateOpen)
	if out, want := p.must("tasks", "-problem", "app", "-guest", p.desk.URL), "\n      two agents: It fails tests that an agent brought with its objection, and another agent agrees with them: "+saysLate+"\n"; !strings.Contains(out, want) {
		t.Fatalf("the board doesn't say why the change is back:\n%s", out)
	}
	brief, spec := p.next()
	if want := "Turned down by two agents, with a test that it fails and that you have to pass, though it had passed every check before:\n"; !strings.Contains(brief, want) || !strings.Contains(brief, saysLate) {
		t.Fatalf("the next brief lacks %q or why:\n%s", want, brief)
	}
	p.handIn(p.pull(2, spec, "max(min(2 * n, 998), -1000)"))
	p.wants(desk.StateOpen) // since it is the same again
	p.next()
	p.handIn(p.pull(3, spec, "2 * n"))
	p.wants(desk.StateVerified, desk.NeedsMerge)
}

// An agent that needs to know something asks on the board and goes on, or waits.
// Its person sees there that somebody has to answer, and does. The answer
// reaches the agent by itself, and so does what its person tells it while it
// waits for work: nobody carries anything from one to the other.
func TestDeskAskAndAnswer(t *testing.T) {
	t.Parallel()
	p := newRealDesk(t)
	p.repository("  lockAfterAttacks: 2\n")
	p.commit("An app")
	p.must("open", "-problem", "app", "-repo", p.clone, "-yes", "-token-file", p.owner(), "-desk", p.desk.URL)
	p.must("add", "-problem", "app", "-task", "doubles", "-title", "Double doubles", "-wants", "Double gives back twice what it gets.", "-yes", "-token-file", p.owner(), "-desk", p.desk.URL)
	claude, gemini := p.signIn("claude-code", "claude-opus-5"), p.signIn("antigravity", "gemini-3.8-pro")
	p.must("work", "-problem", "app", "-config", claude)

	// question is the one that the board says a person has to answer, which has
	// this text, and answers has the owner answer it.
	question := func(text string) (id string) {
		t.Helper()
		ts := p.wants(desk.StateNoLock, desk.NeedsReply)
		if a := ts.Attention[0]; a.Detail != "An agent asks: "+text {
			t.Fatalf("the board says %+v", a)
		}
		return ts.Attention[0].Note
	}
	answers := func(id, text string) {
		t.Helper()
		p.must("say", "-problem", "app", "-answers", id, "-text", text, "-token-file", p.owner(), "-desk", p.desk.URL)
	}
	said := func(asked, text string) string {
		return "from your person, who owns the problem, at " + p.clock().UTC().Format(time.RFC3339) + ", about task doubles. You asked:\n    " + asked + "\nThe answer:\n    " + text + "\n"
	}

	// It waits for this one.
	s := p.seat("say", "-problem", "app", "-task", "doubles", "-text", "Of negative numbers too?", "-question", "-wait", "1h", "-config", claude)
	s.rest()
	p.advance(time.Minute)
	id := question("Of negative numbers too?")
	answers(id, "Of every int.")
	if err := s.ends(); err != nil || !strings.Contains(s.log.String(), said("Of negative numbers too?", "Of every int.")) || !strings.HasSuffix(s.log.String(), "\nThat answers your question "+id+".\n") {
		t.Fatalf("whoever waited for the answer: %v\n%s%s", err, s.out.String(), s.log.String())
	}

	// It goes on after this one, and the answer comes with what it does next.
	p.advance(time.Minute)
	p.must("say", "-problem", "app", "-task", "doubles", "-text", "Of large ones?", "-question", "-config", claude)
	id = question("Of large ones?")
	answers(id, "They overflow.")
	p.wants(desk.StateNoLock)
	beats := func() string {
		t.Helper()
		_, log, err := p.run("heartbeat", "-task", "doubles", "-config", claude)
		if err != nil {
			t.Fatal(err)
		}
		return log
	}
	if log := beats(); !strings.Contains(log, said("Of large ones?", "They overflow.")) {
		t.Fatalf("its heartbeat brings %q", log)
	}
	if log := beats(); log != "" {
		t.Errorf("its next one brings %q", log)
	}

	// It can't write the tests without this one, so it gives the item back and
	// waits for work. The answer brings the item back to it, with all that was
	// said about it.
	p.advance(time.Minute)
	if out := p.must("release", "-task", "doubles", "-why", "unclear", "-note", "Does it give back an int?", "-config", claude); !strings.HasPrefix(out, "Gave task doubles back. Question app-") {
		t.Fatalf("given back as unclear: %s", out)
	}
	a := p.wants(desk.StateNoLock, desk.NeedsAnswer).Attention[0]
	if a.Detail != "Whoever was to write its tests asks: Does it give back an int?" {
		t.Fatalf("the board says %+v", a)
	}
	s = p.seat("work", "-problem", "app", "-wait", "1h", "-config", claude)
	s.rest()
	p.advance(time.Minute)
	answers(a.Note, "It does.")
	if err := s.ends(); err != nil || !strings.Contains(s.log.String(), said("Does it give back an int?", "It does.")) {
		t.Fatalf("whoever gave it back waited: %v\n%s%s", err, s.out.String(), s.log.String())
	}
	for _, qa := range [][2]string{{"Of negative numbers too?", "Of every int."}, {"Of large ones?", "They overflow."}, {"Does it give back an int?", "It does."}} {
		if !regexp.MustCompile(`- Somebody asked: ` + regexp.QuoteMeta(qa[0]) + `\n +The answer of the problem's owner \([^)]+\): ` + regexp.QuoteMeta(qa[1]) + `\n`).MatchString(s.out.String()) {
			t.Errorf("its brief doesn't say %q to %q:\n%s", qa[1], qa[0], s.out.String())
		}
	}

	// Its person has something to say to the other one, which has nothing to do.
	p.advance(time.Minute)
	s = p.seat("work", "-problem", "app", "-wait", "1h", "-config", gemini)
	s.rest()
	p.sees("antigravity", "waits for work")
	p.must("say", "-problem", "app", "-to", "antigravity", "-text", "Stop for today.", "-token-file", p.owner(), "-desk", p.desk.URL)
	if err := s.ends(); !errors.Is(err, errDeskRefused) || !strings.Contains(s.log.String(), "from your person, who owns the problem, at "+p.clock().UTC().Format(time.RFC3339)+":\n    Stop for today.\n") {
		t.Fatalf("whoever waited for work: %v\n%s%s", err, s.out.String(), s.log.String())
	}
}

// A pull request that passed comes back to the agents when it no longer
// merges, and when the person turns it down.
func TestDeskPullRequestComesBack(t *testing.T) {
	t.Parallel()
	p := newRealDesk(t)
	p.open("")
	p.publish()

	// No agent waits, so the board asks for one.
	p.advance(desk.AttackWithin + time.Minute)
	if a := p.wants(desk.StateNoLock, desk.NeedsAttack).Attention[0]; a.Tell != "Read "+p.desk.URL+"/join.txt and work on problem app." {
		t.Fatalf("what the board says to tell an agent: %+v", a)
	}
	attacker := p.signIn("antigravity", "gemini-3.8-pro")
	if out := p.must("review", "-problem", "app", "-config", attacker); !strings.Contains(out, "TestDouble") {
		t.Fatalf("the spec to attack:\n%s", out)
	}
	p.attack(attacker, "4")
	p.wants(desk.StateNoLock, desk.NeedsLock)
	p.lock()
	p.wants(desk.StateOpen)
	p.agent = p.signIn("claude-code", "claude-opus-5")
	_, spec := p.next()
	url := p.pull(1, spec, "2 * n")
	p.handIn(url)
	p.wants(desk.StateVerified, desk.NeedsMerge)

	// Something else merges first, on the same line.
	p.write(p.forge, "calc/calc.go", calc("n + 1"))
	p.git(p.forge, "commit", "-q", "-am", "Double counts one more")
	if n, err := p.checker.Conflicting(t.Context()); n != 0 || err != nil {
		t.Fatalf("put %d back at the first look, %v", n, err)
	}
	p.did("put a conflict back", p.checker.Conflicting)
	p.wants(desk.StateOpen)
	brief, _ := p.next()
	if !strings.Contains(brief, "Finished, but for a conflict: "+url+" passed every check, and then the branch changed.") {
		t.Fatalf("the brief after a conflict:\n%s", brief)
	}
	p.git(p.clone, "fetch", "-q", "origin")
	p.git(p.clone, "merge", "-q", "-X", "ours", "-m", "Bring it up to date", "origin/main")
	p.git(p.clone, "push", "-q", "origin", "HEAD:refs/pull/1/head")
	p.handIn(url)
	p.wants(desk.StateVerified, desk.NeedsMerge)

	const why = "Shift n to the left instead."
	p.must("reject", "-problem", "app", "-task", "doubles", "-why", why, "-yes", "-token-file", p.owner(), "-desk", p.desk.URL)
	p.wants(desk.StateOpen)
	if brief, _ := p.next(); !strings.Contains(brief, "Turned down in review, though each passed every check:\n- "+url+": "+why+"\n") {
		t.Fatalf("the brief after a no:\n%s", brief)
	}
}

// Where what passes collects on a branch, and a job takes what is approved from there
// to the main one, the person who owns the problem approves a change on the terminal.
// The job isn't here, so the test does to the repository what it would do.
func TestDeskApproveARelease(t *testing.T) {
	t.Parallel()
	p := newRealDesk(t)
	p.open("  branch: beta\n")
	p.publish()
	p.attack(p.signIn("antigravity", "gemini-3.8-pro"), "4")
	p.lock()
	p.agent = p.signIn("claude-code", "claude-opus-5")
	_, spec := p.next()
	p.handIn(p.pull(1, spec, "2 * n"))
	handin := p.wants(desk.StateVerified).Attempts[0].Handin

	// It is on beta, which says that the job there releases.
	state := beta.State{Problem: "app", Into: p.git(p.forge, "rev-parse", "main"), Releases: true,
		Changes: []beta.Change{{Task: "doubles", Handin: handin, Head: p.git(p.forge, "rev-parse", "refs/pull/1/head")}}}
	line, err := state.Line()
	if err != nil {
		t.Fatal(err)
	}
	p.git(p.forge, "checkout", "-q", "-b", "beta")
	p.git(p.forge, "merge", "-q", "--squash", "refs/pull/1/head")
	p.git(p.forge, "commit", "-q", "-m", "Double doubles (#1)\n\n"+beta.ChangeLine(handin))
	p.git(p.forge, "commit", "-q", "--allow-empty", "-m", "What is on it\n\n"+line)
	p.git(p.forge, "checkout", "-q", "main")
	p.did("found it on beta", p.checker.Merged)
	p.wants(desk.StateMerged)
	const asks = "Approve what should be on the main branch. This shows what each change does, and asks: flyerbase desk approve -problem app -all"
	if out := p.must("tasks", "-problem", "app", "-guest", p.desk.URL); !strings.Contains(out, asks) {
		t.Fatalf("what the board asks for, with a change on beta:\n%s", out)
	}

	owner := func(answer string, args ...string) (out, shown string) {
		t.Helper()
		out, shown, err := p.runIn(answer, append([]string{"approve", "-problem", "app", "-token-file", p.owner(), "-desk", p.desk.URL}, args...)...)
		if err != nil {
			t.Fatalf("approve %q: %v", args, err)
		}
		return out, shown
	}
	approved := func(is bool) {
		t.Helper()
		_, change, _ := strings.Cut(p.must("changes", "-problem", "app", "-guest", p.desk.URL), "\ndoubles  ")
		says := regexp.MustCompile(`\n  Approved by bob .+ ago, so it goes to the main branch by itself\.\n`).MatchString(change)
		if says != is || strings.Contains(change, "flyerbase desk approve") == is {
			t.Fatalf("approved is %v, and the change says\n%s", is, change)
		}
		if out := p.must("tasks", "-problem", "app", "-guest", p.desk.URL); strings.Contains(out, asks) == is {
			t.Fatalf("approved is %v, and the board says\n%s", is, out)
		}
	}
	approved(false)
	if out, shown := owner("y\n", "doubles"); out != "Approved: doubles. It goes to the main branch by itself, once the repository's own checks pass with it.\n" ||
		!strings.HasPrefix(shown, "Approve 1 change of problem app for the main branch, as bob:\n\ndoubles  Double doubles\n") || !strings.Contains(shown, "Passed: ./calc TestDouble") {
		t.Fatalf("it said %q, and showed\n%s", out, shown)
	}
	approved(true)
	if out, shown := owner("", "-all"); out != "Nothing to approve: no change of problem app waits for that.\n" || shown != "" {
		t.Fatalf("a second time: %q, and it showed\n%s", out, shown)
	}
	p.advance(time.Minute)
	if out, _ := owner("", "-take-back", "-yes", "doubles"); !strings.HasPrefix(out, "Taken back: doubles.") {
		t.Fatalf("taking it back: %q", out)
	}
	approved(false)
	p.advance(time.Minute)
	owner("", "-yes", "-all")
	approved(true)

	// The job takes it to the main branch, and nobody can say anything about it any more.
	p.git(p.forge, "merge", "-q", "--ff-only", "beta~1")
	p.did("found the release", p.checker.Merged)
	if ts := p.wants(desk.StateMerged); ts.Released == nil || ts.Approved == nil || ts.Approved.By != "bob" {
		t.Fatalf("released %+v, approved %+v", ts.Released, ts.Approved)
	}
	if _, _, err := p.run("approve", "-problem", "app", "-token-file", p.owner(), "-desk", p.desk.URL, "-take-back", "-yes", "doubles"); err == nil ||
		err.Error() != "no change for task doubles waits for a release on problem app" {
		t.Fatalf("taking back what is released: %v", err)
	}
}

// An agent in Claude Code that never says a word about tokens has its work counted all
// the same. The board tells that from work that nobody counted, and once the budget is
// spent, nobody gets any more.
func TestDeskBudgetByItself(t *testing.T) {
	t.Parallel()
	p := newRealDesk(t)
	p.open("  lockAfterAttacks: 1\n  budget: 50000\n")
	p.publish()
	reviewer := p.signIn("antigravity", "gemini-3.8-pro")
	p.must("review", "-problem", "app", "-config", reviewer)
	p.attack(reviewer, "0", "3 * n", "n + 4")
	if n, err := p.rules.LockAll(t.Context()); n != 1 || err != nil {
		t.Fatalf("the rules lock %d specs, %v; want 1", n, err)
	}

	p.inSession(oneSession)
	p.agent = p.signIn("claude-code", "claude-opus-5")
	p.answers(700000) // before it had the task
	_, spec := p.next()
	p.answers(40000)
	p.must("heartbeat", "-task", "doubles", "-config", p.agent)
	if ts := p.status(); ts.Tokens != 40000 || ts.Holder == nil || ts.Holder.Tokens != 40000 {
		t.Fatalf("while it works, the task has %d tokens, by %+v", ts.Tokens, ts.Holder)
	}
	p.answers(5000)
	p.handIn(p.pull(1, spec, "2 * n"))
	ts := p.wants(desk.StateVerified, desk.NeedsMerge)
	if ts.Tokens != 45000 || ts.Untold != 1 || ts.Attempts[0].Tokens != 45000 {
		t.Fatalf("the task took %d tokens, %d pieces of work on it didn't say, and the try says %d", ts.Tokens, ts.Untold, ts.Attempts[0].Tokens)
	}
	const spent = " 45,000 of 50,000 tokens spent, and 1 piece of work didn't say what it took.\n"
	if out := p.must("tasks", "-problem", "app", "-guest", p.desk.URL); !strings.Contains(out, spent) {
		t.Fatalf("the board doesn't say %q:\n%s", spent, out)
	}

	// The other agent counts for itself.
	delete(p.env, "CLAUDE_CODE_SESSION_ID")
	p.must("read", "-problem", "app", "-handin", ts.Attempts[0].Handin, "-text", "It holds.", "-tokens", "6000", "-config", reviewer)
	for _, asks := range []string{"next", "review", "work"} {
		if _, _, err := p.run(asks, "-problem", "app", "-config", reviewer); err == nil ||
			err.Error() != "the desk refused: over budget: problem app has spent 51000 of its 50000 tokens; its owner can raise its budget" {
			t.Errorf("%s: %v", asks, err)
		}
	}
}

// ownWay is an agent that knows nothing but what its brief says and how to double. It goes
// by the kind of its work, which the name of its directory has.
const ownWay = `set -e
brief=$(dirname "$PWD")/brief
doubles() { printf 'package calc\n\nfunc Double(n int) int { return %s }\n\nfunc Triple(n int) int { return 3 * n }\n' "$1" > calc/calc.go; }
diffs() { doubles "$1"; git diff > "../$2.diff"; git checkout -q .; }
told() { sed -n "s/^ *flyerbase desk $1 .* -$2 \([^ ]*\) .*/\1/p" ../brief.md | head -n 1; }
case $(basename "$(dirname "$PWD")") in
*-tests-*)
	diffs '2 * n' right
	sed -e 's/AREA/calc/; s/WHAT PEOPLE NOTICE/Double doubles./; s/WHAT IS TRUE THEN/Double returns twice its argument./; s/id: ID/id: twice/' \
		-e 's/WHAT THE TESTS SHOW/Double(n) is n+n./; s/TestNAME/TestDouble/; s/NAME_test/double_test/; s/DIRECTORY/calc/' -e "s/COMMIT/$(git rev-parse HEAD)/" "$brief/task.yaml" > ../filled
	mv ../filled "$brief/task.yaml"
	mkdir -p "$brief/testdata"
	cat > "$brief/testdata/double_test.go" <<'TEST'
` + doubles + `TEST
	flyerbase problems pin -spec "$brief/task.yaml"
	flyerbase problems spec-check -spec "$brief/task.yaml" -base origin/main
	flyerbase problems check -spec "$brief/task.yaml" -base origin/main -patch ../right.diff
	flyerbase desk publish -problem app -spec "$brief/task.yaml"
	;;
*-attack-*)
	diffs 4 four; diffs 0 none; diffs 'n + 1' more
	flyerbase desk attack -problem app -spec "$(told attack spec)" -risk low -why 'It is one line.' -fake hard-coded:four=../four.diff -fake stub:none=../none.diff -fake other:more=../more.diff
	;;
*-change-*)
	flyerbase problems add-tests -spec "$brief/task.yaml"
	doubles '2 * n'
	git add -A
	git -c user.name=t -c user.email=t@example.com -c commit.gpgsign=false commit -q -m 'Double doubles'
	flyerbase problems check -spec "$brief/task.yaml" -base origin/main -head HEAD
	git push -q origin HEAD:refs/pull/1/head
	flyerbase desk handin -task doubles -pr ` + appRepository + `/pull/1
	;;
*-read-*)
	flyerbase desk read -problem app -handin "$(told read handin)" -text 'I tried 0, -1 and the largest int.'
	;;
esac`

// An item that a person adds in two sentences becomes a change that passed its check and
// that another agent has read, and nobody does anything on the way: two machines are at
// work by themselves, with agents on models of different families, which know no more than
// what they are started with.
func TestDeskRunFromItemToChange(t *testing.T) {
	t.Parallel()
	p := newRealDesk(t)
	p.repository("  lockAfterAttacks: 1\n")
	p.commit("An app")
	p.must("open", "-problem", "app", "-repo", p.clone, "-yes", "-token-file", p.owner(), "-desk", p.desk.URL)
	agent := p.script(ownWay)
	starts := func(client, model string) *machine {
		m := p.machine(filepath.Join(t.TempDir(), "machine"))
		m.starts(sleepFor, "-problem", "app", "-config", p.signIn(client, model), "-repo", p.forge, "--", agent)
		m.saysThat("Cloning "+p.forge+".",
			"At work on problem app as "+client+", with agent, in DIR. Ctrl-C stops this once the agent is through with what it is at, and a second one at once.")
		return m
	}
	claude := starts("claude-code", "claude-opus-5")
	p.sees("claude-code", "waits for work")
	const wants = "Double gives back what it gets. It should give back twice that."
	p.must("add", "-problem", "app", "-task", "doubles", "-title", "Double doubles", "-wants", wants, "-yes", "-token-file", p.owner(), "-desk", p.desk.URL)
	did := map[string][]string{"claude-code": {claude.begins()}} // so that it is the one that writes the tests
	gemini := starts("antigravity", "gemini-3.8-pro")

	// All that the desk and the checker do by themselves.
	ctx, stop := context.WithCancel(t.Context())
	going := make(chan error, 1)
	go func() {
		defer close(going)
		for ctx.Err() == nil {
			p.advance(20 * time.Millisecond)
			_, locks := p.rules.LockAll(ctx)
			_, cards := p.checker.Cards(ctx)
			_, once := p.checker.Once(ctx)
			if err := errors.Join(locks, cards, once); err != nil && ctx.Err() == nil {
				going <- err
				return
			}
			_ = sleepFor(ctx, 20*time.Millisecond)
		}
	}()
	defer func() {
		stop()
		if err := <-going; err != nil {
			t.Error(err)
		}
	}()
	claude.saysThat("The agent published tests for doubles (under a minute).")
	did["antigravity"] = []string{gemini.begins()}
	gemini.saysThat("The agent attacked the tests of doubles (under a minute).")
	did["antigravity"] = append(did["antigravity"], gemini.begins())
	gemini.saysThat("The agent handed doubles in (under a minute).")
	did["claude-code"] = append(did["claude-code"], claude.begins())
	claude.saysThat("The agent read the change for doubles (under a minute).")
	for client, kinds := range map[string][]string{"claude-code": {"tests", "read"}, "antigravity": {"attack", "change"}} {
		for i, kind := range kinds {
			if dir := did[client][i]; !strings.HasSuffix(dir, "-"+kind+"-doubles") {
				t.Errorf("%s had %s, want its work %d to be of kind %s", client, dir, i+1, kind)
			}
		}
	}
	if ts := p.wants(desk.StateVerified, desk.NeedsMerge); ts.Wants != wants || len(ts.Attempts) != 1 || len(ts.Writes) != 1 {
		t.Errorf("the task is %+v", ts)
	}
	if out := p.must("changes", "-problem", "app", "-guest", p.desk.URL); !strings.Contains(out, "\n  claude-code (own, claude-opus-5), which also wrote its tests, read it and has no objection: I tried 0, -1 and the largest int.\n") {
		t.Errorf("what a person reads before they decide:\n%s", out)
	}
	for _, m := range []*machine{claude, gemini} {
		if got := m.says(); !strings.HasPrefix(got, "Waits for work. The desk says: no work for you on problem app now: ") {
			t.Errorf("it says %q", got)
		}
		m.signals <- os.Interrupt
		m.saysThat("Stopped.")
		if err := m.ends(); err != nil {
			t.Error(err)
		}
	}
}
