package deskcli

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ns-consult/flyerbase/internal/claudecode"
	"github.com/ns-consult/flyerbase/internal/desk"
)

// One command keeps a machine at work on a problem with nobody at the keyboard (#743).
// It waits for work itself, which takes no tokens, and starts a fresh agent for each
// piece, which is told about that piece and nothing else. So no agent drags along what
// the ones before it did, and the work doesn't end when a session does. On the desk these
// agents are the one that is signed in on this machine, and may do what that may.

const (
	// waitsFor is until when the board says that the machine waits for work, each time
	// that it begins to.
	waitsFor = 24 * time.Hour
	// lastWords is how long an agent may go on after its lease has ended. As a rule it
	// has just handed its change in, and sums up what it did.
	lastWords = 2 * time.Minute
	// pieceTime is how long an agent may be at work that has no lease, which the desk
	// would end.
	pieceTime = desk.DefaultMaxHold
	// maxUnfinished is how many pieces of work in a row may come to nothing. After that
	// something else is wrong than the work.
	maxUnfinished = 3
	// keptPieces is how many of the directories stay that agents worked in.
	keptPieces = 10
)

// runner keeps this machine at work on one problem.
type runner struct {
	d *deskCLI
	// config is where the agent's sign-in is kept, which is the usual place if usual.
	config  string
	usual   bool
	sign    *deskConfig
	problem desk.ProblemInfo
	// dir is the directory that it works in, repo the address of the problem's
	// repository, and branch the main one there. path is where an agent finds flyerbase,
	// and self that one.
	dir, repo, branch, path, self string
	// locks are held so that no other run works in the directory or with the sign-in.
	locks  []*os.File
	only   []string
	agent  agentCommand
	budget budget
	guard  guard
	// awake ends what keeps the machine from going to sleep, if anything does.
	awake func()
	// soon ends when it is to stop once its agent is through, and now when it is to stop
	// at once.
	soon, now context.Context
	// there is when its person was there last, as far as is known: when they started it.
	// inBackground is whether that was with -background.
	there        time.Time
	inBackground bool
	// state is what it says about itself to the other commands.
	state runState
	// skipped is work without a lease that an agent here didn't get through with.
	skipped []skippedWork
	// said is what somebody said to the agent, which none that began here was told yet.
	said []desk.Message
}

// skippedWork is what the desk is to pass over until then, since so many agents here
// didn't get through with it, one after the other.
type skippedWork struct {
	id     string
	agents int
	until  time.Time
}

