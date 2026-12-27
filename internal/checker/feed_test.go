package checker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
	"github.com/ns-consult/flyerbase/internal/problems"
	"github.com/ns-consult/flyerbase/internal/query"
)

// live is where a task stands in p1's live feed, once the projection shows
// everything written so far, and who moved it there.
func (w *world) live(task string) string {
	w.t.Helper()
	docs, err := w.reader.QueryLatest(context.Background(), query.Query{Collection: "feeds",
		Where: []query.Filter{{Field: "problem", Op: "==", Value: "p1"}}})
	if err != nil {
		w.t.Fatal(err)
	}
	if len(docs) == 0 {
		return ""
	}
	tasks, _ := docs[0].Data["tasks"].(map[string]any)
	ft, _ := tasks[task].(map[string]any)
	by, _ := ft["by"].(map[string]any)
	out := []string{str(ft, "from"), str(ft, "state"), str(by, "holder")}
	needs, _ := ft["attention"].([]any)
	for _, n := range needs {
		out = append(out, n.(string))
	}
	return strings.Join(out, " ")
}

// on is what p1's live feed says the checker is on: of several, the one that it told of last.
func (w *world) on() string {
	w.t.Helper()
	last, _ := w.checks()
	return last
}

// checks is what p1's live feed says the checker is on, once the projection
// shows everything written so far: what it told of last, and all of that. Each has the
// task, what for, how far it is, when it started and when it last got further, in minutes
// after w's first.
func (w *world) checks() (last, all string) {
	w.t.Helper()
	docs, err := w.reader.QueryLatest(context.Background(), query.Query{Collection: "feeds",
		Where: []query.Filter{{Field: "problem", Op: "==", Value: "p1"}}})
	if err != nil || len(docs) != 1 {
		w.t.Fatalf("%d live feeds, %v", len(docs), err)
	}
	if docs[0].Data["checking"] == nil && docs[0].Data["checks"] == nil {
		return "", ""
	}
	f, err := (&desk.Desk{Data: w.reader}).Feed(context.Background(), "p1")
	if err != nil || f.Checking == nil || len(f.Checks) == 0 {
		w.t.Fatalf("live feed %+v, %v", f, err)
	}
	says := func(c desk.Checking) string {
		first := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
		return fmt.Sprintf("%s %s %d/%d %v %v", c.Task, c.For, c.Step, c.Steps, c.Since.Sub(first).Minutes(), c.At.Sub(first).Minutes())
	}
	var each []string
	for _, c := range f.Checks {
		each = append(each, says(c))
	}
	return says(*f.Checking), strings.Join(each, ", ")
}

// tracked writes p1's live feed, as the desk does once its first task moves.
func (w *world) tracked() {
	w.t.Helper()
	if err := (&desk.Desk{Data: as(w.url, deskToken), Now: w.now}).Track(context.Background(), "p1"); err != nil {
		w.t.Fatal(err)
	}
}

// While the checker is on a card or a hand-in, the live feed says so, and
// with a card how far it is. Once it is through, whatever came of it, the
// feed says so no more.
func TestCheckerSaysWhatItIsOn(t *testing.T) {
	w, s := cardsWorld(t)
	w.tracked()
	is := func(when, want string) {
		t.Helper()
		if got := w.on(); got != want {
			t.Fatalf("%s, the feed says the checker is on %q, want %q", when, got, want)
		}
	}
	fail := true
	s.check = func(j SpecJob) (*problems.Card, error) {
		is("before its first run", "")
		j.Step(1, 3)
		is("on the branch", "t2 card 1/3 1 1")
		w.advance(time.Minute)
		j.Step(2, 3)
		is("on the first fake", "t2 card 2/3 1 2")
		if fail {
			return nil, errors.New("no pod")
		}
		return madeUp(j), nil
	}
	w.advance(time.Minute)
	w.attack(reviewer, "s2", map[string]string{"stub": wrongDouble})
	w.cards(0)
	is("after a card that couldn't be written", "")
	fail = false
	w.advance(-time.Minute)
	w.worker.later = nil
	w.cards(1)
	is("once the card is written", "")
	if got := w.live("t2"); got != " waiting-for-lock agent:house lock-waiting" {
		t.Fatalf("t2 is %q", got)
	}

	pullRequest(t, w.remote, 1, rightDouble)
	body := specBody("t1", sha(holdoutBody("t1")))
	w.handin(alice, "h1", "t1", body, pr(1), 3)
	w.runner.before = func(Job) error {
		is("on a hand-in", "t1 hand-in 0/0 2 2")
		return errors.New("no pod")
	}
	w.once(0)
	is("after a check that couldn't run", "")
	w.runner.before = func(Job) error { return nil }
	w.worker.later = nil
	w.once(1)
	is("once the hand-in passed", "")
	if got := w.live("t1"); got != "checking verified checker merge-waiting" {
		t.Fatalf("t1 is %q", got)
	}
}

