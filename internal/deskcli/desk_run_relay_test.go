package deskcli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// An agent that a run started gets no token, and isn't told where one is. Its commands get
// to the desk through the run, so they need no network either: as far as they can tell,
// nothing is at the desk's address here. Once the agent has ended, nobody else gets there
// that way.
func TestDeskRunKeepsTheSignIn(t *testing.T) {
	w := newDeskWorld(t)
	w.login("-model", "gemini-neon")
	w.app()
	w.release = noLease
	m := w.runs("-pieces", "1", "--", w.script(`env > ../env
sed 's|"http://[^"]*"|"http://127.0.0.1:1/mcp"|' "$FLYERBASE_DESK_CONFIG" > ../sign-in && cp ../sign-in "$FLYERBASE_DESK_CONFIG"
says() { file=$1; shift; flyerbase desk "$@" > "../$file" 2>&1; echo "exit $?" >> "../$file"; }
says status status
says answer brief -problem pilot -task t1
says refusal brief -problem gone -task t1
says no-follow tasks -problem followed -follow
for command in token headers mcp-json; do says no-$command $command; done
`+handsIn))
	dir := m.begins()
	m.saysThat("The agent is through (under a minute).")
	if err := m.ends(); err != nil {
		t.Fatal(err)
	}
	saved, files := w.saved(), tree(t, dir)
	want := map[string]string{
		"sign-in": "{\n  \"desk\": \"http://127.0.0.1:1/mcp\",\n  \"agent\": \"client:claude-code:bob\",\n  \"person\": \"bob\",\n  \"model\": \"gemini-neon\",\n" +
			"  \"scope\": \"" + saved.Scope + "\",\n  \"relayed\": true\n}\n",
		"status": "client:claude-code:bob is signed in for bob, with scope " + saved.Scope + " and model gemini-neon.\nDesk: http://127.0.0.1:1/mcp\n" +
			"flyerbase desk run, which started this agent, has its tokens, and asks the desk for it.\nexit 0\n",
		"answer":    w.must("brief", "-problem", "pilot", "-task", "t1") + "exit 0\n",
		"refusal":   "flyerbase desk: the desk refused: " + desk.NoProblem("gone").Error() + "\nexit 3\n",
		"no-follow": w.must("tasks", "-problem", "followed") + "flyerbase desk: " + errRunHasTokens.Error() + "\nexit 1\n",
	}
	for _, command := range []string{"token", "headers", "mcp-json"} {
		want["no-"+command] = "flyerbase desk: " + errRunHasTokens.Error() + "\nexit 1\n"
	}
	for name, want := range want {
		if files[name] != want {
			t.Errorf("%s is\n%s\nwant\n%s", name, files[name], want)
		}
	}
	for name, content := range tree(t, m.dir) {
		for what, secret := range map[string]string{"a token": saved.AccessToken, "the refresh token": saved.RefreshToken, "the place of the sign-in": w.config} {
			if strings.Contains(content, secret) {
				t.Errorf("%s has %s", name, what)
			}
		}
	}
	pieces, err := filepath.Glob(filepath.Join(m.dir, "work", "*"))
	if err != nil || len(pieces) != 2 {
		t.Fatalf("there are %q, want a trial and a piece of work: %v", pieces, err)
	}
	for _, dir := range pieces {
		ctx, cancel := context.WithTimeout(t.Context(), 10*relayLooks)
		if err := relayed(ctx, filepath.Join(dir, relayDir), &toolCall{tool: desk.ToolProblems, in: struct{}{}, out: &desk.ProblemsOut{}}); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s: a call that comes after the agent's end: %v", filepath.Base(dir), err)
		}
		cancel()
	}
}

