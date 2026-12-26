package deskcli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// With nobody at the keyboard, a run has to get along with a plan that is used up for now,
// a machine without a network, or an agent that nobody is signed in to any more or that may
// run no command. None of that is a task's fault, so none of them pays for it, and the run
// goes on by itself once it can: it finds that out by starting an agent with nothing at
// stake, and does that before all work, too.

const (
	// trialKind is what the directory is called in which an agent is only tried.
	trialKind = "trial"
	// trialTime is how long the first trial may take, and one after a piece of work that came
	// to nothing. That one's task is kept for so long, since what the trial finds says whether
	// it had an attempt. Any other trial may take as long as a piece of work: Claude Code waits
	// for a plan itself that can be used again soon.
	trialTime = 2 * time.Minute
	// firstAnswer is how long Claude Code may be at work before it has the first answer from
	// its model. It asks again and again if that is away or nobody is signed in to it any
	// more, for hours, and nobody else could have its task all that time.
	firstAnswer = 15 * time.Minute
	// firstRest is how long an agent that can't work is left alone before it is tried
	// again. That gets twice as long each time, up to lastRest.
	firstRest, lastRest = 5 * time.Minute, time.Hour
	// shortBreak is for how long a machine takes no work on which too many pieces of it in
	// a row came to nothing. That gets twice as long with each further one, up to
	// longBreak.
	shortBreak, longBreak = time.Hour, 24 * time.Hour
	// leftFor is how long a machine leaves a piece of work to others that its agent didn't
	// get through with, if there is no lease on it. That gets four times as long with each
	// further agent, up to longBreak.
	leftFor = 15 * time.Minute
)

// These are commands of flyerbase desk that a run needs, and no person: one is the guard of
// a run, and one what an agent runs at a trial.
const (
	guardCommand = "run-guard"
	readyCommand = "run-ready"
)

// guard is a second process beside a run, which is there for the run's end. A run that is
// killed can't stop its agent, and that would go on alone while the next run gets the same
// work again. So then the guard stops it.
type guard struct {
	cmd *exec.Cmd
	to  io.WriteCloser // which ends with the run, however that does
}

// minds tells the guard which agent is at work, or that none is any more if id is 0.
func (g guard) minds(id int) {
	if g.to != nil {
		_, _ = fmt.Fprintln(g.to, id)
	}
}

// ends has the guard end, too.
func (g guard) ends() {
	if g.to != nil {
		_ = g.to.Close()
		_ = g.cmd.Wait()
	}
}

// trialBrief is all that an agent is told that is only tried.
const trialBrief = "You are started to see whether an agent can work on this machine, and there is nothing else for you to do.\n\n" +
	"Run this command. It asks the desk for shared problems whether that answers, and changes nothing. It needs no network, so it works inside a sandbox as well:\n\n" +
	"    flyerbase desk " + readyCommand + "\n\n" +
	"Then answer with the last line that it printed, and end.\n"

// readyFile is what that command leaves in the directory of a trial.
const readyFile = "ready"

// isReady is what an agent runs at a trial. An agent that gets this far can run a command,
// and reaches the desk from where it is.
func (d *deskCLI) isReady() error {
	dir := d.getenv(pieceEnv)
	if dir == "" {
		return errors.New("this is for agents that flyerbase desk run started")
	}
	path, _, err := d.configPath("")
	if err != nil {
		return err
	}
	// It has nothing to do with what somebody said to the agent. That comes once, so it
	// waits for one that has work.
	d.unattended = true
	if _, err := d.problemsOn(context.Background(), path); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, readyFile), nil, 0o600); err != nil {
		return err
	}
	_, err = fmt.Fprintln(d.stdout, "ready")
	return err
}

// noAnswer is why an agent is stopped whose model says nothing at all.
var noAnswer = "its model hadn't answered for " + held(firstAnswer)

// unheard waits until an agent should have had an answer from its model, and says whether
// it had none, if that can be told. It says no once ctx ends.
func (r *runner) unheard(ctx context.Context, l logged) bool {
	if r.d.sleep(ctx, firstAnswer) != nil {
		return false
	}
	n, told := r.counted(l)
	return told && n == 0
}

