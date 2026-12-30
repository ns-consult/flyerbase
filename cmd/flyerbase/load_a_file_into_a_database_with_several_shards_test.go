package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ns-consult/flyerbase/internal/commitlog"
	"github.com/ns-consult/flyerbase/internal/dataapi"
	"github.com/ns-consult/flyerbase/internal/openapi/openapitest"
	"github.com/ns-consult/flyerbase/internal/rules"
	"github.com/ns-consult/flyerbase/internal/subject"
	"github.com/ns-consult/flyerbase/internal/testenv"
)

type loadShardsAPI struct {
	*httptest.Server
	t       *testing.T
	shards  int
	log     *commitlog.Log
	sharded *commitlog.Sharded
	token   string
	base    string

	mu      sync.Mutex
	asked   []keepTypesAsked
	instead func(w http.ResponseWriter, r *http.Request, body []byte) bool
}

func loadShardsNewAPI(t *testing.T, shards int) *loadShardsAPI {
	t.Helper()
	_, js := testenv.NATS(t)
	scope := subject.Scope{Project: "demo", Env: "dev", Database: "default"}
	a := &loadShardsAPI{
		t:      t,
		shards: shards,
		token:  lookDataWord("tok."),
		log:    &commitlog.Log{JS: js, Scope: scope},
	}
	if shards > 1 {
		sh, err := commitlog.NewSharded(js, scope, shards, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := sh.Ensure(t.Context(), 1); err != nil {
			t.Fatal(err)
		}
		a.sharded = sh
	} else {
		if err := a.log.Ensure(t.Context(), 1); err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	for name, text := range map[string]string{
		"s.cedarschema": `entity User; entity Doc; entity Locked;
action get, create, update, delete appliesTo { principal: [User], resource: [Doc, Locked] };`,
		"p.cedar": `@id("open") permit (principal, action, resource is Doc);`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rs, err := rules.LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	api := openapitest.DataAPI(t, (&dataapi.API{
		Log:      a.log,
		Shards:   a.sharded,
		Rules:    rules.New(rs),
		Types:    map[string]string{"*": "Doc", "locked": "Locked"},
		Source:   "//flyerbase/test",
		Verifier: keepTypesTokens(a.token),
	}).Handler())

	a.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		a.mu.Lock()
		a.asked = append(a.asked, keepTypesAsked{r.Method, r.URL.Path, r.URL.RawQuery, string(body)})
		instead := a.instead
		a.mu.Unlock()
		if instead != nil && instead(w, r, body) {
			return
		}
		api.ServeHTTP(w, r)
	}))
	a.base = a.URL
	t.Cleanup(a.Close)
	return a
}

func (a *loadShardsAPI) env() []string {
	return []string{"FLYERBASE_DATA_URL=" + a.base, "FLYERBASE_TOKEN=" + a.token}
}

func (a *loadShardsAPI) since() []keepTypesAsked {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := a.asked
	a.asked = nil
	return out
}

func (a *loadShardsAPI) setInstead(fn func(w http.ResponseWriter, r *http.Request, body []byte) bool) {
	a.mu.Lock()
	a.instead = fn
	a.mu.Unlock()
}

func (a *loadShardsAPI) run(args ...string) lookDataRun {
	a.t.Helper()
	return lookData(a.t, a.env(), append([]string{"data"}, args...)...)
}

func (a *loadShardsAPI) load(content string, extra ...string) lookDataRun {
	a.t.Helper()
	file := keepTypesFile(a.t, content)
	args := append([]string{"load", file}, extra...)
	return a.run(args...)
}

func (a *loadShardsAPI) read(path string) map[string]any {
	a.t.Helper()
	var (
		found bool
		err   error
	)
	var docData map[string]any
	if a.sharded != nil {
		sh, serr := subject.ShardOf(path, a.shards)
		if serr != nil {
			a.t.Fatalf("ShardOf %s: %v", path, serr)
		}
		ev, _, ok, e := a.sharded.Logs[sh].Latest(a.t.Context(), path)
		found, err = ok, e
		if err == nil && found {
			d, derr := ev.Document()
			if derr != nil {
				a.t.Fatalf("decode %s: %v", path, derr)
			}
			docData = d.New
			if docData == nil {
				docData = map[string]any{}
			}
		}
	} else {
		ev, _, ok, e := a.log.Latest(a.t.Context(), path)
		found, err = ok, e
		if err == nil && found {
			d, derr := ev.Document()
			if derr != nil {
				a.t.Fatalf("decode %s: %v", path, derr)
			}
			docData = d.New
			if docData == nil {
				docData = map[string]any{}
			}
		}
	}
	if err != nil {
		a.t.Fatalf("latest %s: %v", path, err)
	}
	if !found {
		return nil
	}
	return docData
}

func (a *loadShardsAPI) checkDocs(t *testing.T, docs []loadDataDoc) {
	t.Helper()
	last := map[string]loadDataDoc{}
	for _, d := range docs {
		p := strings.Trim(d.path, "/")
		last[p] = loadDataDoc{path: p, data: d.data, types: d.types}
	}
	for _, want := range last {
		got := a.read(want.path)
		if !reflect.DeepEqual(got, want.data) {
			t.Fatalf("doc %s: got %#v, want %#v", want.path, got, want.data)
		}
	}
}

func (a *loadShardsAPI) checkBatchesSingleShard(t *testing.T, shards int) []int {
	t.Helper()
	reqs := a.since()
	var sizes []int
	for _, q := range reqs {
		var body struct {
			Writes []struct {
				Path string `json:"path"`
			} `json:"writes"`
		}
		if q.method != http.MethodPost || !strings.HasSuffix(q.path, "/v1/batch") || json.Unmarshal([]byte(q.body), &body) != nil {
			t.Errorf("unexpected request %s %s", q.method, q.path)
			continue
		}
		if len(body.Writes) == 0 || len(body.Writes) > 500 || len(q.body) > 10<<20 {
			t.Errorf("invalid batch size: %d writes in %d bytes", len(body.Writes), len(q.body))
		}
		seen := map[string]bool{}
		wantShard := -1
		for _, w := range body.Writes {
			if seen[w.Path] {
				t.Errorf("batch contains duplicate path %q", w.Path)
			}
			seen[w.Path] = true
			sh, err := subject.ShardOf(w.Path, shards)
			if err != nil {
				t.Errorf("ShardOf(%q, %d): %v", w.Path, shards, err)
				continue
			}
			if wantShard == -1 {
				wantShard = sh
			} else if sh != wantShard {
				t.Errorf("batch mixed shard %d and shard %d (%q)", wantShard, sh, w.Path)
			}
		}
		sizes = append(sizes, len(body.Writes))
	}
	return sizes
}

func loadShardsPathForShard(prefix string, shards, wantShard int, startIdx *int) string {
	for {
		*startIdx++
		p := fmt.Sprintf("%s/d-%d", prefix, *startIdx)
		sh, err := subject.ShardOf(p, shards)
		if err == nil && sh == wantShard {
			return p
		}
	}
}

var loadShardsFromLineRe = regexp.MustCompile(`go on with -from-line (\d+)\b`)

