// Command slatedb-spike compares a SlateDB projection with the Postgres
// one on the same workload (issue #425). See README.md.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"slices"
	"time"
)

// Doc is one document change, as a materializer batch carries it.
type Doc struct {
	Path    string
	Data    json.RawMessage
	Seq     uint64
	Deleted bool
}

var statuses = []string{"pending", "ok", "flagged", "rejected"}

// workload is the same shape as BenchmarkWriteManyIndexes: batches of 100
// documents of one collection. The first `initial` documents are new; after
// that half of each batch is new and half updates earlier documents.
func workload(batches, initial int) [][]Doc {
	var out [][]Doc
	seq, next := uint64(0), 0
	for b := range batches {
		var batch []Doc
		for i := range 100 {
			seq++
			id := next
			if next >= initial && i%2 == 1 {
				id = rand.IntN(next) // an update
			} else {
				next++
			}
			data, _ := json.Marshal(map[string]any{"owner": fmt.Sprintf("u%d", id%500), "status": statuses[(id+b)%4],
				"title": fmt.Sprintf("Flyer %d", id), "n": id, "body": "Jazz by the river, Saturday 8 pm, free entry, bring a chair"})
			batch = append(batch, Doc{Path: fmt.Sprintf("events/e%07d", id), Data: data, Seq: seq})
		}
		out = append(out, batch)
	}
	return out
}

type stats struct{ d []time.Duration }

func (s *stats) add(d time.Duration) { s.d = append(s.d, d) }
func (s *stats) String() string {
	slices.Sort(s.d)
	p := func(q float64) time.Duration { return s.d[int(q*float64(len(s.d)-1))] }
	return fmt.Sprintf("n=%d p50=%v p99=%v max=%v", len(s.d), p(.5).Round(10*time.Microsecond), p(.99).Round(10*time.Microsecond), s.d[len(s.d)-1].Round(10*time.Microsecond))
}

