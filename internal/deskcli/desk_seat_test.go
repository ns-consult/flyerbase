package deskcli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ns-consult/flyerbase/internal/desk"
)

// seat is a command that runs on in the background, as an agent runs it. Its
// waits last until the test ends them.
type seat struct {
	t        *testing.T
	rests    chan time.Duration
	over     chan struct{}
	stop     context.CancelFunc
	done     chan struct{}
	out, log bytes.Buffer // read them once it is done
	err      error
}

func (w *deskWorld) seat(args ...string) *seat {
	w.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	s := &seat{t: w.t, rests: make(chan time.Duration), over: make(chan struct{}), stop: cancel, done: make(chan struct{})}
	d := &deskCLI{stdin: strings.NewReader(""), stdout: &s.out, stderr: &s.log, transport: http.DefaultTransport, now: w.clock,
		sleep: s.sleep, getenv: func(k string) string { return w.env[k] },
		interrupted: func() (context.Context, context.CancelFunc) { return context.WithCancel(ctx) }}
	go func() {
		defer close(s.done)
		s.err = d.run(append([]string{args[0], "-config", w.config}, args[1:]...))
	}()
	w.t.Cleanup(func() { cancel(); <-s.done })
	return s
}

func (s *seat) sleep(ctx context.Context, d time.Duration) error {
	if ctx.Err() != nil {
		return ctx.Err() // it was over before it began, so it is no rest
	}
	select {
	case s.rests <- d:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-s.over:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// rest waits until the command does, and says for how long it would.
func (s *seat) rest() time.Duration {
	s.t.Helper()
	select {
	case d := <-s.rests:
		return d
	case <-s.done:
		s.t.Fatalf("it ended: %v\n%s%s", s.err, s.out.String(), s.log.String())
	case <-time.After(10 * time.Second):
		s.t.Fatal("it doesn't rest")
	}
	return 0
}

// blind waits until the command rests as it does once it knows that it has no
// live feed to follow. Whether it began to rest before that is a matter of luck.
func (s *seat) blind() {
	s.t.Helper()
	for s.rest() != blindly {
		continue
	}
}

// wake ends a wait.
func (s *seat) wake() { s.over <- struct{}{} }

// ends waits until the command has ended, and returns its error.
func (s *seat) ends() error {
	s.t.Helper()
	select {
	case <-s.done:
		return s.err
	case <-time.After(10 * time.Second):
		s.t.Fatal("it goes on")
		return nil
	}
}

var (
	errNoneReady = errors.New("no task is ready on problem followed: 1 has no locked tests yet")
	errFullHands = errors.New("at the lease limit: bob holds 5 leases on problem followed, its limit; finish or give one back")
)

// next -wait stays while no task is ready, asks again as soon as the live
// feed has one open, and prints it as next does.
func TestDeskNextWaits(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	feed := w.liveFeed()
	w.next = func(n int) error { return []error{errNoneReady, errFullHands, nil}[n-1] }
	s := w.seat("next", "-problem", "followed", "-wait", "1h")
	if got := feed.connection().URL.String(); got != "/v1/listen?doc=feeds%2Ffollowed" {
		t.Errorf("listens to %s", got)
	}
	if got := s.rest(); got != 5*time.Minute {
		t.Errorf("rests %s when the feed says nothing", got)
	}
	// Nothing of this is a task to take.
	is := map[string]desk.FeedTask{"f1": {State: desk.StateNoLock}, "f2": {State: desk.StateLeased}}
	feed.says("snapshot", is)
	is["f2"] = desk.FeedTask{State: desk.StateChecking}
	feed.says("change", is)
	// This may be one, but another agent was faster.
	is["f1"] = desk.FeedTask{State: desk.StateOpen}
	feed.says("change", is)
	s.rest()
	if n := w.count(desk.ToolNext); n != 2 {
		t.Fatalf("asked %d times when one task opened", n)
	}
	// The checker says how far it is, which moves no task.
	feed.checking = &desk.Checking{Task: "f2", For: desk.ForHandin, Since: w.clock()}
	feed.says("change", is)
	select {
	case <-s.done:
		t.Fatal("asked again when no task had moved")
	case <-time.After(50 * time.Millisecond):
	}
	is["f2"] = desk.FeedTask{State: desk.StateOpen, From: desk.StateChecking}
	feed.says("change", is)
	if err := s.ends(); err != nil {
		t.Fatal(err)
	}
	if n := w.count(desk.ToolNext); n != 3 {
		t.Errorf("asked %d times, want 3", n)
	}
	if !strings.HasPrefix(s.out.String(), "You hold task t1 of problem followed.") || !strings.Contains(s.out.String(), "the brief") {
		t.Errorf("printed %q", s.out.String())
	}
	if want := "Waiting for a task until " + localTime(w.clock().Add(time.Hour)) + ": " + errNoneReady.Error() + ".\n"; s.log.String() != want {
		t.Errorf("said %q, want %q", s.log.String(), want)
	}
	// The board can say until when it waits, each time it asked.
	if n := w.asked(desk.ToolNext, desk.NextIn{Problem: "followed", Until: w.clock().Add(time.Hour)}); n != 3 {
		t.Errorf("said until when %d times: %+v", n, w.calls)
	}
}

// Told which task to take, next waits for that one, however many others open
// meanwhile.
func TestDeskNextWaitsForATask(t *testing.T) {
	none := fmt.Errorf("%w on problem followed: f2, the one you asked for, has no locked tests yet", desk.ErrNoTask)
	w := newDeskWorld(t)
	w.login()
	feed := w.liveFeed()
	w.next = func(n int) error { return []error{none, nil}[n-1] }
	s := w.seat("next", "-problem", "followed", "-task", "f2", "-wait", "1h")
	feed.connection()
	s.rest()
	is := map[string]desk.FeedTask{"f1": {State: desk.StateOpen}, "f2": {State: desk.StateNoLock}}
	feed.says("snapshot", is)
	is["f3"] = desk.FeedTask{State: desk.StateOpen}
	feed.says("change", is)
	time.Sleep(50 * time.Millisecond)
	if n := w.count(desk.ToolNext); n != 1 {
		t.Fatalf("asked %d times when others opened", n)
	}
	is["f2"] = desk.FeedTask{State: desk.StateOpen}
	feed.says("change", is)
	if err := s.ends(); err != nil || !strings.HasPrefix(s.out.String(), "You hold task t1 of problem followed.") {
		t.Fatalf("ended with %v, and printed %q", err, s.out.String())
	}
	if want := "Waiting for task f2 until " + localTime(w.clock().Add(time.Hour)) + ": " + none.Error() + ".\n"; s.log.String() != want {
		t.Errorf("said %q, want %q", s.log.String(), want)
	}
	if n := w.asked(desk.ToolNext, desk.NextIn{Problem: "followed", Task: "f2", Until: w.clock().Add(time.Hour)}); n != 2 {
		t.Errorf("asked for that one %d times: %+v", n, w.calls)
	}
}

// A desk that is older than the command doesn't know that an agent may say
// until when it waits, and has it wait all the same.
func TestDeskNextWaitsAtAnOlderDesk(t *testing.T) {
	w := newDeskWorld(t) // without a live feed
	w.login()
	type olderIn struct {
		Problem string `json:"problem"`
		Files   bool   `json:"files,omitempty"`
	}
	mcp.AddTool(w.agents, &mcp.Tool{Name: desk.ToolNext}, func(_ context.Context, req *mcp.CallToolRequest, in olderIn) (*mcp.CallToolResult, desk.NextOut, error) {
		w.record(req, desk.ToolNext, in)
		if w.count(desk.ToolNext) == 1 {
			return nil, desk.NextOut{}, errNoneReady
		}
		return nil, desk.NextOut{Lease: desk.Lease{Problem: in.Problem, Task: "t1"}, Brief: "the brief"}, nil
	})
	s := w.seat("next", "-problem", "pilot", "-wait", "1h")
	s.blind()
	s.wake()
	if err := s.ends(); err != nil || !strings.HasPrefix(s.out.String(), "You hold task t1 of problem pilot.") {
		t.Fatalf("ended with %v, and printed %q", err, s.out.String())
	}
	if n := w.asked(desk.ToolNext, olderIn{Problem: "pilot"}); n != 2 {
		t.Errorf("it answered %d calls: %+v", n, w.calls)
	}
}

// It asks now and then when the feed says nothing, and more often when there
// is no feed to follow or the desk didn't answer.
func TestDeskNextWaitsWithoutTheFeed(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	feed := w.liveFeed()
	w.next = func(n int) error {
		if n < 6 {
			return errNoneReady
		}
		return nil
	}
	s := w.seat("next", "-problem", "followed", "-wait", "1h")
	feed.connection()
	rests := []time.Duration{s.rest()}
	s.wake()
	rests = append(rests, s.rest())
	w.mu.Lock()
	w.tooMany = func() (string, bool) { return "7200", true } // longer than one call waits
	w.mu.Unlock()
	s.wake()
	rests = append(rests, s.rest())
	w.mu.Lock()
	w.tooMany = nil
	w.mu.Unlock()
	s.wake()
	rests = append(rests, s.rest())
	// The feed ends, and may not be read again.
	w.live = func(rw http.ResponseWriter, _ *http.Request) { rw.WriteHeader(http.StatusForbidden) }
	feed.events <- ""
	rests = append(rests, s.rest())
	s.wake()
	rests = append(rests, s.rest())
	s.wake()
	rests = append(rests, s.rest())
	s.wake()
	if err := s.ends(); err != nil {
		t.Fatal(err)
	}
	if want := []time.Duration{5 * time.Minute, 5 * time.Minute, time.Minute, 5 * time.Minute, time.Minute, time.Minute, time.Minute}; !slices.Equal(rests, want) {
		t.Errorf("rests %v, want %v", rests, want)
	}
	if n := w.count(desk.ToolNext); n != 6 {
		t.Errorf("asked %d times, want 6", n)
	}
}

// Without a task it ends as next does: when the time is up, when it is
// stopped, and at once for what no wait will change.
func TestDeskNextWaitEnds(t *testing.T) {
	spent := errors.New("over budget: problem followed has spent 12 of its 10 tokens; its owner can raise its budget")
	for name, c := range map[string]struct {
		wait string
		next []error
		do   func(*deskWorld, *seat)
		want string
		says bool // that it waits
	}{
		"the time is up": {wait: "50ms", next: []error{errNoneReady}, says: true, want: "the desk refused: " + errNoneReady.Error()},
		"stopped": {wait: "1h", next: []error{errNoneReady}, says: true, want: "the desk refused: " + errNoneReady.Error(),
			do: func(_ *deskWorld, s *seat) { s.rest(); s.stop() }},
		"over budget": {wait: "1h", next: []error{spent}, want: "the desk refused: " + spent.Error()},
		"over budget after a while": {wait: "1h", next: []error{errNoneReady, spent}, says: true, want: "the desk refused: " + spent.Error(),
			do: func(_ *deskWorld, s *seat) { s.blind(); s.wake() }},
		"signed out meanwhile": {wait: "1h", next: []error{errNoneReady}, says: true, want: "sign in again with flyerbase desk login",
			do: func(w *deskWorld, s *seat) { s.blind(); w.advance(3 * time.Hour); s.wake() }},
		"a token the desk stops taking": {wait: "1h", next: []error{errNoneReady}, says: true, want: "the desk refused the agent's token: sign in again",
			do: func(w *deskWorld, s *seat) { s.blind(); w.stale(); s.wake() }},
		"no sign-in on this machine any more": {wait: "1h", next: []error{errNoneReady}, says: true, want: "no agent is signed in here",
			do: func(w *deskWorld, s *seat) { s.blind(); w.forget(); s.wake() }},
		"no wait": {wait: "0", next: []error{errNoneReady}, want: "the desk refused: " + errNoneReady.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			w := newDeskWorld(t) // without a live feed
			w.login()
			w.next = func(n int) error { return c.next[n-1] }
			s := w.seat("next", "-problem", "followed", "-wait", c.wait)
			if c.do != nil {
				c.do(w, s)
			}
			err := s.ends()
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("ended with %v, want %q", err, c.want)
			}
			if refused := strings.HasPrefix(c.want, errDeskRefused.Error()+": "); errors.Is(err, errDeskRefused) != refused {
				t.Errorf("exits as a refusal: %t, want %t", !refused, refused)
			}
			if n := w.count(desk.ToolNext); n != len(c.next) {
				t.Errorf("asked %d times, want %d", n, len(c.next))
			}
			if says := strings.HasPrefix(s.log.String(), "Waiting for a task until "); s.out.Len() > 0 || says != c.says {
				t.Errorf("printed %q, and said %q", s.out.String(), s.log.String())
			}
		})
	}
}