func loadShardsFromLine(t *testing.T, r lookDataRun) int {
	t.Helper()
	if r.exit == 0 {
		t.Fatalf("expected non-zero exit, got %v", r)
	}
	m := loadShardsFromLineRe.FindAllStringSubmatch(r.stderr, -1)
	if len(m) != 1 {
		t.Fatalf("expected error with 'go on with -from-line N' once, got:\n%s", r.stderr)
	}
	n, err := strconv.Atoi(m[0][1])
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// TestLoadAFileIntoADatabaseWithSeveralShardsDemo shows loading a JSONL file
// into a 4-shard database: refused without -shards, loaded cleanly with
// -shards 4, and skipped on repeat with -shards 4 -only-new.
func TestLoadAFileIntoADatabaseWithSeveralShardsDemo(t *testing.T) {
	a := loadShardsNewAPI(t, 4)
	// Fixed deterministic paths spanning multiple shards of a 4-shard DB.
	docs := []loadDataDoc{
		{path: "posts/p1", data: map[string]any{"title": "Jazz night"}},
		{path: "posts/p2", data: map[string]any{"title": "Book fair"}},
		{path: "posts/p3", data: map[string]any{"title": "Flea market"}},
		{path: "posts/p4", data: map[string]any{"title": "Film club"}},
	}
	var text strings.Builder
	for _, d := range docs {
		b, _ := json.Marshal(map[string]any{"path": d.path, "data": d.data})
		text.Write(b)
		text.WriteByte('\n')
	}
	file := filepath.Join(t.TempDir(), "posts.jsonl")
	if err := os.WriteFile(file, []byte(text.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	rNoFlag := a.run("load", file)
	fmt.Printf("$ flyerbase data load posts.jsonl\n%s%s", rNoFlag.stdout, rNoFlag.stderr)

	rWithShards := a.run("load", file, "-shards", "4")
	fmt.Printf("$ flyerbase data load posts.jsonl -shards 4\n%s%s", rWithShards.stdout, rWithShards.stderr)

	rOnlyNew := a.run("load", file, "-shards", "4", "-only-new")
	fmt.Printf("$ flyerbase data load posts.jsonl -shards 4 -only-new\n%s%s", rOnlyNew.stdout, rOnlyNew.stderr)

	if rNoFlag.exit == 0 || !strings.Contains(rNoFlag.stderr, "-shards") {
		t.Fatalf("without -shards on 4-shard DB: want non-zero error naming -shards, got %v", rNoFlag)
	}
	if rWithShards.exit != 0 || rWithShards.stdout != "4 written, 0 skipped\n" {
		t.Fatalf("-shards 4: got %v, want '4 written, 0 skipped'", rWithShards)
	}
	if rOnlyNew.exit != 0 || rOnlyNew.stdout != "0 written, 4 skipped\n" {
		t.Fatalf("-shards 4 -only-new: got %v, want '0 written, 4 skipped'", rOnlyNew)
	}
	a.checkDocs(t, docs)
}

// TestLoadAFileIntoADatabaseWithSeveralShardsBatchingAndEfficiency checks
// single-shard batching (including subcollections), request count efficiency on
// interleaved documents, empty inputs, and the 1024-shard upper bound.
func TestLoadAFileIntoADatabaseWithSeveralShardsBatchingAndEfficiency(t *testing.T) {
	a := loadShardsNewAPI(t, 4)
	coll := lookDataWord("items")
	idx := 0
	var docs []loadDataDoc
	// Interleave shards 0, 1, 2, 3 round-robin so naive flush-on-shard-change sends 1600 requests.
	for i := range 1600 {
		sh := i % 4
		p := loadShardsPathForShard(coll, 4, sh, &idx)
		if i%25 == 0 {
			// Subcollection document must stay on its top-level document's shard.
			p = p + "/notes/n-" + strconv.Itoa(i)
		}
		d := loadDataDoc{path: p, data: map[string]any{"i": float64(i), "sh": float64(sh)}}
		if i%100 == 0 {
			d.data, d.types = keepTypesDocument()
		}
		docs = append(docs, d)
	}
	r := a.load(loadDataLines(t, docs), "-shards", "4")
	if r.exit != 0 || r.stdout != "1600 written, 0 skipped\n" {
		t.Fatalf("load 1600 across 4 shards: %v", r)
	}
	sizes := a.checkBatchesSingleShard(t, 4)
	// Ideal is 4..8 batches (400 docs/shard -> 4 batches). Cap at 16 to catch per-doc or flush-on-switch.
	if len(sizes) > 16 {
		t.Errorf("1600 interleaved docs on 4 shards took %d requests (%v), want <= 16", len(sizes), sizes)
	}
	a.checkDocs(t, docs)

	// Empty and blank-only files with -shards 4 send zero requests.
	for _, blank := range []string{"", "\n", " \t\r\n"} {
		r := a.load(blank, "-shards", "4")
		if r.exit != 0 || r.stdout != "0 written, 0 skipped\n" {
			t.Errorf("blank file with -shards 4: %v", r)
		}
	}
	if reqs := a.since(); len(reqs) != 0 {
		t.Errorf("blank files with -shards 4 sent %d requests, want 0", len(reqs))
	}

	// Exact upper bound: -shards 1024 against a loopback batch server enforcing 1024-shard rule.
	var batchCount atomic.Int64
	srv1024 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Writes []struct {
				Path string `json:"path"`
			} `json:"writes"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		wantShard := -1
		writes := make([]map[string]any, len(req.Writes))
		for i, wr := range req.Writes {
			sh, err := subject.ShardOf(wr.Path, 1024)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if wantShard == -1 {
				wantShard = sh
			} else if sh != wantShard {
				lookDataReply(w, http.StatusBadRequest, map[string]any{
					"error": fmt.Sprintf("bad request: batch spans shards: %s is in shard %d, %s in shard %d", req.Writes[0].Path, wantShard, wr.Path, sh),
				})
				return
			}
			writes[i] = map[string]any{"path": wr.Path, "version": 1, "eventId": "e1"}
		}
		batchCount.Add(1)
		lookDataReply(w, http.StatusOK, map[string]any{"writes": writes})
	}))
	defer srv1024.Close()

	var docs1024 []loadDataDoc
	p1024 := lookDataWord("s1024")
	idx1024 := 0
	for _, target := range []int{0, 1, 511, 1023} {
		for j := range 25 {
			p := loadShardsPathForShard(p1024, 1024, target, &idx1024)
			docs1024 = append(docs1024, loadDataDoc{path: p, data: map[string]any{"v": float64(j)}})
		}
	}
	r1024 := lookData(t, []string{"FLYERBASE_DATA_URL=" + srv1024.URL, "FLYERBASE_TOKEN=t"}, "data", "load", keepTypesFile(t, loadDataLines(t, docs1024)), "-shards", "1024")
	if r1024.exit != 0 || r1024.stdout != "100 written, 0 skipped\n" {
		t.Fatalf("-shards 1024 failed: %v", r1024)
	}
	if got := batchCount.Load(); got < 4 || got > 12 {
		t.Errorf("-shards 1024 with 4 active shards took %d batches, want 4..12", got)
	}
}

// TestLoadAFileIntoADatabaseWithSeveralShardsSameDocumentTwiceAndOnlyNew
// verifies duplicate documents (adjacent and far apart across batches) with
// and without -only-new, plus pre-existing documents across shards.
func TestLoadAFileIntoADatabaseWithSeveralShardsSameDocumentTwiceAndOnlyNew(t *testing.T) {
	// Subcase A: without -only-new, later line wins (both adjacent and separated across batches).
	a := loadShardsNewAPI(t, 4)
	coll := lookDataWord("dup")
	idx := 0
	p0 := loadShardsPathForShard(coll, 4, 0, &idx)
	p1 := loadShardsPathForShard(coll, 4, 1, &idx)
	p2 := loadShardsPathForShard(coll, 4, 2, &idx)

	var docs []loadDataDoc
	docs = append(docs,
		loadDataDoc{path: p0, data: map[string]any{"ver": "first-p0"}},
		loadDataDoc{path: "/" + p0 + "/", data: map[string]any{"ver": "second-p0"}},
		loadDataDoc{path: p1, data: map[string]any{"ver": "first-p1"}},
		loadDataDoc{path: p2, data: map[string]any{"ver": "first-p2"}},
	)
	// Fill > 520 docs on shard 0 and others so first and last occurrences span separate batches.
	for i := range 600 {
		p := loadShardsPathForShard(coll, 4, i%4, &idx)
		docs = append(docs, loadDataDoc{path: p, data: map[string]any{"fill": float64(i)}})
	}
	docs = append(docs,
		loadDataDoc{path: p0, data: map[string]any{"ver": "final-p0"}},
		loadDataDoc{path: p1, data: map[string]any{"ver": "final-p1"}},
		loadDataDoc{path: p2, data: map[string]any{"ver": "final-p2"}},
	)

	r := a.load(loadDataLines(t, docs), "-shards", "4")
	wantOut := fmt.Sprintf("%d written, 0 skipped\n", len(docs))
	if r.exit != 0 || r.stdout != wantOut {
		t.Fatalf("duplicates without -only-new: got %v, want %q", r, wantOut)
	}
	a.checkBatchesSingleShard(t, 4)
	for path, wantVer := range map[string]string{p0: "final-p0", p1: "final-p1", p2: "final-p2"} {
		if got := a.read(path); !reflect.DeepEqual(got, map[string]any{"ver": wantVer}) {
			t.Errorf("without -only-new %s = %#v, want ver=%q", path, got, wantVer)
		}
	}

	// Subcase B: with -only-new on a fresh 4-shard DB, first line wins and duplicates are skipped.
	b := loadShardsNewAPI(t, 4)
	r = b.load(loadDataLines(t, docs), "-shards", "4", "-only-new")
	// 4 duplicate lines: second-p0, final-p0, final-p1, final-p2.
	wantOnlyNew := fmt.Sprintf("%d written, 4 skipped\n", len(docs)-4)
	if r.exit != 0 || r.stdout != wantOnlyNew {
		t.Fatalf("duplicates with -only-new: got %v, want %q", r, wantOnlyNew)
	}
	b.checkBatchesSingleShard(t, 4)
	for path, wantVer := range map[string]string{p0: "first-p0", p1: "first-p1", p2: "first-p2"} {
		if got := b.read(path); !reflect.DeepEqual(got, map[string]any{"ver": wantVer}) {
			t.Errorf("with -only-new %s = %#v, want ver=%q", path, got, wantVer)
		}
	}

	// Subcase C: pre-existing docs across all 4 shards are left untouched and counted as skipped.
	c := loadShardsNewAPI(t, 4)
	collC := lookDataWord("pre")
	idxC := 0
	var preDocs, mixDocs []loadDataDoc
	for sh := range 4 {
		for j := range 5 {
			p := loadShardsPathForShard(collC, 4, sh, &idxC)
			preDocs = append(preDocs, loadDataDoc{path: p, data: map[string]any{"state": "old", "j": float64(j)}})
			mixDocs = append(mixDocs, loadDataDoc{path: p, data: map[string]any{"state": "overwrite", "j": float64(j)}})
		}
		for j := range 5 {
			p := loadShardsPathForShard(collC, 4, sh, &idxC)
			mixDocs = append(mixDocs, loadDataDoc{path: p, data: map[string]any{"state": "new", "j": float64(j)}})
		}
	}
	if r := c.load(loadDataLines(t, preDocs), "-shards", "4"); r.exit != 0 || r.stdout != "20 written, 0 skipped\n" {
		t.Fatalf("pre-load: %v", r)
	}
	c.since()
	r = c.load(loadDataLines(t, mixDocs), "-shards", "4", "-only-new")
	if r.exit != 0 || r.stdout != "20 written, 20 skipped\n" {
		t.Fatalf("mixed -only-new: got %v, want '20 written, 20 skipped'", r)
	}
	c.checkBatchesSingleShard(t, 4)
	for _, d := range preDocs {
		if got := c.read(d.path); !reflect.DeepEqual(got, d.data) {
			t.Errorf("pre-existing %s overwritten: got %#v, want %#v", d.path, got, d.data)
		}
	}
	// Repeating the entire mixed file with -only-new skips all 40.
	r = c.load(loadDataLines(t, mixDocs), "-shards", "4", "-only-new")
	if r.exit != 0 || r.stdout != "0 written, 40 skipped\n" {
		t.Fatalf("repeat -only-new: got %v, want '0 written, 40 skipped'", r)
	}
}

// TestLoadAFileIntoADatabaseWithSeveralShardsSkewedStreamingMemory verifies
// that load streams and flushes as it reads without buffering the whole file
// in memory, both by document count and by byte size when almost all documents
// land on one shard.
func TestLoadAFileIntoADatabaseWithSeveralShardsSkewedStreamingMemory(t *testing.T) {
	// Subcase A: Count-driven skewed stream over stdin pipe (99%+ on shard 0).
	a := loadShardsNewAPI(t, 4)
	var committedDocs atomic.Int64
	flushedBeforeEOF := make(chan struct{}, 1)
	a.setInstead(func(_ http.ResponseWriter, _ *http.Request, body []byte) bool {
		var req struct {
			Writes []struct{ Path string } `json:"writes"`
		}
		if json.Unmarshal(body, &req) == nil {
			if committedDocs.Add(int64(len(req.Writes))) >= 500 {
				select {
				case flushedBeforeEOF <- struct{}{}:
				default:
				}
			}
		}
		return false // let real sharded Data API handle it
	})

	coll := lookDataWord("skew")
	idx := 0
	var firstWave, secondWave []loadDataDoc
	// 1200 docs in wave 1: 1197 on shard 0, 1 each on shards 1, 2, 3.
	for sh := 1; sh <= 3; sh++ {
		firstWave = append(firstWave, loadDataDoc{path: loadShardsPathForShard(coll, 4, sh, &idx), data: map[string]any{"sh": float64(sh)}})
	}
	for i := range 1197 {
		firstWave = append(firstWave, loadDataDoc{path: loadShardsPathForShard(coll, 4, 0, &idx), data: map[string]any{"i": float64(i)}})
	}
	for i := range 100 {
		secondWave = append(secondWave, loadDataDoc{path: loadShardsPathForShard(coll, 4, 0, &idx), data: map[string]any{"w2": float64(i)}})
	}

	in, out, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = in.Close()
		_ = out.Close()
	}()

	loadDone := make(chan struct{})
	writeErr := make(chan error, 1)
	go func() {
		if _, err := io.WriteString(out, loadDataLines(t, firstWave)); err != nil {
			writeErr <- err
			_ = out.Close()
			return
		}
		// Hold the pipe open (no EOF yet) until load has already flushed >= 500 docs.
		select {
		case <-flushedBeforeEOF:
		case <-loadDone:
			writeErr <- nil
			_ = out.Close()
			return
		case <-time.After(15 * time.Second):
			writeErr <- fmt.Errorf("load did not flush shard 0 before EOF (received %d docs)", committedDocs.Load())
			_ = out.Close()
			return
		}
		if _, err := io.WriteString(out, loadDataLines(t, secondWave)); err != nil {
			writeErr <- err
		} else {
			writeErr <- nil
		}
		_ = out.Close()
	}()

	wasStdin := os.Stdin
	os.Stdin = in
	r := a.run("load", "-", "-shards", "4")
	os.Stdin = wasStdin
	close(loadDone)
	_ = in.Close()

	werr := <-writeErr
	if r.exit != 0 || r.stdout != "1300 written, 0 skipped\n" {
		t.Fatalf("skewed count stream: %v (writer: %v)", r, werr)
	}
	if werr != nil {
		t.Fatal(werr)
	}
	a.checkBatchesSingleShard(t, 4)

	// Subcase B: Size-driven skewed stream (~24 MiB of 200 KiB docs, almost all on shard 0).
	var recvDocs atomic.Int64
	var recvBatches atomic.Int64
	sizeFlushed := make(chan struct{}, 1)
	sizeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if len(body) > 10<<20 {
			http.Error(w, "batch too large", http.StatusRequestEntityTooLarge)
			return
		}
		var req struct {
			Writes []struct {
				Path string `json:"path"`
			} `json:"writes"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		wantShard := -1
		writes := make([]map[string]any, len(req.Writes))
		for i, wr := range req.Writes {
			sh, err := subject.ShardOf(wr.Path, 4)
			if err != nil || (wantShard != -1 && sh != wantShard) {
				lookDataReply(w, http.StatusBadRequest, map[string]any{"error": "batch spans shards"})
				return
			}
			wantShard = sh
			writes[i] = map[string]any{"path": wr.Path, "version": 1, "eventId": "e1"}
		}
		recvBatches.Add(1)
		if recvDocs.Add(int64(len(req.Writes))) >= 40 {
			select {
			case sizeFlushed <- struct{}{}:
			default:
			}
		}
		lookDataReply(w, http.StatusOK, map[string]any{"writes": writes})
	}))
	defer sizeSrv.Close()

	in2, out2, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = in2.Close()
		_ = out2.Close()
	}()

	bigVal := strings.Repeat("x", 200*1024)
	collB := lookDataWord("big")
	idxB := 0
	loadDone2 := make(chan struct{})
	writeErr2 := make(chan error, 1)
	go func() {
		writeLine := func(path string) error {
			b, _ := json.Marshal(map[string]any{"path": path, "data": map[string]any{"pad": bigVal}})
			b = append(b, '\n')
			_, err := out2.Write(b)
			return err
		}
		for sh := 1; sh <= 3; sh++ {
			if err := writeLine(loadShardsPathForShard(collB, 4, sh, &idxB)); err != nil {
				writeErr2 <- err
				_ = out2.Close()
				return
			}
		}
		// Write 80 * 200 KiB = 16 MiB on shard 0; load must flush before EOF rather than buffering all 16+ MiB.
		for range 80 {
			if err := writeLine(loadShardsPathForShard(collB, 4, 0, &idxB)); err != nil {
				writeErr2 <- err
				_ = out2.Close()
				return
			}
		}
		select {
		case <-sizeFlushed:
		case <-loadDone2:
			writeErr2 <- nil
			_ = out2.Close()
			return
		case <-time.After(15 * time.Second):
			writeErr2 <- fmt.Errorf("load did not flush 16 MiB skewed shard 0 before EOF (received %d docs in %d batches)", recvDocs.Load(), recvBatches.Load())
			_ = out2.Close()
			return
		}
		for range 37 {
			if err := writeLine(loadShardsPathForShard(collB, 4, 0, &idxB)); err != nil {
				writeErr2 <- err
				_ = out2.Close()
				return
			}
		}
		writeErr2 <- nil
		_ = out2.Close()
	}()

	wasStdin = os.Stdin
	os.Stdin = in2
	r2 := lookData(t, []string{"FLYERBASE_DATA_URL=" + sizeSrv.URL, "FLYERBASE_TOKEN=t"}, "data", "load", "-", "-shards", "4")
	os.Stdin = wasStdin
	close(loadDone2)
	_ = in2.Close()

	werr2 := <-writeErr2
	if r2.exit != 0 || r2.stdout != "120 written, 0 skipped\n" {
		t.Fatalf("skewed size stream: %v (writer: %v)", r2, werr2)
	}
	if werr2 != nil {
		t.Fatal(werr2)
	}
}

