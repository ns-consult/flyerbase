package deskcli

import (
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// Claude Code sometimes stops to report or to ask something, though nobody is there. It goes
// on then, once, in the session that has all that it knows by then.
func TestDeskRunGoesOn(t *testing.T) {
	w := newDeskWorld(t)
	w.login("-model", "claude-opus-5-6")
	w.app()
	w.claude(newClaude, onAPlan, `cat > ../told
[ -e ../again.md ] || { `+w.tokens()+`echo '{"result":"Shall I go on?"}'; exit; }
kept=$CLAUDE_CONFIG_DIR/projects/-work/$CLAUDE_CODE_SESSION_ID.jsonl
more=$(sed s/msg_/more_/ "$kept"); printf '%s\n' "$more" >> "$kept"
`+handsIn)
	w.last = func() desk.LastVisit {
		if w.count(desk.ToolHandin) == 0 {
			return desk.LastVisit{}
		}
		return desk.LastVisit{Did: desk.DidHandIn, Task: "t1"}
	}
	m := w.runs("-agent", "claude", "-pieces", "1", "--", "--effort", "high")
	dir := m.begins()
	m.saysThat(goesOn, "The agent handed t1 in (under a minute, 2,468 tokens).")
	if err := m.ends(); err != nil {
		t.Fatal(err)
	}
	files := tree(t, dir)
	args, again := strings.Split(files["args"], "\n"), strings.Split(files["args-again"], "\n")
	if at := slices.Index(args, "--session-id"); at < 0 {
		t.Errorf("it was started with %q", args)
	} else if args[at] = "--resume"; !slices.Equal(again, args) {
		t.Errorf("it goes on with\n%q\nwant\n%q", again, args)
	}
	const want = "You ended, but you aren't through: the desk doesn't have your work yet. Nobody reads what you answer here, and nobody can say anything to it. " +
		"So decide yourself what is still open, and go on where you stopped. Whatever you left running was stopped.\n\n" +
		"You are through once you have handed your pull request in. If you can't do that, give the task back and say why: whoever gets it next reads that. Then end.\n"
	if files["again.md"] != want || files["told"] != want {
		t.Errorf("it is told\n%s\nand written down is\n%s\nwant\n%s", files["told"], files["again.md"], want)
	}
	if n := w.asked(desk.ToolHandin, desk.HandinIn{Task: "t1", PullRequest: "https://github.com/acme/app/pull/7", Tokens: 2468}); n != 1 || w.count(desk.ToolRelease) != 0 {
		t.Errorf("the desk got %+v", w.calls)
	}
	if got := m.pieces(); len(got) != 2+2 {
		t.Errorf("it logged %+v, want one trial, before all work", got)
	}
}

// It goes on only once. If it isn't through then either, the run says how that ended.
func TestDeskRunGoesOnOnce(t *testing.T) {
	for name, c := range map[string]struct {
		kind, again string // what it does then
		out, errOut string // what it prints with that
		says        string
		err         string
	}{
		"a change": {kind: desk.WorkChange, again: "echo Again?", out: "Again?\n",
			says: "The agent ended before it was through (under a minute). Task t1 is back on the desk."},
		"an attack": {kind: desk.WorkAttack, again: "exit 0",
			says: "The agent ended before it was through (under a minute). ELSEWHERE"},
		"and fails then": {kind: desk.WorkChange, again: "echo Broken. >&2; exit 3", errOut: "Broken.\n",
			says: "The agent failed before it was through: exit status 3 (under a minute). Task t1 is back on the desk.", err: "the agent failed: exit status 3"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newDeskWorld(t)
			w.login("-model", "claude-opus-5-6")
			w.app()
			w.claude(newClaude, onAPlan, "echo >> ../starts\n[ -e ../again.md ] || { echo First; exit; }\n"+c.again)
			w.work = func(int) (string, error) { return c.kind, nil }
			m := w.runs("-agent", "claude", "-pieces", "1")
			dir := m.begins()
			m.saysThat(goesOn)
			files := tree(t, dir)
			_, session, _ := strings.Cut(files["args"], "\n--session-id\n")
			session, _, _ = strings.Cut(session, "\n")
			want := strings.Replace(c.says, "ELSEWHERE", m.elsewhere(15*time.Minute), 1) + " What it said is there, in again.out and again.err, and its session opens with claude --resume " + session + " in repo."
			if c.err != "" {
				want += " It said last: Broken."
			}
			m.saysThat(want)
			if err := m.ends(); (err == nil) != (c.err == "") || err != nil && err.Error() != c.err {
				t.Errorf("it ended with %v", err)
			}
			if files = tree(t, dir); files["starts"] != "\n\n" || files["agent.out"] != "First\n" || files["again.out"]+files["again.err"] != c.out+c.errOut || files["again.err"] != c.errOut {
				t.Errorf("it was started %d times, and said %q at first, and then %q and %q", len(files["starts"]), files["agent.out"], files["again.out"], files["again.err"])
			}
			cant := "If you can't do that, give the task back and say why: whoever gets it next reads that."
			if c.kind == desk.WorkAttack {
				cant = "If you can't do that, end without it, and another agent gets the work."
			}
			if !strings.HasSuffix(files["again.md"], ". "+cant+" Then end.\n") {
				t.Errorf("it is told %s", files["again.md"])
			}
		})
	}
}

