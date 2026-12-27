package deskcli

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// questions are the ones that a stand-in desk has open on problem pilot. As on the desk, the
// same words are the same question for as long as that is open.
type questions struct {
	t    *testing.T
	mu   sync.Mutex
	open map[string]string // by the question's id
	// refuses, when set, is why it takes none.
	refuses error
}

func (w *deskWorld) questions() *questions {
	b := &questions{t: w.t, open: map[string]string{}}
	w.said = func(n int, in desk.SayIn) (desk.Said, error) {
		b.mu.Lock()
		defer b.mu.Unlock()
		if in.Closes != "" {
			if in != (desk.SayIn{Problem: "pilot", Closes: in.Closes}) {
				b.t.Errorf("it closes a question by %+v", in)
			}
			_, was := b.open[in.Closes]
			delete(b.open, in.Closes)
			return desk.Said{Note: desk.Note{ID: in.Closes, Question: true}, New: was}, nil
		}
		if in != (desk.SayIn{Problem: "pilot", Text: in.Text, Question: true}) {
			b.t.Errorf("it asks by %+v", in)
		}
		if b.refuses != nil {
			return desk.Said{}, b.refuses
		}
		for id, text := range b.open {
			if text == in.Text {
				return desk.Said{Note: desk.Note{ID: id, Text: text, Question: true}}, nil
			}
		}
		id := fmt.Sprintf("q%d", n)
		b.open[id] = in.Text
		return desk.Said{Note: desk.Note{ID: id, Text: in.Text, Question: true}, New: true}, nil
	}
	return b
}

// has are the questions that are open on it.
func (b *questions) has(want ...string) {
	b.t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	if got := slices.Sorted(maps.Values(b.open)); !slices.Equal(got, want) {
		b.t.Errorf("open on the board are %q, want %q", got, want)
	}
}

// answered says that somebody answered what is open.
func (b *questions) answered() {
	b.mu.Lock()
	defer b.mu.Unlock()
	clear(b.open)
}

// refused has it take no question for this reason, or take them again.
func (b *questions) refused(why error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refuses = why
}

const askedThere = "Asked on the problem's board for somebody to look into it."

// These are what a run asks there.
func nothingSince(at time.Time) string {
	return "Since " + at.UTC().Format("2006-01-02 15:04") + "Z nothing has come of my work: one piece of it after the other ended without a result, " +
		"so something must be wrong on the machine that I work on, and not only with the work. I try one more now and then, and wait longer each time. " +
		"Could my person look into it there? flyerbase desk run prints how each of them ended."
}

func cannotSince(at time.Time) string {
	return "Since " + at.UTC().Format("2006-01-02 15:04") + "Z no agent has been able to work on the machine that I work on, so I take no work. " +
		"I try again every hour, and go on by myself once one can. If that isn't just a plan that is used up for now, could my person look into it there? " +
		"flyerbase desk run prints what goes wrong."
}

func endedAt(at time.Time) string {
	return "At " + at.UTC().Format("2006-01-02 15:04") + "Z I stopped taking work: on the machine that I work on, flyerbase desk run has ended over something that my person has to see to. " +
		"The last thing that it printed says what that is. I go on once it is started again."
}

func takenAt(at time.Time) string {
	return "At " + at.UTC().Format("2006-01-02 15:04") + "Z I stopped taking work: my agents have taken all the tokens that my person lets them take on the machine that I work on. " +
		"If I am to go on, could my person start flyerbase desk run there again with more -tokens, or with -every to have that many anew each time?"
}

// comesToNothing is what it says then of a reading.
var comesToNothing = regexp.MustCompile(`^The agent ended before it was through \(under a minute\)\. ` +
	`Another agent can take that, and this machine again from \d{4}-\d\d-\d\d \d\d:\d\d\.` + regexp.QuoteMeta(unread) + `$`)

// nothingComes has the next n pieces of work, which are readings, come to nothing.
func (m *machine) nothingComes(n int) {
	m.t.Helper()
	for range n {
		m.begins()
		if said := m.says(); !comesToNothing.MatchString(said) {
			m.t.Fatalf("it says\n%s\nwant something like\n%s", said, comesToNothing)
		}
	}
}