// TestLoadAFileIntoADatabaseWithSeveralShardsFailureAndResumeFromLine checks
// failure reporting with -from-line N: every line before N is already written,
// when lines after N were already written on another shard the error says so
// (never claiming nothing from line N on was written), and resuming with
// -from-line N completes cleanly without harm.
func TestLoadAFileIntoADatabaseWithSeveralShardsFailureAndResumeFromLine(t *testing.T) {
	// Subcase A: Line 1 is on shard 1, lines 2..501 are on shard 0 (so shard 0
	// flushes and commits before shard 1), then shard 1 fails with HTTP 500.
	a := loadShardsNewAPI(t, 4)
	coll := lookDataWord("res")
	idx := 0
	pLine1 := loadShardsPathForShard(coll, 4, 1, &idx)
	var docs []loadDataDoc
	docs = append(docs, loadDataDoc{path: pLine1, data: map[string]any{"line": float64(1)}})
	for i := 2; i <= 501; i++ {
		docs = append(docs, loadDataDoc{path: loadShardsPathForShard(coll, 4, 0, &idx), data: map[string]any{"line": float64(i)}})
	}
	pLine502 := loadShardsPathForShard(coll, 4, 1, &idx)
	docs = append(docs, loadDataDoc{path: pLine502, data: map[string]any{"line": float64(502)}})

	var failShard1 atomic.Bool
	failShard1.Store(true)
	a.setInstead(func(w http.ResponseWriter, _ *http.Request, body []byte) bool {
		if !failShard1.Load() {
			return false
		}
		var req struct {
			Writes []struct{ Path string } `json:"writes"`
		}
		if json.Unmarshal(body, &req) == nil && len(req.Writes) > 0 {
			if sh, err := subject.ShardOf(req.Writes[0].Path, 4); err == nil && sh == 1 {
				lookDataReply(w, http.StatusForbidden, map[string]any{"error": "permission denied on shard 1"})
				return true
			}
		}
		return false
	})

	file := keepTypesFile(t, loadDataLines(t, docs))
	rFail := a.run("load", file, "-shards", "4")
	from := loadShardsFromLine(t, rFail)
	if from != 1 {
		t.Fatalf("shard 1 (line 1) failed after shard 0 (lines 2..501) committed: got -from-line %d, want 1\nstderr: %s", from, rFail.stderr)
	}
	// Verify shard 0 really did commit lines after line 1, and that stderr does NOT falsely say nothing was written.
	if a.read(docs[1].path) == nil {
		t.Fatalf("expected shard 0 batch (lines 2..501) to be committed before shard 1 failed")
	}
	if strings.Contains(strings.ToLower(rFail.stderr), "nothing from line") {
		t.Errorf("stderr falsely claims nothing from line %d on was written when shard 0 already wrote lines 2..501:\n%s", from, rFail.stderr)
	}
	low := strings.ToLower(rFail.stderr)
	if !strings.Contains(low, "may be written") && !strings.Contains(low, "already") {
		t.Errorf("stderr should mention that some lines after %d may already be written:\n%s", from, rFail.stderr)
	}

	// Resume cleanly once the failure is fixed (first with -only-new, verifying the 500 already-written are skipped).
	failShard1.Store(false)
	rResumeOnlyNew := a.run("load", file, "-shards", "4", "-from-line", strconv.Itoa(from), "-only-new")
	if rResumeOnlyNew.exit != 0 || rResumeOnlyNew.stdout != "2 written, 500 skipped\n" {
		t.Fatalf("resume with -only-new: got %v, want '2 written, 500 skipped'", rResumeOnlyNew)
	}
	a.checkDocs(t, docs)

	// Re-loading from line 1 without -only-new also does no harm.
	rReload := a.run("load", file, "-shards", "4", "-from-line", strconv.Itoa(from))
	if rReload.exit != 0 || rReload.stdout != "502 written, 0 skipped\n" {
		t.Fatalf("reload without -only-new: got %v, want '502 written, 0 skipped'", rReload)
	}
	a.checkDocs(t, docs)

	// Subcase B: Mid-file malformed JSON line after earlier batches committed.
	b := loadShardsNewAPI(t, 4)
	collB := lookDataWord("badln")
	idxB := 0
	var before, after []loadDataDoc
	for i := range 600 {
		before = append(before, loadDataDoc{path: loadShardsPathForShard(collB, 4, i%4, &idxB), data: map[string]any{"n": float64(i)}})
	}
	for i := range 20 {
		after = append(after, loadDataDoc{path: loadShardsPathForShard(collB, 4, i%4, &idxB), data: map[string]any{"after": float64(i)}})
	}
	badText := loadDataLines(t, before) + "{\"path\":\"broken\"\n" + loadDataLines(t, after)
	rBad := b.load(badText, "-shards", "4")
	fromBad := loadShardsFromLine(t, rBad)
	if fromBad < 1 || fromBad > 601 {
		t.Fatalf("unexpected -from-line %d on line 601 error:\n%s", fromBad, rBad.stderr)
	}
	// Every document before line fromBad MUST already be in the database!
	for i := 0; i < fromBad-1 && i < len(before); i++ {
		if got := b.read(before[i].path); !reflect.DeepEqual(got, before[i].data) {
			t.Fatalf("line %d (before -from-line %d) is NOT written: got %#v, want %#v", i+1, fromBad, got, before[i].data)
		}
	}
	// Fix line 601 and resume with -from-line.
	fixedLine := loadDataDoc{path: loadShardsPathForShard(collB, 4, 2, &idxB), data: map[string]any{"fixed": true}}
	goodText := loadDataLines(t, before) + fixedLine.line(t) + "\n" + loadDataLines(t, after)
	rFixed := b.load(goodText, "-shards", "4", "-from-line", strconv.Itoa(fromBad))
	if rFixed.exit != 0 {
		t.Fatalf("resume after fixing line 601: %v", rFixed)
	}
	allB := slices.Concat(before, []loadDataDoc{fixedLine}, after)
	b.checkDocs(t, allB)

	// Subcase C: -from-line skips broken earlier lines.
	c := loadShardsNewAPI(t, 4)
	rSkip := c.load("not json\nstill not json\n"+loadDataLines(t, after), "-shards", "4", "-from-line", "3")
	if rSkip.exit != 0 || rSkip.stdout != "20 written, 0 skipped\n" {
		t.Fatalf("-from-line 3 skipping bad lines: %v", rSkip)
	}
	c.checkDocs(t, after)
}

