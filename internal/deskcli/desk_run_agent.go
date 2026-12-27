package deskcli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ns-consult/flyerbase/internal/claudecode"
	"github.com/ns-consult/flyerbase/internal/desk"
)

// agentCommand is what flyerbase desk run starts for each piece of work.
type agentCommand struct {
	name string // for people
	// argv is the program, and what the person gave it or adds to it.
	argv []string
	// knows is what this command knows of that program.
	knows agentProgram
	// billed is whether it may work on anything but its person's plan.
	billed bool
}

// agentProgram is what a run knows of the program that its agents are: how to have it work with
// nobody there, and how to read what it prints.
type agentProgram interface {
	// ready looks for what would keep an agent from any work on this machine, as far as
	// that can be told without taking tokens, and prints what its person should know before
	// that begins.
	ready(r *runner) error
	// keys are the variables of its person's environment that have it work on anything but
	// their plan.
	keys() []string
	// sets is what it has in its environment on top of that.
	sets() map[string]string
	// session is the id of a new session for an agent, if it can be told which one that is
	// to work in. So its tokens can be counted, and its person can look at it later.
	session() string
	// args are its options for a piece of work, whose files are in dir, before those that
	// its person adds. text is what the agent is told, which it also gets on its standard
	// input. With again, it goes on with that in its session.
	args(r *runner, u unit, dir, session, text string, again bool) ([]string, error)
	// goesOn is what an agent is told that has ended by itself though it isn't through, so
	// that it goes on in the same session, and what its person reads about that. Both are
	// empty if it is not to go on.
	goesOn(dir string) (text, says string)
	// answer is what the agent said at the end, by all that it printed.
	answer(printed string) string
	// refused says which steps it didn't let the agent take, which can be why that didn't
	// get through.
	refused(dir string) string
	// opens is the command that opens the agent's session, in its clone.
	opens(dir, session string) string
	// without are the names that a clone is not to have at its top, since the program would
	// load hooks, tool servers and the like from there by itself.
	without() []string
	// noChanges is why its agents can't make any change so far, if that is so.
	noChanges() string
}

// unknown is a program that its person named themselves. How it is to work is up to the
// options that they gave it.
type unknown struct{}

func (unknown) ready(*runner) error            { return nil }
func (unknown) keys() []string                 { return nil }
func (unknown) sets() map[string]string        { return nil }
func (unknown) session() string                { return "" }
func (unknown) goesOn(string) (string, string) { return "", "" }
func (unknown) answer(printed string) string   { return printed }
func (unknown) refused(string) string          { return "" }
func (unknown) opens(string, string) string    { return "" }
func (unknown) without() []string              { return nil }
func (unknown) noChanges() string              { return "" }
func (unknown) args(*runner, unit, string, string, string, bool) ([]string, error) {
	return nil, nil
}

// briefArg stands for the file with what the agent is told, in a command of the
// person's own.
const briefArg = "{brief}"

// agentToStart is the agent that a person named, with what they add to its command, or
// else a command of their own. model is what the agent that is signed in here said it
// runs: the desk goes by that, so nothing else may run.
func agentToStart(preset string, more []string, model string) (a agentCommand, err error) {
	switch {
	case preset == "claude":
		a, err = claudeToStart(more, model)
	case preset == "antigravity":
		a, err = antigravityToStart(more, model)
	case preset != "":
		err = fmt.Errorf("-agent %s: want claude or antigravity, or leave it out and give your agent's own command after --", preset)
	case len(more) == 0:
		err = errors.New("say which agent to start: -agent claude, -agent antigravity, or your agent's own command after --")
	default:
		a = agentCommand{name: filepath.Base(more[0]), argv: more, knows: unknown{}}
	}
	if err != nil {
		return a, err
	}
	path, err := exec.LookPath(a.argv[0])
	if err != nil {
		return a, fmt.Errorf("the agent's command can't be run: %w", err)
	}
	// It starts in another directory than this one.
	if path, err = filepath.Abs(path); err != nil {
		return a, err
	}
	a.argv = append([]string{path}, a.argv[1:]...)
	return a, nil
}

// key is the first variable here that would have the agents' tokens billed, if there is one.
func (a agentCommand) key() string {
	for _, name := range a.knows.keys() {
		if os.Getenv(name) != "" {
			return name
		}
	}
	return ""
}

func (r *runner) ready() error { return r.agent.knows.ready(r) }

// maxSaid is how much of what an agent printed last this command repeats.
const maxSaid = 300