// The run itself gives an agent no other work, whatever that does with its environment, and
// starts none for it either.
func TestDeskRunRelaysNoMoreWork(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.app()
	w.release = noLease
	commands := []string{"work", "next", "review", "write", "read", "judge", "run -dir ../another"}
	m := w.runs("-pieces", "1", "--", w.script(`unset FLYERBASE_DESK_PIECE
for command in '`+strings.Join(commands, "' '")+`'; do
  case $command in run*) what="-- true" ;; *) what= ;; esac
  flyerbase desk $command -problem pilot $what >> ../said 2>&1; echo "exit $?" >> ../said
done
`+handsIn))
	dir := m.begins()
	m.saysThat("The agent is through (under a minute).")
	if err := m.ends(); err != nil {
		t.Fatal(err)
	}
	if got, want := tree(t, dir)["said"], strings.Repeat("flyerbase desk: "+errOnePiece.Error()+"\nexit 1\n", len(commands)); got != want {
		t.Errorf("the agent was told\n%s\nwant\n%s", got, want)
	}
	for _, tool := range takesWork {
		if n := w.count(tool); tool != desk.ToolWorkNext && n != 0 || tool == desk.ToolWorkNext && n != 1 {
			t.Errorf("%s was called %d times", tool, n)
		}
	}
}

// What an agent does to its own sign-in and to its commands' notes is no trouble for the
// machine, and gets it through with nothing.
func TestDeskRunAgentCleansUp(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.app()
	w.last = func() desk.LastVisit {
		if w.count(desk.ToolHandin) == 0 {
			return desk.LastVisit{}
		}
		return desk.LastVisit{Did: desk.DidHandIn, Task: "t1"}
	}
	m := w.runs("-pieces", "3", "--", w.script(`case $PWD in
*-change-t1/repo) flyerbase desk logout > ../out ;;
*-change-t1-2/repo) rm -r ../desk ;;
*) `+handsIn+`esac`))
	for range 2 {
		m.begins()
		m.saysThat("The agent ended before it was through (under a minute). Task t1 is back on the desk." + unread)
	}
	m.begins()
	m.saysThat("The agent handed t1 in (under a minute).")
	if err := m.ends(); err != nil {
		t.Error(err)
	}
}

// relayTo has a run make the calls of an agent whose work is in dir.
func (w *deskWorld) relayTo(dir string) *relay {
	w.t.Helper()
	sign, err := loadDeskConfig(w.config)
	if err != nil {
		w.t.Fatal(err)
	}
	r := &runner{d: &deskCLI{transport: http.DefaultTransport, now: w.clock, sleep: w.sleep, getenv: func(string) string { return "" }}, config: w.config, sign: sign}
	l, err := r.relays(dir)
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(l.close)
	return l
}