// keepWorking waits for work on a problem and starts an agent for each piece of it, one
// after the other, until its person stops it.
func (d *deskCLI) keepWorking(args []string) error {
	set, cfgFlag := d.flags("run")
	problem := set.String("problem", "", "the problem")
	dir := set.String("dir", "", "the directory to work in: a new or an empty one, or that of an earlier run on the same problem")
	preset := set.String("agent", "", "the agent to start: claude, for Claude Code, or antigravity, for Google's Antigravity CLI. Without it, that is the command after --")
	billed := set.Bool("billed", false, "let the agents use an API key or a cloud's account, to which every token is billed (default: only your plan)")
	repo := set.String("repo", "", "where to clone the problem's repository from, if not from the address that the problem names")
	pieces := set.Int("pieces", 0, "stop after this many pieces of work (default: go on until you stop it)")
	background := set.Bool("background", false, "on a Mac, go on without this terminal, and begin again whenever you log in")
	stop := set.Bool("stop", false, "stop the run in -dir as a Ctrl-C does where it runs, and have it not begin again when you log in")
	r := &runner{d: d}
	set.Int64Var(&r.budget.most, "tokens", 0, "the most tokens that the agents may take, for all work in -dir, such as 2000000 (default: as many as the problem allows)")
	set.DurationVar(&r.budget.every, "every", 0, "let the agents take -tokens anew each time this has passed, such as 24h")
	set.Func("only", "take only these kinds of work, of judge, attack, split, read, change, tests and idea, such as -only attack,read", func(s string) error {
		r.only = strings.Split(s, ",")
		return nil
	})
	if err := set.Parse(args); err != nil {
		return err
	}
	if n := set.NArg(); n == len(args) && n > 0 || n > 0 && args[len(args)-n-1] != "--" {
		return fmt.Errorf("unexpected argument %q: what to start goes after --", set.Arg(0))
	}
	switch {
	case *stop && (*dir == "" || set.NFlag() > 2 || set.NArg() > 0):
		return errors.New("-stop goes with -dir, and nothing else")
	case *stop && d.getenv(pieceEnv) != "":
		return errors.New("flyerbase desk run started you, and only your person stops it")
	case *stop:
		return d.stopRun(*dir)
	case *problem == "":
		return errors.New("-problem is required")
	case *dir == "":
		return errors.New("-dir is required")
	case *billed && *preset == "":
		return errors.New("-billed goes with -agent: what the tokens of any other agent cost is up to its own command")
	case *background && *pieces > 0:
		return errors.New("-pieces ends this after some work, and with -background it goes on: want one of them")
	case *pieces < 0:
		return fmt.Errorf("-pieces %d: want at least 1", *pieces)
	case r.budget.most < 0:
		return fmt.Errorf("-tokens %d: want at least 1", r.budget.most)
	case r.budget.every != 0 && r.budget.most == 0:
		return errors.New("-every says how often the agents may take -tokens anew: say how many")
	case r.budget.every != 0 && r.budget.every < time.Hour:
		return fmt.Errorf("-every %s: want at least 1h", r.budget.every)
	case r.budget.most > 0 && !d.counts():
		return errors.New("-tokens needs the count of what the agents take, which FLYERBASE_DESK_COUNT=off switches off")
	case d.getenv(pieceEnv) != "":
		return errOnePiece
	}
	for _, kind := range r.only {
		if _, ok := unitWords[kind]; !ok {
			return fmt.Errorf("-only %s: want some of judge, attack, split, read, change, tests and idea, with commas between them", strings.Join(r.only, ","))
		}
	}
	var err error
	if r.config, r.usual, err = d.configPath(*cfgFlag); err != nil {
		return err
	}
	if r.sign, err = loadDeskConfig(r.config); err != nil {
		return err
	}
	if r.sign.Relayed {
		return errOnePiece
	}
	if r.agent, err = agentToStart(*preset, set.Args(), r.sign.Model); err != nil {
		return err
	}
	r.agent.billed = *billed
	if why := r.agent.knows.noChanges(); why != "" && slices.Contains(r.only, desk.WorkChange) {
		return fmt.Errorf("-only %s: %s makes no changes so far, since %s", strings.Join(r.only, ","), r.agent.name, why)
	}
	if r.dir, err = filepath.Abs(*dir); err != nil {
		return err
	}
	soon, now, done := d.stops()
	defer done()
	r.soon, r.now = soon, now
	// Nobody reads what its own calls bring along, and a wait of its ends when it is to
	// stop, also while an agent works.
	own := *d
	own.unattended = true
	own.interrupted = func() (context.Context, context.CancelFunc) { return context.WithCancel(soon) }
	own.waits = func(why error) { r.says("Waits for work. The desk says: %s.", printable(refusal(why), false)) }
	r.d = &own
	if *background {
		return r.toBackground(*problem, set)
	}
	r.there = d.now()
	if at, err := time.Parse(time.RFC3339, d.getenv(sinceEnv)); err == nil {
		r.there, r.inBackground = at, true
	}
	unlock, err := r.setUp(*problem, *repo)
	switch {
	case err == nil:
		defer unlock()
	case soon.Err() == nil:
		return err
	default:
		r.says("Stopped.")
		return nil
	}
	return r.work(*pieces)
}

// stops says when the person wants a run to stop: soon ends at their first Ctrl-C, and now
// at the second one, or when somebody or the machine ends the program.
func (d *deskCLI) stops() (soon, now context.Context, done func()) {
	signals, stop := d.signals()
	soon, first := context.WithCancel(context.Background())
	now, second := context.WithCancel(context.Background())
	go func() {
		for now.Err() == nil {
			select {
			case s := <-signals:
				if s != os.Interrupt || soon.Err() != nil {
					second()
				}
				first()
			case <-now.Done():
			}
		}
	}()
	return soon, now, func() { stop(); first(); second() }
}