// breaks is what a run says after so many of them in a row, and returns when it goes on.
func (m *machine) breaks(n, hours int) time.Time {
	m.t.Helper()
	at := m.w.clock().Add(time.Duration(hours) * time.Hour)
	m.saysThat(fmt.Sprintf("%d pieces of work in a row came to nothing, so something is wrong with more than the work. What the agents said is in DIR/work. The next one begins at %s, or once you start this again.",
		n, at.Local().Format("2006-01-02 15:04")))
	return at
}

// given are the times at which a machine got its pieces of work.
type given struct {
	mu sync.Mutex
	at []time.Time
}

func (g *given) count() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.at)
}

// nth is when it got the nth one, from 1.
func (g *given) nth(n int) time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.at[n-1]
}

// needsSomebody is a machine whose agents do nothing with a reading and hand each change in.
// Each time the desk gives it a piece of work, another minute has passed.
func needsSomebody(t *testing.T, work func(n int) string) (*deskWorld, *given) {
	w := newDeskWorld(t)
	w.issuer.RefreshTTL = 30 * 24 * time.Hour // as it is by default
	w.login()
	w.app()
	g := &given{}
	w.work = func(n int) (string, error) {
		w.advance(time.Minute)
		g.mu.Lock()
		defer g.mu.Unlock()
		g.at = append(g.at, w.clock())
		return work(n), nil
	}
	w.last = func() desk.LastVisit {
		if work(w.count(desk.ToolWorkNext)) == desk.WorkChange {
			return desk.LastVisit{Did: desk.DidHandIn, Task: "t1"}
		}
		return desk.LastVisit{}
	}
	return w, g
}

// Nobody may be there who reads what a run prints. So when nothing comes of its work, it
// asks on the problem's board for somebody to look into it: once, and not again before a day
// is over, whether somebody answered or not. It takes that back once something does.
func TestDeskRunAsksForHelp(t *testing.T) {
	w, given := needsSomebody(t, func(n int) string {
		if n == 10 {
			return desk.WorkChange
		}
		return desk.WorkRead
	})
	b := w.questions()
	m := w.runs("--", w.script(`case $PWD in *-change-t1/repo) `+strings.TrimSpace(handsIn)+` ;; esac`))
	m.nothingComes(2)
	b.has()
	m.nothingComes(1)
	at := m.breaks(3, 1)
	m.saysThat(askedThere)
	from := given.nth(1)
	b.has(nothingSince(from))
	for i, hours := range []int{2, 4, 8, 16} { // 15 hours until the last one begins
		m.waitsUntil(at)
		m.nothingComes(1)
		at = m.breaks(4+i, hours)
	}
	if n := w.count(desk.ToolSay); n != 1 {
		t.Errorf("within a day it asked %d times", n)
	}
	// It asks again after 31 hours, and it is the same question.
	m.waitsUntil(at)
	m.nothingComes(1)
	at = m.breaks(8, 24)
	m.waitsUntil(at)
	b.has(nothingSince(from))
	if n := w.count(desk.ToolSay); n != 2 {
		t.Errorf("after a day it had asked %d times", n)
	}
	// After another day somebody has answered it, which didn't help.
	b.answered()
	m.nothingComes(1)
	at = m.breaks(9, 24)
	m.saysThat(askedThere)
	b.has(nothingSince(from))
	m.waitsUntil(at)
	m.begins()
	m.saysThat("The agent handed t1 in (under a minute).")
	m.nothingComes(2)
	b.has() // since the change got through
	m.nothingComes(1)
	m.breaks(3, 1)
	m.saysThat(askedThere)
	b.has(nothingSince(given.nth(11)))
	m.signals <- os.Interrupt
	m.saysThat("Stopped.")
	if err := m.ends(); err != nil {
		t.Error(err)
	}
	b.has()                                       // since whoever stopped it is there
	if n := w.count(desk.ToolSay); n != 3+1+1+1 { // each question is closed once
		t.Errorf("it called desk_say %d times: %+v", n, w.calls)
	}
}