// said is what an agent that failed printed last. The rest is in its files.
func (a agentCommand) said(dir string) string {
	var words []string
	for _, name := range prints(dir) {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		last := strings.TrimSpace(a.knows.answer(string(b)))
		last = last[strings.LastIndex(last, "\n")+1:]
		if last != "" && !slices.ContainsFunc(words, func(w string) bool { return strings.Contains(last, w) }) {
			words = append(words, inShort(last))
		}
	}
	if len(words) == 0 {
		return ""
	}
	return " It said last: " + strings.Join(words, " / ")
}

// started is an agent at work.
type started struct {
	cmd   *exec.Cmd
	ended chan struct{} // closed once it has ended, with err
	err   error
	// relay makes its calls to the desk, until whoever started it closes that.
	relay *relay
}

// start has an agent begin with a piece of work, whose files are in dir.
func (r *runner) start(u unit, dir, session string) (*started, error) {
	text, err := os.ReadFile(filepath.Join(dir, briefFile))
	if err != nil {
		return nil, err
	}
	relay, err := r.relays(dir)
	if err != nil {
		return nil, err
	}
	a, err := r.startWith(u, dir, session, string(text), 0)
	if err != nil {
		relay.close()
		return nil, err
	}
	a.relay = relay
	return a, nil
}

// What an agent is told that ended before it was through, and its person. As a rule it
// stopped to report or to ask something.
const (
	endedEarly = "You ended, but you aren't through: the desk doesn't have your work yet. Nobody reads what you answer here, and nobody can say anything to it. So decide yourself what is still open, and go on where you stopped. Whatever you left running was stopped."
	goesOnOnce = "The agent ended before it was through, so it goes on in the same session, once."
)

// startAgain has an agent go on in its session, with this text.
func (r *runner) startAgain(u unit, dir, session, text string, relay *relay) (*started, error) {
	text += "\n\n" + u.until() + " Then end.\n"
	n := len(outputs(dir))
	told, _, _ := startFiles(n)
	f, err := newFile(dir, told) // and not one that the agent has linked to from there
	if err != nil {
		return nil, err
	}
	_, err = f.WriteString(text)
	if err = cmp.Or(err, f.Close()); err != nil {
		return nil, err
	}
	a, err := r.startWith(u, dir, session, text, n)
	if err != nil {
		return nil, err
	}
	a.relay = relay
	return a, nil
}

// startFiles are the files of a piece's directory with what the agent is told when it is
// started, and with what it prints then: at first, or when it goes on for the nth time.
func startFiles(n int) (told, out, errOut string) {
	switch n {
	case 0:
		return briefFile, agentOut, agentErr
	case 1:
		return "again.md", "again.out", "again.err"
	}
	name := fmt.Sprintf("again-%d", n)
	return name + ".md", name + ".out", name + ".err"
}

// outputs are the files with what an agent printed, one for each time that it was started.
func outputs(dir string) []string {
	var all []string
	for n := 0; ; n++ {
		_, out, _ := startFiles(n)
		if _, err := os.Stat(filepath.Join(dir, out)); err != nil {
			return all
		}
		all = append(all, filepath.Join(dir, out))
	}
}

// prints are the files that an agent printed into when it was last started.
func prints(dir string) []string {
	_, out, errOut := startFiles(max(len(outputs(dir))-1, 0))
	return []string{out, errOut}
}

