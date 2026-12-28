package deskcli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// agyIs is what a stand-in for the Antigravity CLI says of itself. What is empty is as it
// should be.
type agyIs struct {
	version, models, usage string
	signedOut              bool
	// noUsage is why it says nothing about its usage. away is how often it can't say which
	// models there are.
	noUsage string
	away    int
}

// What agy usage --json prints (tried on 2026-12-26), with less in it.
const (
	agyOnAPlan = `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-weekly","window":"weekly","remaining_fraction":0.99}]}]}}}`
	agyBilled  = `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[]}}}`
)

// antigravity has a stand-in for the Antigravity CLI on this machine, which does the first
// of these in a shell when it is started, the next one when that is to go on, and so on. It
// returns where its person's settings are.
func (w *deskWorld) antigravity(is agyIs, does ...string) (settings string) {
	w.t.Helper()
	signedIn := `echo 'Signed in as somebody.'; exit`
	if is.signedOut {
		signedIn = `echo "Error: not signed in; run 'antigravity login' to sign in" >&2; exit 1`
	}
	usage := `echo '` + cmpOr(is.usage, agyOnAPlan) + `'; exit`
	if is.noUsage != "" {
		usage = `echo 'error: ` + is.noUsage + `' >&2; exit 2`
	}
	var cases strings.Builder
	for i, d := range does {
		fmt.Fprintf(&cases, "%d)\n%s\n;;\n", i, d)
	}
	w.program("agy", fmt.Sprintf(`set=; if [ "$1" = --settings ]; then set=$2; shift 2; fi
case "$1" in
--version) echo '%s'; exit ;;
login|models|usage) echo "$* $set" >> "$HOME/asked" ;;
esac
case "$1" in
login) %s ;;
models)
echo 'Fetching available models...' >&2
if [ $(grep -c ^models "$HOME/asked") -le %d ]; then echo 'Error: the service is away' >&2; exit 1; fi
printf '%s'; exit ;;
usage) %s ;;
esac
echo '{"event":"init","conversation_id":"c-1","init":{"permission_mode":"proceed-in-sandbox"}}'
`, cmpOr(is.version, "1.6.4"), signedIn, is.away, cmpOr(is.models, `gemini-4-neon-high\tGemini 4 Neon (High)\ngemini-4-neon-low\tGemini 4 Neon (Low)\n`), usage)+
		isTried(step(1, 500))+`n=0; while [ -e ../args-$n ]; do n=$((n+1)); done
printf '%s\0' "$@" > ../args-$n
env > ../env-$n
case $n in
`+cases.String()+"esac")
	home := w.t.TempDir()
	w.t.Setenv("HOME", home)
	settings = filepath.Join(home, ".gemini", "antigravity-cli", "settings.json")
	if err := os.MkdirAll(filepath.Dir(settings), 0o700); err != nil {
		w.t.Fatal(err)
	}
	return settings
}

// asks has the stand-in end as Antigravity does over a step that needs somebody's yes.
func asks(command string) string {
	return `echo '{"event":"step_update","step_update":{"conversation_id":"c-1","step_index":7,"state":"DONE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"` + command + `"}}}}'
echo '{"event":"result","result":{"conversation_id":"c-1","status":"SUCCESS","response":"","denied_actions":[{"action":"unsandboxed","display_name":"Bash"}]}}'`
}

// reads has it get through with the change that it is to read.
const reads = "flyerbase desk read -problem pilot -handin t1-7 -text Fine"

