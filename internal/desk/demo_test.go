package desk

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/caller"
)

// onBranch has a change of alice's for a task pass and reach p1's branch.
func (w *world) onBranch(l Lease, pull string) string {
	w.t.Helper()
	id := w.passed(l, pull)
	w.onBeta(commitOf("b1"), []BranchChange{{Task: l.Task, Handin: id, Head: passedHead}}, merged(l.Task))
	w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", stateIs(l.Task, StateMerged))
	return id
}

func (w *world) answers(s DemoSaid) (DemoAnswered, error) {
	w.t.Helper()
	return w.desk.AnswerDemo(context.Background(), as(w.url, asOlivia), "olivia", "p1", s)
}

// A yes is on record and approves nothing.
func TestDemoYes(t *testing.T) {
	w := newWorld(t)
	w.collects()
	w.releases = true
	id := w.onBranch(w.next(alice), seventh)
	before := w.changes(asOlivia, "olivia")
	if !before.CanAnswer || before.Changes[0].Answer != nil || w.changes(asBob, "bob").CanAnswer {
		t.Fatalf("olivia may answer: %s", mustJSON(t, before))
	}
	w.advance(time.Minute)
	got, err := w.answers(DemoSaid{Handin: id, Fits: true})
	want := DemoAnswered{Problem: "p1", Task: "t1", Handin: id, Answer: DemoAnswer{Fits: true, By: "olivia", At: w.now()}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("answered %s, %v; want %s", mustJSON(t, got), err, mustJSON(t, want))
	}
	docs := w.docs("demoAnswers", "p1")
	if len(docs) != 1 {
		t.Fatalf("on record: %s", mustJSON(t, docs))
	}
	checkSchema(t, "demo-answers", docs[0].Data)
	is := w.changes(asBob, "bob").Changes[0]
	if is.Answer == nil || !is.Answer.Fits || is.Answer.By != "olivia" || is.Approved != nil || is.View != before.Changes[0].View {
		t.Fatalf("after a yes: %s", mustJSON(t, is))
	}
	// The same again is the same answer.
	w.advance(time.Minute)
	if _, err := w.answers(DemoSaid{Handin: id, Fits: true}); err != nil || len(w.docs("demoAnswers", "p1")) != 1 {
		t.Fatalf("said twice: %v, %d on record", err, len(w.docs("demoAnswers", "p1")))
	}
}

// What is missing becomes an item in the owner's words, and the change stays. Whoever
// approves it later sees that something is missing.
func TestDemoImproveNext(t *testing.T) {
	w := newWorld(t)
	w.collects()
	id := w.onBranch(w.next(alice), seventh)
	view := w.changes(asOlivia, "olivia").Changes[0].View
	w.advance(time.Minute)
	const words = "Say how long it takes. Seconds are enough."
	got, err := w.answers(DemoSaid{Handin: id, Says: " " + words + "\n", Follows: FollowsNext})
	if err != nil || got.Answer.Item != "say-how-long-it-takes" || got.Answer.Says != words {
		t.Fatalf("answered %s, %v", mustJSON(t, got), err)
	}
	checkSchema(t, "demo-answers", w.docs("demoAnswers", "p1")[0].Data)
	item := w.get("tasks/" + got.Answer.Item)
	if str(item, "title") != "Say how long it takes" || !strings.HasPrefix(str(item, "wants"), words+"\n\nSomebody saw the demo of ") || !strings.Contains(str(item, "wants"), "(task t1)") {
		t.Fatalf("the item: %+v", item)
	}
	is := w.changes(asOlivia, "olivia").Changes
	if len(is) != 1 || is[0].Handin != id || is[0].Answer == nil || is[0].Answer.Item != got.Answer.Item || is[0].View == view || len(w.docs("rejections", "p1")) != 0 {
		t.Fatalf("the change stays: %s", mustJSON(t, is))
	}
}

// What has to be fixed first comes off, and nobody makes the change again before its tests
// ask for what was missing. Then the next change is asked about anew.
func TestDemoFixFirst(t *testing.T) {
	w := newWorld(t)
	w.collects()
	l := w.next(alice)
	id := w.onBranch(l, seventh)
	w.advance(time.Minute)
	const words = "It should double negative numbers too."
	if _, err := w.answers(DemoSaid{Handin: id, Says: words, Follows: FollowsFix}); err != nil {
		t.Fatal(err)
	}
	checkSchema(t, "demo-answers", w.docs("demoAnswers", "p1")[0].Data)
	if no := w.written("rejections/" + id); str(no.Data, "by") != "olivia" || str(no.Data, "reason") != words {
		t.Fatalf("the rejection: %+v", no.Data)
	}
	st := w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", stateIs("t1", StateOpen))
	if t1 := taskIn(t, st, "t1"); reasons(t1) != NeedsSpecFix || !strings.HasSuffix(t1.Attention[0].Detail, "isn't what they meant: "+words) {
		t.Fatalf("t1 needs %s", mustJSON(t, t1.Attention))
	}
	if n := len(w.changes(asOlivia, "olivia").Changes); n != 0 {
		t.Fatalf("a release would still bring %d", n)
	}
	w.onBeta(commitOf("b2"), nil) // the branch is built without it
	w.nothingOf(alice, "t1", "t1, the one you asked for, needs a new spec, since an attempt or its demo found its spec wrong")
	b, err := w.desk.WriterBrief(context.Background(), as(w.url, asOlivia), "p1", "t1")
	if err != nil {
		t.Fatal(err)
	}
	if text := b.Render(); !strings.Contains(text, words) || !strings.Contains(text, "say in what you publish which tests fail with it") {
		t.Fatalf("the writer reads:\n%s", text)
	}

	body := specBody("p1", "t1") + "# asks for negative numbers\n"
	w.specAs("p1", "t1", "s1-2", sum(body), body)
	w.lock("p1", "t1", "s1-2", body, 5)
	again := w.onBranch(w.waitUntilNext(t, "t1"), "https://github.com/o/r/pull/9")
	if is := w.changes(asOlivia, "olivia").Changes; len(is) != 1 || is[0].Handin != again || is[0].Answer != nil {
		t.Fatalf("the next change: %s", mustJSON(t, is))
	}
}