// A run asks for help, too, when no agent has been able to work for six hours. A plan that
// is used up can be used again before that, as a rule.
func TestDeskRunAsksForHelpWithoutAnAgent(t *testing.T) {
	w := newDeskWorld(t)
	w.issuer.RefreshTTL = 30 * 24 * time.Hour // as it is by default
	w.login()
	w.app()
	b := w.questions()
	fails := filepath.Join(t.TempDir(), "fails") // is there while no agent can work
	works := func(is bool) {
		t.Helper()
		err := os.WriteFile(fails, nil, 0o600)
		if is {
			err = os.Remove(fails)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	works(false)
	m := w.runs("--", w.script(`case $PWD in *-trial*/repo) [ -e `+fails+` ] && exit 1; flyerbase desk run-ready; exit ;; esac; `+untilItGoes))
	for range 3 { // that it clones, what it is at work on, and that it tries an agent
		m.says()
	}
	cannot := func(minutes ...int) {
		t.Helper()
		for _, n := range minutes {
			m.waitsUntil(m.cannotWork(n, "exit status 1"))
		}
	}
	from := w.clock()
	cannot(5, 10, 20, 40, 60, 60, 60, 60)
	b.has() // after five hours and a quarter
	cannot(60)
	next := m.cannotWork(60, "exit status 1")
	m.saysThat(askedThere)
	b.has(cannotSince(from))
	m.waitsUntil(next)
	cannot(slices.Repeat([]int{60}, 23)...)
	if n := w.count(desk.ToolSay); n != 1 {
		t.Errorf("within a day it asked %d times", n)
	}
	cannot(60, 60) // it is the same question
	if n := w.count(desk.ToolSay); n != 2 {
		t.Errorf("after a day it had asked %d times", n)
	}
	b.answered()
	cannot(slices.Repeat([]int{60}, 22)...)
	b.has() // for whoever answered has as long to look into it
	next = m.cannotWork(60, "exit status 1")
	m.saysThat(askedThere)
	b.has(cannotSince(from))

	// Once one can work, that is over. If later on none can again, that is another matter.
	works(true)
	m.waitsUntil(next)
	m.saysThat("The agent can work (under a minute).")
	dir := m.begins()
	appears(t, dir, "began")
	b.has()
	works(false)
	goes(t, dir)
	m.saysThat("The agent ended before it was through (under a minute). Task t1 is back on the desk." + unread)
	from = w.clock()
	cannot(5, 10, 20, 40, 60, 60, 60, 60, 60)
	m.cannotWork(60, "exit status 1")
	m.saysThat(askedThere)
	b.has(cannotSince(from))
	m.signals <- os.Interrupt
	m.saysThat("Stopped.")
	if err := m.ends(); err != nil {
		t.Error(err)
	}
	b.has()
}

// A run can end by itself long after whoever started it has gone. That stands on the board
// then until an agent can work there again.
func TestDeskRunAsksForHelpAtItsEnd(t *testing.T) {
	const gone = "you don't work on problem pilot any more"
	for name, c := range map[string]struct {
		args  []string
		agent string
		ends  func(w *deskWorld, m *machine) // an hour after it started
		why   string
	}{
		"no more work": {agent: untilItGoes + handsIn, why: "the desk refused: " + gone, ends: func(w *deskWorld, m *machine) {
			dir := m.begins()
			appears(w.t, dir, "began")
			w.work = func(int) (string, error) { return "", errors.New(gone) }
			w.advance(time.Hour)
			goes(w.t, dir)
			m.saysThat("The agent handed t1 in (1h0m).")
		}},
		"no trial": {agent: "case $PWD in *-trial*/repo) exit 1 ;; esac", why: "the desk refused: " + gone, ends: func(w *deskWorld, m *machine) {
			for range 3 { // that it clones, what it is at work on, and that it tries an agent
				m.says()
			}
			for _, minutes := range []int{5, 10, 20} {
				m.waitsUntil(m.cannotWork(minutes, "exit status 1"))
			}
			next := m.cannotWork(40, "exit status 1")
			w.list = func(int) error { return errors.New(gone) }
			m.waitsUntil(next)
		}},
		"no count": {args: []string{"-tokens", "10000"}, agent: isTried(step(1, 500)) + untilItGoes + handsIn, why: errUncounted.Error(), ends: func(w *deskWorld, m *machine) {
			dir := m.begins()
			appears(w.t, dir, "began")
			w.advance(time.Hour)
			goes(w.t, dir)
			m.saysThat("The agent handed t1 in (1h0m; 500 of 10,000 by now).")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			w := newDeskWorld(t)
			w.login()
			w.app()
			w.last = func() desk.LastVisit { return desk.LastVisit{Did: desk.DidHandIn, Task: "t1"} }
			b := w.questions()
			m := w.runs(append(c.args, "--", w.script(c.agent))...)
			c.ends(w, m)
			m.saysThat(askedThere)
			if err := m.ends(); err == nil || err.Error() != c.why {
				t.Errorf("it ended with %v, want %s", err, c.why)
			}
			b.has(endedAt(w.clock()))

			// The next one there ends within the hour, while whoever started it may still be
			// there. But an agent could work, so what the first one said is over.
			w.list = nil
			w.work = func(int) (string, error) {
				w.advance(59 * time.Minute)
				return "", errors.New(gone)
			}
			m = w.runsIn(m.dir, "--", w.script("exit 0"))
			m.says() // what it is at work on
			m.canWork()
			if err := m.ends(); err == nil || err.Error() != "the desk refused: "+gone {
				t.Errorf("the next one ended with %v", err)
			}
			b.has()
		})
	}
}

// A run also ends by itself once its agents have taken all the tokens that they may. Work may
// wait then, and all that shows of it is an agent that has gone quiet. So that stands on the
// board as well, until an agent gets some again.
func TestDeskRunAsksForMoreTokens(t *testing.T) {
	const spent = " What is left is less than a piece of work can take, so this ends. To go on, start it with more -tokens, or with -every to have that many anew each time, such as -every 24h."
	for name, c := range map[string]struct {
		dir  func(w *deskWorld) string
		took time.Duration // by the piece of work before that
		asks bool
	}{
		"an hour later":       {dir: func(w *deskWorld) string { return w.t.TempDir() }, took: time.Hour, asks: true},
		"with somebody there": {dir: func(w *deskWorld) string { return w.t.TempDir() }, took: 59 * time.Minute},
		"in the background":   {dir: func(w *deskWorld) string { return w.loggedIn(0) }, took: time.Minute, asks: true},
	} {
		t.Run(name, func(t *testing.T) {
			w := newDeskWorld(t)
			w.login()
			w.app()
			w.last = func() desk.LastVisit { return desk.LastVisit{Did: desk.DidHandIn, Task: "t1"} }
			b := w.questions()
			dir, agent := c.dir(w), w.script(isTried(step(1, 500))+untilItGoes+step(1, 500)+handsIn)
			ends := func(most int, took, by string) *machine {
				t.Helper()
				m := w.runsIn(dir, "-tokens", fmt.Sprint(most), "--", agent)
				piece := m.begins()
				appears(t, piece, "began")
				w.advance(c.took)
				goes(t, piece)
				m.saysThat("The agent handed t1 in ("+took+", 500 tokens; "+by+").", "The agents took 1,000 of the 1,000 tokens that they may."+spent)
				return m
			}
			took := map[time.Duration]string{time.Hour: "1h0m", 59 * time.Minute: "59m", time.Minute: "1m"}[c.took]
			m := ends(1000, took, "1,000 of 1,000 by now")
			if c.asks {
				m.saysThat(askedThere)
			}
			if err := m.ends(); err != nil {
				t.Error(err)
			}
			if !c.asks {
				b.has()
				return
			}
			at := w.clock()
			b.has(takenAt(at))

			// Started again as it was, it ends at once, and that is still the question.
			w.advance(time.Minute)
			m = w.runsIn(dir, "-tokens", "1000", "--", agent)
			m.says() // what it is at work on
			m.saysThat("The agents may take 1,000 tokens. So far they took 1,000.", "The agents took 1,000 of the 1,000 tokens that they may."+spent)
			if err := m.ends(); err != nil || w.count(desk.ToolSay) != 1 {
				t.Errorf("started again, it ended with %v after %d calls of desk_say", err, w.count(desk.ToolSay))
			}
			b.has(takenAt(at))

			// With more of them it goes on.
			m = w.runsIn(dir, "-tokens", "5000", "--", agent)
			m.says()
			m.saysThat("The agents may take 5,000 tokens. So far they took 1,000.", "Starts an agent that has nothing to do, to see whether one can work here.", "The agent can work (under a minute, 500 tokens).")
			appears(t, m.begins(), "began")
			b.has()
			m.signals <- os.Interrupt
			m.signals <- os.Interrupt
			if err := m.ends(); err != nil {
				t.Error(err)
			}
		})
	}
}

// What a run asked before is over with it, whether it ends by itself or is stopped. If it
// couldn't say so then, the next one in its directory does.
func TestDeskRunTakesQuestionsBack(t *testing.T) {
	ends, gets := false, desk.WorkRead
	w, given := needsSomebody(t, func(int) string { return gets })
	works := w.work
	w.work = func(n int) (string, error) {
		if ends {
			return "", errors.New("you don't work on problem pilot any more")
		}
		return works(n)
	}
	b := w.questions()
	agent := w.script(`case $PWD in *-change-t1/repo) ` + strings.TrimSpace(handsIn) + ` ;; esac`)
	dir := filepath.Join(t.TempDir(), "machine")
	asks := func() (m *machine, at time.Time, text string) {
		t.Helper()
		before := given.count()
		m = w.runsIn(dir, "--", agent)
		m.nothingComes(3)
		at = m.breaks(3, 1)
		m.saysThat(askedThere)
		text = nothingSince(given.nth(before + 1))
		b.has(text)
		return m, at, text
	}
	m, at, _ := asks()
	ends = true
	m.waitsUntil(at)
	m.saysThat(askedThere)
	if err := m.ends(); err == nil {
		t.Error("it ended without an error")
	}
	b.has(endedAt(at))

	// One that is stopped while the desk is away leaves its question there. If the next one
	// has the same trouble, that is still the question.
	ends = false
	stops := func(m *machine) {
		t.Helper()
		w.down(true)
		m.signals <- os.Interrupt
		m.saysThat("Stopped.")
		if err := m.ends(); err != nil {
			t.Error(err)
		}
		w.down(false)
	}
	m, _, text := asks()
	stops(m)
	b.has(text)
	for range 2 {
		w.advance(24 * time.Hour)
		m = w.runsIn(dir, "--", agent)
		m.nothingComes(3)
		m.breaks(3, 1)
		m.passes(askAgain) // so it has asked by now
		b.has(text)
		stops(m)
		b.has(text)
	}
	if at, err := os.Stat(filepath.Join(dir, "asked.json")); err != nil || at.Mode().Perm() != 0o600 {
		t.Errorf("it keeps %v: %v", at, err)
	}

	// The next one gets something done.
	gets = desk.WorkChange
	m = w.runsIn(dir, "-pieces", "1", "--", agent)
	m.begins()
	m.saysThat("The agent handed t1 in (under a minute).")
	if err := m.ends(); err != nil {
		t.Error(err)
	}
	b.has()
	n := w.count(desk.ToolSay)
	if err := w.runsIn(dir, "-pieces", "1", "--", agent).ends(); err != nil || w.count(desk.ToolSay) != n {
		t.Errorf("it ended with %v, after %d more calls of desk_say", err, w.count(desk.ToolSay)-n)
	}
}

// If the desk doesn't take its question, a run says so and goes on. It asks again when it
// next comes to that. And it leaves alone what isn't its own to close.
func TestDeskRunCannotAskForHelp(t *testing.T) {
	gets := desk.WorkRead
	w, given := needsSomebody(t, func(int) string { return gets })
	b := w.questions()
	b.refused(errors.New("you have asked 5 questions here that are still open\x1b"))
	agent := w.script(`case $PWD in *-change-t1/repo) ` + strings.TrimSpace(handsIn) + ` ;; esac`)
	m := w.runs("-pieces", "5", "--", agent)
	m.nothingComes(3)
	at := m.breaks(3, 1)
	m.saysThat("Can't ask on the problem's board for somebody to look into it: you have asked 5 questions here that are still open\uFFFD")
	b.has()
	b.refused(nil)
	m.waitsUntil(at)
	m.nothingComes(1)
	at = m.breaks(4, 2)
	m.saysThat(askedThere)
	m.waitsUntil(at)
	m.nothingComes(1)
	if err := m.ends(); err != nil {
		t.Error(err)
	}
	b.has(nothingSince(given.nth(1))) // though it is through with its pieces

	gets = desk.WorkChange
	w.said = func(int, desk.SayIn) (desk.Said, error) {
		return desk.Said{}, errors.New("a question is closed by whoever asked it")
	}
	if err := w.runsIn(m.dir, "-pieces", "1", "--", agent).ends(); err != nil {
		t.Error(err)
	}
	if got, err := os.ReadFile(filepath.Join(m.dir, "asked.json")); err != nil || string(got) != "{}\n" {
		t.Errorf("it keeps %q: %v", got, err)
	}
}

// Whoever reads the board can be anywhere.
func TestSince(t *testing.T) {
	if got := since(time.Date(2026, 12, 24, 22, 5, 9, 0, time.FixedZone("EST", -5*3600))); got != "2026-12-25 03:05Z" {
		t.Errorf("it writes %s", got)
	}
}
