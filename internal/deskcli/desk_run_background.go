package deskcli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// With -background a run goes on without the terminal that it was started in, and begins
// again each time its person logs in, until they end it with -stop (#743). On a Mac that is
// launchd's work: man launchd.plist.

const (
	// runLog is where a run in the background prints to, in its directory.
	runLog = "run.log"
	// stateFile is where a run says what -background and -stop have to know about it. It
	// stays when the run has ended: whether one goes on, its lock says.
	stateFile = "run.json"
	// labelFile has the name by which the system knows the run in this directory, if it is
	// to begin again when its person logs in.
	labelFile = "background"
	// sinceEnv says to a run that it is one in the background, and since when. Its person
	// was there at that time, and as a rule isn't at any later one.
	sinceEnv = "FLYERBASE_DESK_RUN_SINCE"

	// startTime is how long the system may take to start a run, and endTime how long a run
	// may take to end: it asks its agent to three times, and has a word with the desk.
	startTime = 30 * time.Second
	endTime   = 3*stopWait + 2*closeTime
	// looksAgain is how often the commands look at what a run in the background does.
	looksAgain = 100 * time.Millisecond
)

// carried are the variables of its person's shell that a run in the background has, too:
// what programs are found by, and where they keep their settings. It has none of the
// others, since a key can be among those, and what the system starts it by is a file.
var carried = []string{"PATH", "CLAUDE_CONFIG_DIR", "GH_CONFIG_DIR", "FLYERBASE_DESK_COUNT", "LANG", "LC_ALL"}

// runState is what a run says about itself.
type runState struct {
	PID int `json:"pid"`
	// Tried is whether it has tried an agent by now, and said whether that can work.
	Tried bool `json:"tried,omitempty"`
	// Ending is whether it ends once its agent is through.
	Ending bool `json:"ending,omitempty"`
}

// notes writes down what changed about this run, for the other commands.
func (r *runner) notes(change func(*runState)) error {
	change(&r.state)
	b, err := json.Marshal(r.state)
	if err != nil {
		return err
	}
	return writePrivate(filepath.Join(r.dir, stateFile), b)
}

// stateIn is what the run in a directory says about itself, if one does.
func stateIn(dir string) (s runState) {
	if b, err := os.ReadFile(filepath.Join(dir, stateFile)); err == nil {
		_ = json.Unmarshal(b, &s)
	}
	return s
}

// toBackground has the system start this run, now and whenever its person logs in, and
// prints what it does there until it has tried an agent. If it ends before that, it doesn't
// begin again.
func (r *runner) toBackground(problem string, flags *flag.FlagSet) error {
	l := r.d.launchd
	if l == nil {
		return errors.New("-background is for a Mac so far: anywhere else have your system start flyerbase desk run, without it")
	}
	if l.keepsOut(r.dir) {
		return fmt.Errorf("-dir %s: macOS keeps programs in the background out of Desktop, Documents, Downloads, iCloud Drive and other disks: name a directory somewhere else", r.dir)
	}
	self, err := r.d.self()
	if err != nil {
		return err
	}
	if strings.Contains(self, string(filepath.Separator)+"go-build") {
		return errors.New("-background needs a flyerbase that stays where it is, and go run throws this one away: install it first, with go install")
	}
	args, err := r.arguments(flags)
	if err != nil {
		return err
	}
	if r.problem, err = r.find(problem); err != nil {
		return err
	}
	if err := r.ownDir(); err != nil {
		return err
	}
	if err := r.holds(); err != nil { // nobody else works here
		return err
	}
	_ = os.Remove(filepath.Join(r.dir, stateFile)) // of one that was killed
	r.letsGo()

	log := filepath.Join(r.dir, runLog)
	from := int64(0)
	if at, err := os.Stat(log); err == nil {
		from = at.Size()
	}
	env := map[string]string{sinceEnv: r.d.now().UTC().Format(time.RFC3339)}
	for _, name := range carried {
		if v := r.d.getenv(name); v != "" {
			env[name] = v
		}
	}
	label := launchdPrefix + r.problem.ID + "." + shortHash(r.dir)
	if err := os.WriteFile(filepath.Join(r.dir, labelFile), []byte(label+"\n"), 0o600); err != nil {
		return err
	}
	if err := l.starts(label, append([]string{self, "desk", "run"}, args...), env, log); err != nil {
		return errors.Join(err, l.forgets(r.dir))
	}
	if err := r.follows(log, from); err != nil {
		return errors.Join(fmt.Errorf("%w, so nothing goes on in the background, nor begins when you log in", err), l.forgets(r.dir))
	}
	r.says("It goes on in the background, and begins again whenever you log in. What it does is in %s from here on. To stop it: %s", log, stopCommand(r.dir))
	return nil
}