// TestLoadAFileIntoADatabaseWithSeveralShardsWrongShardCount verifies that
// passing the wrong -shards count (or omitting it) against a sharded database
// fails without writing anything from the refused request and tells the user
// that -shards must match the database's shard count.
func TestLoadAFileIntoADatabaseWithSeveralShardsWrongShardCount(t *testing.T) {
	// 4-shard database with default (omitted -shards) and with -shards 2.
	a4 := loadShardsNewAPI(t, 4)
	coll4 := lookDataWord("w4")
	idx := 0
	// Pick two docs that are BOTH on shard 0 mod 2 (shard 0 and shard 2 mod 4)
	// so even -shards 2 puts them in the same batch and hits cross-shard on a 4-shard DB.
	d0 := loadDataDoc{path: loadShardsPathForShard(coll4, 4, 0, &idx), data: map[string]any{"s": float64(0)}}
	d2 := loadDataDoc{path: loadShardsPathForShard(coll4, 4, 2, &idx), data: map[string]any{"s": float64(2)}}
	text4 := loadDataLines(t, []loadDataDoc{d0, d2})

	for _, extra := range [][]string{nil, {"-shards", "1"}, {"-shards", "2"}} {
		r := a4.load(text4, extra...)
		if r.exit == 0 {
			t.Fatalf("4-shard DB with %v succeeded, want failure: %v", extra, r)
		}
		if !strings.Contains(r.stderr, "-shards") {
			t.Errorf("4-shard DB with %v error does not mention -shards:\n%s", extra, r.stderr)
		}
		if a4.read(d0.path) != nil || a4.read(d2.path) != nil {
			t.Errorf("4-shard DB with %v wrote part of a refused batch", extra)
		}
	}

	// 8-shard database with -shards 4 (docs on shard 0 and shard 4 mod 8 share shard 0 mod 4).
	a8 := loadShardsNewAPI(t, 8)
	coll8 := lookDataWord("w8")
	idx8 := 0
	e0 := loadDataDoc{path: loadShardsPathForShard(coll8, 8, 0, &idx8), data: map[string]any{"s": float64(0)}}
	e4 := loadDataDoc{path: loadShardsPathForShard(coll8, 8, 4, &idx8), data: map[string]any{"s": float64(4)}}
	r8 := a8.load(loadDataLines(t, []loadDataDoc{e0, e4}), "-shards", "4")
	if r8.exit == 0 {
		t.Fatalf("8-shard DB with -shards 4 succeeded, want failure: %v", r8)
	}
	if !strings.Contains(r8.stderr, "-shards") {
		t.Errorf("8-shard DB with -shards 4 error does not mention -shards:\n%s", r8.stderr)
	}
	if a8.read(e0.path) != nil || a8.read(e4.path) != nil {
		t.Errorf("8-shard DB with -shards 4 wrote part of a refused batch")
	}
}