func main() {
	pgURL := flag.String("pg", os.Getenv("FLYERBASE_TEST_PG"), "Postgres URL; empty skips Postgres")
	s3 := flag.String("s3", "http://localhost:18333", "S3 endpoint (SeaweedFS)")
	bucket := flag.String("bucket", "slatespike", "an existing bucket")
	delay := flag.Duration("s3-delay", 0, "delay added before every object store request")
	batches := flag.Int("batches", 300, "batches of 100 documents")
	initial := flag.Int("initial", 10000, "documents before updates start")
	gets := flag.Int("gets", 2000, "random gets per phase")
	poll := flag.Uint64("reader-poll", 100, "a second replica's DbReader manifest and WAL poll interval, ms")
	durable := flag.Bool("durable", false, "wait for each SlateDB batch to reach object storage")
	flag.Parse()
	ctx := context.Background()

	endpoint := *s3
	if *delay > 0 {
		h, err := slowProxy(*s3, *delay)
		if err != nil {
			log.Fatal(err)
		}
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			log.Fatal(err)
		}
		go func() { _ = http.Serve(l, h) }()
		endpoint = "http://" + l.Addr().String()
	}
	opts := map[string]string{"aws_endpoint": endpoint, "aws_allow_http": "true", "aws_region": "us-east-1",
		"aws_access_key_id": "fbtest", "aws_secret_access_key": "fbtestsecret", "aws_virtual_hosted_style_request": "false"}
	work := workload(*batches, *initial)
	docs := 0
	for _, b := range work {
		docs += len(b)
	}
	paths := map[string]bool{}
	for _, b := range work {
		for _, d := range b {
			paths[d.Path] = true
		}
	}
	keys := make([]string, 0, len(paths))
	for p := range paths {
		keys = append(keys, p)
	}
	fmt.Printf("workload: %d batches, %d changes, %d documents; s3 delay %v, durable %v\n", len(work), docs, len(keys), *delay, *durable)

	// SlateDB
	dbPath := fmt.Sprintf("run-%d", time.Now().UnixNano())
	sl, open, err := OpenSlate("s3://"+*bucket, opts, dbPath)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("slatedb open (new): %v\n", open.Round(time.Millisecond))
	var ap stats
	start := time.Now()
	for i, b := range work {
		t := time.Now()
		if err := sl.Apply(b, b[len(b)-1].Seq, *durable); err != nil {
			log.Fatalf("apply %d: %v", i, err)
		}
		ap.add(time.Since(t))
	}
	el := time.Since(start)
	fmt.Printf("slatedb apply: %.0f changes/s, batch %v\n", float64(docs)/el.Seconds(), &ap)
	t := time.Now()
	if err := sl.db.Flush(); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("slatedb flush after load: %v\n", time.Since(t).Round(time.Millisecond))
	fmt.Printf("slatedb get warm: %v\n", gets_(*gets, keys, func(p string) error { _, ok, err := sl.Get(p); return check(ok, err) }))
	fmt.Printf("slatedb query owner==u7 (%d docs scanned): %v\n", len(keys), query_(func() (int, error) { return sl.QueryEq("events", "owner", "u7") }))
	if err := sl.Close(); err != nil {
		log.Fatal(err)
	}
	sl, open, err = OpenSlate("s3://"+*bucket, opts, dbPath)
	if err != nil {
		log.Fatal(err)
	}
	applied, err := sl.Applied()
	if err != nil || applied != work[len(work)-1][99].Seq {
		log.Fatalf("applied after reopen %d %v", applied, err)
	}
	fmt.Printf("slatedb open (existing, the scale-from-zero path): %v\n", open.Round(time.Millisecond))
	fmt.Printf("slatedb get cold (first reads after open): %v\n", gets_(*gets/10, keys, func(p string) error { _, ok, err := sl.Get(p); return check(ok, err) }))
	fmt.Printf("slatedb query cold: %v\n", query_(func() (int, error) { return sl.QueryEq("events", "owner", "u7") }))
	seq := work[len(work)-1][99].Seq
	lag, err := sl.ReaderLag("s3://"+*bucket, opts, dbPath, 20, *poll, func(i int) ([]Doc, uint64) {
		b := workload(1, 0)[0]
		for j := range b {
			seq++
			b[j].Seq = seq
		}
		return b, seq
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("slatedb second-replica reader lag (poll %d ms): %v\n", *poll, lag)
	if err := sl.Close(); err != nil {
		log.Fatal(err)
	}

	if *pgURL == "" {
		return
	}
	pg, err := OpenPG(ctx, *pgURL)
	if err != nil {
		log.Fatal(err)
	}
	ap = stats{}
	start = time.Now()
	for i, b := range work {
		t := time.Now()
		if err := pg.Apply(ctx, b, b[len(b)-1].Seq); err != nil {
			log.Fatalf("pg apply %d: %v", i, err)
		}
		ap.add(time.Since(t))
	}
	el = time.Since(start)
	fmt.Printf("postgres apply: %.0f changes/s, batch %v\n", float64(docs)/el.Seconds(), &ap)
	fmt.Printf("postgres get: %v\n", gets_(*gets, keys, func(p string) error { ok, err := pg.Get(ctx, p); return check(ok, err) }))
	fmt.Printf("postgres query owner==u7, no index: %v\n", query_(func() (int, error) { return pg.QueryEq(ctx, "events", "owner", "u7") }))
}

func check(ok bool, err error) error {
	if err == nil && !ok {
		return fmt.Errorf("missing document")
	}
	return err
}

func gets_(n int, keys []string, get func(string) error) *stats {
	var s stats
	for range n {
		p := keys[rand.IntN(len(keys))]
		t := time.Now()
		if err := get(p); err != nil {
			log.Fatalf("get %s: %v", p, err)
		}
		s.add(time.Since(t))
	}
	return &s
}

func query_(q func() (int, error)) string {
	var s stats
	var n int
	var first time.Duration
	for i := range 10 {
		t := time.Now()
		var err error
		if n, err = q(); err != nil {
			log.Fatal(err)
		}
		if i == 0 {
			first = time.Since(t)
		}
		s.add(time.Since(t))
	}
	return fmt.Sprintf("%d matches, first=%v %v", n, first.Round(10*time.Microsecond), &s)
}