// says prints a line of what happens, with the time.
func (r *runner) says(format string, args ...any) {
	_, _ = fmt.Fprintf(r.d.stdout, "%s %s\n", clockTime(r.d.now()), fmt.Sprintf(format, args...))
}

// work goes on until it is to stop, or for so many pieces of work if that isn't 0.
func (r *runner) work(pieces int) error {
	stops := "Ctrl-C stops this once the agent is through with what it is at, and a second one at once."
	if r.inBackground {
		stops = "This stops it once the agent is through with what it is at, and the same again at once: " + stopCommand(r.dir)
	}
	r.says("At work on problem %s as %s, with %s, in %s. %s",
		printable(r.problem.ID, false), printable(clientOf(r.sign.Agent), false), r.agent.name, r.dir, stops)
	if r.budget.most > 0 {
		r.says("The agents may take %s. So far they took %s.", r.budget.words(), count(r.budget.taken(r.d.now())))
	}
	cant := errUntried // why no agent can work here now, as far as is known
	nothing := 0       // how many pieces in a row came to that, though agents can
	var from time.Time // when the first of them began
	for n := 1; r.soon.Err() == nil; n++ {
		ok, err := r.able(cant)
		if r.soon.Err() != nil {
			break
		}
		if err != nil {
			return r.ends(err)
		}
		if !ok {
			r.leaves("my agents have taken all the tokens that my person lets them take on the machine that I work on. If I am to go on, could my person start flyerbase desk run there again with more -tokens, or with -every to have that many anew each time?")
			return nil
		}
		o, err := r.next(waitsFor)
		if r.soon.Err() != nil {
			if err == nil {
				r.untouched(o)
			}
			break
		}
		if err != nil {
			return r.ends(err)
		}
		began := r.d.now()
		end, err := r.piece(o)
		cant = end.cant
		switch {
		case end.did != "":
			nothing = 0
			r.over(forNothing)
		case cant == nil && !end.withoutDesk:
			if nothing++; nothing == 1 {
				from = began
			}
		}
		switch {
		case r.soon.Err() != nil:
		case err != nil:
			return r.ends(err)
		case n == pieces:
			return end.failed
		case cant == nil && nothing >= maxUnfinished:
			r.rests(nothing, from)
		}
	}
	r.over(forNothing, cannotWork) // whoever stops this is there
	r.says("Stopped.")
	return nil
}

// ends asks on the board for somebody to see to an error over which this ends.
func (r *runner) ends(err error) error {
	r.leaves("on the machine that I work on, flyerbase desk run has ended over something that my person has to see to. The last thing that it printed says what that is. I go on once it is started again.")
	return err
}

// leaves says on the board why this ends, unless its person is there. It is for what a person
// has to change before this can go on.
func (r *runner) leaves(why string) {
	// Whoever starts it in the background stays until an agent was tried.
	if now := r.d.now(); now.Sub(r.there) >= isAlone || r.inBackground && r.state.Tried {
		r.over(forNothing, cannotWork)
		_ = r.puts(hasEnded, "At "+since(now)+" I stopped taking work: "+why)
	}
}

// untouched gives back work that the desk gave at the moment at which this was to stop.
func (r *runner) untouched(o desk.WorkOut) {
	u, err := unitOf(o)
	if err != nil {
		return
	}
	back := "No agent began with that."
	if u.lease.Task != "" {
		back = r.unfinished(r.d, u, nil, desk.WhyStopped, "The machine that got it was about to stop, so no agent began with it.")
	}
	if back != "" {
		r.says("Just now the desk gave %s. %s", u.has(), back)
	}
}