// Not every agent goes on that has ended: it must have been able to, and still be so.
func TestDeskRunDoesNotGoOn(t *testing.T) {
	for name, c := range map[string]struct {
		does  string // before it ends
		args  []string
		last  desk.LastVisit
		down  bool
		stops []os.Signal
		cant  string // how the line ends that says why it can't
		says  string
	}{
		"it failed":             {does: "exit 1", says: "The agent failed before it was through: exit status 1 (under a minute, 1,234 tokens). Task t1 is back on the desk. "},
		"it gave the task back": {last: desk.LastVisit{Did: desk.DidGiveBack, Task: "t1"}, says: "The agent gave t1 back (under a minute, 1,234 tokens)."},
		"it lost the task":      {last: desk.LastVisit{Did: desk.DidLapse, Task: "t1"}, says: "The agent ended before it was through (under a minute, 1,234 tokens). Its lease on t1 had ended. "},
		"the desk is away":      {down: true, says: "The agent ended before it was through (under a minute, 1,234 tokens). Task t1 is back on the desk once its lease has lapsed, "},
		"at the limit":          {args: []string{"-tokens", "2468"}, says: "The agent ended before it was through (under a minute, 1,234 tokens; 2,468 of 2,468 by now). Task t1 is back on the desk. "},
		"it was stopped":        {stops: []os.Signal{syscall.SIGTERM}, says: "The agent was stopped, since you stopped this (under a minute, 1,234 tokens). Task t1 is back on the desk. "},
		"it left a link where the run writes": {does: "echo Mine. > ../mine; ln -s mine ../again.md", cant: "again.md: file exists",
			says: "The agent ended before it was through (under a minute, 1,234 tokens). Task t1 is back on the desk. "},
	} {
		t.Run(name, func(t *testing.T) {
			w := newDeskWorld(t)
			w.login("-model", "claude-opus-5-6")
			w.app()
			w.claude(newClaude, onAPlan, "trap 'exit 0' INT\necho >> ../starts\n"+w.tokens()+untilItGoes+c.does)
			w.last = func() desk.LastVisit { return c.last }
			m := w.runs(append([]string{"-agent", "claude"}, c.args...)...)
			dir := m.begins()
			appears(t, dir, "began")
			w.down(c.down)
			for _, s := range c.stops {
				m.signals <- s
			}
			if c.stops == nil {
				goes(t, dir)
			}
			if c.cant != "" {
				if got := m.says(); !strings.HasPrefix(got, "The agent can't go on: ") || !strings.HasSuffix(got, c.cant) {
					t.Errorf("it says\n%s\nwant that it can't go on: … %s", got, c.cant)
				}
			}
			if got := m.says(); !strings.HasPrefix(got, c.says) {
				t.Errorf("it says\n%s\nwant\n%s", got, c.says)
			}
			files := tree(t, dir)
			if got := files["starts"]; got != "\n" {
				t.Errorf("it was started %d times", len(got))
			}
			if got := files["mine"]; got != "" && got != "Mine.\n" {
				t.Errorf("through the agent's link the run wrote %q", got)
			}
		})
	}
}

// Someone who wants the run to stop once the agent is through hears that only once, and it
// still goes on. They can stop it then, too.
func TestDeskRunStopsWhileItGoesOn(t *testing.T) {
	const soon = "This stops once the agent is through. Ctrl-C again stops it at once."
	for name, atOnce := range map[string]bool{"once it is through": false, "at once": true} {
		t.Run(name, func(t *testing.T) {
			w := newDeskWorld(t)
			w.login("-model", "claude-opus-5-6")
			w.app()
			w.claude(newClaude, onAPlan, "trap 'exit 0' INT\n[ -e ../again.md ] || { "+untilItGoes+"exit; }\n: > ../on; while [ ! -e ../ends ]; do "+rests+"; done\n"+handsIn)
			w.last = func() desk.LastVisit {
				if w.count(desk.ToolHandin) == 0 {
					return desk.LastVisit{}
				}
				return desk.LastVisit{Did: desk.DidHandIn, Task: "t1"}
			}
			m := w.runs("-agent", "claude")
			dir := m.begins()
			appears(t, dir, "began")
			m.signals <- os.Interrupt
			m.saysThat(soon)
			goes(t, dir)
			m.saysThat(goesOn)
			appears(t, dir, "on")
			if atOnce {
				m.signals <- os.Interrupt
				if got := m.says(); !strings.HasPrefix(got, "The agent was stopped, since you stopped this (under a minute). Task t1 is back on the desk. ") {
					t.Errorf("it says %q", got)
				}
			} else {
				if err := os.WriteFile(dir+"/ends", nil, 0o600); err != nil {
					t.Fatal(err)
				}
				m.saysThat("The agent handed t1 in (under a minute).")
			}
			m.saysThat("Stopped.")
			if err := m.ends(); err != nil {
				t.Error(err)
			}
		})
	}
}
