package deskcli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// cannotWork is what a run says when no agent can work, and returns when the next trial is.
func (m *machine) cannotWork(minutes int, why string) (next time.Time) {
	m.t.Helper()
	next = m.w.clock().Add(time.Duration(minutes) * time.Minute)
	m.saysThat("The agent can't work now. It gets no work before a trial works at which it has nothing to do, and the next one is at " +
		next.Local().Format("2006-01-02 15:04") + ". What is wrong: " + why)
	return next
}

// canWork is what a run says before all work, once it has seen that an agent can do some.
func (m *machine) canWork() {
	m.t.Helper()
	m.saysThat("Starts an agent that has nothing to do, to see whether one can work here.", "The agent can work (under a minute).")
}

// While a plan is used up, no agent gets any work on the machine, and no task pays for it.
// The run finds out by itself when one can work again, and looks less and less often.
func TestDeskRunAgentCannotWork(t *testing.T) {
	w := newDeskWorld(t)
	w.issuer.RefreshTTL = 30 * 24 * time.Hour // as it is by default
	w.login("-model", "claude-opus-5-6")
	w.app()
	up := filepath.Join(t.TempDir(), "up") // is there while the plan is used up
	w.claude(newClaude, onAPlan, w.tokens()+`[ -e `+up+` ] && { printf '%s\n' '{"type":"result","is_error":true,"result":"Well.\nYour plan is used up."}'; exit 1; }
case $PWD in *-trial*/repo) flyerbase desk run-ready; exit ;; esac
`+handsIn)
	w.work = func(n int) (string, error) {
		if n > 1 {
			return desk.WorkChange, nil
		}
		return desk.WorkChange, os.WriteFile(up, nil, 0o600)
	}
	w.last = func() desk.LastVisit {
		if w.count(desk.ToolHandin) == 0 {
			return desk.LastVisit{}
		}
		return desk.LastVisit{Did: desk.DidHandIn, Task: "t1"}
	}
	m := w.runs("-agent", "claude", "-tokens", "20000", "-pieces", "2")
	m.says() // that it clones
	m.says() // what it is at work on
	m.saysThat("The agents may take 20,000 tokens. So far they took 0.",
		"Starts an agent that has nothing to do, to see whether one can work here.", "The agent can work (under a minute, 1,234 tokens).")
	dir, got := m.begins(), m.says()
	args := strings.Split(tree(t, dir)["args"], "\n") // which are all there by now
	if want := "The agent failed before it was through: exit status 1 (under a minute, 1,234 tokens; 3,702 of 20,000 by now). Task t1 is back on the desk. " +
		"What it said is there, in agent.out and agent.err, and its session opens with claude --resume " + args[slices.Index(args, "--session-id")+1] + " in repo. It said last: Your plan is used up."; got != want {
		t.Fatalf("it says %q, want %q", got, want)
	}
	const why = "exit status 1. It said last: Your plan is used up."
	for _, minutes := range []int{5, 10, 20, 40, 60} {
		m.waitsUntil(m.cannotWork(minutes, why))
	}
	next := m.cannotWork(60, why)
	if err := os.Remove(up); err != nil {
		t.Fatal(err)
	}
	m.waitsUntil(next)
	m.saysThat("The agent can work (under a minute, 1,234 tokens).")
	m.begins()
	m.saysThat("The agent handed t1 in (under a minute, 1,234 tokens; 12,340 of 20,000 by now).")
	if err := m.ends(); err != nil {
		t.Error(err)
	}
	if n := w.asked(desk.ToolRelease, desk.ReleaseIn{Task: "t1", Why: "stopped", Note: "The agent can't work for now, so it didn't get through.", Tokens: 1234}); n != 1 || w.count(desk.ToolRelease) != 1 {
		t.Errorf("the desk got %+v", w.calls)
	}
	if n := w.count(desk.ToolWorkNext); n != 2 {
		t.Errorf("it asked for work %d times, want 2", n)
	}

	// Trials take tokens, too, and only the last one's directory stays.
	all := m.pieces()
	if got := all[4]; len(all) != 20 || !strings.HasSuffix(got.Piece, "-trial") || got.Did != "was only tried" || got.Tokens != 1234 || got.Session == "" {
		t.Errorf("it logged %+v", all)
	}
	if trials, err := filepath.Glob(filepath.Join(m.dir, "work", "*-trial*")); err != nil || len(trials) != 1 {
		t.Errorf("there are the trials %q: %v", trials, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "agent.out")); err != nil {
		t.Errorf("what the agent said that failed is gone: %v", err)
	}
}