// TestLoadAFileIntoADatabaseWithSeveralShardsInvalidFlagAndDryRun checks that
// invalid shard counts (0, negative, non-powers-of-two like 3, and > 1024 like
// 2048) are refused before anything is sent, valid -shards works with -dry-run
// without sending anything, and other data commands still refuse -shards.
func TestLoadAFileIntoADatabaseWithSeveralShardsInvalidFlagAndDryRun(t *testing.T) {
	a := loadShardsNewAPI(t, 4)
	docs := newLoadDataDocs(4)
	file := keepTypesFile(t, loadDataLines(t, docs))

	badShards := []string{"0", "-1", "-4", "3", "5", "6", "7", "12", "1023", "1025", "2048", "4096", "x", "", "1.5"}
	for _, bad := range badShards {
		for _, extra := range [][]string{{"-shards", bad}, {"-shards", bad, "-dry-run"}} {
			r := a.run(append([]string{"load", file}, extra...)...)
			if r.exit == 0 || r.stdout != "" || r.stderr == "" {
				t.Errorf("load %v: want non-zero error with empty stdout, got %v", extra, r)
			}
		}
	}
	if reqs := a.since(); len(reqs) != 0 {
		t.Fatalf("invalid -shards sent %d requests, want 0", len(reqs))
	}

	// Valid -shards with -dry-run succeeds, prints collection counts, changes nothing, and sends 0 requests.
	for _, good := range []string{"1", "2", "4", "1024"} {
		r := a.run("load", file, "-shards", good, "-dry-run")
		if r.exit != 0 || r.stdout == "" || r.stderr != "" {
			t.Errorf("load -shards %s -dry-run: %v", good, r)
		}
	}
	// -shards 4 -dry-run with a bad line reports it and sends 0 requests.
	badFile := keepTypesFile(t, loadDataLines(t, docs[:1])+"{broken\n")
	if r := a.run("load", badFile, "-shards", "4", "-dry-run"); r.exit == 0 || !strings.Contains(r.stderr, "line 2") {
		t.Errorf("load -shards 4 -dry-run on bad line: %v", r)
	}
	if reqs := a.since(); len(reqs) != 0 {
		t.Fatalf("-dry-run sent %d requests, want 0", len(reqs))
	}
	for _, d := range docs {
		if a.read(d.path) != nil {
			t.Errorf("-dry-run wrote %s", d.path)
		}
	}

	// Commands other than load and history still refuse -shards without sending anything.
	for _, args := range [][]string{
		{"get", "posts/p1", "-shards", "4"},
		{"list", "posts", "-shards", "4"},
		{"watch", "posts", "-shards", "4"},
		{"set", "posts/p1", "{}", "-shards", "4"},
		{"update", "posts/p1", "{}", "-shards", "4"},
		{"delete", "posts/p1", "-shards", "4"},
	} {
		r := a.run(args...)
		if r.exit == 0 || r.stdout != "" || r.stderr == "" {
			t.Errorf("%v: want refusal, got %v", args, r)
		}
	}
	if reqs := a.since(); len(reqs) != 0 {
		t.Fatalf("other commands with -shards sent %d requests, want 0", len(reqs))
	}
}

