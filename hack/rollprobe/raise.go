package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"
)

// raise is what the probe does while something under the services is replaced
// (hack/raise.sh). A request may fail then, but a write that was acknowledged must be
// there afterwards. It says for how long clients got no answer.
type raise struct {
	*probe
	data, uid, run string
	patience       int // how many seconds to wait for a write to be readable
}

// acked is a write that was acknowledged.
type acked struct {
	id      string
	version uint64
}

type tally struct {
	sent, failed int
	gap          time.Duration
	at           time.Time // when the longest gap began
	first        error     // of the longest gap, or the first of all
}

func (r *raise) body() string {
	return fmt.Sprintf(`{"owner": %q, "status": "pending", "title": %q}`, r.uid, r.run)
}

func (r *raise) write(id string) (uint64, error) {
	b, err := r.answer(http.MethodPost, r.data+"/v1/documents/events/"+id, r.body())
	if err != nil {
		return 0, err
	}
	var a struct{ Version uint64 }
	if err := json.Unmarshal(b, &a); err != nil || a.Version == 0 {
		return 0, fmt.Errorf("an answer without a version: %s", b)
	}
	return a.Version, nil
}

// count asks the projection for the number of the run's documents.
func (r *raise) count() (int, error) {
	b, err := r.answer(http.MethodPost, r.data+"/v1/aggregate", fmt.Sprintf(
		`{"collection": "events", "where": [{"field": "owner", "op": "==", "value": %q}], "aggregations": [{"alias": "n", "op": "count"}]}`, r.uid))
	if err != nil {
		return 0, err
	}
	var a struct{ Result struct{ N int } }
	err = json.Unmarshal(b, &a)
	return a.Result.N, err
}

// measure repeats once until ctx ends, and finds the longest time in which none worked.
func measure(ctx context.Context, pause time.Duration, once func() error) (t tally) {
	good := time.Now()
	var why error
	for ctx.Err() == nil {
		err := once()
		t.sent++
		if err != nil {
			t.failed++
			if t.first == nil {
				t.first, t.at = err, good
			}
			if why == nil {
				why = err
			}
		} else {
			if gap := time.Since(good); gap > t.gap {
				t.gap = gap
				if why != nil {
					t.at, t.first = good, why
				}
			}
			good, why = time.Now(), nil
		}
		time.Sleep(pause)
	}
	if gap := time.Since(good); why != nil && gap > t.gap { // it never came back
		t.gap, t.at, t.first = gap, good, why
	}
	return t
}

// watch does its requests until ctx ends, then reads every acknowledged write back. It
// reports how many are lost.
func (r *raise) watch(ctx context.Context) (lost int) {
	seen := r.run + "-seen"
	for {
		if _, err := r.write(seen); err == nil {
			break
		} else if ctx.Err() != nil {
			fmt.Println("never started:", err)
			return 1
		}
		time.Sleep(time.Second)
	}
	fmt.Println("started")
	var wrote []acked
	n := 0
	names := []string{"write", "read", "query"}
	loops := []func() error{
		func() error {
			n++
			id := fmt.Sprintf("%s-%d", r.run, n)
			v, err := r.write(id)
			if err == nil {
				wrote = append(wrote, acked{id, v})
			}
			return err
		},
		func() error { return r.get(r.data + "/v1/documents/events/" + seen) },
		func() error { _, err := r.count(); return err },
	}
	tallies := make([]tally, len(loops))
	var all sync.WaitGroup
	for i, once := range loops {
		all.Go(func() { tallies[i] = measure(ctx, 100*time.Millisecond, once) })
	}
	all.Wait()
	for i, t := range tallies {
		fmt.Printf("%s: %d sent, %d failed, longest without an answer %s", names[i], t.sent, t.failed, t.gap.Round(10*time.Millisecond))
		if t.first != nil {
			fmt.Printf("; one failure, after %s: %.300v", t.at.UTC().Format(time.StampMilli), t.first)
		}
		fmt.Println()
	}

	var mu sync.Mutex
	for part := range slices.Chunk(wrote, max(1, len(wrote)/8+1)) {
		all.Go(func() {
			for _, w := range part {
				if err := r.readBack(w); err != nil {
					fmt.Printf("lost: events/%s at version %d: %v\n", w.id, w.version, err)
					mu.Lock()
					lost++
					mu.Unlock()
				}
			}
		})
	}
	all.Wait()
	// Queries have all of them too, and none that wasn't sent.
	var have int
	var err error
	for range 2 * r.patience {
		if have, err = r.count(); err == nil && have > len(wrote) {
			break
		}
		time.Sleep(time.Second)
	}
	if err != nil || have < len(wrote)+1 || have > n+1 {
		fmt.Printf("lost: queries find %d documents, of %d acknowledged and %d sent (%v)\n", have, len(wrote)+1, n+1, err)
		lost++
	}
	fmt.Printf("result: %d lost of %d acknowledged writes\n", lost, len(wrote))
	return lost
}

func (r *raise) readBack(w acked) (err error) {
	for range r.patience {
		if err = r.get(fmt.Sprintf("%s/v1/documents/events/%s?minVersion=%d", r.data, w.id, w.version)); err == nil {
			return nil
		}
		time.Sleep(time.Second)
	}
	return err
}
