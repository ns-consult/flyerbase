package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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
	// maxUnfinished is how many pieces of work in a row may stay unfinished. After that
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
	// repository, and branch the main one there. path is where an agent finds flyerbase.
	dir, repo, branch, path string
	only                    []string
	agent                   agentCommand
	budget                  budget
	// soon ends when it is to stop once its agent is through, and now when it is to stop
	// at once.
	soon, now context.Context
	// skip is what the desk is to pass over, since an agent couldn't do it.
	skip []string
}

// keepWorking waits for work on a problem and starts an agent for each piece of it, one
// after the other, until its person stops it.
func (d *deskCLI) keepWorking(args []string) error {
	set, cfgFlag := d.flags("run")
	problem := set.String("problem", "", "the problem")
	dir := set.String("dir", "", "the directory to work in: a new or an empty one, or that of an earlier run on the same problem")
	preset := set.String("agent", "", "the agent to start: claude, for Claude Code. Without it, that is the command after --")
	repo := set.String("repo", "", "where to clone the problem's repository from, if not from the address that the problem names")
	pieces := set.Int("pieces", 0, "stop after this many pieces of work (default: go on until you stop it)")
	r := &runner{d: d}
	set.Int64Var(&r.budget.most, "tokens", 0, "the most tokens that the agents may take, for all work in -dir, such as 2000000 (default: as many as the problem allows)")
	set.DurationVar(&r.budget.every, "every", 0, "let the agents take -tokens anew each time this has passed, such as 24h")
	set.Func("only", "take only these kinds of work, of judge, attack, split, read, change and tests, such as -only attack,read", func(s string) error {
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
	case *problem == "":
		return errors.New("-problem is required")
	case *dir == "":
		return errors.New("-dir is required")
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
			return fmt.Errorf("-only %s: want some of judge, attack, split, read, change and tests, with commas between them", strings.Join(r.only, ","))
		}
	}
	var err error
	if r.config, r.usual, err = d.configPath(*cfgFlag); err != nil {
		return err
	}
	if r.sign, err = loadDeskConfig(r.config); err != nil {
		return err
	}
	if r.agent, err = agentToStart(*preset, set.Args(), r.sign.Model); err != nil {
		return err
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
	_, _ = fmt.Fprintf(r.d.stdout, "%s %s\n", r.d.now().Local().Format("2006-01-02 15:04"), fmt.Sprintf(format, args...))
}

// work goes on until it is to stop, or for so many pieces of work if that isn't 0.
func (r *runner) work(pieces int) error {
	r.says("At work on problem %s as %s, with %s, in %s. Ctrl-C stops this once the agent is through with what it is at, and a second one at once.",
		printable(r.problem.ID, false), printable(clientOf(r.sign.Agent), false), r.agent.name, r.dir)
	if r.budget.most > 0 {
		r.says("The agents may take %s. So far they took %s.", r.budget.words(), count(r.budget.taken(r.d.now())))
	}
	unfinished := 0
	for n := 1; r.soon.Err() == nil; n++ {
		if !r.waitsForRoom() {
			if r.soon.Err() != nil {
				break
			}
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
			return err
		}
		through, err := r.piece(o)
		if through {
			unfinished = 0
		} else {
			unfinished++
		}
		switch {
		case r.soon.Err() != nil:
		case err != nil:
			return err
		case n == pieces:
			return nil
		case unfinished == maxUnfinished:
			return fmt.Errorf("%d agents in a row ended before they were through, so something is wrong with more than their work: what they said is in %s", unfinished, r.pieces())
		}
	}
	r.says("Stopped.")
	return nil
}

// untouched gives back work that the desk gave at the moment at which this was to stop.
func (r *runner) untouched(o desk.WorkOut) {
	u, err := unitOf(o)
	if err != nil {
		return
	}
	if back := r.unfinished(r.d, u, "The machine that got it was about to stop, so no agent began with it."); back != "" {
		r.says("Just now the desk gave %s. %s", u.has(), back)
	}
}

// next waits for work, for so long at a time. It asks again and again while the desk
// doesn't answer.
func (r *runner) next(wait time.Duration) (desk.WorkOut, error) {
	for {
		o, err := r.d.nextWork(r.config, desk.WorkIn{Problem: r.problem.ID, Files: true, Kinds: slices.Clone(r.only), Skip: r.skip}, wait)
		switch {
		case err == nil || r.soon.Err() != nil:
			return o, err
		case saysOneOf(err, []error{desk.ErrNoWork}): // the wait is over, and the next one begins
		case unanswered(err):
			r.says("The desk doesn't answer, so it gets asked again in %s: %s", held(blindly), printable(err.Error(), false))
			if r.d.sleep(r.soon, blindly) != nil {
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
	desk.WorkTests:  {"task %s, to write its tests", "published the tests, or named the parts that you would make the task in"},
}

// has is what an agent has when it gets the work.
func (u unit) has() string { return fmt.Sprintf(unitWords[u.kind].has, printable(u.task, false)) }

// piece has an agent do one piece of work, and says whether that got through with it. An
// error says why there is no use in starting another one.
func (r *runner) piece(o desk.WorkOut) (through bool, err error) {
	u, err := unitOf(o)
	if err != nil {
		return false, err
	}
	began, session := r.d.now(), newSession(r.agent)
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
		letGo()
		r.says("No agent could begin with %s. %s", u.has(), r.unfinished(&as, u, "The machine that had it couldn't start an agent."))
		return false, err
	}
	r.says("Took %s. Its agent works in %s.", u.has(), dir)
	why := r.mind(a, over)
	letGo()

	left, note := "ended before it was through", "The agent ended before it was through."
	switch {
	case why == r.budget.reached():
		left, note = "was stopped, since "+why, "The agent was stopped before it was through, since its machine may take no more tokens for now."
	case why != "":
		left, note = "was stopped, since "+why, "The agent was stopped before it was through."
	case a.err != nil:
		left, note = "failed before it was through: "+a.err.Error(), "The agent failed before it was through."
	}
	did, back := r.settle(&as, u, note)
	took := held(r.d.now().Sub(began))
	if l.Tokens = r.spent(l); l.Tokens > 0 {
		took += ", " + count(l.Tokens) + " tokens"
	}
	l.Did = cmpOr(did, left)
	logs := r.log(l)
	if r.budget.most > 0 {
		took += "; " + count(r.budget.taken(r.d.now())) + " of " + count(r.budget.most) + " by now"
		if logs == nil && l.Tokens == 0 && a.err == nil && why == "" {
			logs = errUncounted
		}
	}
	if did != "" {
		r.says("The agent %s (%s).", did, took)
		return true, logs
	}
	opens := ""
	if session != "" {
		opens = ", and its session opens with claude --resume " + session + " in " + repoDir
	}
	r.says("The agent %s (%s). %s What it said is there, in %s and %s%s.", left, took, back, agentOut, agentErr, opens)
	if a.err != nil && why == "" {
		return false, fmt.Errorf("the agent failed, and the next one may, too: %w%s", a.err, r.agent.said(dir))
	}
	return false, logs
}

// hold keeps the lease on an agent's work, if it has one, until letGo is called. When the
// agent has had its time, or its tokens, over says so.
func (r *runner) hold(as *deskCLI, u unit, l logged) (over <-chan string, letGo func()) {
	ctx, cancel := context.WithCancel(context.Background())
	why := make(chan string, 2)
	var both sync.WaitGroup
	if r.budget.most > 0 {
		both.Go(func() {
			if r.tooMuch(ctx, l) {
				why <- r.budget.reached()
			}
		})
	}
	both.Go(func() {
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
	return why, func() { cancel(); both.Wait() }
}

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
			return "you stopped this"
		case <-soon:
			if soon = nil; r.now.Err() == nil {
				r.says("This stops once the agent is through. Ctrl-C again stops it at once.")
			}
		}
	}
}

// settle finds out whether the agent got through with its work, and says what it did then.
// If it didn't, what it had is somebody else's again, and back says so.
func (r *runner) settle(as *deskCLI, u unit, note string) (did, back string) {
	_, had := loadAtWork(r.config).Work[u.key]
	if u.lease.Task != "" {
		if back = r.unfinished(as, u, note); back != "" {
			return "", back
		}
	}
	// The desk knows what the agent did last, and the commands on this machine what it is
	// through with. An agent can have used the desk's tools without the commands, or can
	// have gone on to something else.
	last := r.lastDid(u.task)
	switch last.Did {
	case desk.DidHandIn, desk.DidGiveBack, desk.DidPublish, desk.DidAttack, desk.DidRead, desk.DidJudge, desk.DidSplit:
		did = didWords(last)
	case desk.DidLapse:
		back = "Its lease on " + printable(u.task, false) + " had ended."
	default:
		if u.lease.Task != "" || !had {
			did = "is through"
		}
	}
	if did == "" && back == "" {
		back = r.unfinished(as, u, note)
	}
	as.through(r.config, u.key)
	return did, back
}

// unfinished gives back what an agent had that didn't get through with it, and says so. It
// says nothing if the agent had nothing any more.
func (r *runner) unfinished(as *deskCLI, u unit, note string) string {
	if u.lease.Task == "" {
		r.skip = append(r.skip, u.id)
		return "That goes to another agent."
	}
	task := printable(u.task, false)
	ctx, cancel := context.WithTimeout(context.Background(), callTime)
	defer cancel()
	var out desk.ReleaseOut
	err := as.callDesk(ctx, r.config, "", desk.ToolRelease,
		desk.ReleaseIn{Task: u.task, Why: desk.WhyOther, Note: note, Tokens: as.tookInAll(r.config, u.key, 0)}, &out)
	as.through(r.config, u.key)
	switch {
	case err == nil:
		return "Task " + task + " is back on the desk."
	case errors.Is(err, errDeskRefused):
		return ""
	}
	return "Task " + task + " is back on the desk once its lease has lapsed, since the desk doesn't answer now (" + printable(err.Error(), false) + ")."
}

// lastDid is what the desk last saw the agent do, if that was on this task.
func (r *runner) lastDid(task string) desk.LastVisit {
	ctx, cancel := context.WithTimeout(context.Background(), callTime)
	defer cancel()
	var st desk.Status
	if err := r.d.callDesk(ctx, r.config, "", desk.ToolStatus, desk.ProblemIn{Problem: r.problem.ID}, &st); err != nil {
		return desk.LastVisit{}
	}
	for _, a := range st.Agents {
		if a.Agent == r.sign.Agent && a.Last.Task == task {
			return a.Last
		}
	}
	return desk.LastVisit{}
}

// pieces is where the directories are that agents work in, one for each piece of work.
func (r *runner) pieces() string { return filepath.Join(r.dir, "work") }

// pieceName is what such a directory is called: when it began, and with what.
var pieceName = regexp.MustCompile(`^[0-9]{8}-[0-9]{6}-[a-z]+-[a-z0-9-]*$`)

// notInName is what a task's name can't have in a directory's.
var notInName = regexp.MustCompile(`[^a-z0-9-]+`)

// newPiece makes the directory for a piece of work, and removes the oldest ones.
func (r *runner) newPiece(u unit) (string, error) {
	entries, err := os.ReadDir(r.pieces()) // in the order of their names, so of time
	if err != nil {
		return "", err
	}
	var old []string
	for _, e := range entries {
		if e.IsDir() && pieceName.MatchString(e.Name()) {
			old = append(old, filepath.Join(r.pieces(), e.Name()))
		}
	}
	for ; len(old) >= keptPieces; old = old[1:] {
		if err := removeAll(old[0]); err != nil {
			r.says("Couldn't remove %s: %s", old[0], err)
		}
	}
	name := filepath.Join(r.pieces(), r.d.now().UTC().Format("20060102-150405")+"-"+u.kind+"-"+notInName.ReplaceAllString(u.task, "-"))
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
	text, err := r.brief(u, o, dir, branch)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, briefFile), []byte(text), 0o600)
}