// TestLoadAFileIntoADatabaseWithSeveralShardsOneShardUnchanged verifies that
// loading into a 1-shard database (without -shards and with -shards 1) keeps
// existing behavior unchanged.
func TestLoadAFileIntoADatabaseWithSeveralShardsOneShardUnchanged(t *testing.T) {
	a := loadShardsNewAPI(t, 1)
	docs := newLoadDataDocs(120)
	// Load without -shards.
	r := a.load(loadDataLines(t, docs[:60]))
	if r.exit != 0 || r.stdout != "60 written, 0 skipped\n" {
		t.Fatalf("1-shard default load: %v", r)
	}
	if sizes := a.checkBatchesSingleShard(t, 1); len(sizes) != 1 || sizes[0] != 60 {
		t.Errorf("1-shard default batches = %v, want [60]", sizes)
	}
	// Load with -shards 1 and -only-new (first 60 skipped, next 60 written).
	r = a.load(loadDataLines(t, docs), "-shards", "1", "-only-new")
	if r.exit != 0 || r.stdout != "60 written, 60 skipped\n" {
		t.Fatalf("1-shard -shards 1 -only-new: %v", r)
	}
	a.checkDocs(t, docs)
}

// loadShardsStore is a Data API of a database with several shards that only keeps
// which documents it has. It takes requests much faster than a real one, and
// remembers what each run wrote.
type loadShardsStore struct {
	*httptest.Server
	shards int

	mu    sync.Mutex
	there map[string]string // the data of each document
	wrote map[string]bool   // since the last call of begin
	asked int               // requests since then
	bytes int64             // of the requests that it took
	// refuse can answer the nth request, from 1 on, with a refusal. A status of
	// 0 lets it through, and -1 takes it and breaks off without an answer.
	refuse func(n int, paths []string) (status int, words string)
	took   func(paths []string) // is called after each request that is through
}

