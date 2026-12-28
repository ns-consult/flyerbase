package deskcli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
)

const (
	oneSession     = "0f6e2c1a-5b7d-4e1f-9a3c-2d4b6a8c0e1f"
	anotherSession = "7d1c9a42-0e3b-4f58-8c6d-1a2b3c4d5e6f"
)

// inSession has Claude Code run the world's commands from here on, in this session.
func (w *deskWorld) inSession(id string) {
	w.env["CLAUDE_CODE_SESSION_ID"] = id
	if w.env["CLAUDE_CONFIG_DIR"] == "" {
		w.env["CLAUDE_CONFIG_DIR"] = w.t.TempDir()
	}
}

// answers has the model answer in the session, which takes so many tokens, and then a
// second passes.
func (w *deskWorld) answers(tokens int64) {
	w.t.Helper()
	name := filepath.Join(w.env["CLAUDE_CONFIG_DIR"], "projects", "-home-bob-app", w.env["CLAUDE_CODE_SESSION_ID"]+".jsonl")
	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		w.t.Fatal(err)
	}
	f, err := os.OpenFile(name, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		w.t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	at := w.clock()
	if _, err := fmt.Fprintf(f, `{"type":"assistant","timestamp":%q,"message":{"id":"msg_%d","usage":{"input_tokens":1,"cache_read_input_tokens":90000,"output_tokens":%d}}}`+"\n",
		at.UTC().Format(time.RFC3339Nano), at.UnixNano(), tokens-1); err != nil {
		w.t.Fatal(err)
	}
	w.advance(time.Second)
}

func tookWords(n string) string {
	return " It took " + n + " tokens, by what this machine keeps of your session.\n"
}

// In a session of Claude Code, a piece of work goes to the desk with what it took: all that
// the session did since the agent got it, and nothing from before.
func TestDeskCountsTokens(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.inSession(oneSession)
	sent := func(want any) {
		t.Helper()
		if got := w.lastCall().in; !reflect.DeepEqual(got, want) {
			t.Errorf("the desk got %+v; want %+v", got, want)
		}
	}
	pr := "https://github.com/acme/app/pull/7"
	w.answers(700000)
	w.must("next", "-problem", "pilot")
	w.answers(4000)
	w.must("heartbeat", "-task", "t1", "-note", "doubling it")
	sent(desk.HeartbeatIn{Task: "t1", Note: "doubling it", Tokens: 4000})
	w.advance(time.Hour)
	w.answers(59000)
	// What doesn't get through to the desk is told the next time.
	w.isDown = true
	if _, _, err := w.run("handin", "-task", "t1", "-pr", pr); err == nil {
		t.Error("handin got through to a desk that is down")
	}
	w.isDown, w.slept = false, nil
	// Claude Code writes the answer that runs a command down a moment later.
	w.meanwhile = func() { w.answers(1000) }
	out := w.must("handin", "-task", "t1", "-pr", pr)
	if w.meanwhile = nil; !slices.Equal(w.slept, []time.Duration{writesWithin}) {
		t.Errorf("the commands waited %v", w.slept)
	}
	sent(desk.HandinIn{Task: "t1", PullRequest: pr, Tokens: 64000})
	if want := "Handed in as problems/pilot/handins/t1. Your lease has ended, and the checker decides." + tookWords("64,000"); out != want {
		t.Errorf("handin printed %q; want %q", out, want)
	}

	// The same task again is another piece of work, whatever came between.
	w.answers(800)
	w.must("next", "-problem", "pilot")
	w.answers(30)
	w.must("release", "-task", "t1", "-why", "other")
	sent(desk.ReleaseIn{Task: "t1", Why: "other", Tokens: 30})

	// Its own count goes before.
	w.must("next", "-problem", "pilot")
	w.answers(30)
	w.slept = nil
	if out := w.must("handin", "-task", "t1", "-pr", pr, "-tokens", "7"); strings.Contains(out, "It took") || w.slept != nil {
		t.Errorf("told its own count, handin says %q, after waiting %v", out, w.slept)
	}
	sent(desk.HandinIn{Task: "t1", PullRequest: pr, Tokens: 7})
	if b, err := os.ReadFile(atWorkPath(w.config)); err != nil || strings.Contains(string(b), "task t1") {
		t.Errorf("once it is through, the file has %s, %v", b, err)
	}
}