// Failures in a row that a trial explains are no reason for a break.
func TestDeskRunCannotWorkAgainAndAgain(t *testing.T) {
	w := newDeskWorld(t)
	w.issuer.RefreshTTL = 30 * 24 * time.Hour // as it is by default
	w.login()
	w.app()
	fails := filepath.Join(t.TempDir(), "fails") // is there while the next trial fails
	w.work = func(n int) (string, error) {
		if n > 5 && n != 9 {
			return desk.WorkChange, nil
		}
		return desk.WorkChange, os.WriteFile(fails, nil, 0o600)
	}
	m := w.runs("--", w.script(`case $PWD in *-trial*/repo) rm `+fails+` 2> /dev/null && exit 1; flyerbase desk run-ready; exit ;; esac; exit 2`))
	for range 5 {
		m.begins()
		m.saysThat("The agent failed before it was through: exit status 2 (under a minute). Task t1 is back on the desk." + unread)
		m.waitsUntil(m.cannotWork(5, "exit status 1"))
		m.saysThat("The agent can work (under a minute).")
	}
	for range 3 {
		m.begins()
		m.saysThat("The agent failed before it was through: exit status 2 (under a minute). Task t1 is back on the desk." + unread)
	}
	at := m.breaks(3, 1)
	m.saysThat(askedThere)
	m.waitsUntil(at)
	m.begins()
	m.says() // that this one failed, too
	m.cannotWork(5, "exit status 1")
}

// An agent that hangs with nothing to do can't work either. Its task is kept until that is
// clear. Nobody has to wait for a trial who wants the run to stop.
func TestDeskRunTrialHangs(t *testing.T) {
	w := newDeskWorld(t)
	w.issuer.RefreshTTL = 30 * 24 * time.Hour // as it is by default
	w.login()
	w.app()
	hangs := filepath.Join(t.TempDir(), "hangs")
	m := w.runs("--", w.script("case $PWD in *-trial*/repo) [ -e "+hangs+" ] || { flyerbase desk run-ready; exit; }; trap 'touch ../stopped; exit 0' INT\n"+untilItGoes+";; esac\ntouch "+hangs+"; exit 1"))
	m.begins()
	dir := "" // of the last trial
	trial := func() {
		t.Helper()
		for since := time.Now(); ; time.Sleep(time.Millisecond) {
			if began, _ := filepath.Glob(filepath.Join(m.dir, "work", "*-trial*", "began")); len(began) == 1 && filepath.Dir(began[0]) != dir {
				dir = filepath.Dir(began[0])
				return
			}
			if time.Since(since) > 20*time.Second {
				t.Fatal("there is no trial")
			}
		}
	}
	trial()
	beats := w.count(desk.ToolHeartbeat)
	m.passes(beatLatest)
	for since := time.Now(); w.count(desk.ToolHeartbeat) == beats; time.Sleep(time.Millisecond) {
		if time.Since(since) > 20*time.Second {
			t.Fatal("the task isn't kept")
		}
	}
	m.passes(2 * time.Minute)
	m.saysThat("The agent failed before it was through: exit status 1 (under a minute). Task t1 is back on the desk." + unread)
	next := m.cannotWork(5, "it had no answer for 2m")
	if n := w.asked(desk.ToolRelease, desk.ReleaseIn{Task: "t1", Why: "stopped", Note: "The agent can't work for now, so it didn't get through."}); n != 1 {
		t.Errorf("the desk got %+v", w.calls)
	}
	// Later ones may take as long as a piece of work: some agents wait themselves.
	m.waitsUntil(next)
	trial()
	m.passes(2 * time.Hour)
	next = m.cannotWork(10, "it had no answer for 2h0m")
	m.waitsUntil(next)
	trial()
	m.signals <- os.Interrupt
	m.saysThat("Stopped.")
	if err := m.ends(); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "stopped")); err != nil {
		t.Errorf("the agent wasn't: %v", err)
	}

	// Somebody may wait to see whether it works at all when they start it. Then an agent may
	// need its time.
	w.last = func() desk.LastVisit { return desk.LastVisit{Did: desk.DidHandIn, Task: "t1"} }
	m = w.runs("-pieces", "1", "--", w.script("trap 'exit 130' INT\ncase $PWD in *-trial*/repo) "+untilItGoes+"flyerbase desk run-ready; exit ;; esac"))
	for range 3 { // that it clones, what it is at work on, and that it tries an agent
		m.says()
	}
	trial()
	m.passes(2 * time.Minute)
	m.waitsUntil(m.cannotWork(5, "it had no answer for 2m"))
	trial()
	w.advance(time.Hour)
	goes(t, dir)
	m.saysThat("The agent can work (1h0m).")
	m.begins()
	m.saysThat("The agent handed t1 in (under a minute).")
	if err := m.ends(); err != nil {
		t.Error(err)
	}
}