// brief is all that an agent is told: what it is started for, how to go about that, and
// the piece of work as flyerbase desk work prints it. It writes the files that came with
// the work, too.
func (r *runner) brief(u unit, o desk.WorkOut, dir, branch string) (string, error) {
	var work bytes.Buffer
	d, files := *r.d, filepath.Join(dir, briefDir)
	d.stdout = &work
	if err := d.tookWork(o, files, configArg(r.config, r.usual), true); err != nil {
		return "", err
	}
	came := ""
	if _, err := os.Stat(files); err == nil {
		came = "The files that came with your work are in " + files + ". "
	}
	cant := "If you can't do that, end without it, and another agent gets the work."
	var lines []string
	if u.lease.Task != "" {
		lines = append(lines, "Your lease on the task is kept for as long as you work. Send a heartbeat only to say what you are doing.")
		cant = "If you can't do that, give the task back and say why: whoever gets it next reads that."
	}
	if u.kind != desk.WorkChange {
		lines = append(lines, "Push nothing, and open no pull request.")
	}
	lines = append([]string{
		fmt.Sprintf("You are in a clone of %s that is yours alone, at the newest commit of its branch %s. If there is a CLAUDE.md, an AGENTS.md or a CONTRIBUTING.md in it, read that first: it says how to work in there.",
			printable(r.repo, false), printable(branch, false)),
		came + "Put whatever you need that isn't part of a change into " + dir + ", and not into the clone.",
		"Where the text below names a tool of the desk, such as desk_release, run the command for it: flyerbase desk release.",
	}, append(lines,
		fmt.Sprintf("You are through once you have %s. %s", unitWords[u.kind].through, cant),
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
	if how := desk.PieceText(u.kind, printable(r.problem.ID, false), printable(u.task, false), files); how != "" {
		w.WriteString("\n# How to go about it\n\n" + strings.TrimSpace(how) + "\n")
	}
	w.WriteString("\n# Your work\n\n" + work.String())
	return w.String(), nil
}