// heartbeat -keep sends one after another until the lease is gone. Only the
// first says what the agent does, so that it doesn't undo a newer word.
func TestDeskHeartbeatKeeps(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	start := w.clock()
	ends := start.Add(2 * time.Hour)
	w.beat = func(n int) (desk.Lease, error) {
		l := desk.Lease{ExpiresAt: w.clock().Add(5 * time.Minute), HoldEndsAt: ends}
		switch n {
		case 2:
			l.ExpiresAt = w.clock().Add(75 * time.Second)
		case 3:
			l.ExpiresAt = w.clock().Add(20 * time.Second)
		case 4:
			l.ExpiresAt = w.clock().Add(time.Hour)
		case 5:
			return desk.Lease{}, errors.New("not the holder: nobody holds task t1")
		}
		return l, nil
	}
	s := w.seat("heartbeat", "-task", "t1", "-note", "reading", "-tokens", "40", "-keep")
	for i, want := range []time.Duration{time.Minute, 15 * time.Second, 10 * time.Second, time.Minute} {
		if got := s.rest(); got != want {
			t.Errorf("rest %d is %s, want %s", i+1, got, want)
		}
		w.advance(want)
		s.wake()
	}
	if err := s.ends(); err != nil {
		t.Fatal(err)
	}
	if got, want := s.out.String(), "Keeping your lease on task t1 until you hand it in or give it back, or until "+localTime(ends)+", when it ends whatever happens.\n"+
		"You no longer hold task t1, so there is no lease to keep.\n"; got != want {
		t.Errorf("printed %q, want %q", got, want)
	}
	if w.asked(desk.ToolHeartbeat, desk.HeartbeatIn{Task: "t1", Note: "reading", Tokens: 40}) == 0 || w.asked(desk.ToolHeartbeat, desk.HeartbeatIn{Task: "t1", Tokens: 40}) == 0 {
		t.Errorf("the desk got %+v", w.calls)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, c := range w.calls {
		if in, ok := c.in.(desk.HeartbeatIn); ok && in.Note != "" && c != w.calls[slices.IndexFunc(w.calls, func(c deskCall) bool { return c.tool == desk.ToolHeartbeat })] {
			t.Errorf("a later heartbeat says %q", in.Note)
		}
	}
}

// It bears with a desk that doesn't answer for as long as the lease can
// last, and says how it ended otherwise.
func TestDeskHeartbeatKeepEnds(t *testing.T) {
	lapsed := errors.New("the lease has lapsed (held for the maximum of 2h0m0s): ask for the next task")
	nobody := errors.New("not the holder: nobody holds task t1")
	for name, c := range map[string]struct {
		beats []error // nil for a lease of 5 minutes from then
		first func(*deskWorld)
		do    func(*deskWorld, *seat)
		want  string
	}{
		"nobody's from the start": {beats: []error{nobody}, want: "the desk refused: " + nobody.Error()},
		"no desk from the start":  {first: func(w *deskWorld) { w.down(true) }, want: "connect to the desk at "},
		"its hold is over": {beats: []error{nil, lapsed}, want: "the desk refused: " + lapsed.Error(),
			do: func(w *deskWorld, s *seat) { s.rest(); w.advance(5 * time.Minute); s.wake() }},
		"stopped": {beats: []error{nil}, do: func(_ *deskWorld, s *seat) { s.rest(); s.stop() }},
		"the desk is back in time": {beats: []error{nil, nil, nobody}, do: func(w *deskWorld, s *seat) {
			s.rest()
			w.down(true)
			s.wake()
			s.rest()
			w.advance(4 * time.Minute)
			w.down(false)
			s.wake()
			s.rest()
			s.wake()
		}},
		"the desk is gone": {beats: []error{nil}, want: "the lease on task t1 lapsed, because the desk didn't answer: ", do: func(w *deskWorld, s *seat) {
			s.rest()
			w.down(true)
			s.wake()
			s.rest()
			w.advance(5 * time.Minute)
			s.wake()
		}},
		"signed out meanwhile": {beats: []error{nil}, want: "renew the agent's token: the Auth API refused (invalid_grant)",
			do: func(w *deskWorld, s *seat) { s.rest(); w.advance(3 * time.Hour); s.wake() }},
		"a token the desk stops taking": {beats: []error{nil}, want: "the desk refused the agent's token: sign in again",
			do: func(w *deskWorld, s *seat) { s.rest(); w.stale(); s.wake() }},
	} {
		t.Run(name, func(t *testing.T) {
			w := newDeskWorld(t)
			w.login()
			if c.first != nil {
				c.first(w)
			}
			w.beat = func(n int) (desk.Lease, error) {
				return desk.Lease{ExpiresAt: w.clock().Add(5 * time.Minute), HoldEndsAt: w.clock().Add(2 * time.Hour)}, c.beats[n-1]
			}
			s := w.seat("heartbeat", "-task", "t1", "-keep")
			if c.do != nil {
				c.do(w, s)
			}
			err := s.ends()
			if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.HasPrefix(err.Error(), c.want)) {
				t.Errorf("ended with %v, want %q", err, c.want)
			}
			if refused := strings.HasPrefix(c.want, errDeskRefused.Error()+": "); errors.Is(err, errDeskRefused) != refused {
				t.Errorf("exits as a refusal: %t, want %t", !refused, refused)
			}
			if n := w.count(desk.ToolHeartbeat); n != len(c.beats) {
				t.Errorf("sent %d heartbeats that arrived, want %d", n, len(c.beats))
			}
		})
	}
}

// Stopped in the middle of a call, it ends without a word.
func TestDeskHeartbeatKeepStops(t *testing.T) {
	w := newDeskWorld(t)
	w.login()
	called, over := make(chan struct{}), make(chan struct{})
	defer close(over)
	w.beat = func(int) (desk.Lease, error) {
		close(called)
		<-over
		return desk.Lease{}, nil
	}
	s := w.seat("heartbeat", "-task", "t1", "-keep")
	<-called
	s.stop()
	if err := s.ends(); err != nil || s.out.Len()+s.log.Len() > 0 {
		t.Errorf("ended with %v, printed %q and said %q", err, s.out.String(), s.log.String())
	}
}

// forget removes the agent's sign-in from this machine.
func (w *deskWorld) forget() {
	if err := os.Remove(w.config); err != nil {
		w.t.Error(err)
	}
}

// stale has the desk answer every token 401 from now on.
func (w *deskWorld) stale() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.allStale = true
}

// down has the site in front of the desk answer 502, or stop doing so.
func (w *deskWorld) down(is bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.isDown = is
}