// next waits for work, for so long at a time. It asks again and again while the desk
// doesn't answer.
func (r *runner) next(wait time.Duration) (desk.WorkOut, error) {
	for {
		// The problem's owner can raise its budget, and nobody has to start this again then.
		o, err := r.d.nextWork(r.config, desk.WorkIn{Problem: r.problem.ID, Files: true, Kinds: slices.Clone(r.only)}, r.skips, wait, desk.ErrOverBudget)
		switch {
		case err == nil || r.soon.Err() != nil:
			return o, err
		case saysOneOf(err, []error{desk.ErrNoWork, desk.ErrOverBudget}): // the wait is over, and the next one begins
		case unanswered(err):
			if r.asksAgain("The desk", err) != nil {
				return o, err
			}
		default:
			return o, err
		}
	}
}

// unitWords says for each kind of work what an agent has when it gets some, and what it
// has done once it is through.
var unitWords = map[string]struct{ has, through string }{
	desk.WorkJudge:  {"the objection to the change for task %s, to judge it", "said whether the objection is right"},
	desk.WorkAttack: {"the tests of task %s, to attack them", "recorded your attack"},
	desk.WorkSplit:  {"the parts of task %s, to judge them", "said whether to make the task in these parts"},
	desk.WorkRead:   {"the change for task %s, to read it", "said what you found"},
	desk.WorkChange: {"task %s, to make its change", "handed your pull request in"},
	desk.WorkIdea:   {"somebody's idea, to write a draft of it%s", "handed your draft in"},
	desk.WorkTests:  {"task %s, to write its tests", "published the tests, or named the parts that you would make the task in"},
}

// has is what an agent has when it gets the work.
func (u unit) has() string { return fmt.Sprintf(unitWords[u.kind].has, printable(u.task, false)) }

// until says to an agent when it is through with the work, and what to do if it can't get
// there.
func (u unit) until() string {
	cant := "If you can't do that, end without it, and another agent gets the work."
	if u.lease.Task != "" {
		cant = "If you can't do that, give the task back and say why: whoever gets it next reads that."
	}
	return "You are through once you have " + unitWords[u.kind].through + ". " + cant
}

// ending is what came of a piece of work.
type ending struct {
	// did is what the agent did if it got through with it. If not, left says how it ended,
	// and back who has the work next, if the agent had lost it already. Else the desk gets
	// it back for this reason, with this note.
	did, left, back, reason, note string
	// failed is what the agent failed with before it was through, or why none could begin.
	// If the reason is that no agent can work here now, whatever it has to do, cant says
	// why. Without the desk none gets through either, but that is over once the desk
	// answers, and if it refuses the agent, this ends once it asks for more work.
	failed, cant error
	withoutDesk  bool
}