// A checker that is cut off leaves its last word on the live feed. The next
// one takes it back when it starts, before it looks for anything to do.
func TestCheckerTakesBackAnOldWord(t *testing.T) {
	w, _ := cardsWorld(t)
	w.tracked()
	old := desk.Checking{Task: "t2", For: desk.ForCard, Step: 2, Steps: 3, Since: w.now(), At: w.now()}
	if err := (&desk.Desk{Data: w.worker.Data}).Checking(context.Background(), "p1", old); err != nil {
		t.Fatal(err)
	}
	if got := w.on(); got != "t2 card 2/3 0 0" {
		t.Fatalf("the feed says %q", got)
	}
	w.once(0)
	if got := w.on(); got != "" {
		t.Fatalf("the next checker leaves %q", got)
	}
}

// Each time the checker moves a task, with a card, a verdict or a merge, it
// brings its problem's live feed up to date. It leaves the feed alone when
// it moved nothing, and a task somebody holds stays theirs, however long
// the desk lets them hold it.
func TestCheckerTracks(t *testing.T) {
	w, _ := cardsWorld(t)
	ctx := context.Background()
	is := func(when, task, want string) {
		t.Helper()
		if got := w.live(task); got != want {
			t.Fatalf("%s, %s is %q, want %q", when, task, got, want)
		}
	}
	w.once(0)
	w.cards(0)
	w.merged(0)
	is("with nothing to do", "t1", "")

	w.write(olivia, create("tasks/t3", map[string]any{"problem": "p1", "title": "Double, a third time", "contentHash": sha("t3"),
		"status": "open", "createdAt": w.stamp(-5)}))
	w.spec("t3", "s3", specBody("t3", ""))
	w.lock("t3", "s3", specBody("t3", ""))
	patient := &desk.Desk{Data: as(w.url, deskToken), Now: w.now, Lease: 4 * time.Hour, MaxHold: 8 * time.Hour}
	if l, err := patient.Next(ctx, desk.Caller{Person: "bob"}, "p1"); err != nil || l.Task != "t3" {
		t.Fatalf("bob's lease %+v, %v", l, err)
	}
	w.advance(3 * time.Hour)
	w.attack(reviewer, "s2", map[string]string{"stub": wrongDouble})
	w.cards(1)
	is("with its card", "t2", " waiting-for-lock agent:house lock-waiting")
	is("while bob holds it", "t3", " leased bob")
	is("untouched", "t1", " open olivia")

	pullRequest(t, w.remote, 1, wrongDouble)
	pullRequest(t, w.remote, 2, knownDouble)
	body := specBody("t1", sha(holdoutBody("t1")))
	w.handin(alice, "h1", "t1", body, pr(1), 10)
	w.once(1)
	is("after a fail", "t1", " open checker")
	w.handin(alice, "h2", "t1", body, pr(2), 11)
	w.once(1)
	is("after a pass", "t1", "open verified checker merge-waiting")
	// The board says how much of it the tests run and where a review of it
	// starts, as the verdict does.
	st, err := patient.Status(ctx, as(w.url, olivia), desk.Caller{Person: "olivia"}, "p1")
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(st.Tasks, func(ts desk.TaskStatus) bool { return ts.Task == "t1" })
	if a := st.Tasks[i].Attention; len(a) != 1 || a[0].Pull != pr(2) || !strings.HasSuffix(a[0].Detail, " The tests run 2 of its 3 new statements.") ||
		len(a[0].ReadFirst) != 2 || a[0].ReadFirst[0].Where() != "calc/double.go:5" || a[0].ReadFirst[0].Why != "compares with 1200" ||
		a[0].ReadFirst[0].Code != "if n == 1200 {" || a[0].ReadFirst[1].Where() != "calc/double.go:6" || a[0].ReadFirst[1].Kind != problems.PlaceNotRun {
		t.Fatalf("t1 needs %+v", a)
	}
	squash(t, w.remote, 2)
	w.merged(1)
	is("once merged", "t1", "verified merged ")
}

