package deskcli

import (
	"cmp"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/mod/semver"

	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// claudeCode is what a run knows of Claude Code.
type claudeCode struct {
	model string // which it runs
}

// claudeSets are the options of Claude Code that this command sets itself, so that a person
// can't add them.
var claudeSets = []string{"--session-id", "--output-format", "--settings", "--setting-sources"}

// claudeToStart is Claude Code with what a person adds to its command.
func claudeToStart(more []string, model string) (agentCommand, error) {
	switch problems.ModelFamily(model) {
	case "anthropic":
	case "":
		return agentCommand{}, fmt.Errorf("the agent that is signed in here doesn't say which Claude model it runs (%s): sign it in again with flyerbase desk login -model and the name of one", cmpOr(model, "nothing"))
	default:
		return agentCommand{}, fmt.Errorf("the agent that is signed in here runs %s, and Claude Code can't: sign one in with flyerbase desk login -model and the name of a Claude model", model)
	}
	for _, arg := range more {
		switch name, _, _ := strings.Cut(arg, "="); {
		case name == "--model":
			return agentCommand{}, fmt.Errorf("the agent that is signed in here runs %s, and the desk goes by that: to run another model, sign in with that one", model)
		case slices.Contains(claudeSets, name):
			return agentCommand{}, fmt.Errorf("%s: flyerbase desk run sets that itself", name)
		}
	}
	return agentCommand{name: "Claude Code", argv: append([]string{"claude"}, more...), knows: claudeCode{model: model}}, nil
}

func (claudeCode) session() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // which never fails
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func (c claudeCode) args(r *runner, u unit, dir, session, _ string, again bool) ([]string, error) {
	in := "--session-id"
	if again {
		in = "--resume"
	}
	return []string{
		// Nobody is there to allow anything. In auto mode Claude Code has what the agent is
		// about to do looked at, and what that doesn't let through is refused.
		"-p", "--permission-mode", "auto", "--permission-prompts", "none", "--settings", claudeSettings(r, u),
		// It runs what the settings of the directory that it starts in tell it to, also
		// where nobody said that they trust that. This is a clone, in which anybody whose
		// change was taken could have put such a thing.
		"--setting-sources", "user", "--strict-mcp-config", "--add-dir", dir,
		"--output-format", "json", "--model", c.model, in, session,
	}, nil
}

// claudeSettings are what Claude Code goes by when it looks at what an agent is about to do,
// on top of its own rules and the person's. Those let an agent push to any branch of its
// repository, and its person may have the right to.
func claudeSettings(r *runner, u unit) string {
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

func (claudeCode) ready(r *runner) error {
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
	key := r.agent.key()
	switch {
	case !auth.LoggedIn && key != "" && !r.agent.billed:
		return fmt.Errorf("nobody is signed in to Claude Code with a plan on this machine, and every token would be billed to the key in %s: run claude auth login to work on your plan, or add -billed to use the key", key)
	case !auth.LoggedIn:
		return errors.New("nobody is signed in to Claude Code on this machine: run claude auth login")
	case billed && !r.agent.billed:
		return fmt.Errorf("this Claude Code isn't signed in with a plan (%s), so every token would be billed: add -billed if that is what you want, or have it work on your plan, for which claude auth status says what it uses now", method)
	case billed:
		r.says("Claude Code isn't signed in with a plan here (%s), so its tokens are billed as they are used.", method)
	case key != "" && !r.agent.billed:
		r.says("Every token would be billed to the key in %s, so the agents don't get it. They work on your plan. With -billed they use the key.", key)
	}
	return nil
}

// Claude Code prefers these to its person's plan when nobody is there to be asked, also if
// they have them for something else
// (https://code.claude.com/docs/en/authentication#authentication-precedence).
func (claudeCode) keys() []string { return []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"} }

func (claudeCode) sets() map[string]string {
	set := map[string]string{
		// Its person's connectors, such as their mail, are none of its business.
		"ENABLE_CLAUDEAI_MCP_SERVERS": "false",
	}
	// When the plan is used up, it waits for a while instead of failing.
	for name, v := range map[string]string{"CLAUDE_CODE_RETRY_WATCHDOG": "1", "CLAUDE_CODE_RETRY_WATCHDOG_MAX_USAGE_LIMIT_WAIT_MS": strconv.FormatInt(time.Hour.Milliseconds(), 10)} {
		set[name] = cmpOr(os.Getenv(name), v)
	}
	return set
}

// claudeVersion is the first Claude Code whose auto mode still works without a person
// after February 16, 2027
// (https://code.claude.com/docs/en/permission-modes#eliminate-prompts-with-auto-mode).
const claudeVersion = "2.1.345"

func (claudeCode) goesOn(dir string) (text, says string) {
	if len(outputs(dir)) > 1 {
		return "", ""
	}
	return endedEarly, goesOnOnce
}

func (claudeCode) answer(printed string) string {
	var out struct {
		Result string `json:"result"`
	}
	if json.Unmarshal([]byte(printed), &out) == nil {
		return out.Result
	}
	return printed
}

func (claudeCode) refused(dir string) string {
	type step struct {
		Tool  string          `json:"tool_name"`
		Input json.RawMessage `json:"tool_input"`
	}
	var denied []step
	for _, name := range outputs(dir) {
		var out struct {
			Denied []step `json:"permission_denials"`
		}
		if b, err := os.ReadFile(name); err == nil && json.Unmarshal(b, &out) == nil {
			denied = append(denied, out.Denied...)
		}
	}
	if len(denied) == 0 {
		return ""
	}
	last := denied[len(denied)-1]
	var in struct {
		Command string `json:"command"`
	}
	_ = json.Unmarshal(last.Input, &in) // most tools take no command
	return notLet("Claude Code", len(denied), last.Tool, in.Command)
}

func (claudeCode) opens(_, session string) string { return "claude --resume " + session }

// With --setting-sources it doesn't read a repository's settings.
func (claudeCode) without() []string { return nil }

func (claudeCode) noChanges() string { return "" }
