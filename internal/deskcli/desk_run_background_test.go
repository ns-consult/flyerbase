package deskcli

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// launchdEnv says to the stand-in for launchctl where it keeps what it knows: the calls that
// it got, and the process ids of the programs that it started.
const launchdEnv = "FLYERBASE_TEST_LAUNCHD"

// launchctl stands in for the program of this name, as far as flyerbase desk run uses it.
// TestMain has this test's own program be it.
func launchctl(args []string) error {
	at := os.Getenv(launchdEnv)
	calls, err := os.OpenFile(filepath.Join(at, "calls"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = calls.Close() }()
	if _, err := fmt.Fprintln(calls, strings.Join(args, " ")); err != nil {
		return err
	}
	switch args[0] {
	case "bootstrap":
		f, err := os.Open(args[2])
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		job, err := propertyList(f)
		if err != nil {
			return err
		}
		known := filepath.Join(at, job["Label"].(string))
		if _, err := os.Stat(known); err == nil {
			return errors.New("Bootstrap failed: 5: Input/output error\nTry re-running the command as root for richer errors.") //nolint:staticcheck,revive // as launchctl says it
		}
		argv := stringsIn(job["ProgramArguments"])
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Dir = "/"
		cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "HOME=" + os.Getenv("HOME"), "TMPDIR=" + os.TempDir()}
		for name, v := range job["EnvironmentVariables"].(map[string]any) {
			cmd.Env = append(cmd.Env, name+"="+v.(string))
		}
		for path, to := range map[string]*io.Writer{"StandardOutPath": &cmd.Stdout, "StandardErrorPath": &cmd.Stderr} {
			f, err := os.OpenFile(job[path].(string), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
			if err != nil {
				return err
			}
			defer func() { _ = f.Close() }()
			*to = f
		}
		apart(cmd)
		if err := cmd.Start(); err != nil {
			return err
		}
		return os.WriteFile(known, []byte(strconv.Itoa(cmd.Process.Pid)), 0o600)
	case "bootout":
		known := filepath.Join(at, filepath.Base(args[1]))
		b, err := os.ReadFile(known)
		if err != nil {
			return errors.New("Boot-out failed: 3: No such process") //nolint:staticcheck,revive // the same
		}
		id, err := strconv.Atoi(string(b))
		if err != nil {
			return err
		}
		_ = syscall.Kill(id, syscall.SIGTERM)
		return os.Remove(known)
	}
	return fmt.Errorf("unrecognized subcommand: %s", args[0])
}

// propertyList reads the dictionary of a property list.
func propertyList(r io.Reader) (map[string]any, error) {
	d := xml.NewDecoder(r)
	var value func(xml.StartElement) (any, error)
	text := func(e xml.StartElement) (s string, err error) { return s, d.DecodeElement(&s, &e) }
	value = func(e xml.StartElement) (any, error) {
		var all []any
		dict, key := map[string]any{}, ""
		switch e.Name.Local {
		case "array", "dict":
		case "true":
			return true, d.Skip()
		default:
			return text(e)
		}
		for {
			t, err := d.Token()
			if err != nil {
				return nil, err
			}
			switch t := t.(type) {
			case xml.EndElement:
				if e.Name.Local == "dict" {
					return dict, nil
				}
				return all, nil
			case xml.StartElement:
				if t.Name.Local == "key" {
					if key, err = text(t); err != nil {
						return nil, err
					}
					continue
				}
				v, err := value(t)
				if err != nil {
					return nil, err
				}
				all, dict[key] = append(all, v), v
			}
		}
	}
	for {
		t, err := d.Token()
		if err != nil {
			return nil, err
		}
		if e, ok := t.(xml.StartElement); ok && e.Name.Local == "dict" {
			v, err := value(e)
			if err != nil {
				return nil, err
			}
			return v.(map[string]any), nil
		}
	}
}

func stringsIn(array any) (all []string) {
	for _, w := range array.([]any) {
		all = append(all, w.(string))
	}
	return all
}

// mac is one with a person who runs flyerbase desk run there, by the clock on the wall.
type mac struct {
	w       *deskWorld
	launchd *launchd
	dir     string // of the run
	at      string // what the stand-in for launchd knows
}

// mac has the tests' machine be a Mac as far as programs in the background go. On a real one
// launchd is the real one, too, but has its files somewhere else.
func (w *deskWorld) mac() *mac {
	w.t.Helper()
	w.leases()
	home := w.t.TempDir()
	m := &mac{w: w, dir: filepath.Join(w.t.TempDir(), "machine"), at: w.t.TempDir(),
		launchd: &launchd{home: home, agents: filepath.Join(home, "Library", "LaunchAgents"), domain: "gui/" + strconv.Itoa(os.Getuid())}}
	if runtime.GOOS != "darwin" {
		self, err := os.Executable()
		if err != nil {
			w.t.Fatal(err)
		}
		bin := w.t.TempDir()
		if err := os.Symlink(self, filepath.Join(bin, "launchctl")); err != nil {
			w.t.Fatal(err)
		}
		w.t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		w.t.Setenv(launchdEnv, m.at)
	}
	w.t.Cleanup(func() {
		if label := labelIn(m.dir); label != "" {
			m.launchd.ends(label)
		}
		m.isGone()
	})
	return m
}

// runs has the person run flyerbase desk run with these arguments, and returns what that
// prints, without the times, and with DIR for its directory.
func (m *mac) runs(args ...string) (string, error) {
	m.w.t.Helper()
	if _, err := program(); err != nil {
		m.w.t.Fatal(err)
	}
	var out bytes.Buffer
	d := newDeskCLI(strings.NewReader(""), &out, &out)
	d.launchd, d.self, d.transport = m.launchd, program, http.DefaultTransport
	d.getenv = func(name string) string {
		if v, ok := m.w.env[name]; ok {
			return v
		}
		return os.Getenv(name)
	}
	err := d.run(append([]string{"run", "-dir", m.dir}, args...))
	return m.plain(out.String()), err
}

// takes has the person run it for problem pilot, with their sign-in.
func (m *mac) takes(args ...string) (string, error) {
	m.w.t.Helper()
	return m.runs(append([]string{"-config", m.w.config, "-problem", "pilot"}, args...)...)
}

var saidAtOnce = regexp.MustCompile(`(?m)^\d{4}-\d\d-\d\d \d\d:\d\d `)

func (m *mac) plain(s string) string {
	s = strings.ReplaceAll(saidAtOnce.ReplaceAllString(s, ""), m.dir, "DIR")
	return strings.ReplaceAll(s, "This machine doesn't go to sleep by itself while this runs, as long as it is plugged in.\n", "") // which only a real one says
}

// log is what the run in the background printed.
func (m *mac) log() string {
	b, err := os.ReadFile(filepath.Join(m.dir, "run.log"))
	if err != nil {
		m.w.t.Fatal(err)
	}
	return m.plain(string(b))
}

// logs waits until the run in the background has printed that.
func (m *mac) logs(end string) {
	m.w.t.Helper()
	for since := time.Now(); !strings.HasSuffix(m.log(), end); time.Sleep(5 * time.Millisecond) {
		if time.Since(since) > 20*time.Second {
			m.w.t.Fatalf("it printed\n%s\nwant this at the end:\n%s", m.log(), end)
		}
	}
}

// isGone waits until the run has ended.
func (m *mac) isGone() {
	m.w.t.Helper()
	for since := time.Now(); ; time.Sleep(5 * time.Millisecond) {
		l, err := lockFile(filepath.Join(m.dir, runMark))
		if err == nil {
			_ = l.Close()
			return
		}
		if errors.Is(err, fs.ErrNotExist) {
			return
		}
		if time.Since(since) > 60*time.Second {
			m.w.t.Fatal("the run in the background goes on")
		}
	}
}

// begins are the files by which it begins again when its person logs in.
func (m *mac) begins() []string {
	all, err := filepath.Glob(filepath.Join(m.launchd.agents, "*"))
	if err != nil {
		m.w.t.Fatal(err)
	}
	return all
}

// isClean fails if anything is left of what has it begin again.
func (m *mac) isClean() {
	m.w.t.Helper()
	if all := m.begins(); len(all) != 0 {
		m.w.t.Errorf("it begins again by %q", all)
	}
	if label := labelIn(m.dir); label != "" {
		m.w.t.Errorf("it is still %q", label)
	}
	if runtime.GOOS == "darwin" {
		if out, err := exec.Command("launchctl", "list").Output(); err != nil || bytes.Contains(out, []byte(launchdPrefix+"pilot."+shortHash(m.dir))) {
			m.w.t.Errorf("launchd still knows it (%v):\n%s", err, out)
		}
		return
	}
	if left, err := filepath.Glob(filepath.Join(m.at, launchdPrefix+"*")); err != nil || len(left) != 0 {
		m.w.t.Errorf("launchd still knows %q: %v", left, err)
	}
}

const (
	inBackground = "At work on problem pilot as claude-code, with agent, in DIR. This stops it once the agent is through with what it is at, and the same again at once: flyerbase desk run -dir DIR -stop\n" +
		"Starts an agent that has nothing to do, to see whether one can work here.\n" +
		"The agent can work (under a minute).\n"
	goesOnAlone = "It goes on in the background, and begins again whenever you log in. What it does is in DIR/run.log from here on. To stop it: flyerbase desk run -dir DIR -stop\n"
	notAgain    = "It doesn't begin again when you log in.\n"
	stopsLater  = "It stops once its agent is through with what it is at. To stop both at once: flyerbase desk run -dir DIR -stop\n"
	noneAtWork  = "No flyerbase desk run is at work in DIR.\n"
)

var waitsForWork = "Waits for work. The desk says: " + desk.ErrNoWork.Error() + " on problem pilot.\n"

// inTurn has the desk give these kinds of work, one after the other, and then none.
func (w *deskWorld) inTurn(kinds ...string) {
	w.work = func(n int) (string, error) {
		if n > len(kinds) {
			return "", fmt.Errorf("%w on problem pilot", desk.ErrNoWork)
		}
		return kinds[n-1], nil
	}
}

// In the background a run goes on without the command that started it, until its person
// stops it: once its agent is through, or at once.
func TestDeskRunInBackground(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	repository := w.app()
	w.inTurn(desk.WorkChange, desk.WorkChange)
	w.last = func() desk.LastVisit {
		if w.count(desk.ToolHandin) == 1 && w.count(desk.ToolWorkNext) == 1 {
			return desk.LastVisit{Did: desk.DidHandIn, Task: "t1"}
		}
		return desk.LastVisit{}
	}
	m := w.mac()
	agent := w.script("trap 'exit 0' INT\n" + untilItGoes + handsIn)
	background := []string{"-repo", repository, "-tokens", "0", "-every", "0", "-background", "--", agent}
	starts := func() (string, error) {
		t.Helper()
		out, err := m.takes(background...)
		return regexp.MustCompile(`(?m)^(Took task|Waits for work).*\n`).ReplaceAllString(out, ""), err // if it was that fast
	}
	out, err := starts()
	if want := "Cloning " + repository + ".\n" + inBackground + goesOnAlone; out != want || err != nil {
		t.Fatalf("it says\n%s\nand ends with %v, want\n%s", out, err, want)
	}
	if n := len(m.begins()); n != 1 {
		t.Errorf("%d files have it begin again", n)
	}
	// Another one can't work there meanwhile, in the background or not.
	taken := atWorkIn(m.dir)
	for _, args := range [][]string{background, {"--", agent}} {
		if out, err := m.takes(args...); err == nil || err.Error() != taken || out != "" {
			t.Errorf("a second one says %q and ends with %v", out, err)
		}
	}

	at := func(n int) string {
		t.Helper()
		var began []string
		for since := time.Now(); len(began) < n; time.Sleep(5 * time.Millisecond) {
			if began, _ = filepath.Glob(filepath.Join(m.dir, "work", "*-change-*", "began")); time.Since(since) > 20*time.Second {
				t.Fatalf("no agent began\n%s", m.log())
			}
		}
		return filepath.Dir(began[n-1])
	}
	took := func(n int) string {
		return "Took task t1, to make its change. Its agent works in " + m.plain(at(n)) + ".\n"
	}
	log := "Cloning " + repository + ".\n" + inBackground + took(1)
	m.logs(log)
	goes(t, at(1))
	log += "The agent handed t1 in (under a minute).\n" + took(2)
	m.logs(log)

	if out, err := m.runs("-stop"); out != notAgain+stopsLater || err != nil {
		t.Errorf("told to stop, it says\n%s\nand ends with %v", out, err)
	}
	if left := m.begins(); len(left) != 0 {
		t.Errorf("it begins again by %q", left)
	}
	log += "This stops once the agent is through. The same command again stops it at once.\n"
	m.logs(log)
	if out, err := m.runs("-stop"); out != "Stopped.\n" || err != nil {
		t.Errorf("told so again, it says\n%s\nand ends with %v", out, err)
	}
	m.isGone()
	m.logs(log + "The agent was stopped, since you stopped this (under a minute). Task t1 is back on the desk." + unread + "\nStopped.\n")
	m.isClean()
	if out, err := m.runs("-stop"); out != noneAtWork || err != nil {
		t.Errorf("once it is gone, it says\n%s\nand ends with %v", out, err)
	}

	// With nothing to do it stops at once.
	out, err = starts()
	if want := inBackground + goesOnAlone; out != want || err != nil {
		t.Fatalf("again it says\n%s\nand ends with %v, want\n%s", out, err, want)
	}
	m.logs(inBackground + waitsForWork)
	if out, err := m.runs("-stop"); out != notAgain+"Stopped.\n" || err != nil {
		t.Errorf("told to stop, it says\n%s\nand ends with %v", out, err)
	}
	m.logs(waitsForWork + "Stopped.\n")
	m.isClean()
}

// What launchd starts it by is a file with the whole command, and with little of its
// person's environment.
func TestDeskRunAtLogin(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("this looks at what launchctl gets")
	}
	w := newDeskWorld(t)
	w.login("-model", "claude-opus-5-6")
	repository := w.app()
	w.inTurn()
	w.claude(newClaude, onAPlan, "exit 1")
	m := w.mac()
	for name, v := range map[string]string{"ANTHROPIC_API_KEY": "secret", "LANG": "C.UTF-8", "GH_CONFIG_DIR": "/a & b", "LC_ALL": ""} {
		w.env[name] = v
	}
	began := time.Now().Truncate(time.Second)
	if out, err := m.takes("-only", "attack,change", "-tokens", "2000000", "-every", "24h", "-repo", near(t, repository), "-dir", near(t, m.dir), "-agent", "claude", "-billed", "-background", "--", "--effort", "high", `it's "<so>"`); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	files := m.begins()
	if len(files) != 1 {
		t.Fatalf("it begins again by %q", files)
	}
	label := strings.TrimSuffix(filepath.Base(files[0]), ".plist")
	if !regexp.MustCompile(`^dev\.flyerbase\.desk-run\.pilot\.[0-9a-f]{8}$`).MatchString(label) {
		t.Errorf("it is called %q", label)
	}
	b, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	self, _ := program()
	since := regexp.MustCompile(`<key>` + sinceEnv + `</key>\s*<string>([^<]*)</string>`).FindSubmatch(b)
	if since == nil {
		t.Fatalf("it doesn't say since when:\n%s", b)
	}
	if at, err := time.Parse(time.RFC3339, string(since[1])); err != nil || at.Before(began) || at.After(time.Now()) {
		t.Errorf("it is there since %s: %v", since[1], err)
	}
	want := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>` + label + `</string>
	<key>ProgramArguments</key>
	<array>
		<string>` + self + `</string>
		<string>desk</string>
		<string>run</string>
		<string>-agent</string>
		<string>claude</string>
		<string>-billed=true</string>
		<string>-dir</string>
		<string>` + m.dir + `</string>
		<string>-every</string>
		<string>24h0m0s</string>
		<string>-only</string>
		<string>attack,change</string>
		<string>-problem</string>
		<string>pilot</string>
		<string>-repo</string>
		<string>` + repository + `</string>
		<string>-tokens</string>
		<string>2000000</string>
		<string>-config</string>
		<string>` + w.config + `</string>
		<string>--</string>
		<string>--effort</string>
		<string>high</string>
		<string>it&#39;s &#34;&lt;so&gt;&#34;</string>
	</array>
	<key>EnvironmentVariables</key>
	<dict>
		<key>CLAUDE_CONFIG_DIR</key>
		<string>` + w.env["CLAUDE_CONFIG_DIR"] + `</string>
		<key>` + sinceEnv + `</key>
		<string>` + string(since[1]) + `</string>
		<key>GH_CONFIG_DIR</key>
		<string>/a &amp; b</string>
		<key>LANG</key>
		<string>C.UTF-8</string>
		<key>PATH</key>
		<string>` + os.Getenv("PATH") + `</string>
	</dict>
	<key>RunAtLoad</key>
	<true/>
	<key>ExitTimeOut</key>
	<integer>50</integer>
	<key>StandardOutPath</key>
	<string>` + m.dir + `/run.log</string>
	<key>StandardErrorPath</key>
	<string>` + m.dir + `/run.log</string>
</dict>
</plist>
`
	if got := string(b); got != want {
		t.Errorf("launchd starts it by\n%s\n%s", got, differs(got, want))
	}
	if at, err := os.Stat(files[0]); err != nil || at.Mode().Perm() != 0o600 {
		t.Errorf("anybody may read %v: %v", at, err)
	}
	domain := m.launchd.domain
	calls, err := os.ReadFile(filepath.Join(m.at, "calls"))
	if want := "bootout " + domain + "/" + label + "\nbootstrap " + domain + " " + files[0] + "\n"; string(calls) != want || err != nil {
		t.Errorf("launchctl got\n%s\nwant\n%s", calls, want)
	}

	// Its person logs out, and in again. By then the name of the directory is no matter: it
	// goes by what stands in there.
	m.launchd.ends(label)
	m.isGone()
	m.logs("Stopped.\n")
	if out, err := exec.Command("launchctl", "bootstrap", domain, files[0]).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	for since := time.Now(); strings.Count(m.log(), waitsForWork) < 2; time.Sleep(5 * time.Millisecond) {
		if time.Since(since) > 20*time.Second {
			t.Fatalf("it doesn't begin again:\n%s", m.log())
		}
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(m.dir, link); err != nil {
		t.Fatal(err)
	}
	m.dir = link
	if out, err := m.runs("-stop"); out != notAgain+"Stopped.\n" || err != nil {
		t.Errorf("told to stop, it says\n%s\nand ends with %v", out, err)
	}
	m.isClean()
}

// If it ends before it has tried an agent, its person reads why, and nothing is left.
func TestDeskRunNotInBackground(t *testing.T) {
	w := newDeskWorld(t)
	w.login("-model", "claude-opus-5-6")
	repository := w.app()
	w.inTurn()
	w.claude(newClaude, `{"loggedIn": false, "authMethod": "none"}`, "exit 1")
	m := w.mac()
	out, err := m.takes("-repo", repository, "-agent", "claude", "-background")
	if want := "it has ended, so nothing goes on in the background, nor begins when you log in"; err == nil || err.Error() != want {
		t.Errorf("it ends with %v, want %s", err, want)
	}
	if want := "flyerbase desk: nobody is signed in to Claude Code on this machine: run claude auth login\n"; out != want {
		t.Errorf("it says\n%s\nwant\n%s", out, want)
	}
	m.isGone()
	m.isClean()
	if n := w.count(desk.ToolSay); n != 0 {
		t.Errorf("it asked %d times on the board, with its person there", n)
	}
}

// An agent that can't work now doesn't end it.
func TestDeskRunInBackgroundCannotWork(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	repository := w.app()
	w.inTurn()
	m := w.mac()
	out, err := m.takes("-repo", repository, "-background", "--", near(t, w.script("case $PWD in *-trial*/repo) echo no plan >&2; exit 1 ;; esac")))
	cannot := regexp.QuoteMeta("The agent can't work now. It gets no work before a trial works at which it has nothing to do, and the next one is at ") + `\S+ \S+` + regexp.QuoteMeta(". What is wrong: exit status 1. It said last: no plan\n")
	if want := regexp.MustCompile(`^` + regexp.QuoteMeta("Cloning "+repository+".\n"+strings.TrimSuffix(inBackground, "The agent can work (under a minute).\n")) + cannot + regexp.QuoteMeta(goesOnAlone) + `$`); err != nil || !want.MatchString(out) {
		t.Errorf("it says\n%s\nand ends with %v", out, err)
	}
	if out, err := m.runs("-stop"); out != notAgain+"Stopped.\n" || err != nil {
		t.Errorf("told to stop, it says\n%s\nand ends with %v", out, err)
	}
	m.isClean()
}

// Nobody is there when it ends in the background, so it asks on the board at once. It
// isn't started again before its person logs in the next time, unless they say -stop.
func TestDeskRunEndsInBackground(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	repository := w.app()
	b := w.questions()
	over := make(chan struct{})
	w.work = func(int) (string, error) {
		<-over
		return "", errors.New("you are no longer on problem pilot")
	}
	m := w.mac()
	if out, err := m.takes("-repo", repository, "-background", "--", w.script("exit 0")); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	b.has()
	close(over)
	m.isGone()
	m.logs("The agent can work (under a minute).\n" + askedThere + "\nflyerbase desk: the desk refused: you are no longer on problem pilot\n")
	if n := len(m.begins()); n != 1 {
		t.Errorf("%d files have it begin again", n)
	}
	if out, err := m.runs("-stop"); out != notAgain+noneAtWork || err != nil {
		t.Errorf("it says\n%s\nand ends with %v", out, err)
	}
	m.isClean()
}

// Whatever keeps it from the background is said before anything is left there.
func TestDeskRunBackgroundRefuses(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	repository := w.app()
	m := w.mac()
	agent := w.script("exit 0")
	home := m.launchd.home
	for _, dir := range []string{"Documents", "Library/Mobile Documents/com~apple~CloudDocs", "elsewhere"} {
		if err := os.MkdirAll(filepath.Join(home, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(home, "Documents"), filepath.Join(home, "elsewhere", "link")); err != nil {
		t.Fatal(err)
	}
	keptOut := func(dir string) string {
		return "-dir " + dir + ": macOS keeps programs in the background out of Desktop, Documents, Downloads, iCloud Drive and other disks: name a directory somewhere else"
	}
	in := func(dir string) string { return filepath.Join(home, dir) }
	for name, c := range map[string]struct {
		dir  string
		args []string
		want string
	}{
		"for a few pieces":   {args: []string{"-pieces", "1"}, want: "-pieces ends this after some work, and with -background it goes on: want one of them"},
		"in Documents":       {dir: in("Documents/work"), want: keptOut(in("Documents/work"))},
		"in desktop":         {dir: in("desktop"), want: keptOut(in("desktop"))},
		"in Downloads":       {dir: in("Downloads/a/b"), want: keptOut(in("Downloads/a/b"))},
		"in iCloud Drive":    {dir: in("Library/Mobile Documents/com~apple~CloudDocs/work"), want: keptOut(in("Library/Mobile Documents/com~apple~CloudDocs/work"))},
		"over a link":        {dir: in("elsewhere/link/work"), want: keptOut(in("elsewhere/link/work"))},
		"on another disk":    {dir: "/Volumes/usb/work", want: keptOut("/Volumes/usb/work")},
		"no such problem":    {args: []string{"-problem", "nothing"}, want: "there is no problem nothing on this desk that you can see"},
		"another's":          {dir: repository, want: "-dir " + repository + ": want a directory that is new or empty, or that flyerbase desk run made"},
		"without a launchd":  {want: "-background is for a Mac so far: anywhere else have your system start flyerbase desk run, without it"},
		"with go run":        {want: "-background needs a flyerbase that stays where it is, and go run throws this one away: install it first, with go install"},
		"for an unknown one": {args: []string{"-agent", "codex"}, want: "-agent codex: want claude or antigravity, or leave it out and give your agent's own command after --"},
	} {
		t.Run(name, func(t *testing.T) {
			m, was := *m, program
			m.dir = cmpOr(c.dir, filepath.Join(t.TempDir(), "machine"))
			switch name {
			case "without a launchd":
				m.launchd = nil
			case "with go run":
				program = func() (string, error) { return "/tmp/go-build12345/b001/exe/flyerbase", nil }
				defer func() { program = was }()
			}
			out, err := m.takes(append(append([]string{"-repo", repository, "-background"}, c.args...), "--", agent)...)
			if err == nil || err.Error() != c.want || out != "" {
				t.Errorf("it says %q and ends with\n%v, want\n%s", out, err, c.want)
			}
		})
	}
	m.isClean()
	for _, dir := range []string{"Documentation", "Documents 2", "elsewhere/Documents", "Library/Application Support/work", "work"} {
		if m.launchd.keepsOut(in(dir)) {
			t.Errorf("it may not work in %s", dir)
		}
	}
	if m.launchd.keepsOut(home) {
		t.Error("it may not work at home")
	}

	// launchd itself can refuse it.
	refuses := "Bootstrap failed: 125: Domain does not support specified action"
	w.program("launchctl", "[ $1 = bootout ] && exit 3\necho '"+refuses+"' >&2; exit 125")
	out, err := m.takes("-repo", repository, "-background", "--", agent)
	if want := "launchctl can't start it: exit status 125: " + refuses + ". That takes somebody who is signed in at this Mac's screen, and flyerbase must be allowed in the background in System Settings, under General, Login Items & Extensions"; err == nil || err.Error() != want || out != "" {
		t.Errorf("it says %q and ends with\n%v, want\n%s", out, err, want)
	}
	if left := m.begins(); len(left) != 0 || labelIn(m.dir) != "" {
		t.Errorf("it begins again by %q", left)
	}
}

// When launchd still knows one that has ended, it takes a moment before it takes another.
func TestLaunchdNotAtOnce(t *testing.T) {
	w := newDeskWorld(t)
	home := t.TempDir()
	l := &launchd{home: home, agents: filepath.Join(home, "agents"), domain: "gui/501"}
	w.program("launchctl", "echo $1 >> "+home+"/calls\n[ $1 = bootout ] || [ $(grep -c bootstrap "+home+"/calls) = 3 ] || { echo busy; exit 37; }")
	if err := l.starts("a", []string{"/bin/true"}, nil, "/dev/null"); err != nil {
		t.Error(err)
	}
	if b, err := os.ReadFile(filepath.Join(home, "calls")); err != nil || string(b) != "bootout\nbootstrap\nbootstrap\nbootstrap\n" {
		t.Errorf("launchctl got\n%s%v", b, err)
	}
}

// -stop ends a run that goes on in somebody's terminal, too, and says what it can't do.
func TestDeskRunStop(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.app()
	m := w.mac()
	m.launchd = nil // as on any other system
	inTerminal := w.machine(m.dir)
	inTerminal.itself(nil, "--", w.script("trap 'exit 0' INT\n"+untilItGoes))
	appears(t, inTerminal.begins(), "began")
	if out, err := m.runs("-stop"); out != stopsLater || err != nil {
		t.Errorf("it says\n%s\nand ends with %v", out, err)
	}
	inTerminal.saysThat("This stops once the agent is through. Ctrl-C again stops it at once.")
	if out, err := m.runs("-stop"); out != "Stopped.\n" || err != nil {
		t.Errorf("again it says\n%s\nand ends with %v", out, err)
	}
	inTerminal.saysThat("The agent was stopped, since you stopped this (under a minute). Task t1 is back on the desk."+unread, "Stopped.")
	if err := inTerminal.ends(); err != nil {
		t.Error(err)
	}
	if out, err := m.runs("-stop"); out != noneAtWork || err != nil {
		t.Errorf("once it is gone, it says\n%s\nand ends with %v", out, err)
	}

	// An older one doesn't say which process it is, and one that was killed is none any more.
	l, err := lockFile(filepath.Join(m.dir, runMark))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	for state, want := range map[string]string{
		`{}`:                   "the flyerbase desk run in " + m.dir + " is older than -stop: press Ctrl-C where it runs",
		`{"pid": 1}`:           "the flyerbase desk run in " + m.dir + " is older than -stop: press Ctrl-C where it runs",
		`{"pid": 2147483646}`:  "the flyerbase desk run in " + m.dir + " was killed, and what it left there is being stopped",
		`{"pid": 2147483646, `: "the flyerbase desk run in " + m.dir + " is older than -stop: press Ctrl-C where it runs",
	} {
		if err := os.WriteFile(filepath.Join(m.dir, stateFile), []byte(state), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := m.runs("-stop"); err == nil || err.Error() != want || out != "" {
			t.Errorf("with %s it says %q and ends with\n%v, want\n%s", state, out, err, want)
		}
	}
	for _, args := range [][]string{{"-stop", "-problem", "pilot"}, {"-stop", "--", "agent"}} {
		if out, err := m.runs(args...); err == nil || err.Error() != "-stop goes with -dir, and nothing else" || out != "" {
			t.Errorf("%q says %q and ends with %v", args, out, err)
		}
	}
	w.env[pieceEnv] = "/a/piece"
	if out, err := m.runs("-stop"); err == nil || err.Error() != "flyerbase desk run started you, and only your person stops it" || out != "" {
		t.Errorf("to an agent it says %q and ends with %v", out, err)
	}
	delete(w.env, pieceEnv)
	m.dir = t.TempDir()
	if out, err := m.runs("-stop"); err == nil || err.Error() != "-dir "+m.dir+": no flyerbase desk run has worked there" || out != "" {
		t.Errorf("where there was none, it says %q and ends with %v", out, err)
	}
}

// loggedIn is a directory in which a run was started in the background so long ago, and
// begins now that its person has logged in again.
func (w *deskWorld) loggedIn(ago time.Duration) (dir string) {
	w.t.Helper()
	w.env[sinceEnv] = w.clock().Add(-ago).UTC().Format(time.RFC3339)
	dir = w.t.TempDir()
	for name, is := range map[string]string{runMark: "pilot", labelFile: launchdPrefix + "pilot.00000000"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(is+"\n"), 0o600); err != nil {
			w.t.Fatal(err)
		}
	}
	return dir
}

// When its person has just logged in, there may be no network yet. And nobody is there to
// read why it ended, so it asks on the board at once.
func TestDeskRunAfterLogin(t *testing.T) {
	w := newDeskWorld(t)
	w.login("-model", "claude-opus-5-6")
	w.app()
	b := w.questions()
	dir := w.loggedIn(isAlone)
	auth := filepath.Join(t.TempDir(), "auth")
	w.claude(newClaude, onAPlan, "exit 1")
	w.program("claude", `[ "$1" != auth ] || [ -e `+auth+` ] || { echo '{"loggedIn": false}'; exit 1; }; exec `+lookPath(t, "claude")+` "$@"`)
	w.down(true)
	m := w.runsIn(dir, "-agent", "claude")
	for range 2 {
		if got := m.says(); !strings.HasPrefix(got, "The desk doesn't answer, so it gets asked again in 1m: ") {
			t.Fatalf("it says %q", got)
		}
		m.passes(blindly)
	}
	w.down(false)
	at := w.clock()
	if err := m.ends(); err == nil || err.Error() != "nobody is signed in to Claude Code on this machine: run claude auth login" {
		t.Errorf("it ends with %v", err)
	}
	b.has(endedAt(at))

	// The next one takes that back once an agent can work here.
	if err := os.WriteFile(auth, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	w.inTurn()
	m = w.runsIn(dir, "-agent", "claude")
	m.saysThat("Cloning https://github.com/acme/app.")
	m.says()
	m.says()
	m.says()
	m.saysThat(strings.TrimSpace(waitsForWork))
	b.has()
	m.signals <- os.Interrupt
	if err := m.ends(); err != nil {
		t.Error(err)
	}

	// Whoever deletes its directory wants no more of it, so it doesn't make another one.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := w.runsIn(dir, "-agent", "claude").ends(); err == nil || err.Error() != dir+" was taken away, and so this is over" {
		t.Errorf("without its directory it ends with %v", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("its directory is there again: %v", err)
	}
}

// Whoever stops it while it gets ready is there, so it asks nobody then.
func TestDeskRunStoppedAtItsStart(t *testing.T) {
	w := newDeskWorld(t)
	w.login("-model", "claude-opus-5-6")
	w.app()
	b := w.questions()
	at := t.TempDir()
	w.claude(newClaude, onAPlan, "exit 1")
	w.program("claude", `[ "$1" != auth ] || { : > `+at+`/began; exec sleep 60; }; exec `+lookPath(t, "claude")+` "$@"`)
	m := w.runsIn(w.loggedIn(isAlone), "-agent", "claude")
	appears(t, at, "began")
	m.signals <- os.Interrupt
	m.saysThat("Stopped.")
	if err := m.ends(); err != nil {
		t.Error(err)
	}
	b.has()
}

// Whoever starts it in the background is there until it has tried an agent.
func TestDeskRunAloneOnceTried(t *testing.T) {
	for _, tried := range []bool{false, true} {
		w := newDeskWorld(t)
		w.login()
		w.app()
		b := w.questions()
		dir := w.loggedIn(0)
		agent := w.script("exit 0")
		args := []string{"--", agent}
		if !tried {
			args = append([]string{"-tokens", "1000"}, args...) // which this agent doesn't say
		}
		w.work = func(int) (string, error) { return "", errors.New("you are no longer on problem pilot") }
		m := w.runsIn(dir, args...)
		at := w.clock()
		if err := m.ends(); err == nil {
			t.Error("it ends without an error")
		}
		if tried {
			b.has(endedAt(at))
		} else {
			b.has()
		}
	}
}

// What stands in its directory says only which of launchd's files is its own.
func TestLabelIn(t *testing.T) {
	dir := t.TempDir()
	if got := labelIn(dir); got != "" {
		t.Errorf("without a file it is %q", got)
	}
	for is, want := range map[string]string{
		"dev.flyerbase.desk-run.pilot.0123abcd\n": "dev.flyerbase.desk-run.pilot.0123abcd",
		"com.example.other\n":                     "",
		"dev.flyerbase.desk-run./../other\n":      "",
		"":                                        "",
	} {
		if err := os.WriteFile(filepath.Join(dir, labelFile), []byte(is), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := labelIn(dir); got != want {
			t.Errorf("by %q it is %q, want %q", is, got, want)
		}
	}
}

func TestShellWord(t *testing.T) {
	for in, want := range map[string]string{"/a/b-c_d.e": "/a/b-c_d.e", "": "''", "a b": "'a b'", "it's": `'it'\''s'`, "~/x": "'~/x'", "$HOME": "'$HOME'"} {
		if got := shellWord(in); got != want {
			t.Errorf("%q is %s, want %s", in, got, want)
		}
		if out, err := exec.Command("sh", "-c", "printf %s "+shellWord(in)).Output(); err != nil || string(out) != in {
			t.Errorf("a shell takes %s for %q: %v", shellWord(in), out, err)
		}
	}
}

// near is a path as its person may give it, from where they are.
func near(t *testing.T, path string) string {
	t.Helper()
	here, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	path, err = filepath.Rel(here, path)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func lookPath(t *testing.T, name string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		t.Fatal(err)
	}
	return path
}