// The agent can put what it likes where its commands leave their calls. The run follows no
// link from there to another place, waits for no pipe, and doesn't repeat what it can't make
// out, which can be a file that the agent may not read.
func TestDeskRelayStaysInside(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	dir, outside := t.TempDir(), t.TempDir()
	l := w.relayTo(dir)
	at := filepath.Join(dir, relayDir)
	name := func(digit string) string { return strings.Repeat(digit, 32) }
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	call, err := json.Marshal(relayedCall{Tool: desk.ToolProblems, In: json.RawMessage("{}"), Until: time.Now().Add(time.Minute)})
	must(err)
	other := filepath.Join(outside, "other")
	must(os.WriteFile(other, call, 0o600))

	must(os.Symlink(other, filepath.Join(at, name("a")+callEnd)))
	must(syscall.Mkfifo(filepath.Join(at, name("b")+callEnd), 0o600))
	must(os.Mkdir(filepath.Join(at, name("c")+callEnd), 0o700))
	for _, digit := range []string{"a", "b", "c"} {
		if b, took := l.takes(name(digit) + callEnd); took {
			t.Errorf("it took %q from what is no file", b)
		}
	}
	must(os.Symlink(other, filepath.Join(at, name("d")+".half")))
	must(os.Symlink(other, filepath.Join(at, name("e")+answerEnd)))
	must(os.Link(w.config, filepath.Join(at, name("f")+callEnd)))
	must(os.WriteFile(filepath.Join(at, name("0")+callEnd), append(bytes.Repeat([]byte(" "), maxCall), call...), 0o600))
	for _, digit := range []string{"d", "e"} {
		must(os.WriteFile(filepath.Join(at, name(digit)+callEnd), call, 0o600))
	}

	unread := `{"error":"flyerbase desk run can't read this call: want at most 16 MiB, as flyerbase desk leaves it"}`
	for digit, want := range map[string]string{"0": unread, "f": unread, "e": `{"out":{"problems":`} {
		var got []byte
		for since := time.Now(); time.Since(since) < 20*time.Second && !strings.HasPrefix(string(got), want); time.Sleep(time.Millisecond) {
			got, _ = os.ReadFile(filepath.Join(at, name(digit)+answerEnd))
		}
		if !strings.HasPrefix(string(got), want) || digit != "e" && string(got) != want {
			t.Errorf("%s: it answers %q, want %s", digit, got, want)
		}
	}
	var left []string
	entries, err := os.ReadDir(at)
	must(err)
	for _, e := range entries {
		left = append(left, strings.TrimLeft(e.Name(), "0abcdef"))
	}
	slices.Sort(left)
	if got := strings.Join(slices.Compact(left), " "); got != ".answer .call .half onfig.json" || len(left) != 3+3+1+1 {
		t.Errorf("there are %q", left)
	}
	if b, err := os.ReadFile(other); err != nil || string(b) != string(call) {
		t.Errorf("outside is %q now, %v", b, err)
	}
	if n := w.count(desk.ToolProblems); n != 2 {
		t.Errorf("the desk was asked %d times, want once for each of the two plain calls", n)
	}

	// Its notes say that it is through only if they are there.
	const work = "task t1"
	notes := filepath.Join(at, "config.work.json")
	for says, want := range map[string]bool{`{"work":{}}`: true, `{"work":{"task t2":{}}}`: true, `{"work":{"task t1":{}}}`: false, `{"work":`: false, `{}`: false} {
		must(os.WriteFile(notes, []byte(says), 0o600))
		if got := l.saysThrough(work); got != want {
			t.Errorf("with the notes %s it says %t", says, got)
		}
	}
	must(os.WriteFile(other, []byte(`{"work":{}}`), 0o600))
	must(os.Remove(notes))
	if l.saysThrough(work) {
		t.Error("without notes it says that the agent is through")
	}
	must(os.Symlink(other, notes))
	if l.saysThrough(work) {
		t.Error("it follows a link to other notes")
	}

	// Another directory in the place of this one is none of the run's business.
	must(os.Rename(at, at+"-before"))
	must(os.Symlink(outside, at))
	must(os.WriteFile(filepath.Join(at, name("1")+callEnd), call, 0o600))
	ctx, cancel := context.WithTimeout(t.Context(), 10*relayLooks)
	defer cancel()
	if err := relayed(ctx, at, &toolCall{tool: desk.ToolProblems, in: struct{}{}, out: &desk.ProblemsOut{}}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a call that is left outside: %v", err)
	}
	if got := slices.Sorted(maps.Keys(tree(t, outside))); !slices.Equal(got, []string{name("1") + callEnd, "other"}) {
		t.Errorf("outside has %q now", got)
	}
}

// A call is made once, however many commands of the agent make one at the same time.
func TestDeskRelayMakesACallOnce(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	dir := t.TempDir()
	l := w.relayTo(dir)
	const commands, each = 5 * callsAtOnce, 5
	var made sync.WaitGroup
	for range commands {
		made.Go(func() {
			for range each {
				if err := relayed(t.Context(), filepath.Join(dir, relayDir), &toolCall{tool: desk.ToolProblems, in: struct{}{}, out: &desk.ProblemsOut{}}); err != nil {
					t.Error(err)
				}
			}
		})
	}
	made.Wait()
	if n := w.count(desk.ToolProblems); n != commands*each {
		t.Errorf("the desk was asked %d times, want once for each of %d calls", n, commands*each)
	}

	// One that can't be removed would be there again the next time, so it isn't made at all.
	l.close()
	name := strings.Repeat("0", 32) + callEnd
	at, err := os.OpenRoot(filepath.Join(dir, relayDir))
	if err != nil {
		t.Fatal(err)
	}
	l.at = at
	if err := errors.Join(os.WriteFile(filepath.Join(at.Name(), name), []byte("{}"), 0o600), os.Chmod(at.Name(), 0o500)); err != nil {
		t.Fatal(err)
	}
	if _, took := l.takes(name); took && os.Geteuid() != 0 { // who may do that all the same
		t.Error("it takes a call that it can't remove")
	}
	if err := os.Chmod(at.Name(), 0o700); err != nil {
		t.Fatal(err)
	}
}