func TestDemoAnswerRefusals(t *testing.T) {
	w := newWorld(t)
	w.collects()
	id := w.passed(w.next(alice), seventh)
	ctx := context.Background()
	if _, err := w.answers(DemoSaid{Handin: id, Fits: true}); err == nil || !strings.Contains(err.Error(), "isn't on the problem's branch") {
		t.Fatalf("before it is on the branch: %v", err)
	}
	w.onBeta(commitOf("b1"), []BranchChange{{Task: "t1", Handin: id, Head: passedHead}}, merged("t1"))
	for name, c := range map[string]struct {
		said DemoSaid
		want string
	}{
		"a yes with words":  {DemoSaid{Fits: true, Says: "but"}, "a yes has nothing that is missing"},
		"nothing follows":   {DemoSaid{Says: "more"}, "say what follows from it"},
		"no words":          {DemoSaid{Says: " ", Follows: FollowsFix}, "what is missing: the note is empty"},
		"a secret":          {DemoSaid{Says: "use AKIA" + strings.Repeat("A", 16), Follows: FollowsNext}, "what is missing: the note looks as if"},
		"something unheard": {DemoSaid{Says: "more", Follows: "later"}, "say what follows from it"},
	} {
		c.said.Handin = id
		if _, err := w.answers(c.said); err == nil || !strings.HasPrefix(err.Error(), c.want) {
			t.Errorf("%s: %v; want %s", name, err, c.want)
		}
	}
	for person, claims := range map[string]caller.Claims{"bob": asBob, "": alicesDesk} {
		if _, err := w.desk.AnswerDemo(ctx, as(w.url, claims), person, "p1", DemoSaid{Handin: id, Fits: true}); !errors.Is(err, ErrNotAllowed) {
			t.Errorf("%q answers: %v", person, err)
		}
	}
	w.write(checkerClaims, released("t1", commitOf("c1"), w.now()))
	w.feed(&asOlivia, Caller{Person: "olivia"}, "p1", func(s Status) bool { return taskIn(t, s, "t1").Released != nil })
	if _, err := w.answers(DemoSaid{Handin: id, Says: "more", Follows: FollowsFix}); err == nil || !strings.Contains(err.Error(), "a release took it") {
		t.Fatalf("after a release: %v", err)
	}
	if n, r := len(w.docs("demoAnswers", "p1")), len(w.docs("rejections", "p1")); n+r != 0 {
		t.Fatalf("%d answers and %d rejections after refusals", n, r)
	}
}

// A new desk can be up before the rules that know its answers. It still says what there is
// to do, and only an answer itself is refused.
func TestDemoAnswersBeforeTheirRules(t *testing.T) {
	w := newWorld(t)
	w.collects()
	id := w.onBranch(w.next(alice), seventh)
	w.desk.Data.HTTP = &http.Client{Transport: noAnswersYet{}}
	is := w.changes(asOlivia, "olivia")
	if len(is.Changes) != 1 || is.Changes[0].Handin != id || is.Changes[0].Answer != nil {
		t.Fatalf("the changes: %s", mustJSON(t, is))
	}
	if l, err := w.desk.Next(context.Background(), bob, "p1"); err != nil && !errors.Is(err, ErrNoTask) {
		t.Fatalf("bob gets %+v, %v", l, err)
	}
	late := as(w.url, asOlivia)
	late.HTTP = &http.Client{Transport: noAnswersYet{}}
	if _, err := w.desk.AnswerDemo(context.Background(), late, "olivia", "p1", DemoSaid{Handin: id, Fits: true}); !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("answered: %v", err)
	}
}

// noAnswersYet is a Data API whose rules don't cover demoAnswers.
type noAnswersYet struct{}

func (noAnswersYet) RoundTrip(r *http.Request) (*http.Response, error) {
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	if strings.Contains(r.URL.String()+string(body), "demoAnswers") {
		rec := httptest.NewRecorder()
		http.Error(rec, `permission denied: no rules cover collection "demoAnswers"`, http.StatusForbidden)
		return rec.Result(), nil
	}
	return http.DefaultTransport.RoundTrip(r)
}