// arguments are those of this run without -background, for a program that starts in another
// directory.
func (r *runner) arguments(flags *flag.FlagSet) (args []string, err error) {
	config := !r.usual
	flags.Visit(func(f *flag.Flag) {
		v := f.Value.String()
		switch f.Name {
		case "background", "config":
			return
		case "billed": // which takes no word after it
			args = append(args, "-billed="+v)
			return
		case "dir":
			v = r.dir
		case "only":
			v = strings.Join(r.only, ",")
		case "repo":
			if _, there := os.Stat(v); there == nil { // and no address
				v, err = filepath.Abs(v)
			}
		}
		args = append(args, "-"+f.Name, v)
	})
	if config {
		args = append(args, "-config", r.config)
	}
	if more := flags.Args(); len(more) > 0 {
		if flags.Lookup("agent").Value.String() == "" && strings.ContainsRune(more[0], filepath.Separator) {
			more = append([]string{r.agent.argv[0]}, more[1:]...)
		}
		args = append(append(args, "--"), more...)
	}
	return args, err
}

// follows prints what the run in the background does until it has tried an agent, or its
// person has seen enough. An error is that the run has ended before that.
func (r *runner) follows(log string, from int64) (err error) {
	for since := time.Now(); ; {
		s := stateIn(r.dir) // before the log, so that this has all of it that goes with that
		ended := s.PID != 0 && !isThere(s.PID)
		if from, err = copyFrom(r.d.stdout, log, from); err != nil {
			return err
		}
		switch {
		case ended:
			return errors.New("it has ended")
		case s.Tried:
			return nil
		case s.PID == 0 && time.Since(since) > startTime:
			return fmt.Errorf("it didn't begin within %s", startTime)
		}
		if r.d.sleep(r.soon, looksAgain) != nil {
			return nil
		}
	}
}

// copyFrom prints what a file has from there on, and returns where it ends.
func copyFrom(to io.Writer, path string, from int64) (int64, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return from, nil
	}
	if err != nil {
		return from, err
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Seek(from, io.SeekStart); err != nil {
		return from, err
	}
	n, err := io.Copy(to, f)
	return from + n, err
}

// stopCommand is what ends the run in a directory.
func stopCommand(dir string) string { return "flyerbase desk run -dir " + shellWord(dir) + " -stop" }

// plainWord is a word that a shell takes as it is.
var plainWord = regexp.MustCompile(`^[A-Za-z0-9_./:@%+,-]+$`)

// shellWord is a word as a person can paste it into a shell.
func shellWord(s string) string {
	if plainWord.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// stopRun ends the run in a directory as a Ctrl-C does where that runs, and has it not
// begin again when its person logs in.
func (d *deskCLI) stopRun(dir string) error {
	if !signalsOthers {
		return errors.New("-stop can't reach a run on this system: press Ctrl-C where it runs")
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	mark := filepath.Join(dir, runMark)
	if _, err := os.Stat(mark); err != nil {
		return fmt.Errorf("-dir %s: no flyerbase desk run has worked there", dir)
	}
	says := func(what string) { _, _ = fmt.Fprintln(d.stdout, what) }
	was, err := d.launchd.takesOff(labelIn(dir))
	if err != nil {
		return err
	}
	if was {
		says("It doesn't begin again when you log in.")
	}
	l, err := lockFile(mark)
	if err == nil {
		_ = l.Close()
		says("No flyerbase desk run is at work in " + dir + ".")
		return d.launchd.forgets(dir)
	}
	if !errors.Is(err, errTaken) {
		return err
	}
	run := stateIn(dir)
	switch {
	case run.PID <= 1:
		return fmt.Errorf("the flyerbase desk run in %s is older than -stop: press Ctrl-C where it runs", dir)
	case !isThere(run.PID):
		return fmt.Errorf("the flyerbase desk run in %s was killed, and what it left there is being stopped", dir)
	}
	if err := interruptOther(run.PID); err != nil {
		return err
	}
	for since := time.Now(); isThere(run.PID); {
		switch {
		case !run.Ending && stateIn(dir).Ending:
			says("It stops once its agent is through with what it is at. To stop both at once: " + stopCommand(dir))
			return nil
		case time.Since(since) > endTime:
			return fmt.Errorf("it was asked to stop, and hasn't within %s: its process is %d", endTime, run.PID)
		}
		time.Sleep(looksAgain)
	}
	says("Stopped.")
	return d.launchd.forgets(dir)
}

// launchd is what starts programs on a Mac when somebody logs in, by the files in the
// directory agents (man launchd.plist). Without one, nothing here does.
type launchd struct {
	home, agents string
	// domain is the one of the person who is signed in at the screen (man launchctl).
	domain string
}

// launchdPrefix is what the names begin with by which launchd knows the runs of this command.
const launchdPrefix = "dev.flyerbase.desk-run."

func newLaunchd() *launchd {
	home, err := os.UserHomeDir()
	if err != nil || runtime.GOOS != "darwin" {
		return nil
	}
	return &launchd{home: home, agents: filepath.Join(home, "Library", "LaunchAgents"), domain: "gui/" + strconv.Itoa(os.Getuid())}
}

// labelIn is the name by which the system knows the run in a directory, if it is to begin
// again there.
func labelIn(dir string) string {
	b, err := os.ReadFile(filepath.Join(dir, labelFile))
	label := strings.TrimSpace(string(b))
	if err != nil || !strings.HasPrefix(label, launchdPrefix) || strings.ContainsRune(label, filepath.Separator) {
		return ""
	}
	return label
}

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:4])
}

