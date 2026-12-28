package deskcli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/claudecode"
	"github.com/ns-consult/flyerbase/internal/desk"
)

// TestMain keeps a place for the program that the agents of these tests run.
func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == "launchctl" { // for a test that has a link of this name to this program
		if err := launchctl(os.Args[1:]); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	dir, err := os.MkdirTemp("", "flyerbase-test-")
	if err != nil {
		panic(err)
	}
	program = builds(filepath.Join(dir, "flyerbase"))
	// In the background of a script a program ignores a Ctrl-C, and under nohup the end of
	// its terminal, and so do the ones that it starts. Those of these tests should mind both
	// wherever the tests run.
	for _, s := range []os.Signal{os.Interrupt, syscall.SIGHUP} {
		if signal.Ignored(s) {
			signal.Notify(make(chan os.Signal, 1), s)
		}
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// program is flyerbase as people have it, built once a test asks for it. Many tests start
// it, some hundred times in all, and with -race a test's own program takes many times as
// long to start.
var program func() (string, error)

// builds is what builds it there, with the environment and from the directory that these
// tests start with, and not with those of the test that happens to ask first.
func builds(file string) func() (string, error) {
	if runtime.GOOS == "windows" {
		file += ".exe"
	}
	build := exec.Command("go", "build", "-buildvcs=false", "-o", file, "../../cmd/flyerbase")
	here, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	build.Dir, build.Env = here, os.Environ()
	return sync.OnceValues(func() (string, error) {
		if out, err := build.CombinedOutput(); err != nil {
			return "", fmt.Errorf("go build: %w\n%s", err, out)
		}
		return file, nil
	})
}

// machine is one on which flyerbase desk run is at work. The test stands in for its person,
// and lets the time pass there.
type machine struct {
	t       *testing.T
	w       *deskWorld
	dir     string
	signals chan os.Signal
	lines   chan string
	done    chan struct{}
	err     error        // read it once it is done
	log     bytes.Buffer // the same

	mu    sync.Mutex
	waits map[*wait]bool // that it is in
}

// wait is one that lasts for so long.
type wait struct {
	lasts time.Duration
	until time.Time
	over  chan struct{}
}

// lineWriter sends each line that is written to it, without its end.
type lineWriter struct {
	mu   sync.Mutex
	rest []byte
	to   chan string
}

func (l *lineWriter) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rest = append(l.rest, b...)
	for {
		i := bytes.IndexByte(l.rest, '\n')
		if i < 0 {
			return len(b), nil
		}
		l.to <- string(l.rest[:i])
		l.rest = l.rest[i+1:]
	}
}

// app makes the repository of problem pilot, with some branches, and has git find it at
// the address that the problem names. Someone is signed in with gh there.
func (w *deskWorld) app(branches ...string) (repository string) {
	w.t.Helper()
	repository = filepath.Join(w.t.TempDir(), "app")
	for _, args := range append([][]string{{"init", "-q", "-b", "main", repository}}, w.commit(repository, "main")...) {
		w.git(args...)
	}
	for _, b := range branches {
		w.git("-C", repository, "checkout", "-q", "-b", b, "main")
		for _, args := range w.commit(repository, b) {
			w.git(args...)
		}
	}
	w.git("-C", repository, "checkout", "-q", "main")
	w.t.Setenv("GIT_CONFIG_COUNT", "1")
	w.t.Setenv("GIT_CONFIG_KEY_0", "url."+repository+".insteadOf")
	w.t.Setenv("GIT_CONFIG_VALUE_0", "https://github.com/acme/app")
	w.program("gh", "echo a-token")
	return repository
}

// program has one on this machine that does this in a shell, and returns where it is.
func (w *deskWorld) program(name, does string) string {
	w.t.Helper()
	path := filepath.Join(w.t.TempDir(), name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+does+"\n"), 0o755); err != nil {
		w.t.Fatal(err)
	}
	w.t.Setenv("PATH", filepath.Dir(path)+string(os.PathListSeparator)+os.Getenv("PATH"))
	return path
}

// commit are the git commands that make a commit in the repository on this branch.
func (w *deskWorld) commit(repository, says string, more ...string) [][]string {
	return [][]string{append([]string{"-C", repository, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "--allow-empty", "-m", says}, more...)}
}