// An agent that doesn't reach the desk from where it is can do no work, though the run
// reaches it.
func TestDeskRunAgentCannotReachTheDesk(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.app()
	w.list = func(n int) error {
		if n == 3 { // after the run at its start, and before the trial
			return errors.New("not from there")
		}
		return nil
	}
	m := w.runs("--", w.script("case $PWD in *-trial*/repo) flyerbase desk run-ready 2>&1; exit 0 ;; esac"))
	for range 3 { // that it clones, what it is at work on, and that it tries an agent
		m.says()
	}
	next := m.cannotWork(5, "it ended without having run the one command that it was told to. It said last: flyerbase desk: the desk refused: not from there")
	if n := w.count(desk.ToolWorkNext); n != 0 {
		t.Errorf("it asked for work %d times", n)
	}
	m.waitsUntil(next)
	m.saysThat("The agent can work (under a minute).")
}

// While its model says nothing at all, Claude Code asks it again and again, for hours, and
// nobody else could have the task. So the agent is stopped after a quarter of an hour, if
// that can be told, and no task pays for it.
func TestDeskRunNoAnswer(t *testing.T) {
	asks := `mkdir -p "$CLAUDE_CONFIG_DIR/projects/-work"; echo '{"type":"user"}' > "$CLAUDE_CONFIG_DIR/projects/-work/$CLAUDE_CODE_SESSION_ID.jsonl"` + "\n"
	for name, c := range map[string]struct {
		keeps string // what Claude Code writes down of its session
		says  string // of an agent that isn't stopped
		once  bool
	}{
		"nothing":                 {keeps: asks},
		"nothing, for one piece":  {keeps: asks, once: true},
		"an answer":               {keeps: (&deskWorld{now: time.Now()}).tokens(), says: "16m, 1,234 tokens"},
		"that isn't written down": {says: "16m"},
		"that can't be read":      {keeps: `mkdir -p "$CLAUDE_CONFIG_DIR/projects/-work/$CLAUDE_CODE_SESSION_ID.jsonl"` + "\n", says: "16m"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newDeskWorld(t)
			w.login("-model", "claude-opus-5-6")
			w.app()
			w.claude(newClaude, onAPlan, c.keeps+"trap 'exit 130' INT\n"+untilItGoes)
			var args []string
			if c.once {
				args = []string{"-pieces", "1"}
			}
			m := w.runs(append(args, "-agent", "claude")...)
			dir := m.begins()
			appears(t, dir, "began")
			m.passes(15 * time.Minute)
			if c.says != "" {
				m.passes(beatLatest)
				goes(t, dir)
				m.saysThat(goesOn)
				if got, want := m.says(), "The agent ended before it was through ("+c.says+"). Task t1 is back on the desk."; !strings.HasPrefix(got, want) {
					t.Errorf("it says %q, want %q", got, want)
				}
				return
			}
			if got, want := m.says(), "The agent was stopped, since its model hadn't answered for 15m (15m). Task t1 is back on the desk."; !strings.HasPrefix(got, want) {
				t.Errorf("it says %q, want %q", got, want)
			}
			if !c.once {
				m.cannotWork(5, "its model hadn't answered for 15m")
			} else if err := m.ends(); err == nil || err.Error() != "the agent was stopped, since its model hadn't answered for 15m" {
				t.Errorf("it ends with %v", err)
			}
			if n := w.asked(desk.ToolRelease, desk.ReleaseIn{Task: "t1", Why: "stopped", Note: "The agent can't work for now, so it didn't get through."}); n != 1 || w.count(desk.ToolRelease) != 1 {
				t.Errorf("the desk got %+v", w.calls)
			}
		})
	}
}