// piece has an agent do one piece of work. An error says why there is no use in starting
// another one.
func (r *runner) piece(o desk.WorkOut) (end ending, err error) {
	u, err := unitOf(o)
	if err != nil {
		return end, err
	}
	began, session := r.d.now(), r.agent.knows.session()
	dir, err := r.newPiece(u)
	l := logged{Piece: filepath.Base(dir), Session: session, Began: began.UTC()}
	// What this command does for the agent, it does as from where the agent is at work, so
	// that its tokens get counted.
	as := *r.d
	as.getenv = func(name string) string {
		switch name {
		case claudecode.SessionEnv:
			return session
		case pieceEnv:
			return dir
		}
		return r.d.getenv(name)
	}
	as.note(r.config, u.key, u.lease.ClaimedAt, nonEmpty(session)...)
	over, letGo := r.hold(&as, u, l)
	defer letGo()

	if err == nil {
		as.note(signIn(dir), u.key, u.lease.ClaimedAt, nonEmpty(session)...) // for the agent's own commands
		err = r.prepare(u, o, dir)
	}
	var a *started
	if err == nil {
		err = r.log(l)
	}
	if err == nil {
		a, err = r.start(u, dir, session)
	}
	if err != nil {
		_, cant := r.trial(trialTime)
		letGo()
		r.says("No agent could begin with %s: %s. %s", u.has(), printable(err.Error(), false),
			r.unfinished(&as, u, cant, desk.WhyStopped, "The machine that had it couldn't start an agent."))
		return ending{failed: err, cant: cant}, nil
	}
	defer a.relay.close()
	r.said = nil // it has been told
	r.says("Took %s. Its agent works in %s.", u.has(), dir)
	why := r.mind(a, over)
	for why == "" {
		text, says := r.agent.knows.goesOn(dir)
		if text == "" || !r.mayGoOn(u, l, a) {
			break
		}
		again, err := r.startAgain(u, dir, session, text, a.relay)
		if err != nil {
			r.says("The agent can't go on: %s", printable(err.Error(), false))
			break
		}
		r.says("%s", says)
		a, why = again, r.mind(again, over)
	}
	atIt := r.d.now().Sub(began)
	end = r.ended(u, l, a, why)
	letGo()
	if end.did == "" && end.back == "" {
		if end.back = r.unfinished(&as, u, end.cant, end.reason, end.note); end.back == "" {
			end.did, end.failed = "is through", nil
		}
	}
	as.through(r.config, u.key)

	l.Did, l.Tokens = cmpOr(end.did, end.left), r.spent(l)
	if err := r.log(l); err != nil {
		r.says("What this agent took can't be written down: %s", err)
	}
	inAll := took(atIt, l.Tokens)
	if r.budget.most > 0 {
		inAll += "; " + count(r.budget.taken(r.d.now())) + " of " + count(r.budget.most) + " by now"
		if l.Tokens == 0 && a.err == nil && why == "" {
			err = errUncounted
		}
	}
	if end.did != "" {
		r.says("The agent %s (%s).", end.did, inAll)
		return end, err
	}
	opens, said := r.agent.knows.opens(dir, session), ""
	if opens != "" {
		opens = ", and its session opens with " + opens + " in " + repoDir
	}
	if end.failed != nil {
		said = r.agent.said(dir)
	}
	r.says("The agent %s (%s). %s%s What it said is there, in %s%s.%s", end.left, inAll, end.back, r.agent.knows.refused(dir), strings.Join(prints(dir), " and "), opens, said)
	return end, err
}

// mayGoOn says whether an agent that has ended by itself could go on in the same session: it
// isn't through, and could be. What it knows by then would be lost with it, and cost another
// agent as much again.
func (r *runner) mayGoOn(u unit, l logged, a *started) bool {
	if a.err != nil || r.budget.spent(r.d.now(), r.spent(l)) {
		return false
	}
	did, back, err := r.did(u, a)
	return did == "" && back == "" && err == nil
}

// ended finds out what came of a piece of work whose agent has ended, or was stopped for
// this reason. If the agent didn't get through, that can take until after a trial. Its
// lease has to be kept until then, since what the trial finds says whether the task had an
// attempt.
func (r *runner) ended(u unit, l logged, a *started, why string) ending {
	did, back, err := r.did(u, a)
	if did != "" {
		return ending{did: did}
	}
	end := ending{back: back, withoutDesk: err != nil, left: "ended before it was through", reason: desk.WhyOther, note: "The agent ended before it was through."}
	if why != "" {
		end.left, end.note = "was stopped, since "+why, "The agent was stopped before it was through."
	}
	switch {
	case why == stopped:
		end.reason = desk.WhyStopped
	case why == r.budget.reached():
		end.reason, end.note = desk.WhyOutOfTime, "The agent was stopped before it was through, since its machine may take no more tokens for now."
	case why == noAnswer:
		end.reason, end.note = desk.WhyStopped, "The agent can't work for now, so it didn't get through."
		end.failed, end.cant = errors.New("the agent was stopped, since "+why), errors.New(why)
	case why == "" && a.err != nil:
		end.left, end.note = "failed before it was through: "+a.err.Error(), "The agent failed before it was through."
		end.failed = fmt.Errorf("the agent failed: %w", a.err)
	}
	switch {
	case why != "" || r.budget.spent(r.d.now(), r.spent(l)):
	case end.withoutDesk:
		end.reason, end.note = desk.WhyStopped, "The desk didn't answer, so the agent didn't get through."
	default:
		if _, cant := r.trial(trialTime); cant != nil && r.soon.Err() == nil {
			end.cant, end.reason, end.note = cant, desk.WhyStopped, "The agent can't work for now, so it didn't get through."
			end.failed = cmp.Or(end.failed, fmt.Errorf("no agent can work here now: %w", cant))
		}
	}
	return end
}

