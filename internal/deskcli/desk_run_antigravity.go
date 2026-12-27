package deskcli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/mod/semver"

	"github.com/ns-consult/flyerbase/internal/antigravity"
	"github.com/ns-consult/flyerbase/internal/problems"
)

// antigravityCLI is what a run knows of Google's Antigravity CLI
// (https://antigravity.google/docs/cli/headless).
type antigravityCLI struct {
	model string // which it runs
}

// antigravitySets are its options that this command sets itself, so that a person can't add
// them. It takes each with one dash, too.
var antigravitySets = []string{"p", "print", "prompt", "input-format", "output-format", "settings", "c", "continue", "conversation"}

// antigravityToStart is the Antigravity CLI with what a person adds to its command.
func antigravityToStart(more []string, model string) (agentCommand, error) {
	if problems.ModelFamily(model) == "" {
		return agentCommand{}, fmt.Errorf("the agent that is signed in here doesn't say which model it runs (%s): sign it in again with flyerbase desk login -model and one that agy models lists", cmpOr(model, "nothing"))
	}
	for _, arg := range more {
		name, _, _ := strings.Cut(arg, "=")
		option := strings.TrimLeft(name, "-")
		switch {
		case option == name:
		case option == "model":
			return agentCommand{}, fmt.Errorf("the agent that is signed in here runs %s, and the desk goes by that: to run another model, sign in with that one", model)
		case slices.Contains(antigravitySets, option):
			return agentCommand{}, fmt.Errorf("%s: flyerbase desk run sets that itself", name)
		}
	}
	return agentCommand{name: "Antigravity", argv: append([]string{"agy"}, more...), knows: antigravityCLI{model: model}}, nil
}

// antigravityVersion is the first one that this was tried with.
const antigravityVersion = "1.6.4"

func (a antigravityCLI) ready(r *runner) error {
	version, err := r.asks("--version")
	if err != nil {
		return err
	}
	if semver.Compare("v"+version, "v"+antigravityVersion) < 0 {
		return fmt.Errorf("this Antigravity CLI is %s, and flyerbase desk run needs %s or later: run agy update", printable(cmpOr(version, "of no version that it says"), false), antigravityVersion)
	}
	if _, err := a.asks(r, "login", "--status"); err != nil {
		switch key := r.agent.key(); {
		case key == "":
			return errors.New("nobody is signed in to Antigravity on this machine: run agy login")
		case r.agent.billed:
			return fmt.Errorf("nobody is signed in to Antigravity on this machine, and it can't use %s: %w", key, err)
		default:
			return fmt.Errorf("nobody is signed in to Antigravity with a plan on this machine, and with %s every token would be billed: run agy login to work on your plan, or add -billed to use that", key)
		}
	}
	said, err := a.gets(r, "models")
	if err != nil {
		return err
	}
	if models := strings.Fields(said); !slices.Contains(models, a.model) {
		return fmt.Errorf("the agent that is signed in here runs %s, and Antigravity has no such model for you: sign it in again with flyerbase desk login -model and one that agy models lists", a.model)
	}
	return a.onPlan(r)
}

// onPlan makes sure that the agents work on a plan, unless their person lets every token be
// billed. Antigravity says how much is left of a plan, and nothing of the kind where the
// tokens are billed (https://antigravity.google/docs/plans/).
func (a antigravityCLI) onPlan(r *runner) error {
	said, err := a.gets(r, "usage", "--json")
	var usage struct {
		Command struct {
			Data struct {
				Groups []struct {
					Buckets []json.RawMessage `json:"buckets"`
				} `json:"groups"`
			} `json:"data"`
		} `json:"command"`
	}
	if err == nil && json.Unmarshal([]byte(said), &usage) != nil {
		err = errors.New(inShort(said))
	}
	plan := false
	for _, g := range usage.Command.Data.Groups {
		plan = plan || len(g.Buckets) > 0
	}
	switch {
	case plan:
	case r.agent.billed:
		r.says("Antigravity doesn't work on a plan here, so its tokens are billed as they are used.")
	case err != nil:
		return fmt.Errorf("agy usage doesn't say whether Antigravity works on a plan, and without one every token would be billed: %w", err)
	default:
		return errors.New("this Antigravity doesn't work on a plan, by what agy usage says, so every token would be billed: add -billed if that is what you want")
	}
	return nil
}