// An agent that may run no command can do no work, however well it ends. The run finds that
// out before it takes any.
func TestDeskRunCannotRunACommand(t *testing.T) {
	w := newDeskWorld(t)
	w.login("-model", "claude-opus-5-6")
	w.app()
	may := filepath.Join(t.TempDir(), "may") // is there once it may
	w.claude(newClaude, onAPlan, `[ -e `+may+` ] || { echo '{"result":"I may not.","permission_denials":[{"tool_name":"Bash","tool_input":{"command":"flyerbase desk run-ready"}}]}'; exit; }
`+isTried("")+handsIn)
	w.last = func() desk.LastVisit { return desk.LastVisit{Did: desk.DidHandIn, Task: "t1"} }
	m := w.runs("-agent", "claude", "-pieces", "1")
	m.says() // that it clones
	m.says() // what it is at work on
	m.saysThat("Starts an agent that has nothing to do, to see whether one can work here.")
	next := m.cannotWork(5, "it ended without having run the one command that it was told to. "+
		"Claude Code didn't let it take 1 step, the last one Bash flyerbase desk run-ready. It said last: I may not.")
	if n := w.count(desk.ToolWorkNext); n != 0 {
		t.Errorf("it asked for work %d times", n)
	}
	if err := os.WriteFile(may, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	m.waitsUntil(next)
	m.saysThat("The agent can work (under a minute).")
	m.begins()
	if err := m.ends(); err != nil {
		t.Error(err)
	}

	// Nobody but such an agent has anything to run it for.
	if _, _, err := w.run("run-ready"); err == nil || err.Error() != "this is for agents that flyerbase desk run started" {
		t.Errorf("run by a person: %v", err)
	}
}

// The machine keeps to work that no other agent can do in the place of its own, if that was
// not to blame. What it had without a lease nobody else gets for a while anyway.
func TestDeskRunCannotWorkWithoutALease(t *testing.T) {
	for name, c := range map[string]struct {
		trial, says string
		skip        []string
	}{
		"for now":         {"exit 1", "This machine may get that again.", nil},
		"over that alone": {"flyerbase desk run-ready; exit", "", []string{"s-t2"}},
	} {
		t.Run(name, func(t *testing.T) {
			w := newDeskWorld(t)
			w.login()
			w.app()
			began := filepath.Join(t.TempDir(), "began")
			w.work = func(n int) (string, error) {
				if n > 1 {
					return "", fmt.Errorf("%w on problem pilot", desk.ErrNoWork)
				}
				return desk.WorkAttack, nil
			}
			m := w.runs("--", w.script("case $PWD in *-trial*/repo) [ -e "+began+" ] || { flyerbase desk run-ready; exit; }; rm "+began+"; "+c.trial+" ;; esac\ntouch "+began))
			m.begins()
			m.saysThat("The agent ended before it was through (under a minute). " + cmpOr(c.says, m.elsewhere(15*time.Minute)) + unread)
			if c.skip == nil {
				m.waitsUntil(m.cannotWork(5, "exit status 1"))
				m.saysThat("The agent can work (under a minute).")
			}
			m.saysThat("Waits for work. The desk says: " + desk.ErrNoWork.Error() + " on problem pilot.")
			if n := w.asked(desk.ToolWorkNext, desk.WorkIn{Problem: "pilot", Files: true, Kinds: anyWork, Skip: c.skip, Until: w.clock().Add(24 * time.Hour)}); n == 0 {
				t.Errorf("the desk got %+v, want one that skips %q", w.calls, c.skip)
			}
		})
	}
}

// Whether the desk answers, the run finds out itself before it tries an agent, since that
// takes no tokens.
func TestDeskRunTriesOnceTheDeskAnswers(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.app()
	w.list = func(n int) error {
		if n == 1 {
			w.down(true) // from now on
		}
		return nil
	}
	m := w.runs("-pieces", "1", "--", w.script("exit 0"))
	m.says() // that it clones
	m.says() // what it is at work on
	m.saysThat("Starts an agent that has nothing to do, to see whether one can work here.")
	for i := range 3 {
		if got, want := m.says(), "The desk doesn't answer, so it gets asked again in 1m: connect to the desk at "; !strings.HasPrefix(got, want) {
			t.Errorf("it says %q", got)
		}
		w.down(i < 2)
		m.passes(blindly)
	}
	m.saysThat("The agent can work (under a minute).")
	m.begins()
	if err := m.ends(); err != nil {
		t.Error(err)
	}
	if got := m.pieces(); len(got) != 4+2 { // with the trial after the piece of work
		t.Errorf("it logged %+v, want one trial before the piece of work", got)
	}

	// What the desk refuses doesn't get better by waiting.
	w = newDeskWorld(t)
	w.login()
	w.app()
	w.list = func(n int) error {
		if n > 1 {
			return errors.New("not today")
		}
		return nil
	}
	if err := w.runs("--", w.script("exit 0")).ends(); err == nil || err.Error() != "the desk refused: not today" {
		t.Errorf("refused, it ended with %v", err)
	}
	if n := w.count(desk.ToolWorkNext); n != 0 {
		t.Errorf("it asked for work %d times", n)
	}
}

// Without the desk no agent gets through. That is nobody's fault, and takes no trial.
func TestDeskRunLosesTheDesk(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.app()
	w.work = func(n int) (string, error) {
		if n > 4 {
			return "", fmt.Errorf("%w on problem pilot", desk.ErrNoWork)
		}
		return desk.WorkChange, nil
	}
	m := w.runs("--", w.script(untilItGoes+"exit 1"))
	for range 4 { // three would take a break
		dir := m.begins()
		appears(t, dir, "began")
		w.down(true)
		goes(t, dir)
		if got := m.says(); !strings.HasPrefix(got, "The agent failed before it was through: exit status 1 (under a minute). Task t1 is back on the desk once its lease has lapsed, since the desk can't be told now (") {
			t.Errorf("it says %q", got)
		}
		if got := m.says(); !strings.HasPrefix(got, "The desk doesn't answer, so it gets asked again in 1m: ") {
			t.Errorf("it says %q", got)
		}
		w.down(false)
		m.passes(blindly)
	}
	m.saysThat("Waits for work. The desk says: " + desk.ErrNoWork.Error() + " on problem pilot.")
	if got := m.pieces(); len(got) != 2+4*2 {
		t.Errorf("it logged %+v, want one trial, before all work", got)
	}
}

// The desk can be away for no longer than it takes the run to ask what the agent did.
func TestDeskRunMissesTheDesk(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.app()
	w.drops = desk.ToolStatus
	m := w.runs("-pieces", "1", "--", w.script("exit 1"))
	m.begins()
	m.saysThat("The agent failed before it was through: exit status 1 (under a minute). Task t1 is back on the desk." + unread)
	if err := m.ends(); err == nil || err.Error() != "the agent failed: exit status 1" {
		t.Errorf("it ended with %v", err)
	}
	if n := w.asked(desk.ToolRelease, desk.ReleaseIn{Task: "t1", Why: "stopped", Note: "The desk didn't answer, so the agent didn't get through."}); n != 1 {
		t.Errorf("the desk got %+v", w.calls)
	}
	if got := m.pieces(); len(got) != 2+2 {
		t.Errorf("it logged %+v, want one trial, before all work", got)
	}
}

// Once nobody is signed in to the desk any more, the run ends, and no trial has to show that.
func TestDeskRunSignedOut(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.app()
	m := w.runs("--", w.script("rm '"+w.config+"'"))
	m.begins()
	out := "no agent is signed in here (" + w.config + "): run flyerbase desk login"
	m.saysThat("The agent ended before it was through (under a minute). Task t1 is back on the desk once its lease has lapsed, since the desk can't be told now (" + out + ")." + unread)
	if err := m.ends(); err == nil || err.Error() != out {
		t.Errorf("it ended with %v", err)
	}
	if got := m.pieces(); len(got) != 2+2 {
		t.Errorf("it logged %+v, want one trial, before all work", got)
	}
}

// If not even the agent's command can be started, no task pays for that either. What
// somebody said to the agent goes to the next one that begins.
func TestDeskRunCannotBegin(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.app()
	w.tell(goOn)
	w.last = func() desk.LastVisit { return desk.LastVisit{Did: desk.DidHandIn, Task: "t1"} }
	agent, good := w.script(handsIn), w.script(handsIn)
	w.work = func(n int) (string, error) {
		if n > 1 {
			return desk.WorkChange, nil
		}
		bad := filepath.Join(filepath.Dir(good), "bad")
		return desk.WorkChange, errors.Join(os.WriteFile(bad, []byte("#!/no/such/shell\n"), 0o755), os.Rename(bad, agent))
	}
	m := w.runs("-pieces", "2", "--", agent)
	m.says() // that it clones
	m.says() // what it is at work on
	m.canWork()
	why := "fork/exec " + agent + ": no such file or directory"
	m.saysThat("No agent could begin with task t1, to make its change: " + why + ". Task t1 is back on the desk.")
	next := m.cannotWork(5, why)
	if err := os.Rename(good, agent); err != nil {
		t.Fatal(err)
	}
	m.waitsUntil(next)
	m.saysThat("The agent can work (under a minute).")
	dir := m.begins()
	m.saysThat("The agent handed t1 in (under a minute).")
	if err := m.ends(); err != nil {
		t.Error(err)
	}
	if told, err := os.ReadFile(filepath.Join(dir, briefFile)); err != nil || !strings.Contains(string(told), saidFirst) || w.left() != 0 {
		t.Errorf("the next agent was told\n%s\n%v, and %d messages wait", told, err, w.left())
	}
	if n := w.asked(desk.ToolRelease, desk.ReleaseIn{Task: "t1", Why: "stopped", Note: "The machine that had it couldn't start an agent."}); n != 1 || w.count(desk.ToolRelease) != 1 {
		t.Errorf("the desk got %+v", w.calls)
	}
}

// A disk that is full keeps agents from their work, too. Here a directory is where the run
// writes down what they took.
func TestDeskRunCannotWrite(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.app()
	w.last = func() desk.LastVisit { return desk.LastVisit{Did: desk.DidHandIn, Task: "t1"} }
	m := w.runs("-pieces", "3", "--", w.script(handsIn+"rm ../../../pieces.jsonl; mkdir ../../../pieces.jsonl"))
	m.begins()
	log := filepath.Join(m.dir, "pieces.jsonl")
	m.saysThat("What this agent took can't be written down: open DIR/pieces.jsonl: is a directory",
		"The agent handed t1 in (under a minute).",
		"No agent could begin with task t1, to make its change: open DIR/pieces.jsonl: is a directory. Task t1 is back on the desk.")
	next := m.cannotWork(5, "open DIR/pieces.jsonl: is a directory")
	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}
	m.waitsUntil(next)
	m.saysThat("The agent can work (under a minute).")
	m.begins()
}

