package lakehouse_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/archive"
	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/event"
	"github.com/ns-consult/flyerbase/internal/storage"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

// duck is a DuckDB database of its own that reads the bucket, as somebody's warehouse
// would: it has no way to the projection's Postgres or to NATS.
type duck struct {
	t                              *testing.T
	python, file, script           string
	endpoint, key, secret, archive string
}

const duckProgram = `
import duckdb, json, sys
a = json.load(sys.stdin)
c = duckdb.connect(a["file"])
c.execute("INSTALL httpfs; LOAD httpfs; SET TimeZone = 'UTC'")
c.execute(a["setup"])
for s in a["run"]:
    c.execute(s)
r = c.execute(a["query"])
print(json.dumps([dict(zip([d[0] for d in r.description], row)) for row in r.fetchall()], default=str))
`

func (d *duck) query(collections []string, load bool, query string) []map[string]any {
	d.t.Helper()
	host, err := url.Parse(d.endpoint)
	if err != nil {
		d.t.Fatal(err)
	}
	list, _ := json.Marshal(collections)
	in := map[string]any{"file": d.file, "query": query, "run": []string{}, "setup": fmt.Sprintf(`
		CREATE OR REPLACE SECRET (TYPE s3, KEY_ID '%s', SECRET '%s', ENDPOINT '%s', URL_STYLE 'path', USE_SSL false, REGION 'us-east-1');
		SET VARIABLE flyerbase_archive = '%s'; SET VARIABLE flyerbase_collections = %s`,
		d.key, d.secret, host.Host, d.archive, strings.ReplaceAll(string(list), `"`, `'`))}
	if load {
		in["run"] = []string{d.script}
	}
	b, _ := json.Marshal(in)
	var out, errs bytes.Buffer
	cmd := exec.CommandContext(d.t.Context(), d.python, "-c", duckProgram) //nolint:gosec // the test's own program
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(b), &out, &errs
	if err := cmd.Run(); err != nil {
		d.t.Fatalf("duckdb: %v\n%s", err, errs.String())
	}
	var rows []map[string]any
	if err := json.Unmarshal(out.Bytes(), &rows); err != nil {
		d.t.Fatalf("%v: %s", err, out.String())
	}
	return rows
}

