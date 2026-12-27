package deskcli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// liveFeed stands in for the desk's live feed: each connection to it goes
// to opened, and gets the events the test sends until one is empty, which
// ends it.
type liveFeed struct {
	t        *testing.T
	opened   chan *http.Request
	events   chan string
	id       int
	checking *desk.Checking // what it says the checker is on, and all of that
	checks   []desk.Checking
	notes    *desk.FeedNotes
}

func (w *deskWorld) liveFeed() *liveFeed {
	f := &liveFeed{t: w.t, opened: make(chan *http.Request, 1), events: make(chan string)}
	w.live = func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "text/event-stream")
		rw.WriteHeader(http.StatusOK)
		rw.(http.Flusher).Flush()
		f.opened <- r
		for {
			select {
			case <-r.Context().Done():
				return
			case e := <-f.events:
				if e == "" {
					return
				}
				_, _ = io.WriteString(rw, e)
				rw.(http.Flusher).Flush()
			}
		}
	}
	return f
}

// connection is the next one to the feed.
func (f *liveFeed) connection() *http.Request {
	f.t.Helper()
	select {
	case r := <-f.opened:
		return r
	case <-time.After(10 * time.Second):
		f.t.Fatal("nobody listens")
		return nil
	}
}

// says sends the feed as an event of kind snapshot or change.
func (f *liveFeed) says(kind string, tasks map[string]desk.FeedTask) {
	f.t.Helper()
	doc := map[string]any{"path": "feeds/followed", "version": f.id + 1, "data": desk.Feed{Problem: "followed", Tasks: tasks, Checking: f.checking, Checks: f.checks, Notes: f.notes}}
	if kind == "snapshot" {
		doc = map[string]any{"documents": []any{doc}}
	} else {
		doc["type"], doc["newIndex"] = "modified", 0
	}
	b, err := json.Marshal(doc)
	if err != nil {
		f.t.Fatal(err)
	}
	f.send(kind, string(b))
}

func (f *liveFeed) send(kind, data string) {
	f.id++
	f.events <- fmt.Sprintf("id: %d\nevent: %s\ndata: %s\n\n", f.id, kind, data)
}

// following runs flyerbase desk tasks on problem followed. next is the next
// line it prints once it follows, and stop ends it as Ctrl-C does and
// returns its error, or waits for the error it ended with.
func (w *deskWorld) following(args ...string) (next func() string, stop func(interrupt bool) error) {
	w.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	out, in := io.Pipe()
	d := &deskCLI{stdin: strings.NewReader(""), stdout: in, stderr: io.Discard, transport: http.DefaultTransport, now: w.clock, sleep: w.sleep,
		getenv:      func(string) string { return "" },
		interrupted: func() (context.Context, context.CancelFunc) { return ctx, cancel }}
	done := make(chan error, 1)
	go func() {
		err := d.run(append([]string{"tasks", "-config", w.config, "-problem", "followed", "-follow"}, args...))
		_ = in.Close()
		done <- err
	}()
	w.t.Cleanup(func() { cancel(); _ = out.Close() })
	lines := bufio.NewScanner(out)
	return func() string {
			w.t.Helper()
			if !lines.Scan() {
				w.t.Fatalf("it printed no more: %v", <-done)
			}
			return lines.Text()
		}, func(interrupt bool) error {
			if interrupt {
				cancel()
			}
			go func() { _, _ = io.Copy(io.Discard, out) }()
			select {
			case err := <-done:
				return err
			case <-time.After(10 * time.Second):
				w.t.Fatal("it goes on")
				return nil
			}
		}
}