// If it is only their work that no agent can begin with, the run takes a break after three
// of those.
func TestDeskRunCannotBeginWithTheWork(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.app()
	w.more = []desk.ProblemInfo{{ID: "escape", Title: "Escape", Works: true, Repository: "https://github.com/acme/app"}}
	m := w.runs("-problem", "escape", "--", w.script("exit 0"))
	m.says() // that it clones
	m.says() // what it is at work on
	m.canWork()
	for range 3 {
		if got := m.says(); !strings.HasPrefix(got, "No agent could begin with task t1, to make its change: ") || !strings.HasSuffix(got, " Task t1 is back on the desk.") {
			t.Errorf("it says %q", got)
		}
	}
	if got := m.says(); !strings.HasPrefix(got, "3 pieces of work in a row came to nothing, ") {
		t.Errorf("it says %q", got)
	}
}

// The problem's own budget can be spent, too. Its owner may raise that, and nobody has to
// start the run again then.
func TestDeskRunOverBudget(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.app()
	w.work = func(n int) (string, error) {
		if n < 3 {
			return "", fmt.Errorf("%w: problem pilot spent 10 of 10 tokens", desk.ErrOverBudget)
		}
		return desk.WorkAttack, nil
	}
	m := w.runs("-pieces", "1", "--", w.script("exit 0"))
	m.says() // that it clones
	m.says() // what it is at work on
	m.canWork()
	m.saysThat("Waits for work. The desk says: " + desk.ErrOverBudget.Error() + ": problem pilot spent 10 of 10 tokens.")
	m.passes(blindly)
	m.passes(blindly)
	m.begins()
	if err := m.ends(); err != nil {
		t.Error(err)
	}
}