// The load script of docs/warehouse.md, against a real store and a real engine.
func TestWarehouseLoad(t *testing.T) {
	endpoint, key, secret := testenv.S3(t)
	python := testenv.DuckDB(t)
	_, js := testenv.NATS(t)
	ctx := t.Context()
	s3 := storage.NewS3(storage.S3Config{Endpoint: endpoint, Bucket: bucket, AccessKey: key, SecretKey: secret})
	if err := s3.EnsureBucket(ctx); err != nil {
		t.Fatal(err)
	}
	prefix := fmt.Sprintf("warehouse-%d", time.Now().UnixNano())
	l := &commitlog.Log{JS: js, Scope: scope}
	if err := l.Ensure(ctx, 1); err != nil {
		t.Fatal(err)
	}
	write := func(typ, path string, d event.DocumentData) uint64 {
		t.Helper()
		e, _ := event.New(typ, "documents/"+path, event.Origin{Source: "//test", AuthType: event.AuthUser, AuthID: "alice"}, d)
		seq, err := l.Append(ctx, path, commitlog.Any, e)
		if err != nil {
			t.Fatal(err)
		}
		return seq
	}
	type m = map[string]any
	due := map[string]string{"due": "timestamp"}
	write(event.DocumentCreated, "posts/a", event.DocumentData{New: m{"n": 9007199254740993, "due": "2027-01-01T00:00:00Z"}, Types: due})
	write(event.DocumentCreated, "other/x", event.DocumentData{New: m{"secret": true}})
	write(event.DocumentCreated, "posts/a/comments/c", event.DocumentData{New: m{"text": "it's"}})
	write(event.DocumentUpdated, "posts/a", event.DocumentData{Old: m{"n": 9007199254740993, "due": "2027-01-01T00:00:00Z"}, New: m{"n": 2}, UpdateMask: []string{"n", "due"}})
	write(event.DocumentCreated, "posts/gone", event.DocumentData{New: m{"name": "Ann"}})
	write(event.DocumentUpdated, "posts/a", event.DocumentData{Old: m{"n": 2}}) // to an empty document
	last := write(event.DocumentDeleted, "posts/a", event.DocumentData{})
	archiver := func(maxAge time.Duration) *archive.Archiver {
		return &archive.Archiver{JS: js, Scope: scope, Store: s3, Prefix: prefix, MaxRecords: 3, MaxAge: maxAge}
	}
	archiveUntil(t, archiver(100*time.Millisecond), last)

	script, err := os.ReadFile("../../../deploy/warehouse/duckdb.sql")
	if err != nil {
		t.Fatal(err)
	}
	d := &duck{t: t, python: python, script: string(script), endpoint: endpoint, key: key, secret: secret,
		file: filepath.Join(t.TempDir(), "w.db"), archive: "s3://" + bucket + "/" + prefix + "/" + scope.Stream()}

	const changes = `SELECT seq, operation, path, collection, changed_by, before::VARCHAR AS b, before_types::VARCHAR AS bt, after::VARCHAR AS a, after_types::VARCHAR AS at,
		abs(epoch(now()) - epoch(time)) < 300 AS recent FROM flyerbase_changes ORDER BY seq`
	row := func(seq int, op, path string, b, bt, a, at any) m {
		return m{"seq": float64(seq), "operation": op, "path": path, "collection": path[:strings.LastIndex(path, "/")], "changed_by": "alice",
			"b": b, "bt": bt, "a": a, "at": at, "recent": true}
	}
	first, types := `{"due":"2027-01-01T00:00:00Z","n":9007199254740993}`, `{"due":"timestamp"}`
	want := []m{
		row(1, "create", "posts/a", nil, nil, first, types),
		row(4, "update", "posts/a", first, types, `{"n":2}`, nil),
		row(5, "create", "posts/gone", nil, nil, `{"name":"Ann"}`, nil),
		row(6, "update", "posts/a", `{"n":2}`, nil, `{}`, nil),
		row(7, "delete", "posts/a", nil, nil, nil, nil),
	}
	check := func(d *duck, collections []string, load bool, want []m) {
		t.Helper()
		got := d.query(collections, load, changes)
		if len(got) != len(want) {
			t.Fatalf("%d rows, want %d: %v", len(got), len(want), got)
		}
		for i := range want {
			if !reflect.DeepEqual(got[i], want[i]) {
				t.Errorf("row %d:\ngot  %v\nwant %v", i, got[i], want[i])
			}
		}
	}
	check(d, []string{"posts"}, true, want)
	check(d, []string{"posts"}, true, want) // nothing is added twice

	// A collection that joins the list later comes with its history.
	want = append(want[:1:1], append([]m{row(3, "create", "posts/a/comments/c", nil, nil, `{"text":"it's"}`, nil)}, want[1:]...)...)
	check(d, []string{"posts", "comments"}, true, want)

	// The same changes cut in another way, as after a crash of the archiver.
	keys, err := s3.List(ctx, prefix+"/")
	if err != nil {
		t.Fatal(err)
	}
	overlap := &archive.Archiver{JS: js, Scope: scope, Store: s3, Prefix: prefix + "-b", MaxRecords: 5, MaxAge: 100 * time.Millisecond}
	archiveUntil(t, overlap, last)
	more, err := s3.List(ctx, prefix+"-b/")
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range more {
		b, err := s3.Get(ctx, k)
		if err != nil {
			t.Fatal(err)
		}
		if err := s3.Put(ctx, strings.Replace(k, prefix+"-b/", prefix+"/", 1), bytes.NewReader(b), int64(len(b)), ""); err != nil {
			t.Fatal(err)
		}
	}
	fresh := func() *duck {
		c := *d
		c.file = filepath.Join(t.TempDir(), "fresh.db")
		return &c
	}
	check(fresh(), []string{"posts", "comments"}, true, want)
	for _, k := range more {
		if k = strings.Replace(k, prefix+"-b/", prefix+"/", 1); !strings.Contains(strings.Join(keys, "\n"), k) {
			if err := s3.Delete(ctx, k); err != nil {
				t.Fatal(err)
			}
		}
	}

	// An erasure: its event reaches the archive, and then the segments are written again. Here
	// the worker died before it deleted the old one.
	last = write(event.DocumentErased, "posts/gone", event.DocumentData{})
	archiveUntil(t, archiver(100*time.Millisecond), last)
	want = append(append(want[:3:3], want[4:]...), row(8, "erase", "posts/gone", nil, nil, nil, nil))
	check(d, []string{"posts", "comments"}, true, want)
	segs, err := archive.Segments(ctx, s3, prefix, scope.Stream())
	if err != nil {
		t.Fatal(err)
	}
	old, err := s3.Get(ctx, segs[1].Key)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := archive.Rewrite(ctx, s3, segs[1], func(r archive.Record) bool { return r.Path == "posts/gone" }, nil); err != nil {
		t.Fatal(err)
	}
	if err := s3.Put(ctx, segs[1].Key, bytes.NewReader(old), int64(len(old)), ""); err != nil {
		t.Fatal(err)
	}
	f := fresh()
	check(f, []string{"posts", "comments"}, true, want)
	if n := f.query(nil, false, `SELECT count(*) AS n FROM flyerbase_log WHERE after::VARCHAR LIKE '%Ann%'`); n[0]["n"] != 0.0 {
		t.Errorf("an erased value was loaded: %v", n)
	}
	if docs := f.query(nil, false, `SELECT path FROM flyerbase_documents`); len(docs) != 1 || docs[0]["path"] != "posts/a/comments/c" {
		t.Errorf("documents now: %v", docs)
	}

	// The longest wait: archive.maxAge, and what writing the segment and a load take.
	const maxAge = 4 * time.Second
	run, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		a := archiver(maxAge)
		a.MaxRecords = 1000
		done <- a.Run(run)
	}()
	defer func() {
		stop()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	for i := range 2 {
		seq, start := write(event.DocumentCreated, fmt.Sprintf("posts/late%d", i), event.DocumentData{New: m{}}), time.Now()
		for {
			began := time.Now()
			if r := d.query([]string{"posts", "comments"}, true, fmt.Sprintf(`SELECT count(*) AS n FROM flyerbase_changes WHERE seq = %d`, seq)); r[0]["n"] == 1.0 {
				t.Logf("readable after %s, its load took %s", time.Since(start), time.Since(began))
				break
			}
			if waited := began.Sub(start); waited > maxAge+5*time.Second {
				t.Fatalf("not there %s after the commit", waited)
			}
		}
	}
}
