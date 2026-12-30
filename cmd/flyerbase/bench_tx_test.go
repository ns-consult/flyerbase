package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

// Runs bench transactions against the Data API: every transaction that
// commits is counted in the shared document, and the report has the attempts.
func TestBenchTransactions(t *testing.T) {
	a := newKeepTypesAPI(t)
	run := func(more ...string) (benchTxReport, string, error) {
		var out bytes.Buffer
		err := benchCmd(append([]string{"transactions", "-url", a.base, "-token", a.token, "-collection", "posts",
			"-doc", `{"owner":"ana"}`}, more...), &out, http.DefaultClient)
		var rep benchTxReport
		_ = json.Unmarshal(out.Bytes(), &rep)
		return rep, out.String(), err
	}

	rep, _, err := run("-n", "30", "-c", "6", "-reads", "3", "-attempts", "100", "-json")
	if err != nil {
		t.Fatal(err)
	}
	if rep.Transactions != 30 || len(rep.Errors) != 0 || rep.Concurrency != 6 || rep.Reads != 3 {
		t.Errorf("report %+v, want 30 transactions, 6 at a time with 3 reads, and no errors", rep)
	}
	if rep.AttemptsP50 < 1 || rep.AttemptsP99 < rep.AttemptsP50 || rep.AttemptsMax < rep.AttemptsP99 ||
		rep.P50Ms <= 0 || rep.P95Ms < rep.P50Ms || rep.P99Ms < rep.P95Ms || rep.MaxMs < rep.P99Ms || rep.PerSecond <= 0 {
		t.Errorf("bad stats %+v", rep)
	}
	shared, reads, commits := "", 0, 0
	for _, r := range a.since() {
		path, doc := strings.CutPrefix(r.path, "/v1/documents/")
		switch {
		case r.method == http.MethodPost && doc && shared == "":
			shared = path
		case r.method == http.MethodGet && doc:
			reads++
		case strings.HasSuffix(r.path, "/v1/transactions/commit"):
			commits++
		}
	}
	d := a.read(shared)
	if d == nil || fmt.Sprint(d.Data["benchCount"]) != "30" || d.Data["owner"] != "ana" {
		t.Errorf("the shared document %q is %+v, want a count of 30 and the fields of -doc", shared, d)
	}
	if reads != commits*4+1 {
		t.Errorf("%d reads for %d commits, want 4 for each and one at the end", reads, commits)
	}

	// One at a time never loses.
	rep, text, err := run("-n", "5", "-c", "1")
	if err != nil || !strings.Contains(text, "5 transactions in ") || !strings.Contains(text, "attempts: p50 1  p99 1  max 1\n") {
		t.Errorf("one at a time: %+v %v\n%s", rep, err, text)
	}

	// A commit that says yes without writing is found out, and one that
	// fails is counted.
	var n atomic.Int32
	reply := func(status int, body string, every int32) func(http.ResponseWriter, *http.Request) bool {
		return func(w http.ResponseWriter, r *http.Request) bool {
			if !strings.HasSuffix(r.URL.Path, "/v1/transactions/commit") || n.Add(1)%every != 0 {
				return false
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
			return true
		}
	}
	a.answers(reply(http.StatusOK, `{"results":[]}`, 5))
	if _, _, err := run("-n", "5", "-c", "1"); err == nil || !strings.Contains(err.Error(), "5 transactions committed, but the shared document counts 4") {
		t.Errorf("a lost write: %v", err)
	}
	n.Store(0)
	a.answers(reply(http.StatusForbidden, `{"error":"no"}`, 2))
	if rep, _, err := run("-n", "6", "-c", "1", "-json"); err != nil || rep.Transactions != 3 || rep.Errors["403"] != 3 {
		t.Errorf("refused commits: %+v, %v", rep, err)
	}

	for _, bad := range [][]string{{"-n", "0"}, {"-c", "0"}, {"-attempts", "0"}, {"-reads", "-1"}, {"-doc", "["}} {
		if _, _, err := run(bad...); err == nil {
			t.Errorf("bench transactions %v was taken", bad)
		}
	}
}