// deafTo answers 503 to a request whose body has the words.
type deafTo string

func (d deafTo) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		if bytes.Contains(body, []byte(d)) {
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{}, Request: r, Body: http.NoBody}, nil
		}
	}
	return http.DefaultTransport.RoundTrip(r)
}

// hungOn never answers a request whose body has the words, and notes how
// long each of those would wait.
type hungOn struct {
	words string
	waits []time.Duration
}

func (h *hungOn) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		if bytes.Contains(body, []byte(h.words)) {
			until, _ := r.Context().Deadline()
			h.waits = append(h.waits, time.Until(until))
			<-r.Context().Done()
			return nil, r.Context().Err()
		}
	}
	return http.DefaultTransport.RoundTrip(r)
}

// A check waits no more than two seconds for the live feed to say what it
// is on, as docs/problems.md has it.
func TestCheckerCantSay(t *testing.T) {
	w := newWorld(t, map[int]string{1: rightDouble})
	w.tracked()
	var log bytes.Buffer
	w.worker.Log = slog.New(slog.NewTextHandler(&log, nil))
	feed := &hungOn{words: `"checking":{`}
	w.worker.Data.HTTP = &http.Client{Transport: feed}
	w.handin(alice, "h1", "t1", specBody("t1", sha(holdoutBody("t1"))), pr(1), 10)
	w.once(1)
	if v := w.get("verdicts/h1"); v["outcome"] != "pass" {
		t.Fatalf("verdict %v", v)
	}
	if len(feed.waits) != 1 || feed.waits[0] > 2*time.Second {
		t.Fatalf("it waited %v", feed.waits)
	}
	if s := log.String(); strings.Count(s, `msg="live feed not written" problem=p1`) != 1 || !strings.Contains(s, "context deadline exceeded") {
		t.Fatalf("the log says\n%s", s)
	}
}

// A live feed it can't write doesn't undo the move, and isn't an error: it
// goes to the log.
func TestCheckerCantTrack(t *testing.T) {
	w := newWorld(t, map[int]string{1: rightDouble})
	var log bytes.Buffer
	w.worker.Log = slog.New(slog.NewTextHandler(&log, nil))
	w.worker.Data.HTTP = &http.Client{Transport: deafTo(`"path":"feeds/p1"`)}
	w.handin(alice, "h1", "t1", specBody("t1", sha(holdoutBody("t1"))), pr(1), 10)
	w.once(1)
	if v := w.get("verdicts/h1"); v["outcome"] != "pass" {
		t.Fatalf("verdict %v", v)
	}
	if got := w.live("t1"); got != "" {
		t.Fatalf("t1 is %q in a live feed nobody could write", got)
	}
	if s := log.String(); !strings.Contains(s, `msg="live feed not written" problem=p1`) || !strings.Contains(s, "503") {
		t.Fatalf("the log says nothing of it:\n%s", s)
	}
	w.once(0)
}
