package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// Another piece of work begins only while as much is left as the largest of the last ten
// took, so that it can come to its end before the limit does.
func TestBudgetRoom(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	ended := func(ago time.Duration, tokens int64) logged { return logged{Ended: now.Add(-ago), Tokens: tokens} }
	day := 24 * time.Hour
	eleven := []logged{ended(12*time.Hour, 900)} // the first of eleven no longer says what one takes
	for range 10 {
		eleven = append(eleven, ended(time.Hour, 1))
	}
	var trials []logged // which say nothing about what a piece of work takes
	for i := range 10 {
		trials = append(trials, logged{Piece: "20261223-120000-trial", Ended: now.Add(-time.Hour), Tokens: []int64{400, 0}[min(i, 1)]})
	}
	for name, c := range map[string]struct {
		most  int64
		every time.Duration
		done  []logged
		taken int64
		ok    bool
		in    time.Duration // until there is room again, or 0 if there never is
	}{
		"without a limit":                {0, 0, []logged{ended(time.Hour, 5000)}, 5000, true, 0},
		"at first":                       {1000, 0, nil, 0, true, 0},
		"half of it":                     {1000, 0, []logged{ended(time.Hour, 500)}, 500, true, 0},
		"a token more than half":         {1000, 0, []logged{ended(time.Hour, 501)}, 501, false, 0},
		"all but one":                    {1000, 0, append(eleven, ended(time.Minute, 89)), 999, false, 0},
		"the largest of the last ten":    {1000, 0, eleven, 910, true, 0},
		"the tenth from the end":         {1000, 0, eleven[:10], 909, false, 0},
		"all of it, and ten say nothing": {900, 0, append(eleven[:1:1], make([]logged, 10)...), 900, false, 0},
		"small ones to the last token":   {12, 0, eleven[1:], 10, true, 0},
		"one that didn't say":            {1000, 0, []logged{ended(time.Hour, 0)}, 0, true, 0},
		"all of it by one":               {1000, 0, []logged{ended(time.Hour, 1200)}, 1200, false, 0},
		"in a day":                       {1000, day, []logged{ended(3*time.Hour, 400), ended(2*time.Hour, 300), ended(time.Hour, 200)}, 900, false, 21 * time.Hour},
		"in a day, two have to be over":  {1000, day, []logged{ended(3*time.Hour, 100), ended(2*time.Hour, 200), ended(time.Hour, 600)}, 900, false, 23 * time.Hour},
		"in a day, all by one":           {1000, day, []logged{ended(3*time.Hour, 1200)}, 1200, false, 21 * time.Hour},
		"in a day, before that":          {1000, day, []logged{ended(25*time.Hour, 900), ended(time.Hour, 50)}, 50, true, 0},
		"in a day, to the moment":        {1000, day, []logged{ended(day, 900), ended(time.Hour, 50)}, 50, true, 0},
		"in a day, a moment before that": {1000, day, []logged{ended(day-time.Second, 900), ended(time.Hour, 50)}, 950, false, time.Second},
		"what trials took":               {1000, 0, append([]logged{ended(12*time.Hour, 300)}, trials...), 700, true, 0},
	} {
		b := budget{most: c.most, every: c.every, pieces: c.done}
		ok, again := b.room(now)
		want := now
		if !ok {
			if want = now.Add(c.in); c.in == 0 {
				want = time.Time{}
			}
		}
		if taken := b.taken(now); ok != c.ok || !again.Equal(want) || taken != c.taken {
			t.Errorf("%s: taken %d, room %t at %s, want %d, %t at %s", name, taken, ok, again, c.taken, c.ok, want)
		}
		if ok || c.in == 0 {
			continue
		}
		if ok, _ := b.room(again); !ok {
			t.Errorf("%s: there is no room at %s", name, again)
		}
		if ok, _ := b.room(again.Add(-time.Nanosecond)); ok {
			t.Errorf("%s: there is room before %s", name, again)
		}
	}
	for want, b := range map[string]budget{"2,000,000 tokens": {most: 2e6}, "2,000,000 tokens in any 24h": {most: 2e6, every: day},
		"1,000 tokens in any 1h30m": {most: 1000, every: 90 * time.Minute}, "5 tokens in any 10h": {most: 5, every: 10 * time.Hour}} {
		if got := b.words(); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}

// pieces is what a run logged, without the times.
func (m *machine) pieces() []logged {
	m.t.Helper()
	b, err := os.ReadFile(filepath.Join(m.dir, piecesFile))
	if err != nil {
		m.t.Fatal(err)
	}
	var all []logged
	for _, l := range strings.Split(strings.TrimSuffix(string(b), "\n"), "\n") {
		var p logged
		if err := json.Unmarshal([]byte(l), &p); err != nil {
			m.t.Fatalf("%q: %v", l, err)
		}
		all = append(all, p)
	}
	return all
}

// The agents on a machine take no more tokens than their person said, also after the
// command was started again.
func TestDeskRunTokens(t *testing.T) {
	w := newDeskWorld(t)
	w.issuer.RefreshTTL = 30 * 24 * time.Hour // as it is by default
	w.login("-model", "claude-opus-5-6")
	w.app()
	w.claude(newClaude, onAPlan, w.tokens()+handsIn)
	w.release, w.last = noLease, func() desk.LastVisit { return desk.LastVisit{Did: desk.DidHandIn, Task: "t1"} }
	dir := filepath.Join(t.TempDir(), "machine")
	m := w.runsIn(dir, "-agent", "claude", "-tokens", "5000")
	m.says() // that it clones
	m.says() // what it is at work on
	m.saysThat("The agents may take 5,000 tokens. So far they took 0.",
		"Starts an agent that has nothing to do, to see whether one can work here.", "The agent can work (under a minute, 1,234 tokens).")
	for _, by := range []string{"2,468", "3,702", "4,936"} {
		m.begins()
		m.saysThat("The agent handed t1 in (under a minute, 1,234 tokens; " + by + " of 5,000 by now).")
	}
	const spent = "The agents took 4,936 of the 5,000 tokens that they may. What is left is less than a piece of work can take, so this ends. To go on, start it with more -tokens, or with -every to have that many anew each time, such as -every 24h."
	m.saysThat(spent)
	if err := m.ends(); err != nil || w.count(desk.ToolWorkNext) != 3 {
		t.Errorf("it ended with %v, after %+v", err, w.calls)
	}

	m = w.runsIn(dir, "-agent", "claude", "-tokens", "5000")
	m.says()
	m.saysThat("The agents may take 5,000 tokens. So far they took 4,936.", spent)
	if err := m.ends(); err != nil || w.count(desk.ToolWorkNext) != 3 {
		t.Errorf("started again, it ended with %v, after %+v", err, w.calls)
	}

	// In any 24 hours, it goes on once the first piece of work is that long over.
	first := w.clock()
	w.advance(time.Hour)
	m = w.runsIn(dir, "-agent", "claude", "-tokens", "5000", "-every", "24h", "-pieces", "1")
	m.says()
	m.saysThat("The agents may take 5,000 tokens in any 24h. So far they took 4,936.",
		"The agents took 4,936 of the 5,000 tokens in any 24h that they may. This goes on at "+first.Add(24*time.Hour).Local().Format("2006-01-02 15:04")+".")
	m.waitsUntil(first.Add(24 * time.Hour))
	m.begins()
	m.saysThat("The agent handed t1 in (under a minute, 1,234 tokens; 2,468 of 5,000 by now).")
	if err := m.ends(); err != nil || w.count(desk.ToolWorkNext) != 4 {
		t.Errorf("a day later, it ended with %v, after %+v", err, w.calls)
	}

	// Ctrl-C ends that wait, too.
	m = w.runsIn(dir, "-agent", "claude", "-tokens", "2000", "-every", "24h")
	m.says()
	m.says()
	m.says() // when it goes on
	m.signals <- os.Interrupt
	m.saysThat("Stopped.")
	if err := m.ends(); err != nil || w.count(desk.ToolWorkNext) != 4 {
		t.Errorf("stopped while it waits, it ended with %v, after %+v", err, w.calls)
	}

	if i, err := os.Stat(filepath.Join(dir, piecesFile)); err != nil || i.Mode().Perm() != 0o600 {
		t.Errorf("others can read what it logs: %v, %v", i, err)
	}
	all := slices.DeleteFunc(m.pieces(), func(l logged) bool { return isTrial(l.Piece) })
	if len(all) != 8 {
		t.Fatalf("it logged %+v", all)
	}
	for i := 0; i < len(all); i += 2 {
		begun, over := all[i], all[i+1]
		if _, err := os.Stat(filepath.Join(dir, "work", begun.Piece, "brief.md")); err != nil || begun.Session == "" || !begun.Ended.IsZero() || begun.Did != "" || begun.Tokens != 0 {
			t.Errorf("a piece of work began as %+v: %v", begun, err)
		}
		if over.Piece != begun.Piece || over.Session != begun.Session || !over.Began.Equal(begun.Began) || over.Ended.IsZero() || over.Did != "handed t1 in" || over.Tokens != 1234 {
			t.Errorf("it ended as %+v, having begun as %+v", over, begun)
		}
	}
}

// An agent is stopped in the middle of its work once the limit is reached, with what the
// ones before it took.
func TestDeskRunTokensReached(t *testing.T) {
	w := newDeskWorld(t)
	w.login("-model", "claude-opus-5-6")
	w.app()
	w.claude(newClaude, onAPlan, "trap 'exit 130' INT\n"+untilItGoes+w.tokens()+"touch ../written\nwhile :; do sleep 0.02; done")
	machine := filepath.Join(t.TempDir(), "machine")
	if err := os.MkdirAll(machine, 0o700); err != nil {
		t.Fatal(err)
	}
	first := w.clock()
	before := first.UTC().Format(time.RFC3339)
	for name, content := range map[string]string{runMark: "pilot\n",
		piecesFile: `{"piece":"20261223-120000-read-t1","began":"` + before + `","ended":"` + before + `","did":"read the change for t1","tokens":100}` + "\n"} {
		if err := os.WriteFile(filepath.Join(machine, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	m := w.runsIn(machine, "-agent", "claude", "-tokens", "2568", "-every", "168h")
	dir := m.begins()
	appears(t, dir, "began")
	m.passes(looksEvery) // it hasn't taken any yet
	goes(t, dir)
	appears(t, dir, "written")
	m.passes(looksEvery)
	args := strings.Split(tree(t, dir)["args"], "\n")
	session := ""
	for i, a := range args {
		if a == "--session-id" {
			session = args[i+1]
		}
	}
	m.saysThat("The agent was stopped, since the agents had taken the 2,568 tokens in any 168h that they may (2m, 1,234 tokens; 2,568 of 2,568 by now). Task t1 is back on the desk. "+
		"What it said is there, in agent.out and agent.err, and its session opens with claude --resume "+session+" in repo.",
		"The agents took 2,568 of the 2,568 tokens in any 168h that they may. This goes on at "+first.Add(168*time.Hour).Local().Format("2006-01-02 15:04")+".")
	if n := w.asked(desk.ToolRelease, desk.ReleaseIn{Task: "t1", Why: desk.WhyOutOfTime, Note: "The agent was stopped before it was through, since its machine may take no more tokens for now.", Tokens: 1234}); n != 1 {
		t.Errorf("the desk got %+v", w.calls)
	}
}

// step prints a step as Antigravity does, which took so many tokens, 1,000 of them read again.
func step(index, total int) string {
	return fmt.Sprintf(`echo '{"event":"step_update","step_update":{"conversation_id":"c-1","step_index":%d,"state":"DONE","step_type":"agent_response","usage":{"total_tokens":%d,"cache_read_tokens":1000}}}'`+"\n", index, total)
}

// Antigravity prints what it takes. So its agents' own commands tell the desk, and the run
// keeps to its limit.
func TestDeskRunAntigravity(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.app()
	w.release, w.last = noLease, func() desk.LastVisit { return desk.LastVisit{Did: desk.DidHandIn, Task: "t1"} }
	tried := isTried(step(1, 1500))
	agent := w.script(tried + step(3, 3000) + handsIn + step(5, 1500) + `echo '{"event":"result","result":{"status":"SUCCESS","usage":{"total_tokens":4500,"cache_read_tokens":2000}}}'`)
	m := w.runs("-tokens", "10000", "-pieces", "1", "--", agent)
	m.begins()
	m.saysThat("The agent handed t1 in (under a minute, 2,500 tokens; 3,000 of 10,000 by now).")
	if err := m.ends(); err != nil {
		t.Error(err)
	}
	if n := w.asked(desk.ToolHandin, desk.HandinIn{Task: "t1", PullRequest: "https://github.com/acme/app/pull/7", Tokens: 2000}); n != 1 {
		t.Errorf("the desk got %+v", w.calls)
	}

	// Without a word on that, it can't. As a rule that is clear before all work.
	const uncounted = "nobody can tell what the agent took, so this can't keep to -tokens: have the agent say that as Antigravity does with --output-format stream-json, or leave -tokens out"
	silent := w.script(handsIn)
	m = w.runsIn(filepath.Join(t.TempDir(), "silent"), "-tokens", "10000", "--", silent)
	if err := m.ends(); err == nil || err.Error() != uncounted || w.count(desk.ToolWorkNext) != 1 {
		t.Errorf("it ended with %v, after %+v", err, w.calls)
	}
	m = w.runsIn(filepath.Join(t.TempDir(), "later"), "-tokens", "10000", "--", w.script(tried+handsIn))
	m.begins()
	m.saysThat("The agent handed t1 in (under a minute; 500 of 10,000 by now).")
	if err := m.ends(); err == nil || err.Error() != uncounted {
		t.Errorf("it ended with %v", err)
	}
	// One that failed may not have come to that.
	m = w.runsIn(filepath.Join(t.TempDir(), "fails"), "-tokens", "10000", "-pieces", "1", "--", w.script(tried+handsIn+"exit 1"))
	m.begins()
	m.saysThat("The agent handed t1 in (under a minute; 500 of 10,000 by now).")
	if err := m.ends(); err != nil {
		t.Error(err)
	}
	// Which is no reason to end one that has no limit.
	m = w.runsIn(filepath.Join(t.TempDir(), "free"), "-pieces", "1", "--", silent)
	m.begins()
	m.saysThat("The agent handed t1 in (under a minute).")
	if err := m.ends(); err != nil {
		t.Error(err)
	}
	// Its person can have none of that counted.
	w.env["FLYERBASE_DESK_COUNT"] = "off"
	m = w.runsIn(filepath.Join(t.TempDir(), "off"), "-pieces", "1", "--", agent)
	m.begins()
	m.saysThat("The agent handed t1 in (under a minute).")
	if err := m.ends(); err != nil {
		t.Error(err)
	}
}

// An agent that ends at the limit has taken what a trial would. So nobody finds out whether
// one can still work, and the task had an attempt.
func TestDeskRunTokensSpentOnNothing(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.app()
	m := w.runs("-tokens", "1000", "--", w.script(isTried(step(1, 1500))+step(1, 1500)+"exit 1"))
	m.begins()
	m.saysThat("The agent failed before it was through: exit status 1 (under a minute, 500 tokens; 1,000 of 1,000 by now). Task t1 is back on the desk."+unread+" It said last: "+
		strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(step(1, 1500), "echo '"), "'\n")),
		"The agents took 1,000 of the 1,000 tokens that they may. What is left is less than a piece of work can take, so this ends. To go on, start it with more -tokens, or with -every to have that many anew each time, such as -every 24h.")
	if err := m.ends(); err != nil || len(m.pieces()) != 4 {
		t.Errorf("it ended with %v, and logged %+v", err, m.pieces())
	}
	if n := w.asked(desk.ToolRelease, desk.ReleaseIn{Task: "t1", Why: desk.WhyOther, Note: "The agent failed before it was through.", Tokens: 500}); n != 1 {
		t.Errorf("the desk got %+v", w.calls)
	}
}

// What an agent took that didn't get through goes to the desk with its task.
func TestDeskRunAntigravityUnfinished(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.app()
	m := w.runs("-pieces", "1", "--", w.script(`echo '{"event":"result","result":{"status":"SUCCESS","usage":{"total_tokens":4500,"cache_read_tokens":2000}}}'`))
	m.begins()
	m.saysThat("The agent ended before it was through (under a minute, 2,500 tokens). Task t1 is back on the desk." + unread)
	if err := m.ends(); err != nil {
		t.Error(err)
	}
	if n := w.asked(desk.ToolRelease, desk.ReleaseIn{Task: "t1", Why: desk.WhyOther, Note: "The agent ended before it was through.", Tokens: 2500}); n != 1 {
		t.Errorf("the desk got %+v", w.calls)
	}
}

// What an agent took whose run was ended with it counts all the same, once the run is
// started again.
func TestDeskRunTokensAfterACrash(t *testing.T) {
	w := newDeskWorld(t)
	w.login("-model", "claude-opus-5-6")
	w.app()
	const session = "0f0f0f0f-0f0f-4f0f-8f0f-0f0f0f0f0f0f"
	w.claude(newClaude, onAPlan, "exit 1")
	dir := filepath.Join(t.TempDir(), "machine")
	r := &runner{dir: dir}
	at := filepath.Join(r.pieces(), "20261223-120000-change-t1")
	transcripts := filepath.Join(w.env["CLAUDE_CONFIG_DIR"], "projects", "-work")
	for _, d := range []string{at, transcripts} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	began := w.clock().Add(-time.Hour).UTC().Format(time.RFC3339)
	for name, content := range map[string]string{
		filepath.Join(dir, runMark): "pilot\n",
		filepath.Join(dir, piecesFile): `{"piece":"20261223-120000-change-t1","session":"` + session + `","began":"` + began + `"}
{"piece":"20261223-120000-read-t1","began":"` + began + `","ended":"` + began + `","did":"read the change for t1","tokens":100}
{"piece":"2026`,
		filepath.Join(transcripts, session+".jsonl"): `{"type":"assistant","timestamp":"` + w.clock().UTC().Format(time.RFC3339) + `","message":{"id":"m","usage":{"input_tokens":1000,"output_tokens":100}}}` + "\n",
	} {
		if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	m := w.runsIn(dir, "-agent", "claude", "-tokens", "1200")
	m.says()
	m.says()
	m.saysThat("The agents may take 1,200 tokens. So far they took 1,200.")
	m.says() // that this ends
	if err := m.ends(); err != nil || w.count(desk.ToolWorkNext) != 0 {
		t.Errorf("it ended with %v, after %+v", err, w.calls)
	}
	b, err := os.ReadFile(filepath.Join(dir, piecesFile))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"piece":"20261223-120000-change-t1","session":"` + session + `","began":"` + began + `","ended":"` + w.clock().UTC().Format(time.RFC3339Nano) + `","did":"the run ended before the agent did","tokens":1100}` + "\n"
	if !strings.HasSuffix(string(b), want) {
		t.Errorf("it logged %s\nwant at its end %s", b, want)
	}
}