// asks has Antigravity say something about itself, with the settings that count for who pays.
func (antigravityCLI) asks(r *runner, args ...string) (string, error) {
	pays, err := json.Marshal(antigravityPays(r))
	if err != nil {
		return "", err
	}
	return r.asksWith([]string{"--settings", string(pays)}, args...)
}

// gets has it say something that it gets from Google first, and asks again for a few minutes
// if that doesn't work, since nobody may be there who could start all of this once more.
func (a antigravityCLI) gets(r *runner, args ...string) (string, error) {
	for n := 1; ; n++ {
		said, err := a.asks(r, args...)
		if err == nil || exitStatus(err) == antigravityHasNone || n == antigravityTries || r.asksAgain("Antigravity", err) != nil {
			return said, err
		}
	}
}

// antigravityTries is how often it is asked for one thing.
const antigravityTries = 5

// antigravityHasNone is the exit status with which it says that there is nothing of the kind
// for its person, such as the usage of a plan where a key is billed.
const antigravityHasNone = 2

// antigravityPays has it work on its person's plan alone, whatever their own settings say,
// unless they let every token be billed.
func antigravityPays(r *runner) map[string]any {
	if r.agent.billed {
		return map[string]any{}
	}
	return map[string]any{"useG1Credits": false, "modelProvider": ""}
}

// The first one counts only with a setting, which the agents don't have either
// (https://antigravity.google/docs/cli/install).
func (antigravityCLI) keys() []string { return []string{"GEMINI_API_KEY", "AGY_ADC_AUTH"} }

func (antigravityCLI) sets() map[string]string {
	return map[string]string{"AGY_CLI_DISABLE_AUTO_UPDATE": "true"} // while an agent is at work
}

// It makes up the id of an agent's session itself, and prints that.
func (antigravityCLI) session() string { return "" }

func (antigravityCLI) without() []string { return antigravityDirs }

// noChanges: what its agents run can't write to a clone's .git.
func (antigravityCLI) noChanges() string {
	return "its sandbox doesn't let an agent commit or push"
}

// antigravityDirs are the directories of a workspace from which it loads hooks, tool servers
// and the like by itself (https://antigravity.google/docs/customization-discovery).
var antigravityDirs = []string{".agents", ".agent", "_agents", "_agent", ".gemini"}

func (a antigravityCLI) args(r *runner, _ unit, dir, _, text string, again bool) ([]string, error) {
	// Anybody whose change was taken could have put such a directory into the repository. The
	// clone was made without them, but an agent can have made one since.
	repo := filepath.Join(dir, repoDir)
	if at, err := os.Lstat(repo); err != nil || !at.IsDir() {
		return nil, fmt.Errorf("the clone isn't at %s any more", repo)
	}
	for _, in := range []string{dir, repo} {
		for _, name := range antigravityDirs {
			at := filepath.Join(in, name)
			if _, err := os.Lstat(at); !errors.Is(err, fs.ErrNotExist) {
				return nil, fmt.Errorf("there is a %s now, from which Antigravity would load hooks and tool servers", at)
			}
		}
	}
	settings, err := antigravitySettings(r, dir)
	if err != nil {
		return nil, err
	}
	args := []string{
		"--mode", "accept-edits", "--settings", settings, "--add-dir", dir, "--no-server",
		"--output-format", "stream-json", "--model", a.model,
	}
	if again {
		return append(args, "--conversation", antigravityIn(dir).Conversation, "-p", text), nil
	}
	// It is too long for an argument.
	return append(args, "-p", "Read "+filepath.Join(dir, briefFile)+" and do what it says. "+inSandbox(dir)), nil
}

// inSandbox is what an agent has to know of the sandbox that its commands run in.
func inSandbox(dir string) string {
	return "Your commands run in a sandbox: it has no network, and they can write to " + dir + " and to temporary directories only. " +
		"The command flyerbase desk works in there. A test that starts a server of its own on 127.0.0.1 can fail in there whatever the code does. Don't ask to run it outside of the sandbox: see with go vet that the code builds, and leave that test to the checker. " +
		"Nobody is here to allow anything: what can't run by itself is refused, and then you find another way."
}

