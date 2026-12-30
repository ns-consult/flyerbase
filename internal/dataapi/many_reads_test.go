package dataapi

import (
	"fmt"
	"math/rand/v2"
	"net/http"
	"strconv"
	"sync"
	"testing"

	"github.com/ns-consult/flyerbase/internal/commitlog"
)

// makeMany creates n documents posts/{prefix}0... and returns them as reads.
func makeMany(t *testing.T, f fixture, prefix string, n int) []any {
	t.Helper()
	var reads []any
	for len(reads) < n {
		var ws []any
		for i := len(reads); i < min(n, len(reads)+commitlog.MaxBatch); i++ {
			ws = append(ws, w("create", fmt.Sprintf("posts/%s%d", prefix, i), titled("alice", "x", 0)))
		}
		st, out := f.post(t, "alice", "/v1/batch", map[string]any{"writes": ws})
		if st != 200 {
			t.Fatal(st, out)
		}
		for _, r := range out["writes"].([]any) {
			m := r.(map[string]any)
			reads = append(reads, map[string]any{"path": m["path"], "version": m["version"]})
		}
	}
	return reads
}

// A transaction may read far more documents than a batch has room to check, and
// notices a change of any of them (issue #1165).
func TestTransactionReadsManyDocuments(t *testing.T) {
	f := setup(t)
	reads := makeMany(t, f, "m", 2000)
	for i := range 3 { // and some that aren't there
		reads = append(reads, map[string]any{"path": fmt.Sprintf("posts/none%d", i), "version": 0})
	}
	if st, out := f.post(t, "alice", "/v1/batch", map[string]any{"writes": []any{w("create", "posts/gone", titled("alice", "x", 0))}}); st != 200 {
		t.Fatal(st, out)
	}
	if st, out := f.post(t, "alice", "/v1/batch", map[string]any{"writes": []any{w("delete", "posts/gone", nil), w("create", "posts/header", titled("alice", "x", 0))}}); st != 200 {
		t.Fatal(st, out)
	}
	reads = append(reads, map[string]any{"path": "posts/gone", "version": 0})
	commit := func(writes ...any) (int, map[string]any) {
		t.Helper()
		if writes == nil {
			writes = []any{}
		}
		return f.post(t, "alice", "/v1/transactions/commit", map[string]any{"reads": reads, "writes": writes})
	}
	total := 0
	header := func() any { total++; return w("update", "posts/header", map[string]any{"body": total}) }
	if st, out := commit(header()); st != 200 {
		t.Fatal(st, out)
	}
	if st, out := commit(); st != 200 {
		t.Fatal("without writes:", st, out)
	}
	if st, out := commit(w("update", "posts/header", map[string]any{"body": total})); st != 200 {
		t.Fatal("a write that changes nothing:", st, out)
	}
	// Of those that are read, one that is also written.
	st, out := commit(header(), w("update", "posts/m1999", map[string]any{"body": 1}))
	if st != 200 {
		t.Fatal(st, out)
	}
	reads[1999] = map[string]any{"path": "posts/m1999", "version": out["writes"].([]any)[1].(map[string]any)["version"]}

	for i, c := range []struct {
		at    int
		write map[string]any
	}{
		{0, w("update", "posts/m0", map[string]any{"body": 1})},
		{499, w("update", "posts/m499", map[string]any{"body": 1})},
		{500, w("update", "posts/m500", map[string]any{"body": 1})},
		{1234, w("delete", "posts/m1234", nil)},
		{1999, w("update", "posts/m1999", map[string]any{"body": 2})},
		{2001, w("create", "posts/none1", titled("alice", "x", 0))},
		{2003, w("create", "posts/gone", titled("alice", "x", 0))},
	} {
		path := c.write["path"]
		st, out := f.post(t, "alice", "/v1/batch", map[string]any{"writes": []any{c.write}})
		if st != 200 {
			t.Fatal(st, out)
		}
		version := out["writes"].([]any)[0].(map[string]any)["version"]
		for name, ws := range map[string][]any{"with a write": {header()}, "without": nil} {
			if st, out := commit(ws...); st != 409 || out["path"] != path || out["version"] != version {
				t.Errorf("%d, %s: %d %v, want 409 for %v at %v", i, name, st, out, path, version)
			}
		}
		if c.write["op"] == "delete" {
			version = 0
		}
		reads[c.at] = map[string]any{"path": path, "version": version}
	}
	if st, out := commit(header()); st != 200 {
		t.Error("with the versions of now:", st, out)
	}
	for len(reads) <= MaxReads {
		reads = append(reads, map[string]any{"path": fmt.Sprintf("posts/more%d", len(reads)), "version": 0})
	}
	for name, ws := range map[string][]any{"with a write": {header()}, "without": nil} {
		if st, out := commit(ws...); st != http.StatusBadRequest || out["error"] != "bad request: a transaction reads at most 10000 documents" {
			t.Errorf("above the limit, %s: %d %v", name, st, out)
		}
	}
}

// Transactions that all read the same many documents, and write one of them,
// run as if one after the other: each writes the sum of what it read, plus one.
func TestManyReadsAreSerializable(t *testing.T) {
	f := setup(t)
	const docs, workers, each = 700, 4, 8
	makeMany(t, f, "s", docs)
	// One after the other, so that others write meanwhile: only the commit
	// makes sure that they were all there at one time.
	read := func() (sum float64, reads []any) {
		for _, i := range rand.Perm(docs) {
			path := fmt.Sprintf("posts/s%d", i)
			ev, version, _, err := f.log.Latest(t.Context(), path)
			if err != nil {
				t.Error(err)
				return 0, nil
			}
			dd, err := ev.Document()
			if err != nil {
				t.Error(err)
				return 0, nil
			}
			n, err := strconv.ParseFloat(fmt.Sprint(dd.New["body"]), 64)
			if err != nil {
				t.Error(err)
				return 0, nil
			}
			sum += n
			reads = append(reads, map[string]any{"path": path, "version": version})
		}
		return sum, reads
	}
	var mu sync.Mutex
	wrote := map[float64]int{} // the values written, by commits that went through
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for done := 0; done < each && !t.Failed(); {
				sum, reads := read()
				st, out := f.post(t, "alice", "/v1/transactions/commit", map[string]any{"reads": reads,
					"writes": []any{w("update", fmt.Sprintf("posts/s%d", rand.IntN(docs)), map[string]any{"body": sum + 1})}})
				switch st {
				case 200:
					mu.Lock()
					wrote[sum+1]++
					mu.Unlock()
					done++
				case 409:
				default:
					t.Error(st, out)
				}
			}
		})
	}
	wg.Wait()
	// A sum that two commits read is one that the later must not have missed.
	if len(wrote) != workers*each {
		t.Errorf("%d commits wrote %d different sums: %v", workers*each, len(wrote), wrote)
	}
}