// isTrial says whether in the directory of this name an agent was only tried.
func isTrial(name string) bool {
	m := pieceName.FindStringSubmatch(name)
	return m != nil && m[1] == trialKind
}

// errNotReady is why no agent can work here if one ends well and hasn't done what it was
// told to do at a trial. As a rule it may run no command.
var errNotReady = errors.New("it ended without having run the one command that it was told to")

// trial does all that begins a piece of work, but gives the agent nothing to do but to run
// one command. It returns the tokens that this took, and why no agent can work here, which
// it may take up to limit to find out, or that it was stopped before.
func (r *runner) trial(limit time.Duration) (tokens int64, cant error) {
	if r.soon.Err() != nil {
		return 0, errors.New(stopped)
	}
	u := unit{kind: trialKind}
	dir, err := r.newPiece(u)
	if err != nil {
		return 0, err
	}
	if _, err := r.checkout(filepath.Join(dir, repoDir), ""); err != nil {
		return 0, err
	}
	if err := os.WriteFile(filepath.Join(dir, briefFile), []byte(trialBrief), 0o600); err != nil {
		return 0, err
	}
	l := logged{Piece: filepath.Base(dir), Session: newSession(r.agent), Began: r.d.now().UTC()}
	if err := r.log(l); err != nil {
		return 0, err
	}
	a, err := r.start(u, dir, l.Session)
	if err != nil {
		return 0, err
	}
	defer a.relay.close()
	ctx, cancel := context.WithCancel(r.soon)
	late := make(chan struct{})
	var waits sync.WaitGroup
	waits.Go(func() {
		if r.d.sleep(ctx, limit) == nil {
			close(late)
		}
	})
	why := ""
	select {
	case <-a.ended:
	case <-late:
		why = "it had no answer for " + held(limit)
	case <-r.soon.Done():
		why = stopped
	}
	if why != "" {
		a.stop(r.d.sleep)
	}
	cancel()
	waits.Wait()
	l.Did, l.Tokens = "was only tried", r.spent(l)
	if err := r.log(l); err != nil {
		return l.Tokens, err
	}
	_, err = os.Stat(filepath.Join(dir, readyFile))
	switch {
	case why != "":
		return l.Tokens, errors.New(why)
	case a.err != nil:
		cant = a.err
	case err != nil:
		cant = errNotReady
	default:
		return l.Tokens, nil
	}
	if more := r.agent.refused(dir) + r.agent.said(dir); more != "" {
		return l.Tokens, fmt.Errorf("%w.%s", cant, more)
	}
	return l.Tokens, cant
}

// errUntried is why nobody knows yet whether an agent can work here.
var errUntried = errors.New("none was tried")

// able waits until another piece of work can begin: its agent may take tokens, and an agent
// can work here. cant is why the last one couldn't, if that is so: then one is tried again
// and again. It says no if this is to end before, with an error if that is over something
// that a person has to change.
func (r *runner) able(cant error) (bool, error) {
	var from time.Time // since when none can
	for rest := firstRest; r.soon.Err() == nil && r.waitsForRoom(); {
		if cant == nil {
			return true, nil
		}
		limit := pieceTime
		if errors.Is(cant, errUntried) {
			r.says("Starts an agent that has nothing to do, to see whether one can work here.")
			limit = trialTime // since somebody may wait for the answer
		} else {
			now := r.d.now()
			if from.IsZero() {
				from = now
			}
			at := now.Add(rest)
			r.says("The agent can't work now. It gets no work before a trial works at which it has nothing to do, and the next one is at %s. What is wrong: %s", clockTime(at), printable(cant.Error(), false))
			r.hasTried()
			if now.Sub(from) >= cannotFor {
				r.needs(cannotWork, "Since "+since(from)+" no agent has been able to work on the machine that I work on, so I take no work. I try again every hour, and go on by myself once one can. If that isn't just a plan that is used up for now, could my person look into it there? flyerbase desk run prints what goes wrong.")
			}
			r.until(at)
			rest = min(2*rest, lastRest)
		}
		// An agent finds out, too, that the desk doesn't answer, but it takes tokens for that.
		if err := r.answers(); err != nil {
			return false, err
		}
		began := r.d.now()
		var tokens int64
		if tokens, cant = r.trial(limit); cant == nil {
			r.says("The agent can work (%s).", took(r.d.now().Sub(began), tokens))
			if r.budget.most > 0 && tokens == 0 {
				return false, errUncounted
			}
			r.hasTried()
			r.over(cannotWork, hasEnded)
		}
	}
	return false, nil
}

