package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const benchUsage = `usage: flyerbase bench writes|transactions [flags]

writes creates -n documents in -collection over the Data API with -c concurrent
writers, then reads the last one with minVersion to time how far the
projection trails the last write. The single stream per database caps write
throughput; this measures where (docs/scaling.md).
Flags: -url U -token T -collection C -doc JSON -n N -c C -size BYTES -json

transactions runs -n transactions, -c at a time, that each read -reads
documents and one shared document, and add one to the shared one. The later of
two commits loses and runs again, -attempts times at most, so this measures
what a contended document costs. It ends with an error if the shared document
doesn't count every transaction that committed.
Flags: -url U -token T -collection C -doc JSON -n N -c C -reads N -attempts N -json`

// benchReport is what bench writes prints.
type benchReport struct {
	Writes      int            `json:"writes"`
	Errors      map[string]int `json:"errors,omitempty"`
	Concurrency int            `json:"concurrency"`
	Seconds     float64        `json:"seconds"`
	PerSecond   float64        `json:"writesPerSecond"`
	P50Ms       float64        `json:"p50Ms"`
	P95Ms       float64        `json:"p95Ms"`
	P99Ms       float64        `json:"p99Ms"`
	MaxMs       float64        `json:"maxMs"`
	// CatchUpMs is how long after the last write the projection served it.
	CatchUpMs float64 `json:"projectionCatchUpMs"`
}

func benchCmd(args []string, stdout io.Writer, hc *http.Client) error {
	if len(args) > 0 && args[0] == "transactions" {
		return benchTxCmd(args[1:], stdout, hc)
	}
	if len(args) == 0 || args[0] != "writes" {
		fmt.Fprintln(os.Stderr, benchUsage)
		return errors.New("missing or wrong arguments")
	}
	fs := flag.NewFlagSet("bench writes", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprintln(os.Stderr, benchUsage) }
	url := fs.String("url", envOr("FLYERBASE_DATA_URL", "http://localhost:8080"), "Data API base URL")
	token := fs.String("token", os.Getenv("FLYERBASE_TOKEN"), "bearer token of a caller allowed to create in -collection")
	coll := fs.String("collection", "bench", "collection to write")
	n := fs.Int("n", 1000, "documents to create")
	c := fs.Int("c", 16, "concurrent writers")
	size := fs.Int("size", 100, "bytes of payload per document")
	docJSON := fs.String("doc", "{}", "JSON fields every document starts from, so the writes pass the collection's rules (e.g. '{\"owner\":\"alice\"}')")
	asJSON := fs.Bool("json", false, "print the report as JSON")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(*docJSON), &doc); err != nil {
		return fmt.Errorf("-doc: %w", err)
	}
	if *n < 1 || *c < 1 {
		return errors.New("-n and -c must be at least 1")
	}
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	rep, err := benchWrites(context.Background(), hc, benchOpts{url: strings.TrimRight(*url, "/"), token: *token,
		collection: *coll, n: *n, concurrency: *c, size: *size, doc: doc})
	if err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(rep)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d writes in %.2fs with %d writers: %.0f writes/s\n", rep.Writes, rep.Seconds, rep.Concurrency, rep.PerSecond)
	fmt.Fprintf(&b, "latency ms: p50 %.1f  p95 %.1f  p99 %.1f  max %.1f\n", rep.P50Ms, rep.P95Ms, rep.P99Ms, rep.MaxMs)
	fmt.Fprintf(&b, "projection served the last write %.0f ms after it was acknowledged\n", rep.CatchUpMs)
	for k, v := range rep.Errors {
		fmt.Fprintf(&b, "errors %s: %d\n", k, v)
	}
	_, err = io.WriteString(stdout, b.String())
	return err
}

type benchOpts struct {
	url, token, collection string
	n, concurrency, size   int
	doc                    map[string]any
}

func benchWrites(ctx context.Context, hc *http.Client, o benchOpts) (*benchReport, error) {
	run := fmt.Sprintf("r%d", time.Now().UnixNano())
	payload := strings.Repeat("x", o.size)
	var (
		next    atomic.Int64
		mu      sync.Mutex
		lat     []time.Duration
		errs    = map[string]int{}
		maxVer  uint64
		lastAck time.Time
		maxPath string
		wg      sync.WaitGroup
	)
	do := func(method, path string, body any) (int, []byte, error) {
		var r io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			r = bytes.NewReader(b)
		}
		req, err := http.NewRequestWithContext(ctx, method, o.url+path, r)
		if err != nil {
			return 0, nil, err
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if o.token != "" {
			req.Header.Set("Authorization", "Bearer "+o.token)
		}
		res, err := hc.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer func() { _ = res.Body.Close() }()
		b, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		return res.StatusCode, b, nil
	}
	start := time.Now()
	for range min(o.concurrency, o.n) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := next.Add(1)
				if i > int64(o.n) {
					return
				}
				d := map[string]any{}
				for k, v := range o.doc {
					d[k] = v
				}
				d["benchN"], d["benchRun"], d["benchPayload"] = i, run, payload
				t0 := time.Now()
				st, body, err := do(http.MethodPost, fmt.Sprintf("/v1/documents/%s/%s-%d", o.collection, run, i), d)
				took := time.Since(t0)
				mu.Lock()
				switch {
				case err != nil:
					errs["transport"]++
				case st >= 300:
					errs[fmt.Sprint(st)]++
				default:
					lat = append(lat, took)
					var w struct {
						Path    string
						Version uint64
					}
					_ = json.Unmarshal(body, &w)
					if w.Version > maxVer {
						maxVer, maxPath, lastAck = w.Version, w.Path, time.Now()
					}
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	elapsed := time.Since(start)
	rep := &benchReport{Writes: len(lat), Concurrency: o.concurrency, Seconds: elapsed.Seconds()}
	if len(errs) > 0 {
		rep.Errors = errs
	}
	if len(lat) == 0 {
		return rep, fmt.Errorf("no write succeeded: %v", errs)
	}
	rep.PerSecond = float64(len(lat)) / elapsed.Seconds()
	sort.Slice(lat, func(i, j int) bool { return lat[i] < lat[j] })
	rep.P50Ms, rep.P95Ms, rep.P99Ms = pct(lat, 50), pct(lat, 95), pct(lat, 99)
	rep.MaxMs = ms(lat[len(lat)-1])
	// The projection has caught up once a read waiting for the highest
	// version answers.
	st, body, err := do(http.MethodGet, fmt.Sprintf("/v1/documents/%s?minVersion=%d", maxPath, maxVer), nil)
	if err != nil {
		return rep, fmt.Errorf("catch-up read: %w", err)
	}
	if st >= 300 {
		return rep, fmt.Errorf("catch-up read: %d %s", st, body)
	}
	rep.CatchUpMs = math.Max(0, ms(time.Since(lastAck)))
	return rep, nil
}

// pct is the p-th percentile of sorted latencies, in milliseconds.
func pct(sorted []time.Duration, p float64) float64 {
	return ms(sorted[rank(len(sorted), p)])
}

// rank is the index of the p-th percentile among n sorted values (nearest
// rank).
func rank(n int, p float64) int {
	i := int(math.Ceil(p/100*float64(n))) - 1
	return max(0, min(i, n-1))
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