func loadShardsNewStore(t *testing.T, shards int) *loadShardsStore {
	t.Helper()
	s := &loadShardsStore{shards: shards, there: map[string]string{}, wrote: map[string]bool{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return // the program was stopped
		}
		var req struct {
			Writes []struct {
				Op, Path string
				Data     json.RawMessage
			}
		}
		if err := json.Unmarshal(body, &req); err != nil || r.URL.Path != "/v1/batch" || len(req.Writes) == 0 || len(req.Writes) > 500 || len(body) > 10<<20 {
			t.Errorf("%s %s isn't a batch that the API takes: %d writes, %d bytes, %v", r.Method, r.URL.Path, len(req.Writes), len(body), err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		status, answer, paths := s.answer(t, int64(len(body)), len(req.Writes), func(i int) (string, string, string) {
			return req.Writes[i].Op, req.Writes[i].Path, string(req.Writes[i].Data)
		})
		if status < 0 {
			panic(http.ErrAbortHandler)
		}
		lookDataReply(w, status, answer)
		if status == http.StatusOK && s.took != nil {
			s.took(paths)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *loadShardsStore) answer(t *testing.T, size int64, n int, at func(i int) (op, path, data string)) (int, map[string]any, []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked++
	var paths []string
	var writes []map[string]any
	for i := range n {
		_, path, _ := at(i)
		paths = append(paths, path)
		first, err := subject.ShardOf(paths[0], s.shards)
		if err != nil {
			t.Error(err)
		}
		if shard, err := subject.ShardOf(path, s.shards); err != nil || shard != first {
			return http.StatusBadRequest, map[string]any{"error": fmt.Sprintf("bad request: batch spans shards: %s is in shard %d, %s in shard %d", paths[0], first, path, shard)}, nil
		}
		writes = append(writes, map[string]any{"path": path, "version": s.asked, "eventId": fmt.Sprint("e", i)})
	}
	status := 0
	if s.refuse != nil {
		words := ""
		if status, words = s.refuse(s.asked, paths); status > 0 {
			return status, map[string]any{"error": words}, nil
		}
	}
	for i := range n {
		if op, path, _ := at(i); op == "create" && s.there[path] != "" {
			return http.StatusConflict, map[string]any{"error": path + " already exists", "path": path, "version": 1}, nil
		}
	}
	for i := range n {
		_, path, data := at(i)
		s.there[path], s.wrote[path] = data, true
	}
	s.bytes += size
	if status < 0 {
		return status, nil, nil
	}
	return http.StatusOK, map[string]any{"writes": writes}, paths
}

// begin forgets what was written before, though not the documents.
func (s *loadShardsStore) begin(refuse func(n int, paths []string) (int, string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.wrote, s.asked, s.bytes, s.refuse = map[string]bool{}, 0, 0, refuse
}

// now is the documents that are there, and how many requests came.
func (s *loadShardsStore) now() (there map[string]string, asked int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.there), s.asked
}

func (s *loadShardsStore) load(t *testing.T, file string, flags ...string) lookDataRun {
	t.Helper()
	return lookData(t, []string{"FLYERBASE_DATA_URL=" + s.URL, "FLYERBASE_TOKEN=" + lookDataWord("tok.")}, append([]string{"data", "load", file}, flags...)...)
}

// feed loads what comes along on the standard input.
func (s *loadShardsStore) feed(t *testing.T, feed func(w io.Writer), flags ...string) lookDataRun {
	t.Helper()
	in, out, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = out.Close() }()
		feed(out)
	}()
	was := os.Stdin
	os.Stdin = in
	r := s.load(t, "-", flags...)
	os.Stdin = was
	_ = in.Close()
	<-done
	return r
}

// stopped checks what a load says that ended with an error: where to go on is the
// first line that isn't through, and it says that later ones may be written if
// some are, and only then. The documents are those of the lines from 1 on, each with
// a path of its own. unsure is for a request that got no clear answer.
func (s *loadShardsStore) stopped(t *testing.T, r lookDataRun, docs []loadDataDoc, unsure bool) (from int) {
	t.Helper()
	from = loadShardsFromLine(t, r)
	s.mu.Lock()
	defer s.mu.Unlock()
	first := len(docs) + 1
	for i, d := range docs {
		if s.there[d.path] == "" {
			first = i + 1
			break
		}
	}
	if from > first {
		t.Errorf("it says -from-line %d, but line %d isn't through, so its document would be lost:\n%s", from, first, r.stderr)
	}
	// What was there before the run counts as skipped once the API was asked, which
	// it may not have been yet.
	if from < first && !unsure && s.wrote[docs[from-1].path] {
		t.Errorf("it says -from-line %d, but all is through up to line %d:\n%s", from, first, r.stderr)
	}
	later := 0
	for i := first; i < len(docs); i++ {
		if s.wrote[docs[i].path] {
			later = i + 1
		}
	}
	low := strings.ToLower(r.stderr)
	says := strings.Contains(low, "may be written") || strings.Contains(low, "already")
	if later > 0 && (!says || strings.Contains(low, "nothing from line")) {
		t.Errorf("line %d is written, and line %d isn't, and it doesn't say that later ones may be written:\n%s", later, first, r.stderr)
	}
	// Written ones between from and first count too: that is so if the line at from
	// was there before the run and the API wasn't asked about it yet.
	some := later > 0 || slices.ContainsFunc(docs[min(from, first)-1:first-1], func(d loadDataDoc) bool { return s.wrote[d.path] })
	if !some && !unsure && says {
		t.Errorf("nothing after line %d is written, and it says that something may be:\n%s", from, r.stderr)
	}
	if !unsure && t.Failed() {
		t.FailNow()
	}
	return from
}

// loadShardsSpread makes up documents on random ones of these shards.
func loadShardsSpread(t *testing.T, n, shards int, on []int) (docs []loadDataDoc) {
	t.Helper()
	coll := lookDataWord("many")
	for len(docs) < n {
		path := coll + "/" + lookDataWord(fmt.Sprint(len(docs), "-"))
		shard, err := subject.ShardOf(path, shards)
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(on, shard) {
			docs = append(docs, loadDataDoc{path: path, data: map[string]any{"n": float64(len(docs))}})
		}
	}
	return docs
}

// TestLoadAFileIntoADatabaseWithSeveralShardsStoppedAnywhere refuses each request
// in turn, whichever shard it is for and whatever still waits for the others. It
// always says the first line that isn't through, and going on there loads the rest.
func TestLoadAFileIntoADatabaseWithSeveralShardsStoppedAnywhere(t *testing.T) {
	refusals := []struct {
		status int
		words  string
	}{
		{http.StatusForbidden, "permission denied"},
		{http.StatusBadRequest, "bad request: the title is too long"},
		{http.StatusServiceUnavailable, "the database is starting; retry"},
		{-1, ""}, // it is written, and nobody hears of it
	}
	for _, c := range []struct {
		name string
		// Two shards that fill up at their own speed, and some that hold a few
		// documents until the end.
		quick, slow []int
		onlyNew     bool
	}{
		{"one quick shard", []int{0}, []int{1, 5, 6}, false},
		{"another quick shard", []int{7}, []int{0, 2, 3, 4}, false},
		{"two quick shards", []int{3, 4}, []int{0, 1, 7}, false},
		{"only new ones", []int{2}, []int{1, 6}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			var docs []loadDataDoc
			for range 3 {
				docs = append(docs, loadShardsSpread(t, 1+rand.IntN(4), 8, c.slow)...)
				docs = append(docs, loadShardsSpread(t, 480+rand.IntN(100), 8, c.quick)...)
			}
			for i := range docs {
				docs[i].data = map[string]any{"n": float64(i)}
			}
			file := keepTypesFile(t, loadDataLines(t, docs))
			flags := []string{"-shards", "8"}
			if c.onlyNew {
				flags = append(flags, "-only-new")
			}
			for nth := 1; ; nth++ {
				if nth > 60 {
					t.Fatal("loading some 1,600 documents on 8 shards took more than 60 requests")
				}
				s := loadShardsNewStore(t, 8)
				if c.onlyNew {
					for i := 0; i < len(docs); i += 400 {
						s.there[docs[i].path] = `{"old":true}`
					}
				}
				refusal := refusals[nth%len(refusals)]
				s.begin(func(n int, _ []string) (int, string) {
					if n >= nth {
						return refusal.status, refusal.words
					}
					return 0, ""
				})
				r := s.load(t, file, flags...)
				if _, asked := s.now(); asked < nth {
					if r.exit != 0 {
						t.Fatalf("nothing was refused: %v", r)
					}
					break
				}
				from := s.stopped(t, r, docs, refusal.status < 0 || refusal.status >= 500)
				if strings.Contains(r.stderr, "-shards") {
					t.Errorf("-shards is right, and the API refused it for another reason:\n%s", r.stderr)
				}
				s.begin(nil)
				if r := s.load(t, file, append(slices.Clone(flags), "-from-line", strconv.Itoa(from))...); r.exit != 0 {
					t.Fatalf("going on: %v", r)
				}
				there, _ := s.now()
				for i, d := range docs {
					want := fmt.Sprintf(`{"n":%d}`, i)
					if c.onlyNew && i%400 == 0 {
						want = `{"old":true}`
					}
					if there[d.path] != want {
						t.Fatalf("request %d was refused, and after going on with line %d the document of line %d is %q, want %s", nth, from, i+1, there[d.path], want)
					}
				}
				s.Close()
			}
		})
	}
}

// TestLoadAFileIntoADatabaseWithSeveralShardsStoppedLines stops at a line that
// isn't a document or is too large, and with Ctrl-C, each while line 1 still waits
// for more of its shard and 500 later ones are through.
func TestLoadAFileIntoADatabaseWithSeveralShardsStoppedLines(t *testing.T) {
	idx := 0
	coll := lookDataWord("stop")
	docs := []loadDataDoc{{path: loadShardsPathForShard(coll, 4, 1, &idx), data: map[string]any{"n": float64(0)}}}
	for i := range 500 {
		docs = append(docs, loadDataDoc{path: loadShardsPathForShard(coll, 4, 2, &idx), data: map[string]any{"n": float64(i + 1)}})
	}
	text := loadDataLines(t, docs)
	next := loadDataDoc{path: loadShardsPathForShard(coll, 4, 3, &idx), data: map[string]any{"n": "after it"}}
	large := loadDataDoc{path: next.path, data: map[string]any{"pad": strings.Repeat("x", 11<<20)}}
	for name, line := range map[string]string{"no document": `{"path":"` + next.path, "too large": large.line(t)} {
		s := loadShardsNewStore(t, 4)
		r := s.load(t, keepTypesFile(t, text+line+"\n"+next.line(t)+"\n"), "-shards", "4")
		if !strings.Contains(r.stderr, "line 502") {
			t.Errorf("%s: it doesn't name line 502:\n%s", name, r.stderr)
		}
		s.stopped(t, r, append(slices.Clone(docs), next), false)
	}

	// The test's own ears for the signal, should it come when load has ended.
	ears := make(chan os.Signal, 1)
	signal.Notify(ears, os.Interrupt)
	defer signal.Stop(ears)
	s := loadShardsNewStore(t, 4)
	ended := make(chan struct{})
	s.took = func(paths []string) {
		if len(paths) > 1 {
			// The answer is there before the signal, and that before line 1 has
			// waited for long enough.
			time.AfterFunc(200*time.Millisecond, func() { _ = syscall.Kill(syscall.Getpid(), syscall.SIGINT) })
		}
	}
	r := s.feed(t, func(w io.Writer) {
		_, _ = io.WriteString(w, text)
		select {
		case <-ended:
		case <-ears:
			// Load has heard it too, and doesn't need the end of the input.
			time.Sleep(time.Second)
		case <-time.After(20 * time.Second):
		}
	}, "-shards", "4")
	close(ended)
	if r.exit == 0 {
		t.Fatalf("Ctrl-C didn't stop it: %v", r)
	}
	s.stopped(t, r, docs, false)
}

// TestLoadAFileIntoADatabaseWithSeveralShardsEvenlySpread loads a large file whose
// documents are spread over 1,024 shards, so that no shard has enough for a request
// of its own: most of it still doesn't wait in memory.
func TestLoadAFileIntoADatabaseWithSeveralShardsEvenlySpread(t *testing.T) {
	const docs, size, most = 340, 400 << 10, 100 << 20
	s := loadShardsNewStore(t, 1024)
	coll, pad := lookDataWord("wide"), strings.Repeat("x", size)
	waited := int64(0)
	r := s.feed(t, func(w io.Writer) {
		fed := int64(0)
		for i := range docs {
			n, err := fmt.Fprintf(w, `{"path":"%s/w-%d","data":{"pad":"%s"}}`+"\n", coll, i, pad)
			if err != nil {
				return
			}
			fed += int64(n)
			s.mu.Lock()
			waited = max(waited, fed-s.bytes)
			s.mu.Unlock()
		}
	}, "-shards", "1024")
	if r.exit != 0 || r.stdout != fmt.Sprintf("%d written, 0 skipped\n", docs) {
		t.Fatalf("%v", r)
	}
	if waited > most {
		t.Errorf("of a file of %d MiB, %d MiB had been read and not sent yet, want at most %d", docs*size>>20, waited>>20, most>>20)
	}

	// Small ones on 16 shards: as many as fit go in each request.
	s = loadShardsNewStore(t, 16)
	many := loadShardsSpread(t, 6000, 16, []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15})
	if r := s.load(t, keepTypesFile(t, loadDataLines(t, many)), "-shards=16"); r.exit != 0 || r.stdout != "6000 written, 0 skipped\n" {
		t.Fatalf("%v", r)
	}
	if _, asked := s.now(); asked > 40 {
		t.Errorf("6,000 documents on 16 shards took %d requests, want at most 40: with one shard they are 12", asked)
	}
}