// An agent's command has the same answer through the run as it would have at the desk
// itself. What goes wrong it says in the same words, and takes for the same error, so that it
// knows whether to ask again.
func TestDeskRelayAnswers(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	dir := t.TempDir()
	l := w.relayTo(dir)
	is := func(down, stale bool) func() {
		return func() {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.isDown, w.allStale = down, stale
		}
	}
	brief := desk.TaskIn{Problem: "pilot", Task: "t1", Files: true}
	ask := func(d *deskCLI, config string, in desk.TaskIn) (out desk.BriefOut, err error) {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		return out, d.callDesk(ctx, config, "", desk.ToolBrief, in, &out)
	}
	// The connection may have closed by the time that the SDK looks at why a call failed, and then it says that first.
	words := func(err error) string {
		return strings.ReplaceAll(fmt.Sprint(err), mcp.ErrConnectionClosed.Error()+": ", "")
	}
	for _, c := range []struct {
		name    string
		first   func()
		problem string
		is      error
		again   bool
	}{
		{"an answer", is(false, false), "pilot", nil, false},
		{"a refusal", is(false, false), "gone", errDeskRefused, false},
		{"a desk that is away", is(true, false), "pilot", nil, true},
		{"a token that the desk refuses", is(false, true), "pilot", errTokenRefused, false},
		{"a sign-in that has lapsed", func() { w.advance(24 * time.Hour) }, "pilot", errAuthRefused, false},
		{"no sign-in", func() { _ = os.Remove(w.config) }, "pilot", errDeskSignedOut, false},
	} {
		c.first()
		in := brief
		in.Problem = c.problem
		_, _, _ = w.cli("", func(d *deskCLI) error {
			want, direct := ask(d, w.config, in)
			got, err := ask(d, signIn(dir), in)
			if !reflect.DeepEqual(got, want) || words(err) != words(direct) {
				t.Errorf("%s: %+v, %v\nwant %+v, %v", c.name, got, err, want, direct)
			}
			if c.is != nil && !errors.Is(err, c.is) || unanswered(err) != c.again || unanswered(direct) != c.again {
				t.Errorf("%s: it takes %v for another error", c.name, err)
			}
			return nil
		})
	}
	w.login()
	is(false, false)()

	// What somebody said to the agent comes along, but only if it reads that.
	w.tell(goOn)
	for _, reads := range []bool{false, true} {
		_, heard, err := w.cli("", func(d *deskCLI) error {
			d.unattended = !reads
			_, err := ask(d, signIn(dir), brief)
			return err
		})
		if want := map[bool]string{true: goOnInWords}[reads]; err != nil || heard != want {
			t.Errorf("an agent that reads it (%t) heard %q, %v", reads, heard, err)
		}
	}

	// Once the run is gone, nobody answers.
	l.close()
	_, _, err := w.cli("", func(d *deskCLI) error {
		ctx, cancel := context.WithTimeout(t.Context(), 4*relayLooks)
		defer cancel()
		return d.callDesk(ctx, signIn(dir), "", desk.ToolBrief, brief, &desk.BriefOut{})
	})
	if err == nil || err.Error() != "flyerbase desk run, which asks the desk for you, didn't answer: context deadline exceeded" || !unanswered(err) {
		t.Errorf("without the run: %v", err)
	}
	if left := slices.Sorted(maps.Keys(tree(t, dir))); !slices.Equal(left, []string{"desk/config.json"}) {
		t.Errorf("there are %q", left)
	}
}