// So does each other kind of work, whichever command the agent got it with.
func TestDeskCountsEachKind(t *testing.T) {
	repo := roadmap(t, "held-one")
	spec := filepath.Join(repo, "problems", "roadmap", "held-one", "task.yaml")
	fake := []problems.AttackFake{{Name: "stub", Kind: "stub", Patch: diffFor("4")}}
	type kind struct {
		name, problem string
		asks, ends    []string
		sent          any
	}
	kinds := []kind{
		{desk.WorkChange, "pilot", []string{"next"}, []string{"release", "-task", "t1", "-why", "too_big"},
			desk.ReleaseIn{Task: "t1", Why: "too_big", Tokens: 250}},
		{desk.WorkTests, "roadmap", []string{"write"}, []string{"publish", "-problem", "roadmap", "-spec", spec},
			desk.PublishIn{Problem: "roadmap", Spec: taskFile("held-one"), Files: map[string]string{"testdata/held-one_test.go": taskTest("held-one")}, Tokens: 250}},
		{desk.WorkAttack, "pilot", []string{"review"}, []string{"attack", "-problem", "pilot", "-spec", "s-t2", "-fake", "stub:stub="},
			desk.AttackIn{Problem: "pilot", Spec: "s-t2", Fakes: fake, Tokens: 250}},
		{desk.WorkRead, "pilot", []string{"read"}, []string{"read", "-problem", "pilot", "-handin", "t1-7", "-text", "It holds."},
			desk.ReadIn{Problem: "pilot", Handin: "t1-7", Says: "It holds.", Tokens: 250}},
		{desk.WorkJudge, "pilot", []string{"judge"}, []string{"judge", "-problem", "pilot", "-spec", "t1-7-0123456789abcdef", "-agrees", "-text", "It asks for that."},
			desk.JudgeIn{Problem: "pilot", Spec: "t1-7-0123456789abcdef", Agrees: true, Says: "It asks for that.", Tokens: 250}},
		{desk.WorkSplit, "pilot", []string{"work", "-only", "split"}, []string{"split", "-problem", "pilot", "-split", "s0-7", "-agrees", "-text", "It is all of it."},
			desk.SplitIn{Problem: "pilot", Split: "s0-7", Agrees: true, Says: "It is all of it.", Tokens: 250}},
		{desk.WorkIdea, "pilot", []string{"work", "-only", "idea"}, []string{"draft", "-problem", "pilot", "-idea", "pilot-9", "-title", "Mail", "-wants", "It mails.", "-size", "small", "-says", "Daily?"},
			desk.IdeaDraftIn{Problem: "pilot", Idea: "pilot-9", IdeaDraft: desk.IdeaDraft{Title: "Mail", Wants: "It mails.", Size: "small"}, Says: "Daily?", Tokens: 250}},
	}
	for _, k := range kinds {
		for _, asks := range [][]string{k.asks, {"work"}} {
			t.Run(k.name+" from "+strings.Join(asks, " "), func(t *testing.T) {
				w := newDeskWorld(t)
				w.login()
				w.gives(k.name)
				w.inSession(oneSession)
				w.answers(9000)
				w.must(append(asks, "-problem", k.problem)...)
				w.answers(200)
				ends := k.ends
				if k.name == desk.WorkAttack {
					ends = append(ends[:len(ends)-1:len(ends)-1], ends[len(ends)-1]+w.file("stub.diff", strings.TrimSuffix(fake[0].Patch, "\n")))
				}
				// What doesn't get through to the desk is told the next time.
				w.isDown = true
				if _, _, err := w.run(ends...); err == nil {
					t.Errorf("%s got through to a desk that is down", ends[0])
				}
				w.isDown = false
				w.meanwhile = func() { w.answers(50) }
				out := w.must(ends...)
				if got := w.lastCall().in; !reflect.DeepEqual(got, k.sent) {
					t.Errorf("the desk got %+v; want %+v", got, k.sent)
				}
				if !strings.Contains(out, tookWords("250")) {
					t.Errorf("%s printed %q", ends[0], out)
				}
				// It is through with that.
				w.meanwhile = nil
				w.answers(1000)
				if w.must(ends...); !strings.Contains(fmt.Sprintf("%+v", w.lastCall().in), "Tokens:0") {
					t.Errorf("said once more, the desk got %+v", w.lastCall().in)
				}
			})
		}
	}
}