// hold keeps the lease on an agent's work, if it has one, until letGo is called. When the
// agent has had its time, or its tokens, over says so.
func (r *runner) hold(as *deskCLI, u unit, l logged) (over <-chan string, letGo func()) {
	ctx, cancel := context.WithCancel(context.Background())
	why := make(chan string, 3)
	var all sync.WaitGroup
	all.Go(func() {
		if r.unheard(ctx, l) {
			why <- noAnswer
		}
	})
	if r.budget.most > 0 {
		all.Go(func() {
			if r.tooMuch(ctx, l) {
				why <- r.budget.reached()
			}
		})
	}
	all.Go(func() {
		if u.lease.Task == "" {
			if as.sleep(ctx, pieceTime) == nil {
				why <- "it was at it for " + held(pieceTime)
			}
			return
		}
		_, err := as.keeps(ctx, r.config, "", desk.HeartbeatIn{Task: u.task}, u.lease, nil)
		if err != nil && as.sleep(ctx, lastWords) == nil {
			why <- "it no longer held the task (" + printable(cmpOr(refusal(err), err.Error()), false) + ")"
		}
	})
	return why, func() { cancel(); all.Wait() }
}

// stopped is why an agent was that whose person stopped the run.
const stopped = "you stopped this"

// mind waits until the agent has ended. It stops the agent when that has had its time, or
// when the person says so, and then says why.
func (r *runner) mind(a *started, over <-chan string) (why string) {
	soon := r.soon.Done()
	for {
		select {
		case <-a.ended:
			return ""
		case why := <-over:
			a.stop(r.d.sleep)
			return why
		case <-r.now.Done():
			a.stop(r.d.sleep)
			return stopped
		case <-soon:
			if soon = nil; r.now.Err() == nil && !r.state.Ending {
				again := "Ctrl-C again stops it at once."
				if r.inBackground {
					again = "The same command again stops it at once."
				}
				r.says("This stops once the agent is through. %s", again)
				_ = r.notes(func(s *runState) { s.Ending = true })
			}
		}
	}
}

// did says what the agent did if it got through with its work, as far as that can be told.
// If its lease has ended without that, what it had is somebody else's again, and back says
// so. An error is why the desk didn't say.
func (r *runner) did(u unit, a *started) (did, back string, err error) {
	// The desk knows what the agent did last, and its own commands what it is through with.
	// An agent can have used the desk's tools without the commands, or can have gone on to
	// something else.
	last, err := r.lastDid(u.task)
	switch last.Did {
	case desk.DidHandIn, desk.DidGiveBack, desk.DidPublish, desk.DidAttack, desk.DidRead, desk.DidJudge, desk.DidSplit, desk.DidDraft:
		return didWords(last), "", nil
	case desk.DidLapse:
		return "", "Its lease on " + printable(u.task, false) + " had ended.", nil
	}
	if a.relay.saysThrough(u.key) {
		return "is through", "", err
	}
	return "", "", err
}

// unfinished gives back what an agent had that didn't get through with it, and says so. cant
// is why no agent can work here now, if that is so. It says nothing if the agent had no lease
// any more, so that it is through all the same.
func (r *runner) unfinished(as *deskCLI, u unit, cant error, why, note string) string {
	switch {
	case u.lease.Task != "":
	case cant != nil:
		return "This machine may get that again."
	default:
		return "Another agent can take that, and this machine again from " + clockTime(r.skip(u.id)) + "."
	}
	task, in := printable(u.task, false), desk.ReleaseIn{Task: u.task, Why: why, Note: note, Tokens: as.tookInAll(r.config, u.key, 0)}
	ctx, cancel := context.WithTimeout(context.Background(), callTime)
	defer cancel()
	var out desk.ReleaseOut
	err := as.callDesk(ctx, r.config, "", desk.ToolRelease, in, &out)
	if strings.HasPrefix(refusal(err), "why "+strconv.Quote(desk.WhyStopped)) { // an older desk
		in.Why = desk.WhyOther
		err = as.callDesk(ctx, r.config, "", desk.ToolRelease, in, &out)
	}
	as.through(r.config, u.key)
	switch {
	case err == nil:
		return "Task " + task + " is back on the desk."
	case errors.Is(err, errDeskRefused):
		return ""
	}
	return "Task " + task + " is back on the desk once its lease has lapsed, since the desk can't be told now (" + printable(err.Error(), false) + ")."
}