func (w *deskWorld) git(args ...string) string {
	w.t.Helper()
	out, err := exec.Command("git", args...).CombinedOutput()
	if err != nil {
		w.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// isTried has an agent do this at a trial and then pass it, in a shell.
func isTried(does string) string {
	return "case $PWD in *-trial*/repo)\n" + does + "\nflyerbase desk run-ready; exit ;; esac\n"
}

// script is a program that does this in a shell, to be an agent. It passes each trial,
// unless this says what it does then.
func (w *deskWorld) script(does string) string {
	w.t.Helper()
	if !strings.Contains(does, "-trial") {
		does = isTried("") + does
	}
	name := filepath.Join(w.t.TempDir(), "agent")
	if err := os.WriteFile(name, []byte("#!/bin/sh\n"+does+"\n"), 0o755); err != nil {
		w.t.Fatal(err)
	}
	return name
}

// runs starts flyerbase desk run on problem pilot in a directory of its own, with these
// arguments on top.
func (w *deskWorld) runs(args ...string) *machine {
	w.t.Helper()
	return w.runsIn(filepath.Join(w.t.TempDir(), "machine"), args...)
}

func (w *deskWorld) runsIn(dir string, args ...string) *machine {
	w.t.Helper()
	w.leases()
	m := w.machine(dir)
	m.starts(m.sleep, append([]string{"-config", w.config, "-problem", "pilot"}, args...)...)
	return m
}

// leases has them begin now and last as long as the desk's do, unless the test says
// something else.
func (w *deskWorld) leases() {
	if w.claimed.IsZero() {
		w.claimed = w.clock()
	}
	if w.beat == nil {
		w.beat = func(int) (desk.Lease, error) {
			return desk.Lease{ExpiresAt: w.clock().Add(desk.DefaultLease), HoldEndsAt: w.claimed.Add(desk.DefaultMaxHold)}, nil
		}
	}
}

func (w *deskWorld) machine(dir string) *machine {
	return &machine{t: w.t, w: w, dir: dir, signals: make(chan os.Signal), lines: make(chan string, 1000), done: make(chan struct{}), waits: map[*wait]bool{}}
}

// starts starts flyerbase desk run in the machine's directory, unless the arguments name
// another one, and has it wait like this.
func (m *machine) starts(sleep func(context.Context, time.Duration) error, args ...string) {
	m.t.Helper()
	if _, err := program(); err != nil { // now, since on a busy machine it can take a minute to build
		m.t.Fatal(err)
	}
	d := &deskCLI{stdin: strings.NewReader(""), stdout: &lineWriter{to: m.lines}, stderr: &m.log, transport: http.DefaultTransport, now: m.w.clock, sleep: sleep,
		getenv:  func(k string) string { return m.w.env[k] },
		signals: func() (<-chan os.Signal, func()) { return m.signals, func() {} }, awake: m.w.awake, self: program}
	go func() {
		defer close(m.done)
		m.err = d.run(append([]string{"run", "-dir", m.dir}, args...))
	}()
	m.t.Cleanup(func() {
		for {
			m.mu.Lock()
			for n := range m.waits {
				close(n.over)
				delete(m.waits, n)
			}
			m.mu.Unlock()
			select {
			case m.signals <- os.Kill:
			case <-m.done:
				return
			case <-time.After(time.Millisecond):
			}
		}
	})
}

// itself starts the program itself in the machine's directory, by a command of these words
// if there are any.
func (m *machine) itself(with []string, args ...string) *exec.Cmd {
	m.t.Helper()
	flyerbase, err := program()
	if err != nil {
		m.t.Fatal(err)
	}
	command := append(append(slices.Clone(with), flyerbase, "desk", "run", "-config", m.w.config, "-problem", "pilot", "-dir", m.dir), args...)
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Stdout, cmd.Stderr = &lineWriter{to: m.lines}, &m.log
	apart(cmd)
	if err := cmd.Start(); err != nil {
		m.t.Fatal(err)
	}
	go func() {
		defer close(m.done)
		m.err = cmd.Wait()
	}()
	m.t.Cleanup(func() { _ = cmd.Process.Signal(syscall.SIGTERM); <-m.done })
	return cmd
}

func (m *machine) sleep(ctx context.Context, d time.Duration) error {
	if d == writesWithin {
		return nil
	}
	n := &wait{lasts: d, over: make(chan struct{})}
	m.mu.Lock()
	n.until = m.w.clock().Add(d)
	m.waits[n] = true
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		delete(m.waits, n)
	}()
	select {
	case <-n.over:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// passes waits until the command is in a wait that lasts for d, and then has that much
// time pass.
func (m *machine) passes(d time.Duration) {
	m.t.Helper()
	for since := time.Now(); ; time.Sleep(time.Millisecond) {
		m.mu.Lock()
		for n := range m.waits {
			if n.lasts == d {
				m.w.advance(d)
				for n := range m.waits {
					if !n.until.After(m.w.clock()) {
						close(n.over)
						delete(m.waits, n)
					}
				}
				m.mu.Unlock()
				return
			}
		}
		m.mu.Unlock()
		select {
		case <-m.done:
			m.t.Fatalf("it ended before it waited %s: %v\n%s", d, m.err, m.log.String())
		default:
		}
		if time.Since(since) > 20*time.Second {
			m.t.Fatalf("it doesn't wait %s", d)
		}
	}
}

// waitsUntil has the time pass until then, while the command only waits. It looks at the
// clock every five minutes.
func (m *machine) waitsUntil(at time.Time) {
	m.t.Helper()
	for rest := at.Sub(m.w.clock()); rest > 0; rest = at.Sub(m.w.clock()) {
		m.passes(min(rest, 5*time.Minute))
	}
}

// ends waits until the command has ended, and returns its error.
func (m *machine) ends() error {
	m.t.Helper()
	select {
	case <-m.done:
		return m.err
	case <-time.After(20 * time.Second):
		m.t.Fatal("it goes on")
		return nil
	}
}

// saidAt is the time in front of each line that it prints.
var saidAt = regexp.MustCompile(`^\d{4}-\d\d-\d\d \d\d:\d\d `)

// elsewhere is what it says of work without a lease that an agent didn't get through with,
// if one on this machine may have it again after so long.
func (m *machine) elsewhere(after time.Duration) string {
	return "Another agent can take that, and this machine again from " + m.w.clock().Add(after).Local().Format("2006-01-02 15:04") + "."
}

// says is the next line that it prints, without the time, and with DIR for its directory.
func (m *machine) says() string {
	m.t.Helper()
	select {
	case l := <-m.lines:
		if !saidAt.MatchString(l) {
			m.t.Errorf("no time in front of %q", l)
		}
		return strings.ReplaceAll(saidAt.ReplaceAllString(l, ""), m.dir, "DIR")
	case <-time.After(20 * time.Second):
		m.t.Fatal("it says nothing")
	}
	return ""
}

// saysThat fails unless these are the next lines that it prints.
func (m *machine) saysThat(lines ...string) {
	m.t.Helper()
	for _, want := range lines {
		if got := m.says(); got != want {
			m.t.Fatalf("it says\n%s\nwant\n%s", got, want)
		}
	}
}

// begins waits until an agent has begun with a piece of work, and returns the directory
// that this is in.
func (m *machine) begins() string {
	m.t.Helper()
	for {
		line := m.says()
		if slices.ContainsFunc([]string{"Cloning ", "This takes no changes to make: ", "This machine doesn't go to sleep ", "At work on ", "The agents may take ", "Starts an agent ", "The agent can work ", "Waits for work. "}, func(s string) bool { return strings.HasPrefix(line, s) }) {
			continue
		}
		_, dir, ok := strings.Cut(strings.TrimSuffix(line, "."), "Its agent works in DIR/")
		if !ok {
			m.t.Fatalf("no agent began: %s", line)
		}
		return filepath.Join(m.dir, dir)
	}
}

// appears waits until there is such a file.
func appears(t *testing.T, path ...string) {
	t.Helper()
	for since := time.Now(); ; time.Sleep(time.Millisecond) {
		if _, err := os.Stat(filepath.Join(path...)); err == nil {
			return
		}
		if time.Since(since) > 20*time.Second {
			t.Fatalf("there is no %s", filepath.Join(path...))
		}
	}
}

// goes lets an agent go on that waits for that (untilItGoes).
func goes(t *testing.T, dir string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

const (
	// rests has an agent wait for a moment. The bash of a Mac, 3.2, passes over a Ctrl-C that
	// comes just when a program has ended that it runs, and hears each one while it is at
	// wait. So an agent also says without a program that it can be stopped from then on.
	rests = "sleep 0.02 & wait $!"
	// untilItGoes has an agent say that it began, and wait until the test lets it go on.
	untilItGoes = ": > ../began; while [ ! -e ../go ]; do " + rests + "; done\n"
	// handsIn has it hand in the change for task t1, which gets it through with that.
	handsIn = "flyerbase desk handin -task t1 -pr https://github.com/acme/app/pull/7\n"
	// unread is how a line on an agent ends that wasn't through.
	unread = " What it said is there, in agent.out and agent.err."
	// goesOn is what a run says of a Claude Code that wasn't through either when it ended.
	goesOn = "The agent ended before it was through, so it goes on in the same session, once."
)

// noLease is what the desk says when a lease is over, such as after a hand-in.
var noLease = refuses("not the holder: nobody holds task t1")

// differs says on which line one text begins to differ from another.
func differs(got, want string) string {
	g, w := strings.Split(got, "\n"), strings.Split(want, "\n")
	i := 0
	for i < len(g) && i < len(w) && g[i] == w[i] {
		i++
	}
	at := func(lines []string) string { return strings.Join(lines[min(i, len(lines)):min(i+1, len(lines))], "") }
	return fmt.Sprintf("and line %d is %q, want %q", i+1, at(g), at(w))
}

// refuses has the desk refuse with these words.
func refuses(says string) func(int) error { return func(int) error { return errors.New(says) } }

// eachKind is what an agent does that gets through with whatever it is started for: it
// goes by the name of the directory that its work is in.
const eachKind = `case $(basename $(dirname "$PWD")) in
*-judge-t1) flyerbase desk judge -problem pilot -spec t1-7-0123456789abcdef -agrees -text Right ;;
*-attack-t2) echo x > ../stub.diff; flyerbase desk attack -problem pilot -spec s-t2 -fake stub:stub=../stub.diff -risk low -why x ;;
*-split-s0) flyerbase desk split -problem pilot -split s0-7 -agrees -text Right ;;
*-read-t1) flyerbase desk read -problem pilot -handin t1-7 -text Fine ;;
*-change-t1) flyerbase desk handin -task t1 -pr https://github.com/acme/app/pull/7 ;;
*-tests-t2) printf -- '- title: One\n  wants: It is one.\n- title: Two\n  wants: It is two.\n' > ../parts.yaml; flyerbase desk release -task t2 -parts ../parts.yaml ;;
*-idea) flyerbase desk draft -problem pilot -idea pub-1 -title Undo -wants 'It comes back.' -size small -says Right ;;
esac`

// run waits for work, starts an agent for each piece, one after the other, and goes on
// until its person stops it.
func TestDeskRun(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.app()
	w.work = func(n int) (string, error) {
		if n > len(anyWork) {
			return "", fmt.Errorf("%w on problem pilot", desk.ErrNoWork)
		}
		return anyWork[n-1], nil
	}
	did := []string{desk.DidJudge, desk.DidAttack, desk.DidSplit, desk.DidRead, desk.DidHandIn, desk.DidGiveBack, desk.DidDraft}
	w.last = func() desk.LastVisit {
		n := w.count(desk.ToolWorkNext) - 1
		return desk.LastVisit{Did: did[n], Task: []string{"t1", "t2", "s0", "t1", "t1", "t2", ""}[n]}
	}
	m := w.runs("--", w.script(eachKind))
	if l := <-m.lines; l != w.clock().Local().Format("2006-01-02 15:04 ")+"Cloning https://github.com/acme/app." {
		t.Errorf("it says %q", l)
	}
	at := "DIR/work/" + w.clock().UTC().Format("20060102-150405")
	m.saysThat("At work on problem pilot as claude-code, with agent, in DIR. Ctrl-C stops this once the agent is through with what it is at, and a second one at once.",
		"Starts an agent that has nothing to do, to see whether one can work here.",
		"The agent can work (under a minute).",
		"Took the objection to the change for task t1, to judge it. Its agent works in "+at+"-judge-t1.",
		"The agent judged the objection to the change for t1 (under a minute).",
		"Took the tests of task t2, to attack them. Its agent works in "+at+"-attack-t2.",
		"The agent attacked the tests of t2 (under a minute).",
		"Took the parts of task s0, to judge them. Its agent works in "+at+"-split-s0.",
		"The agent judged the parts of s0 (under a minute).",
		"Took the change for task t1, to read it. Its agent works in "+at+"-read-t1.",
		"The agent read the change for t1 (under a minute).",
		"Took task t1, to make its change. Its agent works in "+at+"-change-t1.",
		"The agent handed t1 in (under a minute).",
		"Took task t2, to write its tests. Its agent works in "+at+"-tests-t2.",
		"The agent gave t2 back (under a minute).",
		"Took somebody's idea, to write a draft of it. Its agent works in "+at+"-idea.",
		"The agent wrote a draft of an idea (under a minute).",
		"Waits for work. The desk says: "+desk.ErrNoWork.Error()+" on problem pilot.")
	m.passes(blindly) // while there is no work
	m.passes(blindly)
	m.signals <- os.Interrupt
	if got, err := m.says(), m.ends(); got != "Stopped." || err != nil {
		t.Errorf("stopped while it waits: %q, %v", got, err)
	}

	// It asked for each kind of work, until a day from now, and made none of it itself.
	in := desk.WorkIn{Problem: "pilot", Files: true, Kinds: anyWork, Until: w.clock().Add(24*time.Hour - 2*time.Minute)}
	if n := w.asked(desk.ToolWorkNext, in); n < len(anyWork)+2 || n != w.count(desk.ToolWorkNext) {
		t.Errorf("asked for work %d times like this: %+v", n, w.calls)
	}
	for tool, times := range map[string]int{desk.ToolJudge: 1, desk.ToolAttack: 1, desk.ToolSplit: 1, desk.ToolRead: 1, desk.ToolHandin: 1, desk.ToolRelease: 1, desk.ToolIdeaDraft: 1} {
		if n := w.count(tool); n != times {
			t.Errorf("%s was called %d times, want %d", tool, n, times)
		}
	}
	if n := len(loadAtWork(w.config).Work); n != 0 {
		t.Errorf("this machine still has %d pieces of work on its list", n)
	}
}

// The board says until when somebody waits. A run waits on after that.
func TestDeskRunWaitsOn(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.work = func(n int) (string, error) {
		if n < 4 {
			return "", fmt.Errorf("%w on problem pilot", []error{desk.ErrNoWork, desk.ErrOverBudget}[n%2])
		}
		return desk.WorkAttack, nil
	}
	_, log, err := w.cli("", func(d *deskCLI) error {
		r := &runner{d: d, config: w.config, problem: desk.ProblemInfo{ID: "pilot"}, soon: t.Context()}
		o, err := r.next(time.Nanosecond)
		if o.Kind != desk.WorkAttack {
			t.Errorf("it got %+v", o)
		}
		return err
	})
	if waits := strings.Count(log, "Waiting for some work until "); err != nil || waits != 3 || w.count(desk.ToolWorkNext) != 4 {
		t.Errorf("%v, after %d waits: %+v", err, waits, w.calls)
	}
}

// Each agent starts in a clone of its own, and is told about its piece of work, how to go
// about it, and nothing else. What is its person's alone doesn't reach it.
func TestDeskRunBrief(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	app := w.app("team/beta", "beta")
	w.release = noLease
	t.Setenv("FLYERBASE_TOKEN", "the person's")
	t.Setenv(claudecode.SessionEnv, "another agent's")
	t.Setenv("CLAUDECODE", "1")
	t.Setenv(sinceEnv, "2026-12-25T22:00:00Z")
	t.Setenv("GIT_TERMINAL_PROMPT", "1")
	t.Setenv("KEPT", "kept")
	other := w.script("exit 1") // an older flyerbase, which the agents don't get
	if err := os.Rename(other, filepath.Join(filepath.Dir(other), "flyerbase")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(other)+string(os.PathListSeparator)+os.Getenv("PATH"))
	w.work = func(n int) (string, error) { return anyWork[(n-1)%len(anyWork)], nil }
	w.last = func() desk.LastVisit { return desk.LastVisit{Did: desk.DidRead, Task: "t1"} }
	m := w.runs("-pieces", "7", "--", w.script(`cat > ../told
{ echo "$PWD"; git rev-parse HEAD; git status --porcelain --branch; git config remote.origin.url; command -v flyerbase; echo "$1"; } > ../where
env > ../env`), "{brief}")
	const (
		held = "- The lease on your task is kept for you, so run no flyerbase desk heartbeat -keep, and send no heartbeat every minute or two, whatever the text below says.\n"
		push = "- Push nothing, and open no pull request.\n"
		give = " If you can't do that, give the task back and say why: whoever gets it next reads that.\n"
		skip = " If you can't do that, end without it, and another agent gets the work.\n"
	)
	for kind, says := range map[string]struct{ task, files, lines string }{
		desk.WorkJudge:  {"t1", "task.yaml", push + "- You are through once you have said whether the objection is right." + skip},
		desk.WorkAttack: {"t2", "task.yaml", push + "- You are through once you have recorded your attack." + skip},
		desk.WorkSplit:  {"s0", "", push + "- You are through once you have said whether to make the task in these parts." + skip},
		desk.WorkIdea:   {"", "", push + "- You are through once you have handed your draft in." + skip},
		desk.WorkRead:   {"t1", "task.yaml", push + "- You are through once you have said what you found." + skip},
		desk.WorkChange: {"t1", "task.yaml", held + "- You are through once you have handed your pull request in." + give},
		desk.WorkTests:  {"t2", "task.yaml", held + push + "- You are through once you have published the tests, or named the parts that you would make the task in." + give},
	} {
		if err := m.ends(); err != nil {
			t.Fatal(err)
		}
		if entries, err := os.ReadDir(filepath.Join(m.dir, "work")); err != nil || len(entries) != 8 {
			t.Fatalf("there are %d directories, want one for each piece of work and one for a trial: %v", len(entries), err)
		}
		dir := filepath.Join(m.dir, "work", w.clock().UTC().Format("20060102-150405")+"-"+strings.TrimSuffix(kind+"-"+says.task, "-"))
		got := tree(t, dir)
		where := strings.Join([]string{filepath.Join(dir, "repo"), w.git("-C", app, "rev-parse", "main"), "## HEAD (no branch)",
			"https://github.com/acme/app", filepath.Join(m.dir, "bin", "flyerbase"), filepath.Join(dir, "brief.md"), ""}, "\n")
		if got["where"] != where {
			t.Errorf("%s: the agent is at\n%s\nwant\n%s", kind, got["where"], where)
		}
		if got["told"] != got["brief.md"] || got["told"] == "" {
			t.Errorf("%s: the agent was told\n%s\nand its brief is\n%s", kind, got["told"], got["brief.md"])
		}
		env := strings.Split(got["env"], "\n")
		for _, want := range []string{"KEPT=kept", "FLYERBASE_DESK_CONFIG=" + filepath.Join(dir, "desk", "config.json"), "FLYERBASE_DESK_PIECE=" + dir, "GIT_TERMINAL_PROMPT=0"} {
			if !slices.Contains(env, want) {
				t.Errorf("%s: the agent's environment lacks %s:\n%s", kind, want, got["env"])
			}
		}
		if i := slices.IndexFunc(env, func(v string) bool {
			return slices.Contains([]string{"FLYERBASE_TOKEN", "CLAUDE_CODE_SESSION_ID", "CLAUDECODE", "FLYERBASE_DESK_RUN_SINCE"}, strings.SplitN(v, "=", 2)[0])
		}); i >= 0 {
			t.Errorf("%s: the agent's environment has %s", kind, env[i])
		}

		// Its work is what flyerbase desk work prints for it, but for the lease, which
		// this machine keeps, for where its sign-in is, and for how to ask for more.
		w.gives(kind)
		files := filepath.Join(t.TempDir(), "files")
		work := strings.ReplaceAll(w.must("work", "-problem", "pilot", "-dir", files), files, filepath.Join(dir, "brief"))
		work, _, _ = strings.Cut(work, "\nWhen you are through with it, ask for more:\n")
		work = strings.ReplaceAll(work, " -config '"+w.config+"'", "")
		work = strings.Replace(work, "\nThis keeps your lease while it runs in the background:\n  flyerbase desk heartbeat -task "+says.task+" -keep\n", "", 1)
		work = regexp.MustCompile(`Your lease lapses at \S+ without a heartbeat, and ends at`).ReplaceAllString(work, "Your lease ends at")
		came := ""
		if says.files != "" {
			came = "The files that came with your work are in " + dir + "/brief. "
			if got["brief/"+says.files] == "" {
				t.Errorf("%s: the files that came along: %q", kind, slices.Collect(maps.Keys(got)))
			}
		}
		want := `You are an agent at work on problem pilot (Flyerbase ` + "\uFFFD" + `[2Jroadmap). Below is one piece of that work, and it is all that you are started for. Nobody watches you, and nobody can answer you here, so decide yourself what it leaves open.

- You are in a clone of https://github.com/acme/app that is yours alone, at the newest commit of its branch main. If there is a CLAUDE.md, an AGENTS.md or a CONTRIBUTING.md in it, read that first: it says how to work in there.
- ` + came + `Put whatever you need that isn't part of a change into ` + dir + `, and not into the clone.
- Where the text below names a tool of the desk, such as desk_release, run the command for it: flyerbase desk release. That needs no network, so it works inside a sandbox as well.
` + says.lines + `- Then end, and leave no program running. Never ask the desk for more work, whatever the text below says: another agent gets that, and starts as fresh as you did.
`
		if how := desk.PieceText(kind, "pilot", says.task, dir+"/brief", "main"); how != "" {
			want += "\n# How to go about it\n\n" + strings.TrimSpace(how) + "\n"
		}
		if want += "\n# Your work\n\n" + work; got["brief.md"] != want {
			t.Errorf("%s: the brief is\n%s\n%s", kind, got["brief.md"], differs(got["brief.md"], want))
		}
	}
}

// What an agent ends without is somebody else's again, and the next agent gets the next
// piece of work. After three of these in a row, something else is wrong than their work. So
// there is a break before the next one, and a longer one after each that comes to nothing.
func TestDeskRunUnfinished(t *testing.T) {
	w := newDeskWorld(t)
	w.issuer.RefreshTTL = 30 * 24 * time.Hour // as it is by default
	w.login()
	w.app()
	kinds := []string{desk.WorkTests, desk.WorkAttack, desk.WorkChange, desk.WorkRead, desk.WorkSplit, desk.WorkJudge}
	breaks := []int{1, 2, 4, 8, 16, 24, 24} // hours
	w.work = func(n int) (string, error) {
		switch {
		case n <= len(kinds):
			return kinds[n-1], nil
		case n == len(kinds)+len(breaks):
			return desk.WorkChange, nil
		}
		return desk.WorkRead, nil
	}
	w.last = func() desk.LastVisit {
		if n := w.count(desk.ToolWorkNext); n == 3 || n == len(kinds)+len(breaks) {
			return desk.LastVisit{Did: desk.DidHandIn, Task: "t1"}
		}
		return desk.LastVisit{Did: desk.DidHandIn, Task: "t9"} // which isn't what it was started for
	}
	w.questions()
	began := w.clock()
	m := w.runs("--", w.script(`case $PWD in *-change-t1/repo) `+strings.TrimSpace(handsIn)+` ;; esac`))
	const unfinished = "The agent ended before it was through (under a minute). "
	for _, c := range []struct{ kind, says string }{
		{"tests-t2", unfinished + "Task t2 is back on the desk." + unread},
		{"attack-t2", unfinished + m.elsewhere(15*time.Minute) + unread},
		{"change-t1", "The agent handed t1 in (under a minute)."},
		{"read-t1", unfinished + m.elsewhere(15*time.Minute) + unread},
		{"split-s0", unfinished + m.elsewhere(15*time.Minute) + unread},
		{"judge-t1", unfinished + m.elsewhere(15*time.Minute) + unread},
	} {
		if dir := m.begins(); !strings.HasSuffix(dir, "-"+c.kind) {
			t.Errorf("an agent works in %s, want one on %s", dir, c.kind)
		}
		m.saysThat(c.says)
	}
	for i, hours := range breaks {
		at := m.breaks(3+i, hours)
		if i == 0 {
			m.saysThat(askedThere)
		}
		m.waitsUntil(at)
		if m.begins(); i < len(breaks)-1 { // all are the same reading, which the desk gives out whatever this machine wants
			m.saysThat(unfinished + m.elsewhere([]time.Duration{time.Hour, 4 * time.Hour, 16 * time.Hour, 24 * time.Hour, 24 * time.Hour, 24 * time.Hour}[i]) + unread)
		}
	}
	// One that comes to something ends that.
	m.saysThat("The agent handed t1 in (under a minute).")
	for range 3 {
		m.begins()
		m.saysThat(unfinished + m.elsewhere(24*time.Hour) + unread)
	}
	m.breaks(3, 1)
	m.saysThat(askedThere)
	m.signals <- os.Interrupt
	m.saysThat("Stopped.")
	if err := m.ends(); err != nil {
		t.Error(err)
	}
	if n := w.asked(desk.ToolRelease, desk.ReleaseIn{Task: "t2", Why: desk.WhyOther, Note: "The agent ended before it was through."}); n != 1 || w.count(desk.ToolRelease) != 1 {
		t.Errorf("gave t2 back %d times: %+v", n, w.calls)
	}

	// The desk passes over what the agents couldn't do, and not a task that is back on it.
	for i, skip := range [][]string{nil, nil, {"s-t2"}, {"s-t2"}, {"s-t2", "t1-7"}, {"s-t2", "t1-7", "s0-7"}} {
		in, n := desk.WorkIn{Problem: "pilot", Files: true, Kinds: anyWork, Skip: skip, Until: began.Add(24 * time.Hour)}, 1
		if i < 4 {
			n = 2
		}
		if got := w.asked(desk.ToolWorkNext, in); got != n {
			t.Errorf("asked %d times with %q to skip, want %d", got, skip, n)
		}
	}
	if n := len(loadAtWork(w.config).Work); n != 0 {
		t.Errorf("this machine still has %d pieces of work on its list", n)
	}
}

// Often nobody else can do what an agent here didn't get through with: tests are for agents
// on another model family than their writer's to attack. So the machine gets such work again
// by itself, after a quarter of an hour and then after an hour, and does other work until
// then.
func TestDeskRunComesBack(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.app()
	attacks := &given{}
	w.work = func(n int) (string, error) {
		switch in := w.lastCall().in.(desk.WorkIn); {
		case len(in.Skip) == 0:
			attacks.mu.Lock()
			defer attacks.mu.Unlock()
			attacks.at = append(attacks.at, w.clock())
			return desk.WorkAttack, nil
		case !slices.Equal(in.Skip, []string{"s-t2"}):
			return "", fmt.Errorf("asked to pass over %q", in.Skip)
		case n == 2:
			return desk.WorkChange, nil
		}
		return "", fmt.Errorf("%w on problem pilot", desk.ErrNoWork)
	}
	w.last = func() desk.LastVisit {
		switch attacks.count() {
		case 1: // the change comes after it
			return desk.LastVisit{Did: desk.DidHandIn, Task: "t1"}
		case 3:
			return desk.LastVisit{Did: desk.DidAttack, Task: "t2"}
		}
		return desk.LastVisit{}
	}
	const (
		ended = "The agent ended before it was through (under a minute). "
		waits = "Waits for work. The desk says: no work for you on problem pilot."
	)
	m := w.runs("-pieces", "4", "--", w.script(`case $PWD in *-change-t1/repo) `+strings.TrimSpace(handsIn)+` ;; esac`))
	m.begins()
	m.saysThat(ended + m.elsewhere(15*time.Minute) + unread)
	m.begins()
	m.saysThat("The agent handed t1 in (under a minute).", waits)
	for range 15 {
		m.passes(time.Minute)
	}
	m.begins()
	m.saysThat(ended+m.elsewhere(time.Hour)+unread, waits)
	for range 60 {
		m.passes(time.Minute)
	}
	m.begins()
	m.saysThat("The agent attacked the tests of t2 (under a minute).")
	if err := m.ends(); err != nil {
		t.Error(err)
	}
	if at := attacks.nth(1); !attacks.nth(2).Equal(at.Add(15*time.Minute)) || !attacks.nth(3).Equal(at.Add(75*time.Minute)) {
		t.Errorf("it got the attack at %s", attacks.at)
	}
}

// An agent can fail over its work, or since no agent can work on its machine now. To find
// out, the same command is started again with nothing to do but to run a command. If it can
// do that, its task had an attempt, and the run goes on with the next piece of work.
func TestDeskRunFails(t *testing.T) {
	for name, c := range map[string]struct{ does, status, said string }{
		"with a word":    {"echo One.; printf 'Not \\033[2Jsigned in.\\n\\n'; echo two >&2; echo Why. >&2; exit 3", "exit status 3", " It said last: Not \uFFFD[2Jsigned in. / Why."},
		"at length":      {"printf 'x%.0s' $(seq 1 400); exit 1", "exit status 1", " It said last: " + strings.Repeat("x", 300) + "…"},
		"without a word": {"exit 1", "exit status 1", ""},
	} {
		t.Run(name, func(t *testing.T) {
			w := newDeskWorld(t)
			w.login()
			w.app()
			m := w.runs("-pieces", "2", "--", w.script(isTried("git rev-parse HEAD")+c.does))
			for range 2 {
				m.begins()
				m.saysThat("The agent failed before it was through: " + c.status + " (under a minute). Task t1 is back on the desk." + unread + c.said)
			}
			if err := m.ends(); err == nil || err.Error() != "the agent failed: "+c.status {
				t.Errorf("it ended with %v", err)
			}
			if n := w.asked(desk.ToolRelease, desk.ReleaseIn{Task: "t1", Why: desk.WhyOther, Note: "The agent failed before it was through."}); n != 2 {
				t.Errorf("the desk got %+v", w.calls)
			}
			trials, err := filepath.Glob(filepath.Join(m.dir, "work", "*-trial*"))
			if err != nil || len(trials) != 1 {
				t.Fatalf("there are the trials %q, want the last one: %v", trials, err)
			}
			got := tree(t, trials[0])
			if want := "You are started to see whether an agent can work on this machine, and there is nothing else for you to do.\n\n" +
				"Run this command. It asks the desk for shared problems whether that answers, and changes nothing. It needs no network, so it works inside a sandbox as well:\n\n    flyerbase desk run-ready\n\n" +
				"Then answer with the last line that it printed, and end.\n"; got["brief.md"] != want {
				t.Errorf("at the trial the agent is told %q, want %q", got["brief.md"], want)
			}
			if !regexp.MustCompile(`^[0-9a-f]{40}\nready\n$`).MatchString(got["agent.out"]) {
				t.Errorf("at the trial there was no clone, or no desk: %q, %q", got["agent.out"], got["agent.err"])
			}
		})
	}

	// One may end well, and only the trial after it shows that none can work any more.
	w := newDeskWorld(t)
	w.login()
	w.app()
	began := filepath.Join(t.TempDir(), "began")
	m := w.runs("-pieces", "1", "--", w.script("case $PWD in *-trial*/repo) [ -e "+began+" ] && exit 4; flyerbase desk run-ready; exit ;; esac; touch "+began))
	m.begins()
	m.saysThat("The agent ended before it was through (under a minute). Task t1 is back on the desk." + unread)
	if err := m.ends(); err == nil || err.Error() != "no agent can work here now: exit status 4" {
		t.Errorf("it ended with %v", err)
	}

	// One that is through has failed at nothing that matters.
	w = newDeskWorld(t)
	w.login()
	w.app()
	w.last = func() desk.LastVisit { return desk.LastVisit{Did: desk.DidHandIn, Task: "t1"} }
	m = w.runs("-pieces", "2", "--", w.script(handsIn+"exit 3"))
	for range 2 {
		m.begins()
		m.saysThat("The agent handed t1 in (under a minute).")
	}
	if err := m.ends(); err != nil {
		t.Error(err)
	}
	if n := len(m.pieces()); n != 6 {
		t.Errorf("it logged %+v, want a trial and two pieces of work", m.pieces())
	}
}

// A first Ctrl-C ends the run once the agent is through, and a second one at once, as does
// whatever else ends a program. What the agent left running ends as well.
func TestDeskRunStops(t *testing.T) {
	world := func(t *testing.T) *deskWorld {
		w := newDeskWorld(t)
		w.login()
		w.app()
		return w
	}
	const soon = "This stops once the agent is through. Ctrl-C again stops it at once."
	const stopped = "The agent was stopped, since you stopped this (under a minute). Task t1 is back on the desk." + unread

	t.Run("once the agent is through", func(t *testing.T) {
		w := world(t)
		w.release, w.last = noLease, func() desk.LastVisit { return desk.LastVisit{Did: desk.DidHandIn, Task: "t1"} }
		m := w.runs("--", w.script(untilItGoes+handsIn))
		dir := m.begins()
		appears(t, dir, "began")
		m.signals <- os.Interrupt
		m.saysThat(soon)
		goes(t, dir)
		m.saysThat("The agent handed t1 in (under a minute).", "Stopped.")
		if err := m.ends(); err != nil || w.count(desk.ToolWorkNext) != 1 {
			t.Errorf("it ended with %v, after %+v", err, w.calls)
		}
	})

	t.Run("once the agent has failed", func(t *testing.T) {
		w := world(t)
		m := w.runs("--", w.script(untilItGoes+"exit 1"))
		dir := m.begins()
		appears(t, dir, "began")
		m.signals <- os.Interrupt
		m.saysThat(soon)
		goes(t, dir)
		m.saysThat("The agent failed before it was through: exit status 1 (under a minute). Task t1 is back on the desk."+unread, "Stopped.")
		if err := m.ends(); err != nil {
			t.Error(err)
		}
		if n := w.asked(desk.ToolRelease, desk.ReleaseIn{Task: "t1", Why: desk.WhyOther, Note: "The agent failed before it was through."}); n != 1 {
			t.Errorf("the desk got %+v", w.calls)
		}
		if n := len(m.pieces()); n != 4 {
			t.Errorf("it logged %+v, want no trial but the first", m.pieces())
		}
	})

	for name, signals := range map[string][]os.Signal{"at a second Ctrl-C": {os.Interrupt, os.Interrupt}, "when it is ended": {syscall.SIGTERM}, "with its terminal": {syscall.SIGHUP}} {
		t.Run(name, func(t *testing.T) {
			w := world(t)
			m := w.runs("--", w.script("trap 'echo asked to end; exit 0' INT\n"+untilItGoes))
			dir := m.begins()
			appears(t, dir, "began")
			for i, s := range signals {
				if m.signals <- s; i < len(signals)-1 {
					m.saysThat(soon)
				}
			}
			m.saysThat(stopped, "Stopped.")
			if err := m.ends(); err != nil {
				t.Error(err)
			}
			if got := tree(t, dir)["agent.out"]; got != "asked to end\n" {
				t.Errorf("the agent said %q", got)
			}
			if n := w.asked(desk.ToolRelease, desk.ReleaseIn{Task: "t1", Why: "stopped", Note: "The agent was stopped before it was through."}); n != 1 {
				t.Errorf("the desk got %+v", w.calls)
			}
		})
	}

	// grows says whether something still writes to the file.
	grows := func(t *testing.T, path ...string) bool {
		t.Helper()
		size := func() int64 {
			i, err := os.Stat(filepath.Join(path...))
			if err != nil {
				t.Fatal(err)
			}
			return i.Size()
		}
		was := size()
		time.Sleep(150 * time.Millisecond)
		return size() != was
	}
	const leaves = "while :; do echo >> ../alive; sleep 0.02; done &\nwhile [ ! -e ../alive ]; do sleep 0.02; done\n"

	t.Run("whatever the agent says to it", func(t *testing.T) {
		w := world(t)
		m := w.runs("--", w.script("trap '' INT TERM\n"+leaves+untilItGoes))
		dir := m.begins()
		appears(t, dir, "began")
		m.signals <- syscall.SIGTERM
		m.passes(10 * time.Second)
		m.passes(10 * time.Second)
		m.saysThat(stopped, "Stopped.")
		if err := m.ends(); err != nil {
			t.Error(err)
		}
		if grows(t, dir, "alive") {
			t.Error("what the agent started goes on")
		}
	})

	t.Run("with what an agent left behind", func(t *testing.T) {
		w := world(t)
		w.release, w.last = noLease, func() desk.LastVisit { return desk.LastVisit{Did: desk.DidHandIn, Task: "t1"} }
		m := w.runs("-pieces", "1", "--", w.script(leaves+handsIn))
		dir := m.begins()
		m.saysThat("The agent handed t1 in (under a minute).")
		if err := m.ends(); err != nil {
			t.Error(err)
		}
		if grows(t, dir, "alive") {
			t.Error("what the agent started goes on")
		}
	})

	// The desk may give some work at that very moment. No agent begins with it then.
	for kind, says := range map[string]string{
		desk.WorkChange: "Just now the desk gave task t1, to make its change. Task t1 is back on the desk.",
		desk.WorkAttack: "Just now the desk gave the tests of task t2, to attack them. No agent began with that.",
	} {
		t.Run("as it gets some "+kind, func(t *testing.T) {
			w := world(t)
			asked, answer := make(chan struct{}), make(chan struct{})
			w.work = func(int) (string, error) { asked <- struct{}{}; <-answer; return kind, nil }
			m := w.runs("--", w.script("exit 1"))
			<-asked
			m.signals <- os.Interrupt
			m.signals <- os.Interrupt // which it only takes once it has dealt with the first one
			close(answer)
			m.says() // that it clones
			m.says() // what it is at work on
			m.canWork()
			m.saysThat(says, "Stopped.")
			if err := m.ends(); err != nil {
				t.Error(err)
			}
			n := 0
			if kind == desk.WorkChange {
				n = 1
			}
			if w.asked(desk.ToolRelease, desk.ReleaseIn{Task: "t1", Why: "stopped", Note: "The machine that got it was about to stop, so no agent began with it."}) != n || w.count(desk.ToolRelease) != n {
				t.Errorf("the desk got %+v", w.calls)
			}
		})
	}

	t.Run("while it clones", func(t *testing.T) {
		w := world(t)
		git, err := exec.LookPath("git")
		if err != nil {
			t.Fatal(err)
		}
		slow := w.script(`case $1 in clone) for to; do :; done; mkdir "$to"; touch "$(dirname "$0")/began"; exec sleep 60 ;; esac; exec ` + git + ` "$@"`)
		if err := os.Rename(slow, filepath.Join(filepath.Dir(slow), "git")); err != nil {
			t.Fatal(err)
		}
		path := os.Getenv("PATH")
		t.Setenv("PATH", filepath.Dir(slow)+string(os.PathListSeparator)+path)
		m := w.runs("--", w.script("exit 1"))
		m.saysThat("Cloning https://github.com/acme/app.")
		appears(t, filepath.Dir(slow), "began")
		m.signals <- os.Interrupt
		m.saysThat("Stopped.")
		if err := m.ends(); err != nil || w.count(desk.ToolWorkNext) != 0 {
			t.Errorf("it ended with %v, after %+v", err, w.calls)
		}
		// The next one doesn't take half a clone for one.
		t.Setenv("PATH", path)
		m = w.runsIn(m.dir, "-pieces", "1", "--", w.script("exit 0"))
		m.begins()
		if err := m.ends(); err != nil {
			t.Errorf("started again: %v", err)
		}
	})
}

// This is the program itself. When its terminal is closed, it stops at once, and goes on if
// its person said so with nohup.
func TestDeskRunWithoutATerminal(t *testing.T) {
	for _, nohup := range []bool{false, true} {
		t.Run(fmt.Sprintf("nohup %t", nohup), func(t *testing.T) {
			w := newDeskWorld(t)
			w.login()
			w.app()
			w.leases()
			m := w.machine(filepath.Join(t.TempDir(), "machine"))
			var with []string
			if nohup {
				with = []string{"nohup"}
			}
			cmd := m.itself(with, "--", w.script("trap 'exit 0' INT\n"+untilItGoes))
			send := func(s os.Signal) {
				t.Helper()
				if err := cmd.Process.Signal(s); err != nil {
					t.Fatal(err)
				}
			}
			appears(t, m.begins(), "began")
			send(syscall.SIGHUP)
			if nohup {
				send(os.Interrupt)
				m.saysThat("This stops once the agent is through. Ctrl-C again stops it at once.")
				send(os.Interrupt)
			}
			m.saysThat("The agent was stopped, since you stopped this (under a minute). Task t1 is back on the desk."+unread, "Stopped.")
			if err := m.ends(); err != nil {
				t.Errorf("%v\n%s", err, m.log.String())
			}
		})
	}
}

// The lease on a task is kept for its agent. Once it is over, whether since the agent has
// handed its change in or since its time is up, the agent has two minutes to say its last
// words.
func TestDeskRunKeepsTheLease(t *testing.T) {
	works := "trap 'exit 0' INT\n" + untilItGoes
	for name, c := range map[string]struct {
		does  string
		beats int // that the desk takes
		do    func(t *testing.T, m *machine, dir string)
		last  desk.LastVisit
		says  string
	}{
		"handed in": {does: untilItGoes, beats: 2, last: desk.LastVisit{Did: desk.DidHandIn, Task: "t1"},
			do: func(t *testing.T, m *machine, dir string) {
				m.passes(beatLatest)
				m.passes(beatLatest)
				goes(t, dir)
			},
			says: "The agent handed t1 in (2m)."},
		"handed in, and goes on and on": {does: works, beats: 2, last: desk.LastVisit{Did: desk.DidHandIn, Task: "t1"},
			do: func(_ *testing.T, m *machine, _ string) {
				m.passes(beatLatest)
				m.passes(beatLatest)
				m.passes(lastWords)
			},
			says: "The agent handed t1 in (4m)."},
		"its time is up": {does: works, beats: 1, last: desk.LastVisit{Did: desk.DidLapse, Task: "t1"},
			do: func(_ *testing.T, m *machine, _ string) {
				m.passes(beatLatest)
				m.passes(lastWords)
			},
			says: "The agent was stopped, since it no longer held the task (not the holder: nobody holds task t1) (3m). Its lease on t1 had ended." + unread},
		"the desk doesn't answer at first": {does: untilItGoes, beats: 1, last: desk.LastVisit{Did: desk.DidHandIn, Task: "t1"},
			do: func(t *testing.T, m *machine, dir string) {
				m.w.down(false)
				m.passes(beatLatest)
				m.passes(beatLatest)
				goes(t, dir)
			},
			says: "The agent handed t1 in (2m)."},
	} {
		t.Run(name, func(t *testing.T) {
			w := newDeskWorld(t)
			w.login()
			w.app()
			w.claimed = w.clock()
			w.work = func(int) (string, error) {
				w.down(name == "the desk doesn't answer at first")
				return desk.WorkChange, nil
			}
			w.beat = func(n int) (desk.Lease, error) {
				if n > c.beats {
					return desk.Lease{}, noLease(n)
				}
				return desk.Lease{ExpiresAt: w.clock().Add(desk.DefaultLease), HoldEndsAt: w.claimed.Add(desk.DefaultMaxHold)}, nil
			}
			w.release, w.last = noLease, func() desk.LastVisit { return c.last }
			m := w.runs("-pieces", "1", "--", w.script(c.does))
			dir := m.begins()
			appears(t, dir, "began")
			c.do(t, m, dir)
			m.saysThat(c.says)
			if err := m.ends(); err != nil {
				t.Error(err)
			}
			if n := w.asked(desk.ToolHeartbeat, desk.HeartbeatIn{Task: "t1"}); n < c.beats || n > c.beats+1 {
				t.Errorf("the desk got %d heartbeats: %+v", n, w.calls)
			}
		})
	}
}

// Work that has no lease doesn't end by itself either. The run goes on after that, however
// the agent ends.
func TestDeskRunTakesTooLong(t *testing.T) {
	w := newDeskWorld(t)
	w.issuer.RefreshTTL = 30 * 24 * time.Hour // as it is by default
	w.login()
	w.app()
	w.gives(desk.WorkAttack)
	for _, c := range []struct{ limit, exits, took string }{{"0", "130", "2h0m"}, {"1000", "0", "2h0m; 500 of 1,000 by now"}} { // it has said nothing yet of what it took
		m := w.runs("-pieces", "1", "-tokens", c.limit, "--", w.script(isTried(step(1, 500))+"trap 'exit "+c.exits+"' INT\n"+untilItGoes))
		appears(t, m.begins(), "began")
		m.passes(2 * time.Hour)
		m.saysThat("The agent was stopped, since it was at it for 2h0m (" + c.took + "). " + m.elsewhere(15*time.Minute) + unread)
		if err := m.ends(); err != nil {
			t.Error(err)
		}
	}
}

// While the desk doesn't answer, the run waits for that, and an agent goes on with what it
// has.
func TestDeskRunWithoutTheDesk(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.app()
	w.work = func(n int) (string, error) {
		if n > 2 {
			return "", fmt.Errorf("%w on problem pilot", desk.ErrNoWork)
		}
		w.down(true)
		return []string{desk.WorkChange, desk.WorkAttack}[n-1], nil
	}
	gone := "connect to the desk at " + w.desk.URL + "/mcp: "
	m := w.runs("--", w.script("exit 0"))
	m.begins()
	if got := m.says(); !strings.HasPrefix(got, "The agent ended before it was through (under a minute). Task t1 is back on the desk once its lease has lapsed, since the desk can't be told now ("+gone) || !strings.HasSuffix(got, ")."+unread) {
		t.Errorf("it says %q", got)
	}
	for range 2 {
		if got := m.says(); !strings.HasPrefix(got, "The desk doesn't answer, so it gets asked again in 1m: "+gone) {
			t.Errorf("it says %q", got)
		}
		m.passes(blindly)
	}
	m.says() // the same again
	w.down(false)
	m.passes(blindly)
	m.begins()
	m.saysThat("The agent ended before it was through (under a minute). " + m.elsewhere(15*time.Minute) + unread)
	m.says() // that the desk doesn't answer
	w.down(false)
	m.passes(blindly)
	m.saysThat("Waits for work. The desk says: " + desk.ErrNoWork.Error() + " on problem pilot.")
	m.signals <- os.Interrupt
	m.saysThat("Stopped.")
	if err := m.ends(); err != nil {
		t.Error(err)
	}
}

// Whatever is wrong from the start is said before the desk gives any work.
func TestDeskRunRefuses(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.app()
	w.more = []desk.ProblemInfo{{ID: "odd", Title: "Odd", Works: true, Repository: "ext::sh -c x"}, {ID: "none", Title: "None", Works: true}}
	agent := w.script("exit 1")
	full, other := t.TempDir(), t.TempDir()
	for name, content := range map[string]string{filepath.Join(full, "mine"): "x", filepath.Join(other, runMark): "other\n"} {
		if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(t.TempDir(), "new")
	on := func(problem string, args ...string) []string {
		return append([]string{"-problem", problem, "-dir", dir}, args...)
	}
	for want, args := range map[string][]string{
		"-problem is required":        {"-dir", dir, "--", agent},
		"-dir is required":            {"-problem", "pilot", "--", agent},
		"-pieces -1: want at least 1": on("pilot", "-pieces", "-1", "--", agent),
		"-tokens -1: want at least 1": on("pilot", "-tokens", "-1", "--", agent),
		"-billed goes with -agent: what the tokens of any other agent cost is up to its own command": on("pilot", "-billed", "--", agent),
		"-every says how often the agents may take -tokens anew: say how many":                       on("pilot", "-every", "24h", "--", agent),
		"-every 59m0s: want at least 1h":                                                                               on("pilot", "-tokens", "1000", "-every", "59m", "--", agent),
		`unexpected argument "x": what to start goes after --`:                                                         on("pilot", "x"),
		`unexpected argument "y": what to start goes after --`:                                                         {"y"},
		"say which agent to start: -agent claude, -agent antigravity, or your agent's own command after --":            on("pilot"),
		"-agent codex: want claude or antigravity, or leave it out and give your agent's own command after --":         on("pilot", "-agent", "codex", "--", agent),
		"-only read,write: want some of judge, attack, split, read, change, tests and idea, with commas between them":  on("pilot", "-only", "read,write", "--", agent),
		"the agent's command can't be run: exec: \"" + agent + "x\": stat " + agent + "x: no such file or directory":   on("pilot", "--", agent+"x"),
		"there is no problem nope on this desk that you can see":                                                       on("nope", "--", agent),
		"you may not take work on problem pub: its owner adds the people who do":                                       on("pub", "--", agent),
		`problem odd names no repository that this could clone by itself ("ext::sh -c x"): say where it is with -repo`: on("odd", "--", agent),
		`problem none names no repository that this could clone by itself (""): say where it is with -repo`:            on("none", "--", agent),
		"-dir " + full + ": want a directory that is new or empty, or that flyerbase desk run made":                    {"-problem", "pilot", "-dir", full, "--", agent},
		other + " is for work on problem other: name another directory with -dir":                                      {"-problem", "pilot", "-dir", other, "--", agent},
	} {
		if out, _, err := w.run(append([]string{"run"}, args...)...); err == nil || err.Error() != want || out != "" {
			t.Errorf("run %q: %v, and says %q\nwant %s", args, err, out, want)
		}
	}
	if out, _, err := w.run("run", "-problem", "pilot", "-dir", dir, "-repo", "/no/such/app", "--", agent); err == nil || !strings.HasPrefix(err.Error(), "git clone: exit status 128: ") ||
		!strings.HasSuffix(err.Error(), "\nIf you get at this repository some other way, such as over ssh, say how with -repo") || !saidAt.MatchString(out) {
		t.Errorf("without the repository: %v, and says %q", err, out)
	}
	w.env[pieceEnv] = "1"
	if out, _, err := w.run(append([]string{"run"}, on("pilot", "--", agent)...)...); !errors.Is(err, errOnePiece) || out != "" {
		t.Errorf("as an agent that was started like this: %v, and says %q", err, out)
	}
	w.env[pieceEnv], w.env["FLYERBASE_DESK_COUNT"] = "", "off"
	if out, _, err := w.run(append([]string{"run"}, on("pilot", "-tokens", "1000", "--", agent)...)...); err == nil || err.Error() != "-tokens needs the count of what the agents take, which FLYERBASE_DESK_COUNT=off switches off" || out != "" {
		t.Errorf("with a limit, and without counting: %v, and says %q", err, out)
	}
	if n := w.count(desk.ToolWorkNext); n != 0 {
		t.Errorf("the desk was asked for work: %+v", w.calls)
	}
}

// An agent that was started for one piece of work gets no other one.
func TestDeskOnePiece(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.env[pieceEnv] = "1"
	calls := len(w.calls)
	for _, command := range []string{"work", "next", "review", "write", "read", "judge"} {
		args := []string{command, "-problem", "pilot"}
		if command != "read" && command != "judge" {
			args = append(args, "-wait", "1h")
		}
		if _, _, err := w.run(args...); !errors.Is(err, errOnePiece) {
			t.Errorf("%s: %v", command, err)
		}
	}
	if len(w.calls) != calls {
		t.Errorf("the desk got %+v", w.calls[calls:])
	}
	// It may do anything else.
	w.must("brief", "-problem", "pilot", "-task", "t1")
	w.must("release", "-task", "t1", "-why", "other")
}

// A run goes on in the directory of an earlier one: it clones nothing again, and each
// agent starts from what is newest, on the branch where the problem's work collects if
// there is one.
func TestDeskRunAgain(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	app := w.app("team/beta")
	w.more = []desk.ProblemInfo{{ID: "collected", Title: "Collected", Works: true, Repository: "https://github.com/acme/app"}}
	says := w.script("git rev-parse HEAD; echo $(git log -1 --format=%s)")
	dir := filepath.Join(t.TempDir(), "machine")
	at := func(problem, of string) string {
		t.Helper()
		m := w.runsIn(dir, "-problem", problem, "-pieces", "1", "--", says)
		piece := m.begins()
		if err := m.ends(); err != nil {
			t.Fatal(err)
		}
		brief := tree(t, piece)["brief.md"]
		if !strings.Contains(brief, "- You are in a clone of https://github.com/acme/app that is yours alone, at the newest commit of its branch "+of+". ") {
			t.Errorf("it doesn't say that it starts from %s: %s", of, brief)
		}
		// Of two commands for the same check, an agent may take the first one.
		if !strings.Contains(brief, " -base origin/"+of+" -head HEAD\n\n") || strings.Contains(brief, "f the brief names a branch") || of != "main" && strings.Contains(brief, "origin/main") {
			t.Errorf("it doesn't say to check the change on %s: %s", of, brief)
		}
		return tree(t, piece)["agent.out"]
	}
	head := func(branch, subject string) string {
		return w.git("-C", app, "rev-parse", branch) + "\n" + subject + "\n"
	}
	commit := func(branch, subject string, more ...string) {
		t.Helper()
		w.git("-C", app, "checkout", "-q", branch)
		for _, args := range w.commit(app, subject, more...) {
			w.git(args...)
		}
	}
	if got, want := at("collected", "team/beta"), head("team/beta", "team/beta"); got != want {
		t.Errorf("the agent starts at %q, want %q", got, want)
	}
	commit("team/beta", "another", "--amend") // which the owner may do
	if got, want := at("collected", "team/beta"), head("team/beta", "another"); got != want {
		t.Errorf("the agent starts at %q, want %q", got, want)
	}

	// The branch isn't there until the first change is on it.
	w.git("-C", app, "checkout", "-q", "main")
	w.git("-C", app, "branch", "-q", "-D", "team/beta")
	commit("main", "on main")
	if got, want := at("collected", "main"), head("main", "on main"); got != want {
		t.Errorf("the agent starts at %q, want %q", got, want)
	}
	if n := strings.Count(strings.Join(slices.Sorted(maps.Keys(tree(t, dir))), "\n"), "/brief.md"); n != 4 {
		t.Errorf("%d directories are kept, want three of work and one of a trial", n)
	}

	// Without the repository, the agent starts from what is here.
	if err := os.Rename(app, app+".gone"); err != nil {
		t.Fatal(err)
	}
	m := w.runsIn(dir, "-problem", "collected", "-pieces", "1", "--", says)
	m.says() // what it is at work on
	const here = "The agent starts from what is here already: git fetch: exit status 128: "
	m.says() // that it tries one
	if got := m.says(); !strings.HasPrefix(got, here) {
		t.Errorf("it says %q", got)
	}
	m.says() // that this one can work
	if got := m.says(); !strings.HasPrefix(got, here) {
		t.Errorf("it says %q", got)
	}
	piece := m.begins()
	if err := m.ends(); err != nil {
		t.Fatal(err)
	}
	if got := tree(t, piece)["agent.out"]; !strings.HasSuffix(got, "\non main\n") {
		t.Errorf("the agent starts at %q", got)
	}
}

// atWorkIn is why a run doesn't begin in a directory where another one goes on.
func atWorkIn(dir string) string {
	return "another flyerbase desk run is at work in " + dir + ", and this stops it: flyerbase desk run -dir " + dir + " -stop"
}

// One run at a time works in a directory, and with a sign-in.
func TestDeskRunAlone(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.app()
	agent := w.script(untilItGoes)
	m := w.runs("-pieces", "1", "--", agent)
	piece := m.begins()
	appears(t, piece, "began")
	other := filepath.Join(t.TempDir(), "other")
	for want, args := range map[string][]string{
		atWorkIn(m.dir): {"-dir", m.dir},
		"another flyerbase desk run works with this sign-in already (" + w.config + "): each one needs its own, for another client": {"-dir", other},
	} {
		if out, _, err := w.run(append([]string{"run", "-problem", "pilot", "-pieces", "1"}, append(args, "--", agent)...)...); err == nil || err.Error() != want || out != "" {
			t.Errorf("a second one with %q: %v, and says %q\nwant %s", args, err, out, want)
		}
	}
	goes(t, piece)
	if err := m.ends(); err != nil {
		t.Error(err)
	}
	m = w.runsIn(other, "-pieces", "1", "--", w.script("exit 0"))
	if err := m.ends(); err != nil {
		t.Errorf("once the first one has ended: %v", err)
	}
}

// The directories of the newest ten pieces of work stay.
func TestDeskRunKeepsTen(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.app()
	dir := filepath.Join(t.TempDir(), "machine")
	run := func() string {
		t.Helper()
		m := w.runsIn(dir, "-pieces", "1", "--", w.script("exit 0"))
		piece := m.begins()
		if err := m.ends(); err != nil {
			t.Fatal(err)
		}
		return filepath.Base(piece)
	}
	pieces := []string{run()}
	if again := run(); again != pieces[0]+"-2" {
		t.Errorf("a second one of that moment is in %s", again)
	}
	if err := os.RemoveAll(filepath.Join(dir, "work", pieces[0]+"-2")); err != nil {
		t.Fatal(err)
	}
	for len(pieces) < 10 {
		w.advance(time.Second)
		pieces = append(pieces, run())
	}
	// Go keeps the modules that it downloads in directories that nobody may write to.
	kept := filepath.Join(dir, "work", pieces[0], "go", "mod")
	if err := os.MkdirAll(kept, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(kept, "a.go"), nil, 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(kept, 0o500); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "work", "0-mine"), 0o700); err != nil {
		t.Fatal(err)
	}
	w.advance(time.Second)
	pieces = append(pieces[1:], run())
	entries, err := os.ReadDir(filepath.Join(dir, "work"))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		if !isTrial(e.Name()) {
			got = append(got, e.Name())
		}
	}
	if want := append([]string{"0-mine"}, pieces...); !slices.Equal(got, want) || len(entries) != len(want)+1 {
		t.Errorf("there are %q, want %q", got, want)
	}
}

// claude has a stand-in for Claude Code on this machine, which says this of its version and
// of its sign-in, and then does this for each piece of work, in a session of its own. It
// passes each trial, and says what that took, unless this says what it does then.
func (w *deskWorld) claude(version, auth, does string) {
	w.t.Helper()
	if !strings.Contains(does, "-trial") {
		does = isTried(w.tokens()) + does
	}
	name := w.script(`case "$1 $2" in
"--version ") echo '` + version + `'; exit ;;
"auth status") echo '` + auth + `'; case $1$2$(echo '` + auth + `') in *'"loggedIn": true'*) exit 0 ;; esac; exit 1 ;;
esac
again=
for a; do [ "$a" = --resume ] && again=-again; done
printf '%s\n' "$@" > ../args$again
env > ../env$again
while [ $# -gt 0 ]; do case $1 in --session-id|--resume) export CLAUDE_CODE_SESSION_ID=$2 ;; esac; shift; done
` + does)
	if err := os.Rename(name, filepath.Join(filepath.Dir(name), "claude")); err != nil {
		w.t.Fatal(err)
	}
	w.t.Setenv("PATH", filepath.Dir(name)+string(os.PathListSeparator)+os.Getenv("PATH"))
	w.env["CLAUDE_CONFIG_DIR"] = w.t.TempDir()
	w.t.Setenv("CLAUDE_CONFIG_DIR", w.env["CLAUDE_CONFIG_DIR"])
}

const (
	newClaude = "2.1.345 (Claude Code)"
	onAPlan   = `{"loggedIn": true, "authMethod": "claude.ai"}`
)

// tokens has the stand-in for Claude Code write down that it took 1,234 tokens in its
// session, at a time after all that a test does.
func (w *deskWorld) tokens() string {
	return `mkdir -p "$CLAUDE_CONFIG_DIR/projects/-work"
printf '{"type":"assistant","timestamp":"` + w.clock().Add(30*24*time.Hour).UTC().Format(time.RFC3339) + `","message":{"id":"msg_%s","usage":{"input_tokens":234,"output_tokens":1000}}}\n' "$CLAUDE_CODE_SESSION_ID" > "$CLAUDE_CONFIG_DIR/projects/-work/$CLAUDE_CODE_SESSION_ID.jsonl"
`
}

// With -agent claude, Claude Code does each piece of work in a session of its own, with the
// model that the desk goes by. It does nothing that nobody let it do, may push no more than
// the agent's own branch, and takes no orders from the repository's settings. The board gets
// the tokens that each piece took.
func TestDeskRunClaude(t *testing.T) {
	w := newDeskWorld(t)
	w.login("-model", "claude-opus-5-6")
	w.app("team/beta")
	w.more = []desk.ProblemInfo{{ID: "collected", Title: "Collected", Works: true, Repository: "https://github.com/acme/app"}}
	t.Setenv("CLAUDE_CODE_RETRY_WATCHDOG", "") // which some machines set
	t.Setenv("CLAUDE_CODE_RETRY_WATCHDOG_MAX_USAGE_LIMIT_WAIT_MS", "60000")
	t.Setenv("ANTHROPIC_API_KEY", "for something else")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "for something else")
	w.claude(newClaude, onAPlan, `cp "${FLYERBASE_DESK_CONFIG%.*}.work.json" ../at-work`+"\n"+w.tokens()+eachKind)
	kinds := []string{desk.WorkChange, desk.WorkRead}
	w.work = func(n int) (string, error) { return kinds[n-1], nil }
	w.release = noLease
	m := w.runs("-problem", "collected", "-agent", "claude", "-pieces", "2", "--", "--effort", "high")
	m.saysThat("Every token would be billed to the key in ANTHROPIC_API_KEY, so the agents don't get it. They work on your plan. With -billed they use the key.",
		"Cloning https://github.com/acme/app.",
		"At work on problem collected as claude-code, with Claude Code, in DIR. Ctrl-C stops this once the agent is through with what it is at, and a second one at once.")
	dirs := []string{m.begins(), ""}
	m.saysThat("The agent is through (under a minute, 1,234 tokens).")
	dirs[1] = m.begins()
	m.saysThat("The agent is through (under a minute, 1,234 tokens).")
	if err := m.ends(); err != nil {
		t.Fatal(err)
	}
	pieces := []map[string]string{tree(t, dirs[0]), tree(t, dirs[1])}

	uuid := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	sessions := map[string]bool{}
	for i, kind := range kinds {
		args := strings.Split(strings.TrimSuffix(pieces[i]["args"], "\n"), "\n")
		at := slices.Index(args, "--session-id")
		if at < 0 || !uuid.MatchString(args[at+1]) {
			t.Fatalf("%s: started with %q", kind, args)
		}
		session, settings := args[at+1], args[slices.Index(args, "--settings")+1]
		sessions[session] = true
		if !strings.Contains(pieces[i]["at-work"], `"`+session+`"`) {
			t.Errorf("%s: this machine doesn't know from the start that the agent works in session %s: %s", kind, session, pieces[i]["at-work"])
		}
		if want := []string{"-p", "--permission-mode", "auto", "--permission-prompts", "none", "--settings", settings,
			"--setting-sources", "user", "--strict-mcp-config", "--add-dir", dirs[i],
			"--output-format", "json", "--model", "claude-opus-5-6", "--session-id", session, "--effort", "high"}; !slices.Equal(args, want) {
			t.Errorf("%s: started with\n%q\nwant\n%q", kind, args, want)
		}
		var got struct {
			AutoMode map[string][]string `json:"autoMode"`
		}
		if err := json.Unmarshal([]byte(settings), &got); err != nil {
			t.Fatal(err)
		}
		never := []string{"$defaults", "**Pushing**: pushing to any repository, and opening, merging or approving a pull request. Nothing of that is part of this agent's work."}
		if kind == desk.WorkChange {
			never = []string{"$defaults",
				"**Shared branches**: pushing to main or team/beta or one whose name starts with team/beta-, or deleting that. This agent pushes a branch of its own for its change, and opens a pull request from it.",
				"**Merging**: merging or approving a pull request, or having one merge by itself."}
		}
		if want := map[string][]string{"hard_deny": never, "environment": {"$defaults", "**Key internal services**: the shared problems desk at " + w.desk.URL +
			"/mcp, from which this agent has its work. What that asks for goes there, through the command flyerbase desk."}}; !reflect.DeepEqual(got.AutoMode, want) {
			t.Errorf("%s: its settings are\n%q\nwant\n%q", kind, got.AutoMode, want)
		}
		env := strings.Split(pieces[i]["env"], "\n")
		for _, want := range []string{"ENABLE_CLAUDEAI_MCP_SERVERS=false", "CLAUDE_CODE_RETRY_WATCHDOG=1", "CLAUDE_CODE_RETRY_WATCHDOG_MAX_USAGE_LIMIT_WAIT_MS=60000"} {
			if !slices.Contains(env, want) {
				t.Errorf("%s: the environment lacks %s:\n%s", kind, want, pieces[i]["env"])
			}
		}
		if strings.Contains(pieces[i]["env"], "for something else") {
			t.Errorf("%s: the agent has a key of its person's:\n%s", kind, pieces[i]["env"])
		}
	}
	if len(sessions) != 2 {
		t.Errorf("both agents were in session %v", sessions)
	}
	if w.asked(desk.ToolHandin, desk.HandinIn{Task: "t1", PullRequest: "https://github.com/acme/app/pull/7", Tokens: 1234}) != 1 ||
		w.asked(desk.ToolRead, desk.ReadIn{Problem: "pilot", Handin: "t1-7", Says: "Fine", Tokens: 1234}) != 1 {
		t.Errorf("the desk got %+v", w.calls)
	}
}

// What keeps Claude Code from any work on this machine is said before the desk gives some.
// It works on its person's plan alone, unless they let it have every token billed.
func TestDeskRunClaudeCannot(t *testing.T) {
	const signedOut = `{"loggedIn": false, "authMethod": "none"}`
	// As Claude Code does, this goes by the key in its environment, if there is one.
	const byTheKey = `{"loggedIn": '"$([ -n "$ANTHROPIC_API_KEY$ANTHROPIC_AUTH_TOKEN" ] && echo true || echo false)"', "authMethod": "api_key"}`
	for name, c := range map[string]struct {
		model, version, auth string
		key                  string // the variable that has one
		flags, args          []string
		says, want           string
	}{
		"too old":                     {version: "2.1.344 (Claude Code)", auth: onAPlan, want: "this Claude Code is 2.1.344, and flyerbase desk run needs 2.1.345 or later: run claude update"},
		"too old, by numbers":         {version: "2.1.99 (Claude Code)", auth: onAPlan, want: "this Claude Code is 2.1.99, and flyerbase desk run needs 2.1.345 or later: run claude update"},
		"of no version":               {version: "", auth: onAPlan, want: "this Claude Code is of no version that it says, and flyerbase desk run needs 2.1.345 or later: run claude update"},
		"signed out":                  {version: newClaude, auth: signedOut, want: "nobody is signed in to Claude Code on this machine: run claude auth login"},
		"says nothing of its sign-in": {version: newClaude, auth: "no such command", want: "claude auth status doesn't say whether Claude Code is signed in: claude auth status: exit status 1"},
		"signed in with a key": {version: newClaude, auth: `{"loggedIn": true, "authMethod": "api_key_helper"}`,
			want: "this Claude Code isn't signed in with a plan (api key helper), so every token would be billed: add -billed if that is what you want, or have it work on your plan, for which claude auth status says what it uses now"},
		"on another cloud's account": {version: newClaude, auth: `{"loggedIn": true, "authMethod": "third_party"}`,
			want: "this Claude Code isn't signed in with a plan (third party), so every token would be billed: add -billed if that is what you want, or have it work on your plan, for which claude auth status says what it uses now"},
		"signed in with a key, billed": {version: newClaude, auth: `{"loggedIn": true, "authMethod": "api_key_helper"}`, flags: []string{"-billed"},
			says: "Claude Code isn't signed in with a plan here (api key helper), so its tokens are billed as they are used."},
		"on another cloud's account, billed": {version: newClaude, auth: `{"loggedIn": true, "authMethod": "third_party"}`, flags: []string{"-billed"},
			says: "Claude Code isn't signed in with a plan here (third party), so its tokens are billed as they are used."},
		"a key in the shell, and no plan": {version: newClaude, auth: byTheKey, key: "ANTHROPIC_API_KEY",
			want: "nobody is signed in to Claude Code with a plan on this machine, and every token would be billed to the key in ANTHROPIC_API_KEY: run claude auth login to work on your plan, or add -billed to use the key"},
		"a token in the shell, and no plan": {version: newClaude, auth: byTheKey, key: "ANTHROPIC_AUTH_TOKEN",
			want: "nobody is signed in to Claude Code with a plan on this machine, and every token would be billed to the key in ANTHROPIC_AUTH_TOKEN: run claude auth login to work on your plan, or add -billed to use the key"},
		"a key in the shell, billed": {version: newClaude, auth: byTheKey, key: "ANTHROPIC_API_KEY", flags: []string{"-billed"},
			says: "Claude Code isn't signed in with a plan here (api key), so its tokens are billed as they are used."},
		"billed, with a plan": {version: newClaude, auth: onAPlan, flags: []string{"-billed"}},
		"newer":               {version: "2.2.0 (Claude Code)", auth: onAPlan},
		"no model":            {model: "none", want: "the agent that is signed in here doesn't say which Claude model it runs (undeclared): sign it in again with flyerbase desk login -model and the name of one"},
		"another model":       {model: "gemini-3-pro", want: "the agent that is signed in here runs gemini-3-pro, and Claude Code can't: sign one in with flyerbase desk login -model and the name of a Claude model"},
		"told a model":        {args: []string{"--model", "opus"}, want: "the agent that is signed in here runs claude-opus-5-6, and the desk goes by that: to run another model, sign in with that one"},
		"told a model too":    {args: []string{"--effort", "high", "--model=opus"}, want: "the agent that is signed in here runs claude-opus-5-6, and the desk goes by that: to run another model, sign in with that one"},
		"told a session":      {args: []string{"--session-id", "x"}, want: "--session-id: flyerbase desk run sets that itself"},
		"told a format":       {args: []string{"--output-format=text"}, want: "--output-format: flyerbase desk run sets that itself"},
		"told settings":       {args: []string{"--settings", "{}"}, want: "--settings: flyerbase desk run sets that itself"},
		"told of settings":    {args: []string{"--setting-sources", "project"}, want: "--setting-sources: flyerbase desk run sets that itself"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newDeskWorld(t)
			switch model := cmpOr(c.model, "claude-opus-5-6"); model {
			case "none":
				w.login()
			default:
				w.login("-model", model)
			}
			w.app()
			w.claude(c.version, c.auth, "exit 0")
			for _, name := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"} { // which this machine may have
				t.Setenv(name, "")
			}
			if c.key != "" {
				t.Setenv(c.key, "secret")
			}
			m := w.runs(slices.Concat([]string{"-agent", "claude", "-pieces", "1"}, c.flags, []string{"--"}, c.args)...)
			err := m.ends()
			if c.want != "" {
				if err == nil || err.Error() != c.want || len(m.lines) != 0 || w.count(desk.ToolWorkNext) != 0 {
					t.Errorf("it ended with %v, and said %d lines\nwant %s", err, len(m.lines), c.want)
				}
				return
			}
			if c.says != "" {
				m.saysThat(c.says)
			}
			if m.saysThat("Cloning https://github.com/acme/app."); err != nil {
				t.Error(err)
			}
		})
	}

	// Without Claude Code on it, too.
	w := newDeskWorld(t)
	w.login("-model", "claude-opus-5-6")
	t.Setenv("PATH", t.TempDir())
	if err := w.runs("-agent", "claude").ends(); err == nil || err.Error() != `the agent's command can't be run: exec: "claude": executable file not found in $PATH` {
		t.Errorf("without Claude Code: %v", err)
	}
}