// With -agent antigravity, Google's Antigravity CLI does each piece of work, with the model
// that the desk goes by. Its commands stay in its sandbox, no hooks or tool servers that the
// repository brings are loaded, and only its person's plan pays. The board gets the tokens
// that each piece took.
func TestDeskRunAgentAntigravity(t *testing.T) {
	w := newDeskWorld(t)
	w.login("-model", "gemini-4-neon-high")
	app := w.app()
	brings := map[string]string{"AGENTS.md": "Be kind.\n", "docs/.agents/hooks.json": "{}\n"}
	for _, name := range antigravityDirs {
		brings[name+"/hooks.json"] = "{}\n"
	}
	for name, text := range brings {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(app, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(app, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	w.git("-C", app, "add", "-A")
	for _, args := range w.commit(app, "What an agent is to know") {
		w.git(args...)
	}
	settings := w.antigravity(agyIs{}, "git ls-files -o -m -d > ../changed; git status --short >> ../changed; find . -path ./.git -prune -o -type f -print | sort > ../files\n"+step(3, 2000)+reads+"\n"+step(5, 34))
	if err := os.WriteFile(settings, []byte(`{"modelProvider":"gemini","useG1Credits":true,"permissions":{"allow":["command(npm test)"],"ask":["command(curl)"],"deny":["read_file(.env)"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GEMINI_API_KEY", "for something else")
	t.Setenv("AGY_ADC_AUTH", "for something else")
	w.work = func(int) (string, error) { return desk.WorkRead, nil }
	m := w.runs("-agent", "antigravity", "-pieces", "1", "-tokens", "10000", "--", "--effort", "high")
	m.saysThat("Cloning https://github.com/acme/app.",
		"This takes no changes to make: Antigravity makes none so far, since its sandbox doesn't let an agent commit or push.",
		"At work on problem pilot as claude-code, with Antigravity, in DIR. Ctrl-C stops this once the agent is through with what it is at, and a second one at once.")
	dir := m.begins()
	m.saysThat("The agent is through (under a minute, 2,034 tokens; 2,534 of 10,000 by now).")
	if err := m.ends(); err != nil {
		t.Fatal(err)
	}
	files := tree(t, dir)
	args := strings.Split(strings.TrimSuffix(files["args-0"], "\x00"), "\x00")
	given := args[slices.Index(args, "--settings")+1]
	if want := []string{"--mode", "accept-edits", "--settings", given, "--add-dir", dir, "--no-server", "--output-format", "stream-json", "--model", "gemini-4-neon-high",
		"-p", "Read " + dir + "/brief.md and do what it says. Your commands run in a sandbox: it has no network, and they can write to " + dir + " and to temporary directories only. " +
			"The command flyerbase desk works in there. A test that starts a server of its own on 127.0.0.1 can fail in there whatever the code does. Don't ask to run it outside of the sandbox: see with go vet that the code builds, and leave that test to the checker. " +
			"Nobody is here to allow anything: what can't run by itself is refused, and then you find another way.",
		"--effort", "high"}; !slices.Equal(args, want) {
		t.Errorf("started with\n%q\nwant\n%q", args, want)
	}
	flyerbase, err := program()
	if err != nil {
		t.Fatal(err)
	}
	if flyerbase, err = filepath.EvalSymlinks(flyerbase); err != nil {
		t.Fatal(err)
	}
	var got any
	if err := json.Unmarshal([]byte(given), &got); err != nil {
		t.Fatal(err)
	}
	if want := any(map[string]any{
		"toolPermission": "proceed-in-sandbox", "enableTerminalSandbox": true, "allowNonWorkspaceAccess": false, "useG1Credits": false, "modelProvider": "",
		"permissions": map[string]any{
			"allow": []any{"command(npm test)", "write_file(" + dir + ")", "write_file(" + dir + "/repo)", "read_file(" + m.dir + "/bin)", "read_file(" + filepath.Dir(flyerbase) + ")"},
			"deny":  []any{"read_file(.env)", "command(git push)", "command(gh)"},
		}}); !reflect.DeepEqual(got, want) {
		t.Errorf("its settings are\n%v\nwant\n%v", got, want)
	}
	if env := files["env-0"]; strings.Contains(env, "for something else") || !strings.Contains(env, "\nAGY_CLI_DISABLE_AUTO_UPDATE=true\n") {
		t.Errorf("its environment is\n%s", env)
	}
	const plan = `{"modelProvider":"","useG1Credits":false}`
	if asked, err := os.ReadFile(filepath.Join(filepath.Dir(settings), "..", "..", "asked")); err != nil || string(asked) != "login --status "+plan+"\nmodels "+plan+"\nusage --json "+plan+"\n" {
		t.Errorf("before that it was asked, %v\n%s", err, asked)
	}
	if files["changed"] != "" || files["files"] != "./AGENTS.md\n./docs/.agents/hooks.json\n" {
		t.Errorf("its clone has\n%sand by git's word it changed\n%s", files["files"], files["changed"])
	}
	if w.asked(desk.ToolWorkNext, desk.WorkIn{Problem: "pilot", Files: true, Kinds: []string{desk.WorkJudge, desk.WorkAttack, desk.WorkSplit, desk.WorkRead, desk.WorkTests, desk.WorkIdea}, Until: w.clock().Add(24 * time.Hour)}) != 1 ||
		w.asked(desk.ToolRead, desk.ReadIn{Problem: "pilot", Handin: "t1-7", Says: "Fine", Tokens: 2000}) != 1 {
		t.Errorf("the desk got %+v", w.calls)
	}
}

// Antigravity ends an agent over a step that needs somebody's yes. The agent then goes on
// without that, a few times. When it ends by itself before it is through, it goes on once.
func TestDeskRunAntigravityGoesOn(t *testing.T) {
	const refusedOne = "Antigravity ended the agent over a step that needs somebody's yes, so it goes on without that."
	const toldRefused = "That last step needed a person's yes. Nobody is here to give one, so it was refused, and it will be again. " +
		"Do without it, or find another way that works inside the sandbox, and go on with your work."
	stops, ends := asks("curl https://example.com"), `echo '{"event":"result","result":{"conversation_id":"c-1","status":"SUCCESS","response":"Shall I go on?"}}'`
	notThrough := func(refused int, in string) string {
		s := ""
		if refused == 1 {
			s = " Antigravity didn't let it take 1 step, the last one run_command curl https://example.com."
		} else if refused > 1 {
			s = fmt.Sprintf(" Antigravity didn't let it take %d steps, the last one run_command curl https://example.com.", refused)
		}
		return "ELSEWHERE" + s + " What it said is there, in " + in + ".out and " + in + ".err, and its session opens with agy --conversation c-1 in repo."
	}
	for name, c := range map[string]struct {
		does []string // each time that it is started
		says []string
		told []string // when it goes on
	}{
		"a refused step":     {does: []string{stops, reads}, says: []string{refusedOne}, told: []string{toldRefused}},
		"it only stopped":    {does: []string{ends, reads}, says: []string{goesOn}, told: []string{endedEarly}},
		"it only stops":      {does: []string{ends, ends, reads}, says: []string{goesOn, notThrough(0, "again")}, told: []string{endedEarly}},
		"both, one by one":   {does: []string{ends, stops, stops, reads}, says: []string{goesOn, refusedOne, refusedOne}, told: []string{endedEarly, toldRefused, toldRefused}},
		"both, and no more":  {does: []string{stops, ends, stops, ends, reads}, says: []string{refusedOne, goesOn, refusedOne, notThrough(2, "again-3")}, told: []string{toldRefused, endedEarly, toldRefused}},
		"five refused steps": {does: []string{stops, stops, stops, stops, stops, reads}, says: slices.Repeat([]string{refusedOne}, 5), told: slices.Repeat([]string{toldRefused}, 5)},
		"six of them": {does: []string{stops, stops, stops, stops, stops, stops, reads},
			says: append(slices.Repeat([]string{refusedOne}, 5), notThrough(6, "again-5")), told: slices.Repeat([]string{toldRefused}, 5)},
		"through, with a refused step after that": {does: []string{reads + "\n" + stops, reads}},
	} {
		t.Run(name, func(t *testing.T) {
			w := newDeskWorld(t)
			w.login("-model", "gemini-4-neon-high")
			w.app()
			does := slices.Clone(c.does)
			for i := range does { // whose steps go on counting in the same conversation
				does[i] = "cat > ../told-$n\n" + step(10*(i+1), 100) + does[i]
			}
			w.antigravity(agyIs{}, does...)
			w.work = func(int) (string, error) { return desk.WorkRead, nil }
			m := w.runs("-agent", "antigravity", "-pieces", "1")
			dir := m.begins()
			starts := len(c.told) + 1
			through := fmt.Sprintf("under a minute, %d tokens", 100*starts)
			for _, want := range c.says {
				if rest, left := strings.CutPrefix(want, "ELSEWHERE"); left {
					want = "The agent ended before it was through (" + through + "). " + m.elsewhere(15*time.Minute) + rest
				}
				m.saysThat(want)
			}
			if last := c.does[starts-1]; strings.HasPrefix(last, reads) {
				m.saysThat("The agent is through (" + through + ").")
			}
			if err := m.ends(); err != nil {
				t.Error(err)
			}
			files := tree(t, dir)
			if _, more := files[fmt.Sprintf("args-%d", starts)]; more {
				t.Errorf("it was started more than %d times", starts)
			}
			for i, told := range c.told {
				told += "\n\nYou are through once you have said what you found. If you can't do that, end without it, and another agent gets the work. Then end.\n"
				args := strings.Split(strings.TrimSuffix(files[fmt.Sprintf("args-%d", i+1)], "\x00"), "\x00")
				if at := slices.Index(args, "--conversation"); at < 0 || !slices.Equal(args[at:], []string{"--conversation", "c-1", "-p", told}) || files[fmt.Sprintf("told-%d", i+1)] != told {
					t.Errorf("at start %d it goes on with\n%q\nand is told\n%s\nwant\n%s", i+2, args, files[fmt.Sprintf("told-%d", i+1)], told)
				}
			}
			if n := w.count(desk.ToolRead); n != strings.Count(strings.Join(c.does[:starts], ""), reads) {
				t.Errorf("the desk got %d readings", n)
			}
		})
	}
}

// Before it goes on, too, nothing may be there that Antigravity would load by itself: the
// agent could have put that there.
func TestDeskRunAntigravityRunsNothingElse(t *testing.T) {
	does := map[string]string{ // which each leave something at that place
		"the clone, moved": "mv ../repo ../moved; ln -s moved ../repo",
		"a file":           "echo > .agents", "a link to nowhere": "ln -s nowhere .agents",
	}
	at := map[string]string{"the clone, moved": "", "a file": "repo/.agents", "a link to nowhere": "repo/.agents"}
	for _, name := range antigravityDirs {
		does[name+" in the clone"], at[name+" in the clone"] = "mkdir "+name, "repo/"+name
		does[name+" beside it"], at[name+" beside it"] = "mkdir ../"+name, name
	}
	for name := range does {
		t.Run(name, func(t *testing.T) {
			w := newDeskWorld(t)
			w.login("-model", "gemini-4-neon-high")
			w.app()
			w.antigravity(agyIs{}, does[name]+"\n"+asks("make"), "exit 0")
			w.work = func(int) (string, error) { return desk.WorkRead, nil }
			m := w.runs("-agent", "antigravity", "-pieces", "1")
			dir := m.begins()
			in := "DIR/work/" + filepath.Base(dir)
			want := "The agent can't go on: there is a " + in + "/" + at[name] + " now, from which Antigravity would load hooks and tool servers"
			if at[name] == "" {
				want = "The agent can't go on: the clone isn't at " + in + "/repo any more"
			}
			m.saysThat(want, "The agent ended before it was through (under a minute). "+m.elsewhere(15*time.Minute)+
				" Antigravity didn't let it take 1 step, the last one run_command make. What it said is there, in agent.out and agent.err, and its session opens with agy --conversation c-1 in repo.")
			if err := m.ends(); err != nil {
				t.Error(err)
			}
			if _, err := os.Stat(filepath.Join(dir, "args-1")); err == nil {
				t.Error("it was started again")
			}
		})
	}
}

// What keeps Antigravity from any work on this machine is said before the desk gives some.
// It works on its person's plan alone, unless they let it have every token billed.
func TestDeskRunAntigravityCannot(t *testing.T) {
	const noModel = "the agent that is signed in here runs gemini-9, and Antigravity has no such model for you: sign it in again with flyerbase desk login -model and one that agy models lists"
	const isBilled = "this Antigravity doesn't work on a plan, by what agy usage says, so every token would be billed: add -billed if that is what you want"
	const isBilledNow = "Antigravity doesn't work on a plan here, so its tokens are billed as they are used."
	const noWord = "agy usage doesn't say whether Antigravity works on a plan, and without one every token would be billed: "
	for name, c := range map[string]struct {
		is          agyIs
		model, key  string
		settings    string
		flags, args []string
		says, want  string
	}{
		"too old":                     {is: agyIs{version: "1.6.3"}, want: "this Antigravity CLI is 1.6.3, and flyerbase desk run needs 1.6.4 or later: run agy update"},
		"of no version":               {is: agyIs{version: " "}, want: "this Antigravity CLI is of no version that it says, and flyerbase desk run needs 1.6.4 or later: run agy update"},
		"newer":                       {is: agyIs{version: "1.10.0"}},
		"signed out":                  {is: agyIs{signedOut: true}, want: "nobody is signed in to Antigravity on this machine: run agy login"},
		"signed out, billed":          {is: agyIs{signedOut: true}, flags: []string{"-billed"}, want: "nobody is signed in to Antigravity on this machine: run agy login"},
		"with a key it can't use":     {is: agyIs{signedOut: true}, key: "AGY_ADC_AUTH", flags: []string{"-billed"}, want: "nobody is signed in to Antigravity on this machine, and it can't use AGY_ADC_AUTH: agy login --status: exit status 1: Error: not signed in; run 'antigravity login' to sign in"},
		"signed out, with a key":      {is: agyIs{signedOut: true}, key: "GEMINI_API_KEY", want: "nobody is signed in to Antigravity with a plan on this machine, and with GEMINI_API_KEY every token would be billed: run agy login to work on your plan, or add -billed to use that"},
		"signed out, with a cloud's":  {is: agyIs{signedOut: true}, key: "AGY_ADC_AUTH", want: "nobody is signed in to Antigravity with a plan on this machine, and with AGY_ADC_AUTH every token would be billed: run agy login to work on your plan, or add -billed to use that"},
		"a key, billed":               {is: agyIs{noUsage: "usage is not available with a Gemini API key"}, key: "GEMINI_API_KEY", flags: []string{"-billed"}, says: isBilledNow},
		"without this model":          {model: "gemini-9", want: noModel},
		"which it only begins like":   {is: agyIs{models: `gemini-9-high\tGemini 9 (High)\n`}, model: "gemini-9", want: noModel},
		"one of its Claude models":    {is: agyIs{models: `claude-opus-5\tClaude Opus 5\n`}, model: "claude-opus-5"},
		"says nothing of its plan":    {is: agyIs{usage: "Hello."}, want: noWord + "Hello."},
		"has no usage":                {is: agyIs{noUsage: "usage is not available for this account"}, want: noWord + "agy usage --json: exit status 2: error: usage is not available for this account"},
		"not on a plan":               {is: agyIs{usage: agyBilled}, want: isBilled},
		"nor by an empty group":       {is: agyIs{usage: `{"command":{"data":{"groups":[{"name":"Gemini Models"}]}}}`}, want: isBilled},
		"not on a plan, billed":       {is: agyIs{usage: agyBilled}, flags: []string{"-billed"}, says: isBilledNow},
		"billed, with a plan":         {flags: []string{"-billed"}},
		"no model":                    {model: "none", want: "the agent that is signed in here doesn't say which model it runs (undeclared): sign it in again with flyerbase desk login -model and one that agy models lists"},
		"told a model":                {args: []string{"--model", "gemini-4-neon-low"}, want: "the agent that is signed in here runs gemini-4-neon-high, and the desk goes by that: to run another model, sign in with that one"},
		"told one with one dash":      {args: []string{"--effort", "high", "-model=gemini-4-neon-low"}, want: "the agent that is signed in here runs gemini-4-neon-high, and the desk goes by that: to run another model, sign in with that one"},
		"told settings":               {args: []string{"--settings", "{}"}, want: "--settings: flyerbase desk run sets that itself"},
		"told a prompt":               {args: []string{"-p", "Hello"}, want: "-p: flyerbase desk run sets that itself"},
		"told a format":               {args: []string{"--output-format=json"}, want: "--output-format: flyerbase desk run sets that itself"},
		"told a conversation":         {args: []string{"--conversation", "c-0"}, want: "--conversation: flyerbase desk run sets that itself"},
		"for changes":                 {flags: []string{"-only", "read,change"}, want: "-only read,change: Antigravity makes no changes so far, since its sandbox doesn't let an agent commit or push"},
		"only for others":             {flags: []string{"-only", "read"}},
		"settings that can't be read": {settings: "{", want: "no agent can work here"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newDeskWorld(t)
			switch model := cmpOr(c.model, "gemini-4-neon-high"); model {
			case "none":
				w.login()
			default:
				w.login("-model", model)
			}
			w.app()
			settings := w.antigravity(c.is, "exit 0", "exit 0")
			if c.settings != "" {
				if err := os.WriteFile(settings, []byte(c.settings), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			for _, name := range []string{"GEMINI_API_KEY", "AGY_ADC_AUTH"} { // which this machine may have
				t.Setenv(name, "")
			}
			if c.key != "" {
				t.Setenv(c.key, "secret")
			}
			w.work = func(int) (string, error) { return desk.WorkRead, nil }
			m := w.runs(slices.Concat([]string{"-agent", "antigravity", "-pieces", "1"}, c.flags, []string{"--"}, c.args)...)
			if c.settings != "" { // which could be mended at any time
				for got := ""; !strings.HasPrefix(got, "The agent can't work now."); got = m.says() {
					if strings.Contains(got, "is at work") {
						t.Fatal(got)
					}
				}
				return
			}
			err := m.ends()
			if c.want != "" {
				if err == nil || err.Error() != c.want || len(m.lines) != 0 || w.count(desk.ToolWorkNext) != 0 {
					t.Errorf("it ended with %v, and said %d lines\nwant %s", err, len(m.lines), c.want)
				}
				return
			}
			if c.says != "" {
				m.saysThat(c.says)
			}
			if m.saysThat("Cloning https://github.com/acme/app."); err != nil {
				t.Error(err)
			}
			// Who pays holds for what it says of itself, and for each agent.
			pays := `{"modelProvider":"","useG1Credits":false}`
			if slices.Contains(c.flags, "-billed") {
				pays = "{}"
			}
			if asked, err := os.ReadFile(filepath.Join(filepath.Dir(settings), "..", "..", "asked")); err != nil || string(asked) != "login --status "+pays+"\nmodels "+pays+"\nusage --json "+pays+"\n" {
				t.Errorf("before that it was asked, %v\n%s", err, asked)
			}
			started, err := filepath.Glob(filepath.Join(m.dir, "work", "*", "args-0"))
			if err != nil || len(started) == 0 {
				t.Fatalf("no agent was started: %v", err)
			}
			for _, name := range started {
				args, err := os.ReadFile(name)
				if err != nil {
					t.Fatal(err)
				}
				if plan := strings.Contains(string(args), `"modelProvider":""`) && strings.Contains(string(args), `"useG1Credits":false`); plan != (pays != "{}") || !plan && (strings.Contains(string(args), "modelProvider") || strings.Contains(string(args), "useG1Credits")) {
					t.Errorf("an agent was started with\n%q", args)
				}
			}
		})
	}
}

// Which models there are, and how much is left of a plan, Antigravity gets from Google. When
// that is away for a moment as a run begins, that is no reason to end: nobody may be there to
// start it once more.
func TestDeskRunAntigravityAway(t *testing.T) {
	const away = "agy models: exit status 1: Error: the service is away"
	for n, ends := range map[int]string{0: "", 1: "", 4: "", 5: away} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			w := newDeskWorld(t)
			w.login("-model", "gemini-4-neon-high")
			w.app()
			w.antigravity(agyIs{away: n}, reads)
			w.work = func(int) (string, error) { return desk.WorkRead, nil }
			m := w.runs("-agent", "antigravity", "-pieces", "1")
			for range min(n, 4) {
				m.saysThat("Antigravity doesn't answer, so it gets asked again in 1m: " + away)
				m.passes(blindly)
			}
			if ends == "" {
				m.begins()
			}
			if err := m.ends(); err == nil && ends != "" || err != nil && err.Error() != ends {
				t.Errorf("it ended with %v, want %q", err, ends)
			}
		})
	}
}