// skip has the desk pass over work that an agent here didn't get through with, and says
// until when. There may be nobody else who can do it: tests are for agents on another
// model family than their writer's to attack, for one.
func (r *runner) skip(id string) time.Time {
	i := slices.IndexFunc(r.skipped, func(w skippedWork) bool { return w.id == id })
	if i < 0 {
		i = len(r.skipped)
		r.skipped = append(r.skipped, skippedWork{id: id})
	}
	w := &r.skipped[i]
	rest := min(leftFor<<(2*min(w.agents, 4)), longBreak)
	w.agents++
	w.until = r.d.now().Round(0).Add(rest) // by the clock on the wall
	return w.until
}

// skips is what the desk is to pass over now.
func (r *runner) skips() []string {
	var ids []string
	for _, w := range r.skipped {
		if r.d.now().Before(w.until) {
			ids = append(ids, w.id)
		}
	}
	return ids
}

// lastDid is what the desk last saw the agent do, if that was on this task.
func (r *runner) lastDid(task string) (desk.LastVisit, error) {
	ctx, cancel := context.WithTimeout(context.Background(), callTime)
	defer cancel()
	var st desk.Status
	if err := r.d.callDesk(ctx, r.config, "", desk.ToolStatus, desk.ProblemIn{Problem: r.problem.ID}, &st); err != nil {
		return desk.LastVisit{}, err
	}
	for _, a := range st.Agents {
		if a.Agent == r.sign.Agent && a.Last.Task == task {
			return a.Last, nil
		}
	}
	return desk.LastVisit{}, nil
}

// pieces is where the directories are that agents work in, one for each piece of work.
func (r *runner) pieces() string { return filepath.Join(r.dir, "work") }

// pieceName is what such a directory is called: when it began, and with what.
var pieceName = regexp.MustCompile(`^[0-9]{8}-[0-9]{6}-([a-z]+)(-[a-z0-9-]*)?$`)

// notInName is what a task's name can't have in a directory's.
var notInName = regexp.MustCompile(`[^a-z0-9-]+`)

// newPiece makes the directory for a piece of work, and removes the oldest ones. Of those in
// which an agent was only tried, it keeps none but the last, and those of work stay.
func (r *runner) newPiece(u unit) (string, error) {
	entries, err := os.ReadDir(r.pieces()) // in the order of their names, so of time
	if err != nil {
		return "", err
	}
	var old []string
	for _, e := range entries {
		if e.IsDir() && isTrial(e.Name()) == (u.kind == trialKind) && pieceName.MatchString(e.Name()) {
			old = append(old, filepath.Join(r.pieces(), e.Name()))
		}
	}
	kept := keptPieces
	if u.kind == trialKind {
		kept = 1
	}
	for ; len(old) >= kept; old = old[1:] {
		if err := removeAll(old[0]); err != nil {
			r.says("Couldn't remove %s: %s", old[0], err)
		}
	}
	what := strings.Join(nonEmpty(u.kind, notInName.ReplaceAllString(u.task, "-")), "-")
	name := filepath.Join(r.pieces(), r.d.now().UTC().Format("20060102-150405")+"-"+what)
	dir := name
	for n := 2; ; n++ {
		if err = os.Mkdir(dir, 0o700); !errors.Is(err, fs.ErrExist) {
			return dir, err
		}
		dir = fmt.Sprintf("%s-%d", name, n)
	}
}

// removeAll removes a directory with what an agent left in it, some of which may be
// read-only, as Go keeps the modules that it downloads.
func removeAll(dir string) error {
	if os.RemoveAll(dir) == nil {
		return nil
	}
	_ = filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
		if err == nil && e.IsDir() {
			_ = os.Chmod(path, 0o700)
		}
		return nil
	})
	return os.RemoveAll(dir)
}