// antigravitySettings are what Antigravity goes by for one agent, in place of what its
// person's settings say of the same things. Commands run in its sandbox and need nobody's
// yes there. Any other command needs one, and nobody is there to give it: in this mode no
// model gives it either, as it may in auto mode. An agent reads what strangers wrote.
func antigravitySettings(r *runner, dir string) (string, error) {
	// A list of rules takes the place of theirs, which has to hold as well.
	var theirs struct {
		Permissions struct {
			Allow []string `json:"allow"`
			Deny  []string `json:"deny"`
		} `json:"permissions"`
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	path := filepath.Join(home, ".gemini", "antigravity-cli", "settings.json")
	b, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(b, &theirs)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("what your settings of Antigravity allow and deny can't be read: %s: %w", path, err)
	}
	allow := slices.Concat(theirs.Permissions.Allow, []string{
		"write_file(" + dir + ")", "write_file(" + filepath.Join(dir, repoDir) + ")", "read_file(" + r.path + ")",
	})
	if self, err := filepath.EvalSymlinks(r.self); err == nil && filepath.Dir(self) != r.path {
		allow = append(allow, "read_file("+filepath.Dir(self)+")")
	}
	set := antigravityPays(r)
	maps.Copy(set, map[string]any{
		"toolPermission": "proceed-in-sandbox", "enableTerminalSandbox": true, "allowNonWorkspaceAccess": false,
		"permissions": map[string]any{
			"allow": allow, "deny": slices.Concat(theirs.Permissions.Deny, []string{"command(git push)", "command(gh)"}),
		},
	})
	b, err = json.Marshal(set)
	return string(b), err
}

// antigravityRuns is what it printed about the agent in this directory, each time that it
// was started.
func antigravityRuns(dir string) []antigravity.Run {
	var runs []antigravity.Run
	for _, name := range outputs(dir) {
		var run antigravity.Run
		if f, err := os.Open(name); err == nil {
			run, _ = antigravity.Read(f) // or as far as it can be read
			_ = f.Close()
		}
		runs = append(runs, run)
	}
	return runs
}

// antigravityIn is all of that in one.
func antigravityIn(dir string) antigravity.Run {
	var all antigravity.Run
	for _, run := range antigravityRuns(dir) {
		run.Conversation = cmpOr(run.Conversation, all.Conversation)
		run.Refused = append(all.Refused, run.Refused...)
		all = run
	}
	return all
}

// maxRefused is how often an agent goes on after a step that needed somebody's yes.
const maxRefused = 5

// Antigravity ends an agent over a step that needs somebody's yes. That is no reason for the
// agent to stop, so it goes on without that.
func (antigravityCLI) goesOn(dir string) (text, says string) {
	runs, refused := antigravityRuns(dir), 0
	for _, run := range runs {
		if run.Stopped {
			refused++
		}
	}
	switch last := antigravityIn(dir); {
	case last.Conversation == "":
		return "", ""
	case last.Stopped && refused <= maxRefused:
		return "That last step needed a person's yes. Nobody is here to give one, so it was refused, and it will be again. " +
			"Do without it, or find another way that works inside the sandbox, and go on with your work.", "Antigravity ended the agent over a step that needs somebody's yes, so it goes on without that."
	case !last.Stopped && len(runs)-refused <= 1:
		return endedEarly, goesOnOnce
	}
	return "", ""
}

func (antigravityCLI) answer(printed string) string {
	run, err := antigravity.Read(strings.NewReader(printed))
	if err != nil || run.Conversation == "" && run.Failed == "" { // which isn't what it prints there
		return printed
	}
	why, _, _ := strings.Cut(run.Failed, "\n")
	return cmpOr(why, run.Said)
}

func (antigravityCLI) refused(dir string) string {
	all := antigravityIn(dir).Refused
	if len(all) == 0 {
		return ""
	}
	last := all[len(all)-1]
	return notLet("Antigravity", len(all), last.Tool, last.Command)
}

func (antigravityCLI) opens(dir, _ string) string {
	if id := antigravityIn(dir).Conversation; id != "" {
		return "agy --conversation " + printable(id, false)
	}
	return ""
}
