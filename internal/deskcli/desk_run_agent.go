package deskcli

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/mod/semver"

	"github.com/ns-consult/flyerbase/internal/claudecode"
	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// agentCommand is what flyerbase desk run starts for each piece of work.
type agentCommand struct {
	name string // for people
	// argv is the program, and what the person gave it or adds to it.
	argv []string
	// model is what Claude Code runs. It is empty for any other agent.
	model string
	// billed is whether Claude Code may work on anything but its person's plan.
	billed bool
}

// keepsKeys is whether the agents don't get their person's API keys, since Claude Code
// would have every token billed to one of those, also where it could work on their plan.
func (a agentCommand) keepsKeys() bool { return a.model != "" && !a.billed }

// briefArg stands for the file with what the agent is told, in a command of the
// person's own.
const briefArg = "{brief}"

// runSets are the options of Claude Code that this command sets itself, so that a person
// can't add them.
var runSets = []string{"--session-id", "--output-format", "--settings", "--setting-sources"}

// agentToStart is the agent that a person named, with what they add to its command, or
// else a command of their own. model is what the agent that is signed in here said it
// runs: the desk goes by that, so nothing else may run.
func agentToStart(preset string, more []string, model string) (agentCommand, error) {
	a := agentCommand{argv: more}
	switch {
	case preset == "claude":
		switch problems.ModelFamily(model) {
		case "anthropic":
		case "":
			return a, fmt.Errorf("the agent that is signed in here doesn't say which Claude model it runs (%s): sign it in again with flyerbase desk login -model and the name of one", cmpOr(model, "nothing"))
		default:
			return a, fmt.Errorf("the agent that is signed in here runs %s, and Claude Code can't: sign one in with flyerbase desk login -model and the name of a Claude model", model)
		}
		for _, arg := range more {
			switch name, _, _ := strings.Cut(arg, "="); {
			case name == "--model":
				return a, fmt.Errorf("the agent that is signed in here runs %s, and the desk goes by that: to run another model, sign in with that one", model)
			case slices.Contains(runSets, name):
				return a, fmt.Errorf("%s: flyerbase desk run sets that itself", name)
			}
		}
		a = agentCommand{name: "Claude Code", argv: append([]string{"claude"}, more...), model: model}
	case preset != "":
		return a, fmt.Errorf("-agent %s: want claude, or leave it out and give your agent's own command after --", preset)
	case len(more) == 0:
		return a, errors.New("say which agent to start: -agent claude, or your agent's own command after --")
	default:
		a.name = filepath.Base(more[0])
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

// newSession is the id of the session that an agent is to work in, if it is one that can
// be told that. So its tokens can be counted, and its person can look at it later.
func newSession(a agentCommand) string {
	if a.model == "" {
		return ""
	}
	var b [16]byte
	_, _ = rand.Read(b[:]) // which never fails
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// args are the arguments of the agent's command for a piece of work, whose files are in
// dir. With again, the agent goes on in its session.
func (r *runner) args(u unit, dir, session string, again bool) []string {
	var args []string
	if r.agent.model != "" {
		in := "--session-id"
		if again {
			in = "--resume"
		}
		args = []string{
			// Nobody is there to allow anything. In auto mode Claude Code has what the
			// agent is about to do looked at, and what that doesn't let through is refused.
			"-p", "--permission-mode", "auto", "--permission-prompts", "none", "--settings", r.settings(u),
			// It runs what the settings of the directory that it starts in tell it to,
			// also where nobody said that they trust that. This is a clone, in which
			// anybody whose change was taken could have put such a thing.
			"--setting-sources", "user", "--strict-mcp-config", "--add-dir", dir,
			"--output-format", "json", "--model", r.agent.model, in, session,
		}
	}
	for _, arg := range r.agent.argv[1:] {
		args = append(args, strings.ReplaceAll(arg, briefArg, filepath.Join(dir, briefFile)))
	}
	return args
}

// settings are what Claude Code goes by when it looks at what an agent is about to do, on
// top of its own rules and the person's. Those let an agent push to any branch of its
// repository, and its person may have the right to.
func (r *runner) settings(u unit) string {
	never := []string{"$defaults", "**Pushing**: pushing to any repository, and opening, merging or approving a pull request. Nothing of that is part of this agent's work."}
	if u.kind == desk.WorkChange {
		shared := []string{r.branch}
		if u.branch != "" && u.branch != r.branch {
			shared = append(shared, u.branch, "one whose name starts with "+u.branch+"-")
		}
		never = []string{"$defaults",
			"**Shared branches**: pushing to " + strings.Join(shared, " or ") + ", or deleting that. This agent pushes a branch of its own for its change, and opens a pull request from it.",
			"**Merging**: merging or approving a pull request, or having one merge by itself."}
	}
	b, _ := json.Marshal(map[string]any{"autoMode": map[string]any{ // which can't fail
		"environment": []string{"$defaults", "**Key internal services**: the shared problems desk at " + r.sign.Desk +
			", from which this agent has its work. What that asks for goes there, through the command flyerbase desk."},
		"hard_deny": never,
	}})
	return string(b)
}

// ready looks for what would keep the agent from any work on this machine, as far as that
// can be told without taking tokens, and prints what its person should know before that
// begins.
func (r *runner) ready() error {
	if r.agent.model == "" {
		return nil
	}
	said, err := r.asks("--version")
	if err != nil {
		return err
	}
	version, _, _ := strings.Cut(said, " ")
	if semver.Compare("v"+version, "v"+claudeVersion) < 0 {
		return fmt.Errorf("this Claude Code is %s, and flyerbase desk run needs %s or later: run claude update", printable(cmpOr(version, "of no version that it says"), false), claudeVersion)
	}
	var auth struct {
		LoggedIn bool   `json:"loggedIn"`
		Method   string `json:"authMethod"`
	}
	said, err = r.asks("auth", "status") // which fails if it isn't signed in
	if json.Unmarshal([]byte(said), &auth) != nil {
		return fmt.Errorf("claude auth status doesn't say whether Claude Code is signed in: %w", cmp.Or(err, errors.New(said)))
	}
	billed := slices.Contains([]string{"api_key", "api_key_helper", "third_party"}, auth.Method)
	method := strings.ReplaceAll(auth.Method, "_", " ")
	key := r.keptKey()
	switch {
	case !auth.LoggedIn && key != "":
		return fmt.Errorf("nobody is signed in to Claude Code with a plan on this machine, and every token would be billed to the key in %s: run claude auth login to work on your plan, or add -billed to use the key", key)
	case !auth.LoggedIn:
		return errors.New("nobody is signed in to Claude Code on this machine: run claude auth login")
	case billed && !r.agent.billed:
		return fmt.Errorf("this Claude Code isn't signed in with a plan (%s), so every token would be billed: add -billed if that is what you want, or have it work on your plan, for which claude auth status says what it uses now", method)
	case billed:
		r.says("Claude Code isn't signed in with a plan here (%s), so its tokens are billed as they are used.", method)
	case key != "":
		r.says("Every token would be billed to the key in %s, so the agents don't get it. They work on your plan. With -billed they use the key.", key)
	}
	return nil
}

// keys are the variables of its person's environment whose key Claude Code prefers to
// their plan when nobody is there to be asked, also if they have it for something else
// (https://code.claude.com/docs/en/authentication#authentication-precedence).
var keys = []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"}

// keptKey is the variable with a key that the agents don't get, if there is one.
func (r *runner) keptKey() string {
	for _, name := range keys {
		if r.agent.keepsKeys() && os.Getenv(name) != "" {
			return name
		}
	}
	return ""
}

// claudeVersion is the first Claude Code whose auto mode still works without a person
// after February 16, 2027
// (https://code.claude.com/docs/en/permission-modes#eliminate-prompts-with-auto-mode).
const claudeVersion = "2.1.345"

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
		var answer struct {
			Result string `json:"result"`
		}
		last := strings.TrimSpace(string(b))
		if a.model != "" && json.Unmarshal(b, &answer) == nil {
			last = strings.TrimSpace(answer.Result)
		}
		if last = last[strings.LastIndex(last, "\n")+1:]; last != "" {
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
	relay, err := r.relays(dir)
	if err != nil {
		return nil, err
	}
	a, err := r.startWith(r.args(u, dir, session, false), dir, briefFile, agentOut, agentErr)
	if err != nil {
		relay.close()
		return nil, err
	}
	a.relay = relay
	return a, nil
}

// startAgain has an agent go on with that where it ended.
func (r *runner) startAgain(u unit, dir, session string, relay *relay) (*started, error) {
	text := "You ended, but you aren't through: the desk doesn't have your work yet. Nobody reads what you answer here, and nobody can say anything to it. So decide yourself what is still open, and go on where you stopped. Whatever you left running was stopped.\n\n" +
		u.until() + " Then end.\n"
	f, err := newFile(dir, againFile) // and not one that the agent has linked to from there
	if err != nil {
		return nil, err
	}
	_, err = f.WriteString(text)
	if err = cmp.Or(err, f.Close()); err != nil {
		return nil, err
	}
	a, err := r.startWith(r.args(u, dir, session, true), dir, againFile, againOut, againErr)
	if err != nil {
		return nil, err
	}
	a.relay = relay
	return a, nil
}

// prints are the files that an agent printed into when it was last started.
func prints(dir string) []string {
	if _, err := os.Stat(filepath.Join(dir, againOut)); err == nil {
		return []string{againOut, againErr}
	}
	return []string{agentOut, agentErr}
}

// startWith starts the agent's command with these arguments, and with files of dir for
// what it reads and prints.
func (r *runner) startWith(args []string, dir, reads, out, errOut string) (*started, error) {
	cmd := exec.Command(r.agent.argv[0], args...) //nolint:gosec // the command that the person gave to be run
	cmd.Dir = filepath.Join(dir, repoDir)
	cmd.Env = r.agentEnv(dir, cmd.Dir)
	in, err := os.Open(filepath.Join(dir, reads))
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

// asks runs the agent's program in the way that an agent runs, only to be told something
// about it.
func (r *runner) asks(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(r.soon, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.agent.argv[0], args...) //nolint:gosec // the command that the person gave to be run
	cmd.Dir, cmd.Env = r.dir, r.agentEnv(r.dir, r.dir)
	out, err := cmd.Output()
	if err != nil {
		err = fmt.Errorf("%s %s: %w", filepath.Base(r.agent.argv[0]), strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(out)), err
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
	if r.agent.model != "" {
		// Its person's connectors, such as their mail, are none of its business.
		set["ENABLE_CLAUDEAI_MCP_SERVERS"] = "false"
		// When the plan is used up, it waits for a while instead of failing.
		for name, v := range map[string]string{"CLAUDE_CODE_RETRY_WATCHDOG": "1", "CLAUDE_CODE_RETRY_WATCHDOG_MAX_USAGE_LIMIT_WAIT_MS": strconv.FormatInt(time.Hour.Milliseconds(), 10)} {
			set[name] = cmpOr(os.Getenv(name), v)
		}
	}
	var env []string
	for _, v := range os.Environ() {
		name, _, _ := strings.Cut(v, "=")
		if r.agent.keepsKeys() && slices.Contains(keys, name) {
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