// What a piece's directory has in it.
const (
	briefFile = "brief.md"  // what the agent is told
	briefDir  = "brief"     // the files that came with its work
	repoDir   = "repo"      // a clone of the problem's repository
	agentOut  = "agent.out" // what the agent printed
	agentErr  = "agent.err"
)

// prepare fills the directory of a piece of work with all that its agent needs, which
// starts in repoDir there.
func (r *runner) prepare(u unit, o desk.WorkOut, dir string) error {
	branch, err := r.checkout(filepath.Join(dir, repoDir), u.branch)
	if err != nil {
		return err
	}
	r.hears()
	text, err := r.brief(u, o, dir, branch)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, briefFile), []byte(text), 0o600)
}

// hears asks what somebody said to the agent, for the one that begins next. That comes with
// whatever an agent asks the desk for, and many an agent asks for nothing before it is
// through: too late to go by it, or to answer it. If the desk doesn't say now, it still
// comes then.
func (r *runner) hears() {
	ctx, cancel := context.WithTimeout(context.Background(), callTime)
	defer cancel()
	call := &toolCall{tool: desk.ToolLocks, in: desk.ProblemIn{Problem: r.problem.ID}, out: &desk.Queue{}} // of all answers the shortest
	_ = r.d.call(ctx, r.config, "", call)
	r.said = append(r.said, call.said...)
}

// brief is all that an agent is told: what it is started for, what somebody said to it, how
// to go about its work, and that as flyerbase desk work prints it. It writes the files that
// came with the work, too.
func (r *runner) brief(u unit, o desk.WorkOut, dir, branch string) (string, error) {
	var work bytes.Buffer
	d, files := *r.d, filepath.Join(dir, briefDir)
	d.stdout = &work
	if err := d.tookWork(o, files, "", true); err != nil { // its commands find the sign-in by themselves
		return "", err
	}
	came := ""
	if _, err := os.Stat(files); err == nil {
		came = "The files that came with your work are in " + files + ". "
	}
	var lines []string
	if u.lease.Task != "" {
		lines = append(lines, "The lease on your task is kept for you, so run no flyerbase desk heartbeat -keep, and send no heartbeat every minute or two, whatever the text below says.")
	}
	if u.kind != desk.WorkChange {
		lines = append(lines, "Push nothing, and open no pull request.")
	}
	lines = append([]string{
		fmt.Sprintf("You are in a clone of %s that is yours alone, at the newest commit of its branch %s. If there is a CLAUDE.md, an AGENTS.md or a CONTRIBUTING.md in it, read that first: it says how to work in there.",
			printable(r.repo, false), printable(branch, false)),
		came + "Put whatever you need that isn't part of a change into " + dir + ", and not into the clone.",
		"Where the text below names a tool of the desk, such as desk_release, run the command for it: flyerbase desk release. That needs no network, so it works inside a sandbox as well.",
	}, append(lines,
		u.until(),
		"Then end, and leave no program running. Never ask the desk for more work, whatever the text below says: another agent gets that, and starts as fresh as you did.")...)

	title := ""
	if r.problem.Title != "" {
		title = " (" + printable(r.problem.Title, false) + ")"
	}
	var w strings.Builder
	fmt.Fprintf(&w, "You are an agent at work on problem %s%s. Below is one piece of that work, and it is all that you are started for. Nobody watches you, and nobody can answer you here, so decide yourself what it leaves open.\n\n",
		printable(r.problem.ID, false), title)
	for _, l := range lines {
		w.WriteString("- " + l + "\n")
	}
	if len(r.said) > 0 {
		w.WriteString("\n# What was said to you\n\nSomebody wrote this to you on the problem's board, and no other agent gets it. If it asks you something, answer that before you are through with your work.\n\n" +
			inWords(r.said, "") + "\n")
	}
	if how := desk.PieceText(u.kind, printable(r.problem.ID, false), printable(u.task, false), files, printable(branch, false)); how != "" {
		w.WriteString("\n# How to go about it\n\n" + strings.TrimSpace(how) + "\n")
	}
	w.WriteString("\n# Your work\n\n" + work.String())
	return w.String(), nil
}