// hasTried notes for whoever started this that they know now whether an agent can work here.
func (r *runner) hasTried() {
	if !r.state.Tried {
		_ = r.notes(func(s *runState) { s.Tried = true })
	}
}

// answers waits until the desk does, or until this is to stop. The desk can also refuse the
// agent, and then that is the error.
func (r *runner) answers() error {
	for {
		_, err := r.d.problemsOn(r.soon, r.config)
		if r.soon.Err() != nil || !unanswered(err) {
			return err
		}
		if r.asksAgain(err) != nil {
			return nil
		}
	}
}

// asksAgain waits for a while after the desk didn't answer.
func (r *runner) asksAgain(why error) error {
	r.says("The desk doesn't answer, so it gets asked again in %s: %s", held(blindly), printable(why.Error(), false))
	return r.d.sleep(r.soon, blindly)
}

// rests has the machine take a break after so many pieces of work in a row that came to
// nothing, the first of which began at from. They can cost a lot, so without anybody who
// looks into it this tries only one more after each break.
func (r *runner) rests(nothing int, from time.Time) {
	rest := longBreak
	if n := nothing - maxUnfinished; n < 5 { // the next one is longer than that
		rest = shortBreak << n
	}
	at := r.d.now().Add(rest)
	r.says("%d pieces of work in a row came to nothing, so something is wrong with more than the work. What the agents said is in %s. The next one begins at %s, or once you start this again.", nothing, r.pieces(), clockTime(at))
	r.needs(forNothing, "Since "+since(from)+" nothing has come of my work: one piece of it after the other ended without a result, so something must be wrong on the machine that I work on, and not only with the work. I try one more now and then, and wait longer each time. Could my person look into it there? flyerbase desk run prints how each of them ended.")
	r.until(at)
}

// until waits for a time of day, and says no if this is to stop before. It looks at the
// clock now and then: while a machine sleeps, a wait on it may stand still.
func (r *runner) until(at time.Time) bool {
	for {
		rest := at.Sub(r.d.now().Round(0)) // by the clock on the wall
		if rest <= 0 {
			return true
		}
		if r.d.sleep(r.soon, min(rest, askAgain)) != nil {
			return false
		}
	}
}

// clockTime is a time as a run writes it.
func clockTime(t time.Time) string { return t.Local().Format("2006-01-02 15:04") }

// refused says what Claude Code didn't let an agent do, which can be why it didn't get
// through with its work.
func (a agentCommand) refused(dir string) string {
	if a.model == "" {
		return ""
	}
	type step struct {
		Tool  string          `json:"tool_name"`
		Input json.RawMessage `json:"tool_input"`
	}
	var denied []step
	for _, name := range []string{agentOut, againOut} {
		var out struct {
			Denied []step `json:"permission_denials"`
		}
		if b, err := os.ReadFile(filepath.Join(dir, name)); err == nil && json.Unmarshal(b, &out) == nil {
			denied = append(denied, out.Denied...)
		}
	}
	n := len(denied)
	if n == 0 {
		return ""
	}
	last := denied[n-1]
	var in struct {
		Command string `json:"command"`
	}
	_ = json.Unmarshal(last.Input, &in) // most tools take no command
	return fmt.Sprintf(" Claude Code didn't let it take %d %s, the last one %s.", n, plural(n, "step", "steps"), inShort(strings.Join(nonEmpty(last.Tool, in.Command), " ")))
}

// inShort is what an agent said or did as a run repeats it, on one line.
func inShort(s string) string {
	if r := []rune(s); len(r) > maxSaid {
		s = string(r[:maxSaid]) + "…"
	}
	return printable(s, false)
}