// tasks -follow prints the table, then each move once as the live feed has
// it: not one the table already shows, and not what came before it. It goes
// on where it was after the feed drops the connection, with a fresh token
// if the last one lapsed.
func TestDeskFollow(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	feed := w.liveFeed()
	next, stop := w.following()
	for next() != "Following its tasks. Stop with Ctrl-C." {
		continue // the table
	}
	first := feed.connection()
	if got := first.URL.String(); got != "/v1/listen?doc=feeds%2Ffollowed" {
		t.Errorf("listens to %s", got)
	}
	if c, err := w.issuer.Verify(strings.TrimPrefix(first.Header.Get("Authorization"), "Bearer ")); err != nil || c.Subject != w.saved().Agent {
		t.Fatalf("listens as %+v, %v", c, err)
	}

	// The table was read at 12:30, and says that f3's spec can be locked, that
	// f0 waits for its tests and that f7 is approved and held back.
	at := func(minute int) time.Time { return time.Date(2026, 12, 23, 12, minute, 0, 0, time.UTC) }
	clock := func(at time.Time) string { return at.Local().Format(time.TimeOnly) }
	alice := &desk.Mover{Holder: "alice", Agent: "cc", Seat: desk.SeatOwn}
	is := map[string]desk.FeedTask{
		"f1": {State: desk.StateOpen, At: at(1)},
		"f2": {State: desk.StateOpen, At: at(2)}, // as it was before the table
		"f3": {State: desk.StateNoLock, At: at(0), Attention: []string{desk.NeedsLock}},
		"f0": {State: desk.StateNoLock, At: at(0), Turn: desk.TurnWriter},
		"f7": {State: desk.StateMerged, At: at(0), Approved: true, Held: true},
	}
	feed.checking = &desk.Checking{Task: "f2", For: desk.ForHandin, Since: at(25), At: at(25)} // as the table has it
	feed.says("snapshot", is)
	feed.checking = nil
	is["f2"] = desk.FeedTask{State: desk.StateLeased, From: desk.StateOpen, By: alice, At: at(29)} // as the table has it
	feed.says("change", is)
	is["f1"] = desk.FeedTask{State: desk.StateLeased, From: desk.StateOpen, By: &desk.Mover{Holder: "agent:house\x1b[2J", Agent: "house", Seat: desk.SeatHouse}, At: at(32)}
	is["f2"] = desk.FeedTask{State: desk.StateChecking, From: desk.StateLeased, By: alice, At: at(31)}
	feed.says("change", is)
	for _, want := range []string{
		clock(at(31)) + "  f2  being checked (was leased), by alice (own)",
		clock(at(32)) + "  f1  leased (was open), by agent:house\uFFFD[2J (house)",
	} {
		if got := next(); got != want {
			t.Errorf("printed %q, want %q", got, want)
		}
	}
	// moves sends the feed with task id as now, and checks the line it gets.
	moves := func(id string, now desk.FeedTask, want string) {
		t.Helper()
		is[id] = now
		feed.says("change", is)
		if got := next(); got != want {
			t.Errorf("printed %q, want %q", got, want)
		}
	}
	bob := &desk.Mover{Holder: "bob", Seat: desk.SeatPerson}
	moves("f1", desk.FeedTask{State: desk.StateLeased, From: desk.StateOpen, By: bob, At: at(34)}, clock(at(34))+"  f1  leased, by bob (person)")
	moves("f4", desk.FeedTask{State: desk.StateNoLock, At: at(35)}, clock(at(35))+"  f4  waiting for a lock")
	moves("f4", desk.FeedTask{State: desk.StateOpen}, clock(w.clock())+"  f4  open (was waiting for a lock)")
	moves("f5", desk.FeedTask{State: desk.StateOpen, From: desk.StateNoLock, By: &desk.Mover{Holder: desk.MovedByRules}, At: at(35)},
		clock(at(35))+"  f5  open, by the problem's rules")
	// These didn't move, so the feed says it now, and nobody moved them.
	moves("f1", desk.FeedTask{State: desk.StateLeased, From: desk.StateOpen, By: bob, At: at(34), Attention: []string{desk.NeedsSpecFix}},
		clock(w.clock())+"  f1  leased; needs a person: spec-seems-wrong")
	moves("f3", desk.FeedTask{State: desk.StateNoLock, At: at(0)}, clock(w.clock())+"  f3  waiting for a lock")
	// An item waits for its tests, somebody writes them, which their agent's
	// line says, and gives it back.
	moves("f6", desk.FeedTask{State: desk.StateNoLock, By: bob, At: at(35), Turn: desk.TurnWriter},
		clock(at(35))+"  f6  waiting for a lock, by bob (person); waits for an agent to write its tests")
	is["f6"] = desk.FeedTask{State: desk.StateNoLock, By: bob, At: at(35), Writing: alice}
	feed.says("change", is)
	moves("f6", desk.FeedTask{State: desk.StateNoLock, By: bob, At: at(35), Turn: desk.TurnWriter},
		clock(w.clock())+"  f6  waiting for a lock; waits for an agent to write its tests")
	moves("f6", desk.FeedTask{State: desk.StateNoLock, By: bob, At: at(35), Attention: []string{desk.NeedsSpec}},
		clock(w.clock())+"  f6  waiting for a lock; needs a person: no-spec")
	moves("f6", desk.FeedTask{State: desk.StateNoLock, By: bob, At: at(35), Turn: desk.TurnJudge},
		clock(w.clock())+"  f6  waiting for a lock; waits for an agent to judge its parts")
	// It says what the checker starts on, and not each run of it.
	on := func(minute int, c desk.Checking) {
		t.Helper()
		c.Since, c.At = at(minute), at(minute+c.Step)
		feed.checking = &c
	}
	on(36, desk.Checking{Task: "f2", For: desk.ForHandin})
	moves("f1", desk.FeedTask{State: desk.StateOpen, From: desk.StateLeased, By: bob, At: at(36)}, clock(at(36))+"  f1  open (was leased), by bob (person)")
	if got, want := next(), clock(at(36))+"  f2  the checker starts on a hand-in"; got != want {
		t.Errorf("printed %q, want %q", got, want)
	}
	on(37, desk.Checking{Task: "f3\x1b[2J", For: desk.ForCard, Step: 1, Steps: 3})
	feed.says("change", is)
	if got, want := next(), clock(at(37))+"  f3\uFFFD[2J  the checker starts on its card, in 3 runs"; got != want {
		t.Errorf("printed %q, want %q", got, want)
	}
	on(37, desk.Checking{Task: "f3\x1b[2J", For: desk.ForCard, Step: 2, Steps: 3})
	feed.says("change", is)
	// Of several, each that is new, whichever it told of last.
	f1, f3, f5 := desk.Checking{Task: "f1", For: desk.ForCard, Step: 1, Steps: 7, Since: at(37), At: at(38)}, *feed.checking, desk.Checking{Task: "f5", For: desk.ForHandin, Since: at(38), At: at(38)}
	feed.checks = []desk.Checking{f1, f3, f5}
	feed.says("change", is)
	for _, want := range []string{clock(at(37)) + "  f1  the checker starts on its card, in 7 runs", clock(at(38)) + "  f5  the checker starts on a hand-in"} {
		if got := next(); got != want {
			t.Errorf("printed %q, want %q", got, want)
		}
	}
	feed.checking, feed.checks = &f5, []desk.Checking{f3, f5}
	feed.says("change", is)
	feed.checking, feed.checks = nil, nil
	moves("f4", desk.FeedTask{State: desk.StateLeased, From: desk.StateOpen, By: bob, At: at(39)}, clock(at(39))+"  f4  leased (was open), by bob (person)")

	// The gateway ends each stream when its token lapses. If another command
	// has renewed the agent's token by then, that one goes on.
	for _, renewed := range []bool{true, false} {
		w.advance(20 * time.Minute)
		if renewed {
			w.must("status")
		}
		saved := w.saved().AccessToken
		w.advance(time.Minute)
		feed.send("expired", "{}")
		last := fmt.Sprint(feed.id)
		again := feed.connection()
		if got := again.Header.Get("Last-Event-ID"); got != last {
			t.Errorf("goes on after event %q, want %s", got, last)
		}
		got := strings.TrimPrefix(again.Header.Get("Authorization"), "Bearer ")
		if got != w.saved().AccessToken || (got == saved) != renewed {
			t.Errorf("renewed %t: goes on with a token that isn't the agent's newest, or renews one that is good", renewed)
		}
	}
	moves("f2", desk.FeedTask{State: desk.StateVerified, From: desk.StateChecking, By: &desk.Mover{Holder: desk.MovedByChecker}, At: at(40)},
		clock(at(40))+"  f2  verified (was being checked), by the checker")
	moves("f2", desk.FeedTask{State: desk.StateMerged, From: desk.StateVerified, At: at(41)}, clock(at(41))+"  f2  merged (was verified)")
	// The problem's owner approves it, thinks better of it, and approves it again.
	for _, yes := range []string{"  f2  approved for the main branch (was merged)", "  f2  merged (was approved for the main branch)", "  f2  approved for the main branch (was merged)"} {
		moves("f2", desk.FeedTask{State: desk.StateMerged, From: desk.StateVerified, At: at(41), Approved: strings.Contains(yes, "(was merged)")}, clock(w.clock())+yes)
	}
	// The job in the repository can't release it at first.
	moves("f2", desk.FeedTask{State: desk.StateMerged, From: desk.StateVerified, At: at(41), Approved: true, Held: true},
		clock(w.clock())+"  f2  approved, but it doesn't go out yet (was approved for the main branch)")
	moves("f2", desk.FeedTask{State: desk.StateMerged, From: desk.StateVerified, At: at(41), Approved: true},
		clock(w.clock())+"  f2  approved for the main branch (was approved, but it doesn't go out yet)")
	moves("f2", desk.FeedTask{State: desk.StateMerged, From: desk.StateVerified, At: at(41), Approved: true, Released: true}, clock(w.clock())+"  f2  released (was approved for the main branch)")
	if err := stop(true); err != nil {
		t.Errorf("stopped with %v", err)
	}
}