// Nothing fails where there is nothing to count by, and then the desk hears of no number.
func TestDeskCountGoesWithout(t *testing.T) {
	inOne := func(w *deskWorld) { w.inSession(oneSession); w.answers(9) }
	off := func(w *deskWorld) { w.env["FLYERBASE_DESK_COUNT"] = "off" }
	for name, c := range map[string]struct {
		before, then func(*deskWorld)
		noted, waits bool // that it is at the task, and until its answers are written down
	}{
		"no session":         {},
		"switched off":       {before: func(w *deskWorld) { inOne(w); off(w) }},
		"switched off later": {before: inOne, then: off, noted: true},
		"no files of it":     {before: func(w *deskWorld) { w.inSession(oneSession) }, noted: true, waits: true},
		"files that don't open": {before: func(w *deskWorld) {
			w.inSession(oneSession)
			if err := os.MkdirAll(filepath.Join(w.env["CLAUDE_CONFIG_DIR"], "projects", "-a", oneSession+".jsonl"), 0o700); err != nil {
				w.t.Fatal(err)
			}
		}, noted: true, waits: true},
		"got outside of it": {then: inOne},
		"a damaged note": {before: inOne, then: func(w *deskWorld) {
			w.answers(9)
			if err := os.WriteFile(atWorkPath(w.config), []byte(`{"work":`), 0o600); err != nil {
				w.t.Fatal(err)
			}
		}, noted: true},
	} {
		t.Run(name, func(t *testing.T) {
			w := newDeskWorld(t)
			w.login()
			if c.before != nil {
				c.before(w)
			}
			w.must("next", "-problem", "pilot")
			if _, err := os.Stat(atWorkPath(w.config)); (err == nil) != c.noted {
				t.Errorf("a file of what it is at: %v", err)
			}
			if c.then != nil {
				c.then(w)
			}
			w.must("heartbeat", "-task", "t1")
			out := w.must("release", "-task", "t1", "-why", "other")
			if out != "Gave task t1 back.\n" || !reflect.DeepEqual(w.lastCall().in, desk.ReleaseIn{Task: "t1", Why: "other"}) || w.asked(desk.ToolHeartbeat, desk.HeartbeatIn{Task: "t1"}) != 1 {
				t.Errorf("printed %q, and the desk got %+v", out, w.calls)
			}
			if (len(w.slept) > 0) != c.waits {
				t.Errorf("it waited %v", w.slept)
			}
		})
	}
}

// An agent that goes on with its work in another session, as after a restart, goes on with
// its count. Another lease on the same task starts anew, and so does a change to read that
// it dropped long ago.
func TestDeskCountGoesOn(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.inSession(oneSession)
	w.claimed = noonAnd(0)
	says := func(want int64) {
		t.Helper()
		w.must("heartbeat", "-task", "t1")
		if got := w.lastCall().in; got != any(desk.HeartbeatIn{Task: "t1", Tokens: want}) {
			t.Errorf("the desk got %+v; want %d tokens", got, want)
		}
	}
	w.must("next", "-problem", "pilot")
	w.answers(100)
	w.inSession(anotherSession)
	w.answers(20)
	says(120)
	w.inSession(oneSession)
	w.answers(3)
	w.must("next", "-problem", "pilot") // it asks again, and gets the same back
	says(123)
	w.claimed = noonAnd(30)
	w.must("next", "-problem", "pilot")
	w.answers(40)
	says(40)

	read := func(want int64) {
		t.Helper()
		w.must("read", "-problem", "pilot", "-handin", "t1-7", "-text", "It holds.")
		if got := w.lastCall().in; !reflect.DeepEqual(got, desk.ReadIn{Problem: "pilot", Handin: "t1-7", Says: "It holds.", Tokens: want}) {
			t.Errorf("the desk got %+v; want %d tokens", got, want)
		}
	}
	w.must("read", "-problem", "pilot")
	w.answers(5)
	w.advance(time.Hour)
	w.login()
	w.must("read", "-problem", "pilot")
	w.answers(6)
	read(11)
	w.must("read", "-problem", "pilot")
	w.answers(5)
	w.advance(sameWork)
	w.login()
	w.must("read", "-problem", "pilot")
	w.answers(6)
	read(6)
}

// heartbeat -keep counts anew each time.
func TestDeskKeepCounts(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	w.inSession(oneSession)
	w.beat = func(n int) (desk.Lease, error) {
		if n > 2 {
			return desk.Lease{}, errors.New("not the holder: nobody holds task t1")
		}
		return desk.Lease{ExpiresAt: w.clock().Add(5 * time.Minute), HoldEndsAt: w.clock().Add(time.Hour)}, nil
	}
	w.must("next", "-problem", "pilot")
	w.answers(100)
	s := w.seat("heartbeat", "-task", "t1", "-keep")
	s.rest()
	w.answers(20)
	s.wake()
	s.rest()
	s.wake()
	if err := s.ends(); err != nil {
		t.Fatal(err)
	}
	if one, two := w.asked(desk.ToolHeartbeat, desk.HeartbeatIn{Task: "t1", Tokens: 100}), w.asked(desk.ToolHeartbeat, desk.HeartbeatIn{Task: "t1", Tokens: 120}); one != 1 || two != 2 {
		t.Errorf("the desk got %+v", w.calls)
	}
}