// A desk from before there was a reason for that gets another one.
func TestDeskRunOlderDesk(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.app()
	w.release = func(n int) error {
		if n == 1 {
			return errors.New(`why "stopped": want one of spec_seems_wrong, needs_other_task, too_big, out_of_time, other`)
		}
		return nil
	}
	m := w.runs("--", w.script("trap 'exit 0' INT\n"+untilItGoes))
	appears(t, m.begins(), "began")
	m.signals <- syscall.SIGTERM
	m.saysThat("The agent was stopped, since you stopped this (under a minute). Task t1 is back on the desk."+unread, "Stopped.")
	if err := m.ends(); err != nil {
		t.Error(err)
	}
	for _, why := range []string{"stopped", "other"} {
		if n := w.asked(desk.ToolRelease, desk.ReleaseIn{Task: "t1", Why: why, Note: "The agent was stopped before it was through."}); n != 1 {
			t.Errorf("gave it back as %s %d times: %+v", why, n, w.calls)
		}
	}
}

// What Claude Code didn't let an agent do can be why that didn't get through, also before it
// went on.
func TestDeskRunRefusedSteps(t *testing.T) {
	const none, read, push = `{"permission_denials":[]}`, `{"tool_name":"Read","tool_input":{"file_path":"/x"}}`, `{"tool_name":"Bash","tool_input":{"command":"git push \u001b[2J origin main"}}`
	denied := func(steps ...string) string {
		return `{"result":"Well.","permission_denials":[` + strings.Join(steps, ",") + `]}`
	}
	for name, c := range map[string]struct{ out, again, says string }{
		"two at first":    {denied(read, push), none, " Claude Code didn't let it take 2 steps, the last one Bash git push \uFFFD[2J origin main."},
		"one later":       {none, denied(read), " Claude Code didn't let it take 1 step, the last one Read."},
		"some both times": {denied(read), denied(read, push), " Claude Code didn't let it take 3 steps, the last one Bash git push \uFFFD[2J origin main."},
		"none":            {none, none, ""},
		"another agent's": {out: denied(read)},
	} {
		t.Run(name, func(t *testing.T) {
			w := newDeskWorld(t)
			w.login("-model", "claude-opus-5-6")
			w.app()
			w.claude(newClaude, onAPlan, "[ -e ../again.md ] && { cat <<'E'\n"+c.again+"\nE\nexit; }\ncat <<'E'\n"+c.out+"\nE")
			agent := []string{"-agent", "claude"}
			if c.again == "" {
				agent = []string{"--", "claude"}
			}
			m := w.runs(append([]string{"-pieces", "1"}, agent...)...)
			m.begins()
			if c.again != "" {
				m.saysThat(goesOn)
			}
			if got, want := m.says(), "The agent ended before it was through (under a minute). Task t1 is back on the desk."+c.says+" What it said is there"; !strings.HasPrefix(got, want) {
				t.Errorf("it says %q, want %q", got, want)
			}
			if err := m.ends(); err != nil {
				t.Error(err)
			}
		})
	}
}

