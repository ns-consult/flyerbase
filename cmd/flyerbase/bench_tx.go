package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ns-consult/flyerbase/sdk/go/flyerbase"
)

// benchTxReport is what bench transactions prints.
type benchTxReport struct {
	Transactions int            `json:"transactions"`
	Errors       map[string]int `json:"errors,omitempty"`
	Concurrency  int            `json:"concurrency"`
	Reads        int            `json:"reads"`
	Seconds      float64        `json:"seconds"`
	PerSecond    float64        `json:"transactionsPerSecond"`
	// Attempts of the transactions that committed.
	AttemptsP50 int     `json:"attemptsP50"`
	AttemptsP99 int     `json:"attemptsP99"`
	AttemptsMax int     `json:"attemptsMax"`
	P50Ms       float64 `json:"p50Ms"`
	P95Ms       float64 `json:"p95Ms"`
	P99Ms       float64 `json:"p99Ms"`
	MaxMs       float64 `json:"maxMs"`
}

func benchTxCmd(args []string, stdout io.Writer, hc *http.Client) error {
	fs := flag.NewFlagSet("bench transactions", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprintln(os.Stderr, benchUsage) }
	url := fs.String("url", envOr("FLYERBASE_DATA_URL", "http://localhost:8080"), "Data API base URL")
	token := fs.String("token", os.Getenv("FLYERBASE_TOKEN"), "bearer token of a caller allowed to create, read and update in -collection")
	o := benchTxOpts{}
	fs.StringVar(&o.collection, "collection", "bench", "collection to write")
	fs.IntVar(&o.n, "n", 200, "transactions to run")
	fs.IntVar(&o.concurrency, "c", 16, "transactions at a time")
	fs.IntVar(&o.reads, "reads", 0, "documents every transaction reads besides the shared one")
	fs.IntVar(&o.attempts, "attempts", 5, "how often a transaction may run")
	docJSON := fs.String("doc", "{}", "JSON fields every document starts from, so the writes pass the collection's rules (e.g. '{\"owner\":\"alice\"}')")
	asJSON := fs.Bool("json", false, "print the report as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(*docJSON), &o.doc); err != nil {
		return fmt.Errorf("-doc: %w", err)
	}
	if o.n < 1 || o.concurrency < 1 || o.attempts < 1 {
		return errors.New("-n, -c and -attempts must be at least 1")
	}
	if o.reads < 0 {
		return errors.New("-reads can't be negative")
	}
	if hc == nil {
		// The default transport keeps two idle connections to a host.
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.MaxIdleConnsPerHost = o.concurrency
		hc = &http.Client{Timeout: 30 * time.Second, Transport: tr}
	}
	c := flyerbase.New(*url, flyerbase.StaticToken(*token), flyerbase.WithHTTPClient(hc))
	rep, err := benchTx(context.Background(), c, o)
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(rep)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d transactions in %.2fs, %d at a time: %.0f transactions/s\n", rep.Transactions, rep.Seconds, rep.Concurrency, rep.PerSecond)
	fmt.Fprintf(&b, "attempts: p50 %d  p99 %d  max %d\n", rep.AttemptsP50, rep.AttemptsP99, rep.AttemptsMax)
	fmt.Fprintf(&b, "latency ms: p50 %.1f  p95 %.1f  p99 %.1f  max %.1f\n", rep.P50Ms, rep.P95Ms, rep.P99Ms, rep.MaxMs)
	for _, k := range slices.Sorted(maps.Keys(rep.Errors)) {
		fmt.Fprintf(&b, "errors %s: %d\n", k, rep.Errors[k])
	}
	_, err = io.WriteString(stdout, b.String())
	return err
}

type benchTxOpts struct {
	collection                      string
	n, concurrency, reads, attempts int
	doc                             map[string]any
}

func benchTx(ctx context.Context, c *flyerbase.Client, o benchTxOpts) (*benchTxReport, error) {
	run := fmt.Sprintf("t%d", time.Now().UnixNano())
	doc := func(count int) flyerbase.Data {
		d := flyerbase.Data{}
		maps.Copy(d, o.doc)
		d["benchRun"], d["benchCount"] = run, count
		return d
	}
	shared := c.Doc(o.collection + "/" + run)
	if _, err := shared.Create(ctx, doc(0)); err != nil {
		return nil, fmt.Errorf("create the shared document: %w", err)
	}
	others := make([]flyerbase.DocumentRef, o.reads)
	for i := range others {
		others[i] = c.Doc(fmt.Sprintf("%s/%s-%d", o.collection, run, i))
		if _, err := others[i].Create(ctx, doc(0)); err != nil {
			return nil, fmt.Errorf("create a document to read: %w", err)
		}
	}
	var (
		next     atomic.Int64
		mu       sync.Mutex
		wg       sync.WaitGroup
		lat      []time.Duration
		attempts []int
		errs     = map[string]int{}
		unknown  int
	)
	start := time.Now()
	for range min(o.concurrency, o.n) {
		wg.Go(func() {
			for next.Add(1) <= int64(o.n) {
				tries, t0 := 0, time.Now()
				_, err := c.RunTransaction(ctx, func(ctx context.Context, tx *flyerbase.Tx) error {
					tries++
					for _, d := range others {
						if _, err := tx.Get(ctx, d); err != nil {
							return err
						}
					}
					s, err := tx.Get(ctx, shared)
					if err != nil {
						return err
					}
					n, _ := s.Data["benchCount"].(float64)
					tx.Update(shared, flyerbase.Data{"benchCount": int(n) + 1})
					return nil
				}, flyerbase.MaxAttempts(o.attempts))
				took := time.Since(t0)
				mu.Lock()
				var fe *flyerbase.Error
				switch {
				case err == nil:
					lat, attempts = append(lat, took), append(attempts, tries)
				case errors.As(err, &fe):
					errs[fmt.Sprint(fe.Status)]++
					if fe.Status >= 500 {
						unknown++
					}
				default:
					errs["transport"]++
					unknown++
				}
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	elapsed := time.Since(start)
	if len(lat) == 0 {
		return nil, fmt.Errorf("no transaction committed: %v", errs)
	}
	s, err := shared.Get(ctx, flyerbase.Strong())
	if err != nil {
		return nil, fmt.Errorf("read the shared document: %w", err)
	}
	// A transaction whose answer was lost may have committed.
	if got, _ := s.Data["benchCount"].(float64); int(got) < len(lat) || int(got) > len(lat)+unknown {
		return nil, fmt.Errorf("%d transactions committed, but the shared document counts %v", len(lat), s.Data["benchCount"])
	}
	slices.Sort(lat)
	slices.Sort(attempts)
	rep := &benchTxReport{Transactions: len(lat), Errors: errs, Concurrency: o.concurrency, Reads: o.reads,
		Seconds: elapsed.Seconds(), PerSecond: float64(len(lat)) / elapsed.Seconds(),
		AttemptsP50: attempts[rank(len(attempts), 50)], AttemptsP99: attempts[rank(len(attempts), 99)], AttemptsMax: attempts[len(attempts)-1],
		P50Ms: pct(lat, 50), P95Ms: pct(lat, 95), P99Ms: pct(lat, 99), MaxMs: ms(lat[len(lat)-1])}
	return rep, nil
}
