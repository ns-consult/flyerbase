package lakehouse_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/stdlib"

	"github.com/ns-consult/flyerbase/internal/archive"
	"github.com/ns-consult/flyerbase/internal/archive/lakehouse"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/storage"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

const bucket = "flyerbase-archive-test"

var scope = subject.Scope{Project: "demo", Env: "dev", Database: "default"}

func writeN(t *testing.T, l *commitlog.Log, from, n int) uint64 {
	t.Helper()
	var last uint64
	for i := from; i < from+n; i++ {
		e, _ := event.New(event.DocumentCreated, fmt.Sprintf("documents/posts/p%d", i),
			event.Origin{Source: "//test", AuthType: event.AuthUser, AuthID: "alice"},
			event.DocumentData{New: map[string]any{"n": i}})
		seq, err := l.Append(context.Background(), fmt.Sprintf("posts/p%d", i), 0, e)
		if err != nil {
			t.Fatal(err)
		}
		last = seq
	}
	return last
}

// archiveUntil runs the archiver until a segment reaches last.
func archiveUntil(t *testing.T, a *archive.Archiver, last uint64) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	reached := make(chan struct{})
	a.OnSegment = func(s archive.Segment) {
		if s.Last >= last {
			select {
			case reached <- struct{}{}:
			default:
			}
		}
	}
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	select {
	case <-reached:
	case err := <-done:
		cancel()
		t.Fatalf("archiver stopped: %v", err)
	case <-time.After(20 * time.Second):
		cancel()
		t.Fatalf("no segment reached %d", last)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func rows(t *testing.T, tb *lakehouse.Table) (int64, int64) {
	t.Helper()
	tbl, err := tb.Catalog.LoadTable(context.Background(), tb.Ident())
	if err != nil {
		t.Fatal(err)
	}
	at, err := tbl.Scan().ToArrowTable(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer at.Release()
	return at.NumRows(), at.NumCols()
}

// The archiver registers its segments in an Iceberg table kept in the SQL
// catalog in Postgres, including segments archived before the table was
// set up, and never registers one twice.
func TestArchiveSegmentsBecomeAnIcebergTable(t *testing.T) {
	endpoint, key, secret := testenv.S3(t)
	endpoint, _ = testenv.GoogleFrontEnd(t, endpoint) // Iceberg's own client gets through it too
	pool := testenv.Postgres(t)
	_, js := testenv.NATS(t)
	ctx := context.Background()
	s3 := storage.NewS3(storage.S3Config{Endpoint: endpoint, Bucket: bucket, AccessKey: key, SecretKey: secret})
	if err := s3.EnsureBucket(ctx); err != nil {
		t.Fatal(err)
	}
	prefix := fmt.Sprintf("lake-%d", time.Now().UnixNano())
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}

	// Archived before the table existed.
	archiveUntil(t, &archive.Archiver{JS: js, Scope: scope, Store: s3, Prefix: prefix, MaxRecords: 10, MaxAge: 100 * time.Millisecond},
		writeN(t, l, 0, 20))

	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	cat, err := lakehouse.Open(ctx, lakehouse.Config{DB: db, Warehouse: "s3://" + bucket + "/" + prefix + "/iceberg",
		S3Endpoint: endpoint, S3Region: "us-east-1", S3AccessKey: key, S3SecretKey: secret})
	if err != nil {
		t.Fatal(err)
	}
	tb := &lakehouse.Table{Catalog: cat, Namespace: "demo_dev", Name: "log_default",
		Location: func(k string) string { return "s3://" + bucket + "/" + k }}

	// At start the archiver registers the two old segments, then each new one.
	archiveUntil(t, &archive.Archiver{JS: js, Scope: scope, Store: s3, Prefix: prefix, MaxRecords: 10, MaxAge: 100 * time.Millisecond, Table: tb},
		writeN(t, l, 100, 15))
	if n, cols := rows(t, tb); n != 35 || cols != 11 {
		t.Fatalf("table has %d rows, %d columns; want 35, 11", n, cols)
	}
	segs, _ := archive.Segments(ctx, s3, prefix, scope.Stream())
	keys := make([]string, len(segs))
	for i, s := range segs {
		keys[i] = s.Key
	}
	if n, err := tb.Register(ctx, keys); err != nil || n != 0 {
		t.Fatalf("registering again added %d (%v)", n, err)
	}
	tbl, _ := cat.LoadTable(ctx, tb.Ident())
	files, err := lakehouse.Files(ctx, tbl)
	if err != nil || len(files) != len(segs) || len(segs) != 4 {
		t.Fatalf("%d files for %d segments: %v", len(files), len(segs), err)
	}
}

// On a sharded database every shard's archiver registers into one table,
// at the same time. Each archiver gets its own Table value, as if it ran in
// its own process, so their commits race in the catalog.
func TestShardArchiversShareOneTable(t *testing.T) {
	endpoint, key, secret := testenv.S3(t)
	pool := testenv.Postgres(t)
	_, js := testenv.NATS(t)
	ctx := context.Background()
	s3 := storage.NewS3(storage.S3Config{Endpoint: endpoint, Bucket: bucket, AccessKey: key, SecretKey: secret})
	if err := s3.EnsureBucket(ctx); err != nil {
		t.Fatal(err)
	}
	prefix := fmt.Sprintf("lake-shards-%d", time.Now().UnixNano())
	const n = 4
	logs, err := commitlog.NewSharded(js, scope, n, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := logs.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	cat, err := lakehouse.Open(ctx, lakehouse.Config{DB: db, Warehouse: "s3://" + bucket + "/" + prefix + "/iceberg",
		S3Endpoint: endpoint, S3Region: "us-east-1", S3AccessKey: key, S3SecretKey: secret})
	if err != nil {
		t.Fatal(err)
	}
	newTable := func() *lakehouse.Table {
		return &lakehouse.Table{Catalog: cat, Namespace: "demo_dev", Name: "log_sharded",
			Location: func(k string) string { return "s3://" + bucket + "/" + k }}
	}
	tables := []*lakehouse.Table{newTable(), newTable(), newTable(), newTable()}
	if _, err := tables[0].Ensure(ctx); err != nil {
		t.Fatal(err)
	}

	const writes = 60
	last := map[int]uint64{}
	for i := range writes {
		path := fmt.Sprintf("posts/p%d", i)
		e, _ := event.New(event.DocumentCreated, "documents/"+path,
			event.Origin{Source: "//test", AuthType: event.AuthUser, AuthID: "alice"},
			event.DocumentData{New: map[string]any{"n": i}})
		v, err := logs.Append(ctx, path, commitlog.Any, e)
		if err != nil {
			t.Fatal(err)
		}
		last[v.Shard] = max(last[v.Shard], v.Seq)
	}
	if len(last) != n {
		t.Fatalf("writes landed in %d shards; the test needs all %d", len(last), n)
	}
	shards, _ := scope.Shards(n)
	var wg sync.WaitGroup
	for _, sh := range shards {
		wg.Add(1)
		go func() {
			defer wg.Done()
			archiveUntil(t, &archive.Archiver{JS: js, Scope: scope, Shard: sh, Store: s3, Prefix: prefix,
				MaxRecords: 3, MaxAge: 50 * time.Millisecond, Table: tables[sh.K]}, last[sh.K])
		}()
	}
	wg.Wait()
	if rows, _ := rows(t, tables[0]); rows != writes {
		t.Fatalf("table has %d rows, want %d from every shard", rows, writes)
	}
	tbl, _ := cat.LoadTable(ctx, tables[0].Ident())
	files, _ := lakehouse.Files(ctx, tbl)
	var segs int
	for _, sh := range shards {
		ss, _ := archive.Segments(ctx, s3, prefix, sh.Stream())
		segs += len(ss)
	}
	if len(files) != segs {
		t.Fatalf("%d files for %d segments", len(files), segs)
	}
}

// Rewriting a segment for an erasure swaps its data file in the table and
// expires the snapshots that still read the old one, whose file goes too.
func TestRewriteReplacesTheDataFile(t *testing.T) {
	endpoint, key, secret := testenv.S3(t)
	pool := testenv.Postgres(t)
	_, js := testenv.NATS(t)
	ctx := context.Background()
	s3 := storage.NewS3(storage.S3Config{Endpoint: endpoint, Bucket: bucket, AccessKey: key, SecretKey: secret})
	if err := s3.EnsureBucket(ctx); err != nil {
		t.Fatal(err)
	}
	prefix := fmt.Sprintf("lake-erase-%d", time.Now().UnixNano())
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })
	cat, err := lakehouse.Open(ctx, lakehouse.Config{DB: db, Warehouse: "s3://" + bucket + "/" + prefix + "/iceberg",
		S3Endpoint: endpoint, S3Region: "us-east-1", S3AccessKey: key, S3SecretKey: secret})
	if err != nil {
		t.Fatal(err)
	}
	tb := &lakehouse.Table{Catalog: cat, Namespace: "demo_dev", Name: "log_erase",
		Location: func(k string) string { return "s3://" + bucket + "/" + k }}
	last := writeN(t, l, 0, 20)
	archiveUntil(t, &archive.Archiver{JS: js, Scope: scope, Store: s3, Prefix: prefix, MaxRecords: 10, MaxAge: 100 * time.Millisecond, Table: tb}, last)
	if n, _ := rows(t, tb); n != 20 {
		t.Fatalf("%d rows before", n)
	}

	swap := func(ctx context.Context, old, next archive.Segment) error { return tb.Replace(ctx, old.Key, next.Key) }
	drop := func(r archive.Record) bool { return r.Path == "posts/p3" }
	segs, _ := archive.Segments(ctx, s3, prefix, scope.Stream())
	if n, err := archive.RewriteStream(ctx, s3, prefix, scope.Stream(), last, drop, swap); err != nil || n != 1 {
		t.Fatalf("rewrote %d: %v", n, err)
	}
	if n, _ := rows(t, tb); n != 19 {
		t.Fatalf("%d rows after, want 19", n)
	}
	tbl, _ := cat.LoadTable(ctx, tb.Ident())
	if n := len(tbl.Metadata().Snapshots()); n != 1 {
		t.Errorf("%d snapshots left; earlier ones still read the erased rows", n)
	}
	files, _ := lakehouse.Files(ctx, tbl)
	if files["s3://"+bucket+"/"+segs[0].Key] || len(files) != 2 {
		t.Errorf("files %v", files)
	}
	if _, err := s3.Get(ctx, segs[0].Key); err == nil {
		t.Error("old segment still stored")
	}
	// Again: nothing changes.
	if err := tb.Replace(ctx, segs[0].Key, segs[0].Key[:len(segs[0].Key)-len(".parquet")]+".r1.parquet"); err != nil {
		t.Fatal(err)
	}
	if n, _ := rows(t, tb); n != 19 {
		t.Fatalf("%d rows after a second replace", n)
	}
}