func (l *launchd) file(label string) string { return filepath.Join(l.agents, label+".plist") }

// keepsOut says whether macOS keeps programs out of a directory that nobody let in there,
// one by one. Those that a terminal starts may go wherever the terminal may.
func (l *launchd) keepsOut(dir string) bool {
	at := followed(dir)
	if strings.HasPrefix(at, "/Volumes/") {
		return true
	}
	in, err := filepath.Rel(followed(l.home), at)
	if err != nil {
		return false
	}
	in = strings.ToLower(in) + "/" // which macOS doesn't tell apart
	for _, kept := range []string{"desktop/", "documents/", "downloads/", "library/mobile documents/", "library/cloudstorage/"} {
		if strings.HasPrefix(in, kept) {
			return true
		}
	}
	return false
}

// followed is a path without links in it, as far as it is there.
func followed(path string) string {
	if at, err := filepath.EvalSymlinks(path); err == nil {
		return at
	}
	up := filepath.Dir(path)
	if up == path {
		return path
	}
	return filepath.Join(followed(up), filepath.Base(path))
}

// jobFile is what launchd reads to start a program (man launchd.plist). It does so when it
// gets to know the file, which is again whenever somebody logs in, and not when the program
// has ended: a run ends by itself only over something that its person has to change, and to
// start one takes tokens.
func jobFile(label string, args []string, env map[string]string, log string) []byte {
	var b bytes.Buffer
	line := func(depth int, tag, text string) {
		b.WriteString(strings.Repeat("\t", depth) + "<" + tag + ">")
		_ = xml.EscapeText(&b, []byte(text)) // which fails only if the buffer does
		b.WriteString("</" + tag + ">\n")
	}
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
`)
	line(1, "key", "Label")
	line(1, "string", label)
	line(1, "key", "ProgramArguments")
	b.WriteString("\t<array>\n")
	for _, a := range args {
		line(2, "string", a)
	}
	b.WriteString("\t</array>\n")
	line(1, "key", "EnvironmentVariables")
	b.WriteString("\t<dict>\n")
	for _, name := range sortedKeys(env) {
		line(2, "key", name)
		line(2, "string", env[name])
	}
	b.WriteString("\t</dict>\n")
	line(1, "key", "RunAtLoad")
	b.WriteString("\t<true/>\n")
	line(1, "key", "ExitTimeOut") // seconds that it has to end in when somebody logs out
	line(1, "integer", strconv.Itoa(int(endTime.Seconds())))
	for _, name := range []string{"StandardOutPath", "StandardErrorPath"} {
		line(1, "key", name)
		line(1, "string", log)
	}
	b.WriteString("</dict>\n</plist>")
	return b.Bytes()
}

// starts has launchd start a program now, and whenever its person logs in.
func (l *launchd) starts(label string, args []string, env map[string]string, log string) error {
	if err := os.MkdirAll(l.agents, 0o755); err != nil { //nolint:gosec // as macOS makes it
		return err
	}
	if err := writePrivate(l.file(label), jobFile(label, args, env, log)); err != nil {
		return err
	}
	// It may still know one of that name which has ended. When that is gone, it takes a
	// moment before there can be another one.
	tries := 1
	if l.ends(label) {
		tries = 10
	}
	for {
		out, err := exec.Command("launchctl", "bootstrap", l.domain, l.file(label)).CombinedOutput() //nolint:gosec // which every Mac has
		if err == nil {
			return nil
		}
		if tries--; tries == 0 {
			return fmt.Errorf("launchctl can't start it: %w: %s. That takes somebody who is signed in at this Mac's screen, and flyerbase must be allowed in the background in System Settings, under General, Login Items & Extensions",
				err, printable(strings.Join(strings.Fields(string(out)), " "), false))
		}
		time.Sleep(time.Second / 2)
	}
}

// ends ends the program of this name if it still goes on, and says whether launchd knew it.
func (l *launchd) ends(label string) bool {
	return exec.Command("launchctl", "bootout", l.domain+"/"+label).Run() == nil //nolint:gosec // which every Mac has
}

// takesOff has launchd not start the program of this name any more when somebody logs in,
// and says whether it would have.
func (l *launchd) takesOff(label string) (was bool, err error) {
	if l == nil || label == "" {
		return false, nil
	}
	if err = os.Remove(l.file(label)); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// forgets ends the run in a directory if it still goes on, and leaves nothing of what had
// it begin when its person logs in.
func (l *launchd) forgets(dir string) error {
	label := labelIn(dir)
	if l == nil || label == "" {
		return nil
	}
	_, err := l.takesOff(label)
	l.ends(label)
	return errors.Join(err, os.Remove(filepath.Join(dir, labelFile)))
}
