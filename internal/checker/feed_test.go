package checker

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/desk"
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
	is("with its card", "t2", " waiting-for-lock olivia lock-waiting")
	is("while bob holds it", "t3", " leased bob")
	is("untouched", "t1", " open olivia")

	pullRequest(t, w.remote, 1, wrongDouble)
	pullRequest(t, w.remote, 2, rightDouble)
	body := specBody("t1", sha(holdoutBody("t1")))
	w.handin(alice, "h1", "t1", body, pr(1), 10)
	w.once(1)
	is("after a fail", "t1", " open checker")
	w.handin(alice, "h2", "t1", body, pr(2), 11)
	w.once(1)
	is("after a pass", "t1", "open verified checker merge-waiting")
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