// startWith starts the agent's command, which is told this, for the first time or to go on
// for the nth time. The files for that are in dir.
func (r *runner) startWith(u unit, dir, session, text string, n int) (*started, error) {
	args, err := r.agent.knows.args(r, u, dir, session, text, n > 0)
	if err != nil {
		return nil, err
	}
	for _, arg := range r.agent.argv[1:] {
		args = append(args, strings.ReplaceAll(arg, briefArg, filepath.Join(dir, briefFile)))
	}
	told, out, errOut := startFiles(n)
	cmd := exec.Command(r.agent.argv[0], args...) //nolint:gosec // the command that the person gave to be run
	cmd.Dir = filepath.Join(dir, repoDir)
	cmd.Env = r.agentEnv(dir, cmd.Dir)
	in, err := os.Open(filepath.Join(dir, told))
	if err != nil {
		return nil, err
	}
	defer func() { _ = in.Close() }()
	stdout, err := newFile(dir, out)
	if err != nil {
		return nil, err
	}
	defer func() { _ = stdout.Close() }()
	stderr, err := newFile(dir, errOut)
	if err != nil {
		return nil, err
	}
	defer func() { _ = stderr.Close() }()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, stdout, stderr
	apart(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	r.guard.minds(cmd.Process.Pid)
	a := &started{cmd: cmd, ended: make(chan struct{})}
	go func() {
		defer close(a.ended)
		a.err = cmd.Wait()
		killAll(cmd.Process) // whatever it left running
		r.guard.minds(0)
	}()
	return a, nil
}

func newFile(dir, name string) (*os.File, error) {
	return os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
}

// notLet says which steps a program didn't let its agent take: how many, and the last one.
func notLet(program string, n int, last ...string) string {
	return fmt.Sprintf(" %s didn't let it take %d %s, the last one %s.", program, n, plural(n, "step", "steps"), inShort(strings.Join(nonEmpty(last...), " ")))
}

// asks runs the agent's program in the way that an agent runs, only to be told something
// about it.
func (r *runner) asks(args ...string) (string, error) { return r.asksWith(nil, args...) }

// asksWith is asks with options before the rest, which an error leaves out.
func (r *runner) asksWith(options []string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(r.soon, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.agent.argv[0], slices.Concat(options, args)...) //nolint:gosec // the command that the person gave to be run
	cmd.Dir, cmd.Env = r.dir, r.agentEnv(r.dir, r.dir)
	out, err := cmd.Output()
	if err != nil {
		var ended *exec.ExitError
		if errors.As(err, &ended) {
			why := strings.TrimSpace(string(ended.Stderr))
			if why = why[strings.LastIndex(why, "\n")+1:]; why != "" {
				err = fmt.Errorf("%w: %s", err, inShort(why))
			}
		}
		err = fmt.Errorf("%s %s: %w", filepath.Base(r.agent.argv[0]), strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(out)), err
}

// exitStatus is the one with which a program ended that this error is about, or -1.
func exitStatus(err error) int {
	var ended *exec.ExitError
	if errors.As(err, &ended) {
		return ended.ExitCode()
	}
	return -1
}

// theirs are what an agent doesn't get of its person's environment: the token that they
// sign in with themselves, and what Claude Code says to programs that it starts, in case
// an agent started this one.
var theirs = []string{"FLYERBASE_TOKEN", claudecode.SessionEnv, "CLAUDECODE", "CLAUDE_CODE_CHILD_SESSION", sinceEnv}

// pieceEnv says to the flyerbase that an agent runs that the agent was started for one
// piece of work, and in which directory.
const pieceEnv = "FLYERBASE_DESK_PIECE"

// takesWork are the desk's tools that give an agent another piece of work.
var takesWork = []string{desk.ToolWorkNext, desk.ToolNext, desk.ToolReviewNext, desk.ToolReadNext, desk.ToolJudgeNext, desk.ToolWriteNext}

// errOnePiece is returned to an agent that asks for more work than it was started for.
var errOnePiece = errors.New("you were started for one piece of work, and this asks for another: end once you are through with yours, since flyerbase desk run starts an agent for the next one, as fresh as you were")

// agentEnv is the environment that an agent works in, whose piece of work is in dir, and
// which starts in the directory at: its person's, but for what is theirs. Its flyerbase is
// this one, and gets to the desk through the relay.
func (r *runner) agentEnv(dir, at string) []string {
	set := map[string]string{
		// By the name that its brief uses, also where a part of that is a link, as /tmp is
		// on a Mac.
		"PWD":                   at,
		"PATH":                  r.path + string(os.PathListSeparator) + os.Getenv("PATH"),
		"FLYERBASE_DESK_CONFIG": signIn(dir),
		pieceEnv:                dir,
		"GIT_TERMINAL_PROMPT":   "0",
	}
	maps.Copy(set, r.agent.knows.sets())
	var env []string
	for _, v := range os.Environ() {
		name, _, _ := strings.Cut(v, "=")
		if !r.agent.billed && slices.Contains(r.agent.knows.keys(), name) {
			continue
		}
		if _, ours := set[name]; !ours && !slices.Contains(theirs, name) {
			env = append(env, v)
		}
	}
	for _, name := range sortedKeys(set) {
		env = append(env, name+"="+set[name])
	}
	return env
}

// stopWait is how long an agent has to end once it was asked to.
const stopWait = 10 * time.Second

// stop ends an agent. It asks for that first, so that the agent can still write down what
// it did.
func (a *started) stop(sleep func(context.Context, time.Duration) error) {
	for _, ask := range []func(*os.Process){interrupt, terminate, killAll} {
		ask(a.cmd.Process)
		ctx, cancel := context.WithCancel(context.Background())
		late := make(chan struct{})
		go func() {
			if sleep(ctx, stopWait) == nil {
				close(late)
			}
		}()
		select {
		case <-a.ended:
			cancel()
			return
		case <-late:
			cancel()
		}
	}
	<-a.ended
}
