package deskcli

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// A machine from which no agent could bring a change to the repository takes none to make,
// unless its person says so. It takes all other work.
func TestDeskRunCannotPush(t *testing.T) {
	others := []string{desk.WorkJudge, desk.WorkAttack, desk.WorkSplit, desk.WorkRead, desk.WorkTests, desk.WorkIdea}
	const once = ". Once one can, start this again. "
	const git = once + "If git gets there some other way, such as over ssh, say how with -repo. If agents push to a fork, name the kinds of work that they take with -only."
	const gh = once + "If agents do that some other way than with gh, name the kinds of work that they take with -only."
	for name, c := range map[string]struct {
		pushes string // where, if not to the repository
		hook   bool   // whether its person has one that lets nothing be pushed
		gh     string // what that does
		args   []string
		says   string
		ends   string
		kinds  []string // that it asks for
	}{
		"it can":                    {kinds: anyWork},
		"its person has a hook too": {hook: true, kinds: anyWork},
		"not to the repository": {pushes: "/no/such/repository", kinds: others, ends: git,
			says: "push to https://github.com/acme/app from here: git push: exit status 128: fatal: '/no/such/repository' does not appear to be a git repository "},
		"not signed in with gh": {gh: "echo no oauth token found for $4 >&2; exit 1", kinds: others,
			says: "open a pull request on https://github.com/acme/app from here: gh auth token: exit status 1: no oauth token found for github.com", ends: gh},
		"without gh":              {gh: "\n", kinds: others, says: "open a pull request on https://github.com/acme/app from here: fork/exec ", ends: gh},
		"its person says so":      {pushes: "/no/such/repository", args: []string{"-only", "change,read"}, kinds: []string{desk.WorkChange, desk.WorkRead}},
		"gh isn't for that place": {gh: "exit 1", args: []string{"-repo", "HERE"}, kinds: anyWork},
	} {
		t.Run(name, func(t *testing.T) {
			w := newDeskWorld(t)
			w.login()
			app := w.app()
			if c.pushes != "" {
				t.Setenv("GIT_CONFIG_COUNT", "2")
				t.Setenv("GIT_CONFIG_KEY_1", "url."+c.pushes+".pushInsteadOf")
				t.Setenv("GIT_CONFIG_VALUE_1", "https://github.com/acme/app")
			}
			if c.hook {
				t.Setenv("GIT_CONFIG_COUNT", "2")
				t.Setenv("GIT_CONFIG_KEY_1", "core.hooksPath")
				t.Setenv("GIT_CONFIG_VALUE_1", filepath.Dir(w.program("pre-push", "exit 1")))
			}
			switch gh := c.gh; gh {
			case "":
			case "\n": // none that could be run
				if err := os.WriteFile(w.program("gh", ""), []byte("#!/no/such/shell\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			default:
				w.program("gh", gh)
			}
			for i, arg := range c.args {
				if arg == "HERE" {
					c.args[i] = app
				}
			}
			before := w.git("-C", app, "for-each-ref")
			w.work = func(int) (string, error) { return desk.WorkRead, nil }
			m := w.runs(append(append([]string{"-pieces", "1"}, c.args...), "--", w.script("exit 0"))...)
			m.says() // that it clones
			if c.says != "" {
				if got, want := m.says(), "This takes no changes to make, since no agent could "+c.says; !strings.HasPrefix(got, want) || !strings.HasSuffix(got, c.ends) {
					t.Errorf("it says\n%s\nwant\n%s…%s", got, want, c.ends)
				}
			}
			if got := m.says(); !strings.HasPrefix(got, "At work on problem pilot ") {
				t.Errorf("it says %q", got)
			}
			m.begins()
			if err := m.ends(); err != nil {
				t.Error(err)
			}
			if n := w.asked(desk.ToolWorkNext, desk.WorkIn{Problem: "pilot", Files: true, Kinds: c.kinds, Until: w.clock().Add(24 * time.Hour)}); n != 1 {
				t.Errorf("the desk got %+v, want one that asks for %q", w.calls, c.kinds)
			}
			if after := w.git("-C", app, "for-each-ref"); after != before {
				t.Errorf("the repository had\n%s\nand has\n%s", before, after)
			}
		})
	}
}

// gh can have to renew its sign-in, which nobody may cut off. So a run that has waited long
// enough for it goes on without its answer.
func TestDeskRunLeavesGhAlone(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.app()
	at := t.TempDir()
	w.program("gh", "trap 'touch "+at+"/cut' INT TERM HUP\necho $$ > "+at+"/id; touch "+at+"/began; while [ ! -e "+at+"/go ]; do sleep 0.02; done; touch "+at+"/through")
	m := w.runs("-pieces", "1", "--", w.script("exit 0"))
	m.says() // that it clones
	appears(t, at, "began")
	id, err := strconv.Atoi(strings.TrimSpace(tree(t, at)["id"]))
	if err != nil {
		t.Fatal(err)
	}
	if group, err := syscall.Getpgid(id); err != nil || group != id {
		t.Errorf("a Ctrl-C in the terminal would end it, too: it is process %d of group %d (%v)", id, group, err)
	}
	m.passes(time.Minute)
	m.begins()
	if err := m.ends(); err != nil {
		t.Error(err)
	}
	if n := w.asked(desk.ToolWorkNext, desk.WorkIn{Problem: "pilot", Files: true, Kinds: anyWork, Until: w.clock().Add(24 * time.Hour)}); n != 1 {
		t.Errorf("the desk got %+v", w.calls)
	}
	goes(t, at)
	appears(t, at, "through")
	files := tree(t, at)
	if _, cut := files["cut"]; cut {
		t.Error("it was cut off")
	}
}

func TestOnGitHub(t *testing.T) {
	for repo, want := range map[string]bool{
		"https://github.com/acme/app":            true,
		"https://GitHub.com/acme/app.git":        true,
		"https://me@github.com:443/acme/app":     true,
		"ssh://git@github.com/acme/app.git":      true,
		"git@github.com:acme/app.git":            true,
		"github.com:acme/app.git":                true,
		"https://github.com.example.org/acme":    false,
		"https://example.org/github.com/app":     false,
		"git@example.org:github.com/app.git":     false,
		"ssh://git@example.org/github.com/app":   false,
		"/srv/github.com/app.git":                false,
		"../app":                                 false,
		`C:\github.com\app`:                      false,
		"file:///srv/github.com/app.git":         false,
		"https://github.com@example.org/acme/ap": false,
	} {
		if got := onGitHub(repo); got != want {
			t.Errorf("%s: %t, want %t", repo, got, want)
		}
	}
}

// Nobody is at the keyboard, so the machine is kept from going to sleep over that, for as
// long as the run lasts.
func TestDeskRunStaysAwake(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.app()
	var is []string
	w.awake = func() func() {
		is = append(is, "awake")
		return func() { is = append(is, "asleep") }
	}
	m := w.runs("-pieces", "1", "--", w.script("exit 0"))
	m.saysThat("Cloning https://github.com/acme/app.", "This machine doesn't go to sleep by itself while this runs, as long as it is plugged in.")
	m.begins()
	if err := m.ends(); err != nil || !slices.Equal(is, []string{"awake", "asleep"}) {
		t.Errorf("it ended with %v, and the machine was %q", err, is)
	}

	// Nothing here can do that.
	w.awake = func() func() { return nil }
	m = w.runs("-pieces", "1", "--", w.script("exit 0"))
	m.saysThat("Cloning https://github.com/acme/app.")
	if got := m.says(); !strings.HasPrefix(got, "At work on ") {
		t.Errorf("it says %q", got)
	}
	m.begins()
	if err := m.ends(); err != nil {
		t.Error(err)
	}
}

// The program itself asks a Mac for that, with what each of them has.
func TestStaysAwake(t *testing.T) {
	if runtime.GOOS == "darwin" {
		end := newDeskCLI(nil, nil, nil).awake()
		held := func() string { // by whom, of all that keep this Mac awake
			out, err := exec.Command("pmset", "-g", "assertions").CombinedOutput()
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			return string(out)
		}
		id, err := exec.Command("pgrep", "-P", strconv.Itoa(os.Getpid()), "caffeinate").Output()
		if err != nil {
			t.Fatalf("nothing keeps it awake: %v", err)
		}
		this := "pid " + strings.TrimSpace(string(id)) + "(caffeinate)"
		for since := time.Now(); !strings.Contains(held(), this); time.Sleep(20 * time.Millisecond) {
			if time.Since(since) > 20*time.Second {
				t.Fatalf("%s doesn't keep it awake:\n%s", this, held())
			}
		}
		if end(); strings.Contains(held(), this) {
			t.Errorf("%s keeps it awake for good:\n%s", this, held())
		}
	}

	w := &deskWorld{t: t}
	at := t.TempDir()
	w.program("caffeinate", `printf '%s\n' "$@" > `+at+"/args; echo $$ > "+at+"/id; touch "+at+"/began; while :; do sleep 0.02; done")
	end := newDeskCLI(nil, nil, nil).awake()
	if end == nil {
		t.Fatal("nothing keeps it awake")
	}
	appears(t, at, "began")
	files := tree(t, at)
	id, err := strconv.Atoi(strings.TrimSpace(files["id"]))
	if err != nil {
		t.Fatal(err)
	}
	if want := "-s\n-w\n" + strconv.Itoa(os.Getpid()) + "\n"; files["args"] != want {
		t.Errorf("it was started with %q, want %q", files["args"], want)
	}
	if err := syscall.Kill(id, 0); err != nil {
		t.Errorf("it doesn't last: %v", err)
	}
	end()
	if err := syscall.Kill(id, 0); err == nil {
		t.Error("it goes on")
	}

	t.Setenv("PATH", t.TempDir())
	if newDeskCLI(nil, nil, nil).awake() != nil {
		t.Error("something keeps a machine awake that has nothing for that")
	}
}