// TestLoadAFileIntoADatabaseWithSeveralShardsSlowInput has three documents for
// three shards come along and then nothing for a while: they are written meanwhile.
func TestLoadAFileIntoADatabaseWithSeveralShardsSlowInput(t *testing.T) {
	idx := 0
	coll := lookDataWord("slow")
	var docs []loadDataDoc
	for shard := range 3 {
		docs = append(docs, loadDataDoc{path: loadShardsPathForShard(coll, 4, shard, &idx), data: map[string]any{"n": float64(shard)}})
	}
	last := loadDataDoc{path: loadShardsPathForShard(coll, 4, 1, &idx), data: map[string]any{"n": "last"}}
	s := loadShardsNewStore(t, 4)
	through := make(chan string, 10)
	s.took = func(paths []string) {
		for _, p := range paths {
			through <- p
		}
	}
	r := s.feed(t, func(w io.Writer) {
		_, _ = io.WriteString(w, loadDataLines(t, docs))
		for range docs {
			select {
			case <-through:
			case <-time.After(10 * time.Second):
				t.Error("three documents on three shards aren't written while the input waits")
				return
			}
		}
		_, _ = io.WriteString(w, last.line(t)+"\n")
	}, "-shards", "4")
	if !t.Failed() && (r.exit != 0 || r.stdout != "4 written, 0 skipped\n") {
		t.Errorf("%v", r)
	}
}

// TestLoadAFileIntoADatabaseWithSeveralShardsOftenTheSame has a few documents
// again and again among others, on all shards: the last line of each counts, or the
// first one with -only-new.
func TestLoadAFileIntoADatabaseWithSeveralShardsOftenTheSame(t *testing.T) {
	all := []int{0, 1, 2, 3, 4, 5, 6, 7}
	often := loadShardsSpread(t, 12, 8, all)
	var docs []loadDataDoc
	for i, d := range loadShardsSpread(t, 1500, 8, all) {
		if rand.IntN(40) == 0 {
			d.path = often[rand.IntN(len(often))].path
		}
		d.data = map[string]any{"n": float64(i)}
		docs = append(docs, d)
	}
	first, last := map[string]int{}, map[string]int{}
	for i, d := range docs {
		if _, ok := first[d.path]; !ok {
			first[d.path] = i
		}
		last[d.path] = i
	}
	file := keepTypesFile(t, loadDataLines(t, docs))
	for _, c := range []struct {
		flags []string
		lines map[string]int
		says  string
	}{
		{nil, last, fmt.Sprintf("%d written, 0 skipped\n", len(docs))},
		{[]string{"-only-new"}, first, fmt.Sprintf("%d written, %d skipped\n", len(first), len(docs)-len(first))},
	} {
		s := loadShardsNewStore(t, 8)
		if r := s.load(t, file, append([]string{"-shards", "8"}, c.flags...)...); r.exit != 0 || r.stdout != c.says {
			t.Errorf("want %q: %v", c.says, r)
		}
		there, _ := s.now()
		for path, i := range c.lines {
			if want := fmt.Sprintf(`{"n":%d}`, i); there[path] != want {
				t.Fatalf("with %v %s is %q, want %s from line %d", c.flags, path, there[path], want, i+1)
			}
		}
	}
}

// TestLoadAFileIntoADatabaseWithSeveralShardsOnlyAWrongNumber names -shards if
// the documents of a request are on several shards, and nothing is written then.
func TestLoadAFileIntoADatabaseWithSeveralShardsOnlyAWrongNumber(t *testing.T) {
	docs := loadShardsSpread(t, 60, 16, []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15})
	file := keepTypesFile(t, loadDataLines(t, docs))
	for _, wrong := range []string{"1", "2", "4"} {
		s := loadShardsNewStore(t, 16)
		r := s.load(t, file, "-shards", wrong)
		if s.stopped(t, r, docs, false); !strings.Contains(r.stderr, "-shards") {
			t.Errorf("the database has 16 shards and not %s, and it doesn't name -shards:\n%s", wrong, r.stderr)
		}
	}
	for _, other := range []struct {
		status int
		words  string
	}{
		{http.StatusBadRequest, "bad request: " + docs[0].path + ": a field name can't be empty"},
		{http.StatusForbidden, "permission denied"},
		{http.StatusUnauthorized, "the token has expired"},
		{http.StatusRequestEntityTooLarge, "request body too large"},
	} {
		for _, flags := range [][]string{{"-shards", "16"}, nil} {
			s := loadShardsNewStore(t, map[bool]int{true: 1, false: 16}[flags == nil])
			s.begin(func(int, []string) (int, string) { return other.status, other.words })
			r := s.load(t, file, flags...)
			s.stopped(t, r, docs, false)
			if strings.Contains(r.stderr, "-shards") {
				t.Errorf("the API said %q, which has nothing to do with -shards, and the error with %v names it:\n%s", other.words, flags, r.stderr)
			}
		}
	}
}

// TestLoadAFileIntoADatabaseWithSeveralShardsInTheDocs looks for the flag where
// load is explained.
func TestLoadAFileIntoADatabaseWithSeveralShardsInTheDocs(t *testing.T) {
	raw, err := os.ReadFile("../../docs/data-api.md")
	if err != nil {
		t.Fatal(err)
	}
	_, docs, _ := strings.Cut(string(raw), "Many documents from a file\n")
	docs, _, _ = strings.Cut(docs, "\n#")
	if !strings.Contains(docs, "-shards") {
		t.Error(`docs/data-api.md, "Many documents from a file" doesn't name -shards`)
	}
	_, help, _ := strings.Cut(changeDataHelp(t), "flags of load:")
	help, _, _ = strings.Cut(help, "\nflags of ")
	if !strings.Contains(help, "-shards") {
		t.Error("flyerbase data -h doesn't name -shards among the flags of load")
	}
}