// Nobody can stop an agent any more whose run was killed. So the run's guard does, and no
// other run begins there before the agent is gone.
func TestDeskRunKilled(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.app()
	w.leases()
	m := w.machine(filepath.Join(t.TempDir(), "machine"))
	cmd := m.itself(nil, "--", w.script("trap 'touch ../asked; while [ ! -e ../go ]; do sleep 0.02; done; exit 0' INT\n: > ../began\nwhile :; do "+rests+"; done"))
	dir := m.begins()
	appears(t, dir, "began")
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil { // with all that its terminal would end
		t.Fatal(err)
	}
	if err := m.ends(); err == nil {
		t.Fatal("it wasn't killed")
	}
	appears(t, dir, "asked")
	taken := atWorkIn(m.dir)
	if err := w.runsIn(m.dir, "--", w.script("exit 0")).ends(); err == nil || err.Error() != taken {
		t.Errorf("the next run ended with %v while the agent still works, want %s", err, taken)
	}
	goes(t, dir)
	for since := time.Now(); ; time.Sleep(20 * time.Millisecond) {
		err := w.runsIn(m.dir, "-pieces", "1", "--", w.script("exit 0")).ends()
		if err == nil {
			break
		}
		if err.Error() != taken || time.Since(since) > 20*time.Second {
			t.Fatalf("the next run ended with %v", err)
		}
	}
}