// With -json it prints the status, then the feed after each move, one to a
// line, for a guest too.
func TestDeskFollowJSON(t *testing.T) {
	w := newDeskWorld(t)
	feed := w.liveFeed()
	var out bytes.Buffer
	next, stop := w.following("-json", "-guest", w.desk.URL)
	for l := next(); ; l = next() {
		out.WriteString(l + "\n")
		if l == "}" {
			break
		}
	}
	var st desk.Status
	if err := json.Unmarshal(out.Bytes(), &st); err != nil || st.Problem != "followed" {
		t.Fatalf("status %+v, %v", st, err)
	}
	if r := feed.connection(); r.Header.Get("Authorization") != "" {
		t.Errorf("a guest sends a token")
	}
	feed.says("snapshot", map[string]desk.FeedTask{"f1": {State: desk.StateOpen}})
	for _, want := range []string{desk.StateOpen, desk.StateLeased, desk.StateChecking} {
		if want != desk.StateOpen {
			feed.says("change", map[string]desk.FeedTask{"f1": {State: want, At: time.Now()}})
		}
		var f desk.Feed
		if l := next(); json.Unmarshal([]byte(l), &f) != nil || f.Problem != "followed" || f.Tasks["f1"].State != want {
			t.Errorf("printed %q, want f1 %s", l, want)
		}
	}
	if err := stop(true); err != nil {
		t.Errorf("stopped with %v", err)
	}
}

// It ends with an error when there is nothing to follow or it may not, and
// once the agent can't renew its token.
func TestDeskFollowEnds(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	if _, _, err := w.run("tasks", "-problem", "pilot", "-follow"); err == nil || !strings.Contains(err.Error(), "has no live feed to follow") {
		t.Errorf("a desk without live feeds: %v", err)
	}
	w.live = func(rw http.ResponseWriter, _ *http.Request) {
		rw.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(rw, `{"error":"permission denied"}`)
	}
	if _, _, err := w.run("tasks", "-problem", "followed", "-follow"); err == nil || !strings.Contains(err.Error(), "403 permission denied") {
		t.Errorf("a feed it may not read: %v", err)
	}
	feed := w.liveFeed()
	_, stop := w.following("-json")
	go func() {
		feed.connection()
		w.advance(3 * time.Hour) // past its refresh token
		feed.send("expired", "{}")
	}()
	if err := stop(false); err == nil || !strings.Contains(err.Error(), "sign in again with flyerbase desk login") {
		t.Errorf("signed out while it follows: %v", err)
	}
}