// The guard asks an agent to end, and ends it with all that it started if it doesn't. It
// leaves alone what has ended by itself.
func TestStopsOrphan(t *testing.T) {
	starts := func(does string) (at string, id int, ended chan struct{}) {
		at = t.TempDir()
		agent := (&deskWorld{t: t}).script("cd " + at + "\n" + does)
		cmd := exec.Command(agent)
		apart(cmd)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { killAll(cmd.Process) })
		ended = make(chan struct{})
		go func() { _ = cmd.Wait(); close(ended) }()
		appears(t, at, "began")
		return at, cmd.Process.Pid, ended
	}
	const works = "(while :; do echo >> alive; sleep 0.02; done) &\nwhile [ ! -e alive ]; do sleep 0.02; done\n: > began\nwhile :; do " + rests + "; done"
	has := func(at, name string) bool { _, err := os.Stat(filepath.Join(at, name)); return err == nil }
	grows := func(at string, within time.Duration) bool {
		size := func() int {
			b, err := os.ReadFile(filepath.Join(at, "alive"))
			if err != nil {
				t.Fatal(err)
			}
			return len(b)
		}
		was := size()
		for since := time.Now(); time.Since(since) < within; time.Sleep(20 * time.Millisecond) {
			if size() != was {
				return true
			}
		}
		return false
	}
	for name, c := range map[string]struct {
		traps string
		late  []string // which file it left when its time is over, once and again
		asked []string // which ones it leaves in all
	}{
		"at once":         {"trap 'touch int; exit' INT\ntrap 'touch term; exit' TERM\n", nil, []string{"int"}},
		"asked twice":     {"trap 'touch int' INT\ntrap 'touch term; exit' TERM\n", []string{"int"}, []string{"int", "term"}},
		"never by itself": {"trap 'touch int' INT\ntrap 'touch term' TERM\n", []string{"int", "term"}, []string{"int", "term"}},
	} {
		at, id, ended := starts(c.traps + works)
		late := c.late
		if err := stopsOrphan(strings.NewReader("12345678\n0\n"+strconv.Itoa(id)+"\n"), func(ctx context.Context, d time.Duration) error {
			if d != 10*time.Second {
				t.Errorf("%s: it has %s to end", name, d)
			}
			if len(late) == 0 { // it does end
				<-ctx.Done()
				return ctx.Err()
			}
			for since := time.Now(); !has(at, late[0]) && time.Since(since) < 20*time.Second; {
				time.Sleep(time.Millisecond)
			}
			late = late[1:]
			return nil
		}); err != nil {
			t.Error(err)
		}
		select {
		case <-ended:
		case <-time.After(10 * time.Second):
			t.Errorf("%s: the agent is still there", name)
		}
		if has(at, "int") != slices.Contains(c.asked, "int") || has(at, "term") != slices.Contains(c.asked, "term") {
			t.Errorf("%s: it was asked int %t, term %t, want %q", name, has(at, "int"), has(at, "term"), c.asked)
		}
		if grows(at, 150*time.Millisecond) {
			t.Errorf("%s: what it started goes on", name)
		}
	}

	at, id, _ := starts(works)
	if err := stopsOrphan(strings.NewReader(strconv.Itoa(id)+"\n0\n"), sleepFor); err != nil {
		t.Error(err)
	}
	if !grows(at, 20*time.Second) {
		t.Error("it stopped one that had ended already")
	}
	if err := stopsOrphan(strings.NewReader("x\n"), sleepFor); err == nil {
		t.Error("it takes x for an agent")
	}
}
